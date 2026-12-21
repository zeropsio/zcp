package sync

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/zeropsio/zcp/internal/knowledge"
	"gopkg.in/yaml.v3"
)

// Config holds all sync configuration loaded from .sync.yaml.
type Config struct {
	APIURL            string            `yaml:"api_url"`            //nolint:tagliatelle
	DocsURL           string            `yaml:"docs_url"`           //nolint:tagliatelle
	SlugRemap         map[string]string `yaml:"slug_remap"`         //nolint:tagliatelle
	ExcludeCategories []string          `yaml:"exclude_categories"` //nolint:tagliatelle
	Push              PushConfig        `yaml:"push"`
	Paths             PathsConfig       `yaml:"paths"`
}

// PushConfig holds push target configuration.
type PushConfig struct {
	Recipes RecipePushConfig `yaml:"recipes"`
}

// RecipePushConfig holds recipe push target configuration.
type RecipePushConfig struct {
	Org          string   `yaml:"org"`
	RecipesRepo  string   `yaml:"recipes_repo"`  //nolint:tagliatelle
	RepoPatterns []string `yaml:"repo_patterns"` //nolint:tagliatelle
	BranchPrefix string   `yaml:"branch_prefix"` //nolint:tagliatelle
	CommitPrefix string   `yaml:"commit_prefix"` //nolint:tagliatelle
}

// PathsConfig holds filesystem path configuration.
type PathsConfig struct {
	Output string `yaml:"output"`
}

// DefaultConfig returns the default configuration matching current bash behavior.
func DefaultConfig() *Config {
	return &Config{
		APIURL:  "https://api.zerops.io/api/recipes",
		DocsURL: knowledge.DocsBaseURL,
		SlugRemap: map[string]string{
			"node-js-hello-world": "nodejs-hello-world",
		},
		ExcludeCategories: []string{"service-utility"},
		Push: PushConfig{
			Recipes: RecipePushConfig{
				Org:          "zerops-recipe-apps",
				RecipesRepo:  "zeropsio/recipes",
				RepoPatterns: []string{"{slug}-app", "{slug}"},
				BranchPrefix: "zcp",
				CommitPrefix: "chore(knowledge)",
			},
		},
		Paths: PathsConfig{
			Output: "internal/knowledge",
		},
	}
}

// LoadConfig reads .sync.yaml from root, falling back to DefaultConfig.
func LoadConfig(root string) (*Config, error) {
	cfg := DefaultConfig()

	data, err := os.ReadFile(filepath.Join(root, ".sync.yaml"))
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return nil, fmt.Errorf("read .sync.yaml: %w", err)
	}

	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse .sync.yaml: %w", err)
	}

	cfg.Paths.Output = expandEnv(cfg.Paths.Output)

	return cfg, nil
}

// excludeCategoriesQuery is the Strapi filter that leaves out recipes of
// cfg.ExcludeCategories, as a query-string prefix ("" when none are excluded,
// else ending in "&"). Every recipe list the sync asks for (pull, cache
// clear's slug list) filters through it, so .sync.yaml's exclude_categories
// is the one place the excluded categories are named.
func (c *Config) excludeCategoriesQuery() string {
	const key = "filters%5BrecipeCategories%5D%5Bslug%5D"
	switch len(c.ExcludeCategories) {
	case 0:
		return ""
	case 1:
		return key + "%5B%24ne%5D=" + url.QueryEscape(c.ExcludeCategories[0]) + "&"
	}
	var b strings.Builder
	for i, cat := range c.ExcludeCategories {
		fmt.Fprintf(&b, "%s%%5B%%24notIn%%5D%%5B%d%%5D=%s&", key, i, url.QueryEscape(cat))
	}
	return b.String()
}

// RemapSlug returns the remapped slug if one exists, otherwise the original.
func (c *Config) RemapSlug(slug string) string {
	if mapped, ok := c.SlugRemap[slug]; ok {
		return mapped
	}
	return slug
}

// StrapiSlugFor returns the Strapi slug for a local corpus slug — the reverse
// of RemapSlug, for callers that address Strapi by slug (cache-clear). Returns
// the slug unchanged when no remap entry points at it. slug_remap is 1:1 in
// practice (an N:1 forward map would clobber files on pull); should duplicates
// ever appear, the alphabetically first key wins to keep the pick deterministic.
func (c *Config) StrapiSlugFor(slug string) string {
	match := ""
	for from, to := range c.SlugRemap {
		if to == slug && (match == "" || from < match) {
			match = from
		}
	}
	if match == "" {
		return slug
	}
	return match
}

// envPattern matches ${VAR} or ${VAR:-default}.
var envPattern = regexp.MustCompile(`\$\{([^}:]+)(?::-([^}]*))?\}`)

// expandEnv expands ${VAR} and ${VAR:-default} patterns in a string.
func expandEnv(s string) string {
	if s == "" {
		return s
	}
	return envPattern.ReplaceAllStringFunc(s, func(match string) string {
		parts := envPattern.FindStringSubmatch(match)
		if parts == nil {
			return match
		}
		name := parts[1]
		defaultVal := parts[2]
		if val := os.Getenv(name); val != "" {
			return val
		}
		return defaultVal
	})
}

// ResolveRecipeRepo tries each repo pattern and returns the first that matches.
// Returns "" if no pattern resolves to an existing repo.
func (c *Config) ResolveRecipeRepo(slug string, checker RepoChecker) string {
	for _, pattern := range c.Push.Recipes.RepoPatterns {
		repo := c.Push.Recipes.Org + "/" + strings.ReplaceAll(pattern, "{slug}", slug)
		if checker.RepoExists(repo) {
			return repo
		}
	}
	return ""
}

// RepoChecker checks whether a GitHub repo exists.
type RepoChecker interface {
	RepoExists(repo string) bool
}
