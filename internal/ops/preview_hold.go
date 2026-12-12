package ops

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// previewHolds is the state directory's folder of the hand-over checks that
// run: one file per change number holding the check's deadline
// (docs/spec-mate.md §2.8a.6, Hand-over check).
const previewHolds = "preview-holds"

// HoldPreview keeps the previews of change number from the preview pass's
// stop until release or until, whichever comes first: a check that dies
// holds nothing past its deadline.
func HoldPreview(stateDir string, number int, until time.Time) (func(), error) {
	dir := filepath.Join(stateDir, previewHolds)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("hold preview: %w", err)
	}
	path := filepath.Join(dir, strconv.Itoa(number))
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(until.UTC().Format(time.RFC3339)), 0o600); err != nil {
		return nil, fmt.Errorf("hold preview: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return nil, fmt.Errorf("hold preview: %w", err)
	}
	return func() { _ = os.Remove(path) }, nil
}

// PreviewHeld answers whether a hand-over check holds change number's
// previews at now.
func PreviewHeld(stateDir string, number int, now time.Time) bool {
	body, err := os.ReadFile(filepath.Join(stateDir, previewHolds, strconv.Itoa(number)))
	if err != nil {
		return false
	}
	until, err := time.Parse(time.RFC3339, strings.TrimSpace(string(body)))
	return err == nil && now.Before(until)
}
