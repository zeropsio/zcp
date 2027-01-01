package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// draftCallers keeps a Draft whole (docs/spec-workflows.md §8 DP-44): its
// branch's group holds a lease of every part the Draft affects, the callers'
// as well as the parts the agent leased. It reads the affected set with the
// one function a build reads it with (ops.AffectedParts), from the values
// each part's copy runs: a repository a handover hands over at that commit,
// one the agent's leases hold the branch in at their checkout, any other at
// its main in HQ.
type draftCallers struct {
	lease ops.LeaseDeps
	read  func() hq.MateRead
	// values reads app's parts' values (newPreviewValues).
	values func(app string, metas []*workflow.ServiceMeta) *previewValues
	// work runs a handover's pass that outlives the handover (passWithin).
	work serverWork
}

// serverWork is the server's own background work, which its Stop ends and
// waits for: spawn runs fn on it, and stopped closes at Stop. The zero value
// runs fn on a goroutine of its own, never stopped, for a call no server
// serves.
type serverWork struct {
	stopped <-chan struct{}
	spawn   func(func())
	// schemas are the platform's schemas a hand-over composes its Draft's
	// variables with (draftValues.carry); nil composes none.
	schemas *schema.Cache
}

// leaseDeps is deps with the warm policy's background work (DP-27, DP-32)
// run on w and given up once w stops; deps as they are for the zero value.
func (w serverWork) leaseDeps(deps ops.LeaseDeps) ops.LeaseDeps {
	if w.spawn != nil && deps.Warm != nil {
		warm := *deps.Warm
		warm.Go, warm.Stopped = w.spawn, w.stopped
		deps.Warm = &warm
	}
	return deps
}

func (w serverWork) run(fn func()) {
	if w.spawn == nil {
		go fn()
		return
	}
	w.spawn(fn)
}

// draftCallersFor is the pass over deps in the Mate rt describes; nil outside
// a Mate, where no Draft has callers to lease.
func draftCallersFor(deps ops.LeaseDeps, httpClient ops.HTTPDoer, rt runtime.Info) *draftCallers {
	if !rt.MateEnabled {
		return nil
	}
	git := devGitDeps{client: deps.Client, httpClient: httpClient, ssh: deps.SSH, rt: rt, stateDir: deps.StateDir}
	return &draftCallers{
		lease: deps,
		read:  func() hq.MateRead { return hqIdentity(rt).ReadMate(hq.MatePartRepos) },
		values: func(app string, metas []*workflow.ServiceMeta) *previewValues {
			return newPreviewValues(git, app, metas)
		},
	}
}

// handoverCallersBudget bounds how long a handover waits for its callers'
// leases before HQ hears it: a caller's pool that wakes, or creates a
// container, can take minutes, and its orchestrator call does not stop for
// a cancelled call.
const handoverCallersBudget = 60 * time.Second

// handoverCallersBound bounds a handover's callers pass as a whole, the part
// that outlives the handover included: past it, or once the server stops,
// it leases no further caller (one being reserved is recorded, or handed
// back), and the next pass leases what is left.
const handoverCallersBound = 10 * time.Minute

// passWithin is pass for the handover ask, waited for at most budget: past it, or
// once the call is cancelled, the pass goes on beside the handover as the
// server's own work, within handoverCallersBound, each caller it leases
// joining the Draft's runs as its copy runs, and its lines go to the log;
// the line returned says so.
func (c *draftCallers) passWithin(ctx context.Context, budget time.Duration, app, branch string, ask *handoverAsk) []string {
	if c == nil {
		return nil
	}
	done, gaveUp := make(chan []string), make(chan struct{})
	c.beside(ctx, func(passCtx context.Context) {
		lines := c.pass(passCtx, app, branch, ask)
		select {
		case done <- lines:
		case <-gaveUp:
			logCallersLines(branch, lines)
		}
	})
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case lines := <-done:
		return lines
	case <-timer.C:
	case <-ctx.Done():
	}
	close(gaveUp)
	return []string{fmt.Sprintf("Leasing the callers of branch %s took longer than %s, so the handover went on without waiting: each caller zcp is still leasing joins the Draft once its copy runs, and the next handover or push names any it could not lease.", branch, budget)}
}

// beside runs fn as the server's own work, under a context that ends at
// handoverCallersBound or once the server stops.
func (c *draftCallers) beside(ctx context.Context, fn func(context.Context)) {
	passCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), handoverCallersBound)
	c.work.run(func() {
		defer cancel()
		ended := make(chan struct{})
		defer close(ended)
		go func() {
			select {
			case <-c.work.stopped:
				cancel()
			case <-ended:
			}
		}()
		fn(passCtx)
	})
}

// logCallersLines writes the lines of a pass no call waits for to the log.
func logCallersLines(branch string, lines []string) {
	for _, line := range lines {
		fmt.Fprintf(os.Stderr, "[zcp] callers of branch %s, beside the call that asked: %s\n", branch, line)
	}
}

// draftCopies are the leases of a Draft's branch in its application, the
// agent's and the callers' zcp holds, as zcp's records keep them.
type draftCopies struct {
	agent, callers []ops.LeaseTargetInfo
}

func readDraftCopies(stateDir, app, branch string) (draftCopies, error) {
	leases, err := ops.LeaseBranches(stateDir)
	if err != nil {
		return draftCopies{}, err
	}
	var copies draftCopies
	for _, lease := range leases {
		if lease.MateHeld || lease.Branch != branch || lease.HQ == nil || lease.HQ.AppID != app {
			continue
		}
		if lease.Caller {
			copies.callers = append(copies.callers, lease)
		} else {
			copies.agent = append(copies.agent, lease)
		}
	}
	return copies, nil
}

// pass computes the Draft's affected set on branch and leases each part of
// it the group lacks: a changed part no copy of the agent's runs for the
// agent, a caller no copy runs for the caller; a caller copy whose part left
// the set is released through the unforced guard. Each lease of the branch
// then keeps the calls the set found for its part, which order the Draft's
// runs. handover is the Mate's handover the pass readies, nil at an acquire
// or a push (affected). It returns a line for each copy it leased, released
// or could not lease; it never fails the call it runs in. Asked for while
// another pass of the branch runs, it returns at once, saying so, and runs
// after that one as the server's own work (draftPasses).
func (c *draftCallers) pass(ctx context.Context, app, branch string, handover *handoverAsk) []string {
	if c == nil || app == "" || branch == "" || branch == hqBase {
		return nil
	}
	key := c.lease.StateDir + "\x00" + app + "\x00" + branch
	if !startDraftPass(key, handover) {
		return []string{fmt.Sprintf("A callers pass of branch %s is still running (a pool can take minutes to wake), so zcp runs this one once it ends, beside your call: each caller it leases joins the Draft once its copy runs.", branch)}
	}
	lines := c.passOnce(ctx, app, branch, handover)
	if next, ok := endDraftPass(key); ok {
		c.beside(ctx, func(ctx context.Context) {
			for asked := true; asked; next, asked = endDraftPass(key) {
				if ctx.Err() != nil {
					logCallersLines(branch, []string{"a pass asked for meanwhile did not run: the server stopped or the passes' bound passed, so the next acquire, push or handover of the branch leases what is left"})
					continue
				}
				logCallersLines(branch, c.passOnce(ctx, app, branch, next))
			}
		})
	}
	return lines
}

// passOnce is one pass of the branch, run while it holds its turn
// (startDraftPass).
func (c *draftCallers) passOnce(ctx context.Context, app, branch string, handover *handoverAsk) []string {
	copies, err := readDraftCopies(c.lease.StateDir, app, branch)
	if err != nil {
		return []string{fmt.Sprintf("The callers of branch %s were not read: zcp could not read its lease records (%v).", branch, err)}
	}
	if len(copies.agent) == 0 {
		return nil
	}
	metas, err := workflow.ListServiceMetas(c.lease.StateDir)
	if err != nil {
		return []string{fmt.Sprintf("The callers of branch %s were not read: zcp could not read its pairs (%v).", branch, err)}
	}
	values := c.values(app, metas)
	partOf := map[string]string{}
	for part, pool := range values.pools {
		partOf[pool] = part
	}
	affected, unread, err := c.affected(ctx, app, branch, values, metas, partOf, copies, handover)
	if err != nil {
		return []string{fmt.Sprintf("The callers of branch %s were not read, so none was leased: %v.", branch, err)}
	}
	var lines []string
	for _, part := range unread {
		if part.caller {
			continue // the values that were read make it a caller, so it is leased
		}
		if part.adds {
			lines = append(lines, fmt.Sprintf("Part %s of repository %s may be one this Draft adds, but its files could not be read (%v), so zcp leased no copy of it.", part.part.Part, part.part.Repo, part.err))
			continue
		}
		line := part.line()
		lines = append(lines, strings.ToUpper(line[:1])+line[1:]+", so the Draft reaches it at its main's preview.")
	}
	poolOf := map[string]string{}
	for pool, part := range partOf {
		poolOf[part] = pool
	}
	agents, held := map[string]bool{}, map[string]bool{}
	for _, lease := range copies.agent {
		agents[lease.Pool], held[lease.Pool] = true, true
	}
	for _, lease := range copies.callers {
		held[lease.Pool] = true
	}
	wanted := map[string]bool{}
	calls := map[string][]string{}
	for _, a := range affected {
		pool, ok := poolOf[a.Part]
		if !ok {
			continue
		}
		calls[pool], wanted[pool] = a.Calls, true
		if changed := a.Role == topology.PreviewChanged; (changed && !agents[pool]) || (!changed && !held[pool]) {
			lines = append(lines, c.acquire(ctx, a.Part, pool, branch, changed))
		}
	}
	for _, lease := range copies.callers {
		if !wanted[lease.Pool] {
			lines = append(lines, c.release(ctx, lease, partOf[lease.Pool]))
		}
	}
	if err := ops.RecordDraftCalls(c.lease.StateDir, app, branch, calls); err != nil {
		lines = append(lines, fmt.Sprintf("zcp could not record which copies of branch %s call which, so its runs keep their host order: %v.", branch, err))
	}
	return lines
}

// draftPasses are the Draft branches (stateDir, app, branch) a callers pass
// runs on, each with the pass asked for meanwhile, nil while none was. One
// pass of a branch runs at a time, so one that outlived its handover reads
// the set before a newer pass does and finishes before it reads; a pass
// asked for meanwhile never waits for it (an agent's acquire would hang on
// a pool that wakes for minutes) but runs after it, beside the call, with
// the newest ask's stated parts.
var draftPasses = struct {
	sync.Mutex
	running map[string]*draftPassAsk
}{running: map[string]*draftPassAsk{}}

type draftPassAsk struct{ handover *handoverAsk }

// startDraftPass takes key's turn; false while a pass of key runs, which
// then runs one more for handover once it ends.
func startDraftPass(key string, handover *handoverAsk) bool {
	draftPasses.Lock()
	defer draftPasses.Unlock()
	if _, running := draftPasses.running[key]; running {
		draftPasses.running[key] = &draftPassAsk{handover: handover}
		return false
	}
	draftPasses.running[key] = nil
	return true
}

// endDraftPass ends key's turn, or hands it to the pass asked for meanwhile,
// whose handover it returns.
func endDraftPass(key string) (*handoverAsk, bool) {
	draftPasses.Lock()
	defer draftPasses.Unlock()
	ask := draftPasses.running[key]
	if ask == nil {
		delete(draftPasses.running, key)
		return nil, false
	}
	draftPasses.running[key] = nil
	return ask.handover, true
}

// affected is the Draft's part set out of every part of app's pool pairs,
// read as a build reads its set (previewValues.affectedBy): the touched
// repositories are the ones the agent's leases hold the branch in and those
// zcp's change ledger names for the branch. The changed parts are those
// HQ's build reads (ops.Affecting.Changed): at a handover the parts it
// states, every part of a touched repository where it states none; before
// one the parts the agent leases. A handover that states parts also changes
// each part it adds (addedParts). Each part's values are its
// repository's zerops.yaml where its copy runs: the commit a handover hands
// over there, else the agent's checkout in a repository a lease holds the
// branch in, else its main in HQ. unread names each part outside the changed
// set whose values could not be read, and each that may be added.
func (c *draftCallers) affected(ctx context.Context, app, branch string, values *previewValues, metas []*workflow.ServiceMeta, partOf map[string]string, copies draftCopies, handover *handoverAsk) (out []hq.PreviewPart, unread []unreadPart, err error) {
	checkouts := map[string][]string{} // repository → the agent's leases holding the branch there
	var stated []hq.PartRef
	var heads map[string]string
	if handover != nil {
		stated, heads = handover.Parts, handover.Heads
	}
	for _, lease := range copies.agent {
		checkouts[lease.HQ.Repo] = append(checkouts[lease.HQ.Repo], lease.Alias)
		if part, ok := partOf[lease.Pool]; ok && handover == nil {
			stated = append(stated, hq.PartRef{Repo: lease.HQ.Repo, Part: part})
		}
	}
	touched := slices.Sorted(maps.Keys(checkouts))
	if changes, err := workflow.ListHQChanges(c.lease.StateDir); err == nil {
		for _, change := range changes {
			if change.AppID == app && change.Branch == branch {
				touched = append(touched, change.Repos...)
			}
		}
	}
	var all []hq.PreviewPart
	for _, meta := range metas {
		if part, pooled := partOf[meta.Hostname]; pooled {
			all = append(all, hq.PreviewPart{Repo: meta.HQ.Repo, Part: part, Setup: meta.Stages[0].SetupName})
		}
	}
	type body struct {
		text string
		err  error
	}
	bodies := map[string]body{}
	var read *hq.MateRead
	mainOf := func(ctx context.Context, repo string) (string, error) {
		if read == nil {
			r := c.read()
			read = &r
		}
		return c.mainYaml(ctx, values, *read, repo)
	}
	bodyOf := func(ctx context.Context, repo string) (string, error) {
		got, ok := bodies[repo]
		if !ok {
			alias, commit := c.copyAt(ctx, checkouts[repo], heads[repo]), heads[repo]
			switch {
			case alias != "":
				_, got.text, got.err = ops.ReadRepoConfigFile(ctx, c.lease.SSH, alias, ops.LeaseWorkDir)
			case commit != "":
				got.text, got.err = values.zeropsYaml(ctx, hq.BuildRepo{Repo: repo, Main: commit})
			default:
				got.text, got.err = mainOf(ctx, repo)
			}
			bodies[repo] = got
		}
		return got.text, got.err
	}
	var added []hq.PartRef
	var unsure []unreadPart
	if handover != nil && stated != nil {
		if added, unsure, err = addedParts(ctx, values, all, touched, bodyOf, mainOf); err != nil {
			return nil, nil, err
		}
	}
	out, unread, err = values.affectedBy(ctx, all, ops.Affecting{Touched: touched, Stated: stated, Added: added}, func(ctx context.Context, part hq.PreviewPart) (ops.PartValues, error) {
		text, err := bodyOf(ctx, part.Repo)
		if err != nil {
			return ops.PartValues{}, err
		}
		return values.ofBody(ctx, part, text)
	})
	if err != nil {
		return nil, nil, err
	}
	// A part that may be added is said once, and not where it is leased as a
	// caller.
	for _, one := range unsure {
		unread = slices.DeleteFunc(unread, func(u unreadPart) bool { return u.part.Part == one.part.Part })
		if !slices.ContainsFunc(out, func(p hq.PreviewPart) bool { return p.Part == one.part.Part }) {
			unread = append(unread, one)
		}
	}
	return out, unread, nil
}

// copyAt is the one of leases whose checkout stands at commit, "" for none;
// the first of them where commit is "".
func (c *draftCallers) copyAt(ctx context.Context, leases []string, commit string) string {
	for _, alias := range leases {
		if commit == "" {
			return alias
		}
		if head, _, _, err := ops.ReadEditHead(ctx, c.lease.SSH, alias, ops.LeaseWorkDir); err == nil && head == commit {
			return alias
		}
	}
	return ""
}

// addedParts are the parts of all the change adds, as its Preview build finds
// them (previewStandIn): in a repository it touches, one whose stage the
// project does not run and a setup of whose pair its copy (bodyOf) writes
// otherwise than main (mainOf). A file that does not parse holds no setup;
// one that cannot be read adds no part, and unread names the part.
func addedParts(ctx context.Context, values *previewValues, all []hq.PreviewPart, touched []string, bodyOf, mainOf func(context.Context, string) (string, error)) (added []hq.PartRef, unread []unreadPart, err error) {
	services, err := values.projectServices(ctx)
	if err != nil {
		return nil, nil, err
	}
	doc := func(read func(context.Context, string) (string, error), repo string) (*ops.ZeropsYmlDoc, error) {
		text, err := read(ctx, repo)
		if err != nil {
			return nil, err
		}
		doc, _ := ops.ParseZeropsYmlContent([]byte(text), "")
		return doc, nil
	}
	for _, part := range all {
		if _, err := ops.FindService(services, part.Part); err == nil || !slices.Contains(touched, part.Repo) {
			continue
		}
		ran, err := doc(bodyOf, part.Repo)
		var main *ops.ZeropsYmlDoc
		if err == nil {
			main, err = doc(mainOf, part.Repo)
		}
		if err != nil {
			unread = append(unread, unreadPart{part: part, err: err, adds: true})
			continue
		}
		if setupIn(ran, part.Setup) == nil || !setupChanged(ran, main, part.Setup, values.poolSetups[part.Part]) {
			continue
		}
		added = append(added, hq.PartRef{Repo: part.Repo, Part: part.Part})
	}
	return added, unread, nil
}

// mainYaml is the zerops.yaml of repo's main as HQ holds it; an error where
// HQ holds no main of it yet, as a build reads it.
func (c *draftCallers) mainYaml(ctx context.Context, values *previewValues, read hq.MateRead, repo string) (string, error) {
	row, err := read.Repo(repo)
	if err != nil {
		return "", fmt.Errorf("HQ's main of %s was not read: %w", repo, err)
	}
	if row == nil || row.MainHead == nil {
		return "", fmt.Errorf("the main of %s is unknown", repo)
	}
	return values.zeropsYaml(ctx, hq.BuildRepo{Repo: repo, Main: *row.MainHead})
}

// acquire leases part's pool on branch for the Draft: in its repository the
// pool's recorded one. A part the Draft changes is leased as the agent's
// copy, a caller as zcp's. A full pool leaves the part at its main's
// preview.
func (c *draftCallers) acquire(ctx context.Context, part, pool, branch string, changed bool) string {
	acquire, role := ops.LeaseAcquireCaller, "calls"
	if changed {
		acquire, role = ops.LeaseAcquireChanged, "changes in"
	}
	change, err := acquire(ctx, c.lease, pool, "", branch)
	var full *ops.LeasePoolFullError
	switch {
	case errors.As(err, &full):
		return fmt.Sprintf("%s %s this Draft, but pool %s is full (all-reserved): the Draft reaches %s at its main's preview, and the values pointing at it keep the container's own value.", part, role, pool, part)
	case errors.Is(err, ops.ErrDraftCopiesGone):
		return fmt.Sprintf("%s %s this Draft, but branch %s holds no copy of the agent's any more (accepted, merged, dropped or released meanwhile), so zcp leased none for it.", part, role, branch)
	case err != nil:
		return fmt.Sprintf("%s %s this Draft, but zcp could not lease it on pool %s, so the Draft reaches %s at its main's preview: %v", part, role, pool, part, err)
	}
	aliases := make([]string, 0, len(change.Leases))
	var restarts []string
	for _, lease := range change.Leases {
		aliases = append(aliases, lease.Alias)
		for _, name := range lease.PreCheckout {
			restarts = append(restarts, fmt.Sprintf("zerops_dev_server action=restart hostname=%q name=%q", lease.Alias, name))
		}
	}
	leased := cmp.Or(strings.Join(aliases, ", "), pool)
	if len(restarts) > 0 {
		return fmt.Sprintf("%s %s this Draft: zcp leased %s on branch %s, but dev servers there still run the files from before its checkout, so the Draft runs the branch's %s only once each is restarted: %s.", part, role, leased, branch, part, strings.Join(restarts, "; "))
	}
	if changed {
		return fmt.Sprintf("%s changes in this Draft and no copy of yours ran it: zcp leased %s on branch %s for you, running the branch's %s wired to the Draft's copies, as its Preview will build it.", part, leased, branch, part)
	}
	return fmt.Sprintf("%s calls this Draft: zcp leased %s on branch %s for it, running %s's files wired to the Draft's copies.", part, leased, branch, part)
}

// release returns a caller copy whose part no longer calls the Draft,
// through the unforced guard: work in it keeps it, and so does the agent's
// takeover of it since the pass read it.
func (c *draftCallers) release(ctx context.Context, lease ops.LeaseTargetInfo, part string) string {
	view, err := ops.LeaseReleaseCaller(ctx, c.lease, lease.Alias, lease.AcquiredAt)
	if errors.Is(err, ops.ErrCallerCopyTaken) {
		return fmt.Sprintf("%s no longer calls this Draft, but its copy %s is not zcp's for it any more (the agent took it over), so zcp left it.", cmp.Or(part, lease.Pool), lease.Alias)
	}
	if err != nil {
		return fmt.Sprintf("%s no longer calls this Draft, but zcp kept its copy %s: %v", cmp.Or(part, lease.Pool), lease.Alias, err)
	}
	said := fmt.Sprintf("%s no longer calls this Draft: zcp released its copy %s", cmp.Or(part, lease.Pool), lease.Alias)
	if view.Recovery != "" {
		said += ". " + view.Recovery
	}
	return strings.TrimSuffix(said, ".") + "."
}

// DraftCallersAfterPush runs the callers pass (DP-44) for the branch the
// lease at alias holds, after a push of it zcp relayed (`zcp git <alias>
// push`): a link the push added leases its new caller. A lease zcp holds for
// a caller, or one outside a Mate, leads to nothing.
func DraftCallersAfterPush(ctx context.Context, deps ops.LeaseDeps, httpClient ops.HTTPDoer, rt runtime.Info, alias string) []string {
	return draftCallersFor(deps, httpClient, rt).afterPush(ctx, alias)
}

func (c *draftCallers) afterPush(ctx context.Context, alias string) []string {
	if c == nil {
		return nil
	}
	lease, ok, err := ops.LeaseTarget(c.lease.StateDir, alias)
	if err != nil || !ok || lease.MateHeld || lease.Caller || lease.HQ == nil {
		return nil
	}
	return c.pass(ctx, lease.HQ.AppID, lease.Branch, nil)
}

// acquiredCallers runs the callers pass for each Draft branch the agent's
// acquire took a lease of (DP-44), on work, the server's own: a pass asked
// for while this one runs follows it there.
func acquiredCallers(ctx context.Context, c *draftCallers, work serverWork, leases []ops.LeaseView) []string {
	if c != nil {
		c.work = work
	}
	var lines []string
	seen := map[string]bool{}
	for _, lease := range leases {
		if lease.HQ == nil || lease.HolderID != "" || lease.Caller || seen[lease.HQ.AppID+"\x00"+lease.Branch] {
			continue
		}
		seen[lease.HQ.AppID+"\x00"+lease.Branch] = true
		lines = append(lines, c.pass(ctx, lease.HQ.AppID, lease.Branch, nil)...)
	}
	return lines
}

// reportDraftCopies reads every copy of app's Draft on branch that zcp holds,
// the agent's and its callers', into the Mate's status file at statusPath,
// each once its servers settle (ops.ReadDevServersSettled, bounded): the runs
// HQ shows with a handover then carry each copy's state and address from its
// first report, never a copy still starting at an older read. A copy that
// does not answer is reported as its read found it.
func reportDraftCopies(ctx context.Context, d ops.LeaseDeps, statusPath, app, branch string) {
	copies, err := readDraftCopies(d.StateDir, app, branch)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[zcp] read the copies of branch %s: %v\n", branch, err)
		return
	}
	var reads sync.WaitGroup
	for _, lease := range append(copies.agent, copies.callers...) {
		if lease.Parked {
			continue // a parked copy runs nothing to read
		}
		reads.Go(func() {
			read, readErr := ops.ReadDevServersSettled(ctx, d.SSH, lease.Alias, supervisorRoot(d.StateDir, lease.Alias))
			if readErr != nil {
				// An unanswered read says nothing of the copy: the state
				// last read stands, and the copy's watch reads it again.
				fmt.Fprintf(os.Stderr, "[zcp] read copy %s at the handover of branch %s: %v\n", lease.Alias, branch, readErr)
				return
			}
			if err := reportLeaseCopy(ctx, d, statusPath, lease, read, nil); err != nil {
				fmt.Fprintf(os.Stderr, "[zcp] report copy %s: %v\n", lease.Alias, err)
			}
		})
	}
	reads.Wait()
}
