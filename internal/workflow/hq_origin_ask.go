package workflow

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The origin asks this Mate's agent made that the person has not answered,
// one file per repository in HQ:
//
//	<stateDir>/hq/origin-asks/<repo>.json   (0600)
//
// zcp issues the ask (zerops_origin action="request"), so it alone owns the
// fact that one is open. An ask ends when HQ's state names the repository's
// origin (kept on GitHub or followed in Mate) or when the agent withdraws it.
// While it is open nothing is landed into the repository: Mate's own first
// commit landed before the code comes in leaves `main` a history the
// origin's never shares (docs/spec-mate.md, "An existing repository brought
// in").

// hqOriginAsksDir is the open asks' directory under the state dir.
const hqOriginAsksDir = "hq/origin-asks"

// HQOriginAsk is one open ask: the address asked about, the repository in
// HQ its code would come into and the branch or tag it names ("" for the
// default branch).
type HQOriginAsk struct {
	URL  string `json:"url"`
	Repo string `json:"repo"`
	Ref  string `json:"ref,omitempty"`
}

// hqOriginAskPath is repo's ask record, refusing a name that is no single
// path part.
func hqOriginAskPath(stateDir, repo string) (string, error) {
	if repo == "" || repo == "." || repo == ".." || strings.ContainsAny(repo, `/\`+"\x00") {
		return "", fmt.Errorf("origin ask record: %q is no repository name", repo)
	}
	return filepath.Join(stateDir, hqOriginAsksDir, repo+".json"), nil
}

// RecordHQOriginAsk writes ask as its repository's open ask, replacing an
// earlier one.
func RecordHQOriginAsk(stateDir string, ask HQOriginAsk) error {
	path, err := hqOriginAskPath(stateDir, ask.Repo)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("origin ask record mkdir: %w", err)
	}
	if err := atomicWriteJSON(filepath.Dir(path), ".ask-*.tmp", path, ask); err != nil {
		return fmt.Errorf("write origin ask record: %w", err)
	}
	return nil
}

// ReadHQOriginAsk is repo's open ask, false when none is. A record that does
// not decode is an open ask of an unknown address: it never reads as none,
// so a damaged record holds a landing back rather than letting it through.
func ReadHQOriginAsk(stateDir, repo string) (HQOriginAsk, bool, error) {
	path, err := hqOriginAskPath(stateDir, repo)
	if err != nil {
		return HQOriginAsk{}, false, err
	}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return HQOriginAsk{}, false, nil
	case err != nil:
		return HQOriginAsk{}, false, fmt.Errorf("read origin ask record %s: %w", path, err)
	}
	var ask HQOriginAsk
	_ = json.Unmarshal(data, &ask)
	ask.Repo = repo
	return ask, true, nil
}

// EndHQOriginAsk removes repo's open ask; none is no error.
func EndHQOriginAsk(stateDir, repo string) error {
	path, err := hqOriginAskPath(stateDir, repo)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("end origin ask of %s: %w", repo, err)
	}
	return nil
}

// HQOriginAsks lists every open ask, by repository name.
func HQOriginAsks(stateDir string) ([]HQOriginAsk, error) {
	entries, err := os.ReadDir(filepath.Join(stateDir, hqOriginAsksDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list origin asks: %w", err)
	}
	var asks []HQOriginAsk
	for _, e := range entries {
		repo, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if ask, open, err := ReadHQOriginAsk(stateDir, repo); err == nil && open {
			asks = append(asks, ask)
		}
	}
	return asks, nil
}
