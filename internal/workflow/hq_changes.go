package workflow

import (
	"cmp"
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
)

// HQChange is one of the Mate's changes in HQ as zcp keeps it.
type HQChange struct {
	AppID  string `json:"appId"`
	Number int    `json:"number"`
	// Repos are the repositories zcp knows the change touches, by name, in
	// the order it learned them: HQ's answer to an opening there, or the
	// Mate's state naming them.
	Repos []string `json:"repos"`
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
// state, and so as last told: open, the step it asked for (ChangeStep), when
// HQ last changed it, and whether its head is a merge commit of HQ's own that
// brought `main` in.
type HQChangeTold struct {
	State string `json:"state,omitempty"`
	// Step, Repo, Head and Reason are the step HQ named, as SameStep compares it.
	Step      string `json:"step,omitempty"`
	Repo      string `json:"repo,omitempty"`
	Head      string `json:"head,omitempty"`
	Reason    string `json:"reason,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
	// CorePushes are HQ's merge commits on the change's branch, one per code
	// repository while it is the change's head there — HQ brought `main` in
	// after change Landed merged (hq.CorePush), so the agent's branch there is
	// behind its own remote until fetched and fast-forwarded; none for no such
	// commit, or a push past it since.
	CorePushes []HQCorePush `json:"corePushes,omitempty"`
}

// HQCorePush is HQ's merge commit Head in Repo, made after change Landed
// merged there.
type HQCorePush struct {
	Repo   string `json:"repo"`
	Head   string `json:"head"`
	Landed int    `json:"landed"`
}

// TellStep makes t tell step: only a step that reports HQ's reason is told anew at another commit.
func (t *HQChangeTold) TellStep(step EditStep) {
	t.Step = step.Action
	if step.ReportsReason() {
		t.Repo, t.Head, t.Reason = step.Repo, step.Head, step.Reason
	}
}

func (t HQChangeTold) SameStep(o HQChangeTold) bool {
	return t.Step == o.Step && t.Repo == o.Repo && t.Head == o.Head && t.Reason == o.Reason
}

// Equal is whether t and o tell the same.
func (t HQChangeTold) Equal(o HQChangeTold) bool {
	return t.State == o.State && t.SameStep(o) && t.UpdatedAt == o.UpdatedAt && slices.Equal(t.CorePushes, o.CorePushes)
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
	release, err := lockHQChangeFile(hqChangeLockPath(path, "lock"), hqChangeWriteWait)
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
// it is no longer open, and reports whether the ledger kept it; one the
// ledger does not keep is no error.
func ForgetHQChange(stateDir, appID string, number int) (bool, error) {
	path, err := hqChangePath(stateDir, appID, number)
	if err != nil {
		return false, err
	}
	if _, err := os.Stat(filepath.Dir(path)); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	release, err := lockHQChangeFile(hqChangeLockPath(path, "lock"), hqChangeWriteWait)
	if err != nil {
		return false, fmt.Errorf("hq change #%d: %w", number, err)
	}
	defer release()
	if err := os.Remove(path); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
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

// hqChangeLockPath is the lock file of kind ("lock", "hold") beside a change's
// file: hidden, so the ledger never reads it as a change.
func hqChangeLockPath(path, kind string) string {
	return filepath.Join(filepath.Dir(path), "."+strings.TrimSuffix(filepath.Base(path), ".json")+"."+kind)
}

// lockHQChangeFile takes an exclusive lock on path, waiting up to wait.
func lockHQChangeFile(path string, wait time.Duration) (func(), error) {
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
			return nil, fmt.Errorf("hq change lock held past %s", wait)
		}
		time.Sleep(min(flockInterval, left))
	}
}
