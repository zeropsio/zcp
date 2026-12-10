package sync

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"

	"github.com/zeropsio/zcp/internal/knowledge"
)

// PullDocs downloads the docs bundle and writes each page to `docs/<path>.md` under the knowledge output.
// A full pull replaces the directory, so a page that the docs removed leaves the corpus too.
func PullDocs(cfg *Config, root, filter string, dryRun bool) ([]PullResult, error) {
	ctx := context.Background()
	base := cfg.DocsURL

	hashFile, err := doWithRetry(ctx, docsRequest(base+"/"+knowledge.DocsBundleHashFile))
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", knowledge.DocsBundleHashFile, err)
	}
	want, err := knowledge.ParseDocsBundleHash(string(hashFile))
	if err != nil {
		return nil, err
	}
	bundle, err := doWithRetry(ctx, docsRequest(base+"/"+knowledge.DocsBundleFile))
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", knowledge.DocsBundleFile, err)
	}
	if got := knowledge.DocsBundleHash(bundle); got != want {
		return nil, fmt.Errorf("%s has hash %s, but %s names %s", knowledge.DocsBundleFile, got, knowledge.DocsBundleHashFile, want)
	}
	pages, err := knowledge.ParseDocsBundle(string(bundle))
	if err != nil {
		return nil, err
	}
	if len(pages) == 0 {
		return nil, fmt.Errorf("%s has no pages", knowledge.DocsBundleFile)
	}

	docsDir := filepath.Join(root, cfg.Paths.Output, "docs")
	if !dryRun && filter == "" {
		if err := os.RemoveAll(docsDir); err != nil {
			return nil, fmt.Errorf("clear docs dir: %w", err)
		}
		if err := os.MkdirAll(docsDir, 0o755); err != nil {
			return nil, fmt.Errorf("create docs dir: %w", err)
		}
		// The embed pattern needs a tracked file, and git restores it after the pull.
		if err := os.WriteFile(filepath.Join(docsDir, ".gitkeep"), nil, 0o600); err != nil {
			return nil, fmt.Errorf("write .gitkeep: %w", err)
		}
		if err := os.WriteFile(filepath.Join(docsDir, knowledge.DocsSnapshotHashFile), []byte(want+"\n"), 0o600); err != nil {
			return nil, fmt.Errorf("write bundle hash: %w", err)
		}
	}

	var results []PullResult
	for _, page := range pages {
		if filter != "" && page.Path != filter {
			continue
		}
		results = append(results, writeDocsPage(docsDir, page, dryRun))
	}
	if filter != "" && len(results) == 0 {
		return nil, fmt.Errorf("docs page %q not found in %s", filter, knowledge.DocsBundleFile)
	}
	return results, nil
}

func writeDocsPage(docsDir string, page knowledge.DocsEntry, dryRun bool) PullResult {
	content := knowledge.RenderDocsPage(page)
	if dryRun {
		return PullResult{Slug: page.Path, Status: DryRun}
	}
	target := filepath.Join(docsDir, filepath.FromSlash(page.Path)+".md")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return PullResult{Slug: page.Path, Status: Error, Reason: fmt.Sprintf("create dir: %v", err)}
	}
	if err := os.WriteFile(target, []byte(content), 0o600); err != nil {
		return PullResult{Slug: page.Path, Status: Error, Reason: fmt.Sprintf("write: %v", err)}
	}
	return PullResult{Slug: page.Path, Status: Created}
}

func docsRequest(url string) RequestFactory {
	return func(ctx context.Context) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "zcp-sync")
		return req, nil
	}
}
