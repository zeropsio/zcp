package ops

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

// IdleTake is a change whose copies an acquire released from a full pool, to
// take their place.
type IdleTake struct {
	// Work names the change for the person: its Draft, else its branch.
	Work   string
	Pool   string
	Branch string
	// Idle is how long nobody had used the copies, in words.
	Idle   string
	Leases []LeaseView
}

// Aliases are the released copies.
func (t IdleTake) Aliases() []string {
	out := make([]string, 0, len(t.Leases))
	for _, v := range t.Leases {
		out = append(out, v.Alias)
	}
	return out
}

// acquireTakingIdle runs acquire again for as long as it finds a pool full and
// an idle change's copies there could be released (DP-9). Each turn releases
// one change, so it ends. The outcome names every change released, also when
// the acquire then failed.
func acquireTakingIdle(ctx context.Context, d LeaseDeps, acquire func() (LeaseAcquireOutcome, error)) (LeaseAcquireOutcome, error) {
	var took []IdleTake
	for {
		out, err := acquire()
		out.Took = took
		var full *LeasePoolFullError
		if err == nil || !errors.As(err, &full) {
			return out, tookNote(err, took)
		}
		take, ok := full.releaseIdle(ctx, d)
		if !ok {
			return out, tookNote(err, took)
		}
		took = append(took, take)
	}
}

// tookNote adds to a failed acquire's error the copies it had released.
func tookNote(err error, took []IdleTake) error {
	if err == nil || len(took) == 0 {
		return err
	}
	released := make([]string, 0, len(took))
	for _, t := range took {
		released = append(released, fmt.Sprintf("%s of %s", strings.Join(t.Aliases(), ", "), t.Work))
	}
	return withNote(err, "to free a place, this call released the idle "+strings.Join(released, "; ")+", whose work is pushed")
}

// releaseIdle releases the copies of the change in the full pool that nobody
// has used for the longest time, at least leaseIdleAfter. It releases without
// force and wakes no pool. It is false when no change may be released: the
// refusal stands then.
func (e *LeasePoolFullError) releaseIdle(ctx context.Context, d LeaseDeps) (IdleTake, bool) {
	u := e.usage
	if !u.read || d.ConversationsSilent == nil {
		return IdleTake{}, false
	}
	since := u.now.Add(-leaseIdleAfter)
	for _, v := range u.yours {
		liveness := livenessOf(v)
		if v.Unverified || v.Repo == "" || !liveness.idle(u.now) || !releasable(v) {
			continue
		}
		idle := agoText(u.now.Sub(liveness.last))
		change, err := leaseReleaseGroupChange(ctx, d, v.Repo, v.Branch, false,
			func(targets []LeaseTargetInfo) bool { return changeIdle(ctx, d, targets, since) }, "", false)
		if err != nil {
			continue
		}
		// A copy another holder took meanwhile (lost) freed no place.
		released := slices.DeleteFunc(slices.Clone(change.Leases), func(r LeaseView) bool {
			return r.State != LeaseStateReleased
		})
		if len(released) == 0 {
			continue
		}
		NameLeaseEnd(d.StateDir, released, fmt.Sprintf("pool %s was full and nobody had used the copy for %s", e.pool, idle))
		return IdleTake{Work: u.nameWork(v), Pool: e.pool, Branch: v.Branch, Idle: idle, Leases: released}, true
	}
	return IdleTake{}, false
}

// changeIdle reports whether nobody has used the change of targets since the
// given time. It reads every copy the change holds, in each repository of its
// application. A fact that could not be read counts as use.
func changeIdle(ctx context.Context, d LeaseDeps, targets []LeaseTargetInfo, since time.Time) bool {
	if len(targets) == 0 {
		return false
	}
	group, err := leaseGroupRecords(d.StateDir, leaseGroupKey(targets[0].Repo, targets[0].HQ), targets[0].Branch)
	if err != nil || len(group) == 0 {
		return false
	}
	var used atomic.Bool
	runMembers(group, func(rec leaseRecord) {
		if !copyIdle(ctx, d, rec, since) {
			used.Store(true)
		}
	})
	return !used.Load()
}

func copyIdle(ctx context.Context, d LeaseDeps, rec leaseRecord, since time.Time) bool {
	if rec.HolderID != "" || !d.ConversationsSilent(rec.targetInfo(), since) {
		return false
	}
	switch own := readLeaseOwnership(ctx, d, rec).own; {
	case own.lost():
		return true
	case own != leaseOurs:
		return false
	}
	facts := readLeaseFacts(ctx, d, rec)
	v := rec.view(LeaseStateHeld)
	v.Activity, v.Unsaved = facts.activity, facts.unsaved
	return livenessOf(v).idle(since.Add(leaseIdleAfter)) && releasable(v) && noStash(ctx, d, rec)
}

// noStash reports whether the copy's checkout holds no stash. The release
// guard does not read stashes, and a release removes them.
func noStash(ctx context.Context, d LeaseDeps, rec leaseRecord) bool {
	ctx, cancel := context.WithTimeout(ctx, leaseActivityReadTimeout)
	defer cancel()
	out, err := d.SSH.ExecSSH(ctx, rec.alias(), leaseStashCommand())
	return err == nil && strings.TrimSpace(string(out)) == ""
}

func leaseStashCommand() string {
	return leaseGitRead + shellQuote(LeaseWorkDir) + " for-each-ref refs/stash"
}

// removalRunning reports whether the pool's orchestrator is removing one of
// its containers, which still counts toward the pool's maximum.
func removalRunning(ctx context.Context, d LeaseDeps, rp *resolvedPool) bool {
	list, err := d.containers(ctx, rp)
	return err == nil && slices.ContainsFunc(list, func(c platform.SwarmContainer) bool { return c.LockState == swarmLockDeleting })
}
