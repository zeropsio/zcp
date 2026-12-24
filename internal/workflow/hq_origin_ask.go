package workflow

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/topology"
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

// The addresses the agent let go of — an ask withdrawn, or an address of the
// task that is no code to bring in — one file per repository in HQ:
//
//	<stateDir>/hq/origin-let-go/<repo>.json   (0600)
//
// A pooled plan whose task names a repository's address is built only once
// its code came in (tools: originNamedFirst); an address let go of in that
// bootstrap no longer holds the plan back.
const hqOriginLetGoDir = "hq/origin-let-go"

// HQOriginLetGoRecord is one address let go of, and when. Answered: the
// person answered its card outside GitHub (the Mate's tell, zcp origin
// answered), where the card's answer is the only record of the pick, so it
// holds for every later bootstrap, not only the one it was let go of in.
type HQOriginLetGoRecord struct {
	URL string `json:"url"`
	// Ref is the branch or tag of URL the ask named, "" for its HEAD.
	Ref      string    `json:"ref,omitempty"`
	At       time.Time `json:"at"`
	Answered bool      `json:"answered,omitempty"`
	// Unasked: zcp recorded the answer without a card, as the only one an
	// address outside GitHub has, so the agent's withdrawal takes it back.
	Unasked bool `json:"unasked,omitempty"`
}

// RecordHQOriginLetGo keeps that the agent let go of ask.URL for ask.Repo
// now. asked: ask is the open ask this ends, whose Ref is the branch or tag
// exactly, "" its HEAD; else no ask was open, and an earlier record's
// branch or tag of the same address is kept. An answer the person gave for
// the address stays as it was, whichever branch or tag this ask named.
func RecordHQOriginLetGo(stateDir string, ask HQOriginAsk, asked bool) error {
	return recordHQOriginLetGo(stateDir, ask, false, asked, false)
}

// RecordHQOriginAnswered keeps that the person answered the card of ask
// outside GitHub now: a let-go that holds for every later bootstrap.
// asked as for RecordHQOriginLetGo.
func RecordHQOriginAnswered(stateDir string, ask HQOriginAsk, asked bool) error {
	return recordHQOriginLetGo(stateDir, ask, true, asked, false)
}

// RecordHQOriginKept keeps that ask's address outside GitHub is kept in Mate,
// recorded without asking the person.
func RecordHQOriginKept(stateDir string, ask HQOriginAsk) error {
	return recordHQOriginLetGo(stateDir, ask, true, true, true)
}

// historyFileScheme marks a let-go record whose code comes from a file on this
// Mate, a git bundle or a zip with its .git, instead of an address.
const historyFileScheme = "file://"

// HistoryFile is the file the record's code comes from, ok false for an
// address.
func (r HQOriginLetGoRecord) HistoryFile() (path string, ok bool) {
	return strings.CutPrefix(r.URL, historyFileScheme)
}

// RecordHQOriginFile keeps that repo's code comes from the history file path,
// from ref ("" for its HEAD), in place of any file named before.
func RecordHQOriginFile(stateDir, repo, path, ref string) error {
	if err := DropHQOriginFiles(stateDir, repo); err != nil {
		return err
	}
	return RecordHQOriginKept(stateDir, HQOriginAsk{URL: historyFileScheme + path, Repo: repo, Ref: ref})
}

// DropHQOriginFiles ends every record of a history file for repo: a later call
// says the code comes from elsewhere.
func DropHQOriginFiles(stateDir, repo string) error {
	letGo, err := HQOriginLetGo(stateDir, repo)
	if err != nil {
		return err
	}
	kept := slices.DeleteFunc(slices.Clone(letGo), func(l HQOriginLetGoRecord) bool { _, file := l.HistoryFile(); return file })
	if len(kept) == len(letGo) {
		return nil
	}
	return writeHQOriginLetGo(stateDir, repo, kept)
}

func writeHQOriginLetGo(stateDir, repo string, records []HQOriginLetGoRecord) error {
	path := filepath.Join(stateDir, hqOriginLetGoDir, repo+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("origin let-go record mkdir: %w", err)
	}
	if err := atomicWriteJSON(filepath.Dir(path), ".let-go-*.tmp", path, records); err != nil {
		return fmt.Errorf("write origin let-go record: %w", err)
	}
	return nil
}

// HQOriginKept is a repository an address outside GitHub is kept in Mate for.
// Unasked: zcp recorded it, so a withdrawal takes it back.
type HQOriginKept struct {
	Repo    string
	Unasked bool
}

// HQOriginsKept is every repository url is kept in Mate for, by name.
func HQOriginsKept(stateDir, url string) ([]HQOriginKept, error) {
	entries, err := os.ReadDir(filepath.Join(stateDir, hqOriginLetGoDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list origin let-go records: %w", err)
	}
	var kept []HQOriginKept
	for _, e := range entries {
		repo, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		letGo, err := HQOriginLetGo(stateDir, repo)
		if err != nil {
			return nil, err
		}
		for _, l := range letGo {
			if l.Answered && topology.SameRepoURL(l.URL, url) {
				kept = append(kept, HQOriginKept{Repo: repo, Unasked: l.Unasked})
				break
			}
		}
	}
	return kept, nil
}

func recordHQOriginLetGo(stateDir string, ask HQOriginAsk, answered, asked, unasked bool) error {
	if err := repoRecordName(ask.Repo); err != nil {
		return err
	}
	path := filepath.Join(stateDir, hqOriginLetGoDir, ask.Repo+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("origin let-go record mkdir: %w", err)
	}
	unlock, err := lockHQChangeFile(hqChangeLockPath(path, "lock"), hqChangeWriteWait)
	if err != nil {
		return fmt.Errorf("origin let-go record of %s: %w", ask.Repo, err)
	}
	defer unlock()
	urls, err := HQOriginLetGo(stateDir, ask.Repo)
	if err != nil {
		return err
	}
	ref, at, withdrawn := ask.Ref, time.Now().UTC().Truncate(time.Second), !answered
	// A person's answer, with its branch or tag and its time, outlives a later
	// withdrawal of the same address.
	urls = slices.DeleteFunc(urls, func(l HQOriginLetGoRecord) bool {
		if l.URL != ask.URL && !topology.SameRepoURL(l.URL, ask.URL) {
			return false
		}
		if withdrawn && l.Unasked {
			return true
		}
		answered = answered || l.Answered
		unasked = unasked && (!l.Answered || l.Unasked)
		if !asked {
			ref = cmp.Or(ref, l.Ref)
		}
		if withdrawn && l.Answered {
			ref, at = l.Ref, l.At
		}
		return true
	})
	return writeHQOriginLetGo(stateDir, ask.Repo, append(urls, HQOriginLetGoRecord{URL: ask.URL, Ref: ref, At: at, Answered: answered, Unasked: unasked}))
}

// repoRecordName refuses a repository name that names no record of its own.
func repoRecordName(repo string) error {
	if repo == "" || repo == "." || repo == ".." || strings.ContainsAny(repo, `/\`+"\x00") {
		return fmt.Errorf("origin let-go record: %q is no repository name", repo)
	}
	return nil
}

// HQOriginLetGo is the addresses the agent let go of for repo.
func HQOriginLetGo(stateDir, repo string) ([]HQOriginLetGoRecord, error) {
	if err := repoRecordName(repo); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(stateDir, hqOriginLetGoDir, repo+".json"))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("read origin let-go record of %s: %w", repo, err)
	}
	var urls []HQOriginLetGoRecord
	if err := json.Unmarshal(data, &urls); err != nil {
		return nil, fmt.Errorf("decode origin let-go record of %s: %w", repo, err)
	}
	return urls, nil
}
