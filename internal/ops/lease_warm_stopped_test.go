package ops

import (
	"context"
	"testing"
	"time"
)

// witness: internal/ops/lease_warm.go | 	waitCtx, cancel := w.untilStopped(ctx) → 	waitCtx, cancel := context.WithCancel(ctx)
// witness: internal/ops/lease_reroute.go | 	wctx, cancelWait := w.untilStopped(gone) → 	wctx, cancelWait := context.WithCancel(gone)
func TestLeaseWarm_LPWarmStopped_WorkNotBegunGivesUpOnceZcpStops(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// begin starts the background work and returns what runs it.
		begin func(t *testing.T, wf *warmFixture) func()
	}{
		{name: "a top-up waiting for the pool's warm lock", begin: func(t *testing.T, wf *warmFixture) func() {
			t.Helper()
			// Another zcp's top-up holds the pool's warm lock.
			unlock, err := lockPoolWarm(context.Background(), wf.stateDir, testPoolHost, 0)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(unlock)
			wf.collect = true
			wf.acquire(t, "feat-a")
			return func() { wf.runSpawned() }
		}},
		{name: "a replacement waiting for the removed container to leave", begin: func(t *testing.T, wf *warmFixture) func() {
			t.Helper()
			rp, err := resolvePool(context.Background(), wf.deps, testPoolHost)
			if err != nil {
				t.Fatal(err)
			}
			// c-3 never leaves the pool's listing.
			return func() { wf.deps.Warm.replaceRemoved(context.Background(), wf.deps, rp, "c-3") }
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			orch := newWarmOrch(4)
			orch.add(3, "", true, false, 1)
			wf := newWarmFixture(t, orch)
			stopped := make(chan struct{})
			wf.deps.Warm.Stopped = stopped
			run := tt.begin(t, wf)

			close(stopped)
			ended := make(chan struct{})
			go func() {
				run()
				close(ended)
			}()
			select {
			case <-ended:
			case <-time.After(5 * time.Second):
				t.Fatal("the background work went on waiting after zcp stopped")
			}
			if _, _, creates := orch.log(); len(creates) != 0 {
				t.Errorf("creates = %v, want none once zcp stopped", creates)
			}
		})
	}
}
