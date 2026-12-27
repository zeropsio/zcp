package ops

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// previewHolds is the state directory's folder of the runs that hold a
// change's previews: one file per change number and holder (a Preview
// build), holding its deadline (docs/spec-mate.md §2.8a.6).
const previewHolds = "preview-holds"

// HoldPreview protects a change's previews from stops and deletes until release or the deadline.
// It waits for requests in PreviewUnheld so the build can see their processes on the service.
func HoldPreview(stateDir string, number int, holder string, until time.Time) (func(), error) {
	dir := filepath.Join(stateDir, previewHolds)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("hold preview: %w", err)
	}
	unlock, err := lockPreviewHolds(dir)
	if err != nil {
		return nil, fmt.Errorf("hold preview: %w", err)
	}
	defer unlock()
	path := filepath.Join(dir, strconv.Itoa(number)+"-"+strings.ReplaceAll(holder, string(filepath.Separator), "_"))
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(until.UTC().Format(time.RFC3339)), 0o600); err != nil {
		return nil, fmt.Errorf("hold preview: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return nil, fmt.Errorf("hold preview: %w", err)
	}
	return func() { _ = os.Remove(path) }, nil
}

// PreviewUnheld keeps builds from taking holds while act checks changes and sends requests in parallel.
// The caller waits for the resulting processes after act returns.
func PreviewUnheld(stateDir string, now time.Time, act func(held map[int]bool)) error {
	dir := filepath.Join(stateDir, previewHolds)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("read preview holds: %w", err)
	}
	unlock, err := lockPreviewHolds(dir)
	if err != nil {
		return fmt.Errorf("read preview holds: %w", err)
	}
	defer unlock()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read preview holds: %w", err)
	}
	held := make(map[int]bool)
	for _, entry := range entries {
		if entry.IsDir() || entry.Name() == ".lock" {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		body, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			// A build can release its hold without the lock.
			continue
		}
		if err != nil {
			return fmt.Errorf("read preview holds: %w", err)
		}
		until, err := time.Parse(time.RFC3339, strings.TrimSpace(string(body)))
		if err != nil || !now.Before(until) || strings.HasSuffix(path, ".tmp") {
			_ = os.Remove(path)
			continue
		}
		prefix, _, ok := strings.Cut(entry.Name(), "-")
		if number, err := strconv.Atoi(prefix); ok && err == nil {
			held[number] = true
		}
	}
	act(held)
	return nil
}
