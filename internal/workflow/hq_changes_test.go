package workflow

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
)

// TestHQChangeLedger_OneFilePerChange: each change the Mate holds is a file of
// its own under hq/changes/<appId>/<number>.json, written 0600, holding the
// repositories it touches; the ledger lists them by application and number,
// and a forgotten change leaves nothing behind.
func TestHQChangeLedger_OneFilePerChange(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	for _, c := range []HQChange{
		{AppID: "app-1", Repos: []string{"appsdev"}, Number: 6, Branch: "badge", Title: "Badge", Source: HQChangeFromOpen},
		{AppID: "app-1", Repos: []string{"appsdev"}, Number: 2, Branch: "pool-previews", Source: HQChangeFromState},
		{AppID: "app-1", Repos: []string{"apidev"}, Number: 1, Branch: "fix-login", Source: HQChangeFromHanded},
	} {
		if err := RecordHQChange(stateDir, c); err != nil {
			t.Fatalf("record #%d: %v", c.Number, err)
		}
	}

	path := filepath.Join(stateDir, "hq", "changes", "app-1", "6.json")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("change #6's file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("change #6's file mode = %v, want 0600", info.Mode().Perm())
	}
	listed, err := ListHQChanges(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(listed))
	for _, c := range listed {
		got = append(got, fmt.Sprintf("%s/%v#%d@%s", c.AppID, c.Repos, c.Number, c.Branch))
		if c.RecordedAt == "" {
			t.Errorf("change #%d carries no recordedAt", c.Number)
		}
	}
	want := []string{"app-1/[apidev]#1@fix-login", "app-1/[appsdev]#2@pool-previews", "app-1/[appsdev]#6@badge"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("ledger = %v, want %v", got, want)
	}
	if c, found, err := ReadHQChange(stateDir, "app-1", 6); err != nil || !found || c.Title != "Badge" || c.Source != HQChangeFromOpen {
		t.Errorf("change #6 = %+v (%v)", c, err)
	}

	if forgot, err := ForgetHQChange(stateDir, "app-1", 6); err != nil || !forgot {
		t.Fatalf("forget = %t, %v, want the kept change forgotten", forgot, err)
	}
	if c, found, err := ReadHQChange(stateDir, "app-1", 6); err != nil || found {
		t.Errorf("a forgotten change reads %+v (%v)", c, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a forgotten change's file stays: %v", err)
	}
	if forgot, err := ForgetHQChange(t.TempDir(), "app-1", 6); err != nil || forgot {
		t.Errorf("forgetting a change of a repository the ledger never kept: %t, %v", forgot, err)
	}
}

// TestHQChangeLedger_UndecodableFileIsMovedAsideOnTheNextWrite: a change file
// that does not decode (a write cut short) is never listed, so no pass sees
// or forgets it; the next write of that change moves it aside as
// <number>.json.corrupt and writes the change afresh, never failing on it
// for good.
func TestHQChangeLedger_UndecodableFileIsMovedAsideOnTheNextWrite(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	dir := filepath.Join(stateDir, "hq", "changes", "app-1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "7.json"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := RecordHQChange(stateDir, HQChange{AppID: "app-1", Repos: []string{"appsdev"}, Number: 7, Branch: "badge", Source: HQChangeFromOpen}); err != nil {
		t.Fatalf("recording change #7 over an undecodable file: %v", err)
	}

	if c, found, err := ReadHQChange(stateDir, "app-1", 7); err != nil || !found || c.Branch != "badge" {
		t.Errorf("change #7 = %+v, %v, %v; want it kept on badge", c, found, err)
	}
	if listed, _ := ListHQChanges(stateDir); len(listed) != 1 || listed[0].Number != 7 {
		t.Errorf("ledger = %+v, want change #7 alone", listed)
	}
	if _, err := os.Stat(filepath.Join(dir, "7.json.corrupt")); err != nil {
		t.Errorf("the undecodable file was not kept aside: %v", err)
	}
}

// TestHQChangeLedger_RefusesANameThatIsNoPathPart: an application name
// that would reach outside the ledger, and no change number, are refused,
// never written.
func TestHQChangeLedger_RefusesANameThatIsNoPathPart(t *testing.T) {
	t.Parallel()
	for _, c := range []HQChange{
		{AppID: "..", Repos: []string{"appsdev"}, Number: 1},
		{AppID: "", Repos: []string{"appsdev"}, Number: 1},
		{AppID: "app-1", Repos: []string{"appsdev"}, Number: 0},
	} {
		stateDir := t.TempDir()
		if err := RecordHQChange(stateDir, c); err == nil {
			t.Errorf("recorded %+v", c)
		}
	}
}

// TestHQChangeLedger_ConcurrentWritersKeepEachOthersFields: the zcp of two
// conversations writes one change at once — one keeping the Mate's words, the
// other what the agent was told — and neither loses the other's field; writers
// of different changes never wait on each other.
func TestHQChangeLedger_ConcurrentWritersKeepEachOthersFields(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	if err := RecordHQChange(stateDir, HQChange{AppID: "app-1", Repos: []string{"appsdev"}, Number: 6, Branch: "badge", Source: HQChangeFromOpen}); err != nil {
		t.Fatal(err)
	}
	const rounds = 40
	var wg sync.WaitGroup
	errs := make(chan error, 3*rounds)
	for i := range rounds {
		wg.Go(func() {
			errs <- UpsertHQChange(stateDir, "app-1", 6, func(c *HQChange, existed bool) error {
				if !existed {
					return errors.New("change #6 vanished")
				}
				c.Description = &ChangeDescription{Text: fmt.Sprintf("words %d", i), Change: 6}
				return nil
			})
		})
		wg.Go(func() {
			errs <- UpsertHQChange(stateDir, "app-1", 6, func(c *HQChange, existed bool) error {
				if !existed {
					return errors.New("change #6 vanished")
				}
				c.Told = &HQChangeTold{State: "open", UpdatedAt: strconv.Itoa(i)}
				return nil
			})
		})
		wg.Go(func() {
			errs <- RecordHQChange(stateDir, HQChange{AppID: "app-1", Repos: []string{"appsdev"}, Number: 100 + i, Branch: fmt.Sprintf("b-%d", i)})
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	c, found, err := ReadHQChange(stateDir, "app-1", 6)
	if err != nil || !found {
		t.Fatalf("change #6: %v", err)
	}
	if c.Description == nil || c.Told == nil || c.Branch != "badge" {
		t.Errorf("a writer lost another's field: %+v", c)
	}
	listed, err := ListHQChanges(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != rounds+1 {
		t.Errorf("ledger holds %d changes, want %d", len(listed), rounds+1)
	}
}

// TestHQChangeLedger_HoldIsOneAtATime: a describe holds its change across its
// HQ calls; a pass that finds it held leaves it, told by whom, and a describe
// that finds a pass holding it waits for the pass to let go. Holding one
// change never holds another.
func TestHQChangeLedger_HoldIsOneAtATime(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ctx := context.Background()
	release, err := HoldHQChange(ctx, stateDir, "app-1", 6, HQChangeHeldByDescribe)
	if err != nil {
		t.Fatal(err)
	}
	var held *HQChangeHeldError
	if _, err := HoldHQChange(ctx, stateDir, "app-1", 6, HQChangeHeldByPass); !errors.As(err, &held) || held.By != HQChangeHeldByDescribe {
		t.Errorf("a pass meeting a describe's hold = %v, want held by the describe", err)
	}
	other, err := HoldHQChange(ctx, stateDir, "app-1", 7, HQChangeHeldByDescribe)
	if err != nil {
		t.Errorf("holding #6 held #7: %v", err)
	} else {
		other()
	}
	// A write of the held change is not a hold: it goes through.
	if err := RecordHQChange(stateDir, HQChange{AppID: "app-1", Repos: []string{"appsdev"}, Number: 6, Branch: "badge"}); err != nil {
		t.Errorf("a write while the change is held: %v", err)
	}
	release()
	pass, err := HoldHQChange(ctx, stateDir, "app-1", 6, HQChangeHeldByPass)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() {
		again, err := HoldHQChange(ctx, stateDir, "app-1", 6, HQChangeHeldByDescribe)
		if err == nil {
			again()
		}
		got <- err
	}()
	pass()
	if err := <-got; err != nil {
		t.Fatalf("a describe that waits for the pass to let go: %v", err)
	}
}
