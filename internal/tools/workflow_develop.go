package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/httpc"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// blockedManualHosts returns the in-scope hostnames whose meta has
// CloseDeployMode ∈ {manual, unset, ""} — services that auto-close cannot
// fire on (deploy-decomp P6 §3.4 Scenario D). Empty result when every
// service has an auto-close-eligible mode (auto / git-push) or when meta
// lookup fails (legacy adopted-without-meta keeps the old auto-delete
// behavior). Hosts are returned in scope order to keep the agent's
// remediation message stable.
func blockedManualHosts(stateDir string, scope []string) []string {
	if stateDir == "" || len(scope) == 0 {
		return nil
	}
	metas, err := workflow.ListServiceMetas(stateDir)
	if err != nil {
		return nil
	}
	idx := workflow.ManagedRuntimeIndex(metas)
	var blocked []string
	for _, h := range scope {
		m := idx[h]
		if m == nil {
			continue
		}
		if m.CloseDeployMode != topology.CloseModeAuto {
			blocked = append(blocked, h)
		}
	}
	return blocked
}

// handleDevelopBriefing returns the develop briefing and creates/resumes a
// per-PID WorkSession that records deploy/verify lifecycle for the task.
//
// The WorkSession survives context compaction via the system-prompt
// "Lifecycle Status" block, so the LLM never forgets what was deployed and
// what still needs verification — even across summarization boundaries.
//
// Scope is the explicit set of runtime hostnames this task works on —
// committed at start, stable through the task. Auto-close fires when every
// hostname in scope has a succeeded deploy and a passed verify. Services
// newly bootstrapped mid-task do NOT auto-join scope; the agent closes +
// restarts develop with the expanded scope, or treats them as out-of-band.
//
// New intent on an already-open session auto-closes the prior session —
// 1 task = 1 intent = 1 session. Same intent is idempotent (returns the
// current briefing without mutating state).
//
// Guidance is synthesized via the Layer 2 atom pipeline (ComputeEnvelope →
// Synthesize → BuildPlan → RenderStatus): runtime, strategy, mode and
// environment axes of the envelope drive which atoms match.
func handleDevelopBriefing(ctx context.Context, engine *workflow.Engine, client platform.Client, projectID string, input WorkflowInput, rt runtime.Info, sshDeployer ops.SSHDeployer) (*mcp.CallToolResult, any, error) {
	input.Intent = strings.TrimSpace(input.Intent)
	if input.Intent == "" {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			"Develop start requires a non-empty intent.",
			"Pass intent with one sentence saying what this task will change or verify."), WithRecoveryStatus()), nil, nil
	}
	if envelope, edit := editScopeEnvelope(ctx, client, engine.StateDir(), projectID, rt, input.Scope); edit {
		return renderEditBriefing(ctx, engine, client, projectID, rt, sshDeployer, envelope, input.Scope), nil, nil
	}
	if rt.MateEnabled {
		if result := activeWorkflowStartError(engine, workflowDevelop); result != nil {
			return result, nil, nil
		}
	}
	metas, err := workflow.ListServiceMetas(engine.StateDir())
	if err != nil {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("Failed to read service metas: %v", err),
			"Run bootstrap first to create services"), WithRecoveryStatus()), nil, nil
	}

	// Prune stale metas against live services — keeps envelope coherent if
	// someone deleted a service in the Zerops UI while ZCP state lingered.
	// liveHostnames is also passed to validateDevelopScope below to catch
	// the half-pair case (PruneServiceMetas keeps a pair meta as long as
	// either half is alive, so the disk-side Stages can outlive the
	// stage service itself; auto-expanding scope to a dead hostname would
	// permanently block auto-close).
	var liveHostnames map[string]bool
	var liveServices []platform.ServiceStack
	if client != nil {
		services, listErr := ops.ListProjectServicesDirect(ctx, client, projectID)
		if listErr == nil {
			liveServices = services
			liveHostnames = make(map[string]bool, len(services))
			for _, svc := range services {
				liveHostnames[svc.Name] = true
			}
			workflow.PruneServiceMetas(engine.StateDir(), liveHostnames)

			metas, err = workflow.ListServiceMetas(engine.StateDir())
			if err != nil {
				return convertError(platform.NewPlatformError(
					platform.ErrInvalidParameter,
					fmt.Sprintf("Failed to read service metas after pruning: %v", err),
					""), WithRecoveryStatus()), nil, nil
			}
		}
	}

	// A scope naming only Swarm pools, or a project whose only runtimes are
	// pools, is answered with the dev-pool loop and opens no session; pools
	// beside other hosts are refused naming the lease (docs/spec-workflows.md
	// §8 DP-29). Before the no-record check: a project of pools has nothing
	// to adopt.
	poolStart := classifyDevPoolStart(input.Scope, liveServices, devPoolSelf(rt), metas)
	if refusal := poolStart.refusal; refusal != nil {
		return convertError(refusal, WithRecoveryStatus()), nil, nil
	}
	if len(poolStart.pools) > 0 {
		return renderDevPoolBriefing(ctx, engine, client, projectID, rt, poolStart.pools), nil, nil
	}

	if len(metas) == 0 {
		// H2 defense-in-depth: structured Recovery points at the exact
		// next call. The router (build_plan.go:382-388) already telegraphs
		// bootstrap+route=adopt for unmanaged-runtimes scenarios; this
		// rejection only fires when the agent ignored the router and
		// jumped to develop directly. Code is ErrAdoptRequired (the
		// semantic-specific narrow form of PrerequisiteMissing) so the
		// Recovery shape is self-evident from the wire code. Pinned by
		// TestErrAdoptRequiredCarriesAdoptRecovery.
		return convertError(platform.NewPlatformError(
			platform.ErrAdoptRequired,
			"No bootstrapped services found",
			"Run bootstrap first: action=\"start\" workflow=\"bootstrap\" (route=\"adopt\" if services already live)"),
			WithRecovery(&RecoveryHint{
				Tool:   "zerops_workflow",
				Action: "start",
				Args:   map[string]string{"workflow": "bootstrap", "route": "adopt"},
			})), nil, nil
	}

	runtimes := developRuntimes(metas)
	runtimeMetas, hasLocalOnly := runtimes.metas, runtimes.hasLocalOnly
	// Before any other answer about the runtimes: a scope naming the pool a
	// pair is keyed by stands for that pair's stage, said in one line above
	// the briefing; a pool that keys no stage is refused by name.
	poolScope, refusal := devPoolScope(input.Scope, runtimes.devPools, rt.MateEnabled)
	if refusal != nil {
		return convertError(refusal, WithRecoveryStatus()), nil, nil
	}
	input.Scope = poolScope.scope
	if len(runtimeMetas) == 0 {
		if hasLocalOnly {
			// Local-only project: services may exist on Zerops but none is
			// linked as the local stage. The recovery is adopt-local
			// (subaction transitions local-only → local-stage by linking
			// one runtime), NOT bootstrap+adopt (which is for unmanaged
			// services or new projects).
			return convertError(platform.NewPlatformError(
				platform.ErrPrerequisiteMissing,
				"Project is adopted as local-only — link a Zerops runtime as the local stage before develop",
				"Run: zerops_workflow action=\"adopt-local\" targetService=\"<runtime-hostname>\". Pick the runtime you want this local checkout to deploy to."),
				WithRecovery(&RecoveryHint{
					Tool:   "zerops_workflow",
					Action: "adopt-local",
				})), nil, nil
		}
		return convertError(platform.NewPlatformError(
			platform.ErrPrerequisiteMissing,
			"No deployable runtime services found",
			"Run bootstrap first: action=\"start\" workflow=\"bootstrap\""), WithRecoveryStatus()), nil, nil
	}

	// Close-mode is NOT a gate: first deploy always uses the default
	// self-deploy mechanism regardless of meta.CloseDeployMode. The close-mode
	// decision surfaces post-first-deploy via the develop-strategy-review
	// atom (phases=develop-active, deployStates=[deployed],
	// closeDeployModes=[unset]).
	existing, _ := workflow.CurrentWorkSession(engine.StateDir())
	// IsOpen, not a raw ClosedAt read: a DERIVED auto-complete session keeps
	// ClosedAt=="" on disk, so a raw read would re-enter the same-intent branch
	// and return the closed briefing forever (stuck on close+start-next). An
	// auto-completed session is NOT open — it falls straight through to a fresh
	// start below.
	if workflow.IsOpen(engine.StateDir(), existing) {
		// Same intent — idempotent restart, return briefing without mutating
		// session state. Scope on this call is treated as confirmation, not
		// a mutation; a scope change requires an explicit close first.
		if existing.Intent != "" && existing.Intent == input.Intent {
			return renderDevelopBriefing(ctx, engine, client, projectID, rt, sshDeployer), nil, nil
		}
		// Different intent — manual/unset close-mode session blocks the
		// implicit auto-delete (deploy-decomp P6 §3.4 Scenario D + §6 step 5).
		// Auto-close cannot fire on such sessions, so silently discarding
		// would erase the user's in-flight work without a clear close.
		// Require an explicit close OR force=true to discard.
		if blocked := blockedManualHosts(engine.StateDir(), existing.Services); len(blocked) > 0 && !input.Force.Bool() {
			return jsonResult(map[string]any{
				"status":   "manualSessionActive",
				"intent":   existing.Intent,
				"services": existing.Services,
				"blocked":  blocked,
				"reason":   fmt.Sprintf("Active develop session has services with manual/unset close-mode: %s. Auto-close cannot fire on these.", strings.Join(blocked, ", ")),
				"options": []string{
					"Close the active session explicitly: zerops_workflow action=\"close\"",
					"Discard the active session and start fresh: re-call this start with force=true",
				},
			}), nil, nil
		}
	}
	// Replace any stale session before opening the next: an OPEN session we were
	// cleared to discard (different intent, auto-eligible or force=true), OR a
	// DERIVED auto-complete session (done — IsOpen was false above). Delete +
	// unregister so the fresh RegisterSession below leaves no duplicate registry
	// entry. "1 task = 1 session" invariant; data loss is limited to in-session
	// attempt history — git + platform hold the durable record.
	if existing != nil {
		_ = workflow.DeleteWorkSession(engine.StateDir(), os.Getpid())
		_ = workflow.UnregisterSession(engine.StateDir(), workflow.WorkSessionID(os.Getpid()))
	}

	// Scope is a required explicit input at start. No derivation from metas,
	// no "latest bootstrap targets", no fallback. Agent names the services
	// this task works on — the invariant CLAUDE.md promises: "auto-closes
	// once the services you're working on are deployed and verified."
	scope, err := validateDevelopScope(input.Scope, runtimeMetas, liveHostnames)
	if err != nil {
		if errors.Is(err, errStandardPairStageMissing) {
			// Disk meta points at a stage hostname that's no longer in the
			// live service list. Same H2-class fix as the no-bootstrapped
			// site above — code is ErrAdoptRequired so Recovery shape is
			// self-evident, and Recovery itself is specific (re-bootstrap
			// with route=adopt repairs the pair meta). The prose hint
			// retains the alternative path (delete dev meta + re-bootstrap
			// with mode=dev/simple) for the case where the stage half was
			// intentionally removed.
			return convertError(platform.NewPlatformError(
				platform.ErrAdoptRequired,
				err.Error(),
				"Re-bootstrap to refresh the pair meta: zerops_workflow action=\"start\" workflow=\"bootstrap\" route=\"adopt\". If the stage half was intentionally removed, delete the dev meta and re-bootstrap with mode=dev or mode=simple."),
				WithRecovery(&RecoveryHint{
					Tool:   "zerops_workflow",
					Action: "start",
					Args:   map[string]string{"workflow": "bootstrap", "route": "adopt"},
				})), nil, nil
		}
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			err.Error(),
			"Pass scope=[\"hostname1\",\"hostname2\"] listing the runtime services this task works on. Copy hostnames from the bootstrap close transition message, or call zerops_discover to list what's available."), WithRecoveryStatus()), nil, nil
	}

	if rt.MateEnabled {
		input.OutOfScope = appendMissing(input.OutOfScope, mateStandUpStages(ctx, client, projectID, runtimeMetas, scope)...)
	}

	if errResult := startDevelopSession(engine, projectID, input, scope); errResult != nil {
		return errResult, nil, nil
	}

	result := renderDevelopBriefing(ctx, engine, client, projectID, rt, sshDeployer)
	return withLeadNote(result, poolScope.note), nil, nil
}

// editScopeEnvelope reads the topology without consulting a work session.
func editScopeEnvelope(ctx context.Context, client platform.Client, stateDir, projectID string, rt runtime.Info, scope []string) (workflow.StateEnvelope, bool) {
	if !rt.MateEnabled || len(scope) == 0 {
		return workflow.StateEnvelope{}, false
	}
	if _, linked := openHQ(httpc.ByContext(), rt); !linked {
		return workflow.StateEnvelope{}, false
	}
	options := leaseEnvelopeOptions(client, projectID, stateDir, rt, leaseStatusTimeout, workflow.WithEditPhase())
	envelope, err := workflow.ComputeEnvelope(ctx, client, stateDir, projectID, rt, time.Now(), options...)
	return envelope, err == nil && developEditScope(scope, envelope)
}

// developEditScope chooses an edit only when every named target is a wired
// pool, its held lease, or its running, deployed classic dev half.
func developEditScope(scope []string, env workflow.StateEnvelope) bool {
	if len(scope) == 0 {
		return false
	}
	eligible := make(map[string]bool)
	pools := make(map[string]bool)
	for _, service := range env.Services {
		stages := service.PairStageHostnames()
		if service.HQRepo == "" || len(stages) == 0 {
			continue
		}
		complete := true
		for _, stage := range stages {
			if !slices.ContainsFunc(env.Services, func(s workflow.ServiceSnapshot) bool { return s.Hostname == stage }) {
				complete = false
				break
			}
		}
		if !complete {
			continue
		}
		if service.DevIsPool {
			eligible[service.Hostname], pools[service.Hostname] = true, true
		} else if (service.Mode == topology.ModeStandard || service.Mode == topology.ModeDev) && service.HasLiveCode && service.Status.Is(platform.ServiceStatusActive) {
			eligible[service.Hostname] = true
		}
	}
	for _, lease := range env.LeaseList() {
		if pools[lease.Pool] && lease.State == ops.LeaseStateHeld && !lease.Unverified {
			eligible[lease.Alias] = true
		}
	}
	for _, target := range scope {
		if !eligible[target] {
			return false
		}
	}
	return true
}

// developRuntimeList is develop's runtime list: the services a scope may
// name, each with its pair's meta.
type developRuntimeList struct {
	metas map[string]*workflow.ServiceMeta
	// devPools are the pools keying their pairs, left out of metas.
	devPools map[string]*workflow.ServiceMeta
	// hasLocalOnly: a local-only meta exists (it names no runtime).
	hasLocalOnly bool
}

// developRuntimes builds the deployable-runtime meta index for scope
// validation, honoring the pair-keyed invariant (spec-workflows.md §8 E8):
// both halves of a container+standard pair resolve to the single meta file.
// Without this, scope=[devhost, stagehost] was silently rejecting stage
// despite the atom telling the agent to include it.
//
// Local-mode metas are project-keyed (m.Hostname = project.Name set by
// LocalAutoAdopt), not service-keyed. Two consequences:
//   - PlanModeLocalOnly metas have no deployable runtime — surfacing
//     them as scope candidates sent agents chasing the project name as
//     if it were a service.
//   - PlanModeLocalStage metas index under both project name (m.Hostname)
//     and stage hostname (m.Stages) via ManagedRuntimeIndex; only
//     the stage hostname is a deployable scope target. The project-name
//     key must be filtered out.
//
// A pool keying its pair (DevIsPool) is no runtime develop deploys or
// verifies — its containers are leased, one per branch, and its stage
// deploys from a lease of it (docs/spec-workflows.md §13 PM-10). Its key
// goes to devPools; a scope naming it stands for the pair's stages.
func developRuntimes(metas []*workflow.ServiceMeta) developRuntimeList {
	allRuntimes := workflow.ManagedRuntimeIndex(metas)
	out := developRuntimeList{
		metas:    make(map[string]*workflow.ServiceMeta, len(allRuntimes)),
		devPools: map[string]*workflow.ServiceMeta{},
	}
	for h, m := range allRuntimes {
		switch {
		case m.DevIsPool() && h == m.Hostname:
			// The pool marker is stronger than a legacy mode left on the
			// re-keyed record: the pool key is never a local project key.
			out.devPools[h] = m
		case m.Mode == topology.PlanModeLocalOnly:
			out.hasLocalOnly = true
		case m.Mode == topology.PlanModeLocalStage && h == m.Hostname:
			// the project-name key; the stage-hostname key remains
		case !m.IsComplete(), m.Mode == "" && !m.HasStage():
		default:
			out.metas[h] = m
		}
	}
	return out
}

// devPoolScopeResult is a develop scope with each pool a pair is keyed by
// put as that pair's stages, and the line that says so; note is "" where the
// scope named no such pool.
type devPoolScopeResult struct {
	scope []string
	note  string
}

// devPoolScope reads a develop scope naming a pool its pair is keyed by
// (docs/spec-workflows.md §13 PM-10) as naming that pair's stage: develop
// deploys and verifies the services it names, and nothing deploys from or
// verifies the pool itself — its stage deploys from a lease of it. A start is
// the agent's first call on a task, and the pool is the name it sees for the
// part, so the scope is taken as meant and the briefing's first line says
// how the pool is worked on. A pool that keys no stage leaves nothing
// develop deploys, and is refused by name.
func devPoolScope(scope []string, devPools map[string]*workflow.ServiceMeta, mate bool) (devPoolScopeResult, *platform.PlatformError) {
	out := devPoolScopeResult{scope: make([]string, 0, len(scope))}
	var lines []string
	for _, h := range scope {
		m := devPools[h]
		if m == nil {
			out.scope = appendMissing(out.scope, h)
			continue
		}
		stages := m.StageHostnames()
		if len(stages) == 0 {
			return devPoolScopeResult{}, platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("scope names %s, a dev pool that keys no stage: develop deploys and verifies no pool — its containers are leased, one per branch — so the pair has nothing develop deploys", h),
				fmt.Sprintf("Work in a lease of it (%s): its work is the lease's.", poolPairLeaseAcquire(m, "<branch>")))
		}
		out.scope = appendMissing(out.scope, stages...)
		line := fmt.Sprintf("%s is the dev pool of %s, so this session works on %s. Do the work in a lease of %s — %s — and ",
			h, workflow.ListArg(stages), workflow.ListArg(stages), h, poolPairLeaseAcquire(m, "<branch>"))
		if mate {
			line += "try it at the lease's Draft address, then hand the Draft over: zcp alone deploys " + stages[0] + "."
		} else {
			line += fmt.Sprintf("deploy %s from it: zerops_deploy sourceService=\"<alias>\" targetService=%q.", stages[0], stages[0])
		}
		lines = append(lines, line)
	}
	out.note = strings.Join(lines, "\n")
	return out, nil
}

// withLeadNote puts note as the first line of a text result; the result as it
// was where note is empty or the result holds no text.
func withLeadNote(result *mcp.CallToolResult, note string) *mcp.CallToolResult {
	if note == "" || result == nil || len(result.Content) == 0 {
		return result
	}
	if text, ok := result.Content[0].(*mcp.TextContent); ok {
		text.Text = note + "\n\n" + text.Text
	}
	return result
}

// mateStandUpStages is the stage half of every standard pair in scope that a
// Mate's stand-up leaves as it is (docs/spec-workflows.md §8 D2f): a pair the
// Mate adopted — every new Mate is born from the recipe, its services
// imported without code — whose dev half has never been deployed. A stand-up
// deploys, starts and verifies the dev half; promoting it to the stage is the
// person's to ask for. That holds whether zcp auto-included the stage or the
// agent named it. A pair the Mate created for a task (a classic bootstrap),
// or one whose dev half already runs deployed code, keeps its stage
// required: that task's work is checked on its stage.
//
// Deployed code is read from the direct service list — the only read that
// sees an import's placeholder version (source NONE) — and only when a pair
// is a candidate; a failed read leaves the stage out, the side that
// promotes nothing unasked.
func mateStandUpStages(ctx context.Context, client platform.Client, projectID string, runtimeMetas map[string]*workflow.ServiceMeta, scope []string) []string {
	var candidates []*workflow.ServiceMeta
	for _, h := range scope {
		m := runtimeMetas[h]
		if m == nil || m.ModeFor(h) != topology.ModeStandard || m.Hostname != h || !m.HasStage() {
			continue
		}
		if !m.IsAdopted() || m.IsDeployed() {
			continue
		}
		candidates = append(candidates, m)
	}
	if len(candidates) == 0 {
		return nil
	}
	live := map[string]*platform.ServiceStack{}
	if client != nil {
		if services, err := ops.ListProjectServicesDirect(ctx, client, projectID); err == nil {
			for i := range services {
				live[services[i].Name] = &services[i]
			}
		}
	}
	var stages []string
	for _, m := range candidates {
		if workflow.DeriveDeployed(m.Hostname, live[m.Hostname], m, nil) {
			continue
		}
		stages = append(stages, m.StageHostnames()...)
	}
	return stages
}

// appendMissing appends each of add not already in list.
func appendMissing(list []string, add ...string) []string {
	for _, h := range add {
		if !slices.Contains(list, h) {
			list = append(list, h)
		}
	}
	return list
}

// renderDevelopBriefing runs the atom pipeline and returns the rendered status
// block. Extracted so the idempotent-restart path in handleDevelopBriefing can
// skip session mutation but still return fresh guidance.
//
// Its envelope reads the project's leases as action="status" does — the
// default lease reader within the status budget, an extra option replacing
// it — so develop's start and the next status plan a pool-keyed pair's stage
// alike: the deploy from a held lease of the pool, else its acquire.
func renderDevelopBriefing(ctx context.Context, engine *workflow.Engine, client platform.Client, projectID string, rt runtime.Info, sshDeployer ops.SSHDeployer, extra ...workflow.EnvelopeOption) *mcp.CallToolResult {
	envelope, err := workflow.ComputeEnvelope(ctx, client, engine.StateDir(), projectID, rt, time.Now(),
		leaseEnvelopeOptions(client, projectID, engine.StateDir(), rt, leaseStatusTimeout, extra...)...)
	if err != nil {
		return convertError(platform.NewPlatformError(
			platform.ErrNotImplemented,
			fmt.Sprintf("Compute envelope: %v", err),
			""), WithRecoveryStatus())
	}
	attachPartsSignal(ctx, envelope.Services, sshDeployer, rt, engine)
	corpus, err := workflow.LoadAtomCorpus()
	if err != nil {
		return convertError(platform.NewPlatformError(
			platform.ErrNotImplemented,
			fmt.Sprintf("Load knowledge atoms: %v", err),
			""), WithRecoveryStatus())
	}
	matches, err := workflow.Synthesize(envelope, corpus)
	if err != nil {
		return convertError(platform.NewPlatformError(
			platform.ErrNotImplemented,
			fmt.Sprintf("Synthesize guidance: %v", err),
			""), WithRecoveryStatus())
	}
	// Budget backstop (R1), as action="status" applies it: the guidance and
	// the per-service lines above it keep within the composer's budget.
	matches = workflow.ComposeUnderBudget(matches, corpus, workflow.GuidanceBudget(envelope))
	plan := workflow.BuildPlan(envelope)
	return briefingResult(workflow.Response{
		Envelope: envelope,
		Guidance: workflow.BodiesOf(matches),
		Plan:     &plan,
	})
}

// errStandardPairStageMissing is returned by validateDevelopScope when a
// standard pair's meta names a stage hostname that's not present in the
// live service list. PruneServiceMetas keeps a pair meta as long as
// either half is alive, so the disk-side Stages can outlive the
// stage service itself. Detected via errors.Is by handleDevelopBriefing
// to switch the convertError code/suggestion to a repair guide.
var errStandardPairStageMissing = errors.New("standard pair stage half is not a live service")

// startDevelopSession builds, persists, and registers the work session for a
// fresh develop start. Returns a non-nil error CallToolResult when role
// validation or the save fails; nil on success. Extracted from
// handleDevelopBriefing to keep that handler's maintainability index within
// budget after RC-B added role wiring.
func startDevelopSession(engine *workflow.Engine, projectID string, input WorkflowInput, scope []string) *mcp.CallToolResult {
	// RC-B: per-session roles. outOfScope hostnames must be declared in the
	// (widened) scope and must not empty the required set — otherwise the
	// session could never auto-complete and the agent would silently stall.
	roles, err := developRoles(scope, input.OutOfScope)
	if err != nil {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			err.Error(),
			"Pass outOfScope hostnames that are part of this develop scope (e.g. the standard-pair stage half), and keep at least one service required."), WithRecoveryStatus())
	}

	ws := workflow.NewWorkSession(projectID, string(engine.Environment()), input.Intent, scope)
	ws.Roles = roles
	if err := workflow.SaveWorkSession(engine.StateDir(), ws); err != nil {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("Failed to save work session: %v", err),
			""), WithRecoveryStatus())
	}
	_ = workflow.RegisterSession(engine.StateDir(), workflow.SessionEntry{
		SessionID: workflow.WorkSessionID(os.Getpid()),
		PID:       os.Getpid(),
		StartTime: workflow.CurrentProcessStartTime(),
		Workflow:  workflow.WorkflowWork,
		ProjectID: projectID,
		Intent:    input.Intent,
	})
	return nil
}

// developRoles builds the per-session role map (RC-B) from the validated
// scope and the agent-supplied outOfScope list. Returns nil (all required)
// when outOfScope is empty. Each outOfScope hostname MUST be in scope, and at
// least one service must remain required — a session with zero required
// services can never auto-complete, so we reject that up front rather than
// let the agent stall silently.
func developRoles(scope, outOfScope []string) (map[string]string, error) {
	if len(outOfScope) == 0 {
		return map[string]string{}, nil // no non-required roles; all scope services required
	}
	inScope := make(map[string]bool, len(scope))
	for _, h := range scope {
		inScope[h] = true
	}
	roles := make(map[string]string, len(outOfScope))
	for _, h := range outOfScope {
		if h == "" {
			continue
		}
		if !inScope[h] {
			return nil, fmt.Errorf("outOfScope hostname %q is not in develop scope %v — only declared scope services can be marked out-of-scope", h, scope)
		}
		roles[h] = workflow.RoleOutOfScope
	}
	required := 0
	for _, h := range scope {
		if roles[h] == "" {
			required++
		}
	}
	if required == 0 {
		return nil, fmt.Errorf("outOfScope %v would leave no required service — at least one scope service must remain required for the session to complete", outOfScope)
	}
	return roles, nil
}

// validateDevelopScope checks the agent-supplied scope against runtime metas.
// Returns the ordered, deduplicated scope on success. Rejects empty scope,
// unknown hostnames, and hostnames that resolve to managed services (which
// have no mode/stage and cannot be deploy targets).
//
// Standard-mode dev halves auto-include their paired stage hostname so the
// auto-close gate counts both halves of the pair and develop-active atoms
// can fire on the (standard, deployed, unset) triple — without this the
// stage half is invisible to session progress and the agent stops at the
// dev URL with the stage artifact stale (real-session evidence in two
// adopted-pair workflows that ended at the dev preview without promoting).
// Local pair modes are pair-keyed differently and not expanded here.
//
// liveHostnames (when non-nil) is consulted before adding a stage hostname
// to scope — if the meta names a stage that's not in the live set, the
// pair is broken and validateDevelopScope returns errStandardPairStageMissing
// rather than silently widening scope to a hostname deploy/verify can't
// reach. liveHostnames==nil signals the platform listing wasn't available
// (degraded mode); the live-aware check is skipped and the meta is trusted.
//
// The returned slice is sorted by hostname for deterministic work session
// serialization — envelope and status output depend on stable ordering.
func validateDevelopScope(requested []string, runtimeMetas map[string]*workflow.ServiceMeta, liveHostnames map[string]bool) ([]string, error) {
	available := sortedHostnames(runtimeMetas)
	if len(requested) == 0 {
		return nil, fmt.Errorf("scope is required — name the runtime service hostnames this task works on. Available: %v", available)
	}
	seen := make(map[string]bool, len(requested))
	scope := make([]string, 0, len(requested))
	var unknown []string
	for _, h := range requested {
		if h == "" || seen[h] {
			continue
		}
		seen[h] = true
		if _, ok := runtimeMetas[h]; !ok {
			unknown = append(unknown, h)
			continue
		}
		scope = append(scope, h)
	}
	if len(unknown) > 0 {
		return nil, fmt.Errorf("scope contains unknown or non-deployable hostnames %v — available runtime services: %v", unknown, available)
	}
	if len(scope) == 0 {
		return nil, fmt.Errorf("scope is empty after deduplication — name at least one runtime service")
	}
	// Auto-include every stage of the pair for any standard-mode dev half
	// present in scope. runtimeMetas is pair-keyed (ManagedRuntimeIndex)
	// so every half resolves to the same meta; we only expand when the
	// scoped hostname IS the dev half (m.Hostname == h), never when the
	// agent already named a stage directly.
	for _, h := range append([]string(nil), scope...) {
		m := runtimeMetas[h]
		// ModeFor, not m.Mode: a pool keying its pair is modeless — never a
		// standard dev half whose stages develop adds.
		if m == nil || m.ModeFor(h) != topology.ModeStandard || h != m.Hostname {
			continue
		}
		for _, stage := range m.StageHostnames() {
			if liveHostnames != nil && !liveHostnames[stage] {
				return nil, fmt.Errorf("%w: dev half %q meta names stage %q, but %q is not in the project's live service list", errStandardPairStageMissing, h, stage, stage)
			}
			if seen[stage] {
				continue
			}
			seen[stage] = true
			scope = append(scope, stage)
		}
	}
	sort.Strings(scope)
	return scope, nil
}

func sortedHostnames(metas map[string]*workflow.ServiceMeta) []string {
	out := make([]string, 0, len(metas))
	for h := range metas {
		out = append(out, h)
	}
	sort.Strings(out)
	return out
}
