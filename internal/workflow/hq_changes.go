package workflow

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A Mate's changes in HQ are its application's, never a pair's: an open
// change is (application, branch), it touches each repository an opening on
// its branch joined it to, and pairs that share a repository — and leases,
// which have no pair at all — have one place to find it. A number names one
// change in its application. zcp keeps what it knows of each change in a
// ledger of its own, one file per change, so the zcp of every conversation,
// and every subagent of one, writes different files: nothing here is a
// "current" change of a session.
//
//	<stateDir>/hq/changes/<appId>/<number>.json   (0600)
//
// What became of a change is HQ's to say, in the Mate's own state; the ledger
// is what zcp recorded and what it last told the agent.

// hqChangesDir is the ledger's directory under the state dir.
const hqChangesDir = "hq/changes"

// hqChangeWriteWait bounds how long a write waits for another writer of the
// same change: a write is one read and one rename, never an HQ call.
const hqChangeWriteWait = 10 * time.Second

// The ways a change came into the ledger.
const (
	// HQChangeFromOpen: open-change opened it, or HQ answered it open.
	HQChangeFromOpen = "open-change"
	// HQChangeFromHanded: a person handed it to this Mate from a Mate that
	// is gone.
	HQChangeFromHanded = "handed"
	// HQChangeFromState: the Mate's own state named it open — a describe
	// found it with nothing recorded.
	HQChangeFromState = "state"
	// HQChangeFromPair: a pair's record held it (ServiceMeta.HQ.Change),
	// written before the ledger, or by a zcp downgraded since.
	HQChangeFromPair = "pair"
)

// ErrHQChangeBusy is HoldHQChange's answer when another holder keeps the
// change past the wait.
var ErrHQChangeBusy = errors.New("another step holds the change")

// HQChange is one of the Mate's changes in HQ as zcp keeps it.
type HQChange struct {
	AppID  string `json:"appId"`
	Number int    `json:"number"`
	// Repos are the repositories zcp knows the change touches, by name, in
	// the order it learned them: HQ's answer to an opening there, or the
	// Mate's state naming them.
	Repos []string `json:"repos"`
	// StateRev is the newest HQ state revision committed by a write to this change.
	StateRev int64 `json:"stateRev,omitempty"`
	// Branch is the branch the change is on, by its short name, as HQ named
	// it; "" for one HQ answered without naming it.
	Branch string `json:"branch,omitempty"`
	// Title is the change's title as zcp last knew it, "" for none known.
	Title string `json:"title,omitempty"`
	// RecordedAt is when zcp first recorded it, RFC 3339.
	RecordedAt string `json:"recordedAt"`
	// Source is how it came into the ledger (HQChangeFrom*).
	Source string `json:"source,omitempty"`
	// Description is what the Mate wrote about the change while HQ did not
	// take the edit: there only until the change carries it.
	Description *ChangeDescription `json:"description,omitempty"`
	// Told is the change's standing as the agent was last told it — a pass
	// says it again only when it differs.
	Told *HQChangeTold `json:"told,omitempty"`
}

// HQChangeTold is a change's standing in HQ as last read from the Mate's own
// state, and so as last told: open, whether it is described at its head
// (Ready, nil when there is no private revision), what HQ's standing of the
// accepted change asks of the agent, when HQ last changed it, and whether
// its head is a merge commit of HQ's own that brought `main` in.
type HQChangeTold struct {
	State string `json:"state,omitempty"`
	Ready *bool  `json:"ready,omitempty"`
	// Change is HQ's standing of the accepted change that asks something
	// of the agent: "conflict", "behind" (mergeable, main moved), "diverged"
	// (its branch on GitHub holds work Mate did not put there) or "".
	Change string `json:"change,omitempty"`
	// Draft is "pushed_by_person" while HQ says a person's own push through
	// HQ's Git left the change's head undescribed, "" otherwise.
	Draft     string `json:"draft,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
	// CoreHead is HQ's merge commit on the change's branch while it is the
	// change's head — HQ brought `main` in after change CoreLanded merged
	// (hq.CorePush), so the agent's branch is behind its own remote until
	// fetched and fast-forwarded; "" for none, or a push past it since.
	CoreHead   string `json:"coreHead,omitempty"`
	CoreLanded int    `json:"coreLanded,omitempty"`
}

// Touches reports whether zcp knows c touches repo.
func (c HQChange) Touches(repo string) bool { return slices.Contains(c.Repos, repo) }

// hqChangeDir is the ledger directory of one application, refusing a name
// that is no single path part.
func hqChangeDir(stateDir, appID string) (string, error) {
	if appID == "" || appID == "." || appID == ".." || strings.ContainsAny(appID, `/\`+"\x00") {
		return "", fmt.Errorf("hq change ledger: %q is no application or repository name", appID)
	}
	return filepath.Join(stateDir, hqChangesDir, appID), nil
}

// hqChangePath is the file of appID's change number.
func hqChangePath(stateDir, appID string, number int) (string, error) {
	if number <= 0 {
		return "", fmt.Errorf("hq change ledger: %d is no change number", number)
	}
	dir, err := hqChangeDir(stateDir, appID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, strconv.Itoa(number)+".json"), nil
}

// ReadHQChange is the ledger's change number of appID; found is false when
// it keeps none.
func ReadHQChange(stateDir, appID string, number int) (c HQChange, found bool, err error) {
	path, err := hqChangePath(stateDir, appID, number)
	if err != nil {
		return HQChange{}, false, err
	}
	return readHQChangeFile(path)
}

// errHQChangeUndecodable marks a change file that reads but does not decode.
var errHQChangeUndecodable = errors.New("undecodable")

func readHQChangeFile(path string) (HQChange, bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return HQChange{}, false, nil
	}
	if err != nil {
		return HQChange{}, false, fmt.Errorf("read hq change %s: %w", path, err)
	}
	var c HQChange
	if err := json.Unmarshal(data, &c); err != nil {
		return HQChange{}, false, fmt.Errorf("decode hq change %s: %w: %w", path, errHQChangeUndecodable, err)
	}
	return c, true, nil
}

// RecordHQChange records c in the ledger: a change it keeps already gains c's
// repositories and takes c's branch, title and source where c names one, and
// keeps its words and what the agent was told.
func RecordHQChange(stateDir string, c HQChange) error {
	return UpsertHQChange(stateDir, c.AppID, c.Number, func(kept *HQChange, _ bool) error {
		kept.StateRev = max(kept.StateRev, c.StateRev)
		for _, repo := range c.Repos {
			if repo != "" && !kept.Touches(repo) {
				kept.Repos = append(kept.Repos, repo)
			}
		}
		if c.Branch != "" {
			kept.Branch = c.Branch
		}
		if c.Title != "" {
			kept.Title = c.Title
		}
		if c.Source != "" {
			kept.Source = c.Source
		}
		if c.Description != nil {
			kept.Description = c.Description
		}
		if c.Told != nil {
			kept.Told = c.Told
		}
		return nil
	})
}

// UpsertHQChange reads appID's change number, lets fn change it —
// existed false for one the ledger did not keep — and writes it, all while
// holding the change's write lock, so writers of one change never lose each
// other's fields. fn returning ErrSkipWrite writes nothing; any other error
// is returned. Writers of different changes never wait on each other. A file
// that does not decode (a write cut short) is no change the ledger keeps —
// none lists it — so it is moved aside as <number>.json.corrupt, said on
// stderr, and the change read as not kept: it never fails a write for good.
func UpsertHQChange(stateDir, appID string, number int, fn func(c *HQChange, existed bool) error) error {
	path, err := hqChangePath(stateDir, appID, number)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("hq change ledger mkdir: %w", err)
	}
	release, err := lockHQChangeFile(hqChangeLockPath(path, "lock"), hqChangeWriteWait, nil)
	if err != nil {
		return fmt.Errorf("hq change #%d: %w", number, err)
	}
	defer release()
	kept, existed, err := readHQChangeFile(path)
	if errors.Is(err, errHQChangeUndecodable) {
		if moveErr := os.Rename(path, path+".corrupt"); moveErr != nil {
			return fmt.Errorf("%w (moving it aside: %w)", err, moveErr)
		}
		fmt.Fprintf(os.Stderr, "zcp: %v — moved aside as %s.corrupt\n", err, filepath.Base(path))
		kept, existed, err = HQChange{}, false, nil
	}
	if err != nil {
		return err
	}
	if !existed {
		kept = HQChange{RecordedAt: time.Now().UTC().Format(time.RFC3339)}
	}
	if err := fn(&kept, existed); err != nil {
		if errors.Is(err, ErrSkipWrite) {
			return nil
		}
		return err
	}
	kept.AppID, kept.Number = appID, number
	return writeHQChangeFile(path, &kept)
}

// writeHQChangeFile writes c to path atomically, mode 0600.
func writeHQChangeFile(path string, c *HQChange) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return fmt.Errorf("encode hq change: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".change-*.tmp")
	if err != nil {
		return fmt.Errorf("hq change temp: %w", err)
	}
	defer os.Remove(tmp.Name()) // best effort: gone after a successful rename
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("hq change chmod: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("hq change write: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("hq change close: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("hq change rename: %w", err)
	}
	return nil
}

// ForgetHQChange drops appID's change number from the ledger, once HQ says
// it is no longer open; one the ledger does not keep is no error.
func ForgetHQChange(stateDir, appID string, number int) error {
	_, err := forgetHQChange(stateDir, appID, number, nil)
	return err
}

// ForgetHQChangeAtState forgets only if the state covers the latest recorded write.
func ForgetHQChangeAtState(stateDir, appID string, number int, rev int64) (bool, error) {
	return forgetHQChange(stateDir, appID, number, &rev)
}

func forgetHQChange(stateDir, appID string, number int, rev *int64) (bool, error) {
	path, err := hqChangePath(stateDir, appID, number)
	if err != nil {
		return false, err
	}
	if _, err := os.Stat(filepath.Dir(path)); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	release, err := lockHQChangeFile(hqChangeLockPath(path, "lock"), hqChangeWriteWait, nil)
	if err != nil {
		return false, fmt.Errorf("hq change #%d: %w", number, err)
	}
	defer release()
	if rev != nil {
		kept, found, err := readHQChangeFile(path)
		if err != nil {
			return false, fmt.Errorf("read change before forgetting: %w", err)
		}
		if !found || kept.StateRev > *rev {
			return false, nil
		}
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("forget hq change #%d: %w", number, err)
	}
	return true, nil
}

// ListHQChanges is every change the ledger keeps, by application and number.
// A file that cannot be read, or that names another change than its place,
// names none and is skipped.
func ListHQChanges(stateDir string) ([]HQChange, error) {
	if stateDir == "" {
		return nil, nil
	}
	root := filepath.Join(stateDir, hqChangesDir)
	apps, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read hq change ledger: %w", err)
	}
	var out []HQChange
	for _, app := range apps {
		if !app.IsDir() {
			continue
		}
		out = append(out, readHQChangesIn(filepath.Join(root, app.Name()), app.Name())...)
	}
	slices.SortFunc(out, func(a, b HQChange) int {
		return cmp.Or(cmp.Compare(a.AppID, b.AppID), cmp.Compare(a.Number, b.Number))
	})
	return out, nil
}

// readHQChangesIn reads the change files of one application's directory.
func readHQChangesIn(dir, appID string) []HQChange {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []HQChange
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".json")
		number, err := strconv.Atoi(name)
		if e.IsDir() || !ok || err != nil || number <= 0 || strconv.Itoa(number) != name {
			continue
		}
		c, found, err := readHQChangeFile(filepath.Join(dir, e.Name()))
		if err != nil || !found || c.AppID != appID || c.Number != number {
			continue
		}
		out = append(out, c)
	}
	return out
}

// HoldHQChange holds appID's change number for one step at a time: a
// describe holds it across its calls to HQ, so a pass never learns the
// change merged and forgets it — words and all — while the describe writes
// onto it. A holder waits up to wait for another to let go (0: not at all),
// then gives up with ErrHQChangeBusy; ctx ending gives up sooner. It is not
// the write lock: a holder writes the change as any writer does.
func HoldHQChange(ctx context.Context, stateDir, appID string, number int, wait time.Duration) (release func(), err error) {
	path, err := hqChangePath(stateDir, appID, number)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("hq change ledger mkdir: %w", err)
	}
	release, err = lockHQChangeFile(hqChangeLockPath(path, "hold"), wait, ctx.Done())
	if errors.Is(err, errHQChangeLockGivenUp) {
		return nil, ctx.Err()
	}
	return release, err
}

// hqChangeLockPath is the lock file of kind ("lock", "hold") beside a change's
// file: hidden, so the ledger never reads it as a change.
func hqChangeLockPath(path, kind string) string {
	return filepath.Join(filepath.Dir(path), "."+strings.TrimSuffix(filepath.Base(path), ".json")+"."+kind)
}

// errHQChangeLockGivenUp is lockHQChangeFile giving up because done closed.
var errHQChangeLockGivenUp = errors.New("gave up waiting for the change")

// lockHQChangeFile takes an exclusive lock on path, waiting up to wait, or
// until done closes (nil: never) — ErrHQChangeBusy past the wait,
// errHQChangeLockGivenUp once done closed.
func lockHQChangeFile(path string, wait time.Duration, done <-chan struct{}) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("hq change lock open: %w", err)
	}
	deadline := time.Now().Add(wait)
	for {
		held, err := tryLockExclusive(f)
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		if held {
			return func() {
				unlockFile(f)
				_ = f.Close()
			}, nil
		}
		left := time.Until(deadline)
		if left <= 0 {
			_ = f.Close()
			return nil, ErrHQChangeBusy
		}
		select {
		case <-done:
			_ = f.Close()
			return nil, errHQChangeLockGivenUp
		case <-time.After(min(flockInterval, left)):
		}
	}
}

// MovePairChangesToLedger moves every pair's change on record
// (ServiceMeta.HQ.Change, .Branch, .ChangeDescription) into the ledger — one
// change however many pairs that share its repository record it — and clears
// the pair's fields. branchOf maps the branch a record names (a released
// zcp's own branch to the change's). Words kept for the change go with it;
// a change the ledger keeps already keeps its branch, words and source. A
// pair whose change could not be recorded keeps its fields for the next
// call. Idempotent: every reader of the ledger runs it first, so a record a
// downgraded zcp wrote moves in too.
func MovePairChangesToLedger(stateDir string, branchOf func(number int, branch string) string) error {
	metas, err := ListServiceMetas(stateDir)
	if err != nil {
		return fmt.Errorf("move pair changes: %w", err)
	}
	var errs []error
	for _, m := range metas {
		ref := m.HQ
		if ref == nil || (ref.Change == 0 && ref.Branch == "" && ref.ChangeDescription == nil) {
			continue
		}
		number := ref.Change
		if number != 0 {
			words := ref.ChangeDescription
			if words != nil && words.Change != 0 && words.Change != number {
				words = nil
			}
			branch := branchOf(number, ref.Branch)
			if err := UpsertHQChange(stateDir, ref.AppID, number, func(c *HQChange, existed bool) error {
				if !existed {
					c.Source = HQChangeFromPair
				}
				if !c.Touches(ref.Repo) {
					c.Repos = append(c.Repos, ref.Repo)
				}
				if c.Branch == "" {
					c.Branch = branch
				}
				if c.Description == nil && words != nil {
					kept := *words
					kept.Change = number
					c.Description = &kept
				}
				return nil
			}); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		if err := UpsertServiceMeta(stateDir, m.Hostname, func(meta *ServiceMeta, existed bool) error {
			if !existed || meta.HQ == nil || meta.HQ.Change != number {
				return ErrSkipWrite
			}
			meta.HQ.Change, meta.HQ.Branch, meta.HQ.ChangeDescription = 0, "", nil
			return nil
		}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ReleasedBranchOf is the branch a pair's record names for its change number,
// as the ledger keeps it: the branch a released zcp kept the work on — the
// Mate's own, `mate/<project id>`, which HQ binds no change to — is the
// change's `mate/<project id>/<number>`, as HQ bound that zcp's changes,
// opened naming no branch; any other is the change's as recorded.
func ReleasedBranchOf(number int, branch string) string {
	if rest, ok := strings.CutPrefix(branch, "mate/"); ok && rest != "" && !strings.Contains(rest, "/") {
		return branch + "/" + strconv.Itoa(number)
	}
	return branch
}

// HQChanges is every change the ledger keeps, the pairs' records moved into it
// first (MovePairChangesToLedger, ReleasedBranchOf): what every reader of the
// Mate's changes reads. A pair record that could not move stays for the next
// read; what moved is listed either way.
func HQChanges(stateDir string) ([]HQChange, error) {
	moveErr := MovePairChangesToLedger(stateDir, ReleasedBranchOf)
	changes, err := ListHQChanges(stateDir)
	if err != nil {
		return nil, errors.Join(moveErr, err)
	}
	return changes, moveErr
}

// PeekHQChanges is HQChanges for a reader that writes nothing (the pool
// migration's read side, docs/spec-workflows.md §13 PM-1): every change the
// ledger keeps, with each pair's change on record that has not moved yet
// folded in as MovePairChangesToLedger would move it — its branch by
// ReleasedBranchOf, its words — in memory only; neither the ledger nor any
// meta is written.
func PeekHQChanges(stateDir string) ([]HQChange, error) {
	changes, err := ListHQChanges(stateDir)
	if err != nil {
		return nil, err
	}
	metas, err := ListServiceMetas(stateDir)
	if err != nil {
		return changes, fmt.Errorf("peek pair changes: %w", err)
	}
	for _, m := range metas {
		ref := m.HQ
		if ref == nil || ref.Change == 0 {
			continue
		}
		i := slices.IndexFunc(changes, func(c HQChange) bool {
			return c.AppID == ref.AppID && c.Number == ref.Change
		})
		if i < 0 {
			changes = append(changes, HQChange{AppID: ref.AppID, Number: ref.Change, Source: HQChangeFromPair})
			i = len(changes) - 1
		}
		c := &changes[i]
		if !c.Touches(ref.Repo) {
			c.Repos = append(c.Repos, ref.Repo)
		}
		if c.Branch == "" {
			c.Branch = ReleasedBranchOf(ref.Change, ref.Branch)
		}
		if words := ref.ChangeDescription; c.Description == nil && words != nil && (words.Change == 0 || words.Change == ref.Change) {
			kept := *words
			kept.Change = ref.Change
			c.Description = &kept
		}
	}
	slices.SortFunc(changes, func(a, b HQChange) int {
		return cmp.Or(cmp.Compare(a.AppID, b.AppID), cmp.Compare(a.Number, b.Number))
	})
	return changes, nil
}
