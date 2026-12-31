package workflow

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// What zcp last told the agent of a repository's mirror on GitHub, one file
// per repository — the repository's, never a pair's, as its changes are:
//
//	<stateDir>/hq/repos/<appId>/<repo>.json   (0600)
//
// The record holds the GitHub mirror last announced, or the stop of its
// connection, and the divergence for which the agent received the realignment
// command.

// hqReposDir is the told records' directory under the state dir.
const hqReposDir = "hq/repos"

// HQRepoTold is what the agent was last told of a repository HQ mirrors to
// GitHub.
type HQRepoTold struct {
	// Mirror is the GitHub repository, as owner/name, the agent was told HQ
	// mirrors the repository to; "" while it was told none, or the mirror
	// ended since.
	Mirror string `json:"mirror,omitempty"`
	// DivergedSince is the divergence of GitHub's default branch and HQ's
	// `main` the agent was given the realignment command for, as HQ dates it.
	DivergedSince string `json:"divergedSince,omitempty"`
	// StopWord is HQ's word for the stop of the connection the agent was told
	// merging waits for, "" while it was told none.
	StopWord string `json:"stopWord,omitempty"`
}

// Stands is whether the agent holds a word of the repository's mirror that a
// later reading may end.
func (t HQRepoTold) Stands() bool { return t.Mirror != "" || t.StopWord != "" }

// hqRepoToldPath is the told record of appID's repo, refusing a name that is
// no single path part.
func hqRepoToldPath(stateDir, appID, repo string) (string, error) {
	for _, part := range []string{appID, repo} {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, `/\`+"\x00") {
			return "", fmt.Errorf("hq repository record: %q is no application or repository name", part)
		}
	}
	return filepath.Join(stateDir, hqReposDir, appID, repo+".json"), nil
}

// HQToldRepos names every repository of appID that has a told
// record — whether or not a change, pair or lease still names it. An
// unreadable directory or an application name that is none names nothing.
func HQToldRepos(stateDir, appID string) []string {
	probe, err := hqRepoToldPath(stateDir, appID, "probe")
	if err != nil {
		return nil
	}
	entries, err := os.ReadDir(filepath.Dir(probe))
	if err != nil {
		return nil
	}
	var repos []string
	for _, e := range entries {
		// The records only: never their locks or a write's temp file.
		if repo, ok := strings.CutSuffix(e.Name(), ".json"); ok && e.Type().IsRegular() && repo != "" && !strings.HasPrefix(repo, ".") {
			repos = append(repos, repo)
		}
	}
	return repos
}

// HasHQToldMirror is whether the agent was told of a mirror of any
// application's repository, or of its stop: a repository pass then turns to the mirrors even
// with no pair, change or lease left to name it.
func HasHQToldMirror(stateDir string) bool {
	paths, _ := filepath.Glob(filepath.Join(stateDir, hqReposDir, "*", "*.json"))
	for _, path := range paths {
		var told HQRepoTold
		if data, err := os.ReadFile(path); err == nil && json.Unmarshal(data, &told) == nil && told.Stands() {
			return true
		}
	}
	return false
}

// ReadHQRepoTold is what the agent was told of appID's repo, holding nothing:
// nothing yet for no record, a record that does not decode, or a name that
// is none.
func ReadHQRepoTold(stateDir, appID, repo string) HQRepoTold {
	var told HQRepoTold
	path, err := hqRepoToldPath(stateDir, appID, repo)
	if err != nil {
		return told
	}
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, &told)
	}
	return told
}

// TellHQRepo reads, updates and writes the repository's record in one hold.
// An absent record or one that does not decode is empty. If fn returns
// ErrSkipWrite, the record stays as it was. Other errors are returned.
func TellHQRepo(stateDir, appID, repo string, fn func(told *HQRepoTold) error) error {
	path, err := hqRepoToldPath(stateDir, appID, repo)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("hq repository record mkdir: %w", err)
	}
	release, err := lockHQChangeFile(hqChangeLockPath(path, "lock"), hqChangeWriteWait)
	if err != nil {
		return fmt.Errorf("hq repository record of %s: %w", repo, err)
	}
	defer release()
	var told HQRepoTold
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return fmt.Errorf("read hq repository record %s: %w", path, err)
	default:
		// A record cut short says nothing was told: the next say is one
		// more, never none.
		_ = json.Unmarshal(data, &told)
	}
	if err := fn(&told); err != nil {
		if errors.Is(err, ErrSkipWrite) {
			return nil
		}
		return err
	}
	// The temp file atomicWriteJSON renames into place is 0600 already.
	if err := atomicWriteJSON(filepath.Dir(path), ".repo-*.tmp", path, told); err != nil {
		return fmt.Errorf("write hq repository record: %w", err)
	}
	return nil
}
