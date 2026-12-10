package knowledge

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// DocsRefresh says where a running zcp checks for a newer docs bundle than the one it was built with.
type DocsRefresh struct {
	BaseURL   string
	UserAgent string
	// CacheDir keeps the last downloaded bundle, so a newer bundle is downloaded once per machine and not on every start.
	// Empty means no copy on disk.
	CacheDir string
	Client   *http.Client
	Log      io.Writer
}

const (
	docsHashMaxBytes   = 1 << 10
	docsBundleMaxBytes = 64 << 20
	// docsMinPageShare refuses a bundle that has fewer than 90 % of the snapshot's pages, as a broken docs build would.
	docsMinPageShare = 0.9
)

// namedDocs lists every docs page that zcp's own atoms, templates, themes and code name, one URI per line.
// TestNamedDocs_DNList_ListIsWhatZcpNames keeps it equal to what the repository names.
//
//go:embed docs_named.txt
var namedDocs string

// NamedDocsURIs returns the docs pages that zcp names, so a bundle without one of them is refused.
func NamedDocsURIs() []string {
	return strings.Fields(namedDocs)
}

// EmbeddedDocsHash returns the hash of the bundle that `zcp sync pull docs` split into the embedded pages.
func EmbeddedDocsHash() string {
	data, err := fs.ReadFile(contentFS, "docs/"+DocsSnapshotHashFile)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// RefreshDocs replaces the store's docs pages with the published bundle if its hash differs from snapshotHash.
// It reports whether it replaced them, and leaves the store unchanged on any error.
func (s *Store) RefreshDocs(ctx context.Context, cfg DocsRefresh, snapshotHash string) (bool, error) {
	hashFile, err := cfg.get(ctx, DocsBundleHashFile, docsHashMaxBytes)
	if err != nil {
		return false, err
	}
	want, err := ParseDocsBundleHash(string(hashFile))
	if err != nil {
		return false, err
	}
	if want == snapshotHash {
		return false, nil
	}

	bundle := cfg.readCopy(want)
	if bundle == nil {
		bundle, err = cfg.get(ctx, DocsBundleFile, docsBundleMaxBytes)
		if err != nil {
			return false, err
		}
		if got := DocsBundleHash(bundle); got != want {
			return false, fmt.Errorf("%s has hash %s, but %s names %s", DocsBundleFile, got, DocsBundleHashFile, want)
		}
		if err := cfg.writeCopy(bundle); err != nil {
			fmt.Fprintf(cfg.Log, "zcp: docs bundle not saved, the next start downloads it again: %v\n", err)
		}
	}

	pages, err := ParseDocsBundle(string(bundle))
	if err != nil {
		return false, err
	}
	current := s.all()
	if have := countDocsPages(current); float64(len(pages)) < docsMinPageShare*float64(have) {
		return false, fmt.Errorf("%s has %d pages, the built-in snapshot has %d", DocsBundleFile, len(pages), have)
	}

	if missing := missingNamedDocs(pages); len(missing) > 0 {
		return false, fmt.Errorf("%s lacks pages that zcp names: %s", DocsBundleFile, strings.Join(missing, ", "))
	}

	next := make(map[string]*Document, len(current)+len(pages))
	for uri, doc := range current {
		if !strings.HasPrefix(uri, DocsURIPrefix) {
			next[uri] = doc
		}
	}
	for _, page := range pages {
		doc := parseDocument("docs/"+page.Path+".md", RenderDocsPage(page))
		next[doc.URI] = doc
	}
	s.docs.Store(&next)
	return true, nil
}

// StartDocsRefresh runs RefreshDocs in the background and waits for it at most wait.
// The refresh goes on after the wait until it finishes or timeout passes, and its result is logged in both cases.
func (s *Store) StartDocsRefresh(cfg DocsRefresh, wait, timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		replaced, err := s.RefreshDocs(ctx, cfg, EmbeddedDocsHash())
		switch {
		case err != nil:
			fmt.Fprintf(cfg.Log, "zcp: docs refresh failed, using the built-in docs: %v\n", err)
		case replaced:
			fmt.Fprintf(cfg.Log, "zcp: docs refreshed from %s\n", cfg.BaseURL)
		}
	}()
	select {
	case <-done:
	case <-time.After(wait):
	}
}

// missingNamedDocs returns the pages that zcp names and the bundle lacks.
func missingNamedDocs(pages []DocsEntry) []string {
	have := make(map[string]bool, len(pages))
	for _, page := range pages {
		have[DocsURI(page.Path)] = true
	}
	var missing []string
	for _, uri := range NamedDocsURIs() {
		if !have[uri] {
			missing = append(missing, uri)
		}
	}
	return missing
}

func countDocsPages(docs map[string]*Document) int {
	n := 0
	for uri := range docs {
		if strings.HasPrefix(uri, DocsURIPrefix) {
			n++
		}
	}
	return n
}

func (cfg DocsRefresh) get(ctx context.Context, file string, maxBytes int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.BaseURL+"/"+file, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", cfg.UserAgent)
	resp, err := cfg.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", file, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch %s: HTTP %d", file, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", file, err)
	}
	if int64(len(body)) > maxBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", file, maxBytes)
	}
	return body, nil
}

// readCopy returns the bundle on disk if its hash is want.
func (cfg DocsRefresh) readCopy(want string) []byte {
	if cfg.CacheDir == "" {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(cfg.CacheDir, DocsBundleFile))
	if err != nil || DocsBundleHash(data) != want {
		return nil
	}
	return data
}

// writeCopy saves the bundle through a temporary file, so another zcp never reads half of it.
func (cfg DocsRefresh) writeCopy(bundle []byte) error {
	if cfg.CacheDir == "" {
		return errors.New("no cache directory")
	}
	if err := os.MkdirAll(cfg.CacheDir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(cfg.CacheDir, DocsBundleFile+".*")
	if err != nil {
		return err
	}
	_, writeErr := tmp.Write(bundle)
	if err := errors.Join(writeErr, tmp.Close()); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(cfg.CacheDir, DocsBundleFile)); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return nil
}
