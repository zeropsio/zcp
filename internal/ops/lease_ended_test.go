package ops

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// LP-RELEASEDAGAIN: a release of a lease zcp released already is done and says
// when and why; another call naming it is refused with the same words.
// witness: internal/ops/lease.go | } else if err := keepEndedLease(stateDir, rec, state); err != nil { → } else if err := error(nil); err != nil {
// witness: internal/ops/dev_server.go | return nil, noLeaseRecord(p.StateDir, p.Hostname) → return nil, verifyDevServerTarget(ctx, client, projectID, p.Hostname)
// witness: internal/ops/lease_ended.go | if _, held, err := readLeaseRecord(stateDir, ended.Alias); held || err != nil { → if _, held, err := readLeaseRecord(stateDir, ended.Alias); held && err != nil {
// witness: internal/ops/lease_ended.go | fmt.Sprintf("%s.%d.json", e.Alias, e.At.UnixNano()) → fmt.Sprintf("%s.%d.json", e.Alias, 0)
// witness: internal/ops/lease_ended.go | 			ended.Why = why → 			_ = why
func TestLeaseRelease_LPReleasedAgain_IsDone(t *testing.T) {
	t.Parallel()
	fx := newLeaseFixture(t)
	fx.swarm.acquired = acquiredAs(3)
	if _, err := LeaseAcquire(context.Background(), fx.deps, testPoolHost, testRepo, "feature"); err != nil {
		t.Fatal(err)
	}
	first, err := LeaseReleaseChange(context.Background(), fx.deps, "devpool-3", LeaseReleaseBy{}, LeaseDiscard{Asked: true, Named: UnreadMark})
	if err != nil {
		t.Fatal(err)
	}
	NameLeaseEnd(fx.stateDir, first.Leases, "the person accepted #12 and its build passed")

	calls := []struct {
		name string
		call func() (LeaseChange, error)
	}{
		{"by alias", func() (LeaseChange, error) {
			return LeaseReleaseChange(context.Background(), fx.deps, "devpool-3", LeaseReleaseBy{}, LeaseDiscard{})
		}},
		{"by branch", func() (LeaseChange, error) {
			return LeaseReleaseGroupChange(context.Background(), fx.deps, "", "feature", LeaseDiscard{}, nil)
		}},
		{"by branch and repository", func() (LeaseChange, error) {
			return LeaseReleaseGroupChange(context.Background(), fx.deps, testRepo, "feature", LeaseDiscard{}, nil)
		}},
	}
	for _, c := range calls {
		change, err := c.call()
		if err != nil || len(change.Leases) != 1 {
			t.Fatalf("%s: %+v, %v, want the one lease answered", c.name, change, err)
		}
		if v := change.Leases[0]; v.State != LeaseStateReleased || !strings.Contains(v.Note, "is released already") || !strings.Contains(v.Note, "the person accepted #12 and its build passed") {
			t.Errorf("%s: view = %+v, want it released, with why", c.name, v)
		}
	}
	if len(fx.swarm.releases) != 1 {
		t.Errorf("releases = %+v, want only the first call's", fx.swarm.releases)
	}

	_, parked := LeasePark(context.Background(), fx.deps, "devpool-3")
	_, served := ExecuteDevServer(context.Background(), fx.deps.SSH, platform.NewMock(), "proj-1", DevServerParams{Action: "status", Hostname: "devpool-3", StateDir: fx.stateDir})
	for name, err := range map[string]error{"a park": parked, "a dev server call": served} {
		var refusal *platform.PlatformError
		if !errors.As(err, &refusal) || !strings.Contains(refusal.Message, "is released already") || !strings.Contains(refusal.Suggestion, "action=acquire pool=devpool branch=feature") {
			t.Errorf("%s of it = %v, want it told released, and how to take a copy again", name, err)
		}
	}
	if _, err := LeaseReleaseChange(context.Background(), fx.deps, "devpool-9", LeaseReleaseBy{}, LeaseDiscard{}); err == nil {
		t.Error("a release of an alias zcp never held answered done")
	}

	// The pool gives the alias out again, to another branch.
	fx.swarm.acquired = acquiredAs(3)
	if _, err := LeaseAcquire(context.Background(), fx.deps, testPoolHost, testRepo, "other"); err != nil {
		t.Fatal(err)
	}
	change, err := LeaseReleaseGroupChange(context.Background(), fx.deps, "", "feature", LeaseDiscard{}, nil)
	if err != nil || len(change.Leases) != 0 || len(change.Ended) != 1 || !strings.Contains(change.Ended[0], "its build passed; the alias is another lease's now") {
		t.Errorf("with the alias another lease's: %+v, %v, want no lease answered and its end named", change, err)
	}
	if _, err := LeaseReleaseChange(context.Background(), fx.deps, "devpool-3", LeaseReleaseBy{Branch: "other"}, LeaseDiscard{Asked: true, Named: UnreadMark}); err != nil {
		t.Fatal(err)
	}
	change, err = LeaseReleaseGroupChange(context.Background(), fx.deps, "", "feature", LeaseDiscard{}, nil)
	if err != nil || len(change.Leases) != 1 || !strings.Contains(change.Leases[0].Note, "its build passed") {
		t.Errorf("after another lease ended under the alias: %+v, %v, want the branch's own end", change, err)
	}
}

// LP-ENDKEPT: a lease released before its record's removal was cut short is
// later told as released, by the drop that removes the record too.
// witness: internal/ops/lease.go | if remembered && state == LeaseStateLost { → if remembered && false {
func TestLeaseDrop_LPEndkept_ACutReleaseStaysARelease(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rec := leaseRecord{PoolHostname: "devpool", StableNumber: 3, ContainerHostname: "node-id-3.runtime.devpool.zerops", Branch: "feature", AcquiredAt: "2026-12-01T10:00:00Z"}
	if err := writeLeaseRecord(stateDir, rec); err != nil {
		t.Fatal(err)
	}
	if err := keepEndedLease(stateDir, rec, LeaseStateReleased); err != nil {
		t.Fatal(err)
	}

	view, err := dropLeaseRecord(stateDir, rec, LeaseStateLost, lostDropNote("its container is gone"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(view.Note, "is released already") {
		t.Errorf("the drop says %q, want the release", view.Note)
	}
	if err := noLeaseRecord(stateDir, rec.alias()); !strings.Contains(err.Error(), "is released already") {
		t.Errorf("a later call is told %q, want the release", err)
	}
	if _, held, err := readLeaseRecord(stateDir, rec.alias()); held || err != nil {
		t.Errorf("the record is still there (%v)", err)
	}

	next := rec
	next.AcquiredAt = "2026-12-02T10:00:00Z"
	if err := writeLeaseRecord(stateDir, next); err != nil {
		t.Fatal(err)
	}
	if _, err := dropLeaseRecord(stateDir, next, LeaseStateLost, ""); err != nil {
		t.Fatal(err)
	}
	if err := noLeaseRecord(stateDir, rec.alias()); !strings.Contains(err.Error(), "ended outside zcp") {
		t.Errorf("the next lease of the alias is told %q, want its own end", err)
	}
}

// LP-ENDSTATE: the drop that finishes a cut release answers a release, not a
// lost lease, in its state as in its words.
// witness: internal/ops/lease.go | v = rec.view(ended.State) → _ = rec.view(ended.State)
func TestLeaseDrop_LPEndState_ACutReleaseAnswersReleased(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rec := leaseRecord{PoolHostname: "devpool", StableNumber: 3, ContainerHostname: "node-id-3.runtime.devpool.zerops", Branch: "feature", AcquiredAt: "2026-12-01T10:00:00Z"}
	if err := writeLeaseRecord(stateDir, rec); err != nil {
		t.Fatal(err)
	}
	if err := keepEndedLease(stateDir, rec, LeaseStateReleased); err != nil {
		t.Fatal(err)
	}
	view, err := dropLeaseRecord(stateDir, rec, LeaseStateLost, lostDropNote("its container is gone"))
	if err != nil {
		t.Fatal(err)
	}
	if view.State != LeaseStateReleased {
		t.Errorf("state = %q beside the note %q, want %q", view.State, view.Note, LeaseStateReleased)
	}
}

// LP-ENDUNSAVED: a drop that cannot write the lease's end keeps its record, so
// a late release never takes the next lease of its alias.
// witness: internal/ops/lease.go | } else if err := keepEndedLease(stateDir, rec, state); err != nil { → } else if err := keepEndedLease(stateDir, rec, state); false {
func TestLeaseDrop_LPEndUnsaved_AnUnsavedEndKeepsTheRecord(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rec := leaseRecord{PoolHostname: "devpool", StableNumber: 3, ContainerHostname: "node-id-3.runtime.devpool.zerops", Branch: "feature", AcquiredAt: "2026-12-01T10:00:00Z"}
	if err := writeLeaseRecord(stateDir, rec); err != nil {
		t.Fatal(err)
	}
	// A file at the folder's name refuses every write into it.
	if err := os.WriteFile(endedLeaseDir(stateDir), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if view, err := dropLeaseRecord(stateDir, rec, LeaseStateReleased, ""); err == nil {
		t.Errorf("drop = %+v, want the failed write of its end", view)
	}
	if _, held, err := readLeaseRecord(stateDir, rec.alias()); !held || err != nil {
		t.Fatalf("record held = %v (%v), want it kept", held, err)
	}

	if err := os.Remove(endedLeaseDir(stateDir)); err != nil {
		t.Fatal(err)
	}
	if _, err := dropLeaseRecord(stateDir, rec, LeaseStateReleased, ""); err != nil {
		t.Fatal(err)
	}
	if _, ok := readEndedLease(stateDir, rec.alias()); !ok {
		t.Error("the drop sent again does not remember the lease")
	}
}

// LP-ENDALIAS: a lease whose alias another lease holds by the time its drop
// comes is remembered as ended, and the other lease's record stays.
// witness: internal/ops/lease.go | held && next.AcquiredAt != rec.AcquiredAt && → held && next.AcquiredAt == "" &&
func TestLeaseDrop_LPEndAlias_AnAliasGivenOutAgainRemembersTheFirst(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	first := leaseRecord{PoolHostname: "devpool", StableNumber: 3, ContainerHostname: "node-id-3.runtime.devpool.zerops", Lease: "first", Branch: "feature", AcquiredAt: "2026-12-01T10:00:00Z"}
	next := first
	next.Lease, next.Branch, next.AcquiredAt = "next", "other", "2026-12-01T10:00:05Z"
	if err := writeLeaseRecord(stateDir, next); err != nil {
		t.Fatal(err)
	}
	if _, err := dropLeaseRecord(stateDir, first, LeaseStateReleased, ""); err != nil {
		t.Fatal(err)
	}
	if _, held, err := readLeaseRecord(stateDir, next.alias()); !held || err != nil {
		t.Fatalf("the next lease's record held = %v (%v), want it kept", held, err)
	}
	// A conversation resumed since then has no acquire time to say.
	if err := (LeaseReleaseBy{}).refuse(stateDir, next, true); err == nil {
		t.Error("a late release of the first lease took the next one")
	}
	if err := (LeaseReleaseBy{AcquiredAt: next.AcquiredAt}).refuse(stateDir, next, true); err != nil {
		t.Errorf("a release by the session that took it = %v, want it let through", err)
	}
}

// LP-ENDONCE: a second drop of a lease remembered as ended adds no other end,
// also once another lease has its alias.
// witness: internal/ops/lease.go | held && next.AcquiredAt != rec.AcquiredAt && !remembered { → held && next.AcquiredAt != rec.AcquiredAt {
func TestLeaseDrop_LPEndOnce_OneEndPerLease(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	first := leaseRecord{PoolHostname: "devpool", StableNumber: 3, ContainerHostname: "node-id-3.runtime.devpool.zerops", Lease: "first", Branch: "feature", AcquiredAt: "2026-12-01T10:00:00Z"}
	next := first
	next.Lease, next.Branch, next.AcquiredAt = "next", "other", "2026-12-01T10:00:05Z"
	if err := writeLeaseRecord(stateDir, next); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{LeaseStateReleased, LeaseStateLost} {
		if _, err := dropLeaseRecord(stateDir, first, state, ""); err != nil {
			t.Fatal(err)
		}
	}
	if ends := readEndedLeases(stateDir); len(ends) != 1 || ends[0].State != LeaseStateReleased {
		t.Errorf("ends = %+v, want the release alone", ends)
	}
}

// LP-ENDEDFIRST: a drop cut short leaves the lease's end written beside its
// record: the lease can still be released, and a late release never takes the
// next lease of its alias.
// witness: internal/ops/lease_ended.go | e.Alias == alias && e.AcquiredAt != rec.AcquiredAt → e.Alias == alias
func TestLeaseRelease_LPEndedFirst_ACutDropIsRemembered(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root removes from every folder")
	}
	fx := newLeaseFixture(t)
	acquire := func(branch string) LeaseView {
		t.Helper()
		fx.swarm.acquired = acquiredAs(3)
		view, err := LeaseAcquire(context.Background(), fx.deps, testPoolHost, testRepo, branch)
		if err != nil {
			t.Fatal(err)
		}
		return view
	}
	first := acquire("feature")
	rec, err := loadLeaseRecord(fx.stateDir, "devpool-3")
	if err != nil {
		t.Fatal(err)
	}

	// The removal of the record fails, as a kill right before it leaves things.
	dir := leaseDir(fx.stateDir)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if _, err := dropLeaseRecord(fx.stateDir, rec, LeaseStateReleased, ""); err == nil {
		t.Fatal("the record was removed from a folder nobody may write")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if ended, ok := readEndedLease(fx.stateDir, "devpool-3"); !ok || ended.AcquiredAt != first.AcquiredAt {
		t.Fatalf("ended lease = %+v, %v, want the end written before the record goes", ended, ok)
	}
	if err := (LeaseReleaseBy{}).refuse(fx.stateDir, rec, true); err != nil {
		t.Errorf("a release of the lease still recorded = %v, want it let through", err)
	}

	// The alias goes to another lease; the first one's release comes late.
	if err := os.Remove(filepath.Join(dir, "devpool-3.json")); err != nil {
		t.Fatal(err)
	}
	next := rec
	next.Branch, next.AcquiredAt = "other", "2099-01-01T00:00:00Z"
	if err := writeLeaseRecord(fx.stateDir, next); err != nil {
		t.Fatal(err)
	}
	for name, by := range map[string]LeaseReleaseBy{"by the alias alone": {}, "by the session that took it": {AcquiredAt: first.AcquiredAt}} {
		if err := by.refuse(fx.stateDir, next, true); err == nil || !strings.Contains(err.Error(), "(branch feature) is released already") {
			t.Errorf("a late release %s = %v, want it refused, naming the ended lease", name, err)
		}
	}
}
