package update

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

const downloadTimeout = 30 * time.Second

// CanWrite checks if the process can create files in dir.
func CanWrite(dir string) bool {
	f, err := os.CreateTemp(dir, ".zcp-write-test-*")
	if err != nil {
		return false
	}
	name := f.Name()
	f.Close()
	os.Remove(name)
	return true
}

// Apply downloads the new binary and atomically replaces the current one.
// If info.Available is false, this is a no-op.
func Apply(ctx context.Context, info *Info, binaryPath string, client *http.Client) error {
	if !info.Available {
		return nil
	}

	if client == nil {
		client = &http.Client{Timeout: downloadTimeout}
	}

	ctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, info.DownloadURL, nil)
	if err != nil {
		return fmt.Errorf("download: create request: %w", err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("download: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download: HTTP %d", resp.StatusCode)
	}

	// A temp file in the binary's own directory, renamed over it: the binary is always one whole
	// file (design INV-W). A directory this process cannot write is the error.
	dir := filepath.Dir(binaryPath)
	tmp, err := os.CreateTemp(dir, "zcp-update-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()

	// Clean up temp file on any error.
	defer func() {
		if tmpPath != "" {
			os.Remove(tmpPath)
		}
	}()

	if _, err := io.Copy(tmp, resp.Body); err != nil {
		tmp.Close()
		return fmt.Errorf("write binary: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}

	if err := os.Chmod(tmpPath, 0o755); err != nil {
		return fmt.Errorf("chmod: %w", err)
	}

	if err := os.Rename(tmpPath, binaryPath); err != nil {
		return fmt.Errorf("replace binary: %w", err)
	}
	tmpPath = "" // prevent deferred removal
	return nil
}
