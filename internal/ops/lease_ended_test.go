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
// witness: internal/ops/lease_ended.go | 			ended.Why = why → 			_ = why
func TestLeaseRelease_LPReleasedAgain_IsDone(t *testing.T) {
	t.Parallel()
	fx := newLeaseFixture(t)
	fx.swarm.acquired = acquiredAs(3)
	if _, err := LeaseAcquire(context.Background(), fx.deps, testPoolHost, testRepo, "feature"); err != nil {
		t.Fatal(err)
	}
	first, err := LeaseReleaseChange(context.Background(), fx.deps, "devpool-3", true)
	if err != nil {
		t.Fatal(err)
	}
	NameLeaseEnd(fx.stateDir, first.Leases, "the person accepted #12 and its build passed")

	calls := []struct {
		name string
		call func() (LeaseChange, error)
	}{
		{"by alias", func() (LeaseChange, error) {
			return LeaseReleaseChange(context.Background(), fx.deps, "devpool-3", false)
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

	_, err = LeasePark(context.Background(), fx.deps, "devpool-3")
	var refusal *platform.PlatformError
	if !errors.As(err, &refusal) || !strings.Contains(refusal.Message, "is released already") || !strings.Contains(refusal.Suggestion, "action=acquire pool=devpool branch=feature") {
		t.Errorf("a park of it = %v, want it told released, and how to take a copy again", err)
	}
	if _, err := LeaseReleaseChange(context.Background(), fx.deps, "devpool-9", false); err == nil {
		t.Error("a release of an alias zcp never held answered done")
	}
}
