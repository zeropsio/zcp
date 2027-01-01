package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/httpc"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/git"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

const (
	whereNoAnswer = "no answer in 3 s"
	// whereReadBound bounds a checkout's read outside a where call, as long
	// as where waits (whereNoAnswer).
	whereReadBound = 3 * time.Second
	// whereReadAgain is the pause before a project read Zerops did not answer
	// is made again.
	whereReadAgain = 200 * time.Millisecond
)

type whereEvent struct {
	kind, host, value string
	head, repo, root  string
	ref               *topology.BranchRef
	baseUnpushed      *int
	change            *hq.Change
	envelope          workflow.StateEnvelope
	services          []platform.ServiceStack
	changes           []workflow.HQRepoChanges
	standing          string
	read              ops.DevServerRead
	dirty, lease      bool
	repairDue         bool
	repairFailed      []string
	ownStage          *workflow.WhereOwnStage
	repos             []workflow.WhereRepo
	state             *hq.MateState
	asks              []ops.VaultAsk
	err               error
}

// whereGatherer owns this call's coordinator. Its maps and pending count are
// changed only by the receiving goroutine; readers deliver independent events.
type whereGatherer struct {
	deps         ops.LeaseDeps
	rt           runtime.Info
	aliases      []string
	now          time.Time
	events       chan whereEvent
	pending      int
	env          workflow.StateEnvelope
	havePreview  bool
	unread       string // why the project was not read, "" when it was
	haveEnvelope bool
	services     []platform.ServiceStack
	branches     map[string]whereEvent
	servers      map[string]ops.DevServerRead
	work         map[string]ops.DevServerRead
	changes      []workflow.HQRepoChanges
	standing     string
	refs         map[string]whereEvent
	hqReads      map[string]whereEvent
	repairDue    bool
	repairFailed []string
	openAsks     []ops.VaultAsk
	ownStage     *workflow.WhereOwnStage
	repos        []workflow.WhereRepo
	// mate is the Mate's state: this where's own read once it answered, else
	// asked for when a change's step turns on it.
	mate mateStateOf
}

// WhereAnswer reads the facts for a turn without changing a checkout or a
// supervisor. The caller supplies the shared deadline and the read time.
func WhereAnswer(ctx context.Context, deps ops.LeaseDeps, rt runtime.Info, aliases []string, now time.Time) (string, error) {
	answer, _, err := WhereAnswerRepairDue(ctx, deps, rt, aliases, now)
	return answer, err
}

// WhereAnswerRepairDue is WhereAnswer, and whether its read of the Mate's
// state in HQ holds a clash HQ told this Mate of that zcp repairs itself in
// the recipe repository (tierRepairDue): the where a turn reads is where zcp
// first sees HQ's conflict notice, and the repair is zcp's
// own, never the agent's, so the caller starts it (RunTierRepair) and the
// agent only ends its turn. The answer itself changes nothing.
func WhereAnswerRepairDue(ctx context.Context, deps ops.LeaseDeps, rt runtime.Info, aliases []string, now time.Time) (string, bool, error) {
	g := newWhereGatherer(deps, rt, aliases, now)
	if err := g.gather(ctx); err != nil {
		return "", false, err
	}
	return g.render(), g.repairDue, nil
}

func newWhereGatherer(deps ops.LeaseDeps, rt runtime.Info, aliases []string, now time.Time) *whereGatherer {
	if deps.Client == nil || deps.ProjectID == "" {
		return nil
	}
	return &whereGatherer{
		deps: deps, rt: rt, aliases: aliases, now: now,
		events: make(chan whereEvent, 256), pending: 3,
		branches: map[string]whereEvent{},
		servers:  map[string]ops.DevServerRead{}, work: map[string]ops.DevServerRead{},
		refs: map[string]whereEvent{}, hqReads: map[string]whereEvent{},
	}
}

func (g *whereGatherer) gather(ctx context.Context) error {
	if g == nil {
		return fmt.Errorf("where: no project key or project")
	}
	g.start(ctx)
	g.receive(ctx)
	return nil
}

// pauseFor waits d, false when ctx ended first.
func pauseFor(ctx context.Context, d time.Duration) bool {
	select {
	case <-time.After(d):
		return true
	case <-ctx.Done():
		return false
	}
}

// gatherEdit uses the caller's already-read project and leases, then reads
// the checkout and change facts that the edit step needs.
func (g *whereGatherer) gatherEdit(ctx context.Context, env workflow.StateEnvelope) error {
	if g == nil {
		return fmt.Errorf("where: no project key or project")
	}
	g.pending = 0
	g.havePreview, g.haveEnvelope, g.env = true, true, env
	g.changes = env.HQChanges
	for _, service := range env.Services {
		if len(service.PairStageHostnames()) > 0 && !service.DevIsPool {
			g.startDev(ctx, service.Hostname, service.HQRepo)
		}
	}
	g.startLeases(ctx)
	g.receive(ctx)
	return nil
}

func (g *whereGatherer) receive(ctx context.Context) {
	for g.pending > 0 {
		select {
		case event := <-g.events:
			g.process(ctx, event)
		case <-ctx.Done():
			g.atDeadline(ctx)
			return
		}
	}
}

func (g *whereGatherer) start(ctx context.Context) {
	preview := workflow.WithEnvelopePreview(func(env workflow.StateEnvelope, services []platform.ServiceStack) {
		g.send(ctx, whereEvent{kind: "preview", envelope: env, services: services})
	})
	deps := g.deps
	// One read of the Mate's state in HQ serves the envelope's lease starts
	// and the changes.
	read := mateWhereRead(g.rt)
	g.mate = func() *hq.MateState { return nil }
	options := leaseEnvelopeOptions(deps.Client, deps.ProjectID, deps.StateDir, g.rt, 3*time.Second,
		workflow.WithLeaseReader(leaseReaderWith(deps.Client, deps.ProjectID, deps.StateDir, deps.Swarm, deps.Host, 3*time.Second)), preview,
		workflow.WithLeaseHQ(read))
	go func() {
		env, err := workflow.ComputeEnvelope(ctx, deps.Client, deps.StateDir, deps.ProjectID, g.rt, g.now, options...)
		for err != nil && whereAsksAgain(err) && pauseFor(ctx, whereReadAgain) {
			env, err = workflow.ComputeEnvelope(ctx, deps.Client, deps.StateDir, deps.ProjectID, g.rt, g.now, options...)
		}
		g.send(ctx, whereEvent{kind: "envelope", envelope: env, err: err})
	}()
	go func() {
		changes, _, _, standing, state := statusHQChanges(g.rt, deps.StateDir, g.now, read, false)
		g.send(ctx, whereEvent{kind: "changes", changes: changes, standing: standing, repairDue: state != nil && tierRepairDue(*state), repairFailed: tierRepairFailures(state, deps.StateDir), ownStage: whereOwnStage(state), repos: whereRepos(state), state: state})
	}()
	go func() {
		g.send(ctx, whereEvent{kind: "asks", asks: ops.OpenAsks(ctx, deps.Client, deps.ProjectID, deps.StateDir)})
	}()
}

// openAskNotices names the vault values the person was asked for and has not
// given, with how a no said in the chat closes one: a session may still hold
// the ask's answer and the tool's words of a zcp that could not close it.
func openAskNotices(asks []ops.VaultAsk) []string {
	if len(asks) == 0 {
		return nil
	}
	places := make([]string, 0, len(asks))
	for _, ask := range asks {
		places = append(places, vaultPlace(&ops.EnvRequestResult{Key: ask.Key, Scope: ask.Scope, ServiceHostname: ask.ServiceHostname}))
	}
	first := fmt.Sprintf("project=true key=%q", asks[0].Key)
	if asks[0].Scope == ops.EnvRequestScopeService {
		first = fmt.Sprintf("serviceHostname=%q key=%q", asks[0].ServiceHostname, asks[0].Key)
	}
	return []string{"Vault values that wait on the person: " + strings.Join(places, ", ") + ". One they said no to in the chat, now or earlier, you close yourself (zerops_env action=\"" + envActionWithdraw + "\" " + first + "), or its card keeps calling them; never tell them to decline it."}
}

// whereAsksAgain is whether a failed read of the project is made again: one
// Zerops did not answer is, a refusal is not, nor a limit reached, which the
// next read at once meets again.
func whereAsksAgain(err error) bool {
	var pe *platform.PlatformError
	return platform.IsTransient(err) && errors.As(err, &pe) && pe.Code != platform.ErrAPIRateLimited
}

func (g *whereGatherer) send(ctx context.Context, event whereEvent) {
	select {
	case g.events <- event:
		return
	default:
	}
	select {
	case g.events <- event:
	case <-ctx.Done():
	}
}

func (g *whereGatherer) atDeadline(ctx context.Context) {
	// Keep every receipt already delivered before the deadline.
	for len(g.events) > 0 {
		g.process(ctx, <-g.events)
	}
	if !g.havePreview && g.unread == "" {
		g.projectUnread(whereNoAnswer)
	}
}

// projectUnread goes on with what zcp's own records say of the project.
func (g *whereGatherer) projectUnread(reason string) {
	g.unread = reason
	g.env = workflow.RecordedEnvelope(g.deps.StateDir, g.deps.ProjectID, g.rt)
}

func (g *whereGatherer) render() string {
	facts := g.facts()
	var wait string
	if g.rt.MateEnabled {
		if hosts, err := awaitedServices(g.deps.StateDir); err != nil {
			wait = err.Error()
		} else if len(hosts) > 0 {
			wait = mainWaitWords(hosts)
			for i := range facts.Stages {
				facts.Stages[i].MainRun = ""
			}
		}
	}
	answer := workflow.RenderWhere(facts)
	if wait != "" {
		answer = strings.TrimRight(answer, "\n") + "\n" + wait + "\n"
	}
	if notices := slices.Concat(g.repairFailed, openAskNotices(g.openAsks), g.notices()); len(notices) > 0 {
		answer = strings.TrimRight(answer, "\n") + "\n" + strings.Join(notices, "\n")
	}
	if g.rt.MateEnabled {
		if kept := ops.KeptSaves(g.deps.StateDir, g.now, 1); kept != "" {
			answer = strings.TrimRight(answer, "\n") + "\n" + kept + "\n"
		}
	}
	if standing := withAsks(g.standing, askedWords(g.deps.StateDir, g.mate(), g.changes, facts, answer)); standing != "" {
		answer = strings.TrimRight(answer, "\n") + "\n\n" + standing + "\n"
	}
	return answer
}

func (g *whereGatherer) facts() workflow.WhereFacts {
	facts := whereFacts(g.env, g.services, g.branches, g.servers, g.work, g.changes, g.rt, g.aliases, g.now, g.refs, g.hqReads, g.mate)
	facts.OwnStage = g.ownStage
	facts.Repos = g.repos
	if facts.ProjectUnread = g.unread; g.unread != "" {
		// Which copy holds a change is not known without the services.
		for i := range facts.Changes {
			facts.Changes[i].Unread = "the project was not read"
			facts.Changes[i].Step = workflow.EditStep{Action: workflow.EditUnknown, Reason: facts.Changes[i].Unread}
		}
	}
	return facts
}

// whereRepos are the application's repositories whose main holds a commit,
// as the where's one read of the Mate's state names them; nil for an unread
// state or none.
func whereRepos(state *hq.MateState) []workflow.WhereRepo {
	if state == nil {
		return nil
	}
	repos, err := state.Repos()
	if err != nil {
		return nil
	}
	var held []workflow.WhereRepo
	for _, repo := range repos {
		if repo.MainHead != nil && *repo.MainHead != "" {
			held = append(held, workflow.WhereRepo{Name: repo.Name, Main: *repo.MainHead})
		}
	}
	return held
}

// whereOwnStage is the Stage the Mate's project is, as the where's one read of
// its state names it; nil for a Mate in a project of its own and an unread
// app part.
func whereOwnStage(state *hq.MateState) *workflow.WhereOwnStage {
	if state == nil {
		return nil
	}
	stage, err := state.OwnStage()
	if err != nil || stage == nil {
		return nil
	}
	return &workflow.WhereOwnStage{Name: stage.Name, Source: stage.Source, AfterMerge: stage.AfterMerge}
}

func (g *whereGatherer) process(ctx context.Context, event whereEvent) {
	switch event.kind {
	case "preview":
		g.havePreview, g.env, g.services = true, event.envelope, slices.Clone(event.services)
		g.startVersions(ctx)
		for _, service := range g.env.Services {
			if len(service.PairStageHostnames()) > 0 && !service.DevIsPool {
				g.startDev(ctx, service.Hostname, service.HQRepo)
			}
		}
	case "envelope":
		g.pending--
		if event.err != nil {
			g.projectUnread(whereReason(event.err.Error()))
			return
		}
		g.haveEnvelope, g.env = true, event.envelope
		g.startLeases(ctx)
	case "changes":
		g.pending--
		g.changes, g.standing, g.repairDue, g.repairFailed, g.ownStage, g.repos = event.changes, event.standing, event.repairDue, event.repairFailed, event.ownStage, event.repos
		g.mate = func() *hq.MateState { return event.state }
	case "asks":
		g.pending--
		g.openAsks = event.asks
	case "branch":
		g.pending--
		g.branches[event.host] = event
		if event.err == nil && g.rt.MateEnabled && event.repo != "" && event.value != "" && event.head != "" {
			if !event.lease {
				g.startBaseRead(ctx, event)
			}
			if event.value != hqBase {
				g.startEditReads(ctx, event)
			}
		}
	case "ref":
		g.pending--
		event.baseUnpushed = g.refs[event.host].baseUnpushed
		g.refs[event.host] = event
	case "base":
		g.pending--
		ref := g.refs[event.host]
		ref.baseUnpushed = event.baseUnpushed
		g.refs[event.host] = ref
	case "hq":
		g.pending--
		g.hqReads[event.host] = event
	case "stage-version":
		g.pending--
		if i := g.service(event.host); event.err == nil {
			running := *g.services[i].ActiveAppVersion
			running.Name = &event.value
			g.services[i].ActiveAppVersion = &running
		}
	case "servers":
		g.pending--
		g.servers[event.host] = event.read
	case "work":
		g.pending--
		g.work[event.host] = event.read
	}
}

func (g *whereGatherer) startLeases(ctx context.Context) {
	for _, lease := range g.env.LeaseList() {
		if ctx.Err() == nil && lease.State == ops.LeaseStateHeld && !lease.Unverified {
			g.startStatus(ctx, lease.Alias, lease.Pool)
			if g.rt.MateEnabled && lease.HQ != nil {
				g.startHead(ctx, lease.Alias, ops.LeaseWorkDir, lease.HQ.Repo, true)
			}
		} else if ctx.Err() == nil && lease.PoolDown != "" && g.rt.MateEnabled && lease.HQ != nil {
			// The checkout answers nothing, but HQ still knows its change.
			g.startChangeRead(ctx, lease.Alias, lease.HQ.Repo, lease.Branch)
		}
	}
}

// startVersions reads the version of each stage whose service names another,
// as Zerops does while a newer version builds or after one failed. One read of
// the project's processes serves them all.
func (g *whereGatherer) startVersions(ctx context.Context) {
	var unnamed []platform.ServiceStack
	for _, service := range g.env.Services {
		for _, host := range service.PairStageHostnames() {
			if i := g.service(host); i >= 0 && g.services[i].HasDeployedCode() && g.services[i].ActiveAppVersion.Name == nil {
				unnamed = append(unnamed, g.services[i])
			}
		}
	}
	if ctx.Err() != nil || len(unnamed) == 0 {
		return
	}
	g.pending += len(unnamed)
	go func() {
		processes, err := g.deps.Client.GetProjectProcessesDirect(ctx, g.deps.ProjectID)
		for _, svc := range unnamed {
			go func() {
				event := whereEvent{kind: "stage-version", host: svc.Name, err: err}
				if err == nil {
					var running ops.NamedVersion
					running, event.err = ops.NewVersionNames(g.deps.Client, g.deps.ProjectID, &svc, processes).Of(ctx, svc.ActiveAppVersion.ID)
					event.value = running.Name
				}
				g.send(ctx, event)
			}()
		}
	}()
}

// service is the index in g.services of the one named host, -1 for none.
func (g *whereGatherer) service(host string) int {
	return slices.IndexFunc(g.services, func(svc platform.ServiceStack) bool { return svc.Name == host })
}

func (g *whereGatherer) startDev(ctx context.Context, host, repo string) {
	if ctx.Err() != nil {
		return
	}
	g.startStatus(ctx, host, "")
	g.startHead(ctx, host, devCheckoutRoot(g.deps.StateDir, host), repo, false)
}

// devCheckoutRoot is the checkout a plain pair's dev service host works in.
func devCheckoutRoot(stateDir, host string) string {
	if root := supervisorRoot(stateDir, host); root != "" {
		return root
	}
	return ops.DevRepoRoot
}

// classicCopyRead reads a plain pair's dev-service checkout as where reads
// it, for words that would switch its branch (repoRoute.mayMove): its branch
// and work, then main's unpushed commits or its branch's remote ref, what of
// it origin's main lacks and HQ's open change on it, planned as where plans
// them (planWhereEdits) — over deps' SSH and git relay. Each read still
// unanswered at whereReadBound stays unread.
func classicCopyRead(ctx context.Context, deps ops.LeaseDeps, rt runtime.Info) copyReader {
	stateDir := deps.StateDir
	return func(host, repo string) workflow.WhereCopy {
		ctx, cancel := context.WithTimeout(ctx, whereReadBound)
		defer cancel()
		g := &whereGatherer{
			deps: deps, rt: rt, havePreview: true,
			events: make(chan whereEvent, 4), branches: map[string]whereEvent{},
			refs: map[string]whereEvent{}, hqReads: map[string]whereEvent{},
		}
		g.startHead(ctx, host, devCheckoutRoot(stateDir, host), repo, false)
		g.receive(ctx) // A read unanswered at the bound stays unread.
		got, read := g.branches[host]
		facts := workflow.WhereFacts{Copies: []workflow.WhereCopy{classicWhereCopy(host, "", repo != "", got, read)}}
		planWhereEdits(&facts, map[string]string{host: repo}, g.branches, g.refs, g.hqReads, g.mate)
		return facts.Copies[0]
	}
}

// startHead reads the actual root checkout, including its branch and commit.
func (g *whereGatherer) startHead(ctx context.Context, host, root, repo string, lease bool) {
	if g.deps.SSH == nil {
		g.branches[host] = whereEvent{err: fmt.Errorf("no SSH reader")}
		return
	}
	g.pending++
	go func() {
		var head, branch string
		var dirty bool
		var err error
		if g.rt.MateEnabled && repo != "" {
			head, branch, dirty, err = ops.ReadEditHead(ctx, g.deps.SSH, host, root)
		} else {
			var ok bool
			head, branch, dirty, ok, err = git.HeadStatus(ctx, git.SSHRunner{Executor: g.deps.SSH, Hostname: host}, root)
			if !ok && err == nil {
				err = errors.New("checkout did not answer")
			}
		}
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		g.send(ctx, whereEvent{kind: "branch", host: host, value: branch, head: head, repo: repo, root: root, dirty: dirty, lease: lease, err: err})
	}()
}

// readBaseUnpushed reads the checkout's local origin/main ref over SSH. A
// missing ref or object cannot establish that the base holds no unpushed work.
func readBaseUnpushed(ctx context.Context, ssh ops.SSHDeployer, workcopy whereEvent) *int {
	runner := git.SSHRunner{Executor: ssh, Hostname: workcopy.host}
	const readGit = "GIT_OPTIONAL_LOCKS=0 GIT_NO_LAZY_FETCH=1 git "
	baseRef := "refs/remotes/origin/" + hqBase
	script := readGit + "rev-parse --verify -q " + ops.ShellQuote(baseRef) + " >/dev/null && " +
		readGit + "rev-list --count --missing=print " + ops.ShellQuote(workcopy.head) + " --not " + ops.ShellQuote(baseRef)
	out, _, err := runner.Run(ctx, workcopy.root, script)
	if err != nil {
		return nil
	}
	count, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil || count < 0 {
		return nil
	}
	return &count
}

func (g *whereGatherer) startBaseRead(ctx context.Context, workcopy whereEvent) {
	if ctx.Err() != nil {
		return
	}
	g.pending++
	go func() {
		count := readBaseUnpushed(ctx, g.deps.SSH, workcopy)
		g.send(ctx, whereEvent{kind: "base", host: workcopy.host, baseUnpushed: count})
	}()
}

// startEditReads reads the branch's ref on origin and HQ's open change on
// it, in parallel under where's deadline.
func (g *whereGatherer) startEditReads(ctx context.Context, workcopy whereEvent) {
	if ctx.Err() != nil {
		return
	}
	g.pending++
	go func() {
		ref, err := ops.ReadBranchRef(ctx, g.deps.SSH, g.deps.GitRelay, workcopy.host, workcopy.root, workcopy.value, workcopy.head)
		g.send(ctx, whereEvent{kind: "ref", host: workcopy.host, ref: &ref, err: err})
	}()
	g.startChangeRead(ctx, workcopy.host, workcopy.repo, workcopy.value)
}

// startChangeRead reads HQ's open change on host's branch of repo.
func (g *whereGatherer) startChangeRead(ctx context.Context, host, repo, branch string) {
	g.pending++
	go func() {
		client, ok := openHQ(httpc.ByContext(), g.rt)
		if !ok {
			g.send(ctx, whereEvent{kind: "hq", host: host, err: errors.New("HQ was not read")})
			return
		}
		change, err := client.OpenChangeOnBranch(ctx, repo, branch)
		g.send(ctx, whereEvent{kind: "hq", host: host, change: change, err: err})
	}()
}

// startStatus reads host's supervisor and, for a lease of pool, its checkout.
func (g *whereGatherer) startStatus(ctx context.Context, host, pool string) {
	if ctx.Err() != nil {
		return
	}
	if g.deps.SSH == nil {
		g.servers[host] = ops.DevServerRead{ServersUnread: "no SSH reader"}
		g.work[host] = ops.DevServerRead{WorkUnread: "no SSH reader"}
		return
	}
	deps := g.deps
	g.pending++
	if pool != "" {
		g.pending++
	}
	go func() {
		if ctx.Err() != nil {
			return
		}
		serverRead, checkoutRead := ops.ReadDevServerStatus(ctx, deps.SSH, deps.Client, deps.ProjectID, host, supervisorRoot(deps.StateDir, host), pool)
		go g.waitRead(ctx, "servers", host, serverRead)
		if checkoutRead != nil {
			g.waitRead(ctx, "work", host, checkoutRead)
		}
	}()
}

func (g *whereGatherer) waitRead(ctx context.Context, kind, host string, receipt <-chan ops.DevServerRead) {
	select {
	case read := <-receipt:
		g.send(ctx, whereEvent{kind: kind, host: host, read: read})
	case <-ctx.Done():
	}
}

// whereMainRuns is, by stage host, the main runs the Mate's runs value holds
// as zcp last stored it (docs/spec-mate.md §2.8e): where draws their state
// and never sweeps them. A Mate's only; an unread file holds none.
func whereMainRuns(rt runtime.Info, statusPath string) map[string]mate.Run {
	if !rt.MateEnabled {
		return nil
	}
	status, err := mate.ReadStatus(statusPath)
	if err != nil || status.Runs == nil {
		return nil
	}
	runs := map[string]mate.Run{}
	for _, run := range *status.Runs {
		if run.Slot == mate.RunMain {
			runs[run.Host] = run
		}
	}
	return runs
}

// holdsPoolCopy is whether one of this conversation's leases (aliases) is a
// copy of pool.
func holdsPoolCopy(leases []workflow.LeaseSnapshot, pool string, aliases []string) bool {
	return slices.ContainsFunc(leases, func(lease workflow.LeaseSnapshot) bool {
		return lease.Pool == pool && slices.Contains(aliases, lease.Alias)
	})
}

// whereStandupSince is when the Mate's pooled stand-up that still runs
// started, as the status file at statusPath holds it (pooledStandupRunning),
// "" outside a Mate or while none runs.
func whereStandupSince(rt runtime.Info, statusPath string) string {
	status, err := mate.ReadStatus(statusPath)
	if !rt.MateEnabled || err != nil || !pooledStandupRunning(status.Standup) {
		return ""
	}
	return cmp.Or(status.Standup.CallStartedAt, status.Standup.StartedAt)
}

// stageVersionRead is the name of the version the stage host runs, from the
// project's services as startVersions named them: "" when it runs no deployed
// one, or why it is not known.
func stageVersionRead(services []platform.ServiceStack, host string) (version, unread string) {
	i := slices.IndexFunc(services, func(svc platform.ServiceStack) bool { return svc.Name == host })
	switch {
	case i < 0:
		return "", "stage service not read"
	case !services[i].HasDeployedCode():
		return "", ""
	case services[i].ActiveAppVersion.Name == nil:
		return "", "Zerops did not name its version"
	case *services[i].ActiveAppVersion.Name == "":
		return "an unnamed version", ""
	}
	return *services[i].ActiveAppVersion.Name, ""
}

func whereFacts(env workflow.StateEnvelope, services []platform.ServiceStack, branches map[string]whereEvent, servers, work map[string]ops.DevServerRead, changes []workflow.HQRepoChanges, rt runtime.Info, aliases []string, now time.Time, refs, hqReads map[string]whereEvent, state mateStateOf) workflow.WhereFacts {
	serverStates := make(map[string][]topology.DevServerState, len(servers))
	for host, read := range servers {
		serverStates[host] = read.Servers
	}
	// Match the part named by the ordinary status envelope. Fresh server
	// reads below still describe each server, but do not rename a paired part.
	withServers := env.WithParts(serverStates)
	env = env.WithParts(nil)
	if env.Leases != nil {
		for i := range *env.Leases {
			if (*env.Leases)[i].Part == "" {
				(*env.Leases)[i].Part = (*withServers.Leases)[i].Part
			}
		}
	}
	facts := workflow.WhereFacts{ReadAt: now, LeaseAliases: aliases, EditSteps: rt.MateEnabled, StandupSince: whereStandupSince(rt, mate.StatusFilePath()), Chief: rt.Chief}
	repos := map[string]string{}
	classicDevs := map[string]string{}
	unreadClassic := map[string]string{}
	mainRuns := whereMainRuns(rt, mate.StatusFilePath())
	for _, service := range env.Services {
		if len(service.WireStages) == 0 {
			continue
		}
		repos[service.Hostname] = service.HQRepo
		for _, stage := range service.WireStages {
			item := workflow.WhereStage{Hostname: stage.Hostname, Part: stage.Part}
			item.Version, item.Unread = stageVersionRead(services, stage.Hostname)
			if run, ok := mainRuns[stage.Hostname]; ok {
				item.MainRun, item.MainFailed, item.MainAddress = run.State, run.FailedCommit, run.Address
			}
			facts.Stages = append(facts.Stages, item)
		}
		if service.DevIsPool {
			if !holdsPoolCopy(env.LeaseList(), service.Hostname, aliases) {
				facts.Uncopied = append(facts.Uncopied, workflow.WherePool{Pool: service.Hostname, Part: service.WireStages[0].Part})
			}
			continue
		}
		if service.HQRepo != "" && (classicDevs[service.HQRepo] == "" || service.Hostname < classicDevs[service.HQRepo]) {
			classicDevs[service.HQRepo] = service.Hostname
		}
		got, read := branches[service.Hostname]
		workingCopy := classicWhereCopy(service.Hostname, service.WireStages[0].Part, service.HQRepo != "", got, read)
		if workingCopy.WorkUnread != "" && service.HQRepo != "" && (unreadClassic[service.HQRepo] == "" || service.Hostname < unreadClassic[service.HQRepo]) {
			unreadClassic[service.HQRepo] = service.Hostname
		}
		workingCopy.DevServers, workingCopy.ServersUnread = whereServers(servers, service.Hostname)
		facts.Copies = append(facts.Copies, workingCopy)
	}
	for _, lease := range env.LeaseList() {
		if lease.State == "unknown-holder" {
			continue
		}
		repo := ""
		if lease.HQ != nil {
			repo = lease.HQ.Repo
		}
		workingCopy := workflow.WhereCopy{
			Name: lease.Alias, Pool: lease.Pool, Path: editCheckoutPath(lease.Alias, ops.LeaseWorkDir),
			Part: lease.Part, Branch: lease.Branch, Task: lease.Task, Lease: true,
			State: lease.State, Unverified: lease.Unverified, PoolDown: lease.PoolDown, HasHQ: repo != "",
		}
		repos[lease.Alias] = repo
		if lease.State == ops.LeaseStateHeld && !lease.Unverified {
			if got, ok := work[lease.Alias]; ok {
				workingCopy.Unsaved, workingCopy.WorkUnread = got.Unsaved, whereReason(got.WorkUnread)
			} else {
				workingCopy.WorkUnread = whereNoAnswer
			}
			workingCopy.DevServers, workingCopy.ServersUnread = whereServers(servers, lease.Alias)
		} else {
			workingCopy.ServersUnread = "lease " + lease.State
			if lease.Unverified {
				workingCopy.WorkUnread, workingCopy.ServersUnread = "lease unverified", "lease unverified"
			}
			if lease.PoolDown != "" {
				workingCopy.ServersUnread = "its pool is " + lease.PoolDown
			}
		}
		facts.Copies = append(facts.Copies, workingCopy)
	}
	if rt.MateEnabled {
		planWhereEdits(&facts, repos, branches, refs, hqReads, state)
	}
	classicCopies := map[string]*workflow.WhereCopy{}
	for i := range facts.Copies {
		workcopy := &facts.Copies[i]
		repo := repos[workcopy.Name]
		if !workcopy.Lease && classicDevs[repo] == workcopy.Name {
			classicCopies[repo] = workcopy
		}
	}
	for _, repo := range changes {
		facts.Waiting = append(facts.Waiting, repo.Waiting...)
		for _, change := range repo.Changes {
			held := false
			for i := range facts.Copies {
				workingCopy := &facts.Copies[i]
				if repos[workingCopy.Name] == repo.Repo && workingCopy.Branch == change.Branch && change.Branch != "" {
					// In a Mate the copy's own read of its branch names its
					// change; one that did not answer leaves HQ's state to.
					if !rt.MateEnabled || repos[workingCopy.Name] == "" || (!workingCopy.HasHQ && change.Open) {
						workingCopy.Change, workingCopy.HasHQ = &change, true
					}
					held = true
				}
			}
			if !held && change.Open && change.Branch != "" {
				item, listed := uncopiedChange(change, repo.Repo, rt, state, &facts, classicCopies[repo.Repo])
				if !listed {
					continue
				}
				if host := unreadClassic[repo.Repo]; host != "" {
					item.Unread = "checkout " + host + " branch was not read"
					item.Step = workflow.EditStep{Action: workflow.EditUnknown, Reason: item.Unread}
				}
				facts.Changes = append(facts.Changes, item)
			}
		}
	}
	return facts
}

// uncopiedChange is the line of an open change no copy of repo stands on, and
// whether repo lists it: a change whose next step is a reason is listed once,
// in the repository that holds the repair where HQ names one.
func uncopiedChange(change workflow.HQChangeLine, repo string, rt runtime.Info, state mateStateOf, facts *workflow.WhereFacts, classic *workflow.WhereCopy) (workflow.WhereChange, bool) {
	item := workflow.WhereChange{HQChangeLine: change}
	if rt.MateEnabled && state != nil {
		item.Step = missingChangeReason(state(), repo, change, facts.Copies)
	}
	for _, workcopy := range facts.Copies {
		if workcopy.Change != nil && workcopy.Change.Number == change.Number && workcopy.Step != nil && workcopy.Step.OfChange() && (item.Step.Action != "" || workcopy.Step.ReportsReason()) {
			item.Labels = append(slices.Clone(workcopy.Change.Labels), change.Ages...)
			break
		}
	}
	switch {
	case item.Step.ReportsReason() && (item.Step.Repo == "" || !item.Step.Asks()):
		return item, !slices.ContainsFunc(facts.Changes, func(c workflow.WhereChange) bool { return c.Number == change.Number })
	case item.Step.ReportsReason() && item.Step.Repo != repo:
		return item, false
	}
	item.Step = workflow.MissingEditCopyStep(change.Branch, classic)
	return item, true
}

func missingChangeReason(state *hq.MateState, repo string, line workflow.HQChangeLine, copies []workflow.WhereCopy) workflow.EditStep {
	if state == nil {
		return workflow.EditStep{}
	}
	change, err := state.ChangeOn(repo, line.Branch)
	if err != nil || change == nil || change.Number != line.Number || change.Next == nil || change.Next.Why == "" {
		return workflow.EditStep{}
	}
	return observedChangeStep(*state, *change, repo, line.Branch, copies)
}

// classicWhereCopy is the dev half host of a plain pair, part, as the read of
// its checkout (got, read: whether one answered) found it.
func classicWhereCopy(host, part string, hasHQ bool, got whereEvent, read bool) workflow.WhereCopy {
	workingCopy := workflow.WhereCopy{Name: host, Part: part, Branch: "not read", HasHQ: hasHQ}
	switch {
	case !read:
		workingCopy.WorkUnread = whereNoAnswer
	case got.err != nil:
		workingCopy.Path = editCheckoutPath(host, got.root)
		workingCopy.WorkUnread = "checkout did not answer"
		if errors.Is(got.err, context.DeadlineExceeded) || errors.Is(got.err, context.Canceled) {
			workingCopy.WorkUnread = whereNoAnswer
		}
	default:
		workingCopy.Path = editCheckoutPath(host, got.root)
		workingCopy.Branch, workingCopy.Dirty = got.value, got.dirty
	}
	return workingCopy
}

// editCheckoutPath translates a remote checkout root to its service mount.
func editCheckoutPath(host, root string) string {
	if root != ops.DevRepoRoot && !strings.HasPrefix(root, ops.DevRepoRoot+"/") {
		return ""
	}
	rel := strings.TrimPrefix(strings.TrimPrefix(root, ops.DevRepoRoot), "/")
	return path.Join(ops.DevRepoRoot, host, rel)
}

// planWhereEdits keeps each copy's own reads separate; only HQ's answer to
// this call can establish the change or its absence.
func planWhereEdits(facts *workflow.WhereFacts, repos map[string]string, branches, refs, hqReads map[string]whereEvent, state mateStateOf) {
	inputs := make(map[string]workflow.EditCopy, len(facts.Copies))
	for i := range facts.Copies {
		workcopy := &facts.Copies[i]
		workcopy.Repo = repos[workcopy.Name]
		if !workcopy.HasHQ {
			continue
		}
		input := workflow.EditCopy{Name: workcopy.Name, Lease: workcopy.Lease}
		branch, read := branches[workcopy.Name]
		if workcopy.Branch == hqBase && read && branch.err == nil && branch.value == hqBase {
			workcopy.NothingToHandOver = true
			if branch.head == "" {
				step := workflow.EditStep{Action: workflow.EditUnknown, Copy: workcopy.Name, Reason: "checkout has no commit"}
				workcopy.Step = &step
				continue
			}
			workcopy.BaseUnpushed = refs[workcopy.Name].baseUnpushed
			continue
		}
		switch {
		case workcopy.PoolDown != "":
			input.Unread = workcopy.PoolDownWords()
		case workcopy.Unverified:
			input.Unread = "lease was not verified"
		case workcopy.Lease && workcopy.State != ops.LeaseStateHeld:
			input.Unread = "lease checkout was not read"
		case !read || branch.err != nil:
			input.Unread = "checkout head and branch were not read"
		case branch.value == "":
			input.Unread = "checkout is not on a branch"
		case branch.head == "":
			input.Unread = "checkout has no commit"
		case workcopy.Lease && branch.value != workcopy.Branch:
			input.Unread = "checkout branch differs from the lease"
			input.Leased, input.Elsewhere = workcopy.Branch, branch.value
		case workcopy.WorkUnread != "":
			input.Unread = "working copy was not read"
		default:
			input.Dirty = branch.dirty
			ref := refs[workcopy.Name]
			if ref.ref != nil && ref.err == nil {
				input.Ref = ref.ref
			} else {
				input.Unread = "branch remote ref or checkout history was not read"
			}
			workcopy.BaseUnpushed = ref.baseUnpushed
		}
		workcopy.BranchRef = input.Ref
		inputs[workcopy.Name] = input
	}
	for i := range facts.Copies {
		workcopy := &facts.Copies[i]
		input, planned := inputs[workcopy.Name]
		if !planned {
			continue
		}
		answer, answered := hqReads[workcopy.Name]
		fresh := answered && answer.err == nil
		moved := fresh && answer.change == nil && openOn(state, repos[workcopy.Name], branches[workcopy.Name].value)
		if moved {
			fresh = false // The state holds it open; the two reads have no order, so whether it ended or just opened is not known.
		}
		var change *workflow.EditChange
		if fresh && answer.change != nil {
			current := answer.change
			change = editChange(current, repos[workcopy.Name], state)
			workcopy.Change = &workflow.HQChangeLine{Number: current.Number, Branch: current.Branch, Labels: changeLabels(*current), Open: true}
			if repos := current.RepoNames(); len(repos) > 1 {
				workcopy.Change.Repos = repos
			}
		} else if !fresh {
			workcopy.HasHQ = false // Without this call's answer, absence is unknown.
		}
		settled := false
		if fresh && change == nil && input.Unread == "" && !input.Dirty {
			at := branches[workcopy.Name]
			var landed *workflow.HQChangeLine
			if landed, settled = settledCopy(state, repos[workcopy.Name], at); landed != nil {
				workcopy.Change, workcopy.Settled = landed, true
				workcopy.Step = &workflow.EditStep{Action: workflow.EditHandedOver, Copy: workcopy.Name, Branch: at.value, Repo: repos[workcopy.Name], Head: at.head, Number: landed.Number}
				continue
			}
		}
		group := []workflow.EditCopy{input}
		if workcopy.Lease {
			for _, other := range facts.Copies {
				if !other.Lease || other.Name == workcopy.Name || repos[other.Name] != repos[workcopy.Name] || other.Branch != workcopy.Branch {
					continue
				}
				otherInput, exists := inputs[other.Name]
				if !exists {
					otherInput = workflow.EditCopy{Name: other.Name, Unread: "checkout was not read"}
				}
				group = append(group, otherInput)
			}
		}
		step := workflow.PlanEdit(group, change, fresh)
		if moved && step.Reason == workflow.HQUnread {
			step.Reason = "the change moved while this was read, read it again"
		}
		workcopy.Step = &step
		workcopy.Settled = settled || step.Action == workflow.EditHandedOver && change != nil && change.Standing.Draft == nil && change.AcceptedHead == change.Head
	}
}

// openOn reports whether the Mate's state holds an open change on the branch.
func openOn(mate mateStateOf, repo, branch string) bool {
	if mate == nil || branch == "" {
		return false
	}
	state := mate()
	if state == nil {
		return false
	}
	change, err := state.ChangeOn(repo, branch)
	return err == nil && change != nil && change.State == hq.ChangeOpen
}

// settledCopy reports whether HQ merged or closed a copy's branch at the head
// the copy stands on, and the change that put it on main; nil for none. Newer
// commits in the copy are not settled.
func settledCopy(mate mateStateOf, repo string, at whereEvent) (*workflow.HQChangeLine, bool) {
	if mate == nil {
		return nil, false
	}
	state := mate()
	if state == nil {
		return nil, false
	}
	app, err := state.App()
	if err != nil || app == nil {
		return nil, false
	}
	answer, err := settledAnswer(state, repo, at.value)
	if err != nil {
		return nil, false
	}
	if head, ok := answer.SettledHead(); !ok || head != at.head {
		return nil, false
	}
	if landed := landedOn(state, *app, repo, at.value); landed != nil {
		return landed, true
	}
	changes, err := state.Changes(repo)
	if err != nil {
		return nil, true
	}
	// HQ names no branch on a settled change, so the head finds it.
	var newest *hq.MateChange
	for i, change := range changes {
		if ended := settledHeadIn(change, repo); change.OnMain() && ended != nil && *ended == at.head && (newest == nil || change.Number > newest.Number) {
			newest = &changes[i]
		}
	}
	if newest == nil {
		return nil, true
	}
	return landedLine(*newest, at.value), true
}

func whereServers(reads map[string]ops.DevServerRead, host string) ([]topology.DevServerState, string) {
	read, ok := reads[host]
	if !ok {
		return nil, whereNoAnswer
	}
	return read.Servers, whereReason(string(read.ServersUnread))
}

func whereReason(reason string) string {
	first, _, _ := strings.Cut(reason, "\n")
	return first
}
