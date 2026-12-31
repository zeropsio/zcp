package ops

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// witness: internal/ops/lease.go | !remembered && state == LeaseStateLost && current.ReturningAt != "" → !remembered && state == LeaseStateReleased && current.ReturningAt != ""
// witness: internal/ops/lease_group.go | case LeaseStateReleased: → case "ended":
// witness: internal/ops/lease_release_refusal.go | return LeaseOutcomeReturned → return LeaseOutcomeReset
func TestLeaseRelease_LPReturnCut_TheNextHolderDoesNotTurnAReturnIntoALoss(t *testing.T) {
	t.Parallel()
	t.Run("crew", func(t *testing.T) {
		t.Parallel()
		orch := newWarmOrch(4)
		wf := newWarmFixture(t, orch)
		wf.hold(t, 3, true)
		rec, err := loadLeaseRecord(wf.stateDir, "devpool-3")
		if err != nil {
			t.Fatal(err)
		}
		rec.HolderID = strings.Repeat("a", 32)
		rec.ReturningAt = "2026-10-24T09:00:00Z"
		if err := writeLeaseRecord(wf.stateDir, rec); err != nil {
			t.Fatal(err)
		}
		if _, err := orch.Release(t.Context(), rec.ContainerID, rec.Lease, true); err != nil {
			t.Fatal(err)
		}
		next, err := LeaseAcquireForMate(t.Context(), wf.deps, testPoolHost, testRepo, "b3", time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		records, err := readLeaseRecords(wf.stateDir)
		if err != nil || len(records) != 1 || len(next.Leases) != 1 || records[0].alias() != rec.alias() || records[0].HolderID == rec.HolderID || len(readEndedLeases(wf.stateDir)) != 1 {
			t.Fatalf("want one new holding and one end: %v", err)
		}
	})
	for _, road := range []string{"reset", "warm removal", "no snapshot", "group", "local reuse"} {
		t.Run(road, func(t *testing.T) {
			t.Parallel()
			orch := newWarmOrch(4)
			wf := newWarmFixture(t, orch)
			wf.hold(t, 3, road != "warm removal")
			switch road {
			case "reset":
				wf.deps.Warm = nil
			case "no snapshot":
				orch.find("c-3").snapshots = 0
			}
			dir := endedLeaseDir(wf.stateDir)
			if err := os.WriteFile(dir, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if road == "group" {
				views, err := LeaseReleaseGroup(t.Context(), wf.deps, testRepo, "b3", true)
				if err == nil && (len(views) != 1 || views[0].Error == "") {
					t.Fatal("the group did not report the failed end write")
				}
			} else if _, err := LeaseRelease(t.Context(), wf.deps, "devpool-3", true); err == nil {
				t.Fatal("the release did not report the failed end write")
			}
			if err := os.Remove(dir); err != nil {
				t.Fatal(err)
			}
			box := orch.find("c-3")
			if box.lease != "" {
				t.Fatal("the return never reached the pool")
			}
			if road == "local reuse" {
				next := wf.acquire(t, "other")
				if next.Alias != "devpool-3" {
					t.Fatal("the pool did not reuse the slot")
				}
				if _, err := LeaseRelease(t.Context(), wf.deps, next.Alias, true); err == nil {
					t.Fatal("a late release took the next holding")
				}
				ends := readEndedLeases(wf.stateDir)
				if len(ends) != 1 || ends[0].State != LeaseStateReleased || ends[0].Branch != "b3" {
					t.Fatal("the new acquisition lost the earlier return")
				}
				return
			}
			box.lease, box.c.LockState, box.c.Status = "next", leaseLockReserved, platform.SwarmContainerActive
			views, err := LeaseList(t.Context(), wf.deps, testPoolHost)
			if err != nil || len(views) == 0 || views[0].State != LeaseStateReleased {
				t.Fatalf("status after the cut = %v, %v, want released", views, err)
			}
			for range 2 {
				v, err := LeaseRelease(t.Context(), wf.deps, "devpool-3", false)
				if v.ReleaseOutcome() != "returned" {
					t.Errorf("recovered %s reported as %s", road, v.ReleaseOutcome())
				}
				if err != nil || v.State != LeaseStateReleased || !strings.Contains(v.Note, "released already") {
					t.Fatalf("after the cut = %s (%s), %v, want released", v.State, v.Note, err)
				}
			}
			ends := readEndedLeases(wf.stateDir)
			if len(ends) != 1 || ends[0].State != LeaseStateReleased || box.lease != "next" {
				t.Fatal("want one release and the next holder untouched")
			}
		})
	}
}

// witness: internal/ops/lease_return.go | setLeaseReturn(d.StateDir, rec, ""); clearErr → setLeaseReturn(d.StateDir, rec, at); clearErr
func TestLeaseRelease_LPReturnRefused_WorkContinuesAndALaterLossIsLost(t *testing.T) {
	t.Parallel()
	for _, answer := range []string{"refused", "still ours", "unanswered", "retry", "gone", "replaced"} {
		t.Run(answer, func(t *testing.T) {
			t.Parallel()
			of := newOwnFixture(t)
			of.acquire(t, groupHQPool)
			rec, err := loadLeaseRecord(of.stateDir, ownHQAlias)
			if err != nil {
				t.Fatal(err)
			}
			if answer == "replaced" {
				next := rec
				next.AcquiredAt = "2099-01-01T00:00:00Z"
				if err := writeLeaseRecord(of.stateDir, next); err != nil {
					t.Fatal(err)
				}
				if _, err := releaseLease(t.Context(), of.deps, rec, rec.alias(), true); err == nil || len(of.hq.releaseLog()) != 0 {
					t.Fatal("a stale acquisition reset the next copy")
				}
				return
			}
			of.hq.releaseErr = errors.New("connection closed")
			of.routeHQ(hookOrch{poolOrch: of.hq, before: func(call string) {
				if call != "release" {
					return
				}
				if answer == "still ours" && leaseKeyLocksHeld {
					if v := hqView(t, of.deps); !v.Unverified {
						t.Error("a concurrent read resumed a copy during its reset")
					}
				}
				switch answer {
				case "refused":
					of.hq.releaseErr = &platform.SwarmError{Status: 409, Reason: "container-busy"}
				case "unanswered", "retry":
					of.hq.renewErr = errors.New("no answer")
				case "gone":
					of.hq.takeOver(ownHQContainer)
				}
			}})
			v, err := LeaseRelease(t.Context(), of.deps, ownHQAlias, true)
			if answer == "gone" {
				if err != nil || v.State != LeaseStateReleased {
					t.Fatalf("return after a lost reply = %s, %v", v.State, err)
				}
				return
			}
			if err == nil {
				t.Fatal("the return was reported complete")
			}
			if answer == "unanswered" || answer == "retry" {
				pending, err := loadLeaseRecord(of.stateDir, ownHQAlias)
				if err != nil || pending.ReturningAt == "" {
					t.Fatal("an unanswered renew lost the intention")
				}
				of.hq.renewErr = nil
				if answer == "retry" {
					of.routeHQ(of.hq)
					of.hq.releaseErr = nil
					if v, err := LeaseRelease(t.Context(), of.deps, ownHQAlias, true); err != nil || v.State != LeaseStateReleased {
						t.Fatalf("retry = %s, %v", v.State, err)
					}
					return
				}
				if v := hqView(t, of.deps); v.Unverified || (v.State != LeaseStateHeld && v.State != LeaseStateUnmounted) {
					t.Fatalf("continued work = %s, want verified ownership", v.State)
				}
			}
			of.hq.takeOver(ownHQContainer)
			v, err = LeaseRelease(t.Context(), of.deps, ownHQAlias, false)
			if err != nil || v.State != LeaseStateLost {
				t.Fatalf("independent loss = %s, %v, want lost", v.State, err)
			}
		})
	}
}
