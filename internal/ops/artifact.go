package ops

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
)

// HQ's limits on an artifact (zeropsio/mate-hq:spec/artifacts.md).
const (
	ArtifactMaxBytes = 20 << 20
	ArtifactMaxFiles = 200
)

func artifactRefusal(format string, args ...any) error {
	return platform.NewPlatformError(platform.ErrInvalidParameter, fmt.Sprintf(format, args...),
		"Publish one file, or a built folder with its index.html, such as dist: static files only.")
}

// codeRefusal refuses a repository at a public link: anyone with the link
// would read the person's code and its whole history.
func codeRefusal(path string) error {
	return platform.NewPlatformError(platform.ErrInvalidParameter,
		path+" holds a repository with its history, and a public link shows it to anyone",
		"Nothing was published. To start an app from it, pass its path as code to zerops_workflow action=\"start\" workflow=\"bootstrap\" route=\"classic\".")
}

// isGitDir is whether a folder is a bare repository, which hides nothing
// behind a .git.
func isGitDir(files []hq.ArtifactFile) bool {
	head, objects := false, false
	for _, f := range files {
		dir, name := filepath.Split(f.Path)
		head = head || (name == porcelainHead && strings.HasPrefix(string(f.Bytes), "ref: "))
		objects = objects || strings.Contains("/"+dir, "/objects/")
	}
	return head && objects
}

// keptPage is a page zerops_publish_page keeps (PublishPage).
var keptPage = regexp.MustCompile(`/\.zcp/state/` + pagesDir + `/page-[0-9a-f]+\.html$`)

// pageHead gives a kept page, at a link, the colours it takes from the
// conversation it was made for (internal/content/templates/agents_pages.md):
// the Mate app's own, light or dark as the reader's device is. The parser
// folds the page's own doctype and head into this one.
const pageHead = `<!doctype html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><style>` +
	`:root{color-scheme:light dark;--background:oklch(0.985 0.002 255);--foreground:oklch(0.218 0 0);--card:oklch(1 0 0);--card-foreground:oklch(0.218 0 0);` +
	`--muted:oklch(0.968 0.004 236);--muted-foreground:oklch(0.518 0.018 239);--border:oklch(0.907 0 0);--primary:oklch(0.56 0.158 250);--primary-foreground:oklch(1 0 0);` +
	`--accent:oklch(0.962 0.004 236);--accent-foreground:oklch(0.218 0 0);--destructive:oklch(0.58 0.2 27);--font-sans:system-ui,sans-serif;--font-mono:ui-monospace,monospace}` +
	`@media (prefers-color-scheme:dark){:root{--background:oklch(0.165 0.005 174);--foreground:oklch(0.945 0.006 170);--card:oklch(0.208 0.008 182);--card-foreground:oklch(0.945 0.006 170);` +
	`--muted:oklch(0.216 0.009 184);--muted-foreground:oklch(0.738 0.018 174);--border:oklch(0.296 0.013 180);--accent:oklch(0.281 0.012 179);--accent-foreground:oklch(0.945 0.006 170);--destructive:oklch(0.7 0.18 25)}}` +
	`html,body{background:var(--background);color:var(--foreground);font-family:var(--font-sans)}body{margin:0}</style>`

// ArtifactContent is what an artifact is published from.
type ArtifactContent struct {
	Files []hq.ArtifactFile
	// LeftOut is what a folder holds and the artifact does not.
	LeftOut []string
	// Page is the page of the conversation it is, nil for anything else.
	Page *ArtifactPage
}

// ArtifactPage names a page shown in the conversation as its link is found by
// (zeropsio/mate-hq:spec/artifacts.md): its title and its content's digest.
type ArtifactPage struct {
	Title   string
	Version string
}

// ArtifactFiles reads what path names in the project cwd: one file, or every
// file of a folder at its path within it. Anyone with the link reads an
// artifact, so a folder's hidden files and folders (.env, .git) and its links
// are left out and named.
func ArtifactFiles(cwd, path string) (*ArtifactContent, error) {
	if strings.TrimSpace(path) == "" {
		return nil, artifactRefusal("Name the file or folder to publish as path")
	}
	root := path
	if !filepath.IsAbs(root) {
		root = filepath.Join(cwd, root)
	}
	reader := &projectReader{root: cwd, maxBytes: ArtifactMaxBytes, what: "artifact", refuse: artifactRefusal}
	info, err := os.Lstat(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, platform.NewPlatformError(platform.ErrFileNotFound, path+" is not there", "Name a file or folder in the project.")
	}
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}
	if !info.IsDir() {
		data, err := reader.read(path, root)
		if err != nil {
			return nil, err
		}
		if hq.HoldsHistory(data) {
			return nil, codeRefusal(path)
		}
		if keptPage.MatchString(filepath.ToSlash(root)) {
			content := &ArtifactContent{Files: []hq.ArtifactFile{{Path: "index.html", Bytes: append([]byte(pageHead), data...)}}}
			// A page kept before its title was goes out as any file does.
			if title, err := os.ReadFile(titleFile(root)); err == nil {
				digest := sha256.Sum256(data)
				content.Page = &ArtifactPage{Title: string(title), Version: hex.EncodeToString(digest[:8])}
			}
			return content, nil
		}
		return &ArtifactContent{Files: []hq.ArtifactFile{{Path: filepath.Base(root), Bytes: data}}}, nil
	}
	var files []hq.ArtifactFile
	var leftOut []string
	err = filepath.WalkDir(root, func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("read %s: %w", file, err)
		}
		if file == root {
			return nil
		}
		rel, err := filepath.Rel(root, file)
		if err != nil {
			return fmt.Errorf("read %s: %w", file, err)
		}
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(entry.Name(), ".") {
			leftOut = append(leftOut, rel)
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			leftOut = append(leftOut, rel)
			return nil
		}
		if len(files) == ArtifactMaxFiles {
			return artifactRefusal("%s has more than %d files", path, ArtifactMaxFiles)
		}
		data, err := reader.read(rel, file)
		if err != nil {
			return err
		}
		if hq.HoldsHistory(data) {
			return codeRefusal(rel)
		}
		files = append(files, hq.ArtifactFile{Path: rel, Bytes: data})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if isGitDir(files) {
		return nil, codeRefusal(path)
	}
	if len(files) == 0 {
		return nil, artifactRefusal("%s has no file to publish", path)
	}
	return &ArtifactContent{Files: files, LeftOut: limitRefs(leftOut)}, nil
}
