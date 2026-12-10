package sync

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/knowledge"
)

func docsTestBundle(pages ...knowledge.DocsEntry) string {
	sep := strings.Repeat("-", 40)
	var b strings.Builder
	b.WriteString(sep + "\n\n")
	for _, p := range pages {
		b.WriteString("# " + p.Title + "\n\nSource: https://docs.zerops.io/" + p.Path + ".md\n\n" + p.Body + "\n\n" + sep + "\n\n")
	}
	return b.String()
}

// serveDocs publishes bundle with the given hash file.
func serveDocs(t *testing.T, bundle, hashFile string) *Config {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/" + knowledge.DocsBundleHashFile:
			_, _ = io.WriteString(w, hashFile)
		case "/" + knowledge.DocsBundleFile:
			_, _ = io.WriteString(w, bundle)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	cfg := DefaultConfig()
	cfg.DocsURL = srv.URL
	cfg.Paths.Output = "out"
	return cfg
}

func writeStalePage(t *testing.T, root string) string {
	t.Helper()
	stale := filepath.Join(root, "out", "docs", "help", "removed.md")
	if err := os.MkdirAll(filepath.Dir(stale), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, []byte("# Removed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return stale
}

// witness: internal/sync/pull_docs.go | if err := os.RemoveAll(docsDir); err != nil { → if err := error(nil); err != nil {
func TestPullDocs_PDPages_WritesEveryPageAndRemovesDeletedOnes(t *testing.T) {
	t.Parallel()
	bundle := docsTestBundle(
		knowledge.DocsEntry{Path: "features/env-variables", Title: "Features > Env Variables", Body: "Variables."},
		knowledge.DocsEntry{Path: "help/faq", Title: "Help > Faq", Body: "Questions."},
	)
	hash := knowledge.DocsBundleHash([]byte(bundle))
	cfg := serveDocs(t, bundle, hash+"  llms-full.txt\n")
	root := t.TempDir()
	stale := writeStalePage(t, root)

	results, err := PullDocs(cfg, root, "", false)
	if err != nil {
		t.Fatalf("PullDocs: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("got %d results, want 2", len(results))
	}
	docsDir := filepath.Join(root, "out", "docs")
	page, err := os.ReadFile(filepath.Join(docsDir, "features", "env-variables.md"))
	if err != nil || string(page) != "# Features > Env Variables\n\nVariables.\n" {
		t.Errorf("features/env-variables.md = %q, %v", page, err)
	}
	if saved, err := os.ReadFile(filepath.Join(docsDir, knowledge.DocsSnapshotHashFile)); err != nil || strings.TrimSpace(string(saved)) != hash {
		t.Errorf("%s = %q, %v; want %s", knowledge.DocsSnapshotHashFile, saved, err, hash)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale page still exists: %v", err)
	}
}

// witness: internal/sync/pull_docs.go | if got := knowledge.DocsBundleHash(bundle); got != want { → if got := knowledge.DocsBundleHash(bundle); false {
func TestPullDocs_PDHash_HashMismatchChangesNothing(t *testing.T) {
	t.Parallel()
	bundle := docsTestBundle(knowledge.DocsEntry{Path: "help/faq", Title: "Help > Faq", Body: "Questions."})
	cfg := serveDocs(t, bundle, knowledge.DocsBundleHash([]byte("another bundle"))+"  llms-full.txt\n")
	root := t.TempDir()
	stale := writeStalePage(t, root)

	if _, err := PullDocs(cfg, root, "", false); err == nil {
		t.Fatal("PullDocs: no error")
	}
	if _, err := os.Stat(stale); err != nil {
		t.Errorf("existing page was removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "out", "docs", "help", "faq.md")); !os.IsNotExist(err) {
		t.Errorf("a page was written: %v", err)
	}
}
