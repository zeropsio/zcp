package ops

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// A branch that spans several app parts holds one lease per part's pool: a
// group (docs/spec-workflows.md §8 DP-17). The group is derived, never stored —
// the leases zcp holds of one application (leaseGroupKey) and branch, across
// its repositories — and zcp holds one lease per repository, branch and pool,
// so an acquire of a key it already holds
// returns that lease, reused, instead of taking a second container. A group
// acquire checks every pool before it reserves any container, reserves the
// missing members at once, cuts a branch new to origin from one main commit
// for every member, and hands back every container it reserved when any
// member fails. Each member goes through the one lease's steps: the HQ
// credential (DP-16), the reservation (DP-3), the checkout (DP-6), then the
// repository's prepare and the supervisor (DP-13, DP-14). A group release
// (DP-23) reads every member before it releases any and releases each through
// the one lease's release step. A change of a group's membership first hands
// every other lease of it the recomputed sibling overlay (DP-26).

// leaseLocksDir is where the per-key acquire locks live, apart from the lease
// records (a record is replaced by rename on every write and cannot carry a
// lock itself).
const leaseLocksDir = "locks"

// groupMember is one pool of a group acquire.
type groupMember struct {
	pool string
	rp   *resolvedPool
	// held is the lease zcp held for the key before this call (returned,
	// reused); nil for a member this call leases.
	held    *LeaseView
	records []leaseRecord // Existing records of this key, checked for the requesting holder.
	// rec is the member's record once reserved is set.
	rec      leaseRecord
	reserved bool
	view     LeaseView
	// err is the member's own failure; for a failed checkout it already says
	// where its container went (abandonLease).
	err error
	// supervised: after the checkout a supervisor answers on the lease, so the
	// acquire reads its dev servers at its end.
	supervised bool
	// checkedOut: a lease zcp held whose checkout had been cut short, checked
	// out by reuseHeldLease already (resumeHeldCheckout).
	checkedOut bool
	// uninstalled is why this acquire installs a held copy again.
	uninstalled string
	// finished ends this acquire's hold of the copy's install.
	finished func()
	// setupNote is what the lease says of its pool against main's pool setup
	// (DP-45); "" when they agree or were not compared.
	setupNote string
}

// LeaseAcquireGroupChange leases one container per pool, every one on branch of one
// repository, and lists them in the pools' order. A pool zcp already holds
// the branch on keeps that lease (reused, never a second container); the rest
// are leased fresh. Every pool, the branch and the
// repository are checked before any container is reserved; the missing
// members are reserved at once; a branch new to origin is cut for every member
// from one main commit — the base a lease of the repository recorded, else
// what the first new member's checkout cut from. If any member fails, every container this call
// reserved is handed back, the leases held before it stay, and the refusal
// says where each container went. repo empty is the pools' recorded
// repository, which every pool that records one must agree on.
//
// Its change carries the rewire it did: once
// the new leases hold the branch, every lease of the branch's group this call
// did not take — held before it, reused or not named — is handed the sibling
// overlay with the new ones in, while the new ones run their own supervisor
// step, which sends them theirs (DP-26). An acquire that took no lease changes
// no membership and rewires nothing.
func LeaseAcquireGroupChange(ctx context.Context, d LeaseDeps, pools []string, repo, branch string) (LeaseChange, error) {
	outcome, err := leaseAcquireGroup(ctx, d, pools, repo, branch, "", nil)
	return outcome.LeaseChange, err
}

// LeaseAcquireForMate reserves one writer's copy, or returns the same holding
// on repeat acquire. Only this entry point mints a holder id (DP-40).
// reserveBy is the latest moment its reservation may start (zero: no bound):
// the key lock, the pool and the bearer wait at most until then, and an
// acquire still short of its reservation at that moment reserves nothing and
// is refused as a timeout before reservation (DP-39). So every reservation it
// starts is answered and recorded within reserveBy plus the reservation's own
// deadline.
func LeaseAcquireForMate(ctx context.Context, d LeaseDeps, pool, repo, branch string, reserveBy time.Time) (LeaseChange, error) {
	d.mateAcquire, d.reserveBy = true, reserveBy
	return LeaseAcquireGroupChange(ctx, d, []string{pool}, repo, branch)
}

// LeaseAcquireCaller leases pool on branch for a Draft's caller (DP-44): an
// acquire as any, its lease recorded as zcp's (Caller) on the branch, so the
// Accept's release of the branch frees it with the agent's. A key the agent
// already holds is reused as it is.
func LeaseAcquireCaller(ctx context.Context, d LeaseDeps, pool, repo, branch string) (LeaseChange, error) {
	d.draftAcquire, d.callerAcquire = true, true
	return LeaseAcquireGroupChange(ctx, d, []string{pool}, repo, branch)
}

// LeaseAcquireChanged leases pool on branch for a part the Draft changes
// that no copy of the agent's runs (DP-44): zcp's own acquire, refused as a
// caller's is, its lease recorded as the agent's, so it ends with the
// Draft's other copies and a later pass counts its part among the changed.
// A caller's copy of its key is taken over, as an agent's acquire takes it.
func LeaseAcquireChanged(ctx context.Context, d LeaseDeps, pool, repo, branch string) (LeaseChange, error) {
	d.draftAcquire = true
	return LeaseAcquireGroupChange(ctx, d, []string{pool}, repo, branch)
}

// ErrDraftCopiesGone refuses zcp's acquire for a Draft (LeaseAcquireCaller,
// LeaseAcquireChanged) on a branch whose group holds no copy of the agent's
// any more: the Draft it would serve was released (accepted, merged or
// dropped), so the copy would serve nothing and nothing would release it.
var ErrDraftCopiesGone = errors.New("the branch holds no copy of the agent's any more")

// ErrCallerCopyTaken refuses a release of a caller's copy (LeaseReleaseCaller,
// or a group release that read it as one) that is no longer the copy zcp
// leased for the caller: the agent took it over, or another lease holds it.
var ErrCallerCopyTaken = errors.New("the copy is no longer the one zcp leased for a caller")

// agentCopy reports whether r is a copy the agent holds: neither zcp's for
// a caller nor one the Mate holds.
func agentCopy(r leaseRecord) bool { return !r.Caller && r.HolderID == "" }

// callerCopyTaken reports whether rec, read as zcp's copy for a caller, is
// no longer that copy: its record now is the agent's, or another acquire's.
func callerCopyTaken(stateDir string, rec leaseRecord) bool {
	if !rec.Caller {
		return false
	}
	cur, found, err := readLeaseRecord(stateDir, rec.alias())
	return err == nil && found && (!cur.Caller || cur.AcquiredAt != rec.AcquiredAt || cur.Lease != rec.Lease)
}

// acquireGroupRecords are the records of the branch's group an acquire
// reads under the group's lock. zcp's copies for a Draft serve the agent's
// (DP-44): under that lock, which every release of the branch takes too,
// zcp's acquire on a branch the agent holds no copy of any more is refused.
func acquireGroupRecords(d LeaseDeps, key, branch string) ([]leaseRecord, error) {
	group, err := leaseGroupRecords(d.StateDir, key, branch)
	if err == nil && d.draftAcquire && !slices.ContainsFunc(group, agentCopy) {
		return nil, ErrDraftCopiesGone
	}
	return group, err
}

// errReservationStartPassed is the cause of a step before the reservation
// ended by LeaseDeps.reserveBy rather than by its caller.
var errReservationStartPassed = errors.New("the latest reservation start passed")

// reservationStartContext bounds the steps before the reservation by
// d.reserveBy; ctx itself when it is zero.
func (d LeaseDeps) reservationStartContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if d.reserveBy.IsZero() {
		return ctx, func() {}
	}
	return context.WithDeadlineCause(ctx, d.reserveBy, errReservationStartPassed)
}

// reservationStartEnded reports whether startCtx ended at the latest
// reservation start, not at its caller's end.
func reservationStartEnded(startCtx context.Context) bool {
	return errors.Is(context.Cause(startCtx), errReservationStartPassed)
}

// reservationStartPassed reports whether a reservation may no longer start.
func (d LeaseDeps) reservationStartPassed() bool {
	return !d.reserveBy.IsZero() && !time.Now().Before(d.reserveBy)
}

// LeaseKeyBusyError refuses an acquire whose key another acquire still held
// at its latest reservation start (DP-39): it reserved nothing.
type LeaseKeyBusyError struct {
	*platform.PlatformError
	Pool string
}

func (e *LeaseKeyBusyError) Unwrap() error { return e.PlatformError }

func leaseKeyBusyRefusal(branch, pool string) error {
	return &LeaseKeyBusyError{Pool: pool, PlatformError: platform.NewPlatformError(platform.ErrAPITimeout,
		fmt.Sprintf("another acquire of branch %s on pool %s still held its key when this acquire had to start its reservation, so this one reserved nothing", branch, pool),
		"Acquire again once the other acquire has answered")}
}

// reservationStartRefusal refuses an acquire that had not reached its
// reservation by its latest start: it reserved nothing.
func reservationStartRefusal(branch, pool string) error {
	return platform.NewPlatformError(platform.ErrAPITimeout,
		fmt.Sprintf("the acquire of branch %s on pool %s had not started its reservation by its latest start, so it reserved nothing", branch, pool),
		"Acquire again")
}

// LeaseStartSource reads the current facts before an agent starts a branch.
type LeaseStartSource struct {
	State func() hq.MateRead
	Ref   func(ctx context.Context, remote, ref string) (string, error)
}

type LeaseStartOffer struct {
	Repo       string
	Candidates []hq.StartCandidate
	Ask        *LeaseStartAsk
	// Why and Places are the card's for a placed ask (decidePlace); Into
	// answers a placement that starts no branch: the work goes into an open
	// Draft.
	Why    string
	Places []LeaseStartPlace
	Into   *LeaseStartInto
	// Branch is the new branch the acquire names, which the card shows.
	Branch string
	// Waits is what the agent is told of a new Draft beside the card (newDraftWaits).
	Waits string
}

type LeaseAcquireOutcome struct {
	LeaseChange
	Offer *LeaseStartOffer
	// Placed is the placement's one sentence for the person (decidePlace).
	Placed string
	// Waits is what the agent is told of the new Draft it starts (newDraftWaits).
	Waits string
	// Took are the idle changes whose copies the acquire released from a full
	// pool for its own (DP-9).
	Took []IdleTake
}

// LeaseAcquireStart is LeaseAcquireGroupChange with from, the branch a branch
// new to origin is cut from instead of main ("" for main), and the start
// request planLeaseStart answers: every new member of the group from the one
// commit the first was cut from (DP-17). A from origin does not have is
// refused and the containers go back; a branch origin has, one the group cut
// before (its recorded base) and one a lease already holds are never
// rewritten — each lease says from was not applied (DP-6). from names a
// branch a lease takes, never the branch itself. The repository's default
// branch — also the branch of an acquire that names none — is refused at once
// (refuseMainLease); a lease of it held from before is still released, parked
// and listed.
func LeaseAcquireStart(ctx context.Context, d LeaseDeps, pools []string, repo, branch, from string, request LeaseStartRequest) (LeaseAcquireOutcome, error) {
	return acquireTakingIdle(ctx, d, func() (LeaseAcquireOutcome, error) {
		return leaseAcquireGroup(ctx, d, pools, repo, branch, from, &request)
	})
}

// refuseUnlinkedMate refuses an acquire in a Mate whose HQ address zcp
// cannot name (DP-3a): a lease is placed in its HQ repository when it is
// taken, never afterwards, so none is taken before the Mate is linked.
func refuseUnlinkedMate(d LeaseDeps) error {
	if !d.MateEnabled || d.hqAddress() != "" {
		return nil
	}
	return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		"This Mate is not linked to HQ yet, so no lease is taken: a lease is placed in its HQ repository when it is taken.",
		"Acquire again once the Mate is linked to HQ.")
}

// refuseBeforeAnyPool is an acquire's refusals that read no pool: a Mate
// not linked to HQ, and the recipe repository.
func refuseBeforeAnyPool(d LeaseDeps, repo, branch string) error {
	if err := refuseUnlinkedMate(d); err != nil {
		return err
	}
	return refuseRecipeLease(d, repo, branch)
}

// refuseRecipeLease refuses an acquire of the Mate's recipe repository
// before any pool is read or woken: a lease is a part's copy and no part
// lives there, so a lease asked for it only reads it. A Draft's tier entries
// on its branch are zcp's own, which describe-change hands over as HQ holds
// them; the refusal names the read.
func refuseRecipeLease(d LeaseDeps, repo, branch string) error {
	if _, name, onHQ := hq.RepoOfURL(d.hqAddress(), repo); !onHQ || name != hq.RecipeRepo {
		return nil
	}
	// Checked before the refusal names it: a credential or query in repo is
	// never echoed back.
	clean, err := validateLeaseRepo(repo)
	if err != nil {
		return err
	}
	return platform.NewPlatformError(platform.ErrInvalidParameter,
		fmt.Sprintf("No lease holds the recipe repository %q: a lease is a part's copy, and no part lives there, so nothing was leased.", hq.RecipeRepo),
		fmt.Sprintf("A Draft's tier entries on %q are zcp's own, and describe-change hands them over as HQ holds them. To read the branch: %s.", branch, hq.RecipeBranchRead(clean, branch)))
}

func leaseAcquireGroup(ctx context.Context, d LeaseDeps, pools []string, repo, branch, from string, request *LeaseStartRequest) (LeaseAcquireOutcome, error) {
	callBegun := d.now()
	if err := refuseMainLease(branch); err != nil {
		return LeaseAcquireOutcome{}, err
	}
	if err := validateAcquirePools(pools); err != nil {
		return LeaseAcquireOutcome{}, err
	}
	if err := validateLeaseBranch(branch); err != nil {
		return LeaseAcquireOutcome{}, err
	}
	if err := refuseBeforeAnyPool(d, repo, branch); err != nil {
		return LeaseAcquireOutcome{}, err
	}
	// A sleeping pool wakes before anything reaches it (DP-43).
	if err := wakePoolsOrRefuse(ctx, d, pools, nil); err != nil {
		return LeaseAcquireOutcome{}, err
	}
	repoURL, err := resolveGroupRepo(d, pools, repo, branch)
	if err != nil {
		services, listErr := ListProjectServicesDirect(ctx, d.Client, d.ProjectID)
		if listErr != nil {
			// The repo refusal still holds; a listing error must not hide it.
			return LeaseAcquireOutcome{}, err
		}
		return LeaseAcquireOutcome{}, unresolvedRepoRefusal(services, pools, err)
	}
	// The copies of changes HQ answers merged or closed go back before
	// anything is reserved, by the one settlement judgement (DP-34): the
	// pools are awake now, so a release a sleeping pool held back runs at its
	// use, and a full pool never counts a settled copy as taken.
	if d.SettleEnded != nil {
		d.SettleEnded(ctx, repoURL, branch)
	}
	app, hqRepo, onHQ := hq.RepoOfURL(d.hqAddress(), repoURL)
	var placement *hq.RepoRef
	if onHQ {
		placement = &hq.RepoRef{AppID: app, Repo: hqRepo}
	}
	hqBranch := onHQ && hqRepo != hq.RecipeRepo
	choosesStart := request != nil && d.StartSource.State != nil && hqBranch
	if !choosesStart {
		if err := startOutsideHQ(request, branch, from); err != nil {
			return LeaseAcquireOutcome{}, err
		}
	}
	// The steps before the reservation end by its latest start (DP-39).
	startCtx, cancelStart := d.reservationStartContext(ctx)
	defer cancelStart()
	// This decision belongs to the whole branch, even if two callers name
	// disjoint sets of pools. Releases already take the group before its keys.
	poolNames := strings.Join(pools, ", ")
	groupKey := leaseGroupKey(repoURL, placement)
	unlockGroup, unlock, err := lockAcquireGroup(startCtx, d.StateDir, groupKey, repoURL, branch, pools, hqBranch)
	if err != nil {
		if reservationStartEnded(startCtx) {
			return LeaseAcquireOutcome{}, leaseKeyBusyRefusal(branch, poolNames)
		}
		return LeaseAcquireOutcome{}, fmt.Errorf("lock the branch for acquire: %w", err)
	}
	defer unlockGroup()
	defer unlock()
	group, err := acquireGroupRecords(d, groupKey, branch)
	if err != nil {
		return LeaseAcquireOutcome{}, err
	}
	// The held leases, the start and the base are the repository's own: the
	// group's leases of the application's other repositories share none.
	group = slices.DeleteFunc(group, func(r leaseRecord) bool { return !topology.SameRepoURL(recordRepo(r), repoURL) })
	members, err := resolveGroupPools(startCtx, d, pools, group)
	var decision leaseStartDecision
	if err == nil && len(group) != 0 {
		r := group[0]
		if slices.ContainsFunc(group, func(r leaseRecord) bool { return r.StartRefused }) {
			return LeaseAcquireOutcome{}, LeaseStartRefused()
		}
		var offer *LeaseStartOffer
		if decision, offer, err = heldGroupStart(d.StartSource, r, choosesStart, branch, app, hqRepo, request); err != nil || offer != nil {
			return LeaseAcquireOutcome{Offer: offer}, err
		}
	} else if err == nil && choosesStart {
		var offer *LeaseStartOffer
		decision, offer, err = planLeaseStart(startCtx, d.StartSource, repoURL, branch, app, hqRepo, from, *request)
		if offer != nil {
			return LeaseAcquireOutcome{Offer: offer}, nil
		}
		if err == nil && decision.Start != nil && d.SSH == nil {
			return LeaseAcquireOutcome{}, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
				"The pool checkout did not have an SSH connection, so no branch was started.", "Restore the pool's SSH access and acquire again.")
		}
	}
	checkoutFrom := from
	if choosesStart {
		checkoutFrom = ""
	}
	if err != nil {
		if reservationStartEnded(startCtx) {
			return LeaseAcquireOutcome{}, reservationStartRefusal(branch, poolNames)
		}
		return LeaseAcquireOutcome{}, err
	}
	defer releaseFinishing(members)
	fresh, base, reused := reuseGroupLeases(ctx, d, members, repoURL, branch, checkoutFrom, recordedBase(group))
	if !reused {
		return LeaseAcquireOutcome{}, groupRefusal(ctx, d, members)
	}
	failed := func() bool { return slices.ContainsFunc(fresh, func(m *groupMember) bool { return m.err != nil }) }
	runMembers(fresh, func(m *groupMember) {
		switch {
		case m.reserved:
		case d.reservationStartPassed():
			m.err = reservationStartRefusal(branch, m.pool)
		default:
			reserveMember(ctx, d, m, repoURL, branch, placement, decision)
		}
	})
	if !failed() && cutsNewStart(fresh, base, decision) {
		fresh[0].err = verifyLeaseStart(d.StartSource, app, hqRepo, decision.Start.Base, decision.Head)
	}
	if !failed() && d.SSH != nil {
		checkoutMembers(ctx, d, slices.DeleteFunc(slices.Clone(fresh), func(m *groupMember) bool { return m.checkedOut }), repoURL, branch, base, checkoutFrom)
	}
	if failed() {
		return LeaseAcquireOutcome{}, groupRefusal(ctx, d, members)
	}
	keepGroupCopies(ctx, d, placement, repoURL, branch, fresh)
	// Every member holds the branch: a concurrent acquire of these keys now
	// finds them, while the prepare and the supervisor run.
	unlock()
	unlockGroup()
	rewired := finishLeaseAcquire(ctx, d, groupKey, repoURL, branch, placement, fresh, callBegun)
	views := make([]LeaseView, 0, len(members))
	for _, m := range members {
		if m.held != nil {
			if from != "" {
				m.held.Note = joinNotes(m.held.Note, fmt.Sprintf("this lease already held branch %s, so from=%s changed nothing in it", branch, from))
			}
			views = append(views, *m.held)
			continue
		}
		views = append(views, m.view)
	}
	if len(views) > 0 {
		views[0].Recovery = keptOnAcquire(d, views[0].Repo, branch)
	}
	return LeaseAcquireOutcome{LeaseChange: LeaseChange{Leases: views, Rewired: rewired}, Placed: decision.Said, Waits: decision.Waits}, nil
}

// cutsNewStart: the group's first copy cuts the branch from an Accepted
// version, which is verified once more before it.
func cutsNewStart(fresh []*groupMember, base string, decision leaseStartDecision) bool {
	return base == "" && len(fresh) != 0 && fresh[0].uninstalled == "" && decision.Start != nil && decision.Start.Base != nil
}

// keepGroupCopies is the last work under the acquire's locks: from here the
// copies are found by another acquire, which leaves their install to this one.
func keepGroupCopies(ctx context.Context, d LeaseDeps, placement *hq.RepoRef, repoURL, branch string, fresh []*groupMember) {
	renewGroupSupervisors(ctx, d, fresh)
	keepLeasePlacement(d.StateDir, placement, branch, fresh)
	for _, m := range fresh {
		m.holdFinishing(d.StateDir, repoURL, branch)
	}
}

// reuseGroupLeases puts completed copies in held and returns the members
// the acquire still owns through completion. A resumed cut can supply the
// exact base its new siblings must use.
func reuseGroupLeases(ctx context.Context, d LeaseDeps, members []*groupMember, repo, branch, from, base string) ([]*groupMember, string, bool) {
	var fresh []*groupMember
	for _, m := range members {
		held, found, checkedOut, err := reuseHeldLease(ctx, d, m, repo, branch, base, from)
		if err != nil {
			m.err = err
			return nil, "", false
		}
		if checkedOut != nil {
			base = cmp.Or(base, checkedOut.Base)
		}
		if found {
			m.held = &held
			continue
		}
		if m.uninstalled != "" {
			m.rec, m.reserved, m.checkedOut, m.view = *checkedOut, true, true, held
			m.view.Note = joinNotes(m.view.Note, uninstalledNote(m.uninstalled))
			fresh = append(fresh, m)
			continue
		}
		if checkedOut != nil {
			m.rec, m.reserved, m.checkedOut = *checkedOut, true, true
			m.view = checkedOut.view(LeaseStateHeld)
			m.view.Reused = d.mateAcquire
			m.view.Note = "zcp held this lease, but its checkout had never put it on the branch (zcp stopped mid-checkout), so this acquire ran the checkout"
			if gap := d.Host.gap(ctx, checkedOut.alias()); gap != "" {
				m.view.State = LeaseStateUnmounted
				m.view.Note = joinNotes(m.view.Note, gap)
			}
		}
		fresh = append(fresh, m)
	}
	return fresh, base, true
}

// finishLeaseAcquire runs the work after a group holds the branch, outside
// the acquire locks. placement is the repository in the Mate's HQ, nil for one
// that is not there.
func finishLeaseAcquire(ctx context.Context, d LeaseDeps, groupKey, repoURL, branch string, placement *hq.RepoRef, fresh []*groupMember, callBegun time.Time) []LeaseRewire {
	var compared sync.WaitGroup
	if d.MateEnabled && placement != nil {
		for _, m := range fresh {
			compared.Go(func() { m.setupNote = bringPoolToMain(ctx, d, m.rp, repoURL, placement.AppID, placement.Repo) })
		}
	}
	if d.Warm != nil {
		// Each pool an acquire took a container of is topped up to its warm
		// target, the create in the background (DP-27).
		runMembers(fresh, func(m *groupMember) { m.view.Note = joinNotes(m.view.Note, d.Warm.afterAcquire(ctx, d, m.rp)) })
	}
	var rewired []LeaseRewire
	if d.SSH != nil {
		var rewire sync.WaitGroup
		rewire.Go(func() { rewired = rewireJoined(ctx, d, groupKey, branch, fresh) })
		runMembers(fresh, func(m *groupMember) {
			d := d
			// A manifest's install that did not end well is run again too.
			d.NewApp = d.NewApp || m.uninstalled == leaseNotInstalled
			m.supervised = afterLeaseCheckout(ctx, d, m.rec.alias(), &m.view)
		})
		rewire.Wait()
		// Each lease taken reports its dev servers as the acquire leaves
		// them: one read, nothing waited for (DP-30) — after its pool's
		// public access is on, so the preview server's URL answers.
		runMembers(fresh, func(m *groupMember) {
			if !m.supervised {
				return
			}
			on := false
			if d.PublicAccess != nil {
				begun := d.now()
				var note string
				on, note = d.PublicAccess(ctx, m.rec.alias())
				m.view.Note = joinNotes(m.view.Note, note)
				if m.view.Timings != nil {
					m.view.Timings.PublicAccessMs = d.sinceMs(begun)
				}
			}
			begun := d.now()
			m.view.DevServers, m.view.Draft = acquiredDevServers(ctx, d, m.rec, on)
			if m.view.Timings != nil {
				m.view.Timings.DevServersMs = d.sinceMs(begun)
			}
		})
	}
	compared.Wait()
	for _, m := range fresh {
		m.view.Note = joinNotes(m.setupNote, m.view.Note)
		if m.view.Timings != nil {
			m.view.Timings.TotalMs = d.sinceMs(callBegun)
		}
	}
	return rewired
}

// startOutsideHQ checks an acquire that chooses no start: base, place, ask
// and combine are only for new work in a Mate's HQ repository, and from
// must name a valid start.
func startOutsideHQ(request *LeaseStartRequest, branch, from string) error {
	if request != nil && (request.Base != nil || request.Ask != nil || request.Combine != nil || request.Place != nil) {
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			"Base, place, ask and combine are for new work in a Mate's HQ repository.", "Use an HQ repository of this Mate.")
	}
	return validateLeaseFrom(branch, from)
}

// heldGroupStart is the start of a branch the group already holds: its kept
// start, and work placed into a Draft answered as on a pushed branch, which
// names another Draft's branch or is the card of a Draft that holds a person's Accept
// (LP-PLACE-HELD).
func heldGroupStart(source LeaseStartSource, r leaseRecord, choosesStart bool, branch, app, repo string, request *LeaseStartRequest) (leaseStartDecision, *LeaseStartOffer, error) {
	decision := leaseStartDecision{Start: r.Start, Head: r.StartHead, Merge: r.Combine}
	if !choosesStart {
		return decision, nil, nil
	}
	placed, offer, err := placeOnPushedBranch(source, branch, app, repo, *request)
	if err != nil || offer != nil {
		return leaseStartDecision{}, offer, err
	}
	decision.Said = placed.Said
	return decision, nil, nil
}

func planLeaseStart(ctx context.Context, source LeaseStartSource, remote, branch, app, repo, from string, request LeaseStartRequest) (leaseStartDecision, *LeaseStartOffer, error) {
	if source.Ref == nil {
		return leaseStartDecision{}, nil, leaseStartUnavailable(fmt.Sprintf("zcp could not read the branch %q of the repository %q from HQ.", branch, repo))
	}
	head, err := source.Ref(ctx, remote, "refs/heads/"+branch)
	if err != nil {
		return leaseStartDecision{}, nil, startBranchUnread(source, app, branch, repo, err)
	}
	if head != "" {
		return placeOnPushedBranch(source, branch, app, repo, request)
	}
	read, candidates, preference, err := readLeaseStartState(source, app, repo)
	if err != nil {
		return leaseStartDecision{}, nil, err
	}
	if from != "" && request.Base == nil && request.Ask == nil && request.Combine == nil && topology.IsCommitID(from) {
		for _, c := range candidates {
			if c.AcceptedHead != from {
				continue
			}
			if request.Base != nil {
				return leaseStartDecision{}, nil, platform.NewPlatformError(platform.ErrInvalidParameter,
					"Several Accepted versions name that commit.", "Pass base with the change and version the person chose.")
			}
			request.Base = &topology.ChangeVersion{Number: c.Number, Version: c.AcceptedVersion}
		}
	}
	if request.Place == nil && (request.Base != nil || request.Ask != nil || request.Combine != nil) {
		own, err := read.Changes(repo)
		if err != nil {
			return leaseStartDecision{}, nil, leaseStartUnavailable(err.Error())
		}
		if implied := impliedNeedsPlace(candidates, own, branch, request); implied != nil {
			request = LeaseStartRequest{Place: implied}
		}
	}
	if request.Place != nil || (request.Base == nil && request.Ask == nil && request.Combine == nil) {
		if decision, offer, placed, err := placeNewBranch(read, candidates, preference, repo, branch, from, request); placed || err != nil {
			return decision, offer, err
		}
	}
	var own []hq.MateChange
	if request.Combine != nil {
		var err error
		own, err = read.Changes(repo)
		if err != nil {
			return leaseStartDecision{}, nil, leaseStartUnavailable(err.Error())
		}
	}
	decision, err := decideStart(candidates, preference, request, repo, own)
	if err != nil {
		return leaseStartDecision{}, nil, err
	}
	if from != "" && (!topology.IsCommitID(from) || request.Base == nil || from != decision.Head) {
		return leaseStartDecision{}, nil, platform.NewPlatformError(platform.ErrInvalidParameter,
			"A Mate's new branch can start from main or an Accepted version.", "Use base for the person's choice, or leave base out to get the current choices.")
	}
	if decision.Ask {
		return leaseStartDecision{}, &LeaseStartOffer{Repo: repo, Candidates: candidates, Ask: request.Ask}, nil
	}
	return decision, nil, nil
}

func readLeaseStartState(source LeaseStartSource, app, repo string) (hq.MateRead, []hq.StartCandidate, string, error) {
	if source.State == nil {
		return hq.MateRead{}, nil, "", leaseStartUnavailable("HQ did not answer with the current starting choices.")
	}
	read := source.State()
	if read.Err() != nil {
		return read, nil, "", leaseStartUnavailable(read.Standing())
	}
	appID, err := read.App()
	if err != nil {
		return read, nil, "", leaseStartUnavailable(err.Error())
	}
	if appID == nil || *appID != app {
		return read, nil, "", leaseStartElsewhere(repo)
	}
	candidates, err := read.StartCandidates(repo)
	if err != nil {
		return read, nil, "", leaseStartUnavailable(err.Error())
	}
	preference, err := read.NewWorkStart()
	if err != nil {
		return read, nil, "", leaseStartUnavailable(err.Error())
	}
	switch preference {
	case hq.NewWorkAsk, hq.NewWorkMain, hq.NewWorkNewest:
		return read, candidates, preference, nil
	default:
		return read, nil, "", leaseStartUnavailable("HQ did not answer with the current starting preference.")
	}
}

func verifyLeaseStart(source LeaseStartSource, app, repo string, base *topology.ChangeVersion, head string) error {
	_, candidates, _, err := readLeaseStartState(source, app, repo)
	if err != nil {
		return fmt.Errorf("verify starting version: %w", err)
	}
	i := startCandidate(candidates, base.Number)
	if i < 0 || candidates[i].AcceptedVersion != base.Version || candidates[i].AcceptedHead != head || !topology.IsCommitID(head) {
		return LeaseBaseMoved()
	}
	return nil
}

// errNoHQRepository is HQ answering that it has no such repository for this Mate.
var errNoHQRepository = errors.New("HQ answered that it has no such repository for this Mate")

// startBranchUnread says why the branch could not be read: HQ refuses a
// repository of another application as it does one that is gone, and neither
// passes by itself.
func startBranchUnread(source LeaseStartSource, app, branch, repo string, cause error) error {
	if source.State != nil {
		if read := source.State(); read.Err() == nil {
			if appID, err := read.App(); err == nil && (appID == nil || *appID != app) {
				return leaseStartElsewhere(repo)
			}
		}
	}
	if errors.Is(cause, errNoHQRepository) {
		return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("HQ has no repository %q in this Mate's application.", repo),
			"Acquiring again answers the same. Name a pool of a repository the application has, or ask the person what became of this one.")
	}
	return leaseStartUnavailable(fmt.Sprintf("zcp could not read the branch %q of the repository %q from HQ: %v.", branch, repo, cause))
}

func leaseStartElsewhere(repo string) error {
	return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		fmt.Sprintf("This Mate is not in the application that holds the repository %q.", repo),
		"Acquiring again answers the same. Tell the person: this work needs the Mate back in that application, or a repository of the application it is in now.")
}

func leaseStartUnavailable(message string) error {
	return platform.NewPlatformError(platform.ErrPrerequisiteMissing, message, "Acquire again once HQ answers.")
}

// rewireJoined hands every lease of the branch's group (groupKey) but the
// ones this acquire took (fresh) the overlay with them in, under the group's
// lock (lockLeaseGroup); nil when it took none or the group has no other lease.
func rewireJoined(ctx context.Context, d LeaseDeps, groupKey, branch string, fresh []*groupMember) []LeaseRewire {
	if len(fresh) == 0 {
		return nil
	}
	unlock, lockErr := lockLeaseGroup(ctx, d.StateDir, groupKey, branch)
	if lockErr == nil {
		defer unlock()
	}
	group, err := leaseGroupRecords(d.StateDir, groupKey, branch)
	if err != nil {
		// No sibling is known, so none was sent the overlay: each lease
		// taken says so, rather than a rewire that silently did not run.
		out := make([]LeaseRewire, 0, len(fresh))
		for _, m := range fresh {
			out = append(out, LeaseRewire{Alias: m.rec.alias(), Note: fmt.Sprintf("zcp could not read the leases of branch %s (%v), so no other lease of it was handed an overlay with %s", branch, err, m.rec.alias())})
		}
		return out
	}
	joined := map[string]bool{}
	names := make([]string, 0, len(fresh))
	for _, m := range fresh {
		joined[m.rec.alias()] = true
		names = append(names, m.rec.alias())
	}
	others := slices.DeleteFunc(group, func(r leaseRecord) bool { return joined[r.alias()] })
	if len(others) == 0 {
		return nil
	}
	why := "with " + strings.Join(names, ", ")
	if lockErr != nil {
		out := make([]LeaseRewire, 0, len(others))
		for _, r := range others {
			out = append(out, LeaseRewire{Alias: r.alias(), Note: fmt.Sprintf("zcp sent %s no overlay %s (%v); %s sends it again", r.alias(), why, lockErr, resendCall(r.alias(), nil))})
		}
		return out
	}
	return rewireLeases(ctx, d, others, nil, why)
}

// Validate pool names before taking one key lock per pool.
func validateAcquirePools(pools []string) error {
	if len(pools) == 0 {
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			"acquire needs pool", "Pass the pool service's hostname as pool, or several as pools")
	}
	seen := map[string]bool{}
	for _, p := range pools {
		if seen[p] {
			return platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("pools names '%s' twice", p), "Name each pool once: a group holds one lease per pool")
		}
		seen[p] = true
	}
	return nil
}

// acquirePools returns each named pool's service in pools order, or the
// refusal of the first that is not in services or is not a Swarm pool.
func acquirePools(services []platform.ServiceStack, pools []string) ([]*platform.ServiceStack, error) {
	out := make([]*platform.ServiceStack, 0, len(pools))
	for _, pool := range pools {
		svc, err := FindService(services, pool)
		if err != nil {
			return nil, err
		}
		if err := checkPoolType(svc); err != nil {
			return nil, err
		}
		out = append(out, svc)
	}
	return out, nil
}

// unresolvedRepoRefusal refuses a pool that is no pool service before the
// repository, because the repository is only asked of a pool that exists.
func unresolvedRepoRefusal(services []platform.ServiceStack, pools []string, repoErr error) error {
	if _, poolErr := acquirePools(services, pools); poolErr != nil {
		return poolErr
	}
	return repoErr
}

// ConversationLeaseError identifies the conversation holding a branch requested by the Mate.
type ConversationLeaseError struct {
	*platform.PlatformError
	Alias string
}

func (e *ConversationLeaseError) Unwrap() error { return e.PlatformError }

// heldLease selects the records of this key the caller may reuse. Every
// requested pool is checked before any bearer write or resumed checkout.
func heldLease(d LeaseDeps, pool string, group []leaseRecord) ([]leaseRecord, error) {
	var records []leaseRecord
	for _, r := range group {
		if r.PoolHostname != pool {
			continue
		}
		switch {
		case r.HolderID != "" && !d.mateAcquire:
			return nil, mateHeldRefusal(r.alias())
		case r.HolderID == "" && d.mateAcquire:
			pe := platform.NewPlatformError(platform.ErrPermissionDenied,
				fmt.Sprintf("branch %s on pool %s is held by an agent's lease %s", r.Branch, pool, r.alias()),
				"Choose another branch or wait for the agent to release its lease")
			return nil, &ConversationLeaseError{PlatformError: pe, Alias: r.alias()}
		}
		records = append(records, r)
	}
	return records, nil
}

func resolveGroupPools(ctx context.Context, d LeaseDeps, pools []string, group []leaseRecord) ([]*groupMember, error) {
	members := make([]*groupMember, 0, len(pools))
	for _, pool := range pools {
		records, err := heldLease(d, pool, group)
		if err != nil {
			return nil, err
		}
		members = append(members, &groupMember{pool: pool, records: records})
	}
	// A CLI acquire has exactly one pool. Resolve an existing holding by
	// its recorded service id so a platform end also names its id release.
	if d.mateAcquire && len(members[0].records) > 0 {
		r := members[0].records[0]
		rp, gone, err := recordPool(ctx, d, r)
		if gone != "" {
			return nil, lostAcquireRefusal(r, gone)
		}
		if err != nil {
			return nil, err
		}
		members[0].rp = rp
		return members, nil
	}
	services, err := ListProjectServicesDirect(ctx, d.Client, d.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("list services: %w", err)
	}
	svcs, err := acquirePools(services, pools)
	if err != nil {
		return nil, err
	}
	for i, m := range members {
		svc := svcs[i]
		token, missing, err := readPoolBearer(ctx, d, svc)
		if err != nil {
			return nil, err
		}
		if missing != nil {
			return nil, missing.refusal()
		}
		m.rp = orchestratorClient(d, svc, token)
	}
	return members, nil
}

// resolveGroupRepo is the clone URL a group acquire clones, as it was given
// (DP-18) — repo, else the repository every pool that records one agrees on
// (agreeing by identity, topology.SameRepoURL). One pool is resolveLeaseRepo
// exactly. Pools of several repositories are refused with one acquire of
// branch per repository.
func resolveGroupRepo(d LeaseDeps, pools []string, repo, branch string) (string, error) {
	if len(pools) == 1 || strings.TrimSpace(repo) != "" {
		return resolveLeaseRepo(d, pools[0], repo)
	}
	var agreed string
	var named []string
	for _, p := range pools {
		have := d.poolRepository(p).Repo
		if have == "" {
			continue
		}
		named = append(named, p+": "+have)
		if agreed == "" {
			agreed = have
		} else if !topology.SameRepoURL(agreed, have) {
			return "", platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("Pools %s record different repositories (%s)", strings.Join(pools, ", "), strings.Join(named, "; ")),
				"One acquire leases the pools of one repository, and a branch is one change across several. Acquire it per repository: "+strings.Join(acquirePerRepository(d, pools, branch), ", then "))
		}
	}
	if agreed == "" {
		return "", platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("acquire needs repo: pools %s have no repository recorded", strings.Join(pools, ", ")),
			"Pass the clone URL as repo (https://host/owner/repo). A pool's repository is the one its stand-up records: zerops_standup records it for a pool that has none")
	}
	return validateLeaseRepo(agreed)
}

// acquirePerRepository is the acquire of branch for each repository pools
// record, in their order, written as the call is made.
func acquirePerRepository(d LeaseDeps, pools []string, branch string) []string {
	var calls []string
	left := slices.Clone(pools)
	for len(left) > 0 {
		repo := d.poolRepository(left[0]).Repo
		var same, others []string
		for _, p := range left {
			if have := d.poolRepository(p).Repo; have == repo || (repo != "" && topology.SameRepoURL(repo, have)) {
				same = append(same, strconv.Quote(p))
			} else {
				others = append(others, p)
			}
		}
		left = others
		target := "pool=" + same[0]
		if len(same) > 1 {
			target = "pools=[" + strings.Join(same, ",") + "]"
		}
		if repo == "" {
			target += ` repo="<https clone url>"`
		}
		calls = append(calls, fmt.Sprintf(`zerops_lease action="acquire" %s branch=%q`, target, branch))
	}
	return calls
}

// leaseKeyLockPath is the lock file of one key — the canonical repository
// (case folded, as SameRepoURL compares), the branch and the pool — hashed, so
// a repository URL never names a path.
func leaseKeyLockPath(stateDir, repo, branch, pool string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(topology.CanonicalRepoURL(repo)) + "\x00" + branch + "\x00" + pool))
	return filepath.Join(stateDir, leaseLocksDir, "lease-"+hex.EncodeToString(sum[:16])+".lock")
}

// lockLeaseKeys holds the key of every pool (lockLeaseKey) — taken in the
// pools' sorted order, so two group acquires naming the same pools never wait
// on each other crosswise — and returns the release of them all. The locks
// span the held-lease check, the reservation, the record, the checkout and the supervisor swap:
// two acquires of one key cannot both reserve, and the one that waited finds
// the other's outcome, while acquires of other keys run on.
func lockLeaseKeys(ctx context.Context, stateDir, repo, branch string, pools []string) (func(), error) {
	if stateDir == "" {
		return nil, errors.New("lock lease keys: no state directory")
	}
	if err := os.MkdirAll(filepath.Join(stateDir, leaseLocksDir), 0o700); err != nil {
		return nil, fmt.Errorf("create lease lock directory: %w", err)
	}
	var releases []func()
	release := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	for _, p := range slices.Sorted(slices.Values(pools)) {
		rel, err := lockLeaseKey(ctx, leaseKeyLockPath(stateDir, repo, branch, p))
		if err != nil {
			release()
			return nil, fmt.Errorf("lock the lease of %s on pool %s: %w", branch, p, err)
		}
		releases = append(releases, rel)
	}
	return release, nil
}

// leaseGroupLockPath is the lock file of one group (DP-17) — its key
// (leaseGroupKey) and the branch — hashed, so a repository URL never names a
// path.
func leaseGroupLockPath(stateDir, key, branch string) string {
	sum := sha256.Sum256([]byte(key + "\x00" + branch))
	return filepath.Join(stateDir, leaseLocksDir, "group-"+hex.EncodeToString(sum[:16])+".lock")
}

// lockLeaseGroup holds the lock of the group of key and branch (a flock,
// waited for until ctx ends, across this process's calls and every zcp
// process sharing the state directory). A change of the group's membership
// and every rewire of its leases hold it: a release from the rewire of the
// lease's siblings through the drop of its record, an acquire's rewire from
// reading zcp's records through the sends. So a rewire computed while a lease
// is still recorded is never sent after a release dropped it, and two
// releases of one group never each leave a sibling wired to the other's
// container (DP-26). A lease of no repository zcp knows (key "") is a group
// of one: nothing is held. The caller MUST call the returned release function.
func lockLeaseGroup(ctx context.Context, stateDir, key, branch string) (func(), error) {
	if stateDir == "" || key == "" {
		return func() {}, nil
	}
	if err := os.MkdirAll(filepath.Join(stateDir, leaseLocksDir), 0o700); err != nil {
		return nil, fmt.Errorf("create lease lock directory: %w", err)
	}
	unlock, err := lockLeaseKey(ctx, leaseGroupLockPath(stateDir, key, branch))
	if err != nil {
		return nil, fmt.Errorf("lock the leases of branch %s: %w", branch, err)
	}
	return unlock, nil
}

// lockAcquireGroup holds, for an acquire of an HQ branch, the group's lock
// (groupKey) and, for every acquire, the keys of repo's branch on pools.
func lockAcquireGroup(ctx context.Context, stateDir, groupKey, repo, branch string, pools []string, hqBranch bool) (func(), func(), error) {
	unlockGroup := func() {}
	if hqBranch {
		release, err := lockLeaseGroup(ctx, stateDir, groupKey, branch)
		if err != nil {
			return nil, nil, fmt.Errorf("hold the HQ lease group: %w", err)
		}
		unlockGroup = sync.OnceFunc(release)
	}
	unlock, err := lockLeaseKeys(ctx, stateDir, repo, branch, pools)
	if err != nil {
		unlockGroup()
		return nil, nil, fmt.Errorf("hold the pool keys: %w", err)
	}
	return unlockGroup, sync.OnceFunc(unlock), nil
}

// leaseReleaseGroupWait bounds a release's wait for its branch's lock: a
// sibling's release holds it across its rewire and its own reset, and the
// release that waited reads its container again once it holds it, so a
// longer wait buys nothing but a call that hangs.
const leaseReleaseGroupWait = 2 * time.Minute

// lockReleaseGroup is lockRecordGroup for a release of recs (records of one
// group), and inside it each record's key lock (lockReleaseKeys) — order group,
// then key: an acquire lets go of its keys before it takes the group's lock
// (rewireJoined), so no cycle forms, and an acquire that would answer a lease
// reused waits until the release has dropped it or refused. Both waits share
// one bound, d.GroupLockWait (leaseReleaseGroupWait): a lock still held then
// refuses the release, nothing released, naming again — the call that
// releases it once the other call answered.
func lockReleaseGroup(ctx context.Context, d LeaseDeps, recs []leaseRecord, again string) (func(), error) {
	wait := cmp.Or(d.GroupLockWait, leaseReleaseGroupWait)
	lctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	branch := recordBranch(recs[0])
	unlockGroup, err := lockRecordGroup(lctx, d.StateDir, recs[0])
	if err != nil {
		return nil, releaseLockRefusal(ctx, err, fmt.Sprintf("another zcp call held the leases of branch %s for over %s — a release of another of its leases, across its reset, or an acquire's rewire", branch, wait), again)
	}
	unlockKeys, err := lockReleaseKeys(lctx, d.StateDir, recs)
	if err != nil {
		unlockGroup()
		return nil, releaseLockRefusal(ctx, err, fmt.Sprintf("an acquire of branch %s held its lease's key for over %s — across its reservation and checkout", branch, wait), again)
	}
	return func() {
		unlockKeys()
		unlockGroup()
	}, nil
}

// releaseLockRefusal is a release's refusal of a lock wait that ran out (held
// says by whom); any other error of the lock is err itself.
func releaseLockRefusal(ctx context.Context, err error, held, again string) error {
	if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		pe := platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			"Nothing was released: "+held,
			"Release again once that call has answered: "+again)
		pe.Cause = err
		return pe
	}
	return err
}

// lockReleaseKeys holds the key lock of every record in recs — its
// repository, branch and pool, as an acquire of it takes it (leaseKeyLockPath)
// — each once, in lockLeaseKeys' order (the pools sorted), so a release and a
// group acquire never wait on each other crosswise; none for a record that
// names no repository, which the release refused before. It returns the
// release of them all.
func lockReleaseKeys(ctx context.Context, stateDir string, recs []leaseRecord) (func(), error) {
	type key struct{ repo, branch, pool string }
	var keys []key
	for _, r := range recs {
		if repo := recordRepo(r); repo != "" {
			keys = append(keys, key{repo, recordBranch(r), r.PoolHostname})
		}
	}
	slices.SortFunc(keys, func(a, b key) int {
		return cmp.Or(strings.Compare(a.repo, b.repo), strings.Compare(a.branch, b.branch), strings.Compare(a.pool, b.pool))
	})
	var releases []func()
	release := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	if len(keys) > 0 {
		if err := os.MkdirAll(filepath.Join(stateDir, leaseLocksDir), 0o700); err != nil {
			return nil, fmt.Errorf("create lease lock directory: %w", err)
		}
	}
	// Two records can name one key in different spellings of the repository
	// (case): one lock path is taken once — flock on a second open of it
	// would wait on this call's own hold.
	locked := map[string]bool{}
	for _, k := range keys {
		path := leaseKeyLockPath(stateDir, k.repo, k.branch, k.pool)
		if locked[path] {
			continue
		}
		locked[path] = true
		rel, err := lockLeaseKey(ctx, path)
		if err != nil {
			release()
			return nil, fmt.Errorf("lock the lease of %s on pool %s: %w", k.branch, k.pool, err)
		}
		releases = append(releases, rel)
	}
	return release, nil
}

// lockRecordGroup is lockLeaseGroup of rec's group.
func lockRecordGroup(ctx context.Context, stateDir string, rec leaseRecord) (func(), error) {
	if recordRepo(rec) == "" {
		return nil, recordWithoutRepo(rec.alias())
	}
	return lockLeaseGroup(ctx, stateDir, rec.groupKey(), recordBranch(rec))
}

// lockLeaseTargetGroup is lockLeaseGroup of the group of the lease a target
// names (its record's group key and its branch).
func lockLeaseTargetGroup(ctx context.Context, stateDir string, lease LeaseTargetInfo) (func(), error) {
	key := leaseGroupKey(lease.Repo, lease.HQ)
	if key == "" {
		return nil, recordWithoutRepo(lease.Alias)
	}
	return lockLeaseGroup(ctx, stateDir, key, cmp.Or(lease.Branch, leaseDefaultBranch))
}

// reuseHeldLease checks the lease zcp already holds of branch on pool — one of the
// group's records there that the orchestrator still reserves, as status
// reports it (held, or unmounted with what it lacks), the earliest acquired
// when an older zcp left several — marked reused; false when there is none. A
// record of the key whose lease ended (lost), with none held beside it,
// refuses the acquire: zcp keeps one record per repository, branch and pool,
// and only a release drops a lost one (DP-2).
//
// Whether the held lease's checkout finished is the container's fact, never
// the record's (leaseRecord): it runs under the acquire's key lock, so the
// container decides (resumeHeldCheckout). One whose branch was cut is reused,
// only the checkout's steps that change no work run in it again; one holding
// nothing of the agent's — zcp stopped mid-checkout — gets the whole checkout
// now and is returned not found, for the acquire to finish as a lease it
// takes (prepare, supervisor, dev servers), as is one whose install did not
// end well (leaseInstalledRead); one holding anything else is refused. Either way a checkout that ran returns its record as checkedOut,
// with the base it recorded, which the group's later cuts start from. A parked lease, and a zcp with no ssh, cannot be asked: the lease
// is reused as it stands.
func reuseHeldLease(ctx context.Context, d LeaseDeps, m *groupMember, repoURL, branch, base, from string) (held LeaseView, found bool, checkedOut *leaseRecord, err error) {
	if len(m.records) == 0 {
		return LeaseView{}, false, nil, nil
	}
	pool := m.pool
	own := make(map[string]leaseRecord, len(m.records))
	for _, r := range m.records {
		own[r.alias()] = r
	}
	d.heldKey = m.records[0].keyPath(d.StateDir)
	views, err := listPoolLeases(ctx, d, listingResolver(d), pool, m.records, true)
	if err != nil {
		return LeaseView{}, false, nil, err
	}
	var heldView, unverified, lost *LeaseView
	for _, v := range views {
		if _, ok := own[v.Alias]; !ok {
			continue
		}
		switch v.State {
		case LeaseStateHeld, LeaseStateUnmounted, LeaseStateParked:
			switch {
			case v.Unverified:
				if unverified == nil {
					unverified = &v
				}
			case heldView == nil || compareLeaseAcquiredAt(v.AcquiredAt, heldView.AcquiredAt) < 0:
				heldView = &v
			}
		case LeaseStateReleased:
			rec := own[v.Alias]
			rec.canDrop = true
			if _, dropErr := dropLostLease(ctx, d, rec, v.Note); dropErr != nil {
				return LeaseView{}, false, nil, dropErr
			}
		case LeaseStateLost:
			if lost == nil {
				lost = &v
			}
		}
	}
	switch {
	case heldView != nil:
		if r := own[heldView.Alias]; r.Caller && !d.callerAcquire {
			// The agent's acquire takes a caller's copy over (DP-44), as
			// its own work from now: an Accept's take before it never
			// releases it as older work. The copy stays the one acquisition
			// its runs and its status report.
			r.Caller, r.TakenOverAt = false, time.Now().UTC().Format(time.RFC3339Nano)
			if kept, err := rewriteLeaseRecord(d.StateDir, r); err != nil || kept != "" {
				heldView.Note = joinNotes(heldView.Note, "zcp could not record the copy as yours: "+cmp.Or(kept, errorNote(err)))
			} else {
				own[heldView.Alias], heldView.Caller = r, false
			}
		}
		if d.SSH != nil && heldView.State != LeaseStateParked {
			rec, got, note, err := resumeHeldCheckout(ctx, d, own[heldView.Alias], repoURL, branch, base, from, heldView.State == LeaseStateUnmounted)
			switch {
			case err != nil:
				return LeaseView{}, false, nil, err
			case !got.resumed:
				return LeaseView{}, false, &rec, nil
			}
			heldView.Note = joinNotes(heldView.Note, note)
			heldView.Start = rec.Start
			heldView.Reused = true
			if got.uninstalled != "" {
				if m.holdFinishing(d.StateDir, repoURL, branch) {
					m.uninstalled = got.uninstalled
					return *heldView, false, &rec, nil
				}
				heldView.Note = joinNotes(heldView.Note, leaseInstallingNote)
			}
			version, current := heldSupervisorNote(ctx, d, heldView.Alias)
			heldView.Note = joinNotes(heldView.Note, current)
			heldView.SupervisorVersion = cmp.Or(heldView.SupervisorVersion, version)
			return *heldView, true, &rec, nil
		}
		heldView.Reused = true
		return *heldView, true, nil, nil
	case unverified != nil:
		// Maybe another holder's container: never handed back reused.
		pe := platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("zcp's lease of branch %s on pool '%s', %s, cannot be verified as still zcp's (%s), and zcp keeps one lease per repository, branch and pool", branch, pool, unverified.Alias, unverified.Note),
			fmt.Sprintf("Acquire again once the pool's orchestrator answers: zerops_lease action=status pool=%s asks it again — a lease that is still zcp's is reused, one that is not is reported lost", pool))
		return LeaseView{}, false, nil, &LeasePrerequisiteError{PlatformError: pe, cause: prerequisiteHoldingUnverified, pool: pool, branch: branch, alias: unverified.Alias}
	case lost != nil:
		return LeaseView{}, false, nil, lostAcquireRefusal(own[lost.Alias], lost.Note)
	}
	return LeaseView{}, false, nil, nil
}

func lostAcquireRefusal(r leaseRecord, why string) error {
	pe := platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		fmt.Sprintf("zcp's lease of branch %s on pool '%s', %s, is lost (%s), and zcp keeps one lease per repository, branch and pool", recordBranch(r), r.PoolHostname, r.alias(), why),
		"Drop its record, then acquire again: "+r.releaseCall())
	return &LeasePrerequisiteError{PlatformError: pe, cause: prerequisiteHoldingLost, pool: r.PoolHostname, branch: recordBranch(r), alias: r.alias()}
}

// resumeHeldCheckout runs the checkout of rec, a lease of branch zcp holds,
// under the acquire's key lock as one script that decides in the container
// (resumeLeaseCheckout): the branch cut already — only the steps that change
// no work ran (resumed) — or nothing of the agent's there, so the whole
// checkout ran, cut from base. What it learnt that the record lacks — the
// base a new branch was cut from, the container's stable number — is
// recorded. fixAlias puts back the lease's ssh alias first (a lease status
// reports unmounted may lack it). Any failure refuses the acquire, the lease
// and its record as they were: an ssh that does not answer is never read as
// a checkout that did not happen.
func resumeHeldCheckout(ctx context.Context, d LeaseDeps, rec leaseRecord, repoURL, branch, base, from string, fixAlias bool) (leaseRecord, leaseCheckedOut, string, error) {
	note := ""
	if fixAlias {
		note = d.Host.refreshAliases(ctx, d)
	}
	got, err := resumeLeaseCheckout(ctx, d, rec, repoURL, branch, base, from)
	if err != nil {
		return rec, got, note, err
	}
	if got.warm == leaseWarmDiscarded {
		note = joinNotes(note, discardedWarmNote)
	}
	note = joinNotes(note, leaseUnsetNote(got.unset))
	hadStart := rec.Start != nil
	changed := false
	if rec.Base == "" && got.base != "" {
		rec.Base, changed = got.base, true
	}
	if rec.Start != nil && rec.Base == "" && !got.resumed && got.base == "" {
		rec.Start, rec.StartHead, rec.Combine, changed = nil, "", nil, true
	}
	if rec.StableNumber == 0 && got.stableNumber != 0 {
		rec.StableNumber, changed = got.stableNumber, true
	}
	if changed {
		if kept, werr := rewriteLeaseRecord(d.StateDir, rec); werr != nil || kept != "" {
			if hadStart {
				return rec, got, note, fmt.Errorf("record the start of lease %s: %s", rec.alias(), cmp.Or(kept, errorNote(werr)))
			}
			note = joinNotes(note, fmt.Sprintf("the commit the branch was cut from and the container's stable number could not be recorded (%s)", cmp.Or(kept, errorNote(werr))))
		}
	}
	return rec, got, note, nil
}

// recordedBase is the main commit the repository's branch was cut from, of
// group (records of one repository and branch): the earliest acquired
// record's that keeps one; "" when none does (the branch was tracked
// from origin, or the records predate keeping it), so a new branch is cut from
// the current origin/main.
func recordedBase(group []leaseRecord) string {
	for _, r := range group {
		if r.Base != "" {
			return r.Base
		}
	}
	return ""
}

// runMembers runs fn for every member at once and waits for them all; each
// fn touches only its own member.
func runMembers[M any](members []M, fn func(M)) {
	var wg sync.WaitGroup
	for _, m := range members {
		wg.Go(func() { fn(m) })
	}
	wg.Wait()
}

// renewGroupSupervisors runs while the key locks still exclude another
// acquire of these leases. A resumed checkout already held its lease.
func renewGroupSupervisors(ctx context.Context, d LeaseDeps, fresh []*groupMember) {
	if d.SSH == nil {
		return
	}
	runMembers(fresh, func(m *groupMember) {
		if !m.checkedOut {
			if err := renewLeaseSupervisor(ctx, d, m.rec.alias(), false); err != nil {
				m.view.Note = joinNotes(m.view.Note, scrubSecrets(leaseSupervisorRenewNote(err), leaseSecrets(d, m.pool)))
			}
		}
	})
}

// reserveMember reserves the member's container (DP-3: a clean, started
// container with no expiry, the request run to its own deadline), writes its
// record and gives it its alias and mount. A record that cannot be written
// hands the fresh container straight back.
func reserveMember(ctx context.Context, d LeaseDeps, m *groupMember, repoURL, branch string, placement *hq.RepoRef, decision leaseStartDecision) {
	rp := m.rp
	// Reservations an earlier zcp made and never recorded go back first.
	keyLock := leaseKeyLockPath(d.StateDir, repoURL, branch, m.pool)
	swept := sweepLeaseIntents(ctx, d, rp, keyLock)
	if d.reservationStartPassed() {
		m.err = reservationStartRefusal(branch, m.pool)
		return
	}
	// The orchestrator reserves the container before it answers: one cut
	// short by its caller would leave a container reserved, with no expiry,
	// for a lease zcp never received. The request runs to its own deadline
	// instead; a caller gone meanwhile makes the steps below fail, which hands
	// the container back. A zcp that dies before its record leaves the
	// intent, whose key finds the reservation again (DP-3). A create in
	// progress refuses it containers-preparing, reserving nothing: it is
	// retried within its own deadline (DP-27).
	acqCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), LeaseCallTimeout)
	reserveBegun := d.now()
	if err := d.holdPoolMemoryToAcquire(acqCtx, rp); err != nil {
		cancel()
		m.err = err
		return
	}
	coresNote := ""
	if d.mateAcquire {
		if err := d.holdWriterCores(acqCtx, rp); err != nil {
			coresNote = err.Error() // a writer on fewer cores still writes
		}
	}
	intent, err := writeLeaseIntent(d.StateDir, rp, keyLock, d.now())
	if err != nil {
		cancel()
		m.err = fmt.Errorf("nothing was reserved: %w", err)
		return
	}
	got, waitNote, err := acquireWhenReady(acqCtx, d, rp, intent.Key)
	timings := &LeaseTimings{ReserveMs: d.sinceMs(reserveBegun)}
	cancel()
	if err != nil {
		if reservedNothing(err) {
			intent.done()
		}
		m.err = leaseAcquireError(ctx, d, rp, err)
		return
	}
	waitNote = joinNotes(swept, coresNote, waitNote)
	rec := receivedPlace(rp, got)
	rec.Branch, rec.Repo, rec.AcquiredAt = branch, topology.CanonicalRepoURL(repoURL), time.Now().UTC().Format(time.RFC3339Nano)
	rec.HQ = placement
	rec.Start, rec.StartHead, rec.Combine = decision.Start, decision.Head, decision.Merge
	rec.Caller = d.callerAcquire
	if d.mateAcquire {
		var id [16]byte
		_, _ = rand.Read(id[:])
		rec.HolderID = hex.EncodeToString(id[:])
		rec.canDrop = true // A failed acquire hands its own reservation back.
	}
	// The alias file is root-read ssh config whose render refuses the whole
	// set over one record outside the shapes: such a container is never
	// recorded, so it never costs every other lease its stanza.
	switch {
	case !isLeaseAliasShape(rec.alias()):
		err = errors.New("the container's number makes no <pool>-<number> alias")
	case platform.ValidateContainerHostname(rec.ContainerHostname) != nil:
		err = errors.New("its container hostname is not node-id-<n>.runtime.<pool>.zerops")
	default:
		err = writeLeaseRecord(d.StateDir, rec)
	}
	if err != nil {
		// Without a record the lease is unusable and, with no expiry, the
		// container would stay reserved for good: hand it straight back (it is
		// clean, so no reset).
		// A failed hand-back keeps the intent: the next acquire on the pool
		// hands it back by its key.
		if _, relErr := rp.api.Release(context.WithoutCancel(ctx), rec.ContainerID, rec.Lease, false); relErr != nil {
			m.err = fmt.Errorf("record lease %s: %w (and handing the container back failed: container %s stays reserved on %s until the next acquire on the pool hands it back)", rec.alias(), err, rec.ContainerID, m.pool)
			return
		}
		intent.done()
		m.err = fmt.Errorf("record lease %s: %w (the container was handed back)", rec.alias(), err)
		return
	}
	intent.done() // the lease is recorded
	m.rec, m.reserved = rec, true
	m.view = rec.view(LeaseStateHeld)
	m.view.Note = waitNote
	m.view.Timings = timings
	attachBegun := d.now()
	note := d.Host.attach(ctx, d, rec)
	timings.AttachMs = d.sinceMs(attachBegun)
	if note != "" {
		// The lease is real and stays recorded; zcp init (or the next status)
		// finds the alias or mount missing and restores it.
		m.view.State = LeaseStateUnmounted
		m.view.Note = joinNotes(m.view.Note, note)
	}
}

func receivedPlace(rp *resolvedPool, got platform.SwarmAcquired) leaseRecord {
	return leaseRecord{
		PoolHostname: rp.svc.Name, PoolServiceID: rp.svc.ID,
		ContainerID: got.Container.ID, ContainerNumber: got.Container.Number,
		ContainerHostname: got.Container.Hostname, Lease: got.Lease.Secret(),
		AppVersionID: got.Container.AppVersionID,
	}
}

// checkoutMembers checks every new member out on the branch: the first alone,
// cut — when the branch is new to origin — from base, else from what its own
// checkout found on origin/main, or on origin/<from> when from names a branch;
// then the others at once, from the commit the first was cut from, so every
// member starts from one commit. A member from did not cut says so
// (fromNotAppliedNote). A member
// cut new keeps that commit in its record. A failed checkout hands its own
// container back (abandonLease) and is the member's error. A member waits for
// the others' reservations and the first checkout, minutes on a pool still
// preparing a container, so the orchestrator is asked right before each
// checkout and before its record is written again whether the container is
// still the member's (DP-2): one that is not is never checked out or written
// over — its record is dropped while it is still its own, the container never
// handed back — and one the orchestrator does not answer about is not checked
// out; either is the member's error.
func checkoutMembers(ctx context.Context, d LeaseDeps, fresh []*groupMember, repoURL, branch, base, from string) {
	if len(fresh) == 0 {
		return
	}
	groupBase := base
	checkout := func(m *groupMember, cutFrom string) string {
		if m.view.Timings != nil {
			begun := d.now()
			defer func() { m.view.Timings.CheckoutMs = d.sinceMs(begun) }()
		}
		switch v := renewOwnership(ctx, d, m.rp, m.rec); {
		case v.own.lost():
			m.err, m.reserved = memberEnded(ctx, d, m.rec, v.why, "before its checkout, so nothing was checked out in it"), false
			return ""
		case v.own == leaseUnverified:
			m.err = unverifiedLeaseRefusal(m.rec.alias(), "checked out", v)
			return ""
		}
		got, err := checkoutLease(ctx, d, m.rec, repoURL, branch, cutFrom, from)
		if err != nil {
			m.err = abandonLease(ctx, d, m.rec, err)
			m.reserved = false
			return ""
		}
		if got.warm == leaseWarmDiscarded {
			m.view.Note = joinNotes(m.view.Note, discardedWarmNote)
		}
		m.view.Note = joinNotes(m.view.Note, leaseUnsetNote(got.unset))
		m.view.Note = joinNotes(m.view.Note, fromNotAppliedNote(branch, from, groupBase, got.base))
		hasStart := m.rec.Start != nil
		if got.base != "" || got.stableNumber != 0 || hasStart {
			// Recorded before the keys are let go and before any rewire, so
			// every overlay computed from here on finds the new lease's
			// preview port.
			if v := renewOwnership(ctx, d, m.rp, m.rec); v.own.lost() {
				m.err, m.reserved = memberEnded(ctx, d, m.rec, v.why, "during its checkout, which may have reached the container's next holder"), false
				return ""
			}
			m.rec.Base, m.rec.StableNumber = got.base, got.stableNumber
			if got.base == "" && cutFrom == "" {
				m.rec.Start, m.rec.StartHead, m.rec.Combine = nil, "", nil
				m.view.Start = nil
			} else if hasStart && m.rec.Base == "" {
				m.rec.Base = cutFrom
			}
			switch kept, err := rewriteLeaseRecord(d.StateDir, m.rec); {
			case err != nil:
				if hasStart {
					m.err = fmt.Errorf("record the start of lease %s: %w", m.rec.alias(), err)
					return ""
				}
				m.view.Note = joinNotes(m.view.Note, fmt.Sprintf("the commit the branch was cut from and the container's stable number could not be recorded (a lease of this branch acquired later is cut from origin/main, and no sibling gets this lease's preview URL): %v", err))
			case kept != "":
				// Still the member's by the renew: handed back with the
				// group, released only once a renew agrees again.
				m.err = platform.NewPlatformError(platform.ErrPrerequisiteMissing,
					fmt.Sprintf("Lease %s was checked out, but zcp did not write its record again: %s", m.rec.alias(), kept),
					"zerops_lease action=status shows which lease the alias names now")
				return ""
			}
		}
		return got.base
	}
	if cut := checkout(fresh[0], base); cut != "" {
		base = cut
	}
	if fresh[0].err != nil {
		return
	}
	runMembers(fresh[1:], func(m *groupMember) { checkout(m, base) })
}

// refuseMainLease refuses an acquire that names no branch, and one of the
// repository's default branch (leaseDefaultBranch): no lease holds main —
// work happens on a branch of the agent's own, which base, from, ask or
// combine only start.
func refuseMainLease(branch string) error {
	if branch == "" {
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			"An acquire needs branch, the branch of your own the lease holds: nothing was acquired",
			fmt.Sprintf("Pass branch=<new branch>; base, from, ask and combine only say where it starts, %s when none does", leaseDefaultBranch))
	}
	if branch != leaseDefaultBranch {
		return nil
	}
	return platform.NewPlatformError(platform.ErrInvalidParameter,
		fmt.Sprintf("A lease never holds %s, the repository's default branch: nothing was acquired", leaseDefaultBranch),
		fmt.Sprintf("Work on a branch of your own: zerops_lease action=acquire pool=<pool> branch=<new branch> cuts it from %s", leaseDefaultBranch))
}

// validateLeaseFrom refuses a from that is not a branch a lease takes or that
// is the branch itself; "" (cut from main) passes.
func validateLeaseFrom(branch, from string) error {
	switch {
	case from == "":
		return nil
	case validateLeaseBranch(from) != nil:
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			"from is not a branch name a lease takes",
			"Name the branch a new branch is cut from: letters, digits and . _ / - only, starting with a letter or digit (e.g. from=pool-previews)")
	case from == branch:
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			"from names the branch itself, and a branch is never cut from itself",
			"Leave from out to check the branch out as origin has it, or name the branch a new one is cut from")
	}
	return nil
}

// fromNotAppliedNote says why a lease checked out with from was not cut from
// it — the branch is on origin (tracked: cut is "") or the group cut it
// before (groupBase) — and "" when it was, or when there was no from.
func fromNotAppliedNote(branch, from, groupBase, cut string) string {
	switch {
	case from == "":
		return ""
	case groupBase != "":
		return fmt.Sprintf("branch %s was cut before for this branch's other leases (from commit %s), so this lease starts from that commit too; from=%s was not applied", branch, groupBase, from)
	case cut == "":
		return fmt.Sprintf("branch %s is already on origin, so it was checked out as it is there; from=%s cuts only a branch origin does not have yet", branch, from)
	}
	return ""
}

// memberEnded is the error of a group acquire's member whose lease ended
// outside zcp (why) — when says when, and what it means — once its record is
// dropped while it is still its own, with its mount and alias stanza
// (dropLostLease). The container is free or another holder's, so it is never
// handed back.
func memberEnded(ctx context.Context, d LeaseDeps, rec leaseRecord, why, when string) error {
	msg := fmt.Sprintf("Lease %s ended outside zcp %s (%s)", rec.alias(), when, why)
	switch v, err := dropLostLease(context.WithoutCancel(ctx), d, rec, why); {
	case err != nil:
		msg += fmt.Sprintf("; its record could not be dropped: %v", err)
	case v.recordKept != "":
		msg += "; " + v.recordKept
	default:
		msg += "; its record is dropped"
	}
	return platform.NewPlatformError(platform.ErrPrerequisiteMissing, msg, leaseGoneNext)
}

// groupRefusal is the refusal of a group acquire a member failed: the first
// failing member's own error (in the pools' order) carrying every other
// member's failure, where each other container this call reserved went once
// handed back, and which leases held before the call stay. A container that
// could not be handed back stays reserved and recorded, and the suggestion
// names the release that frees it. One pool is that pool's error. It is
// a LeasePoolFullError only when a full pool is all that failed: a place freed
// there would serve no acquire another failure refuses.
func groupRefusal(ctx context.Context, d LeaseDeps, members []*groupMember) error {
	var primary error
	var full *LeasePoolFullError
	onlyFull := true
	var extra, next []string
	for _, m := range members {
		if m.err == nil {
			continue
		}
		onlyFull = onlyFull && errors.As(m.err, &full)
		if primary == nil {
			primary = m.err
			continue
		}
		extra = append(extra, "also "+errorNote(m.err))
	}
	var back []*groupMember
	for _, m := range members {
		if m.reserved && m.uninstalled == "" {
			back = append(back, m)
		}
	}
	outcomes := make([]struct{ what, next string }, len(back))
	var wg sync.WaitGroup
	for i, m := range back {
		wg.Go(func() {
			// The caller's context may be what ended the call; the container
			// must still go back.
			view, err := releaseAndDetach(context.WithoutCancel(ctx), d, m.rec, m.rec.alias())
			what, then := handBackOutcome(m.rec, view, err)
			outcomes[i].what = m.rec.alias() + ", which this call also reserved: " + what
			if err != nil {
				outcomes[i].next = then
			}
		})
	}
	wg.Wait()
	for _, o := range outcomes {
		extra = append(extra, o.what)
		if o.next != "" {
			next = append(next, o.next)
		}
	}
	for _, m := range members {
		if m.uninstalled != "" {
			extra = append(extra, m.rec.alias()+" was held for this branch before this call and stays held")
		}
		if m.held != nil {
			extra = append(extra, m.held.Alias+" was held for this branch before this call and stays held")
		}
	}
	if len(extra) == 0 {
		return primary
	}
	var pe *platform.PlatformError
	if !errors.As(primary, &pe) {
		return fmt.Errorf("%w (%s)", primary, strings.Join(append(extra, next...), "; "))
	}
	out := *pe
	out.Message += "; " + strings.Join(extra, "; ")
	if len(next) > 0 {
		out.Suggestion = strings.TrimSuffix(strings.TrimSpace(out.Suggestion), ".")
		if out.Suggestion != "" {
			out.Suggestion += ". "
		}
		out.Suggestion += strings.Join(next, ". ")
	}
	if onlyFull && errors.As(primary, &full) {
		kept := *full
		kept.PlatformError = &out
		return &kept
	}
	return &out
}

// recordRepo is the canonical repository a record's lease is of; "" for a
// record that predates keeping it, which every verb that keys by it refuses
// (recordWithoutRepo).
func recordRepo(r leaseRecord) string {
	return topology.CanonicalRepoURL(r.Repo)
}

// leaseGroupKey names, beside the branch, the group a lease of repo is of
// (DP-17): the application of a repository on the Mate's HQ (placed) — a
// branch names one change across all the application's repositories — or,
// for a repository outside HQ, which belongs to no application, the
// repository itself; "" when zcp knows no repository of the lease, a group of
// one. Sync, checkout and every other git step stay the repository's own.
func leaseGroupKey(repo string, placed *hq.RepoRef) string {
	repo = topology.CanonicalRepoURL(repo)
	switch {
	case repo == "":
		return ""
	case placed != nil && placed.AppID != "":
		return appGroupKey(placed.AppID)
	}
	return "repo\x00" + strings.ToLower(repo)
}

// appGroupKey is the group key of the leases placed in HQ application app.
func appGroupKey(app string) string { return "app\x00" + app }

// groupKey is the key of the record's group (leaseGroupKey).
func (r leaseRecord) groupKey() string { return leaseGroupKey(r.Repo, r.HQ) }

// recordWithoutRepo is the refusal of a verb that keys a lease by its
// repository when the lease's record names none: it predates zcp keeping one,
// and keying it by "" would take a second container of its branch or skip it
// on a release.
func recordWithoutRepo(alias string) error {
	return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		fmt.Sprintf("Lease %s has a record that names no repository (it predates zcp keeping one), so zcp cannot tell which repository's lease of its branch it is", alias),
		"Tell the person: the record .zcp/state/leases/"+alias+".json needs its repository (the pool's ServiceMeta remoteUrl, canonical form) written by hand before zcp acquires or releases on its branch. Nothing was changed")
}

// recordBranch is a record's branch; an empty one is main, as an acquire
// without a branch is.
func recordBranch(r leaseRecord) string { return cmp.Or(r.Branch, leaseDefaultBranch) }

// leaseGroupRecords is zcp's records of one group (key, leaseGroupKey) and
// branch — whatever state the orchestrator gives each — earliest acquired
// first, the alias breaking a tie.
func leaseGroupRecords(stateDir, key, branch string) ([]leaseRecord, error) {
	records, err := readLeaseRecords(stateDir)
	if err != nil {
		return nil, err
	}

	var group []leaseRecord
	for _, r := range records {
		if recordBranch(r) == branch && recordRepo(r) == "" {
			return nil, recordWithoutRepo(r.alias())
		}
		if recordBranch(r) == branch && r.groupKey() == key {
			group = append(group, r)
		}
	}
	return orderedLeaseGroup(group), nil
}

func orderedLeaseGroup(group []leaseRecord) []leaseRecord {
	slices.SortFunc(group, func(a, b leaseRecord) int {
		return cmp.Or(compareLeaseAcquiredAt(a.AcquiredAt, b.AcquiredAt), cmp.Compare(a.alias(), b.alias()))
	})
	return group
}

func compareLeaseAcquiredAt(a, b string) int {
	// The times are UTC. Drop Z so a whole second sorts before its fractions.
	return cmp.Compare(strings.TrimSuffix(a, "Z"), strings.TrimSuffix(b, "Z"))
}

// releaseMember is one lease of a branch's release.
type releaseMember struct {
	rec   leaseRecord
	guard leaseGuardResult
	// work is the unsaved work the guard found; err is why the guard could
	// not tell (a refusal of the branch).
	work unsavedWork
	held LeaseUnsavedWork
	// content is what the work's paths hold, for the discard mark (readLoss).
	content string
	err     error
	view    LeaseView
	// settled is proven by the final checkout read of an automatic release:
	// the copy holds nothing past the settled head (checkoutSettled).
	settled bool
	// wake is what the release did to read a parked lease (DP-28).
	wake       leaseWake
	wakeFailed bool
	// verdict is whose its container is, as the orchestrator answered before
	// anything else (readLeaseOwnership). lost is why the lease is no longer
	// zcp's — its verdict, or what the release's own steps found (endedOnCall:
	// a start refused held-by-other that a renew confirms, or the renew right
	// before its guard) — "" while it may still be.
	verdict     leaseVerdict
	lost        string
	endedOnCall bool
}

// refuses reports whether the lease holds work or could not be checked, which
// keeps its whole branch.
func (m *releaseMember) refuses() bool { return m.err != nil || m.work.any() }

// LeaseReleaseGroupChange checks the whole branch before releasing any copy
// (DP-23). One discard mark covers every holding. A lost copy needs only
// local cleanup. An unverified copy stays held even after confirmation.
// A copy that joins after the first read stays and gets the new overlay.
// If a release fails, its copy also gets the overlay of the survivors (DP-26).
//
// takenAt answers the acquire time of the lease the caller itself took under
// an alias, "" when it took none; nil: it took none at all. A forced release of
// a branch whose earlier lease ended is refused for a newer one the caller did
// not take, before anything is read or marked (LeaseReleaseBy.refuseForcedAgain).
func LeaseReleaseGroupChange(ctx context.Context, d LeaseDeps, repo, branch string, discard LeaseDiscard, takenAt func(alias string) string) (LeaseChange, error) {
	var refusal error
	var confirm func([]LeaseTargetInfo) bool
	if discard.Asked {
		confirm = func(leases []LeaseTargetInfo) bool {
			refusal = refuseForcedGroupAgain(d.StateDir, repo, leases, takenAt)
			return refusal == nil
		}
	}
	change, err := leaseReleaseGroupChange(ctx, d, repo, branch, discard, confirm, "", true)
	if refusal != nil {
		return LeaseChange{}, refusal
	}
	if done, ok := branchReleasedAlready(d.StateDir, repo, branch, err); ok {
		return done, nil
	}
	return change, err
}

// refuseForcedGroupAgain is LeaseReleaseBy.refuseForcedAgain on the leases a
// forced release of their branch takes, whichever alias the earlier one had; a
// release that names repo was about that repository alone.
func refuseForcedGroupAgain(stateDir, repo string, leases []LeaseTargetInfo, takenAt func(alias string) string) error {
	for _, l := range leases {
		rec, held, err := readLeaseRecord(stateDir, l.Alias)
		if err != nil || !held || rec.AcquiredAt != l.AcquiredAt {
			continue
		}
		var by LeaseReleaseBy
		if takenAt != nil {
			by.AcquiredAt = takenAt(l.Alias)
		}
		if err := by.refuseForcedAgain(stateDir, rec, func(e endedLease) bool {
			return repo == "" || topology.SameRepoURL(e.Repo, repo)
		}); err != nil {
			return err
		}
	}
	return nil
}

// LeaseReleaseGroupConfirmed captures the branch's records before confirm
// reads the evidence for releasing them. A lease joining during that read is
// not among the records released. A declined confirmation changes nothing.
func LeaseReleaseGroupConfirmed(ctx context.Context, d LeaseDeps, repo, branch string, confirm func([]LeaseTargetInfo) bool) (LeaseChange, error) {
	if confirm == nil {
		return LeaseChange{}, errors.New("confirm branch release: confirmation is required")
	}
	return leaseReleaseGroupChange(ctx, d, repo, branch, LeaseDiscard{}, confirm, "", true)
}

// LeaseReleaseGroupAtHead releases a confirmed group only when each of its
// remaining checkouts is still on the branch at head after the guards run.
// It is the release zcp makes itself once HQ settles the branch (DP-34), which
// nobody pressed: it neither marks a pool used nor wakes one (DP-43), and a
// group whose pool sleeps is refused (PoolAsleep) before anything is read, to
// be released by the next acquire from that pool, which wakes it.
func LeaseReleaseGroupAtHead(ctx context.Context, d LeaseDeps, repo, branch, head string, confirm func([]LeaseTargetInfo) bool) (LeaseChange, error) {
	if confirm == nil || !topology.IsCommitID(head) {
		return LeaseChange{}, errors.New("release settled branch: confirmation and a commit ID are required")
	}
	return leaseReleaseGroupChange(ctx, d, repo, branch, LeaseDiscard{}, confirm, head, false)
}

// LeaseReleaseGroupAccepted releases a confirmed group once HQ answered the
// take of its change's Accept build (DP-34): the build reads its sources from
// HQ, so no head is matched. Nobody pressed it, as LeaseReleaseGroupAtHead:
// it wakes no pool and is refused (PoolAsleep) while one sleeps, and the
// unforced guard keeps a branch whose copy holds work a release would lose;
// what stays ends at the change's Merge or Drop.
func LeaseReleaseGroupAccepted(ctx context.Context, d LeaseDeps, repo, branch string, confirm func([]LeaseTargetInfo) bool) (LeaseChange, error) {
	if confirm == nil {
		return LeaseChange{}, errors.New("release accepted branch: confirmation is required")
	}
	return leaseReleaseGroupChange(ctx, d, repo, branch, LeaseDiscard{}, confirm, "", false)
}

// groupToRelease is the branch's group a release reads, each sleeping pool
// of it woken first: the guard reads each checkout (DP-43). A release nobody
// pressed (wake false) wakes none and is refused while one of them sleeps.
func groupToRelease(ctx context.Context, d LeaseDeps, repo, branch string, wake bool) ([]leaseRecord, error) {
	if err := validateLeaseBranch(branch); err != nil {
		return nil, err
	}
	group, err := branchLeaseRecords(d.StateDir, repo, branch)
	if err != nil {
		return nil, err
	}
	if !wake {
		return group, refuseSleepingPool(ctx, d, group)
	}
	aliases := make([]string, 0, len(group))
	for _, r := range group {
		aliases = append(aliases, r.alias())
	}
	if err := wakeLeasePools(ctx, d, aliases...); err != nil {
		return nil, err
	}
	return group, nil
}

// refuseSleepingPool refuses group when the service of one of its pools reads
// stopped, by id; a read that fails refuses nothing: the guard's own reads
// say what is wrong.
func refuseSleepingPool(ctx context.Context, d LeaseDeps, group []leaseRecord) error {
	if d.Client == nil {
		return nil
	}
	var read []string
	for _, r := range group {
		if r.PoolServiceID == "" || slices.Contains(read, r.PoolServiceID) {
			continue
		}
		read = append(read, r.PoolServiceID)
		if svc, err := d.Client.GetService(ctx, r.PoolServiceID); err == nil && svc != nil && poolStopped(svc.Status) {
			refusal := platform.NewPlatformError(platform.ErrPrerequisiteMissing,
				fmt.Sprintf("Pool '%s' sleeps, and a release nobody asked for wakes no pool", r.PoolHostname),
				"The next acquire from the pool releases the branch's copies")
			refusal.Cause = &poolAsleepError{pool: r.PoolHostname}
			return refusal
		}
	}
	return nil
}

// releaseConfirmed is confirm's answer on the group's leases; a release with
// none to ask is confirmed.
func releaseConfirmed(group []leaseRecord, confirm func([]LeaseTargetInfo) bool) bool {
	if confirm == nil {
		return true
	}
	targets := make([]LeaseTargetInfo, 0, len(group))
	for _, r := range group {
		targets = append(targets, r.targetInfo())
	}
	return confirm(targets)
}

// refuseBeforeLock refuses before any lease is rewired when a member holds
// work or could not be checked. The release checks again under the lock.
func refuseBeforeLock(ctx context.Context, d LeaseDeps, members []*releaseMember, repo, branch, settledHead string, discard LeaseDiscard) error {
	release, err := branchReleaseGuard(d, members, repo, branch, discard)
	if release {
		return nil
	}
	keepParked(d, members, settledHead, false, err)
	// A lease that these steps found ended is lost whatever becomes of the
	// branch: its record goes now, with its alias and mount.
	return unsavedRefusal(members, dropEndedOnCall(ctx, d, members, reparkMembers(ctx, d, members, err)))
}

func leaseReleaseGroupChange(ctx context.Context, d LeaseDeps, repo, branch string, discard LeaseDiscard, confirm func([]LeaseTargetInfo) bool, settledHead string, pressed bool) (LeaseChange, error) {
	group, err := groupToRelease(ctx, d, repo, branch, pressed)
	if err != nil {
		return LeaseChange{}, err
	}
	if !releaseConfirmed(group, confirm) {
		return LeaseChange{}, nil
	}
	members := make([]*releaseMember, 0, len(group))
	for _, r := range group {
		members = append(members, &releaseMember{rec: r})
	}
	// Check before mutate (O3): whose each container is, all at once, before
	// any is read or released. A lease that is no longer zcp's is dropped
	// below as lost — never read, never released — and does not hold the
	// branch back.
	runMembers(members, func(m *releaseMember) {
		if m.verdict = readLeaseOwnership(ctx, d, m.rec); m.verdict.own.lost() {
			m.lost = m.verdict.why
		} else if m.verdict.own == leaseOurs {
			m.rec.ReturningAt = ""
		}
	})
	if kept, ok := keptWhileParked(d, members, settledHead); ok && !pressed {
		return LeaseChange{}, kept.err
	}
	readMembers(ctx, d, members)
	copies := finishReleaseReads(ctx, d, members)
	if err := refuseBeforeLock(ctx, d, members, repo, branch, settledHead, discard); err != nil {
		return LeaseChange{}, err
	}
	haveFiles := slices.ContainsFunc(copies, func(c keptCopy) bool { return len(c.files) > 0 })
	if settledHead != "" && haveFiles {
		runMembers(members, func(member *releaseMember) {
			if member.lost == "" && member.guard.lost == "" {
				member.settled, member.err = checkoutSettled(ctx, d, member.rec, branch, settledHead)
			}
		})
		if movedCheckout(members) {
			_, checkErr := branchReleaseGuard(d, members, repo, branch, discard)
			keepParked(d, members, settledHead, true, checkErr)
			return LeaseChange{}, dropEndedOnCall(ctx, d, members, reparkMembers(ctx, d, members, checkErr))
		}
	}
	// The releases and the rewire of what stays held run under the group's
	// lock (lockLeaseGroup): no overlay naming a lease that goes is sent after
	// it went.
	again := LeaseReleaseBranchCall(branch, repo)
	unlock, err := lockReleaseGroup(ctx, d, group, again)
	if err != nil {
		return LeaseChange{}, dropEndedOnCall(ctx, d, members, reparkMembers(ctx, d, members, err))
	}
	defer unlock()
	// A caller's copy the agent took over after the group was read is the
	// agent's work now: the release that read it as zcp's changes nothing,
	// and the copies it started are stopped again, never one the agent took
	// over, which may run for it since.
	taken := func(m *releaseMember) bool { return callerCopyTaken(d.StateDir, m.rec) }
	if slices.ContainsFunc(members, taken) {
		return LeaseChange{}, dropEndedOnCall(ctx, d, members, reparkMembers(ctx, d, slices.DeleteFunc(slices.Clone(members), taken), ErrCallerCopyTaken))
	}
	changed := func(m *releaseMember) bool {
		return m.lost == "" && m.guard.lost == "" && releaseTargetChanged(d.StateDir, m.rec)
	}
	for i, m := range members {
		if !changed(m) {
			continue
		}
		if why := replacedLeaseLost(ctx, d, m.rec); why != "" && !leaseRecordReplaced(d.StateDir, m.rec) {
			*m = releaseMember{rec: m.rec, lost: why}
			copies[i] = keptCopy{} // nothing of it is left to save
			continue
		}
		err := changedTargetRefusal(m.rec.alias())
		return LeaseChange{}, reparkMembers(ctx, d, slices.DeleteFunc(slices.Clone(members), changed), err)
	}
	// A lease can join after the group was read. It is not being released,
	// so remove the departing members from its overlay before they go.
	siblings, rewired, err := rewireGroupSurvivors(ctx, d, members)
	if err != nil {
		return LeaseChange{}, dropEndedOnCall(ctx, d, members, reparkMembers(ctx, d, members, err))
	}
	// The guards read the containers before the wait for the lock, which
	// can outlast work landing in one (a conversation sharing a lease):
	// every lease still to be released is read again before any is
	// released, and work in one refuses the branch (DP-4).
	saves, saveErr := saveCopies(ctx, d, copies)
	defer saves.settle(ctx, d)
	if saveErr == nil {
		for i, m := range members {
			m.guard.kept = &saves[i]
		}
		rereadMembers(ctx, d, members, branch, settledHead, copies)
		// Whatever becomes of the branch, the save is all that is left of a
		// copy that got lost meanwhile.
		for _, m := range members {
			if m.lost != "" || m.guard.lost != "" {
				m.guard.kept.isGone()
			}
		}
	}
	moved := settledHead != "" && movedCheckout(members)
	if saveErr == nil {
		_, saveErr = branchReleaseGuard(d, members, repo, branch, discard)
	}
	if saveErr == nil && !moved {
		saveErr = saves.check()
	}
	if saveErr != nil || moved {
		err := saveErr
		keepParked(d, members, settledHead, moved, err)
		err = dropEndedOnCall(ctx, d, members, reparkMembers(ctx, d, members, err))
		after, note := rewireGroupAfterFailure(ctx, d, members, siblings, rewired, false)
		err = withNote(err, note)
		for _, m := range members {
			err = withNote(err, m.guard.kept.recovery())
		}
		return LeaseChange{Rewired: mergeGroupRewires(rewired, after)}, unsavedRefusal(members, err)
	}
	return releaseMembers(ctx, d, members, siblings, rewired, again), nil
}

// readMembers reads the work of every member whose container is still its
// lease's, all at once; a parked one is started first (DP-28).
func readMembers(ctx context.Context, d LeaseDeps, members []*releaseMember) {
	// The guards reach each container through its alias: put back a
	// stanza another call or a redeploy lost before any of them runs.
	var restoreNote string
	if d.SSH != nil {
		restoreNote = d.Host.refreshAliases(ctx, d)
	}
	runMembers(members, func(m *releaseMember) {
		switch {
		case m.lost != "":
			return
		case m.verdict.own == leaseUnverified:
			m.err = unverifiedLeaseRefusal(m.rec.alias(), "released", m.verdict)
			return
		}
		// A parked lease is started first so its guard can read it
		// (DP-28).
		if m.wake, m.err = wakeParkedForGuard(ctx, d, m.rec, m.verdict); m.err != nil {
			m.wakeFailed = true
			m.guard.woken = m.wake.started
			if why, ended := leaseEnded(m.err); ended {
				// Not zcp's container any more: never re-parked.
				m.lost, m.endedOnCall, m.err, m.wake = why, true, nil, leaseWake{}
			}
			return
		}
		m.guard = m.readWork(ctx, d)
		m.guard.note = joinNotes(restoreNote, m.wake.note(), m.guard.note)
		m.guard.woken = m.wake.started
	})
}

func movedCheckout(members []*releaseMember) bool {
	return slices.ContainsFunc(members, func(m *releaseMember) bool { return m.lost == "" && m.guard.lost == "" && !m.settled })
}

// rereadMembers reads the members again under the group's lock, right before
// the first of them is released.
func rereadMembers(ctx context.Context, d LeaseDeps, members []*releaseMember, branch, settledHead string, before []keptCopy) {
	runMembers(members, func(m *releaseMember) {
		if m.lost != "" || m.guard.lost != "" || m.verdict.own == leaseUnverified {
			return
		}
		if m.wakeFailed {
			m.verdict = readLeaseOwnership(ctx, d, m.rec)
			switch {
			case m.verdict.own.lost():
				m.lost, m.err = m.verdict.why, nil
				return
			case m.verdict.own == leaseUnverified:
				m.err = unverifiedLeaseRefusal(m.rec.alias(), "released", m.verdict)
				return
			case parkedContainer(m.verdict.container):
				return
			}
		}
		again := m.readWork(ctx, d)
		m.guard.keep, m.guard.keepErr = again.keep, again.keepErr
		m.guard.lost, m.guard.note = again.lost, joinNotes(m.guard.note, again.note)
	})
	finishReleaseReads(ctx, d, members)
	indexes := make([]int, len(members))
	for i := range indexes {
		indexes[i] = i
	}
	runMembers(indexes, func(i int) {
		m := members[i]
		if m.lost != "" || m.guard.lost != "" || m.verdict.own == leaseUnverified || m.guard.keepErr != nil {
			return
		}
		m.guard.keepErr = before[i].unchanged(ctx, d, m.guard.keep)
		if settledHead != "" && !m.work.any() && m.err == nil && m.guard.lost == "" {
			m.settled, m.err = checkoutSettled(ctx, d, m.rec, branch, settledHead)
		}
	})
}

// releaseMembers releases every member whose read let it go. One the
// orchestrator keeps stays held, with why in its view.
func releaseMembers(ctx context.Context, d LeaseDeps, members []*releaseMember, siblings []leaseRecord, rewired []LeaseRewire, again string) LeaseChange {
	runMembers(members, func(m *releaseMember) {
		var view LeaseView
		var err error
		switch {
		case m.lost != "":
			view, err = dropLostLease(ctx, d, m.rec, m.lost)
		case m.verdict.own == leaseUnverified:
			// Forced, but the orchestrator did not say whose the container
			// is: nothing is released (a free container's release resets it).
			err = unverifiedLeaseRefusal(m.rec.alias(), "released", m.verdict)
		default:
			view, err = releaseGuarded(ctx, d, m.rec, m.guard, parkedContainer(m.verdict.container))
		}
		if err != nil {
			view = unreleasedView(ctx, d, m.rec, m.guard, parkedContainer(m.verdict.container), err, again)
			if m.wake.started {
				// Not released: the lease it started stays parked.
				text, parked := repark(context.WithoutCancel(ctx), d, m.rec)
				view.Note, view.Recovery = joinNotes(view.Note, text), m.guard.kept.recovery()
				if parked {
					view.State = LeaseStateParked
				}
			}
		}
		m.view = view
	})
	failed := false
	for _, m := range members {
		failed = failed || m.view.Error != ""
	}
	if failed {
		after, note := rewireGroupAfterFailure(ctx, d, members, siblings, rewired, true)
		rewired = mergeGroupRewires(rewired, after)
		if note != "" {
			for _, m := range members {
				if m.view.Error != "" {
					m.view.Error += "; " + note
					break
				}
			}
		}
	}
	views := make([]LeaseView, 0, len(members))
	for _, m := range members {
		views = append(views, m.view)
	}
	return LeaseChange{Leases: views, Rewired: rewired}
}

// rewireGroupSurvivors updates leases that joined after the release read the
// group. Both the record's lease and container must match before its alias is
// treated as leaving: an alias reused by another lease stays in the overlay.
// The caller holds the group lock through the rewire and release.
func rewireGroupSurvivors(ctx context.Context, d LeaseDeps, members []*releaseMember) ([]leaseRecord, []LeaseRewire, error) {
	if d.SSH == nil || len(members) == 0 {
		return nil, nil, nil
	}
	first := members[0].rec
	group, err := leaseGroupRecords(d.StateDir, first.groupKey(), recordBranch(first))
	if err != nil {
		return nil, nil, fmt.Errorf("read branch leases for rewire: %w", err)
	}
	candidates := make(map[string]leaseRecord, len(members))
	for _, m := range members {
		candidates[m.rec.alias()] = m.rec
	}
	leaving := make(map[string]bool, len(members))
	var siblings []leaseRecord
	for _, r := range group {
		candidate, ok := candidates[r.alias()]
		if ok && candidate.ContainerID == r.ContainerID && candidate.Lease == r.Lease {
			leaving[r.alias()] = true
		} else {
			siblings = append(siblings, r)
		}
	}
	if len(siblings) == 0 || len(leaving) == 0 {
		return nil, nil, nil
	}
	names := make([]string, 0, len(leaving))
	for _, m := range members {
		if leaving[m.rec.alias()] {
			names = append(names, m.rec.alias())
		}
	}
	return siblings, rewireLeases(ctx, d, siblings, leaving, "without "+strings.Join(names, ", ")), nil
}

// dropEndedOnCall drops, with its alias and mount, the record of every member
// of a refused branch release whose lease the release's own steps found ended
// outside zcp (endedOnCall: final whatever becomes of the branch), and adds to
// cause what failed to go, an alias that names another lease by now, and —
// since no release rewires the branch — the leases of the branch that may
// still run wired to the dropped container (DP-26).
func dropEndedOnCall(ctx context.Context, d LeaseDeps, members []*releaseMember, cause error) error {
	var notes []string
	for _, m := range members {
		if !m.endedOnCall {
			continue
		}
		alias := m.rec.alias()
		switch v, err := dropLostLease(context.WithoutCancel(ctx), d, m.rec, m.lost); {
		case err != nil:
			notes = append(notes, fmt.Sprintf("%s's record could not be dropped: %v", alias, err))
		case v.recordKept != "":
			notes = append(notes, v.recordKept)
		}
		if wired := siblingsMayBeWired(d.StateDir, m.rec); wired != "" {
			notes = append(notes, alias+": "+wired)
		}
	}
	return withNote(cause, strings.Join(notes, "; "))
}

// rewireGroupAfterFailure reconciles the survivors after a refused or partial
// group release. A retained record is included in an overlay only when its
// captured lease is still confirmed: a release can succeed while its record
// remains, and its container may already belong to somebody else.
func rewireGroupAfterFailure(ctx context.Context, d LeaseDeps, members []*releaseMember, siblings []leaseRecord, before []LeaseRewire, afterRelease bool) ([]LeaseRewire, string) {
	if d.SSH == nil || len(members) == 0 {
		return nil, ""
	}
	ctx = context.WithoutCancel(ctx)
	first := members[0].rec
	group, err := leaseGroupRecords(d.StateDir, first.groupKey(), recordBranch(first))
	if err != nil {
		note := fmt.Sprintf("zcp could not read branch leases to restore sibling wiring (%v)", err)
		for _, r := range siblings {
			note += "; " + resendCall(r.alias(), nil) + " sends it again"
		}
		if len(siblings) > 0 {
			return []LeaseRewire{{Alias: siblings[0].alias(), Note: note}}, note
		}
		return nil, note
	}
	current := make(map[string]leaseRecord, len(group))
	for _, r := range group {
		current[r.alias()] = r
	}
	verdicts := make([]leaseVerdict, len(members))
	indexes := make([]int, len(members))
	for i := range indexes {
		indexes[i] = i
	}
	runMembers(indexes, func(i int) {
		r := members[i].rec
		if now, ok := current[r.alias()]; ok && now.ContainerID == r.ContainerID && now.Lease == r.Lease {
			verdicts[i] = readLeaseOwnership(ctx, d, r)
		}
	})
	leaving := map[string]bool{}
	ours := map[string]bool{}
	changedMembership := false
	for i, m := range members {
		r := m.rec
		now, ok := current[r.alias()]
		if !ok || now.ContainerID != r.ContainerID || now.Lease != r.Lease {
			changedMembership = true
			continue
		}
		if verdicts[i].own == leaseOurs {
			ours[r.alias()] = true
		} else {
			leaving[r.alias()] = true
			changedMembership = true
		}
	}
	changed := map[string]bool{}
	for _, r := range before {
		if r.changed {
			changed[r.Alias] = true
		}
	}
	var targets []leaseRecord
	for _, r := range group {
		if changed[r.alias()] || (afterRelease && changedMembership && ours[r.alias()]) {
			targets = append(targets, r)
		}
	}
	if len(targets) == 0 {
		return nil, ""
	}
	after := rewireLeases(ctx, d, targets, leaving, "with verified held leases")
	var problems []string
	for _, r := range after {
		if r.Note != "" {
			problems = append(problems, r.Note)
		}
	}
	note := "zcp handed it back to " + strings.Join(aliasesOf(targets), ", ") + " with verified held leases"
	if len(problems) > 0 {
		note = "zcp could not hand it back to every sibling: " + strings.Join(problems, "; ")
	}
	return after, note
}

// mergeGroupRewires reports each sibling's final overlay and retains notes
// from both the pre-release rewire and its reconciliation.
func mergeGroupRewires(before, after []LeaseRewire) []LeaseRewire {
	for _, r := range after {
		i := slices.IndexFunc(before, func(v LeaseRewire) bool { return v.Alias == r.Alias })
		if i < 0 {
			before = append(before, r)
			continue
		}
		r.Note = joinNotes(before[i].Note, r.Note)
		r.Millis += before[i].Millis
		before[i] = r
	}
	return before
}

// branchLeaseRecords is what a release of branch releases: zcp's records of
// the branch of repo, earliest acquired first (leaseGroupRecords). repo empty
// is the one repository zcp leases the branch for; a branch it leases for
// several is refused naming each with its leases, and so is a branch it holds
// no lease of. A record of the branch that names no repository refuses it
// (recordWithoutRepo).
func branchLeaseRecords(stateDir, repo, branch string) ([]leaseRecord, error) {
	repo = strings.TrimSpace(repo)
	if repo != "" {
		cloneURL, err := validateLeaseRepo(repo)
		if err != nil {
			return nil, err
		}
		repo = cloneURL
	}
	records, err := readLeaseRecords(stateDir)
	if err != nil {
		return nil, err
	}
	var agents []leaseRecord
	var mate []string
	aliases := map[string][]string{} // repository identity → agent-held aliases
	var keys, named []string
	for _, r := range records {
		if recordBranch(r) != branch {
			continue
		}
		of := recordRepo(r)
		if of == "" {
			return nil, recordWithoutRepo(r.alias())
		}
		if repo != "" && !topology.SameRepoURL(of, repo) {
			continue
		}
		if r.HolderID != "" {
			mate = append(mate, r.alias())
			continue
		}
		agents = append(agents, r)
		key := strings.ToLower(of)
		if _, seen := aliases[key]; !seen {
			keys = append(keys, key)
			named = append(named, of)
		}
		aliases[key] = append(aliases[key], r.alias())
	}
	switch len(keys) {
	case 0:
		if len(mate) > 0 {
			refusal := mateHeldRefusal(mate...)
			refusal.Cause = ErrNoLeaseOfBranch
			return nil, refusal
		}
		return nil, noLeaseOfBranch(branch, repo)
	case 1:
		return orderedLeaseGroup(agents), nil
	}
	parts := make([]string, 0, len(keys))
	for i, key := range keys {
		parts = append(parts, named[i]+": "+strings.Join(aliases[key], ", "))
	}
	return nil, platform.NewPlatformError(platform.ErrInvalidParameter,
		fmt.Sprintf("This zcp leases branch %s for several repositories (%s)", branch, strings.Join(parts, "; ")),
		"Pass repo, the clone URL whose leases of the branch to release, or release one lease by its alias as lease")
}

// ErrNoLeaseOfBranch is the cause of a branch release's refusal when zcp
// holds no lease of the branch: a caller to whom that means the branch is
// released already (`zcp lease release`, DP-35) tells it by errors.Is.
var ErrNoLeaseOfBranch = errors.New("no lease of the branch")

// noLeaseOfBranch is the refusal of a release of a branch (of repo, when one
// was named) zcp holds no lease of.
func noLeaseOfBranch(branch, repo string) error {
	of := ""
	if repo != "" {
		of = " of " + repo
	}
	pe := platform.NewPlatformError(platform.ErrInvalidParameter,
		fmt.Sprintf("This zcp holds no lease of branch %s%s", branch, of),
		"zerops_lease action=status lists the leases this zcp holds, each with its branch")
	pe.Cause = ErrNoLeaseOfBranch
	return pe
}

// branchReleaseGuard requires every lease's guard to pass.
func branchReleaseGuard(d LeaseDeps, members []*releaseMember, repo, branch string, discard LeaseDiscard) (bool, error) {
	var copies []copyRead
	for _, m := range members {
		if m.lost == "" && m.guard.lost == "" {
			if m.guard.keepErr != nil {
				return false, m.guard.keepErr
			}
			copies = append(copies, m.copyRead())
		}
	}
	call := LeaseReleaseBranchCall(branch, repo)
	var refusal error
	if len(members) == 1 {
		call = singleDiscardCall(members[0].rec)
		refusal = members[0].refusal(d)
	} else if slices.ContainsFunc(members, (*releaseMember).refuses) {
		refusal = branchWorkRefusal(d, members, branch)
	}
	err := discard.decide(copies, call, refusal)
	return err == nil, err
}

func branchWorkRefusal(d LeaseDeps, members []*releaseMember, branch string) error {
	var states, fixes []string
	var unchecked, onHQ bool
	var unsaved topology.LeaseUnsaved
	for _, m := range members {
		alias := m.rec.alias()
		switch {
		case m.endedOnCall:
			states = append(states, alias+" is no longer zcp's ("+m.lost+"), so its record is dropped now")
		case m.lost != "" || m.guard.lost != "":
			states = append(states, alias+" is no longer zcp's ("+m.lost+m.guard.lost+") and goes with the branch's release, unread")
		case m.err != nil:
			unchecked = true
			states = append(states, guardFailureText(m.err))
			var pe *platform.PlatformError
			if errors.As(m.err, &pe) && pe.Suggestion != "" {
				fixes = append(fixes, "For "+alias+": "+strings.TrimSuffix(pe.Suggestion, "."))
			}
		case m.work.any():
			unsaved.Add(m.work.view())
			onHQ = onHQ || IsHQRemote(m.rec.Repo, d.hqAddress())
			states = append(states, alias+" holds "+m.work.describe(m.held.Commits...))
		default:
			states = append(states, alias+" holds no unsaved work")
		}
	}
	var why string
	switch {
	case unsaved.Any() && unchecked:
		why = fmt.Sprintf("Branch %s's leases hold work that releasing would lose and not every one could be checked", branch)
	case unsaved.Any():
		why = fmt.Sprintf("Branch %s's leases hold work that releasing would lose", branch)
	default:
		why = fmt.Sprintf("Not every lease of branch %s could be checked for unsaved work", branch)
	}
	if unsaved.Any() {
		fixes = append([]string{keepWorkHint(&unsaved, onHQ, "each container that holds it", "<alias>")}, fixes...)
	}
	return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		why+", so none of them was released: "+strings.Join(states, "; "),
		strings.Join(fixes, ". "))
}

// guardFailureText is a guard's refusal of one lease as a clause of its
// branch's refusal: its message, with what ssh or git answered (an
// SSHExecError keeps it apart from its Error()).
func guardFailureText(err error) string {
	var pe *platform.PlatformError
	if !errors.As(err, &pe) {
		return err.Error()
	}
	if pe.Cause == nil {
		return pe.Message
	}
	return pe.Message + " (" + sshFailureText(pe.Cause) + ")"
}

// unreleasedView is a lease its branch's release could not release, as status
// reports it — held, or unmounted with what it lacks, since a release unmounts
// first — carrying the failure as its error and the call that releases what is
// left of the branch. One whose record alone stayed reads as it ended. parked
// is whether the orchestrator listed its container stopped when the release
// asked it (parkedContainer).
func unreleasedView(ctx context.Context, d LeaseDeps, rec leaseRecord, guard leaseGuardResult, parked bool, err error, again string) LeaseView {
	var stays *recordStaysError
	if errors.As(err, &stays) {
		v := rec.view(stays.state)
		v.Error, v.Failure, v.Note, v.Recovery = errorNote(err), err, guard.note, guard.kept.recovery()
		return v
	}
	v := rec.view(LeaseStateHeld)
	gap := ""
	switch {
	case parked && !guard.woken:
		// Released as it stood, stopped, and the release failed: still
		// parked (DP-28).
		v.State = LeaseStateParked
	default:
		if gap = d.Host.gap(ctx, rec.alias()); gap != "" {
			v.State = LeaseStateUnmounted
		}
	}
	v.Error, v.Failure, v.Recovery = errorNote(err), err, guard.kept.recovery()
	v.Note = joinNotes(guard.note, gap,
		fmt.Sprintf("the release failed, so %s stays reserved and its record is kept; %s releases what is left of the branch (a released lease has no record left)", rec.alias(), again))
	return v
}

// LeaseReleaseBranchCall is the zerops_lease call that releases branch — of
// repo, when one was named. It never carries force: that is a person's
// agreement to lose work the call's own refusal has just named.
func LeaseReleaseBranchCall(branch, repo string) string {
	call := "zerops_lease action=release branch=" + branch
	if repo = strings.TrimSpace(repo); repo != "" {
		call += " repo=" + repo
	}
	return call
}

// leaseReleaseCallOf is the call that releases the lease of branch at alias,
// from any zcp session (LeaseReleaseBy).
func leaseReleaseCallOf(alias, branch string) string {
	return "zerops_lease action=release lease=" + alias + " branch=" + cmp.Or(branch, leaseDefaultBranch)
}
