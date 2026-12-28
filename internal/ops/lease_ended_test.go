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
// witness: internal/ops/lease.go | 	keepEndedLease(stateDir, rec, state) → 	_ = keepEndedLease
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
	first, err := LeaseReleaseChange(context.Background(), fx.deps, "devpool-3", LeaseReleaseBy{}, true)
	if err != nil {
		t.Fatal(err)
	}
	NameLeaseEnd(fx.stateDir, first.Leases, "the person accepted #12 and its build passed")

	calls := []struct {
		name string
		call func() (LeaseChange, error)
	}{
		{"by alias", func() (LeaseChange, error) {
			return LeaseReleaseChange(context.Background(), fx.deps, "devpool-3", LeaseReleaseBy{}, false)
		}},
		{"by branch", func() (LeaseChange, error) {
			return LeaseReleaseGroupChange(context.Background(), fx.deps, "", "feature", false)
		}},
		{"by branch and repository", func() (LeaseChange, error) {
			return LeaseReleaseGroupChange(context.Background(), fx.deps, testRepo, "feature", false)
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
	if _, err := LeaseReleaseChange(context.Background(), fx.deps, "devpool-9", LeaseReleaseBy{}, false); err == nil {
		t.Error("a release of an alias zcp never held answered done")
	}

	// The pool gives the alias out again, to another branch.
	fx.swarm.acquired = acquiredAs(3)
	if _, err := LeaseAcquire(context.Background(), fx.deps, testPoolHost, testRepo, "other"); err != nil {
		t.Fatal(err)
	}
	change, err := LeaseReleaseGroupChange(context.Background(), fx.deps, "", "feature", false)
	if err != nil || len(change.Leases) != 0 || len(change.Ended) != 1 || !strings.Contains(change.Ended[0], "its build passed; the alias is another lease's now") {
		t.Errorf("with the alias another lease's: %+v, %v, want no lease answered and its end named", change, err)
	}
	if _, err := LeaseReleaseChange(context.Background(), fx.deps, "devpool-3", LeaseReleaseBy{Branch: "other"}, true); err != nil {
		t.Fatal(err)
	}
	change, err = LeaseReleaseGroupChange(context.Background(), fx.deps, "", "feature", false)
	if err != nil || len(change.Leases) != 1 || !strings.Contains(change.Leases[0].Note, "its build passed") {
		t.Errorf("after another lease ended under the alias: %+v, %v, want the branch's own end", change, err)
	}
}

// LP-ENDKEPT: a lease released before its record's removal was cut short is
// later told as released, by the drop that removes the record too.
// witness: internal/ops/lease.go | ok && state == LeaseStateLost { → ok && false {
func TestLeaseDrop_LPEndkept_ACutReleaseStaysARelease(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rec := leaseRecord{PoolHostname: "devpool", StableNumber: 3, ContainerHostname: "node-id-3.runtime.devpool.zerops", Branch: "feature", AcquiredAt: "2026-12-01T10:00:00Z"}
	if err := writeLeaseRecord(stateDir, rec); err != nil {
		t.Fatal(err)
	}
	keepEndedLease(stateDir, rec, LeaseStateReleased)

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
	if err := (LeaseReleaseBy{}).refuse(fx.stateDir, rec, false); err != nil {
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
		if err := by.refuse(fx.stateDir, next, false); err == nil || !strings.Contains(err.Error(), "(branch feature) is released already") {
			t.Errorf("a late release %s = %v, want it refused, naming the ended lease", name, err)
		}
	}
}
