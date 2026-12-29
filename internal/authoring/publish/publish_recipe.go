// Package publish owns the recipe-repo lifecycle of the authoring
// domain: creating per-recipe app repos, pushing app source, publishing
// the recipe environment files to zeropsio/recipes, and exporting the
// recipe deliverable. It consumes core internal/sync only through its
// exported surface (Config, GH, PushResult — contract C6 in
// docs/spec-authoring-boundary.md); the content-sync pull/push/cache
// machinery stays core.
package publish

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/sync"
	"github.com/zeropsio/zcp/internal/topology"
)

// today and shortRand mirror the unexported core-sync helpers of the
// same names (branch-name composition). Deliberate small duplication:
// exporting them from internal/sync would widen the C6 contract for
// two trivial utilities.
func today() string {
	return time.Now().Format("20060102")
}

// shortRand returns a 4-character hex string for branch name uniqueness.
func shortRand() string {
	b := make([]byte, 2)
	if _, err := rand.Read(b); err != nil {
		return "0000"
	}
	return hex.EncodeToString(b)
}

// PublishOpts holds recipe metadata for template placeholder replacement.
type PublishOpts struct {
	Slug        string // e.g. "laravel-minimal"
	PrettyName  string // e.g. "Laravel Minimal"
	Software    string // e.g. "Laravel"
	Description string // one-line description for intro
	Tags        string // e.g. "php" for recipe filtering
	CoverSVG    string // e.g. "cover-laravel.svg" (empty = omit)
}

// templatePlaceholders maps template placeholders to PublishOpts values.
func templatePlaceholders(opts PublishOpts) map[string]string {
	return map[string]string{
		"PLACEHOLDER_PRETTY_RECIPE_NAME": opts.PrettyName,
		"PLACEHOLDER_RECIPE_SOFTWARE":    opts.Software,
		"PLACEHOLDER_RECIPE_DESCRIPTION": opts.Description,
		"PLACEHOLDER_RECIPE_DIRECTORY":   opts.Slug,
		"PLACEHOLDER_RECIPE_TAGS":        opts.Tags,
		"PLACEHOLDER_PRETTY_RECIPE_TAGS": opts.Tags,
		"PLACEHOLDER_COVER_SVG":          opts.CoverSVG,
		"PLACEHOLDER_PROJECT_NAME":       opts.Slug,
	}
}

// applyPlaceholders replaces all PLACEHOLDER_ values in content.
func applyPlaceholders(content string, placeholders map[string]string) string {
	for k, v := range placeholders {
		content = strings.ReplaceAll(content, k, v)
	}
	return content
}

// repoNameForPublish computes the GitHub repo name for a recipe codebase.
// The default suffix is "app" (backward compat with single-codebase recipes).
// Multi-codebase recipes pass the hostname of the codebase owner as the
// suffix (e.g. "api", "worker") to get distinct repos per codebase.
func repoNameForPublish(slug, suffix string) string {
	if suffix == "" {
		suffix = "app"
	}
	return slug + "-" + suffix
}

// Recipe publishes recipe environment files to zeropsio/recipes as a PR.
// Fetches the _template from the recipes repo, applies placeholders, then
// overlays the generated import.yaml files from the recipe output.
func Recipe(cfg *sync.Config, slug, sourceDir string, opts PublishOpts, dryRun bool) (sync.PushResult, error) {
	// Collect our generated import.yaml files.
	localFiles, err := CollectRecipeFiles(sourceDir, slug)
	if err != nil {
		return sync.PushResult{Slug: slug, Status: sync.Error}, fmt.Errorf("collect files: %w", err)
	}
	if len(localFiles) == 0 {
		return sync.PushResult{Slug: slug, Status: sync.Skipped, Reason: "no files found"}, nil
	}

	repo := cfg.Push.Recipes.RecipesRepo
	if repo == "" {
		return sync.PushResult{Slug: slug, Status: sync.Error}, fmt.Errorf("recipes_repo not configured")
	}

	gh := &sync.GH{Repo: repo}
	opts.Slug = slug
	placeholders := templatePlaceholders(opts)

	// Fetch _template files from the recipes repo.
	templateFiles, err := fetchTemplateFiles(gh, "_template")
	if err != nil {
		return sync.PushResult{Slug: slug, Status: sync.Error}, fmt.Errorf("fetch template: %w", err)
	}

	// Build final file map: template files with placeholders replaced,
	// then overlay our generated import.yaml files.
	files := make(map[string]string, len(templateFiles)+len(localFiles))

	// Apply template files, remapping _template/ → {slug}/
	for path, content := range templateFiles {
		// Skip .human marker file.
		if strings.HasSuffix(path, "/.human") || path == ".human" {
			continue
		}
		// Remap path: _template/X → {slug}/X
		newPath := slug + "/" + strings.TrimPrefix(path, "_template/")
		// Apply placeholders to content.
		files[newPath] = applyPlaceholders(content, placeholders)
	}

	// Overlay our generated files — import.yaml AND README.md from recipe
	// output replace the template stubs. ZCP generates per-environment
	// READMEs with correct intro fragments and service descriptions;
	// the template READMEs have TODO placeholders that don't get replaced.
	for path, content := range localFiles {
		if strings.HasSuffix(path, "/import.yaml") || strings.HasSuffix(path, "/README.md") {
			files[path] = content
		}
	}

	if dryRun {
		var paths []string
		for p := range files {
			paths = append(paths, p)
		}
		return sync.PushResult{
			Slug:   slug,
			Status: sync.DryRun,
			Diff:   fmt.Sprintf("would commit %d files:\n  %s", len(files), strings.Join(paths, "\n  ")),
		}, nil
	}

	// Get base SHA.
	headSHA, err := gh.DefaultBranchSHA()
	if err != nil {
		return sync.PushResult{Slug: slug, Status: sync.Error}, fmt.Errorf("get HEAD SHA: %w", err)
	}

	// Create branch.
	branch := fmt.Sprintf("%s/recipe-%s-%s-%s", cfg.Push.Recipes.BranchPrefix, slug, today(), shortRand())
	if err := gh.CreateBranch(branch); err != nil {
		return sync.PushResult{Slug: slug, Status: sync.Error}, fmt.Errorf("create branch: %w", err)
	}

	// Create tree with all files.
	treeSHA, err := gh.CreateTree(headSHA, files)
	if err != nil {
		return sync.PushResult{Slug: slug, Status: sync.Error}, fmt.Errorf("create tree: %w", err)
	}

	// Create commit.
	commitMsg := fmt.Sprintf("%s: publish %s environments", cfg.Push.Recipes.CommitPrefix, slug)
	commitSHA, err := gh.CreateCommit(treeSHA, headSHA, commitMsg)
	if err != nil {
		return sync.PushResult{Slug: slug, Status: sync.Error}, fmt.Errorf("create commit: %w", err)
	}

	// Update branch ref.
	if err := gh.UpdateRef(branch, commitSHA); err != nil {
		return sync.PushResult{Slug: slug, Status: sync.Error}, fmt.Errorf("update ref: %w", err)
	}

	// Create PR.
	title := fmt.Sprintf("recipe: publish %s", slug)
	body := fmt.Sprintf("Publish %s recipe environments (%d files).\n\nGenerated by ZCP recipe workflow using _template.", slug, len(files))
	prURL, err := gh.CreatePR(branch, title, body)
	if err != nil {
		return sync.PushResult{Slug: slug, Status: sync.Error}, fmt.Errorf("create PR: %w", err)
	}

	return sync.PushResult{Slug: slug, Status: sync.Created, PRURL: prURL}, nil
}

// fetchTemplateFiles reads all files from the _template directory in the recipes repo.
// Returns a map of relative paths (from repo root) to content.
func fetchTemplateFiles(gh *sync.GH, templateDir string) (map[string]string, error) {
	files := make(map[string]string)

	// List top-level entries in _template.
	entries, err := gh.ListDirectory(templateDir)
	if err != nil {
		return nil, fmt.Errorf("list template dir: %w", err)
	}

	for _, entry := range entries {
		entryPath := templateDir + "/" + entry

		// Try reading as file first.
		content, _, readErr := gh.ReadFile(entryPath)
		if readErr == nil {
			files[entryPath] = content
			continue
		}

		// Must be a directory — list its contents.
		subEntries, listErr := gh.ListDirectory(entryPath)
		if listErr != nil {
			continue
		}
		for _, sub := range subEntries {
			subPath := entryPath + "/" + sub
			subContent, _, subReadErr := gh.ReadFile(subPath)
			if subReadErr == nil {
				files[subPath] = subContent
			}
		}
	}

	return files, nil
}

// PushAppSource pushes the app source directory to the recipe app repo.
// Uses git to add remote + push. The app dir must have .git initialized.
// suffix selects which codebase is being pushed (e.g. "app", "api", "worker").
// Empty suffix defaults to "app" for backward compat.
func PushAppSource(cfg *sync.Config, slug, suffix, appDir string, dryRun bool) (sync.PushResult, error) {
	org := cfg.Push.Recipes.Org
	repoName := repoNameForPublish(slug, suffix)
	fullRepo := org + "/" + repoName
	repoURL := "https://github.com/" + fullRepo + ".git"

	if dryRun {
		return sync.PushResult{Slug: slug, Status: sync.DryRun, Diff: fmt.Sprintf("would push %s to %s", appDir, fullRepo)}, nil
	}

	// Verify .git exists.
	if !hasGitDir(appDir) {
		return sync.PushResult{Slug: slug, Status: sync.Error}, fmt.Errorf("no .git in %s — run git init first", appDir)
	}

	// Add remote (ignore error if already exists).
	_ = runGit(appDir, "remote", "add", "origin", repoURL)
	// Update URL in case remote exists with wrong URL.
	_ = runGit(appDir, "remote", "set-url", "origin", repoURL)

	// Stage all, commit if needed, push.
	if err := stageAppSource(appDir); err != nil {
		return sync.PushResult{Slug: slug, Status: sync.Error}, err
	}
	_ = runGit(appDir, "commit", "-q", "-m", "recipe: "+slug)

	if err := runGit(appDir, "push", "-u", "origin", "HEAD"); err != nil {
		return sync.PushResult{Slug: slug, Status: sync.Error}, fmt.Errorf("git push: %w", err)
	}

	return sync.PushResult{Slug: slug, Status: sync.Created, PRURL: "https://github.com/" + fullRepo}, nil
}

// stageAppSource stages everything in appDir but installed packages and new
// files that hold secrets (topology.NewSecretFiles), whatever its .gitignore
// says and whatever was staged.
func stageAppSource(appDir string) error {
	if err := runGit(appDir, "reset", "-q"); err != nil {
		return err
	}
	if err := runGit(appDir, "add", "-A", "--", ".", topology.InstalledPathspec("exclude,glob")); err != nil {
		return err
	}
	return topology.UnstageNewSecrets("", func(stdin string, args ...string) (string, error) {
		cmd := exec.Command("git", args...) //nolint:noctx // short-lived, zcp's own words
		cmd.Dir, cmd.Stdin = appDir, strings.NewReader(stdin)
		out, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("git %s: %w", args[0], err)
		}
		return string(out), nil
	})
}

// runGit runs a git command in the given directory.
func runGit(dir string, args ...string) error {
	cmd := exec.Command("git", args...) //nolint:noctx // short-lived CLI command
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git %s: %w\nstderr: %s", args[0], err, stderr.String())
	}
	return nil
}

// CreateRecipeRepo creates a new public repo in the recipe apps org.
// suffix selects the codebase name (e.g. "app", "api", "worker"). Empty
// suffix defaults to "app" for backward compatibility with existing recipes.
func CreateRecipeRepo(cfg *sync.Config, slug, suffix string, dryRun bool) (sync.PushResult, error) {
	org := cfg.Push.Recipes.Org
	repoName := repoNameForPublish(slug, suffix)
	fullRepo := org + "/" + repoName

	gh := &sync.GH{}
	if gh.RepoExists(fullRepo) {
		return sync.PushResult{Slug: slug, Status: sync.Skipped, Reason: fullRepo + " already exists"}, nil
	}

	if dryRun {
		return sync.PushResult{Slug: slug, Status: sync.DryRun, Diff: "would create " + fullRepo}, nil
	}

	if err := gh.CreateOrgRepo(org, repoName); err != nil {
		return sync.PushResult{Slug: slug, Status: sync.Error}, fmt.Errorf("create repo: %w", err)
	}

	return sync.PushResult{Slug: slug, Status: sync.Created, PRURL: "https://github.com/" + fullRepo}, nil
}
