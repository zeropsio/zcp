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

// HoldPreview keeps the previews of change number from the preview pass's
// stop and delete until release or until, whichever comes first: a run that
// dies holds nothing past its deadline. It waits for a stop or delete the
// pass is asking (PreviewUnheld), so once it returns, Zerops lists that
// process on the service.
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

// PreviewUnheld runs act with whether a run holds change number's previews at
// now, and no run can take a hold until act returns: the preview pass decides
// and asks a stop or delete in act, so a run never reads a service the pass
// is about to stop from an older read of the Mate's state.
func PreviewUnheld(stateDir string, number int, now time.Time, act func(held bool)) error {
	dir := filepath.Join(stateDir, previewHolds)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("read preview holds: %w", err)
	}
	unlock, err := lockPreviewHolds(dir)
	if err != nil {
		return fmt.Errorf("read preview holds: %w", err)
	}
	defer unlock()
	prunePreviewHolds(dir, now)
	act(previewHeld(dir, number, now))
	return nil
}

// prunePreviewHolds removes every hold whose deadline passed or that names
// none, of any change: a run that died, or a holder zcp no longer has, left
// it, and nothing reads it as held again. It runs under the holds' lock, so
// no hold is being written.
func prunePreviewHolds(dir string, now time.Time) {
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if entry.IsDir() || entry.Name() == ".lock" {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		body, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		until, err := time.Parse(time.RFC3339, strings.TrimSpace(string(body)))
		if err != nil || !now.Before(until) || strings.HasSuffix(path, ".tmp") {
			_ = os.Remove(path)
		}
	}
}

func previewHeld(dir string, number int, now time.Time) bool {
	paths, _ := filepath.Glob(filepath.Join(dir, strconv.Itoa(number)+"-*"))
	for _, path := range paths {
		if strings.HasSuffix(path, ".tmp") {
			continue
		}
		body, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if until, err := time.Parse(time.RFC3339, strings.TrimSpace(string(body))); err == nil && now.Before(until) {
			return true
		}
	}
	return false
}
