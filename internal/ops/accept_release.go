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

// acceptReleasePath keeps, by build ID, when HQ answered the take of an
// Accept build whose release of the change's dev copies has not finished
// (docs/spec-workflows.md §8 DP-34). A take resumed after a restart reads
// it, so the release runs once and only for copies acquired before the
// answer: a copy acquired for newer work after the Accept is the agent's.
// A finished release leaves no entry.
func acceptReleasePath(stateDir string) string {
	return filepath.Join(stateDir, "accept-releases.json")
}

// AcceptReleaseDue is when build's take was answered, and whether the release
// it starts is still to run: a fresh take records now as the answer's time; a
// resumed one runs a release its earlier run recorded and did not finish, and
// none it holds no entry of — finished, or never recorded, when the copies
// held now may all be newer work.
func AcceptReleaseDue(ctx context.Context, stateDir, build string, resumed bool, now time.Time) (string, bool, error) {
	var takenAt string
	due := false
	err := editAcceptReleases(ctx, stateDir, func(records map[string]string) bool {
		if at, kept := records[build]; kept {
			takenAt, due = at, true
			return false
		}
		if resumed {
			return false
		}
		takenAt, due = now.UTC().Format(time.RFC3339Nano), true
		records[build] = takenAt
		return true
	})
	return takenAt, due, err
}

// FinishAcceptRelease forgets build's entry: its release ran.
func FinishAcceptRelease(ctx context.Context, stateDir, build string) error {
	return editAcceptReleases(ctx, stateDir, func(records map[string]string) bool {
		if _, kept := records[build]; !kept {
			return false
		}
		delete(records, build)
		return true
	})
}

// editAcceptReleases applies edit to the records under their lock and writes
// them when edit says it changed them.
func editAcceptReleases(ctx context.Context, stateDir string, edit func(map[string]string) bool) error {
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return fmt.Errorf("accept releases: %w", err)
	}
	path := acceptReleasePath(stateDir)
	release, err := lockKey(ctx, path+".lock", "accept releases", nil)
	if err != nil {
		return fmt.Errorf("accept releases: %w", err)
	}
	defer release()
	records := map[string]string{}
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
