package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// acceptRelease is zcp's record of the release HQ's answer to an Accept
// build's take starts (docs/spec-workflows.md §8 DP-34): when the answer came
// and whether the release finished. A take resumed after a restart reads it,
// so the release runs once and only for copies acquired before the answer:
// a copy acquired for newer work after the Accept is the agent's.
type acceptRelease struct {
	TakenAt string `json:"takenAt"`
	Done    bool   `json:"done,omitempty"`
}

func acceptReleasePath(stateDir string) string {
	return filepath.Join(stateDir, "accept-releases.json")
}

// AcceptReleaseDue is when build's take was answered, and whether the release
// it starts is still to run: a fresh take records now as the answer's time; a
// resumed one runs a release its earlier run recorded and did not finish, and
// none it never recorded, since the copies held now may all be newer work.
func AcceptReleaseDue(ctx context.Context, stateDir, build string, resumed bool, now time.Time) (string, bool, error) {
	var takenAt string
	due := false
	err := editAcceptReleases(ctx, stateDir, func(records map[string]acceptRelease) bool {
		record, kept := records[build]
		switch {
		case kept:
			takenAt, due = record.TakenAt, !record.Done
			return false
		case resumed:
			return false
		}
		takenAt, due = now.UTC().Format(time.RFC3339Nano), true
		records[build] = acceptRelease{TakenAt: takenAt}
		return true
	})
	return takenAt, due, err
}

// FinishAcceptRelease records that the release build's take started ran.
func FinishAcceptRelease(ctx context.Context, stateDir, build string) error {
	return editAcceptReleases(ctx, stateDir, func(records map[string]acceptRelease) bool {
		record, kept := records[build]
		if !kept || record.Done {
			return false
		}
		record.Done = true
		records[build] = record
		return true
	})
}

// editAcceptReleases applies edit to the records under their lock and writes
// them when edit says it changed them.
func editAcceptReleases(ctx context.Context, stateDir string, edit func(map[string]acceptRelease) bool) error {
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return fmt.Errorf("accept releases: %w", err)
	}
	path := acceptReleasePath(stateDir)
	release, err := lockKey(ctx, path+".lock", "accept releases", nil)
	if err != nil {
		return fmt.Errorf("accept releases: %w", err)
	}
	defer release()
	records := map[string]acceptRelease{}
	raw, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return fmt.Errorf("read accept releases: %w", err)
	default:
		if err := json.Unmarshal(raw, &records); err != nil {
			return fmt.Errorf("decode accept releases: %w", err)
		}
	}
	if !edit(records) {
		return nil
	}
	data, err := json.Marshal(records)
	if err != nil {
		return fmt.Errorf("encode accept releases: %w", err)
	}
	return atomicWriteFile(path, data)
}
