package main

import (
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/zeropsio/zcp/internal/httpc"
	"github.com/zeropsio/zcp/internal/knowledge"
	"github.com/zeropsio/zcp/internal/server"
)

const (
	docsRefreshWait    = 5 * time.Second
	docsRefreshTimeout = 2 * time.Minute
)

// startDocsRefresh swaps in the docs pages of a newer bundle than the build's, holding the start for at most docsRefreshWait.
func startDocsRefresh(store *knowledge.Store) {
	// A launcher may strip HOME, so the bundle is saved in the temp directory then.
	cacheDir := filepath.Join(os.TempDir(), "zcp-"+strconv.Itoa(os.Getuid()))
	if dir, err := os.UserCacheDir(); err == nil {
		cacheDir = filepath.Join(dir, "zcp")
	}
	store.StartDocsRefresh(knowledge.DocsRefresh{
		BaseURL:   knowledge.DocsBaseURL,
		UserAgent: "zcp/" + server.Version,
		CacheDir:  cacheDir,
		Client:    httpc.Within(docsRefreshTimeout),
		Log:       os.Stderr,
	}, docsRefreshWait, docsRefreshTimeout)
}
