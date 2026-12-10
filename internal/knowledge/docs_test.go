package knowledge

import (
	"context"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// testBundle renders pages the way the docs llms script does.
func testBundle(pages ...DocsEntry) string {
	sep := strings.Repeat("-", 40)
	var b strings.Builder
	b.WriteString(sep + "\n\n")
	for _, p := range pages {
		b.WriteString("# " + p.Title + "\n\nSource: https://docs.zerops.io/" + p.Path + ".md\n\n" + p.Body + "\n\n")
		b.WriteString(sep + "\n\n")
	}
	return b.String()
}

type docsSite struct {
	hashFile      string
	bundle        string
	bundleFetches atomic.Int32
}

func (d *docsSite) serve(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/" + DocsBundleHashFile:
			_, _ = io.WriteString(w, d.hashFile)
		case "/" + DocsBundleFile:
			d.bundleFetches.Add(1)
			_, _ = io.WriteString(w, d.bundle)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newDocsSite(bundle string) *docsSite {
	return &docsSite{hashFile: DocsBundleHash([]byte(bundle)) + "  llms-full.txt\n", bundle: bundle}
}

func refreshConfig(srv *httptest.Server, cacheDir string) DocsRefresh {
	return DocsRefresh{BaseURL: srv.URL, UserAgent: "zcp/test", CacheDir: cacheDir, Client: &http.Client{Timeout: 10 * time.Second}, Log: io.Discard}
}

// withNamed adds a page for every docs page that zcp names, which a bundle must hold to be accepted.
func withNamed(pages ...DocsEntry) []DocsEntry {
	pages = slices.Clone(pages)
	for _, uri := range NamedDocsURIs() {
		p := strings.TrimPrefix(uri, DocsURIPrefix)
		pages = append(pages, DocsEntry{Path: p, Title: "Named > " + p, Body: "A page that zcp names."})
	}
	return pages
}

// snapshotStore holds a theme, a recipe and the given docs pages.
func snapshotStore(t *testing.T, pages ...DocsEntry) *Store {
	t.Helper()
	docs := map[string]*Document{
		"zerops://themes/core":   parseDocument("themes/core.md", "# Core\n\nPlatform rules.\n"),
		"zerops://recipes/hello": parseDocument("recipes/hello.md", "# Hello\n\nA recipe.\n"),
	}
	for _, p := range pages {
		doc := parseDocument("docs/"+p.Path+".md", RenderDocsPage(p))
		docs[doc.URI] = doc
	}
	store, err := NewStore(docs)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

// witness: internal/knowledge/docs_index.go | if !isTitle || !isSource || !isMarkdown { → if !isTitle || (!isSource && !isMarkdown && false) {
func TestParseDocsBundle_DBSplit_SeparatorInsideAPageKeepsItsText(t *testing.T) {
	t.Parallel()
	sep := strings.Repeat("-", 40)
	body := "Before the rule.\n\n" + sep + "\n\n# Not a page\n\nAfter the rule."
	bundle := testBundle(
		DocsEntry{Path: "features/env-variables", Title: "Features > Env Variables", Body: body},
		DocsEntry{Path: "help/faq", Title: "Help > Faq", Body: "Questions."},
	)

	pages, err := ParseDocsBundle(bundle)
	if err != nil {
		t.Fatalf("ParseDocsBundle: %v", err)
	}
	if len(pages) != 2 {
		t.Fatalf("got %d pages, want 2", len(pages))
	}
	if pages[0].Body != body {
		t.Errorf("first page body = %q, want %q", pages[0].Body, body)
	}
	if pages[1].Path != "help/faq" || pages[1].Body != "Questions." {
		t.Errorf("second page = %+v", pages[1])
	}
}

// witness: internal/knowledge/docs_index.go | if strings.HasPrefix(strings.TrimSpace(text), "<") { → if false {
func TestParseDocsBundleHash_DHHTML_AnHTMLPageSaysTheFileIsNotPublished(t *testing.T) {
	t.Parallel()
	_, err := ParseDocsBundleHash("<!doctype html>\n<html><head><title>Zerops Docs</title></head></html>\n")
	if err == nil || !strings.Contains(err.Error(), "HTML page") {
		t.Errorf("err = %v; want one naming the HTML page", err)
	}
	hash := strings.Repeat("ab", 32)
	if got, err := ParseDocsBundleHash(hash + "  llms-full.txt\n"); err != nil || got != hash {
		t.Errorf("sha256sum line: %q, %v", got, err)
	}
}

// witness: internal/knowledge/docs_index.go | if !ValidDocsPath(p) { → if false {
func TestParseDocsBundle_DBPath_PathOutsideTheDocsDirIsRefused(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"../etc/passwd", "features/../../x", "Features/Env", "a//b"} {
		bundle := testBundle(DocsEntry{Path: path, Title: "X", Body: "x"})
		if _, err := ParseDocsBundle(bundle); err == nil {
			t.Errorf("path %q: no error", path)
		}
	}
}

// witness: internal/knowledge/docs_refresh.go | if want == snapshotHash { → if false {
func TestRefreshDocs_DRSame_SameHashDownloadsNothing(t *testing.T) {
	t.Parallel()
	page := DocsEntry{Path: "help/faq", Title: "Help > Faq", Body: "Old answers."}
	bundle := testBundle(page)
	site := newDocsSite(bundle)
	srv := site.serve(t)
	store := snapshotStore(t, page)

	replaced, err := store.RefreshDocs(context.Background(), refreshConfig(srv, t.TempDir()), DocsBundleHash([]byte(bundle)))
	if err != nil {
		t.Fatalf("RefreshDocs: %v", err)
	}
	if replaced {
		t.Error("replaced = true, want false")
	}
	if n := site.bundleFetches.Load(); n != 0 {
		t.Errorf("bundle fetched %d times, want 0", n)
	}
}

// witness: internal/knowledge/docs_refresh.go | bundle := cfg.readCopy(want) → bundle := []byte(nil)
func TestRefreshDocs_DRCopy_CopyOnDiskReplacesWithoutDownload(t *testing.T) {
	t.Parallel()
	newer := testBundle(withNamed(DocsEntry{Path: "help/faq", Title: "Help > Faq", Body: "New answers."})...)
	site := newDocsSite(newer)
	site.bundle = "not the bundle"
	srv := site.serve(t)
	cacheDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(cacheDir, DocsBundleFile), []byte(newer), 0o600); err != nil {
		t.Fatal(err)
	}
	store := snapshotStore(t, DocsEntry{Path: "help/faq", Title: "Help > Faq", Body: "Old answers."})

	replaced, err := store.RefreshDocs(context.Background(), refreshConfig(srv, cacheDir), "old-hash")
	if err != nil {
		t.Fatalf("RefreshDocs: %v", err)
	}
	if !replaced {
		t.Fatal("replaced = false, want true")
	}
	if n := site.bundleFetches.Load(); n != 0 {
		t.Errorf("bundle fetched %d times, want 0", n)
	}
	doc, err := store.Get(DocsURI("help/faq"))
	if err != nil || !strings.Contains(doc.Content, "New answers.") {
		t.Errorf("help/faq = %v, %v; want the page from the copy on disk", doc, err)
	}
}

// witness: internal/knowledge/docs_refresh.go | if !strings.HasPrefix(uri, DocsURIPrefix) { → if true {
func TestRefreshDocs_DRSwap_NewerBundleReplacesOnlyTheDocsPages(t *testing.T) {
	t.Parallel()
	newer := testBundle(withNamed(
		DocsEntry{Path: "help/faq", Title: "Help > Faq", Body: "New answers."},
		DocsEntry{Path: "features/cdn", Title: "Features > Cdn", Body: "A new page."},
	)...)
	site := newDocsSite(newer)
	srv := site.serve(t)
	cacheDir := t.TempDir()
	store := snapshotStore(t,
		DocsEntry{Path: "help/faq", Title: "Help > Faq", Body: "Old answers."},
		DocsEntry{Path: "help/removed", Title: "Help > Removed", Body: "Gone."},
	)

	replaced, err := store.RefreshDocs(context.Background(), refreshConfig(srv, cacheDir), "old-hash")
	if err != nil {
		t.Fatalf("RefreshDocs: %v", err)
	}
	if !replaced {
		t.Fatal("replaced = false, want true")
	}
	if doc, err := store.Get(DocsURI("help/faq")); err != nil || !strings.Contains(doc.Content, "New answers.") {
		t.Errorf("help/faq = %v, %v; want the newer page", doc, err)
	}
	if _, err := store.Get(DocsURI("features/cdn")); err != nil {
		t.Errorf("features/cdn: %v", err)
	}
	if _, err := store.Get(DocsURI("help/removed")); err == nil {
		t.Error("help/removed is still in the store")
	}
	for _, uri := range []string{"zerops://themes/core", "zerops://recipes/hello"} {
		if _, err := store.Get(uri); err != nil {
			t.Errorf("%s: %v", uri, err)
		}
	}
	if saved, err := os.ReadFile(filepath.Join(cacheDir, DocsBundleFile)); err != nil || string(saved) != newer {
		t.Errorf("copy on disk = %d bytes, %v; want the bundle", len(saved), err)
	}
}

// witness: internal/knowledge/docs_refresh.go | if got := DocsBundleHash(bundle); got != want { → if got := DocsBundleHash(bundle); false {
// witness: internal/knowledge/docs_refresh.go | float64(len(pages)) < docsMinPageShare*float64(have) → false
func TestRefreshDocs_DRRefuse_BadBundleKeepsTheSnapshot(t *testing.T) {
	t.Parallel()
	old := make([]DocsEntry, 0, 10)
	for _, p := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"} {
		old = append(old, DocsEntry{Path: "help/" + p, Title: "Help > " + p, Body: "Old " + p + "."})
	}
	short := testBundle(withNamed(old[:1]...)...)
	full := testBundle(withNamed(slices.Concat(old[:9], []DocsEntry{{Path: "help/j", Title: "Help > j", Body: "New j."}})...)...)

	tests := []struct {
		name string
		site *docsSite
	}{
		{"hash that isn't the bundle's", &docsSite{hashFile: DocsBundleHash([]byte("other")) + "  llms-full.txt\n", bundle: full}},
		{"under 90 % of the pages", newDocsSite(short)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := tt.site.serve(t)
			store := snapshotStore(t, withNamed(old...)...)

			replaced, err := store.RefreshDocs(context.Background(), refreshConfig(srv, ""), "old-hash")
			if err == nil || replaced {
				t.Fatalf("RefreshDocs = %v, %v; want an error", replaced, err)
			}
			if doc, err := store.Get(DocsURI("help/j")); err != nil || !strings.Contains(doc.Content, "Old j.") {
				t.Errorf("help/j = %v, %v; want the snapshot page", doc, err)
			}
		})
	}
}

// witness: internal/knowledge/docs_refresh.go | if missing := missingNamedDocs(pages); len(missing) > 0 { → if missing := missingNamedDocs(pages); len(missing) > 99 {
func TestRefreshDocs_DRNamed_BundleWithoutANamedPageKeepsTheSnapshot(t *testing.T) {
	t.Parallel()
	named := NamedDocsURIs()
	if len(named) == 0 {
		t.Fatal("zcp names no docs page")
	}
	gone := named[0]
	var pages []DocsEntry
	for _, page := range withNamed(DocsEntry{Path: "help/faq", Title: "Help > Faq", Body: "New answers."}) {
		if DocsURI(page.Path) != gone {
			pages = append(pages, page)
		}
	}
	srv := newDocsSite(testBundle(pages...)).serve(t)
	store := snapshotStore(t, withNamed(DocsEntry{Path: "help/faq", Title: "Help > Faq", Body: "Old answers."})...)

	replaced, err := store.RefreshDocs(context.Background(), refreshConfig(srv, ""), "old-hash")
	if err == nil || replaced {
		t.Fatalf("RefreshDocs = %v, %v; want an error", replaced, err)
	}
	if !strings.Contains(err.Error(), gone) {
		t.Errorf("error %q does not name %s", err, gone)
	}
	if doc, err := store.Get(DocsURI("help/faq")); err != nil || !strings.Contains(doc.Content, "Old answers.") {
		t.Errorf("help/faq = %v, %v; want the snapshot page", doc, err)
	}
	if _, err := store.Get(gone); err != nil {
		t.Errorf("%s: %v", gone, err)
	}
}

var namedDocsURIRe = regexp.MustCompile(`zerops://docs/[a-z0-9][a-z0-9/_-]*[a-z0-9]`)

// witness: internal/knowledge/sections.go | "Choose Cache":        "zerops://docs/agents/choose-cache", → "Choose Cache":        "zerops://docs/agents/cache",
func TestNamedDocs_DNList_ListIsWhatZcpNames(t *testing.T) {
	t.Parallel()
	root := filepath.Join("..", "..")
	skip := map[string]bool{
		filepath.Join(root, "internal", "knowledge", "docs"):    true,
		filepath.Join(root, "internal", "knowledge", "recipes"): true,
	}
	seen := map[string]bool{}
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			name := d.Name()
			if d.IsDir() {
				if skip[path] || name == "testdata" || name == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			ext := filepath.Ext(name)
			if (ext != ".go" && ext != ".md" && ext != ".tmpl") || strings.HasSuffix(name, "_test.go") || strings.HasSuffix(name, "_SENTENCES.md") {
				return nil
			}
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, uri := range namedDocsURIRe.FindAllString(string(body), -1) {
				seen[uri] = true
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	want := slices.Sorted(maps.Keys(seen))
	if got := NamedDocsURIs(); !slices.Equal(got, want) {
		t.Errorf("docs_named.txt lists %v; zcp names %v, write these to docs_named.txt, one per line", got, want)
	}

	store := newTestStore(t)
	for _, uri := range want {
		if _, err := store.Get(uri); err != nil {
			t.Errorf("zcp names %s, which the embedded docs lack: %v", uri, err)
		}
	}
}
