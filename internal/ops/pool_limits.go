package ops

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/platform"
)

// poolStopKeeps is what a stop and start (or a restart) of a pool keeps and
// what it loses (live, 2026-10-23).
const poolStopKeeps = "A stop and start keep every container — its number, hostname and lease — and its /var/www and /home/zerops; the processes running in it and its /tmp are gone."

// poolLimits reads the pool's limits within the read budget.
func (d LeaseDeps) poolLimits(ctx context.Context, rp *resolvedPool) (platform.SwarmPool, error) {
	budget := d.ReadTimeout
	if budget == 0 {
		budget = leaseReadTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	return rp.api.Pool(ctx)
}

// poolRunStatus is the pool service's status, read by id (the service search
// lags writes, and a pool just stopped can still read ACTIVE there); the
// status the pool was resolved with stands in when that read fails.
func poolRunStatus(ctx context.Context, d LeaseDeps, rp *resolvedPool) (status platform.ServiceStatus, running bool) {
	svc := rp.svc
	if d.Client != nil {
		if fresh, err := d.Client.GetService(ctx, rp.svc.ID); err == nil && fresh != nil {
			svc = fresh
		}
	}
	return svc.Status, svc.IsLive()
}

// poolStopped is whether a pool service's status is a stop, done or still
// ending: in a Mate the pool sleeps (docs/spec-mate.md §2.8f).
func poolStopped(status platform.ServiceStatus) bool {
	word := status.Stands()
	return word == platform.RunStopped || word == platform.RunStopping
}

// poolAnswersNothing is whether a pool in status runs no orchestrator: it is
// stopped, or a start brings it up.
func poolAnswersNothing(status platform.ServiceStatus) bool {
	return poolStopped(status) || status.Stands() == platform.RunStarting
}

// poolAsleepError is the cause a refusal carries when its pool's service is
// stopped (poolStopped), so a caller tells a pool that sleeps from one that
// failed (PoolAsleep).
type poolAsleepError struct {
	pool string
	err  error
}

func (e *poolAsleepError) Error() string {
	if e.err == nil {
		return "pool " + e.pool + " is stopped"
	}
	return "pool " + e.pool + " is stopped: " + e.err.Error()
}

func (e *poolAsleepError) Unwrap() error { return e.err }

// poolStartingError is the cause a refusal carries when its pool's service is
// not running yet, so where tells a pool that comes up from one unread.
type poolStartingError struct{ err error }

func (e *poolStartingError) Error() string {
	if e.err == nil {
		return "the pool is starting"
	}
	return "the pool is starting: " + e.err.Error()
}

func (e *poolStartingError) Unwrap() error { return e.err }

// poolDown is why err's pool answers nothing about its leases: LeasePoolAsleep,
// LeasePoolStarting, or "" for any other failure.
func poolDown(err error) string {
	if _, asleep := PoolAsleep(err); asleep {
		return LeasePoolAsleep
	}
	var starting *poolStartingError
	if errors.As(err, &starting) {
		return LeasePoolStarting
	}
	return ""
}

// PoolAsleep is the pool err says is stopped, and whether it says so: a lease
// check that found its pool's service stopped, or a release that waits for
// its pool to wake. Any other error is not.
func PoolAsleep(err error) (pool string, ok bool) {
	var asleep *poolAsleepError
	if errors.As(err, &asleep) {
		return asleep.pool, true
	}
	return "", false
}

// poolNotRunningError says that an orchestrator does not answer because its
// pool service is not running, and what brings it back.
func poolNotRunningError(pool, op string, status platform.ServiceStatus, cause error) error {
	var msg, suggestion string
	switch {
	case poolStopped(status):
		msg = fmt.Sprintf("Cannot %s on pool '%s': the pool is stopped (status %s), so its orchestrator does not answer", op, pool, status)
		suggestion = fmt.Sprintf("Start it: zerops_manage action=start serviceHostname=%q. %s", pool, poolStopKeeps)
		cause = &poolAsleepError{pool: pool, err: cause}
	case status.Settling():
		cause = &poolStartingError{err: cause}
		msg = fmt.Sprintf("Cannot %s on pool '%s': the pool is not running yet (status %s), so its orchestrator does not answer", op, pool, status)
		suggestion = "Its orchestrator answers once the pool is ACTIVE (zerops_discover shows its status); retry then. " + poolStopKeeps
	default:
		msg = fmt.Sprintf("Cannot %s on pool '%s': the pool is not running (status %s), so its orchestrator does not answer", op, pool, status)
		suggestion = fmt.Sprintf("Its orchestrator answers only while the pool is ACTIVE: zerops_events serviceHostname=%q shows what happened to it.", pool)
	}
	out := platform.NewPlatformError(platform.ErrPrerequisiteMissing, msg, suggestion)
	out.Cause = cause
	return out
}

// leasedContainer: a listed container is under a reservation — reserved, or
// being stopped or started by its holder (a park or an unpark, DP-28), which
// keeps the reservation and the container's /var/www.
func leasedContainer(c platform.SwarmContainer) bool {
	return c.LockState == leaseLockReserved || powerTransition(c)
}

// poolUsage is a pool's containers as the orchestrator lists them, matched
// against zcp's working-copy records.
type poolUsage struct {
	listed bool // the containers were listed
	max    int  // the pool's maximum; 0 when the limits were not read
	leased int  // containers reserved
	held   int  // containers listed, leased or not
	// yours are the agent-held leases among them, oldest activity first when it
	// was read (byOldestActivity), by container number otherwise.
	yours []LeaseView
	crew  []LeaseView       // Mate-held records, by container number; only the Mate releases them.
	work  map[string]string // Mate's words for a held copy, by alias.
	// stuck are the listed containers no lease holds that no acquire takes,
	// each still a place of the pool (stuckContainer).
	stuck []platform.SwarmContainer
	// read: zcp read its leases' activity (it reaches them over ssh, and the
	// listing confirmed every one), at now.
	read bool
	now  time.Time
}

// readPoolUsage reads the pool's limits and containers (both answer at once)
// and names zcp's own leases among the reserved ones. A read that fails
// leaves its part unknown; with no listing, zcp's records for the pool stand
// in for its own leases. With ssh and the listing it reads each of them as
// status does (readLeaseActivities, DP-21) — all at once, changing nothing —
// and orders them oldest activity first (DP-9); a record the listing did not
// confirm is never read, since its container may be another holder's now.
func readPoolUsage(ctx context.Context, d LeaseDeps, rp *resolvedPool) poolUsage {
	var u poolUsage
	if limits, err := d.poolLimits(ctx, rp); err == nil {
		u.max = limits.MaximumContainerCount
	}
	records, _ := readLeaseRecords(d.StateDir)
	own := map[string]leaseRecord{}
	for _, r := range records {
		if r.PoolHostname == rp.svc.Name && r.PoolServiceID == rp.svc.ID {
			own[r.ContainerID] = r
		}
	}
	var mine []leaseRecord
	unverified := map[string]bool{}
	containers, err := d.containers(ctx, rp)
	if err != nil {
		for _, r := range own {
			mine = append(mine, r)
		}
	} else {
		u.listed = true
		u.held = len(containers)
		// Yours only while the orchestrator still renews the record's lease:
		// a container another holder took is theirs, never read or named as
		// yours; one it does not answer about is named, never read (DP-2).
		for id, ownership := range reservedOwnership(ctx, d, rp, own, containers) {
			if !ownership.lost() {
				r := own[id]
				mine = append(mine, r)
				unverified[r.alias()] = ownership == leaseUnverified
			}
		}
		for _, c := range containers {
			if !leasedContainer(c) {
				if stuckContainer(c) {
					u.stuck = append(u.stuck, c)
				}
				continue
			}
			u.leased++
		}
	}
	for _, r := range mine {
		v := r.view(LeaseStateHeld)
		v.Unverified = unverified[r.alias()]
		if v.HolderID != "" {
			u.crew = append(u.crew, v)
		} else {
			u.yours = append(u.yours, v)
		}
	}
	u.work = poolWorkNames(d, mine)
	byNumber := func(a, b LeaseView) int { return cmp.Compare(leaseNumber(a.Alias), leaseNumber(b.Alias)) }
	slices.SortFunc(u.yours, byNumber)
	slices.SortFunc(u.crew, byNumber)
	if d.SSH != nil && u.listed && len(u.yours) > 0 {
		readLeaseActivities(ctx, d, mine, u.yours)
		u.read, u.now = true, d.now()
		slices.SortStableFunc(u.yours, byOldestActivity)
	}
	return u
}

// safeReleaseCandidate is the oldest checked checkout with no unsaved work
// and no observed preview use.
func (u poolUsage) safeReleaseCandidate() (LeaseView, bool) {
	for _, v := range u.yours {
		if u.read && !v.Unverified && livenessOf(v).previewSeen && releasable(v) {
			return v, true
		}
	}
	return LeaseView{}, false
}

// leasePoolFullError is an acquire refused because every container that could
// serve it is reserved and another could not be created (all-reserved). The
// orchestrator queues nothing — an acquire succeeds only after a release — so
// the refusal says how full the pool is, which leases are zcp's own — with ssh,
// oldest activity first, each with what a release would lose — and what frees
// a container: the release of one of them, after asking the person when this
// conversation did not take it, never forced. Raising the maximum is offered
// only while the platform's cause is the pool holding its maximum and that
// maximum is below the per-pool ceiling.
func leasePoolFullError(ctx context.Context, d LeaseDeps, rp *resolvedPool, se *platform.SwarmError) error {
	// A reservation an earlier zcp never recorded frees its place now (DP-3).
	swept := sweepLeaseIntents(ctx, d, rp, "")
	full := poolFullRefusal(ctx, d, rp, se)
	if swept != "" {
		full.Suggestion = capitalize(swept) + ": acquire again for it. " + full.Suggestion
	}
	return full
}

func poolFullRefusal(ctx context.Context, d LeaseDeps, rp *resolvedPool, se *platform.SwarmError) *LeasePoolFullError {
	pool := rp.svc.Name
	u := readPoolUsage(ctx, d, rp)
	atMaximum := se.AtServiceMaximum()
	limit, capped := readAccountLimit(ctx, d, u, atMaximum)
	if d.MateEnabled {
		full := &LeasePoolFullError{pool: pool, usage: u, cause: se.Cause, atMaximum: atMaximum, limit: limit, capped: capped}
		msg, advice := full.words()
		full.PlatformError = platform.NewPlatformError(platform.ErrAPIError, msg, advice)
		full.APICode, full.Cause = se.Reason, se
		return full
	}
	var msg string
	var advice []string
	release := ""
	switch {
	case len(u.yours) > 0:
		yours := u.yours[0]
		if candidate, ok := u.safeReleaseCandidate(); ok {
			yours = candidate
		}
		release = fmt.Sprintf("Release a lease of yours you no longer need — ask the person first if this conversation did not take it (%s)", leaseReleaseCallOf(yours.Alias, yours.Branch))
	case len(u.crew) > 0:
		release = "None of these leases is yours to release: only the Mate releases its crew's leases"
	case u.listed:
		release = "None of these leases is yours: only their holders can release them"
	}
	if se.Cause != "" && !atMaximum {
		msg = fmt.Sprintf("Pool '%s' has no free container and the platform would not create another: %s%s", pool, se.Cause, u.countNote())
		advice = append(advice, "Raising maxContainers will not help: the platform refused for another reason than the pool's maximum")
		if release != "" {
			advice = append(advice, release+" to free a container")
		}
	} else {
		msg = fmt.Sprintf("Pool '%s' is full: %s%s%s. The orchestrator does not queue an acquire: one succeeds only after a lease is released", pool, u.leasedNote(), u.holdersNote(), u.stuckNote(pool))
		if capped {
			msg += ". " + strings.TrimSuffix(limit.why(pool, u.max), ".")
		}
		if stuck := u.stuckAdvice(pool); stuck != "" {
			advice = append(advice, stuck)
		}
		var raise string
		switch {
		case capped:
			raise = strings.TrimSuffix(limit.lift(), ".")
		case u.max >= devsup.PoolContainerCeiling:
			raise = fmt.Sprintf("Raising maxContainers will not help: the pool's maximum is already %d, the most a pool holds", devsup.PoolContainerCeiling)
		case u.max > 0:
			raise = fmt.Sprintf("raise the pool's maxContainers (zerops_scale serviceHostname=%q maxContainers=<up to %d>): a pool holds at most %d containers", pool, devsup.PoolContainerCeiling, devsup.PoolContainerCeiling)
		default:
			raise = fmt.Sprintf("raise the pool's maxContainers (zerops_scale serviceHostname=%q) if it is below %d, the most a pool holds", pool, devsup.PoolContainerCeiling)
		}
		raisable := !capped && u.max < devsup.PoolContainerCeiling
		if raisable {
			raise += poolRaiseNote
		}
		switch {
		case len(u.yours) > 0 && raisable:
			advice = append(advice, release+", or "+raise)
		case release != "":
			advice = append(advice, release, capitalize(raise))
		default:
			advice = append(advice, "zerops_lease action=status lists the pool's leases", capitalize(raise))
		}
	}
	if held := u.heldByIgnored(); held != "" {
		advice = append(advice, held)
	}
	out := platform.NewPlatformError(platform.ErrAPIError, msg, strings.Join(advice, ". ")+".")
	out.APICode = se.Reason
	out.Cause = se
	return &LeasePoolFullError{PlatformError: out, pool: pool, usage: u, cause: se.Cause, atMaximum: atMaximum, limit: limit, capped: capped}
}

// leasedNote says how many containers are leased, out of the maximum when it
// is known.
func (u poolUsage) leasedNote() string {
	switch {
	case !u.listed:
		return "every container that can serve an acquire is leased"
	case u.max > 0:
		return fmt.Sprintf("%d of at most %d containers are leased", u.leased, u.max)
	}
	return fmt.Sprintf("%d containers are leased", u.leased)
}

// holdersNote names working copies and counts the other holders. Once their
// activity was read it lists them oldest activity first, each with how
// recently it was active and what a release would lose (activitySummary).
func (u poolUsage) holdersNote() string {
	others := u.otherHolders()
	var notes []string
	names := make([]string, 0, len(u.yours))
	for _, v := range u.yours {
		name := v.Alias
		if u.read {
			name = activitySummary(v, u.now)
		}
		names = append(names, name)
	}
	if len(names) > 0 {
		label := "yours"
		if u.listed && len(u.crew) == 0 && others == 0 {
			label = "all yours"
		}
		switch {
		case u.read:
			notes = append(notes, label+", oldest activity first: "+strings.Join(names, "; "))
		case !u.listed:
			notes = append(notes, label+", by zcp's records: "+strings.Join(names, ", "))
		default:
			notes = append(notes, label+": "+strings.Join(names, ", "))
		}
	}
	if u.listed && len(names) == 0 && len(u.crew) == 0 {
		return fmt.Sprintf(" (none of them yours: %d held by other holders)", others)
	}
	if others > 0 {
		note := fmt.Sprintf("%d held by other holders", others)
		if u.read {
			notes = append([]string{note}, notes...)
		} else {
			notes = append(notes, note)
		}
	}
	if len(u.crew) > 0 {
		who := "the Mate's crew holds "
		if !u.listed {
			who = "by zcp's records, " + who
		}
		notes = append(notes, who+joinAnd(u.crewAliases())+", which only the Mate releases")
	}
	if len(notes) == 0 {
		return ""
	}
	return " (" + strings.Join(notes, "; ") + ")"
}

func (u poolUsage) otherHolders() int {
	if !u.listed {
		return 0
	}
	return u.leased - len(u.yours) - len(u.crew)
}

func (u poolUsage) crewAliases() []string {
	names := make([]string, 0, len(u.crew))
	for _, v := range u.crew {
		names = append(names, v.Alias)
	}
	return names
}

// countNote is the pool's fill as a sentence of its own, when it is known.
func (u poolUsage) countNote() string {
	if !u.listed {
		return ""
	}
	return ". " + capitalize(u.leasedNote()) + u.holdersNote()
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// LeasePoolUnread is a pool whose orchestrator a status of every pool could
// not read, and why.
type LeasePoolUnread struct {
	Pool string `json:"pool"`
	Note string `json:"note"`
}

// LeaseStatusView is a lease status: the leases, and — when every pool is
// listed — each pool whose orchestrator could not be read. Such a pool's
// leases are zcp's own records, marked unverified.
type LeaseStatusView struct {
	Leases []LeaseView
	Unread []LeasePoolUnread
	// Warm is each pool's warm containers, for a zcp under the warm policy
	// (DP-27); nil without it.
	Warm []LeasePoolWarm
}

// unverifiedViews are zcp's records of a pool its orchestrator could not
// confirm: held — a record is written only by a successful acquire, and keeps
// no state that changes after it, parked included — marked unverified, with
// why.
func unverifiedViews(records []leaseRecord, why string) []LeaseView {
	views := make([]LeaseView, 0, len(records))
	for _, r := range records {
		v := r.view(LeaseStateHeld)
		v.AcquiredAt = r.AcquiredAt
		v.Unverified = true
		v.Note = "zcp's own record, unconfirmed: " + why
		views = append(views, v)
	}
	return views
}

// errorNote is an error as one line of a note: a platform error's message and
// what to do about it.
func errorNote(err error) string {
	var pe *platform.PlatformError
	if errors.As(err, &pe) {
		if pe.Suggestion != "" {
			return pe.Message + ". " + pe.Suggestion
		}
		return pe.Message
	}
	return err.Error()
}

// PoolShrink is what lowering a pool's maxContainers to To deletes: the pool
// deletes its highest-numbered containers above the new maximum within about
// 30 s, leased ones included, each with its /var/www, and their leases then
// answer container-not-found (live, 2026-10-23).
type PoolShrink struct {
	Pool string
	To   int
	// Holds is how many containers the orchestrator listed.
	Holds int
	// Deletes are the containers the lowering deletes, highest number first.
	Deletes []PoolShrinkContainer
	// Unread is why the containers could not be listed; empty when they were,
	// or when the lowering cannot delete any (a raise).
	Unread string
	// LowestSafe is the lowest maxContainers that deletes no leased container
	// (0 when none is leased); meaningful only when the containers were listed.
	LowestSafe int
}

// PoolShrinkContainer is one container a lowering deletes.
type PoolShrinkContainer struct {
	Alias  string
	Leased bool
	// Yours marks a lease zcp holds a record for; Branch is that lease's.
	Yours  bool
	Branch string
}

// LeasedDeletes are the leased containers the lowering deletes.
func (s PoolShrink) LeasedDeletes() []PoolShrinkContainer {
	var out []PoolShrinkContainer
	for _, c := range s.Deletes {
		if c.Leased {
			out = append(out, c)
		}
	}
	return out
}

// NeedsApproval reports a lowering that would delete a leased container, or
// whose deletions zcp could not check.
func (s PoolShrink) NeedsApproval() bool {
	return s.Unread != "" || len(s.LeasedDeletes()) > 0
}

// notice says what the lowering deletes, for the scale result.
func (s PoolShrink) notice() string {
	switch {
	case s.Unread != "":
		return fmt.Sprintf("zcp could not list the pool's containers (%s), so it cannot name the ones above maxContainers %d this lowering deletes.", s.Unread, s.To)
	case len(s.Deletes) == 0:
		return ""
	case len(s.LeasedDeletes()) == 0:
		names := make([]string, 0, len(s.Deletes))
		for _, c := range s.Deletes {
			names = append(names, c.Alias)
		}
		return fmt.Sprintf("This lowering deletes %s within about 30 s — free containers, leased by no one.", joinAnd(names))
	}
	names := make([]string, 0, len(s.Deletes))
	for _, c := range s.Deletes {
		names = append(names, c.Alias+" ("+c.Whose()+")")
	}
	return fmt.Sprintf("This lowering deletes %s within about 30 s. A deleted container takes its /var/www with it; zerops_lease action=status lists a lease of yours on one as lost, and its release drops the record.", joinAnd(names))
}

// Whose says whose the container is: your lease (with its branch), another
// holder's, or free.
func (c PoolShrinkContainer) Whose() string {
	switch {
	case c.Yours && c.Branch != "":
		return "your lease, branch " + c.Branch
	case c.Yours:
		return "your lease"
	case c.Leased:
		return "another holder's lease"
	}
	return "free"
}

// joinAnd joins names as "a", "a and b", "a, b and c".
func joinAnd(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

func PoolMaxNeedsLeaseCheck(current *platform.ServiceStack, to int) bool {
	eff := effectiveAutoscaling(current)
	return eff == nil || eff.HorizontalMaxCount <= 0 || int32(to) < eff.HorizontalMaxCount
}

// planPoolShrink reads which containers lowering svc's maxContainers to `to`
// deletes. A raise (to at or above the maximum the service runs with) can
// delete nothing and reads nothing. Otherwise the orchestrator lists the
// containers (check-before-mutate); one that cannot be asked leaves Unread.
func planPoolShrink(ctx context.Context, d LeaseDeps, svc, current *platform.ServiceStack, to int) (PoolShrink, error) {
	s := PoolShrink{Pool: svc.Name, To: to}
	if !PoolMaxNeedsLeaseCheck(current, to) {
		return s, nil
	}
	records, err := readLeaseRecords(d.StateDir)
	if err != nil {
		return s, fmt.Errorf("read lease holders before lowering %s: %w", svc.Name, err)
	}
	own := map[string]leaseRecord{}
	var mate []string
	for _, record := range records {
		if record.PoolHostname == svc.Name && record.PoolServiceID == svc.ID {
			own[record.ContainerID] = record
			if record.HolderID != "" {
				mate = append(mate, record.alias())
			}
		}
	}
	unread := func(why string) (PoolShrink, error) {
		s.Unread = why
		if len(mate) > 0 {
			return s, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
				fmt.Sprintf("Cannot tell whether lowering %s would delete the Mate's lease (%s): %s", svc.Name, strings.Join(mate, ", "), why),
				"Keep the current maximum until the pool can be checked")
		}
		return s, nil
	}
	if d.Swarm == nil {
		return unread("this zcp cannot ask the pool's orchestrator here")
	}
	rp, err := orchestratorFor(ctx, d, svc)
	if err != nil {
		return unread(errorNote(err))
	}
	containers, err := d.containers(ctx, rp)
	if err != nil {
		return unread(errorNote(leaseOrchestratorError(ctx, d, rp, "list containers", err)))
	}
	// The listing may leave out a container of a lease zcp records (DP-2).
	var missing []string
	for id, r := range own {
		if slices.ContainsFunc(containers, func(c platform.SwarmContainer) bool { return c.ID == id }) {
			continue
		}
		c, err := d.renewLease(ctx, rp, r)
		if o, _ := renewedOwnership(c, err, reservedByOther); !o.lost() {
			missing = append(missing, r.alias())
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return unread("the pool's list of containers leaves out " + strings.Join(missing, ", ") + ", whose lease zcp holds")
	}
	s.Holds = len(containers)
	sorted := slices.Clone(containers)
	slices.SortFunc(sorted, func(a, b platform.SwarmContainer) int { return cmp.Compare(b.Number, a.Number) })
	// Yours while the orchestrator renews the record's lease, or does not
	// answer about it (DP-2): another holder's is theirs.
	owned := reservedOwnership(ctx, d, rp, own, containers)
	for i, c := range sorted {
		leased := leasedContainer(c)
		if leased && s.LowestSafe == 0 {
			s.LowestSafe = len(sorted) - i
		}
		if i >= len(sorted)-to {
			continue
		}
		pc := PoolShrinkContainer{Alias: leaseAlias(svc.Name, c.Number), Leased: leased}
		if r, ok := own[c.ID]; ok && leased && (owned[c.ID] == leaseOurs || owned[c.ID] == leaseUnverified) {
			if r.HolderID != "" {
				return s, platform.NewPlatformError(platform.ErrPermissionDenied,
					fmt.Sprintf("Lowering %s to %d would delete %s, the Mate's lease", svc.Name, to, pc.Alias),
					fmt.Sprintf("Keep maxContainers %d or higher, which deletes no lease", s.LowestSafe))
			}
			pc.Yours, pc.Branch = true, r.Branch
		}
		s.Deletes = append(s.Deletes, pc)
	}
	return s, nil
}
