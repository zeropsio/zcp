package workflow

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// A branch HQ refused to open past the Mate's open limit is the Mate's
// finished work that no Draft shows: zcp keeps it as waiting to open, one file
// per branch, until an open on that branch succeeds or the Mate lets it go.
//
//	<stateDir>/hq/waiting/<appId>/<repo>/<branch, path-escaped>.json   (0600)
//
// HQ keeps no record of a refused open, so this is the fact's only owner.

// hqWaitingDir is the waiting opens' directory under the state dir.
const hqWaitingDir = "hq/waiting"

// HQWaitingOpen is one branch waiting to open: the title and the call's
// service it was refused with, the task its open carried, and when it was
// first refused.
type HQWaitingOpen struct {
	AppID      string `json:"appId"`
	Repo       string `json:"repo"`
	Branch     string `json:"branch"`
	Title      string `json:"title"`
	Service    string `json:"service,omitempty"`
	Task       string `json:"task,omitempty"`
	RecordedAt string `json:"recordedAt"`
}

func hqWaitingPath(stateDir, appID, repo, branch string) (string, error) {
	// The ledger's rule for an application name holds for a repository's too.
	for _, name := range []string{appID, repo} {
		if _, err := hqChangeDir(stateDir, name); err != nil {
			return "", err
		}
	}
	if branch == "" {
		return "", errors.New("hq waiting open: no branch")
	}
	return filepath.Join(stateDir, hqWaitingDir, appID, repo, url.PathEscape(branch)+".json"), nil
}

// RecordHQWaitingOpen keeps w as waiting to open. A branch already waiting
// keeps when it was first refused and takes w's title, service and task.
func RecordHQWaitingOpen(stateDir string, w HQWaitingOpen) error {
	path, err := hqWaitingPath(stateDir, w.AppID, w.Repo, w.Branch)
	if err != nil {
		return err
	}
	w.RecordedAt = time.Now().UTC().Format(time.RFC3339)
	if kept, err := readHQWaitingOpen(path); err == nil && kept.RecordedAt != "" {
		w.RecordedAt = kept.RecordedAt
	}
	if err := atomicWriteJSON(filepath.Dir(path), ".waiting-*.tmp", path, w); err != nil {
		return fmt.Errorf("record %q waiting to open: %w", w.Branch, err)
	}
	return nil
}

// ForgetHQWaitingOpen drops branch of appID's repo from the waiting opens;
// forgot is false when it was not waiting.
func ForgetHQWaitingOpen(stateDir, appID, repo, branch string) (forgot bool, err error) {
	path, err := hqWaitingPath(stateDir, appID, repo, branch)
	if err != nil {
		return false, err
	}
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("forget %q waiting to open: %w", branch, err)
	}
	return true, nil
}

// ListHQWaitingOpens is every branch waiting to open, oldest first; it writes
// nothing. A file that does not decode names none.
func ListHQWaitingOpens(stateDir string) []HQWaitingOpen {
	if stateDir == "" {
		return nil
	}
	files, _ := filepath.Glob(filepath.Join(stateDir, hqWaitingDir, "*", "*", "*.json"))
	var out []HQWaitingOpen
	for _, file := range files {
		w, err := readHQWaitingOpen(file)
		if err != nil || w.Branch == "" {
			continue
		}
		out = append(out, w)
	}
	slices.SortFunc(out, func(a, b HQWaitingOpen) int {
		return cmp.Or(cmp.Compare(a.RecordedAt, b.RecordedAt), cmp.Compare(a.Repo, b.Repo), cmp.Compare(a.Branch, b.Branch))
	})
	return out
}

func readHQWaitingOpen(path string) (HQWaitingOpen, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return HQWaitingOpen{}, fmt.Errorf("read waiting open: %w", err)
	}
	var w HQWaitingOpen
	if err := json.Unmarshal(data, &w); err != nil {
		return HQWaitingOpen{}, fmt.Errorf("decode waiting open %s: %w", path, err)
	}
	return w, nil
}
