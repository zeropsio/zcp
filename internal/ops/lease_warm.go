package ops

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/state/leases"
	"github.com/zeropsio/zcp/internal/topology"
)

// Each pool keeps a warm container, one an acquire takes at once where a
// create takes about 16 s on a container pool and minutes on a VM pool. Warm
// containers come from the orchestrator's create — never from minContainers,
// whose containers have no primary snapshot and cannot be reset (DP-15) — and
// from releases: a release keeps its container, reset, while the pool has
// fewer warm containers besides it than its target and the container runs the
// pool's current version — and, in a pool serving previews, while a container
// can still be created after it, since its reset takes it off the pool's
// routes until a create re-renders them (lease_reroute.go, DP-28); otherwise
// it removes the container with its own lease, so free containers never pile
// up, an outdated version leaves the pool, and a full pool's next acquire
// creates a routed container. After an acquire or a release zcp tops the pool up through the
// orchestrator's create, in the background. The keep-or-remove decision and
// the top-up take one flock per pool and read the pool inside it; deciders
// outside it (another container's zcp, another consumer) can overshoot the
// target by one, which a later release removes. zcp deletes only the container
// it is releasing, with that lease, and the free warm container an unpark
// replaces (lease_reroute.go, DP-28) — never a batch, never force, never by
// lowering maxContainers (docs/spec-workflows.md §8 DP-27). Each warm
// container gets the pool's repository cloned into it (lease_warm_clone.go,
// DP-32).

// LeaseWarmTarget is how many warm containers each pool keeps (the owner's
// answer: one per pool).
const LeaseWarmTarget = 1

// leaseWarmLockWait is how long a release waits for its pool's warm lock — a
// concurrent release's reset takes 7–13 s, its removal waits out another
// removal for up to leaseRemovalTries × leaseRemovalRetry before that reset,
// a create takes about 16 s on a container pool — before it keeps its
// container with a plain reset.
const leaseWarmLockWait = 45 * time.Second

// A removal the platform refuses because another removal of the pool's
// containers is still running ("retry in a moment", RemovalInProgress) clears
// once that one ends, ~7–9 s after it began (lease_reroute.go): a release
// tries it again every leaseRemovalRetry, at most leaseRemovalTries more
// times (~30 s), before it falls back to the reset release — which in a full
// pool serving previews leaves the next lease on the container a preview
// answering 502 (DP-28; live 2026-10-26, a release right after another of the
// same pool, twice).
const (
	leaseRemovalRetry = 3 * time.Second
	leaseRemovalTries = 10
)

// An acquire refused while the pool creates or removes a container is retried
// every leasePreparingRetry, for up to leasePreparingWait, or to the acquire's
// own deadline while a VM pool creates one (acquireWaitsFor).
const (
	leasePreparingRetry = 2 * time.Second
	leasePreparingWait  = time.Minute
)

// leaseWarmDir is where each pool's last warm outcome is kept, apart from the
// lease records (<stateDir>/warm/<pool>.json).
const leaseWarmDir = "warm"

// What zcp last did to keep a pool's warm containers (LeaseWarmOutcome.Outcome).
const (
	// LeaseWarmCreating: a create is running in the background.
	LeaseWarmCreating = "creating"
	// LeaseWarmCreated: the orchestrator created Count containers; an acquire
	// may have taken one before zcp could count it.
	LeaseWarmCreated = "created"
	// LeaseWarmReady: the pool had its warm containers; nothing was created.
	LeaseWarmReady = "ready"
	// LeaseWarmFull: nothing was created, the pool holds its maximum.
	LeaseWarmFull = "full"
	// LeaseWarmFailed: the create failed; Note says why.
	LeaseWarmFailed = "failed"
	// LeaseWarmUnread: the pool could not be read, so nothing was created.
	LeaseWarmUnread = "unread"
)

// LeaseWarm is the warm-container policy of the lease tool. A LeaseDeps
// without one (nil) keeps no warm container: every release resets its
// container and nothing is created — the envelope's lease reader, the scale
// gate and the verify check read pools only.
type LeaseWarm struct {
	// Target is how many warm containers each pool keeps (LeaseWarmTarget);
	// 0 removes every released container.
	Target int
	// Go runs a background create; nil runs it on a goroutine of its own.
	Go func(func())
	// Stopped closes when Go's owner stops: background work that has not
	// begun its create gives up then (a wait for the pool's warm lock, the
	// wait for a removed container to leave), and work already creating
	// ends within its own bound. nil never closes.
	Stopped <-chan struct{}
	// LockWait bounds a release's wait for its pool's warm lock; zero means
	// leaseWarmLockWait.
	LockWait time.Duration
	// LaunchRetry is the pause before a warm clone's launch is tried again
	// after ssh itself failed; zero means leaseWarmLaunchRetry.
	LaunchRetry time.Duration
	// RemovalRetry is the pause before a removal the platform refused while
	// another removal of the pool's containers was still running is tried
	// again; zero means leaseRemovalRetry.
	RemovalRetry time.Duration
}

func (w *LeaseWarm) spawn(fn func()) {
	if w.Go != nil {
		w.Go(fn)
		return
	}
	go fn()
}

// untilStopped is ctx, ended too once Go's owner stops (Stopped): the
// context of background work's wait before its create begins.
func (w *LeaseWarm) untilStopped(ctx context.Context) (context.Context, context.CancelFunc) {
	waitCtx, cancel := context.WithCancel(ctx)
	if w.Stopped != nil {
		go func() {
			select {
			case <-w.Stopped:
				cancel()
			case <-waitCtx.Done():
			}
		}()
	}
	return waitCtx, cancel
}

// stopped reports whether Go's owner has stopped.
func (w *LeaseWarm) stopped() bool {
	select {
	case <-w.Stopped:
		return true
	default:
		return false
	}
}

// lockAfterWait takes the pool's warm lock for background work, waiting up
// to wait; nothing (nil) once the owner stops before the work began.
func (w *LeaseWarm) lockAfterWait(ctx context.Context, stateDir, pool string, wait time.Duration) func() {
	waitCtx, cancel := w.untilStopped(ctx)
	defer cancel()
	unlock, err := lockPoolWarm(waitCtx, stateDir, pool, wait)
	if err != nil {
		return nil
	}
	if w.stopped() {
		unlock()
		return nil
	}
	return unlock
}

// LeaseWarmOutcome is what zcp last did to keep a pool's warm containers,
// kept per pool and reported by status, so a create that failed in the
// background is never invisible.
type LeaseWarmOutcome struct {
	At      string `json:"at"`              // when, RFC 3339
	Outcome string `json:"outcome"`         // LeaseWarmCreating, LeaseWarmCreated, ...
	Count   int    `json:"count,omitempty"` // containers being created, or created
	Note    string `json:"note,omitempty"`
}

// LeasePoolWarm is one pool's warm containers as a status read them.
type LeasePoolWarm struct {
	Pool   string `json:"pool"`
	Target int    `json:"target"`
	// Ready is the pool's warm containers, counted by id; nil when they could
	// not be counted (Note says why), never a guessed 0.
	Ready *int `json:"ready,omitempty"`
	// Preparing is what a create zcp started is making now.
	Preparing int `json:"preparing,omitempty"`
	// Last is what zcp last did for the pool; nil when it never did anything.
	Last *LeaseWarmOutcome `json:"last,omitempty"`
	// Clone is what zcp last did to clone the pool's repository into a warm
	// container (DP-32); nil when it never did.
	Clone *LeaseWarmClone `json:"clone,omitempty"`
	// Supervisor is how zcp's last renewal of a warm container's supervisor
	// ended: "older" with the failure in its note, so that a warm container
	// left on an older one is never silent. It is nil when there was none.
	Supervisor *LeaseWarmOutcome `json:"supervisor,omitempty"`
	Note       string            `json:"note,omitempty"`
}

// Notes a release or an acquire carries.
const (
	keptWarmNote      = "kept as the pool's warm container (released with a reset)"
	warmPreparingNote = "a warm container is being prepared for the pool's next acquire (zerops_lease action=status reports it)"
	// leasePreparingSuggestion is what to do about an acquire still refused
	// containers-preparing once zcp stopped retrying.
	leasePreparingSuggestion = "A container is still being created: the pool's warm container, which zcp creates after an acquire or a release, or one another consumer of the pool asked for. " +
		"zcp retried the acquire for a minute (on a VM pool, to the acquire's own deadline) and reserved nothing; acquire again once it exists — zerops_lease action=status shows the pool's warm containers"
)

// errWarmLockBusy: another zcp call holds the pool's warm lock.
var errWarmLockBusy = errors.New("another zcp call holds the pool's warm lock")

// warmLockPath is the pool's warm lock, beside the per-key acquire locks.
func warmLockPath(stateDir, pool string) string {
	return filepath.Join(stateDir, leaseLocksDir, "warm-"+pool+".lock")
}

// lockPoolWarm takes the pool's warm lock (lockLeaseKey: a flock, across this
// process's calls and every zcp process of the container alike), waiting up
// to wait — 0 tries once — and errWarmLockBusy when it stays held. The caller
// MUST call the returned release function.
func lockPoolWarm(ctx context.Context, stateDir, pool string, wait time.Duration) (func(), error) {
	if stateDir == "" {
		return nil, errors.New("lock pool warm: no state directory")
	}
	if !isLeaseAliasShape(pool + "-0") {
		return nil, fmt.Errorf("lock pool warm: %q is not a pool hostname", pool)
	}
	if err := os.MkdirAll(filepath.Join(stateDir, leaseLocksDir), 0o700); err != nil {
		return nil, fmt.Errorf("create lease lock directory: %w", err)
	}
	lctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	unlock, err := lockLeaseKey(lctx, warmLockPath(stateDir, pool))
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return nil, errWarmLockBusy
		}
		return nil, fmt.Errorf("lock pool %s warm: %w", pool, err)
	}
	return unlock, nil
}

func warmOutcomePath(stateDir, pool string) string {
	return filepath.Join(stateDir, leaseWarmDir, pool+".json")
}

// writeWarmOutcome keeps the pool's last outcome, atomically.
func writeWarmOutcome(stateDir, pool string, o LeaseWarmOutcome) error {
	if stateDir == "" || !isLeaseAliasShape(pool+"-0") {
		return fmt.Errorf("warm outcome of %q: no state directory or not a pool hostname", pool)
	}
	dir := filepath.Join(stateDir, leaseWarmDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	data, err := json.Marshal(o)
	if err != nil {
		return fmt.Errorf("marshal warm outcome: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".warm-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp: %w", err)
	}
	defer os.Remove(tmp.Name()) // best effort: already gone after a successful rename
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write warm outcome: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close warm outcome: %w", err)
	}
	if err := os.Rename(tmp.Name(), warmOutcomePath(stateDir, pool)); err != nil {
		return fmt.Errorf("rename warm outcome: %w", err)
	}
	return nil
}

// readWarmOutcome is the pool's last outcome; nil when there is none or it
// cannot be read.
func readWarmOutcome(stateDir, pool string) *LeaseWarmOutcome {
	if stateDir == "" || !isLeaseAliasShape(pool+"-0") {
		return nil
	}
	raw, err := os.ReadFile(warmOutcomePath(stateDir, pool))
	if err != nil {
		return nil
	}
	var o LeaseWarmOutcome
	if json.Unmarshal(raw, &o) != nil || o.Outcome == "" {
		return nil
	}
	return &o
}

// record keeps what the warm step just did for the pool. A record that cannot
// be written only leaves status without it.
func (w *LeaseWarm) record(d LeaseDeps, pool, outcome string, count int, note string) {
	_ = writeWarmOutcome(d.StateDir, pool, LeaseWarmOutcome{At: d.now().UTC().Format(time.RFC3339), Outcome: outcome, Count: count, Note: note})
}

// warmCandidate is a container that is warm if a read by id finds a snapshot:
// free, ACTIVE, current, clean and reachable.
func warmCandidate(c platform.SwarmContainer) bool {
	return c.LockState == "" && c.Status == platform.SwarmContainerActive && c.Current && !c.Dirty && c.UnreachableSince == ""
}

// isWarm is a container an acquire can take at once and a reset restores: a
// candidate with a snapshot — the platform-made ones of minContainers have
// none and never count.
func isWarm(c platform.SwarmContainer) bool { return warmCandidate(c) && c.Snapshots >= 1 }

// poolWarmRead is a pool as the warm step read it.
type poolWarmRead struct {
	total int // containers in every state, deleting ones included
	ready int // warm containers, the released one aside
	// warm are the ids of the warm containers counted in ready.
	warm []string
	// mine is the released container as listed (nil when it is not), and
	// mineCounted that its snapshots were read by id.
	mine        *platform.SwarmContainer
	mineCounted bool
}

// containerByID reads one container by id within the read budget.
func (d LeaseDeps) containerByID(ctx context.Context, rp *resolvedPool, id string) (platform.SwarmContainer, error) {
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(d.ReadTimeout, leaseReadTimeout))
	defer cancel()
	return rp.api.Container(ctx, id)
}

// readPoolWarm lists the pool and reads its warm candidates by id (lists omit
// snapshots), counting up to need warm containers (0: all of them) — mineID,
// the container being released, aside and read by id for its own snapshots.
// A candidate whose read fails may be warm: while the count is short of need
// (or of all of them) the pool's warm containers are unknown, an error —
// never a guessed count a top-up would create containers beyond the target
// on (DP-27).
func (d LeaseDeps) readPoolWarm(ctx context.Context, rp *resolvedPool, mineID string, need int) (poolWarmRead, error) {
	list, err := d.containers(ctx, rp)
	if err != nil {
		return poolWarmRead{}, err
	}
	read := poolWarmRead{total: len(list)}
	var unread []string
	for _, c := range list {
		if mineID != "" && c.ID == mineID {
			read.mine = &c
			continue
		}
		if !warmCandidate(c) || (need > 0 && read.ready >= need) {
			continue
		}
		got, err := d.containerByID(ctx, rp, c.ID)
		switch {
		case err != nil:
			unread = append(unread, fmt.Sprintf("%s (%s)", leases.Alias(rp.svc.Name, c.Number), errorNote(err)))
		case isWarm(got):
			read.ready++
			read.warm = append(read.warm, c.ID)
		}
	}
	if len(unread) > 0 && (need == 0 || read.ready < need) {
		return poolWarmRead{}, fmt.Errorf("a warm candidate could not be read by id: %s", strings.Join(unread, "; "))
	}
	if read.mine != nil {
		if got, err := d.containerByID(ctx, rp, mineID); err == nil {
			read.mine.Snapshots, read.mineCounted = got.Snapshots, true
		}
	}
	return read, nil
}

// releasedReset: the release handed the container back reset, so it stays in
// the pool (not lost, not deleted, not removed).
func releasedReset(v LeaseView) bool {
	return v.State == LeaseStateReleased && !v.containerDeleted && !v.containerRemoved
}

// keepOrRemove is a reset release under the warm policy, once the guard passed
// (or force) and the pool holds the lease's record: under the pool's warm lock
// it reads the pool, keeps the container with the reset release (reset) when
// the pool has fewer warm containers besides it than the target and it is
// current — unless the pool is full and serves previews (poolFullOfRoutes) —
// and otherwise deletes it with its own lease; then it tops the pool up from
// the same read, or, after a full pool's removal, records that the pool has
// no warm container while it is full. A container without a primary snapshot goes the DP-15
// way first. A delete refused for any reason but a lease the orchestrator no
// longer knows falls back to the reset release — one refused while another
// removal of the pool's containers runs only once its retries ran out
// (removeWithLease); a lock it cannot take in time,
// or a pool it cannot read, keeps the container with the reset release.
func (w *LeaseWarm) keepOrRemove(ctx context.Context, d LeaseDeps, rp *resolvedPool, rec leases.Record, reset func() (LeaseView, error)) (LeaseView, error) {
	unlock, err := lockPoolWarm(ctx, d.StateDir, rp.svc.Name, cmp.Or(w.LockWait, leaseWarmLockWait))
	if err != nil {
		// The wait may outlast the lease; the reset release asks the
		// orchestrator right before it (releaseOnOrchestrator), so a
		// container released outside zcp meanwhile is dropped, never reset.
		why := fmt.Sprintf("the pool's warm container could not be decided (%v)", err)
		if errors.Is(err, errWarmLockBusy) {
			why = "another zcp call was still deciding or creating the pool's warm container"
		}
		return w.keptWithClone(ctx, d, rp, rec, reset, why)
	}
	handed := false
	defer func() {
		if !handed {
			unlock()
		}
	}()
	read, err := d.readPoolWarm(ctx, rp, rec.ContainerID, w.Target)
	if err != nil {
		return w.keptWithClone(ctx, d, rp, rec, reset, "the pool's containers could not be read ("+err.Error()+")")
	}
	view, kept, err := w.decideRelease(ctx, d, rp, rec, read, reset)
	if err != nil {
		return LeaseView{}, err
	}
	// The pool's warm container gets the pool's repository (DP-32): the one
	// just kept, its reset done, or the ones it already had.
	clone := read.warm
	if kept {
		read.ready++
		clone = []string{rec.ContainerID}
	}
	if view.fullPoolMax > 0 {
		// Removed from a full pool: the container being removed still counts
		// toward the maximum, so a top-up would create nothing; status says
		// why the pool has no warm container.
		w.record(d, rp.svc.Name, LeaseWarmFull, 0, fullPoolWarmNote(view.fullPoolMax))
	} else {
		var note string
		note, handed = w.topUp(ctx, d, rp, read, unlock)
		view.Note = joinNotes(view.Note, note)
	}
	w.cloneLater(ctx, d, rp, clone)
	return view, nil
}

// keptWithClone is keptWithReset, then the clone of the pool's repository into
// the container it kept (DP-32).
func (w *LeaseWarm) keptWithClone(ctx context.Context, d LeaseDeps, rp *resolvedPool, rec leases.Record, reset func() (LeaseView, error), why string) (LeaseView, error) {
	view, err := keptWithReset(reset, why)
	if err == nil && view.keptWarm {
		w.cloneLater(ctx, d, rp, []string{rec.ContainerID})
	}
	return view, err
}

// keptWithReset releases with the reset when the warm decision could not be
// made: the container stays in the pool, and the view says why.
func keptWithReset(reset func() (LeaseView, error), why string) (LeaseView, error) {
	view, err := reset()
	if err != nil {
		return LeaseView{}, err
	}
	if releasedReset(view) {
		view.keptWarm = true
		view.Note = joinNotes(view.Note, "kept in the pool with a reset, since "+why+"; a later release removes a container beyond the pool's warm one")
	}
	return view, nil
}

// decideRelease keeps the released container (the reset release) or removes it
// with its own lease, reporting whether it stays in the pool as a warm one. A
// container the renew of its lease, under the warm lock, says is not this
// lease's (DP-2) is neither reset nor deleted: the orchestrator checks no
// lease on a free container, so the reset would take the pool's warm
// container from under another acquire; the record is dropped as lost. One
// the orchestrator does not answer about is left alone, the record kept. A
// delete refused held-by-other drops the record too once a renew agrees the
// lease ended (heldByOtherAsked); otherwise it falls back to the reset
// release like any refused delete. A container the pool would keep warm is
// removed instead from a full pool serving previews (poolFullOfRoutes): its
// view carries the pool's maximum (fullPoolMax).
func (w *LeaseWarm) decideRelease(ctx context.Context, d LeaseDeps, rp *resolvedPool, rec leases.Record, read poolWarmRead, reset func() (LeaseView, error)) (LeaseView, bool, error) {
	own, why := leaseGone, recreatedWhy
	mine := read.mine
	if rec.PoolServiceID == rp.svc.ID {
		v := renewOwnership(ctx, d, rp, rec)
		if v.own == leaseUnverified {
			return LeaseView{}, false, unverifiedLeaseRefusal(rec.Alias(), "released", v)
		}
		own, why = v.own, v.why
		if mine == nil {
			// The listing lacked the container the renew answered for:
			// decide on the renew's answer, its snapshots unread.
			mine = &v.container
		}
	}
	if own.lost() {
		view, err := dropLeaseRecord(d.StateDir, rec, LeaseStateLost, lostDropNote(why))
		return view, false, err
	}
	fullMax := 0 // the pool's maximum, when it is full and the container would lose its route
	switch {
	case read.mineCounted && mine.Snapshots == 0:
		// No primary snapshot: the reset is refused and the container deleted
		// the DP-15 way, with its own wording, before any warm decision.
		view, err := reset()
		if err != nil {
			return LeaseView{}, false, err
		}
		kept := releasedReset(view) && keepableWarm(mine)
		if kept {
			view.keptWarm = true
			view.Note = joinNotes(view.Note, keptWarmNote)
		}
		return view, kept, nil
	case keepableWarm(mine) && read.ready < w.Target:
		limit, full := poolFullOfRoutes(ctx, d, rp, read)
		if !full {
			view, err := reset()
			if err != nil {
				return LeaseView{}, false, err
			}
			if !releasedReset(view) {
				return view, false, nil
			}
			view.keptWarm = true
			view.Note = joinNotes(view.Note, keptWarmNote)
			return view, true, nil
		}
		// Kept warm, its reset would take it off the pool's routes, and
		// nothing could be created to put it back (DP-28).
		why, fullMax = fullPoolRemoveWhy(limit), limit
	default:
		why = removeWhy(mine, w.Target)
	}
	waited, tries, err := w.removeWithLease(ctx, rp, rec)
	if err == nil {
		note := "the container was removed with this lease rather than reset: " + why
		if tries > 0 {
			note += fmt.Sprintf("; the orchestrator first refused the removal while it was still removing another of the pool's containers, so zcp waited %s (%s) and removed it then",
				waited, moreTries(tries))
		}
		view, dropErr := dropLeaseRecord(d.StateDir, rec, LeaseStateReleased, note)
		view.containerRemoved, view.fullPoolMax = true, fullMax
		return view, false, dropErr
	}
	var se *platform.SwarmError
	if errors.As(err, &se) && (se.Reason == platform.SwarmReasonUnknownLease || se.Reason == platform.SwarmReasonContainerNotFound) {
		view, dropErr := dropLeaseRecord(d.StateDir, rec, LeaseStateLost, "the orchestrator no longer held this container for this lease, so there was nothing to release; the record is dropped")
		return view, false, dropErr
	}
	if v, held := heldByOtherAsked(ctx, d, rp, rec, err); held && v.own.lost() {
		view, dropErr := dropLeaseRecord(d.StateDir, rec, LeaseStateLost, lostDropNote(v.why))
		return view, false, dropErr
	}
	view, rerr := reset()
	if rerr != nil {
		return LeaseView{}, false, rerr
	}
	if !releasedReset(view) {
		return view, false, nil
	}
	refusal := err.Error()
	if se != nil && se.Said() != "" {
		refusal = se.Said()
	}
	refused := fmt.Sprintf("%s, but the orchestrator refused to remove it (%s)", why, refusal)
	if tries > 0 {
		refused += fmt.Sprintf(" and still refused after zcp waited %s (%s) for the pool's other removal to finish", waited, moreTries(tries))
	}
	kept := keepableWarm(mine)
	view.keptWarm = kept
	view.Note = joinNotes(view.Note, refused+", so it was released with a reset instead and stays in the pool")
	return view, kept, nil
}

// removeWithLease deletes the released container with its own lease. A
// removal the platform refuses because another removal of the pool's
// containers is still running (RemovalInProgress) is tried again every
// RemovalRetry, at most leaseRemovalTries more times, while ctx lasts: tries
// is how many more times it was tried and waited the pauses before them, both
// 0 when the first answer was another. err is the last answer.
func (w *LeaseWarm) removeWithLease(ctx context.Context, rp *resolvedPool, rec leases.Record) (waited time.Duration, tries int, err error) {
	every := cmp.Or(w.RemovalRetry, leaseRemovalRetry)
	for {
		err = rp.api.Delete(ctx, rec.ContainerID, rec.Lease)
		var se *platform.SwarmError
		if err == nil || !errors.As(err, &se) || !se.RemovalInProgress() || tries >= leaseRemovalTries {
			return waited, tries, err
		}
		timer := time.NewTimer(every)
		select {
		case <-ctx.Done():
			timer.Stop()
			return waited, tries, err
		case <-timer.C:
		}
		waited += every
		tries++
	}
}

// moreTries words how many more times a removal was tried.
func moreTries(n int) string {
	if n == 1 {
		return "1 more try"
	}
	return fmt.Sprintf("%d more tries", n)
}

// keepableWarm reports a released container the pool can keep as its warm
// one: it runs the current version and it runs — a warm container is an
// ACTIVE one an acquire takes at once (warmCandidate), and a reset leaves a
// stopped container (a parked lease released by force, DP-28) stopped.
func keepableWarm(c *platform.SwarmContainer) bool {
	return c.Current && c.Status == platform.SwarmContainerActive
}

// removeWhy is why a released container is removed rather than kept.
func removeWhy(c *platform.SwarmContainer, target int) string {
	switch {
	case !c.Current:
		return "it ran an outdated version of the pool's app (the pool's new containers run the current one)"
	case c.Status != platform.SwarmContainerActive:
		return "it is stopped, and a reset leaves a stopped container stopped, so it is no warm container an acquire takes at once"
	case target == 0:
		return "the pool keeps no warm container"
	case target == 1:
		return "the pool already has its warm container"
	}
	return fmt.Sprintf("the pool already has its %d warm containers", target)
}

// LeaseWarmPool tops pool up to its warm target at an event that makes it
// able to serve, its build active and its bearer resolving: the one top-up an
// acquire and a release run (afterAcquire), so a pool's first acquire takes a
// warm container as every later one does. A pool is one part's: its image is
// that part's dev setup, and a warm container holds only that image and,
// once cloned (DP-32), the pool's repository at origin/main, which an acquire
// of any branch or base settles by its fetch and checkout. Nothing when d
// keeps no warm containers or the pool cannot be resolved.
func LeaseWarmPool(ctx context.Context, d LeaseDeps, pool string) string {
	if d.Warm == nil {
		return ""
	}
	rp, err := resolvePool(ctx, d, pool)
	if err != nil {
		return ""
	}
	return d.Warm.afterAcquire(ctx, d, rp)
}

// afterAcquire tops the pool up after an acquire took a container: under the
// pool's warm lock — or, while another call holds it, in the background once
// it is free — and says when a warm container is being prepared.
func (w *LeaseWarm) afterAcquire(ctx context.Context, d LeaseDeps, rp *resolvedPool) string {
	pool := rp.svc.Name
	unlock, err := lockPoolWarm(ctx, d.StateDir, pool, 0)
	switch {
	case errors.Is(err, errWarmLockBusy):
		w.spawn(func() {
			bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), LeaseCallTimeout)
			defer cancel()
			if unlock := w.lockAfterWait(bctx, d.StateDir, pool, LeaseCallTimeout); unlock != nil {
				w.topUpRead(bctx, d, rp, unlock)
			}
		})
		return ""
	case err != nil:
		return ""
	}
	return w.topUpRead(ctx, d, rp, unlock)
}

// topUpRead reads the pool and tops it up, under the warm lock unlock
// releases, and starts the clone of the pool's repository in the warm
// containers it found (DP-32).
func (w *LeaseWarm) topUpRead(ctx context.Context, d LeaseDeps, rp *resolvedPool, unlock func()) string {
	read, err := d.readPoolWarm(ctx, rp, "", w.Target)
	if err != nil {
		w.record(d, rp.svc.Name, LeaseWarmUnread, 0, "the pool's containers could not be read, so nothing was created: "+err.Error())
		unlock()
		return ""
	}
	note, handed := w.topUp(ctx, d, rp, read, unlock)
	if !handed {
		unlock()
	}
	w.cloneLater(ctx, d, rp, read.warm)
	return note
}

// renewWarmSupervisor uses the warm container by ID, just as the clone
// does. The renewal also takes the checkout's lock, because a reservation
// can take the container between this read and the SSH call.
func (w *LeaseWarm) renewWarmSupervisor(ctx context.Context, d LeaseDeps, rp *resolvedPool, id string) {
	c, err := d.containerByID(ctx, rp, id)
	if err != nil || !isWarm(c) || platform.ValidateContainerHostname(c.Hostname) != nil {
		return
	}
	out, err := w.runLaunch(ctx, d.SSH, c.Hostname, leaseSupervisorRenewalRead, false)
	if err == nil {
		err = renewSupervisor(ctx, d.SSH, c.Hostname, out, true, false)
	}
	if err != nil {
		note := scrubSecrets(leaseSupervisorRenewNote(err), leaseSecrets(d, rp.svc.Name))
		fmt.Fprintf(os.Stderr, "[zcp] warm container %s: %s\n", c.Hostname, note)
		// The failure is kept where status and the next acquire's answer read
		// it, never on stderr alone (LP-SUP-WARM-RECORD); that acquire tries
		// again and notes its own failure.
		w.recordSupervisor(d, rp.svc.Name, LeaseWarmOutcome{Outcome: LeaseWarmSupervisorOlder,
			Note: fmt.Sprintf("warm container %s keeps the supervisor it had: %s", c.Hostname, note)})
		return
	}
	w.recordSupervisor(d, rp.svc.Name, LeaseWarmOutcome{Outcome: LeaseWarmSupervisorCurrent})
}

// Outcomes of a warm container's supervisor renewal.
const (
	LeaseWarmSupervisorCurrent = "current" // the warm container runs the newest zcp-devsup it has
	LeaseWarmSupervisorOlder   = "older"   // the renewal failed: it keeps the one it had
)

func warmSupervisorPath(stateDir, pool string) string {
	return filepath.Join(stateDir, leaseWarmDir, pool+".supervisor.json")
}

// recordSupervisor keeps how zcp's last renewal of the supervisor in the
// pool's warm container ended; a record that cannot be written only leaves status
// without it.
func (w *LeaseWarm) recordSupervisor(d LeaseDeps, pool string, o LeaseWarmOutcome) {
	if d.StateDir == "" || !leasePoolNameRe.MatchString(pool) {
		return
	}
	o.At = d.now().UTC().Format(time.RFC3339)
	_ = writeWarmFile(d.StateDir, warmSupervisorPath(d.StateDir, pool), o)
}

// readWarmSupervisor is the pool's last supervisor renewal in a warm
// container; nil when there is none.
func readWarmSupervisor(stateDir, pool string) *LeaseWarmOutcome {
	if stateDir == "" || !leasePoolNameRe.MatchString(pool) {
		return nil
	}
	raw, err := os.ReadFile(warmSupervisorPath(stateDir, pool))
	if err != nil {
		return nil
	}
	var o LeaseWarmOutcome
	if json.Unmarshal(raw, &o) != nil || o.Outcome == "" {
		return nil
	}
	return &o
}

// topUp creates the pool's shortfall — min(target − warm, maximum − total),
// containers in every state counted — through the orchestrator's create, in
// the background, and records what it did. read is the pool as read under the
// warm lock, which unlock releases: when a create starts, the background
// create takes the lock over (handed) and releases it once the orchestrator
// answered, so no other decision reads the pool meanwhile; then it starts the
// clone of the pool's repository in each container it created (DP-32).
func (w *LeaseWarm) topUp(ctx context.Context, d LeaseDeps, rp *resolvedPool, read poolWarmRead, unlock func()) (note string, handed bool) {
	pool := rp.svc.Name
	short := w.Target - read.ready
	if short <= 0 {
		w.record(d, pool, LeaseWarmReady, 0, fmt.Sprintf("the pool had %d warm container(s), its target being %d", read.ready, w.Target))
		return "", false
	}
	limits, err := d.poolLimits(ctx, rp)
	if err != nil {
		w.record(d, pool, LeaseWarmUnread, 0, "the pool's limits could not be read, so nothing was created: "+err.Error())
		return "", false
	}
	n := min(short, limits.MaximumContainerCount-read.total)
	if n <= 0 {
		w.record(d, pool, LeaseWarmFull, 0, fmt.Sprintf("nothing was created: the pool holds its maximum of %d containers", limits.MaximumContainerCount))
		return "", false
	}
	w.record(d, pool, LeaseWarmCreating, n, "")
	w.spawn(func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), LeaseCallTimeout)
		defer cancel()
		var created []platform.SwarmContainer
		err := d.holdPoolMemory(cctx, rp)
		if err == nil {
			created, err = rp.api.Create(cctx, n)
		}
		w.recordCreate(d, pool, created, err)
		unlock()
		if err == nil {
			// Each created container gets the pool's repository (DP-32);
			// one an acquire took meanwhile is read as taken, never written.
			ids := make([]string, 0, len(created))
			for _, c := range created {
				ids = append(ids, c.ID)
			}
			w.cloneInto(cctx, d, rp, ids)
		}
	})
	return warmPreparingNote, true
}

// recordCreate records how the pool's create ended.
func (w *LeaseWarm) recordCreate(d LeaseDeps, pool string, created []platform.SwarmContainer, err error) {
	var se *platform.SwarmError
	switch {
	case err == nil:
		w.record(d, pool, LeaseWarmCreated, len(created), "an acquire may take it at once; zcp never treats it as its own")
	case errors.As(err, &se) && se.Reason == platform.SwarmReasonPoolCapacityExceeded:
		w.record(d, pool, LeaseWarmFull, 0, "the orchestrator refused the create: "+se.Said())
	case errors.As(err, &se) && se.Said() != "":
		w.record(d, pool, LeaseWarmFailed, 0, "the orchestrator refused the create: "+se.Said())
	default:
		w.record(d, pool, LeaseWarmFailed, 0, "the create failed: "+err.Error())
	}
}

// acquireWaitsFor names what an acquire refused with err waits for, and for how
// long at most (0: to its deadline); "" for a refusal no wait changes. Either
// refusal reserved nothing, so a retry keeps the key.
func acquireWaitsFor(ctx context.Context, d LeaseDeps, rp *resolvedPool, err error) (what string, most time.Duration) {
	var se *platform.SwarmError
	switch {
	case !errors.As(err, &se):
	case se.Reason == platform.SwarmReasonContainersPreparing:
		what = "the pool was still preparing a container (most likely its warm container being created)"
		if topology.IsPoolVMType(rp.svc.ServiceStackTypeInfo.ServiceStackTypeVersionName) {
			return what, 0
		}
		return what, leasePreparingWait
	case se.Reason == platform.SwarmReasonAllReserved && removalRunning(ctx, d, rp):
		return "the pool was full while its orchestrator removed a container", leasePreparingWait
	}
	return "", 0
}

// acquireWhenReady is the acquire of a container under key, retried every
// PreparingRetry while acquireWaitsFor names something to wait for. note says
// how long it waited, "" when it did not.
func acquireWhenReady(ctx context.Context, d LeaseDeps, rp *resolvedPool, key string) (platform.SwarmAcquired, string, error) {
	req := platform.SwarmAcquireRequest{Start: true, Clean: true, LeaseTTLSeconds: 0, Key: key}
	every := cmp.Or(d.PreparingRetry, leasePreparingRetry)
	start := d.now()
	waitedFor := ""
	for {
		got, err := rp.api.Acquire(ctx, req)
		waited := d.now().Sub(start)
		what, most := acquireWaitsFor(ctx, d, rp, err)
		if what == "" {
			note := ""
			if waitedFor != "" && err == nil {
				note = fmt.Sprintf("%s, so the acquire waited %s for it", waitedFor, waited.Round(time.Second))
			}
			return got, note, err
		}
		if most > 0 && waited >= most {
			return got, "", err
		}
		timer := time.NewTimer(every)
		select {
		case <-ctx.Done():
			timer.Stop()
			return got, "", err
		case <-timer.C:
		}
		waitedFor = what
	}
}

// leaseStatusWarm is each of pools' warm containers, for a status under the
// warm policy (nil without it): its target, its warm containers counted by id,
// what a create zcp started is making now, and what zcp last did. It only
// reads.
func (d LeaseDeps) leaseStatusWarm(ctx context.Context, services []platform.ServiceStack, pools []string) []LeasePoolWarm {
	if d.Warm == nil || len(pools) == 0 {
		return nil
	}
	out := make([]LeasePoolWarm, 0, len(pools))
	for _, name := range pools {
		svc, err := FindService(services, name)
		if err != nil {
			continue // gone: it keeps nothing warm
		}
		pw := LeasePoolWarm{Pool: name, Target: d.Warm.Target, Clone: d.warmCloneView(name), Supervisor: readWarmSupervisor(d.StateDir, name)}
		pw.Last, pw.Preparing = d.warmOutcomeView(name)
		rp, err := orchestratorFor(ctx, d, svc)
		if err == nil {
			var read poolWarmRead
			if read, err = d.readPoolWarm(ctx, rp, "", 0); err == nil {
				ready := read.ready
				pw.Ready = &ready
			}
		}
		if err != nil {
			pw.Note = "its warm containers could not be counted: " + errorNote(err)
		}
		out = append(out, pw)
	}
	return out
}

// warmOutcomeView is the pool's last outcome as status reports it, and what a
// create zcp started is making now: one still within its own deadline. A
// create past it never answered — the zcp process ended first — and is said
// so, never counted.
func (d LeaseDeps) warmOutcomeView(pool string) (*LeaseWarmOutcome, int) {
	o := readWarmOutcome(d.StateDir, pool)
	if o == nil || o.Outcome != LeaseWarmCreating {
		return o, 0
	}
	if at, err := time.Parse(time.RFC3339, o.At); err == nil && d.now().Sub(at) <= LeaseCallTimeout {
		return o, o.Count
	}
	o.Note = joinNotes(o.Note, fmt.Sprintf("the create of %d container(s) zcp started at %s never reported back (its zcp process ended before the orchestrator answered); the pool may hold what it created", o.Count, o.At))
	return o, 0
}
