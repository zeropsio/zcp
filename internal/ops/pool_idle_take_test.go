package ops

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
)

// leavingOrch is a pool whose removed container leaves the listing only
// before the second acquire after its removal, as the orchestrator's does
// seconds later.
type leavingOrch struct {
	*warmOrch

	seen bool
	stay bool
}

func (o *leavingOrch) Acquire(ctx context.Context, req platform.SwarmAcquireRequest) (platform.SwarmAcquired, error) {
	o.mu.Lock()
	kept := o.boxes[:0:0]
	for _, b := range o.boxes {
		if b.c.LockState != swarmLockDeleting || !o.seen || o.stay {
			kept = append(kept, b)
		}
		o.seen = o.seen || b.c.LockState == swarmLockDeleting
	}
	o.boxes = kept
	o.mu.Unlock()
	return o.warmOrch.Acquire(ctx, req)
}

// witness: internal/ops/pool_idle_take.go | return livenessOf(v).idle(since.Add(leaseIdleAfter)) && releasable(v) && noStash(ctx, d, rec) → return releasable(v)
func TestLeaseAcquire_LPFullTake_ReleasesOnlyAnIdleChangesCopies(t *testing.T) {
	t.Parallel()
	const app = "https://hq.example.test/git/org/app/"
	days := func(n float64) time.Time { return idleNow.Add(-time.Duration(n * 24 * float64(time.Hour))) }
	for _, tt := range []struct {
		name string
		// The idle candidate's facts, as its checkout answers them.
		changed     time.Time
		files       []string
		unpushed    int
		connections int
		stash       string
		unread      bool
		talks       bool
		unknown     bool
		sibling     time.Time
		holder      string
		take        bool
	}{
		{name: "idle for days", changed: days(3), take: true},
		{name: "used today", changed: days(0.9)},
		{name: "unsaved file", changed: days(3), files: []string{"?? notes.md"}},
		{name: "unpushed commit", changed: days(3), unpushed: 1},
		{name: "stash", changed: days(3), stash: "3f1c commit\trefs/stash\n"},
		{name: "open preview", changed: days(3), connections: 1},
		{name: "unread", changed: days(3), unread: true},
		{name: "its conversation talks", changed: days(3), talks: true},
		{name: "a zcp that knows no conversations", changed: days(3), unknown: true},
		{name: "the change's other copy is idle too", changed: days(3), sibling: days(2), take: true},
		{name: "the change's other copy is in use", changed: days(3), sibling: days(0.1)},
		{name: "a crew's copy", changed: days(3), holder: "crew-run"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				orch := &leavingOrch{warmOrch: newWarmOrch(2)}
				orch.add(4, leaseLockReserved, true, false, 1) // another holder's
				orch.add(5, leaseLockReserved, true, false, 1).lease = testLease
				wf := newWarmFixture(t, orch.warmOrch)
				wf.servePorts(previewPorts)
				wf.deps.Swarm = func(string, string) SwarmAPI { return orch }
				wf.deps.Now = func() time.Time { return idleNow }
				wf.deps.MateEnabled, wf.deps.Env = true, mateLiveEnv
				wf.deps.HQAddress = func() string { return "https://hq.example.test" }
				hold := func(number int64, pool, repo, branch, holder string) {
					rec := leaseRecord{PoolHostname: pool, PoolServiceID: "svc-pool", ContainerID: "c-5", ContainerNumber: number,
						ContainerHostname: nodeHostname(number), Lease: testLease, Branch: branch, Repo: app + repo, HolderID: holder,
						HQ: &hq.RepoRef{AppID: "app", Repo: repo}, AcquiredAt: days(5).Format(time.RFC3339)}
					if err := writeLeaseRecord(wf.stateDir, rec); err != nil {
						t.Fatal(err)
					}
				}
				hold(5, testPoolHost, "web", "office-hours", tt.holder)
				if !tt.sibling.IsZero() {
					hold(9, "apipool", "api", "office-hours", "")
				}
				if !tt.unknown {
					wf.deps.ConversationsSilent = func(lease LeaseTargetInfo, since time.Time) bool {
						return !tt.talks && lease.AcquiredAt != "" && since.Equal(days(1))
					}
				}
				wf.deps.SSH = &ctxSSH{fn: func(_ context.Context, host, command string) ([]byte, error) {
					changed := tt.changed
					if host == "apipool-9" {
						changed = tt.sibling
					}
					switch {
					case host != "devpool-5" && host != "apipool-9":
						return nil, nil
					case tt.unread:
						return nil, errors.New("checkout unavailable")
					case command == leaseActivityCommand():
						return []byte(idleAnswer(changed, tt.files, tt.unpushed, time.Time{}, tt.connections)), nil
					case command == leaseStashCommand():
						return []byte(tt.stash), nil
					case command == leaseUnpushedCommand():
						return []byte("0"), nil
					}
					return nil, nil
				}}

				out, err := LeaseAcquireStart(t.Context(), wf.deps, []string{testPoolHost}, testRepo, "new-work", "", LeaseStartRequest{})

				_, deletes, _ := orch.log()
				if !tt.take {
					var full *LeasePoolFullError
					if !errors.As(err, &full) || len(deletes) != 0 || len(out.Took) != 0 {
						t.Fatalf("acquire = %+v, %v with deletes %+v, want the refusal with nothing released", out, err, deletes)
					}
					return
				}
				if err != nil {
					t.Fatalf("acquire: %v", err)
				}
				if len(out.Leases) != 1 || out.Leases[0].Branch != "new-work" || len(deletes) != 1 {
					t.Fatalf("leases = %+v with deletes %+v, want one of new-work in the released copy's place", out.Leases, deletes)
				}
				if len(out.Took) != 1 || out.Took[0].Idle != "3 d" || out.Took[0].Work != "office-hours" || strings.Join(out.Took[0].Aliases(), " ") != "devpool-5" {
					t.Errorf("took = %+v, want office-hours' devpool-5, idle for 3 d", out.Took)
				}
				if err := EndedLeaseRefusal(wf.stateDir, "devpool-5"); err == nil || !strings.Contains(err.Error(), "pool devpool was full and nobody had used the copy for 3 d") {
					t.Errorf("a later call on devpool-5 is told %v, want why it ended", err)
				}
			})
		})
	}
	t.Run("full among several pools", func(t *testing.T) {
		t.Parallel()
		full := &LeasePoolFullError{PlatformError: platform.NewPlatformError(platform.ErrAPIError, "The pool web is full", "")}
		err := groupRefusal(t.Context(), LeaseDeps{}, []*groupMember{{err: full}, {err: errors.New("the pool api is down")}})
		var kept *LeasePoolFullError
		if !errors.As(err, &kept) || !strings.Contains(kept.Message, "api is down") {
			t.Errorf("refusal = %v, want the full pool's with the other pool's failure", err)
		}
	})
}

// witness: internal/ops/lease_warm.go | se.Reason == platform.SwarmReasonAllReserved && removalRunning(ctx, d, rp) → false
func TestLeaseAcquire_LPFullGoing_TakesTheRemovedContainersPlace(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		stay bool
	}{{name: "it leaves"}, {name: "it stays", stay: true}} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				orch := &leavingOrch{warmOrch: newWarmOrch(2), stay: tt.stay}
				orch.add(4, leaseLockReserved, true, false, 1) // another holder's
				orch.add(5, swarmLockDeleting, true, false, 1).c.Status = warmStatusDeleting
				wf := newWarmFixture(t, orch.warmOrch)
				wf.deps.Swarm = func(string, string) SwarmAPI { return orch }

				begun := time.Now()
				view, err := LeaseAcquire(t.Context(), wf.deps, testPoolHost, testRepo, "feat-a")

				if waited := time.Since(begun); waited > leasePreparingWait {
					t.Errorf("the acquire waited %s", waited)
				}
				var full *LeasePoolFullError
				switch {
				case tt.stay && !errors.As(err, &full):
					t.Errorf("acquire = %v, want the full pool's refusal", err)
				case !tt.stay && err != nil:
					t.Errorf("acquire: %v", err)
				case !tt.stay && !strings.Contains(view.Note, "waited 2s"):
					t.Errorf("note %q, want how long the acquire waited", view.Note)
				}
			})
		})
	}
}
