package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/httpc"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// developDevPoolAtomID is the dev-pool loop as a project without a Mate reads
// it: lease a container, work in it, push, sync, release.
const developDevPoolAtomID = "develop-dev-pool"

// editBriefing derives the same copy and change facts as where, but renders
// every selected copy and the edit atoms rather than the turn's short line.
func editBriefing(ctx context.Context, client platform.Client, projectID, stateDir string, rt runtime.Info, ssh ops.SSHDeployer, envelope workflow.StateEnvelope, scope []string, corpus []workflow.KnowledgeAtom) ([]string, workflow.Plan, error) {
	edit, err := readEditBriefing(ctx, client, projectID, stateDir, rt, ssh, envelope, scope, corpus, mateStateAsked(rt))
	if err != nil {
		return nil, workflow.Plan{}, err
	}
	return composeEditGuidance(envelope, corpus, edit.matches, edit.lines), edit.plan, nil
}

type editBriefingContent struct {
	matches []workflow.MatchedRender
	lines   []string
	plan    workflow.Plan
	// copies are the working copies the lines are about.
	copies []workflow.WhereCopy
}

func readEditBriefing(ctx context.Context, client platform.Client, projectID, stateDir string, rt runtime.Info, ssh ops.SSHDeployer, envelope workflow.StateEnvelope, scope []string, corpus []workflow.KnowledgeAtom, mate mateStateOf) (editBriefingContent, error) {
	deps := ops.LeaseDeps{Client: client, ProjectID: projectID, StateDir: stateDir, SSH: ssh,
		Swarm: ops.NewSwarmFactory(httpc.Within(leaseStatusTimeout)), Host: envelopeLeaseHost(rt)}
	g := newWhereGatherer(deps, rt, nil, time.Now())
	var facts workflow.WhereFacts
	read := false
	if g != nil {
		g.mate = mate
		err := g.gatherEdit(ctx, envelope)
		if err == nil {
			facts = g.facts()
			read = g.haveEnvelope
			for i := range facts.Copies {
				if facts.Copies[i].WorkUnread == whereNoAnswer {
					facts.Copies[i].WorkUnread = "no answer"
				}
				if facts.Copies[i].ServersUnread == whereNoAnswer {
					facts.Copies[i].ServersUnread = "no answer"
				}
			}
		}
	}
	facts, missing := selectEditCopies(facts, envelope, scope)
	if !read {
		missing = nil
	}
	matches, err := editAtoms(envelope, scope, corpus)
	if err != nil {
		return editBriefingContent{}, err
	}
	var lines []string
	if !read {
		lines = append(lines, "Working copies were not fully read; their next step is unknown.")
	}
	if copies := workflow.RenderEditCopies(facts); copies != "" {
		lines = append(lines, copies)
	}
	for _, pool := range missing {
		lines = append(lines, fmt.Sprintf("%s: step: acquire a lease of this pool for the branch.", pool))
	}
	return editBriefingContent{matches: matches, lines: lines, plan: editNext(facts.Copies, missing), copies: facts.Copies}, nil
}

// Reserve the fixed copy lines before the shared composer demotes atom bodies.
func composeEditGuidance(envelope workflow.StateEnvelope, corpus []workflow.KnowledgeAtom, matches []workflow.MatchedRender, lines []string) []string {
	budget := workflow.GuidanceBudget(envelope)
	for _, line := range lines {
		budget -= len(line) + 2*(strings.Count(line, "\n")+1)
	}
	matches = workflow.ComposeUnderBudget(matches, corpus, max(budget, 0))
	return append(workflow.BodiesOf(matches), lines...)
}

// editAtoms is the guidance of an edit of the services scope names.
func editAtoms(envelope workflow.StateEnvelope, scope []string, corpus []workflow.KnowledgeAtom) ([]workflow.MatchedRender, error) {
	envelope.Phase, envelope.WorkSession = workflow.PhaseDevelopEdit, nil
	envelope.Services = editAtomServices(envelope, scope)
	matches, err := workflow.Synthesize(envelope, corpus)
	if err != nil {
		return nil, fmt.Errorf("synthesize edit guidance: %w", err)
	}
	return matches, nil
}

// editAtomServices binds service-specific edit atoms to the targets named by
// this call, translating lease aliases to their owning pools.
func editAtomServices(env workflow.StateEnvelope, scope []string) []workflow.ServiceSnapshot {
	targets := make(map[string]bool, len(scope))
	for _, name := range scope {
		targets[name] = true
	}
	for _, lease := range env.LeaseList() {
		if targets[lease.Alias] {
			targets[lease.Pool] = true
		}
	}
	services := make([]workflow.ServiceSnapshot, 0, len(env.Services))
	for _, service := range env.Services {
		if targets[service.Hostname] {
			services = append(services, service)
		}
	}
	return services
}

// selectEditCopies does not guess a caller's lease: a named pool includes
// every held lease, while a named lease or classic dev half selects itself.
func selectEditCopies(facts workflow.WhereFacts, env workflow.StateEnvelope, scope []string) (workflow.WhereFacts, []string) {
	wanted := make(map[string]bool, len(scope))
	for _, name := range scope {
		wanted[name] = true
	}
	pools := map[string]bool{}
	for _, service := range env.Services {
		if wanted[service.Hostname] && service.DevIsPool {
			pools[service.Hostname] = true
		}
	}
	selected := facts
	selected.Copies = nil
	selected.Stages, selected.Changes = nil, nil
	seen := map[string]bool{}
	for _, copy := range facts.Copies {
		if copy.Lease && copy.State != ops.LeaseStateHeld {
			continue
		}
		if !wanted[copy.Name] && (!copy.Lease || !pools[copy.Pool]) {
			continue
		}
		if copy.Step == nil && copy.Branch != hqBase {
			copy.Step = &workflow.EditStep{Action: workflow.EditUnknown, Reason: "checkout or HQ was not read"}
		}
		selected.Copies = append(selected.Copies, copy)
		seen[copy.Pool] = true
	}
	missing := make([]string, 0, len(pools))
	for pool := range pools {
		if !seen[pool] {
			missing = append(missing, pool)
		}
	}
	slices.Sort(missing)
	return selected, missing
}

func editNext(copies []workflow.WhereCopy, missing []string) workflow.Plan {
	if len(copies) == 0 && len(missing) > 0 {
		return workflow.Plan{Primary: workflow.LeaseAcquireAction(missing)}
	}
	var steps []string
	for _, copy := range copies {
		step := "work on a branch"
		if copy.Step != nil {
			step = copy.Step.CopyWords()
		}
		steps = append(steps, copy.Name+": "+step)
	}
	for _, pool := range missing {
		steps = append(steps, pool+": acquire a lease")
	}
	if len(steps) == 0 {
		steps = append(steps, "unknown: working copies were not read")
	}
	return workflow.Plan{Primary: workflow.NextAction{Label: strings.Join(steps, "; ")}}
}

func renderEditBriefing(ctx context.Context, engine *workflow.Engine, client platform.Client, projectID string, rt runtime.Info, ssh ops.SSHDeployer, envelope workflow.StateEnvelope, scope []string) *mcp.CallToolResult {
	corpus, err := workflow.LoadAtomCorpus()
	if err != nil {
		return convertError(wrapStageErr("Load knowledge atoms", err), WithRecoveryStatus())
	}
	guidance, plan, err := editBriefing(ctx, client, projectID, engine.StateDir(), rt, ssh, envelope, scope, corpus)
	if err != nil {
		return convertError(wrapStageErr("Edit briefing", err), WithRecoveryStatus())
	}
	return briefingResult(workflow.Response{Envelope: envelope, Guidance: guidance, Plan: &plan})
}

func statusEditBriefing(ctx context.Context, client platform.Client, projectID, stateDir string, rt runtime.Info, ssh ops.SSHDeployer, envelope workflow.StateEnvelope, corpus []workflow.KnowledgeAtom, state *hq.MateState) (editBriefingContent, bool, error) {
	if !rt.MateEnabled {
		return editBriefingContent{}, false, nil
	}
	if _, linked := openHQ(httpc.ByContext(), rt); !linked {
		return editBriefingContent{}, false, nil
	}
	var scope []string
	for _, service := range envelope.Services {
		if developEditScope([]string{service.Hostname}, envelope) {
			scope = append(scope, service.Hostname)
		}
	}
	if len(scope) == 0 {
		return editBriefingContent{}, false, nil
	}
	edit, err := readEditBriefing(ctx, client, projectID, stateDir, rt, ssh, envelope, scope, corpus, func() *hq.MateState { return state })
	return edit, true, err
}

// devPoolStart is what a develop start makes of the project's Swarm pools
// (docs/spec-workflows.md §8 DP-29): the pools it answers with the dev-pool
// loop, or a refusal of a scope naming pools beside hosts develop cannot take
// together with them. Zero when the start takes its usual path.
type devPoolStart struct {
	pools   []string
	refusal *platform.PlatformError
}

// classifyDevPoolStart reads a develop start's scope against the project's
// live services. A pool counts unless a pair is keyed by it — that one keeps
// its scope stands for its pair's stage (devPoolScope). A scope naming only pools gets their loop
// whatever else the project holds; with no scope, a project whose only
// runtimes are pools and that zcp holds no record of gets the loop of every
// pool. Pools named beside other hosts are refused naming the lease once zcp
// holds records (before that, a runtime still to adopt answers
// ADOPT_REQUIRED); in a project of pools only, a scope naming any other host
// is refused naming the pools. services nil — the list could not be read —
// leaves the start as it was.
func classifyDevPoolStart(scope []string, services []platform.ServiceStack, self string, metas []*workflow.ServiceMeta) devPoolStart {
	keyed := developRuntimes(metas).devPools
	var pools []string
	appRuntime := false
	for i := range services {
		svc := &services[i]
		if svc.IsSystem() || (self != "" && svc.Name == self) {
			continue
		}
		switch topology.RuntimeClassFor(svc.ServiceStackTypeInfo.ServiceStackTypeVersionName) {
		case topology.RuntimePool:
			if keyed[svc.Name] == nil {
				pools = append(pools, svc.Name)
			}
		case topology.RuntimeManaged, topology.RuntimeSandbox:
		case topology.RuntimeDynamic, topology.RuntimeStatic, topology.RuntimeImplicitWeb, topology.RuntimeUnknown:
			appRuntime = true
		}
	}
	if len(pools) == 0 {
		return devPoolStart{}
	}
	slices.Sort(pools)
	poolsOnly := len(metas) == 0 && !appRuntime

	var named, others []string
	for _, h := range scope {
		switch {
		case h == "" || slices.Contains(named, h) || slices.Contains(others, h):
		case slices.Contains(pools, h):
			named = append(named, h)
		default:
			others = append(others, h)
		}
	}
	slices.Sort(named)
	switch {
	case len(named) > 0 && len(others) == 0:
		return devPoolStart{pools: named}
	case len(named) == 0 && len(others) == 0 && poolsOnly:
		return devPoolStart{pools: pools}
	case len(others) > 0 && poolsOnly:
		return devPoolStart{refusal: platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("scope names %v, no service develop works on: this project's only runtimes are the Swarm pools %v, and develop deploys and verifies no pool", others, pools),
			fmt.Sprintf("Work on a part's dev pool in a container leased on the work's branch: %s. Start develop with scope=%s — or no scope — for the dev-pool loop.",
				devPoolLeaseCall(pools), workflow.ListArg(pools)))}
	case len(named) > 0 && len(metas) > 0:
		return devPoolStart{refusal: platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("scope names %s, %s: develop deploys and verifies no pool — a part's dev pool is worked on in a container leased on the work's branch", strings.Join(named, ", "), poolNoun(len(named))),
			fmt.Sprintf("Work in a lease — %s — and scope only the runtime services: scope=%s.", devPoolLeaseCall(named), workflow.ListArg(others)))}
	}
	return devPoolStart{}
}

// devPoolSelf is zcp's own service hostname inside a container — never a
// runtime of the project's — and "" elsewhere.
func devPoolSelf(rt runtime.Info) string {
	if rt.InContainer {
		return rt.ServiceName
	}
	return ""
}

// poolNoun names one Swarm pool or several.
func poolNoun(n int) string {
	if n == 1 {
		return "a Swarm pool"
	}
	return "Swarm pools"
}

// devPoolLeaseCall is the acquire of a container of each of pools, written
// as the call is made.
func devPoolLeaseCall(pools []string) string {
	if len(pools) == 1 {
		return fmt.Sprintf(`zerops_lease action="acquire" pool=%q repo="<https clone url>" branch="<branch>"`, pools[0])
	}
	return fmt.Sprintf(`zerops_lease action="acquire" pools=%s repo="<https clone url>" branch="<branch>"`, workflow.ListArg(pools))
}

// renderDevPoolBriefing answers a develop start devPoolStart sends to its pools
// (docs/spec-workflows.md §8 DP-29): no work session, the envelope as status
// reads it, how a pool is worked on, and the acquire as the next step.
func renderDevPoolBriefing(ctx context.Context, engine *workflow.Engine, client platform.Client, projectID string, rt runtime.Info, pools []string) *mcp.CallToolResult {
	read := mateStatusRead(rt, false)
	envelope, err := workflow.ComputeEnvelope(ctx, client, engine.StateDir(), projectID, rt, time.Now(),
		leaseEnvelopeOptions(client, projectID, engine.StateDir(), rt, leaseStatusTimeout, workflow.WithLeaseHQ(read))...)
	if err != nil {
		return convertError(wrapStageErr("Compute envelope", err), WithRecoveryStatus())
	}
	attachBriefingOrigins(ctx, envelope.Services, engine.StateDir(), rt, read)
	corpus, err := workflow.LoadAtomCorpus()
	if err != nil {
		return convertError(wrapStageErr("Load knowledge atoms", err), WithRecoveryStatus())
	}
	guidance, err := devPoolBriefingGuidance(envelope, pools, corpus)
	if err != nil {
		return convertError(wrapStageErr("Dev pool briefing", err), WithRecoveryStatus())
	}
	plan := workflow.Plan{Primary: workflow.LeaseAcquireAction(pools)}
	return briefingResult(workflow.Response{Envelope: envelope, Guidance: guidance, Plan: &plan})
}

// devPoolBriefingGuidance is a pool's loop, whole outside a Mate; in one it is
// the edit guidance every other answer of the Mate gives.
func devPoolBriefingGuidance(envelope workflow.StateEnvelope, pools []string, corpus []workflow.KnowledgeAtom) ([]string, error) {
	lead := devPoolBriefingLead(pools)
	if !envelope.Mate {
		return []string{lead, atomBody(corpus, developDevPoolAtomID)}, nil
	}
	matches, err := editAtoms(envelope, pools, corpus)
	if err != nil {
		return nil, err
	}
	return append([]string{lead}, workflow.BodiesOf(matches)...), nil
}

// devPoolBriefingLead says why no session opened, and which pool is no dev
// pool at all.
func devPoolBriefingLead(pools []string) string {
	return fmt.Sprintf("### No develop session — %s: work in a lease\n\n"+
		"No develop session was opened: develop deploys and verifies runtime services, and nothing deploys or verifies a pool itself. "+
		"A part's dev pool is worked on in a container leased on the work's branch — acquire it (Next below), then work in it. "+
		"A pool an app calls with `${<pool>_API_TOKEN}` is that app's infrastructure, not a dev pool: leave it to the app, as a lease takes one of its containers.\n", strings.Join(pools, ", "))
}
