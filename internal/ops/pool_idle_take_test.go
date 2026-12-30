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

// idlePool is devpool, full with two copies: #4 is another holder's and #5 is
// zcp's own. Its removed container stays listed with stay.
type idlePool struct {
	*warmFixture

	orch *leavingOrch
	// other is #4.
	other *warmBox
}

func newIdlePool(t *testing.T, stay bool) idlePool {
	t.Helper()
	orch := &leavingOrch{warmOrch: newWarmOrch(2), stay: stay}
	other := orch.add(4, leaseLockReserved, true, false, 1)
	orch.add(5, leaseLockReserved, true, false, 1).lease = testLease
	wf := newWarmFixture(t, orch.warmOrch)
	wf.servePorts(previewPorts)
	wf.deps.Swarm = func(string, string) SwarmAPI { return orch }
	wf.deps.Now = func() time.Time { return idleNow }
	wf.deps.MateEnabled, wf.deps.Env = true, mateLiveEnv
	wf.deps.HQAddress = func() string { return "https://hq.example.test" }
	return idlePool{warmFixture: wf, orch: orch, other: other}
}

// hold records container as zcp's lease number in pool, of branch in repo.
func (p idlePool) hold(t *testing.T, number int64, container, pool, repo, branch, holder string) {
	t.Helper()
	rec := leaseRecord{PoolHostname: pool, PoolServiceID: "svc-pool", ContainerID: container, ContainerNumber: number,
		ContainerHostname: nodeHostname(number), Lease: testLease, Branch: branch, Repo: "https://hq.example.test/git/org/app/" + repo, HolderID: holder,
		HQ: &hq.RepoRef{AppID: "app", Repo: repo}, AcquiredAt: daysAgo(5).Format(time.RFC3339)}
	if err := writeLeaseRecord(p.stateDir, rec); err != nil {
		t.Fatal(err)
	}
}

func (p idlePool) acquire(t *testing.T) (LeaseAcquireOutcome, error) {
	t.Helper()
	return LeaseAcquireStart(t.Context(), p.deps, []string{testPoolHost}, testRepo, "new-work", "", LeaseStartRequest{})
}

func daysAgo(n float64) time.Time {
	return idleNow.Add(-time.Duration(n * 24 * float64(time.Hour)))
}

// witness: internal/ops/pool_idle_take.go | return livenessOf(v).idle(since.Add(leaseIdleAfter)) && idleReturnable(v) → return idleReturnable(v)
func TestLeaseAcquire_LPFullTake_ReleasesOnlyAnIdleChangesCopies(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		// The idle candidate's facts, as its checkout answers them.
		changed     time.Time
		files       []string
		unpushed    int
		connections int
		unread      bool
		talks       bool
		unknown     bool
		sibling     time.Time
		holder      string
		take        bool
	}{
		{name: "idle for days", changed: daysAgo(3), take: true},
		{name: "used today", changed: daysAgo(0.9)},
		{name: "unsaved file", changed: daysAgo(3), files: []string{"?? notes.md"}},
		{name: "unpushed commit", changed: daysAgo(3), unpushed: 1},
		{name: "stash", changed: daysAgo(3), files: []string{"@@ stash stash@{0}: WIP on office-hours"}},
		{name: "uploads git ignores", changed: daysAgo(3), files: []string{"@@ tree ", "!! uploads/"}},
		{name: "a database file in a linked worktree", changed: daysAgo(3), files: []string{"@@ tree /var/www/.crew/crew1-menu", "!! dev.db"}},
		{name: "ignored, and an install or a build writes it again", changed: daysAgo(3), take: true, files: []string{
			"@@ tree ", "!! node_modules/", "!! apps/web/node_modules/", "!! next-env.d.ts", "!! .next/", "!! storage/cache/", "!! public/app/",
			"@@ yaml zerops:", "@@ yaml   - setup: app", "@@ yaml     build:", "@@ yaml       cache: [node_modules, storage/cache]", "@@ yaml       deployFiles:", "@@ yaml         - ./public/app/~", "@@ yaml         - ./"}},
		{name: "open preview", changed: daysAgo(3), connections: 1},
		{name: "unread", changed: daysAgo(3), unread: true},
		{name: "its conversation talks", changed: daysAgo(3), talks: true},
		{name: "a zcp that knows no conversations", changed: daysAgo(3), unknown: true},
		{name: "the change's other copy is idle too", changed: daysAgo(3), sibling: daysAgo(2), take: true},
		{name: "the change's other copy is in use", changed: daysAgo(3), sibling: daysAgo(0.1)},
		{name: "a crew's copy", changed: daysAgo(3), holder: "crew-run"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				p := newIdlePool(t, false)
				p.hold(t, 5, "c-5", testPoolHost, "web", "office-hours", tt.holder)
				if !tt.sibling.IsZero() {
					p.hold(t, 9, "c-5", "apipool", "api", "office-hours", "")
				}
				if !tt.unknown {
					p.deps.ConversationsSilent = func(lease LeaseTargetInfo, since time.Time) bool {
						return !tt.talks && lease.AcquiredAt != "" && since.Equal(daysAgo(1))
					}
				}
				p.deps.SSH = &ctxSSH{fn: func(_ context.Context, host, command string) ([]byte, error) {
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
					case command == leaseUnsavedFilesCommand():
						return []byte(strings.Join(tt.files, "\n")), nil
					case command == leaseUnpushedCommand():
						return []byte("0"), nil
					}
					return nil, nil
				}}

				p.deps.SSH = &keptTestSSH{SSHDeployer: p.deps.SSH, root: t.TempDir()}
				out, err := p.acquire(t)

				_, deletes, _ := p.orch.log()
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
				if err := EndedLeaseRefusal(p.stateDir, "devpool-5"); err == nil || !strings.Contains(err.Error(), "pool devpool was full and nobody had used the copy for 3 d") {
					t.Errorf("a later call on devpool-5 is told %v, want why it ended", err)
				}
			})
		})
	}
}

// witness: internal/ops/pool_idle_take.go | || slices.ContainsFunc(took, func(t IdleTake) bool { return t.Pool == full.pool }) { → {
// witness: internal/ops/pool_idle_take.go | t.Work, t.RecoveryNote() → t.Work, ""
func TestLeaseAcquire_LPTakeOnce_APoolStillFullKeepsItsOtherCopies(t *testing.T) {
	const recovery = "Saved upload in kept/copy until Friday"
	refusal := tookNote(errors.New("full"), []IdleTake{{Leases: []LeaseView{{Alias: "devpool-5", Recovery: recovery}}}})
	if !strings.Contains(refusal.Error(), recovery) || strings.Contains(refusal.Error(), "whose work is pushed") {
		t.Errorf("failed acquire: %v", refusal)
	}
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		p := newIdlePool(t, true)
		p.other.lease = testLease
		p.hold(t, 4, "c-4", testPoolHost, "web", "opening-days", "")
		p.hold(t, 5, "c-5", testPoolHost, "web", "office-hours", "")
		p.deps.ConversationsSilent = func(LeaseTargetInfo, time.Time) bool { return true }
		p.deps.SSH = &ctxSSH{fn: func(_ context.Context, _, command string) ([]byte, error) {
			switch command {
			case leaseActivityCommand():
				return []byte(idleAnswer(daysAgo(3), nil, 0, time.Time{}, 0)), nil
			case leaseUnpushedCommand():
				return []byte("0"), nil
			}
			return nil, nil
		}}

		out, err := p.acquire(t)

		_, deletes, _ := p.orch.log()
		if err == nil || len(deletes) != 1 || len(out.Took) != 1 {
			t.Fatalf("acquire = %+v, %v with deletes %+v, want the refusal with one change released", out, err, deletes)
		}
		for _, want := range []string{"devpool is full", "this call released the idle " + out.Took[0].Aliases()[0]} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("refusal %q lacks %q", err, want)
			}
		}
	})
}

// witness: internal/ops/lease_group.go | onlyFull = onlyFull && errors.As(m.err, &full) → _ = m
func TestLeaseAcquire_LPTakeForPlace_AnotherFailureFreesNothing(t *testing.T) {
	t.Parallel()
	full := func(pool string) error {
		return &LeasePoolFullError{PlatformError: platform.NewPlatformError(platform.ErrAPIError, "The pool "+pool+" is full", "")}
	}
	for _, tt := range []struct {
		other error
		says  string
		full  bool
	}{
		{full("api"), "The pool api is full", true},
		{errors.New("the pool api is down"), "api is down", false},
	} {
		err := groupRefusal(t.Context(), LeaseDeps{}, []*groupMember{{err: full("web")}, {err: tt.other}})
		var kept *LeasePoolFullError
		if errors.As(err, &kept) != tt.full || !strings.Contains(err.Error(), tt.says) || !strings.Contains(err.Error(), "The pool web is full") {
			t.Errorf("web full and %q: refusal = %v (a copy may be released for it: %v), want %v", tt.other, err, kept != nil, tt.full)
		}
	}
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
