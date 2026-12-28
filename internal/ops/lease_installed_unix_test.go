//go:build unix

package ops

import (
	"context"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/state"
	"github.com/zeropsio/zcp/internal/state/leases"
)

// TestLeaseAcquire_WhileAnotherInstalls_WaitsForNoneAndSaysSo: the lock is a
// no-op elsewhere, so this holds on Unix alone.
//
// witness: internal/ops/lease_group.go | if m.holdFinishing(d.StateDir, repoURL, branch) { → if m.holdFinishing(d.StateDir, repoURL, branch) || true {
func TestLeaseAcquire_WhileAnotherInstalls_WaitsForNoneAndSaysSo(t *testing.T) {
	t.Parallel()
	gf := newGroupFixture(t)
	if _, err := LeaseAcquire(context.Background(), gf.deps, groupHQPool, testRepo, "feat"); err != nil {
		t.Fatal(err)
	}
	gf.ssh.reset()
	heldCopySays(gf, leaseNotInstalled, nil)
	release, err := leases.TryFinishing(state.At(gf.stateDir), leases.Key{Repo: testRepo, Branch: "feat", Pool: groupHQPool})
	if err != nil {
		t.Fatal(err)
	}
	view, err := LeaseAcquire(context.Background(), gf.deps, groupHQPool, testRepo, "feat")
	if err != nil || !view.Reused || !strings.Contains(view.Note, "still installing") || commandIndex(gf.ssh.commands(), "npm install") >= 0 {
		t.Errorf("acquired %+v (%v), want the held copy and no second install", view, err)
	}
	release()
	view, err = LeaseAcquire(context.Background(), gf.deps, groupHQPool, testRepo, "feat")
	if err != nil || view.Prepare == nil {
		t.Errorf("acquired %+v (%v), want its install once nobody finishes it", view, err)
	}
}
