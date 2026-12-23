package ops

import (
	"context"
	"errors"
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
