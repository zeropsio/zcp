package ops

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/state/leases"
	"github.com/zeropsio/zcp/internal/topology"
)

// A branch that spans several app parts holds one lease per part's pool
// (DP-17), and each part's dev servers reach the same branch's sibling
// workspaces by container hostname (docs/spec-workflows.md §8 DP-22), or from
// a browser by preview URL (DP-31): which of a lease's values reach another
// part, and what they read, is the one wiring function's answer with the
// Draft's table (lease_overlay.go). zcp sends the full overlay — empty
// included, which also drops whatever a previous holder of the container left
// — before it starts or reloads a lease's servers: a dev-server start or
// restart, and an acquire's supervisor step (a reset took the supervisor's
// state with it, so nothing carries over). `ctl env` is a capability: an
// older supervisor's ctl fails on the verb, so zcp sends it only when `ctl
// version` lists env.
//
// A released container goes to the pool's next acquirer under the same
// hostname, so a sibling still wired to it would reach someone else's
// workspace. Every change zcp makes to a group's membership therefore first
// hands every other lease of the group the overlay recomputed without (or
// with) the lease (DP-26): an acquire that adds a lease, after its checkout,
// and a release that takes one away, before the orchestrator is asked — a
// release that then fails hands it back with the lease still in. A lease zcp
// cannot rewire is a note naming it and the call that sends the overlay
// again, never a refusal: another lease's health must not strand a container.
// A lease that ends outside zcp is not chased; status names the wiring that
// still points at its container (wiring: stale) and changes nothing.

// previewURLFunc is the public address of a pool's preview port as
// zerops_dev_server status reports a lease's (https, the pool's subdomain on
// that port), "" when the pool serves none there.
type previewURLFunc func(pool string, port int) string

// leasePreviewURLs builds preview addresses from the pools' REST-authoritative
// details, whether or not a pool's subdomain is on yet: the address does not
// change when it goes on, and a lease's dev-server start turns it on (DP-19).
// nil without an API client.
func leasePreviewURLs(ctx context.Context, client platform.Client, projectID string) previewURLFunc {
	if client == nil {
		return nil
	}
	return func(pool string, port int) string {
		return leasePreviewURL(ctx, client, projectID, pool, port, false)
	}
}

// leaseReach is lease's overlay (DP-22): values, its own values
// (overlayReads.leaseValues), wired by the Draft's table of its group as
// zcp's records hold it (leaseGroupWithout) —
// never the orchestrator. own is the declaration of the lease's checkout as
// the caller read it, nil to read it. Values naming no part (no part's
// hostname is in one) read nothing more.
func (o overlayReads) leaseReach(ctx context.Context, lease LeaseTargetInfo, values leaseValues, own *devsup.Declaration) (LeaseReach, error) {
	branch := cmp.Or(lease.Branch, leaseDefaultBranch)
	var served map[string]PoolServes
	if o.poolParts != nil {
		served = o.poolParts()
	}
	parts := PoolPartsFunc(func() map[string]PoolServes { return served }).parts()
	if !namesAPart(values.all, parts) {
		return draftTable{}.reach(values, branch), nil
	}
	group, err := leaseGroupWithout(o.stateDir, lease.Alias, nil)
	if err != nil {
		return LeaseReach{}, fmt.Errorf("read the group of lease %s: %w", lease.Alias, err)
	}
	known := map[string]*devsup.Declaration{}
	if own != nil {
		known[lease.Alias] = own
	}
	o.poolParts = func() map[string]PoolServes { return served }
	table := o.readDraftTable(ctx, group, known)
	reach := table.reach(values, branch)
	reach.unread = table.unread
	return reach, nil
}

// namesAPart reports whether one of values holds the hostname of a part, as
// itself or as a reference spells it: every way a value points at a part does.
func namesAPart(values, parts map[string]string) bool {
	for _, value := range values {
		for _, part := range parts {
			if strings.Contains(value, part) || strings.Contains(value, strings.ReplaceAll(part, "-", "_")) {
				return true
			}
		}
	}
	return false
}

// ctlArgs is the `zcp-devsup ctl` argv that replaces the supervisor's overlay
// with exactly the reach's: every pair, or --clear when it is empty.
func (r LeaseReach) ctlArgs() []string {
	if len(r.overlay) == 0 {
		return []string{devsup.CapabilityEnv, "--clear"}
	}
	args := []string{devsup.CapabilityEnv}
	for _, name := range slices.Sorted(maps.Keys(r.overlay)) {
		args = append(args, "--set", name+"="+r.overlay[name])
	}
	return args
}

// names lists the variables the overlay sets.
func (r LeaseReach) names() string {
	return strings.Join(slices.Sorted(maps.Keys(r.overlay)), ", ")
}

// leftText says that name keeps the container's own value, and why.
func (r LeaseReach) leftText(name string) string {
	return fmt.Sprintf("%s keeps the container's own value (%s)", name, r.why[name])
}

// sentence says what alias's dev servers start with, "" when nothing is
// reported. It names variables, parts and where they are reached, never a
// value.
func (r LeaseReach) sentence(alias string) string {
	if !r.reported() {
		return ""
	}
	var set, left []string
	for _, name := range slices.Sorted(maps.Keys(r.Set)) {
		var reached []string
		for _, p := range r.Set[name] {
			reached = append(reached, p.Part+" at "+p.At)
		}
		set = append(set, fmt.Sprintf("%s reaching %s", name, strings.Join(reached, " and ")))
	}
	for _, name := range r.LeftToContainerEnv {
		left = append(left, r.leftText(name))
	}
	var said []string
	if len(set) > 0 {
		said = append(said, "get branch "+r.branch+"'s "+strings.Join(set, ", "))
	}
	if len(r.FromBranch) > 0 {
		said = append(said, "get "+strings.Join(r.FromBranch, ", ")+" from the zerops.yaml checked out there, not from the pool")
	}
	if len(said) == 0 {
		return "Dev servers on " + alias + ": " + strings.Join(left, ", ") + "."
	}
	return "Dev servers on " + alias + " " + strings.Join(append(said, left...), "; ") + "."
}

// olderSupervisorRecovery is how a held lease gets zcp's current supervisor.
func olderSupervisorRecovery(lease LeaseTargetInfo) string {
	return fmt.Sprintf("When the lease can be released safely, release it (zerops_lease action=release lease=%q) and acquire the branch again, which runs the newest zcp-devsup its container has.", lease.Alias)
}

// olderSupervisorText names a supervisor without the env capability and the
// variables it cannot set.
func olderSupervisorText(lease LeaseTargetInfo, v SupervisorVersion, w LeaseReach) string {
	return fmt.Sprintf("lease %s (a container of pool %s) runs zcp-devsup %s, whose `ctl version` does not list env, so it cannot set %s for its dev servers",
		lease.Alias, lease.Pool, cmp.Or(v.Version, "of unknown version"), w.names())
}

// overlayRestartBudget bounds the wait for the restarts a changed overlay
// sets off, as a start's own wait is bounded.
const overlayRestartBudget = time.Duration(maxDevServerWait) * time.Second

// leaseWiring is what wiring a lease's servers before a start did.
type leaseWiring struct {
	env LeaseReach
	// note says why zcp sent no overlay (the lease's values could not be
	// read), "" when it sent one.
	note string
	// changed: the overlay sent differs from the one the supervisor held.
	changed bool
	// restarted names the servers the supervisor restarted under the new
	// overlay during the call; pending those whose restart the wait did not
	// see.
	restarted map[string]bool
	pending   []string
}

// wireLeaseServers hands a lease's supervisor its overlay before a start or
// reload of its servers. The overlay is the lease's own values wired by the
// Draft's table (leaseReach); a supervisor whose `ctl version` does not list
// env never gets it — a start whose overlay is not empty is refused there
// with the way to a newer one, an empty one starts as before. Values that
// cannot be read send nothing: the servers keep the overlay they had, and the
// start says so. The overlay is computed from zcp's records and sent under the
// group's lock (lockLeaseGroup), so no release of a sibling drops it in
// between (DP-26); the lock is held for the records' read and the one `ctl
// env` exchange (devsupCtlTimeout), never for the wait. A changed overlay has
// the supervisor restart its running servers after its answer, one at a time,
// so zcp reads its status until each has been restarted: a start of a server
// still running under the old overlay would probe the process about to be
// restarted.
func wireLeaseServers(ctx context.Context, o overlayReads, p DevServerParams, ds *DevServers) (leaseWiring, error) {
	lease := *p.lease
	values, err := o.leaseValues(ctx, lease)
	if err != nil {
		return leaseWiring{note: fmt.Sprintf("zcp could not read %s's values (%v), so its servers keep the overlay they had.", lease.Alias, err)}, nil
	}
	var before devsup.State
	w, err := func() (leaseWiring, error) {
		unlock, err := lockLeaseTargetGroup(ctx, p.StateDir, lease)
		if err != nil {
			return leaseWiring{}, err
		}
		defer unlock()
		var own *devsup.Declaration
		if ds.DeclarationErr == nil {
			own = &ds.Declared
		}
		env, err := o.leaseReach(ctx, lease, values, own)
		if err != nil {
			return leaseWiring{}, err
		}
		if !ds.Supervisor.Supports(devsup.CapabilityEnv) {
			if len(env.overlay) > 0 {
				return leaseWiring{}, platform.NewPlatformError(platform.ErrPreflightFailed,
					"Not starting dev servers on "+p.Hostname+": "+olderSupervisorText(lease, ds.Supervisor, env)+" — they would read the container's own values instead.",
					olderSupervisorRecovery(lease))
			}
			return leaseWiring{env: env}, nil
		}
		var w leaseWiring
		before, w, err = sendLeaseOverlay(ctx, o.ssh, p.Hostname, ds, env)
		return w, err
	}()
	if err != nil || !w.changed {
		return w, err
	}
	return awaitLeaseOverlay(ctx, o.ssh, p.Hostname, ds, before, w)
}

// applyLeaseOverlay hands hostname's supervisor env as its overlay. A changed
// overlay has the supervisor restart its running servers after its answer,
// one at a time, so zcp reads its status until each has been restarted
// (awaitOverlayRestarts); the wiring names those restarted and those still to
// be. ds takes the supervisor's last answer.
func applyLeaseOverlay(ctx context.Context, ssh SSHDeployer, hostname string, ds *DevServers, env LeaseReach) (leaseWiring, error) {
	before, w, err := sendLeaseOverlay(ctx, ssh, hostname, ds, env)
	if err != nil || !w.changed {
		return w, err
	}
	return awaitLeaseOverlay(ctx, ssh, hostname, ds, before, w)
}

// sendLeaseOverlay sends env to hostname's supervisor as its overlay (`ctl
// env`, one exchange): before is its state as zcp last read it, and the wiring
// says whether the overlay changed. ds takes the supervisor's answer.
func sendLeaseOverlay(ctx context.Context, ssh SSHDeployer, hostname string, ds *DevServers, env LeaseReach) (devsup.State, leaseWiring, error) {
	before := ds.State
	st, err := supervisorCtl(ctx, ssh, hostname, env.ctlArgs()...)
	if err != nil {
		return devsup.State{}, leaseWiring{}, err
	}
	ds.observe(st)
	return before, leaseWiring{env: env, changed: !maps.Equal(before.Env, env.overlay)}, nil
}

// awaitLeaseOverlay waits, once sendLeaseOverlay changed hostname's overlay
// (w), for the restarts it set off (awaitOverlayRestarts) and names those
// restarted and those still to be; before is the state the send started from.
// ds takes the supervisor's last answer.
func awaitLeaseOverlay(ctx context.Context, ssh SSHDeployer, hostname string, ds *DevServers, before devsup.State, w leaseWiring) (leaseWiring, error) {
	st, pending, err := awaitOverlayRestarts(ctx, ssh, hostname, before, overlayRestartBudget, devServersSettlePoll)
	if err != nil {
		return leaseWiring{}, err
	}
	ds.observe(st)
	w.pending = pending
	w.restarted = map[string]bool{}
	for name, s := range st.Servers {
		if was, ok := before.Servers[name]; ok && s.Restarts > was.Restarts {
			w.restarted[name] = true
		}
	}
	return w, nil
}

// apply reports the wiring in a start's result: what the servers reach when
// one of the lease's values points at a part, why zcp sent nothing, and the
// servers whose restart under it zcp did not see.
func (w leaseWiring) apply(result *DevServerResult) {
	if w.env.reported() {
		env := w.env
		result.Reaches = &env
	}
	if s := w.env.sentence(result.Hostname); s != "" {
		result.Message += " " + s
	}
	if w.note != "" {
		result.Message += " " + w.note
	}
	if len(w.pending) > 0 {
		result.Message += fmt.Sprintf(" The supervisor had not yet restarted %s under the new overlay. %s",
			strings.Join(w.pending, ", "), RecheckSentence(result.Hostname, "", w.pending))
	}
}

// liveServer reports whether a server runs, or is starting, and is meant to.
func liveServer(s devsup.ServerState) bool {
	return s.Desired == devsup.DesiredRunning && (s.Status == devsup.StatusRunning || s.Status == devsup.StatusStarting)
}

// awaitOverlayRestarts reads the supervisor's status, after a `ctl env` that
// changed its overlay, until every server live before it has been restarted
// (its restart count grew) or no longer runs, or budget has passed. It answers
// the last state and, sorted, the servers it did not see restarted; a failed
// read ends the wait with its error.
func awaitOverlayRestarts(ctx context.Context, ssh SSHDeployer, hostname string, before devsup.State, budget, every time.Duration) (devsup.State, []string, error) {
	waiting := map[string]int{}
	for name, s := range before.Servers {
		if liveServer(s) {
			waiting[name] = s.Restarts
		}
	}
	deadline := time.Now().Add(budget)
	for {
		st, err := supervisorCtl(ctx, ssh, hostname, devServerActionStatus)
		if err != nil {
			return devsup.State{}, nil, err
		}
		var pending []string
		for name, restarts := range waiting {
			if now, ok := st.Servers[name]; ok && liveServer(now) && now.Restarts <= restarts {
				pending = append(pending, name)
			}
		}
		slices.Sort(pending)
		if len(pending) == 0 || !time.Now().Add(every).Before(deadline) {
			return st, pending, nil
		}
		select {
		case <-ctx.Done():
			return st, pending, nil
		case <-time.After(every):
		}
	}
}

// checkoutOverlay is the overlay an acquire's supervisor step or an unpark
// sends after the checkout: env, the `ctl env` argv (nil: none), and a note
// when the lease's values cannot be read or the supervisor cannot take a
// non-empty overlay. values are the lease's own values, read before the
// group's lock (nil with valuesErr when they could not be). A container
// without zcp-devsup gets nothing (the supervisor step names it);
// nothing here fails the acquire.
func (o overlayReads) checkoutOverlay(ctx context.Context, alias string, read leaseCheckoutRead, values leaseValues, valuesErr error) (LeaseReach, []string, string) {
	rec, err := loadLeaseRecord(o.stateDir, alias)
	if err != nil {
		return LeaseReach{}, nil, fmt.Sprintf("zcp could not read its record of %s, so it set no overlay for its dev servers (%v)", alias, err)
	}
	if valuesErr != nil {
		return LeaseReach{}, nil, fmt.Sprintf("zcp could not read %s's values (%v), so it set no overlay for its dev servers", alias, valuesErr)
	}
	lease := leaseTargetInfo(rec)
	env, err := o.leaseReach(ctx, lease, values, read.declaration)
	if err != nil {
		return LeaseReach{}, nil, fmt.Sprintf("zcp set no overlay for the dev servers: %v", err)
	}
	switch {
	case read.supervisor.Supports(devsup.CapabilityEnv):
		return env, env.ctlArgs(), ""
	case len(env.overlay) > 0 && read.supervisor.Version != "":
		return env, nil, olderSupervisorText(lease, read.supervisor, env) + "; they read the container's own values. " + olderSupervisorRecovery(lease)
	}
	return env, nil, ""
}

// sendCheckoutOverlay hands the supervisor of the lease behind alias, which
// answers, its overlay as an acquire's checkout or an unpark computes it
// (checkoutOverlay): its values read first, then computed from zcp's records
// and sent under the group's lock (lockLeaseGroup), so no release of a
// sibling drops it in between (DP-26). The lock is held for the records' read
// and the one `ctl env` exchange (devsupCtlTimeout), never for the
// supervisor's start. It answers the overlay, whether it was sent,
// checkoutOverlay's note and the supervisor's refusal.
func sendCheckoutOverlay(ctx context.Context, d LeaseDeps, alias string, read leaseCheckoutRead) (env LeaseReach, sent bool, note string, refused error) {
	o := d.overlayReads()
	rec, recErr := loadLeaseRecord(d.StateDir, alias)
	var values leaseValues
	var valuesErr error
	if recErr == nil {
		values, valuesErr = o.leaseValues(ctx, leaseTargetInfo(rec))
		unlock, err := lockRecordGroup(ctx, d.StateDir, rec)
		if err != nil {
			return LeaseReach{}, false, fmt.Sprintf("zcp set no overlay for the dev servers: %v", err), nil
		}
		defer unlock()
	}
	env, args, note := o.checkoutOverlay(ctx, alias, read, values, valuesErr)
	if args == nil {
		return env, false, note, nil
	}
	if _, err := supervisorCtl(ctx, d.SSH, alias, args...); err != nil {
		return env, false, note, err
	}
	return env, true, note, nil
}

// checkoutOverlayNote is checkoutOverlay's note alone, for a lease whose
// supervisor does not run, so nothing is sent.
func checkoutOverlayNote(ctx context.Context, d LeaseDeps, alias string, read leaseCheckoutRead) string {
	o := d.overlayReads()
	rec, err := loadLeaseRecord(d.StateDir, alias)
	var values leaseValues
	if err == nil {
		values, err = o.leaseValues(ctx, leaseTargetInfo(rec))
	}
	_, _, note := o.checkoutOverlay(ctx, alias, read, values, err)
	return note
}

// overlayRefusedNote is what an acquire says when the supervisor refused the
// overlay its step sent.
func overlayRefusedNote(alias string, env LeaseReach, err error) string {
	what := "the cleared overlay"
	if len(env.overlay) > 0 {
		what = "the overlay (" + env.names() + ")"
	}
	return fmt.Sprintf("the dev-server supervisor refused %s (%v), so its servers start without it; zerops_dev_server action=start hostname=%q sends it again", what, err, alias)
}

// LeaseChange is what an acquire or a release did: the leases it returned,
// and every other lease of their branch it handed the recomputed sibling
// overlay (DP-26).
type LeaseChange struct {
	Leases  []LeaseView
	Rewired []LeaseRewire
	// Ended says which leases of a released branch had ended before, where
	// another lease holds the alias now.
	Ended []string
}

// LeaseRewire is what handing one lease the overlay recomputed for a change of
// its group did (DP-26): what its servers reach — present when one of its
// values points at a part — the servers its supervisor restarted under it
// during the call, read back by the status reads that wait for them, those it
// had not yet restarted, and how long it took. A lease zcp could not rewire
// carries a note saying why and the call that sends the overlay again.
type LeaseRewire struct {
	Alias     string      `json:"alias"`
	Reaches   *LeaseReach `json:"reaches,omitempty"`
	Restarted []string    `json:"restarted,omitempty"`
	Pending   []string    `json:"pending,omitempty"`
	Note      string      `json:"note,omitempty"`
	Millis    int64       `json:"ms"`
	// changed: the supervisor took an overlay other than the one it held.
	changed bool
}

// rewireLeases hands every lease of members the overlay recomputed from zcp's
// records without the leases in leaving (aliases; nil: as the records stand),
// all at once, each with its own read, send and wait (rewireLease). why says
// in the notes what the change is ("without hqpool-3"). Each member's
// container is read first (readLeaseOwnership), all at once: one that is no
// longer its lease's is sent nothing — ssh would reach whoever holds it now —
// and is a note naming the release that drops its record, and it leaves the
// overlay the others get, since its hostname now names someone else's
// workspace; one the orchestrator does not answer about is sent nothing and
// is a note, while it stays in the others' overlay (it may still be this
// lease's). The members are one group, so the Draft's table is read once for
// all of them, with the declarations their own reads found. A lease whose
// container has no zcp-devsup runs no dev server and is left out. Nothing
// here fails the caller.
func rewireLeases(ctx context.Context, d LeaseDeps, members []leases.Record, leaving map[string]bool, why string) []LeaseRewire {
	type outcome struct {
		r    LeaseRewire
		kept bool
	}
	outcomes := make([]outcome, len(members))
	idx := make([]int, len(members))
	for i := range idx {
		idx[i] = i
	}
	verdicts := make([]leaseVerdict, len(members))
	runMembers(idx, func(i int) { verdicts[i] = readLeaseOwnership(ctx, d, members[i]) })
	without := maps.Clone(leaving)
	if without == nil {
		without = map[string]bool{}
	}
	for i, v := range verdicts {
		if v.own.lost() {
			without[members[i].Alias()] = true
		}
	}
	o := d.overlayReads()
	reads := make([]rewireRead, len(members))
	wired := func(i int) bool {
		v := verdicts[i]
		return !v.own.lost() && v.own != leaseUnverified && !parkedContainer(v.container)
	}
	runMembers(idx, func(i int) {
		if wired(i) {
			reads[i] = o.readRewire(ctx, members[i])
		}
	})
	table := sync.OnceValues(func() (draftTable, error) {
		var first string
		known := map[string]*devsup.Declaration{}
		for i, r := range reads {
			if !wired(i) || r.dsErr != nil {
				continue
			}
			first = cmp.Or(first, members[i].Alias())
			if r.ds.DeclarationErr == nil {
				known[members[i].Alias()] = &r.ds.Declared
			}
		}
		group, err := leaseGroupWithout(d.StateDir, first, without)
		if err != nil {
			return draftTable{}, err
		}
		return o.readDraftTable(ctx, group, known), nil
	})
	runMembers(idx, func(i int) {
		rec, v, alias := members[i], verdicts[i], members[i].Alias()
		switch {
		case v.own.lost():
			outcomes[i].r, outcomes[i].kept = LeaseRewire{Alias: alias, Note: lostLeaseNote(rec, v.why, "sent it no overlay "+why)}, true
		case v.own == leaseUnverified:
			outcomes[i].r, outcomes[i].kept = LeaseRewire{Alias: alias, Note: fmt.Sprintf("zcp sent %s no overlay %s: %s; %s sends it once its pool's orchestrator answers", alias, why, v.why, resendCall(alias, nil))}, true
		case parkedContainer(v.container):
			// Nothing answers on a parked lease; its unpark sends it the
			// overlay the records then give (DP-28).
			outcomes[i].r, outcomes[i].kept = LeaseRewire{Alias: alias, Note: fmt.Sprintf("%s is parked, so zcp sent it no overlay %s; %s sends it the branch's overlay as it then stands", alias, why, LeaseUnparkCall(alias))}, true
		default:
			outcomes[i].r, outcomes[i].kept = rewireLease(ctx, o, rec, reads[i], table, without, why)
		}
	})
	var out []LeaseRewire
	for _, o := range outcomes {
		if o.kept {
			out = append(out, o.r)
		}
	}
	return out
}

// rewireRead is what a rewire reads of one lease before it computes its
// overlay: its dev servers and its own values.
type rewireRead struct {
	ds        *DevServers
	dsErr     error
	values    leaseValues
	valuesErr error
}

// readRewire reads rec's dev servers and its own values, at once.
func (o overlayReads) readRewire(ctx context.Context, rec leases.Record) rewireRead {
	var r rewireRead
	var wg sync.WaitGroup
	wg.Go(func() { r.ds, r.dsErr = ReadDevServers(ctx, o.ssh, rec.Alias(), "") })
	wg.Go(func() { r.values, r.valuesErr = o.leaseValues(ctx, leaseTargetInfo(rec)) })
	wg.Wait()
	return r
}

// rewireLease hands one lease the overlay its group will have once the leases
// in leaving have left: its values wired by the group's table (table, read
// once for the group), sent when it differs from the one its supervisor holds
// (applyLeaseOverlay, which waits for the restarts). Values that cannot be
// read keep only the overlay's entries still naming a container, or the
// preview URL of a pool, of the group, so no server is left wired to one that
// left. kept is false for a lease without zcp-devsup.
func rewireLease(ctx context.Context, o overlayReads, rec leases.Record, read rewireRead, table func() (draftTable, error), leaving map[string]bool, why string) (r LeaseRewire, kept bool) {
	start := time.Now()
	alias := rec.Alias()
	r = LeaseRewire{Alias: alias}
	defer func() { r.Millis = time.Since(start).Milliseconds() }()
	ds, err := read.ds, read.dsErr
	var noSup *NoSupervisorError
	var unresponsive *SupervisorUnresponsiveError
	switch {
	case errors.As(err, &noSup) && !noSup.Installed:
		return r, false
	case errors.As(err, &noSup):
		r.Note = fmt.Sprintf("no zcp-devsup runs on %s, so zcp sent it no overlay %s; the next zerops_dev_server start there sends the branch's", alias, why)
		return r, true
	case errors.As(err, &unresponsive):
		r.Note = fmt.Sprintf("the dev-server supervisor on %s did not answer, so zcp could not send it the overlay %s; %s sends it again once it answers", alias, why, resendCall(alias, nil))
		return r, true
	case err != nil:
		r.Note = fmt.Sprintf("zcp could not read the dev-server supervisor on %s (%s), so its servers keep the overlay they had instead of the one %s; %s sends it again once it answers", alias, sshFailureText(err), why, resendCall(alias, nil))
		return r, true
	}
	ds.Service = rec.PoolHostname
	live := liveServers(ds.State)
	branch := recordBranch(rec)
	env := draftTable{}.reach(leaseValues{}, branch)
	parts := o.poolParts.parts()
	switch {
	case read.valuesErr != nil:
		records, err := readLeaseRecords(o.stateDir)
		if err != nil {
			r.Note = fmt.Sprintf("zcp could not read its records, so it sent %s no overlay %s (%v); %s sends it again", alias, why, err, resendCall(alias, live))
			return r, true
		}
		reach := groupContainers(rec, records, leaving)
		for name, value := range ds.State.Env {
			if reach.keeps(value) {
				env.overlay[name] = value
			}
		}
		r.Note = fmt.Sprintf("zcp could not read %s's values (%v), so it only dropped from its overlay the variables naming a container, or the preview URL of a pool, no lease of the branch holds then", alias, read.valuesErr)
	case namesAPart(read.values.all, parts):
		t, err := table()
		if err != nil {
			r.Note = fmt.Sprintf("zcp sent %s no overlay %s: %v; %s sends it again", alias, why, err, resendCall(alias, live))
			return r, true
		}
		env = t.reach(read.values, branch)
	default:
		env = draftTable{}.reach(read.values, branch)
	}
	if env.reported() {
		e := env
		r.Reaches = &e
	}
	if maps.Equal(ds.State.Env, env.overlay) {
		return r, true
	}
	if !ds.Supervisor.Supports(devsup.CapabilityEnv) {
		r.Note = joinNotes(r.Note, olderSupervisorText(leaseTargetInfo(rec), ds.Supervisor, env)+"; they read the container's own values. "+olderSupervisorRecovery(leaseTargetInfo(rec)))
		return r, true
	}
	w, err := applyLeaseOverlay(ctx, o.ssh, alias, ds, env)
	if err != nil {
		r.Note = joinNotes(r.Note, fmt.Sprintf("the dev-server supervisor on %s refused the overlay %s (%s), so its servers keep the one they had; %s sends it again", alias, why, sshFailureText(err), resendCall(alias, live)))
		return r, true
	}
	r.changed = w.changed
	r.Restarted = slices.Sorted(maps.Keys(w.restarted))
	r.Pending = w.pending
	if len(w.pending) > 0 {
		r.Note = joinNotes(r.Note, fmt.Sprintf("the supervisor on %s had not yet restarted %s under the new overlay. %s", alias, strings.Join(w.pending, ", "), RecheckSentence(alias, "", w.pending)))
	}
	return r, true
}

// resendCall is the call that hands alias's supervisor the branch's overlay
// again: a restart of one of its live servers — a start or restart sends the
// overlay first, and the supervisor restarts every server running under
// another one — or of whichever server, when zcp could not read which run.
func resendCall(alias string, live []string) string {
	if len(live) == 0 {
		return fmt.Sprintf("zerops_dev_server action=restart hostname=%q name=<one of its servers>", alias)
	}
	return fmt.Sprintf("zerops_dev_server action=restart hostname=%q name=%q", alias, live[0])
}

// liveServers names, sorted, the servers st runs or starts and means to.
func liveServers(st devsup.State) []string {
	var names []string
	for name, s := range st.Servers {
		if liveServer(s) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// siblingRecords is zcp's records of the other leases of rec's group (DP-17),
// in every repository of its application: none for a lease whose repository
// zcp does not know; records that cannot be read are its error.
func siblingRecords(stateDir string, rec leases.Record) ([]leases.Record, error) {
	key := recordGroupKey(rec)
	if key == "" {
		return nil, nil
	}
	group, err := leaseGroupRecords(stateDir, key, recordBranch(rec))
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(group, func(r leases.Record) bool { return r.Alias() == rec.Alias() }), nil
}

// handBackOverlay is a release's refusal once it failed after rec's siblings
// were rewired without it. A lease the orchestrator still reserves stays held,
// so every sibling the rewire changed gets the overlay with it back in — and
// the refusal says so, or which sibling it could not hand back. One whose
// container the orchestrator let go (the release went, its record could not
// be dropped), or that zcp cannot tell, is never handed back: the pool may
// give the container to its next holder; the siblings stay without it and the
// refusal names the call that wires them again. The caller's context may be
// what ended the release; the hand-back runs all the same.
func handBackOverlay(ctx context.Context, d LeaseDeps, rec leases.Record, siblings []leases.Record, rewired []LeaseRewire, cause error) error {
	alias := rec.Alias()
	changed := map[string]LeaseRewire{}
	for _, r := range rewired {
		if r.changed {
			changed[r.Alias] = r
		}
	}
	back := slices.DeleteFunc(slices.Clone(siblings), func(r leases.Record) bool { _, ok := changed[r.Alias()]; return !ok })
	if len(back) == 0 {
		return cause
	}
	ctx = context.WithoutCancel(ctx)
	text := fmt.Sprintf("zcp had handed %s the sibling overlay without %s before asking for the release", strings.Join(aliasesOf(back), ", "), alias)
	switch v := readLeaseOwnership(ctx, d, rec); v.own {
	case leaseUnverified, leaseGone, leaseFree, leaseOther:
		why := alias + "'s container is no longer its lease's (" + v.why + ")"
		if v.own == leaseUnverified {
			why = fmt.Sprintf("zcp could not tell whether %s's container is still its lease's (%s)", alias, v.why)
		}
		calls := make([]string, 0, len(back))
		for _, r := range back {
			calls = append(calls, resendCall(r.Alias(), changed[r.Alias()].Restarted))
		}
		text += fmt.Sprintf("; %s, so they stay without it — once %s is held again, %s wires them to it", why, alias, strings.Join(calls, "; "))
	case leaseOurs:
		var ok, failed []string
		for _, r := range rewireLeases(ctx, d, back, nil, "with "+alias+" back in") {
			if r.Note == "" {
				ok = append(ok, r.Alias)
			} else {
				failed = append(failed, r.Alias+" ("+r.Note+")")
			}
		}
		switch {
		case len(failed) == 0:
			text += fmt.Sprintf(", and as %s stays held it handed it back with %s back in", alias, alias)
		case len(ok) > 0:
			text += fmt.Sprintf("; it handed it back with %s back in to %s, but not to %s", alias, strings.Join(ok, ", "), strings.Join(failed, "; "))
		default:
			text += fmt.Sprintf("; it could not hand it back with %s back in to %s", alias, strings.Join(failed, "; "))
		}
	}
	var pe *platform.PlatformError
	if !errors.As(cause, &pe) {
		return fmt.Errorf("%w (%s)", cause, text)
	}
	out := *pe
	out.Message += "; " + text
	return &out
}

func aliasesOf(records []leases.Record) []string {
	out := make([]string, 0, len(records))
	for _, r := range records {
		out = append(out, r.Alias())
	}
	return out
}

// LeaseWiringStale marks a lease whose dev servers run with an overlay naming
// a container no lease of its group holds (DP-26).
const LeaseWiringStale = "stale"

// leaseOverlay is a lease supervisor's overlay as one read found it: the
// variables it sets and, sorted, the servers running under it.
type leaseOverlay struct {
	env  map[string]string
	live []string
}

// overlayOf reads a lease's overlay from the supervisor part of status's read
// of its checkout (leasePreviewCommand): nil unless its `ctl version` lists env
// and its `ctl status` answered.
func overlayOf(part string) *leaseOverlay {
	sections, err := splitDevsupSections(part)
	if err != nil {
		return nil
	}
	version, ok := sections["version"]
	if !ok || version.code != devsupCodeOK {
		return nil
	}
	var v SupervisorVersion
	if json.Unmarshal([]byte(version.body), &v) != nil || !v.Supports(devsup.CapabilityEnv) {
		return nil
	}
	status, ok := sections["status"]
	if !ok || status.code != devsupCodeOK {
		return nil
	}
	var st devsup.State
	if json.Unmarshal([]byte(status.body), &st) != nil {
		return nil
	}
	return &leaseOverlay{env: st.Env, live: liveServers(st)}
}

// groupReach is what the leases of a group (DP-17) are reached by: their
// containers' hostnames, and their pools, which a preview URL names; pools
// are every pool zcp holds a record of, so an address of another service is
// never read as a preview URL.
type groupReach struct {
	containers, pools, known map[string]bool
}

// offending is the first container hostname, or pool of a preview URL, value
// names that no lease of the group holds; "" for neither when every one it
// names is the group's.
func (g groupReach) offending(value string) (container, pool string) {
	for _, host := range containerHostnameIn.FindAllString(value, -1) {
		if !g.containers[host] {
			return host, ""
		}
	}
	for _, m := range previewURLIn.FindAllStringSubmatch(value, -1) {
		if g.known[m[1]] && !g.pools[m[1]] {
			return "", m[1]
		}
	}
	return "", ""
}

// keeps reports whether an overlay value names only leases of the group.
func (g groupReach) keeps(value string) bool {
	container, pool := g.offending(value)
	return container == "" && pool == ""
}

// groupContainers is what the leases of rec's group (DP-17) among records —
// rec's own always — are reached by, leaving out the aliases in gone.
func groupContainers(rec leases.Record, records []leases.Record, gone map[string]bool) groupReach {
	reach := groupReach{containers: map[string]bool{rec.ContainerHostname: true}, pools: map[string]bool{rec.PoolHostname: true}, known: map[string]bool{rec.PoolHostname: true}}
	for _, r := range records {
		reach.known[r.PoolHostname] = true
	}
	repo := recordRepo(rec)
	if repo == "" {
		return reach
	}
	branch := recordBranch(rec)
	for _, r := range records {
		if !gone[r.Alias()] && recordBranch(r) == branch && topology.SameRepoURL(recordRepo(r), repo) {
			reach.containers[r.ContainerHostname] = true
			reach.pools[r.PoolHostname] = true
		}
	}
	return reach
}

// staleWiring says, "" when nothing is stale, that rec's live servers run with
// an overlay naming a container, or the preview URL of a pool, that no lease
// of its group holds — its group among records, less the aliases in lost —
// each variable with what it names and whose it was (never its value), and
// the call that sends the branch's overlay again.
func staleWiring(rec leases.Record, o leaseOverlay, records []leases.Record, lost map[string]bool) string {
	if len(o.live) == 0 {
		return ""
	}
	reach := groupContainers(rec, records, lost)
	owners := make(map[string]leases.Record, len(records))
	for _, r := range records {
		owners[r.ContainerHostname] = r
	}
	var stale []string
	for _, name := range slices.Sorted(maps.Keys(o.env)) {
		container, pool := reach.offending(o.env[name])
		if container == "" && pool == "" {
			continue
		}
		stale = append(stale, fmt.Sprintf("%s (%s)", name, staleWhose(rec, container, pool, records, owners, lost)))
	}
	if len(stale) == 0 {
		return ""
	}
	return fmt.Sprintf("its dev servers (%s) run with %s, which no lease of branch %s holds now — the pool hands such a container, and its preview port, to its next holder, so they would reach someone else's workspace; %s sends the branch's overlay again",
		strings.Join(o.live, ", "), strings.Join(stale, ", "), recordBranch(rec), resendCall(rec.Alias(), o.live))
}

// staleWhose says whose the container, or the preview of pool, a stale
// overlay value names was: a lease of rec's group lost by this status's word,
// a lease of another branch or repository, or none zcp holds.
func staleWhose(rec leases.Record, container, pool string, records []leases.Record, owners map[string]leases.Record, lost map[string]bool) string {
	if pool != "" {
		for _, r := range records {
			if r.PoolHostname == pool && lost[r.Alias()] && recordBranch(r) == recordBranch(rec) && topology.SameRepoURL(recordRepo(r), recordRepo(rec)) {
				return r.Alias() + "'s preview URL, whose lease is lost"
			}
		}
		return fmt.Sprintf("a preview URL of pool %s, where branch %s holds no lease now", pool, recordBranch(rec))
	}
	owner, ok := owners[container]
	switch {
	case !ok:
		return container + ", a container zcp holds no lease of"
	case lost[owner.Alias()]:
		return owner.Alias() + "'s container, whose lease is lost"
	case recordBranch(owner) != recordBranch(rec):
		return owner.Alias() + "'s container, a lease of branch " + recordBranch(owner)
	}
	return owner.Alias() + "'s container, a lease of another repository"
}

// markStaleWiring marks each lease of views whose read found its servers
// running with an overlay naming a container no lease of its group holds by
// this status's word — a group record the orchestrator gave as lost, or no
// record of the group at all — wiring: stale, its note saying which and the
// call that fixes it. It changes nothing anywhere (docs/spec-mate.md §0 rule
// 4): a lease that ended outside zcp is not chased.
func markStaleWiring(records []leases.Record, views []LeaseView) {
	lost := map[string]bool{}
	for _, v := range views {
		if v.State == LeaseStateLost {
			lost[v.Alias] = true
		}
	}
	byAlias := make(map[string]leases.Record, len(records))
	for _, r := range records {
		byAlias[r.Alias()] = r
	}
	for i := range views {
		v := &views[i]
		rec, ok := byAlias[v.Alias]
		if v.overlay == nil || !ok {
			continue
		}
		if why := staleWiring(rec, *v.overlay, records, lost); why != "" {
			v.Wiring = LeaseWiringStale
			v.Note = joinNotes(v.Note, "wiring stale: "+why+" (status changes nothing)")
		}
	}
}

// applyStaleWiring marks a dev-server status of a lease whose servers run with
// an overlay naming a container no lease of its group holds by zcp's records
// wiring: stale, saying which and the call that fixes it; it changes nothing.
func (r *DevServerResult) applyStaleWiring(stateDir string, lease LeaseTargetInfo, st devsup.State) {
	records, err := readLeaseRecords(stateDir)
	if err != nil {
		return
	}
	i := slices.IndexFunc(records, func(x leases.Record) bool { return x.Alias() == lease.Alias })
	if i < 0 {
		return
	}
	o := leaseOverlay{env: st.Env, live: liveServers(st)}
	if why := staleWiring(records[i], o, records, nil); why != "" {
		r.Wiring = LeaseWiringStale
		r.Message += " Wiring stale: " + why + "."
	}
}
