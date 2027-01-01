package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/knowledge"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// stackSteps are the steps where the stack catalog is useful.
var stackSteps = map[string]bool{
	workflow.StepDiscover: true,
}

// needsStacks returns true only at the discover step, where the agent is
// CHOOSING service types. A completed/inactive response (Current == nil) must
// NOT re-attach the catalog: the choice is already made, so re-dumping the
// ~1KB version list there is pure WRONG-TIME noise (it re-shipped on every
// status/transition/completed response — the catalog informing a decision
// already past). Presentation is now one-shot at the decision point.
func needsStacks(resp *workflow.BootstrapResponse) bool {
	if resp == nil || resp.Current == nil {
		return false
	}
	return stackSteps[resp.Current.Name]
}

func handleBootstrapComplete(ctx context.Context, engine *workflow.Engine, client platform.Client, httpClient ops.HTTPDoer, schemaCache *schema.Cache, input WorkflowInput, logFetcher platform.LogFetcher, projectID string, stateDir string, mounter ops.Mounter, sshDeployer ops.SSHDeployer, rt runtime.Info, birth *pooledBirth) (*mcp.CallToolResult, any, error) {
	if input.Step == "" {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			"Step is required for complete action",
			"Specify step name (e.g., step=\"discover\")"), WithRecoveryStatus()), nil, nil
	}
	if resp := engine.CompletedBootstrap(); resp != nil {
		return bootstrapResult(ctx, resp, engine, client, projectID, rt), nil, nil
	}

	steps := bootstrapSteps{client: client, httpClient: httpClient, schemaCache: schemaCache, logFetcher: logFetcher, projectID: projectID, stateDir: stateDir, mounter: mounter, sshDeployer: sshDeployer, rt: rt}
	// Schema-derived catalog for plan validation + stack listing (the single
	// client-side source; nil-safe when the cache is absent).
	var schemas *schema.Schemas
	if schemaCache != nil {
		schemas = schemaCache.Get(ctx)
	}
	// The server's own client, threaded in: the step checker (below) and the
	// repository reconciles both need one, and a handler that built a second
	// client of its own could never be pointed at anything else — which is
	// what left the A1 call site without a test of its own.
	// Structured plan routing for the "discover" step. route=adopt and route=recipe
	// both DERIVE the plan (the agent authors nothing): adopt from live discovery,
	// recipe from the matched recipe's import YAML. An empty/omitted plan derives;
	// a submitted plan is reconciled (adopt: override the derived shape; recipe:
	// rename a colliding hostname / flip a managed dep to EXISTS). route=classic
	// validates an explicit plan here; an empty classic plan falls through to the
	// attestation path (managed-only).
	if input.Step == "discover" {
		if bootstrapSessionRoute(engine) == workflow.BootstrapRouteAdopt {
			if refused := refuseAdoptRepository(input); refused != nil {
				return convertError(refused, WithRecoveryStatus()), nil, nil
			}
			existing, listErr := ops.ListProjectServicesDirect(ctx, client, projectID)
			if listErr == nil {
				existing, listErr = passPreviews(ctx, client, rt.MateEnabled, existing)
			}
			if listErr != nil {
				return convertError(platform.NewPlatformError(
					platform.ErrAPIError,
					fmt.Sprintf("Failed to list services for adoption: %v", listErr),
					"Retry; if it persists check VPN / API connectivity")), nil, nil
			}
			// Activity gate: refuse adopting a target with a LIVE build/deploy/
			// lifecycle process (the recipe-first-deploy race). Sits ahead of BOTH
			// dispatch branches and resolves targets from scope ∪ plan, so the
			// reported same-stack pair path (explicit plan=[...]) is covered. No
			// meta is written on refusal — we return before the dispatch.
			if gate := adoptActivityGate(ctx, client, projectID, input, existing); gate != nil {
				return convertError(gate, WithRecoveryStatus()), nil, nil
			}
			var resp *workflow.BootstrapResponse
			var err error
			if len(input.Plan) == 0 {
				resp, err = engine.BootstrapCompleteAdoptPlan(existing, input.Scope, rt, schemas, adoptVolumeSetups(ctx, sshDeployer, existing, input.Scope, stateDir))
			} else {
				if pe := explicitPlanPreflight(ctx, client, projectID, input.Plan, sshDeployer, rt); pe != nil {
					return convertError(pe, WithRecoveryStatus()), nil, nil
				}
				resp, err = engine.BootstrapCompletePlan(input.Plan, schemas, existing)
			}
			if err != nil {
				pe := platform.NewPlatformError(
					platform.ErrInvalidParameter,
					fmt.Sprintf("Adopt plan failed: %v", err),
					"Omit plan and pass scope=[\"hostname\",...] to adopt exactly those services, or submit an explicit plan.")
				pe.Subcode = bootstrapPlanSubcode(err)
				return convertError(pe, WithRecoveryStatus()), nil, nil
			}
			// Reflect live git-push state into the just-adopted metas: a service
			// already git-push-configured outside ZCP keeps that state instead of
			// being reset to unconfigured (which would force a needless — and
			// token-destroying — git-push-setup re-run before launch).
			if reconciled := reconcileAdoptedGitPush(ctx, client, sshDeployer, rt, stateDir, existing); len(reconciled) > 0 {
				resp.Message += fmt.Sprintf(" Git-push state reconciled from live for %s — these services already have a working remote + token, so launch-production will NOT require re-running git-push-setup on them.", strings.Join(reconciled, ", "))
			}
			// The adopt route is the other pass that reaches a just-written
			// set of metas, so it is the other place A1 and A2 catch up from.
			appendRepositoryReport(resp, reconcileMateRepositories(
				ctx, client, httpClient, sshDeployer, rt, stateDir, hqPassBackedOff, schemaCache))
			if needsStacks(resp) {
				populateStacks(ctx, resp, schemaCache)
			}
			return bootstrapResult(ctx, resp, engine, client, projectID, rt), nil, nil
		}
		// Recipe route: the plan is DERIVED from the recipe (the owner). An
		// empty/omitted plan derives the recipe's full shape; a submitted plan
		// is reconciled into overrides (rename / managed EXISTS) — the agent
		// never re-authors the shape. This handles both, so recipe never falls
		// through to the classic explicit-plan or attestation paths below.
		if bootstrapSessionRoute(engine) == workflow.BootstrapRouteRecipe {
			devOnly := input.RecipeNarrow == workflow.RecipeNarrowDevOnly
			resp, err := engine.BootstrapCompleteRecipePlan(input.Plan, devOnly, schemas, nil)
			if err != nil {
				pe := platform.NewPlatformError(
					platform.ErrInvalidParameter,
					fmt.Sprintf("Recipe plan failed: %v", err),
					"Omit the plan to accept the recipe's derived shape, or submit a plan only to rename a colliding hostname / flip a managed dep to EXISTS. For a dev-only provision of a standard recipe set recipeNarrow=\"dev-only\".")
				pe.Subcode = bootstrapPlanSubcode(err)
				return convertError(pe, WithRecoveryStatus()), nil, nil
			}
			if needsStacks(resp) {
				populateStacks(ctx, resp, schemaCache)
			}
			return bootstrapResult(ctx, resp, engine, client, projectID, rt), nil, nil
		}
		if input.Plan != nil {
			return handleClassicPlan(ctx, engine, schemas, input, steps, birth), nil, nil
		}
	}

	// Default: free-text attestation.
	if input.Attestation == "" {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			"Attestation is required for complete action",
			"Describe what was accomplished in this step"), WithRecoveryStatus()), nil, nil
	}

	resp, adopted, err := steps.complete(ctx, engine, input.Step, input.Attestation)
	if err != nil {
		return convertError(platform.NewPlatformError(
			platform.ErrBootstrapNotActive,
			fmt.Sprintf("Complete step failed: %v", err),
			"Start bootstrap first with action=start workflow=bootstrap"), WithRecoveryStatus()), nil, nil
	}
	// The adopt route's provision-complete response is the one place that
	// tells the agent to check services[].repo before reporting done
	// (buildAdoptionTransitionMessage, bootstrap-adopt-baseline-commit) —
	// carry the same block action="status" renders in THIS response
	// instead of sending the agent to a separate status call. Every other
	// path stays on the terser bootstrapResult.
	if adopted {
		return bootstrapResultWithRepoStatus(ctx, resp, engine, client, projectID, rt, sshDeployer), nil, nil
	}
	return bootstrapResult(ctx, resp, engine, client, projectID, rt), nil, nil
}

// bootstrapSteps completes a bootstrap's steps after discover, with the
// checks and the work each does.
type bootstrapSteps struct {
	client      platform.Client
	httpClient  ops.HTTPDoer
	schemaCache *schema.Cache
	logFetcher  platform.LogFetcher
	projectID   string
	stateDir    string
	mounter     ops.Mounter
	sshDeployer ops.SSHDeployer
	rt          runtime.Info
}

// complete completes step with attestation. adopted is whether it ended the
// adopt route's provision.
func (s bootstrapSteps) complete(ctx context.Context, engine *workflow.Engine, step, attestation string) (resp *workflow.BootstrapResponse, adopted bool, err error) {
	checker := buildStepChecker(step, s.client, s.logFetcher, s.projectID, s.httpClient, engine, s.stateDir, s.sshDeployer, s.rt)
	resp, err = engine.BootstrapComplete(ctx, step, attestation, checker)
	if err != nil {
		return nil, false, err
	}
	var importLine string
	// Auto-mount runtime services after successful provision completion.
	// mounter is nil in local env — no-op naturally.
	if step == workflow.StepProvision && (resp.CheckResult == nil || resp.CheckResult.Passed) {
		resp.AutoMounts = autoMountTargets(ctx, s.client, s.projectID, s.mounter, s.sshDeployer, engine)
		adopted = bootstrapSessionRoute(engine) == workflow.BootstrapRouteAdopt
		if !adopted { // an adoption imports nothing, so no import.yaml is its own
			importLine = cleanupImportYAML(s.stateDir, resp.AutoMounts, engine.Environment() == workflow.EnvContainer)
		}
	}

	// The terminal step REPLACES the message (appendTransitionMessage), so
	// every reconcile that has something to say about it runs after — a line
	// appended before this call reaches nobody.
	appendTransitionMessage(ctx, resp, engine, s.rt)
	if importLine != "" {
		resp.Message += " " + importLine
	}

	// A4: bootstrap's terminal step is where the metas the adopt route wrote
	// at discover become complete — and so the first moment the git-push
	// reflect-and-report can see them at all.
	reconcileGitPushOnBootstrapFinish(ctx, s.client, s.sshDeployer, s.rt, s.projectID, s.stateDir, resp)

	// The terminal step is where every route records its runtimes complete —
	// the moment a dev runtime is set to one container (§8 O7).
	if resp != nil && resp.Current == nil {
		if lines := holdDevContainers(ctx, s.client, s.projectID, s.stateDir, bootstrapDevHostnames(engine)); len(lines) > 0 {
			resp.Message += " " + strings.Join(lines, " ")
		}
	}

	// A1 and A2 (guide 2.1) belong to the same moment, and for the same
	// reason: until bootstrap closes, a pair's meta is the PARTIAL one
	// provision wrote — no BootstrappedAt — and every repository reconcile
	// skips an incomplete meta, so a pass at provision saw no pair at all.
	// Measured on a live Mate 2026-09-16: a classic bootstrap reported nothing
	// at provision and left action="group-recipe" answering "no pair has its
	// repository yet" forever. The terminal step is the earliest honest moment
	// to give a pair its repository; A2 then proposes the recipe from the
	// repositories A1 just made. Reconcile, not a step: it does nothing
	// outside a Mate, backs off per pair, and never blocks bootstrap.
	if resp != nil && resp.Current == nil {
		appendRepositoryReport(resp, reconcileMateRepositories(
			ctx, s.client, s.httpClient, s.sshDeployer, s.rt, s.stateDir, hqPassBackedOff, s.schemaCache))
	}

	populateRuntimeURLs(ctx, s.client, s.projectID, engine, resp, s.rt.MateEnabled)
	if needsStacks(resp) {
		populateStacks(ctx, resp, s.schemaCache)
	}
	return resp, adopted, nil
}

// bootstrapDevHostnames is every runtime the finished bootstrap's plan may
// record as a dev service: each target's dev hostname and its code volume's
// further dev services. Which of them is one, the service meta says.
func bootstrapDevHostnames(engine *workflow.Engine) []string {
	state, err := engine.GetState()
	if err != nil || state.Bootstrap == nil || state.Bootstrap.Plan == nil {
		return nil
	}
	var hosts []string
	for _, t := range state.Bootstrap.Plan.Targets {
		hosts = append(hosts, t.Runtime.DevHostname)
		hosts = append(hosts, t.Runtime.CodeVolume.DevServiceHostnames()...)
	}
	return hosts
}

// bootstrapPlanSubcode narrows a discover-step plan-completion failure into
// the telemetry error_subcode catalog (docs/spec-telemetry.md §4.2,
// platform.Subcode* — telemetry-production-readiness plan S4, the worst
// INVALID_PARAMETER conflations per plans/telemetry-analysis-2026-07-02.md
// §3): the adopt route's pairing-ambiguity refusal, the recipe route's
// derived-shape mismatch, and the classic/explicit-plan shape validator are
// three DISTINCT root causes that otherwise collapse into one
// undiagnosable top-level code. Dispatches via errors.Is against the
// workflow-layer sentinels — never string-sniffing the message — so a
// wording change can't silently break the classification. Returns "" (no
// subcode) for every other plan-completion failure (session/route/step
// guards, recipe-corpus problems), which is the correct un-narrowed
// outcome, not a missed case.
func bootstrapPlanSubcode(err error) string {
	switch {
	case errors.Is(err, workflow.ErrAdoptPairingChoice):
		return platform.SubcodeAmbiguousScope
	case errors.Is(err, workflow.ErrRecipePlanMismatch):
		return platform.SubcodePlanTypeMismatch
	case errors.Is(err, workflow.ErrPlanShapeInvalid):
		return platform.SubcodeWorkerPlanShape
	default:
		return ""
	}
}

// bootstrapSessionRoute reads the active bootstrap session's route for dispatch
// selection. The authoritative route check lives in the engine methods; this is a
// best-effort pre-read (empty on no/expired session) so the handler picks the right
// auto-derive vs explicit-plan path.
func bootstrapSessionRoute(engine *workflow.Engine) workflow.BootstrapRoute {
	state, err := engine.GetState()
	if err != nil || state == nil || state.Bootstrap == nil {
		return ""
	}
	return state.Bootstrap.Route
}

// appendTransitionMessage rewrites resp.Message to the rich transition guidance
// (service list + deploy-model primer + "start the develop workflow" hint) once
// every bootstrap step is done. Called from both complete and skip paths —
// the skip path previously returned only "Bootstrap complete. All steps
// finished." with no next-action, leaving the agent to decide whether to call
// status (often: it didn't), so any code change went outside a develop session.
func appendTransitionMessage(ctx context.Context, resp *workflow.BootstrapResponse, engine *workflow.Engine, rt runtime.Info) {
	if resp == nil || resp.Current != nil {
		return
	}
	state, stateErr := engine.GetState()
	if stateErr != nil {
		return
	}
	refreshBirthOrigin(ctx, state, rt)
	resp.Message = workflow.BuildTransitionMessage(state)
}

func refreshBirthOrigin(ctx context.Context, state *workflow.WorkflowState, rt runtime.Info) {
	if !rt.MateEnabled || state.Bootstrap == nil {
		return
	}
	plan := state.Bootstrap.Plan
	if plan == nil || plan.Birth == nil || plan.Repository == "" {
		return
	}
	read := hqIdentity(rt).ReadMate(hq.MatePartApp, hq.MatePartRepos)
	if repo, err := read.Repo(plan.Repository); err == nil && repo != nil {
		origin, app := githubOrigin(repo), ""
		if in, err := read.App(); err == nil && in != nil {
			app = *in
		}
		plan.Birth.OnGitHub = origin != nil
		plan.Birth.GitHubStopped = gitHubStopped(mateRepoLists(ctx, rt), app, plan.Repository, origin)
	}
}

// populateRuntimeURLs attaches the structured runtime-URL collection (RCO-7)
// to resp once the bootstrap session is at or past the administrative close
// step: the response that follows a successful provision (Current advances
// to "close"), any action="status" taken while close remains active, and
// the terminal close response (Current nil) all qualify — anything earlier
// (discover/provision still in progress) is left untouched.
//
// Resolution happens here at L4 via ops.ResolveSubdomainURL because
// internal/workflow must not import internal/ops (hard layering rule,
// AR-IMPORTS) — workflow only defines the RuntimeURL shape and
// renders guidance from it (workflow.FormatRuntimeURLsForGuide), never
// resolves URLs itself. Best-effort: a service whose URL can't be resolved
// (ListProjectServicesDirect error, or ops.ResolveSubdomainURL returning "") is
// simply left out of the collection — never a fabricated URL, never an
// error that blocks close. The rendered guidance is appended to the close
// step's DetailedGuide (session still open) or to resp.Message (terminal),
// so the "guidance derives from the collection" contract holds regardless
// of which shape the response takes.
func populateRuntimeURLs(ctx context.Context, client platform.Client, projectID string, engine *workflow.Engine, resp *workflow.BootstrapResponse, mateEnabled bool) {
	if resp == nil || (resp.Current != nil && resp.Current.Name != workflow.StepClose) {
		return
	}
	state, err := engine.GetState()
	if err != nil || state == nil || state.Bootstrap == nil || state.Bootstrap.Plan == nil || len(state.Bootstrap.Plan.Targets) == 0 {
		return
	}
	plan := state.Bootstrap.Plan
	services, err := ops.ListProjectServicesDirect(ctx, client, projectID)
	if err != nil && plan.Repository == "" {
		return
	}

	resp.RuntimeURLs = buildRuntimeURLs(ctx, client, projectID, services, plan, mateEnabled)
	draftGuidance := standupDraftReady
	switch {
	case plan.Repository != "" && resp.Current != nil:
		draftGuidance = workflow.PooledCloseFirst
	case plan.Repository != "":
		draftGuidance = workflow.PooledClosing(plan, resp.RuntimeURLs, unresolvedStages(plan, services, err == nil, resp.RuntimeURLs))
	}
	guidance := workflow.FormatRuntimeURLsForGuide(resp.RuntimeURLs, mateEnabled, draftGuidance)
	if resp.Current != nil {
		resp.Current.DetailedGuide += "\n\n" + guidance
	} else {
		resp.Message += "\n\n" + guidance
	}
}

// unresolvedStages are the plan's stages with an address that did not
// resolve: open to the internet and missing from urls, or every one while the
// project's services did not read.
func unresolvedStages(plan *workflow.ServicePlan, services []platform.ServiceStack, read bool, urls []workflow.RuntimeURL) []string {
	var out []string
	for _, t := range plan.Targets {
		for _, stage := range t.Runtime.StageHostnames() {
			listed := slices.ContainsFunc(urls, func(u workflow.RuntimeURL) bool { return u.Hostname == stage })
			open := slices.ContainsFunc(services, func(s platform.ServiceStack) bool { return s.Name == stage && s.SubdomainAccess })
			if !listed && (open || !read) {
				out = append(out, stage)
			}
		}
	}
	return out
}

// buildRuntimeURLs resolves the composed subdomain URL for every
// subdomain-enabled service in services, classifying each hostname's role
// against plan. A service whose URL can't be resolved (ResolveSubdomainURL
// returning "") is omitted — best-effort, never a fabricated URL.
//
// PA-5 (docs/spec-workflows.md §8 O3): each entry also carries a
// publicAccess summary, filled via ops.ObservePublicAccessAll — ONE batched
// routing-list read across every subdomain-enabled service here, not one
// per service. No persisted ServiceMeta at this call site (workflow_bootstrap.go
// has no per-hostname meta index handy), so intent is derived from observed
// state alone (topology.DeriveAdoptedIntent, the same PA-6 adopt rule): the
// entries here are already subdomain-on by construction, so intent is
// "domain" when a custom domain also routes to the service, else "subdomain".
func buildRuntimeURLs(ctx context.Context, client platform.Client, projectID string, services []platform.ServiceStack, plan *workflow.ServicePlan, mateEnabled bool) []workflow.RuntimeURL {
	var enabled []*platform.ServiceStack
	for i := range services {
		if services[i].SubdomainAccess {
			enabled = append(enabled, &services[i])
		}
	}
	if len(enabled) == 0 {
		return nil
	}
	obsAll, obsErr := ops.ObservePublicAccessAll(ctx, client, projectID, enabled)

	var urls []workflow.RuntimeURL
	for _, svc := range enabled {
		url := ops.ResolveSubdomainURL(ctx, client, projectID, svc)
		if url == "" {
			continue
		}
		role := runtimeRoleForHostname(plan, svc.Name)
		runtimeURL := workflow.RuntimeURL{
			Hostname: svc.Name,
			Role:     role,
			URL:      url,
			Handoff:  !mateEnabled && role == workflow.RuntimeURLRoleStage,
		}
		if obsErr == nil {
			if obs, ok := obsAll[svc.Name]; ok {
				runtimeURL.PublicAccess = &workflow.RuntimeURLPublicAccess{
					Intent:    string(topology.PublicAccessRecord{Intent: topology.DeriveAdoptedIntent(obs.Observed)}.Shown(obs.Observed.Domains)),
					Subdomain: string(obs.Observed.Subdomain),
					URL:       obs.URL,
					Domains:   obs.Observed.Domains,
				}
			}
		}
		urls = append(urls, runtimeURL)
	}
	return urls
}

// runtimeRoleForHostname classifies hostname against the bootstrap plan:
// RuntimeURLRoleDev for a target's DevHostname, RuntimeURLRoleStage for a
// target's stage, RuntimeURLRoleOther for anything else
// (a managed dependency exposing HTTP, or a service outside the plan).
func runtimeRoleForHostname(plan *workflow.ServicePlan, hostname string) string {
	for _, t := range plan.Targets {
		if t.Runtime.DevHostname == hostname {
			return workflow.RuntimeURLRoleDev
		}
		if slices.Contains(t.Runtime.StageHostnames(), hostname) {
			return workflow.RuntimeURLRoleStage
		}
	}
	return workflow.RuntimeURLRoleOther
}

func handleBootstrapSkip(ctx context.Context, engine *workflow.Engine, client platform.Client, projectID string, rt runtime.Info, schemaCache *schema.Cache, input WorkflowInput) (*mcp.CallToolResult, any, error) {
	if input.Step == "" {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			"Step is required for skip action",
			"Specify step name (e.g., step=\"generate\")"), WithRecoveryStatus()), nil, nil
	}

	reason := input.Reason
	if reason == "" {
		reason = defaultSkipReason
	}

	resp, err := engine.BootstrapSkip(input.Step, reason)
	if err != nil {
		return convertError(platform.NewPlatformError(
			platform.ErrBootstrapNotActive,
			fmt.Sprintf("Skip step failed: %v", err),
			"Only skippable steps (generate, deploy, close) can be skipped"), WithRecoveryStatus()), nil, nil
	}
	appendTransitionMessage(ctx, resp, engine, rt)
	if needsStacks(resp) {
		populateStacks(ctx, resp, schemaCache)
	}
	return bootstrapResult(ctx, resp, engine, client, projectID, rt), nil, nil
}

// handleBootstrapStatus is the direct action="status" path (FocusBootstrap
// dispatch in handleWorkflowAction) — the ONE of the three bootstrap-status
// callers (alongside handleResume/handleIterate, which share
// bootstrapStatusResult) that RCO-7 names explicitly ("action=status while
// close remains active" must carry the structured runtime-URL collection).
// It therefore needs client+projectID to resolve URLs via
// populateRuntimeURLs — its own small body instead of delegating to
// bootstrapStatusResult, which stays a narrower shared helper for the two
// callers that don't have those two params threaded to them.
func handleBootstrapStatus(ctx context.Context, engine *workflow.Engine, client platform.Client, projectID string, rt runtime.Info, schemaCache *schema.Cache) (*mcp.CallToolResult, any, error) {
	resp, err := engine.BootstrapStatus()
	if err != nil {
		return convertError(platform.NewPlatformError(
			platform.ErrBootstrapNotActive,
			fmt.Sprintf("Bootstrap status failed: %v", err),
			""), WithRecoveryStatus()), nil, nil
	}
	if rt.MateEnabled {
		if note := bootstrapStandupNote(ctx, client); note != "" {
			resp.Message = note + "\n\n" + resp.Message
		}
	}
	populateRuntimeURLs(ctx, client, projectID, engine, resp, rt.MateEnabled)
	if needsStacks(resp) {
		populateStacks(ctx, resp, schemaCache)
	}
	return bootstrapResult(ctx, resp, engine, client, projectID, rt), nil, nil
}

// bootstrapStatusResult returns the current bootstrap status as a
// BootstrapResponse. Shared by handleResume and handleIterate — neither
// has client/projectID threaded to it (their sole callers in
// handleWorkflowAction predate RCO-7), so neither carries the
// structured runtime-URL collection; only the direct action="status" path
// (handleBootstrapStatus) does, per the RCO-7 contract.
func bootstrapStatusResult(ctx context.Context, engine *workflow.Engine, schemaCache *schema.Cache) (*mcp.CallToolResult, any, error) {
	resp, err := engine.BootstrapStatus()
	if err != nil {
		return convertError(platform.NewPlatformError(
			platform.ErrBootstrapNotActive,
			fmt.Sprintf("Bootstrap status failed: %v", err),
			""), WithRecoveryStatus()), nil, nil
	}
	if needsStacks(resp) {
		populateStacks(ctx, resp, schemaCache)
	}
	return jsonResult(resp), nil, nil
}

// autoMountTargets mounts runtime services from the bootstrap plan after provision
// and initializes /var/www/.git/ container-side on each successfully-mounted service.
// Best-effort: mount failures are reported but don't block step advancement; git init
// failures are logged to stderr but don't mark the mount failed (deploy-time safety
// net in buildSSHCommand re-inits on demand — GLC-1/GLC-2).
//
// Returns nil when mounter is nil (local env) or no plan targets exist. sshDeployer
// is also nil in local env, so the post-mount git init skips even if the function
// were entered — the mounter guard short-circuits first.
func autoMountTargets(ctx context.Context, client platform.Client, projectID string, mounter ops.Mounter, sshDeployer ops.SSHDeployer, engine *workflow.Engine) []workflow.AutoMountInfo {
	if mounter == nil {
		return nil
	}
	state, err := engine.GetState()
	if err != nil || state.Bootstrap == nil || state.Bootstrap.Plan == nil {
		return nil
	}

	// A part's dev pool holds no checkout to mount: each lease mounts at
	// /var/www/<pool>-<n> (zerops_lease). Read lag-free, by the live type.
	pools := map[string]bool{}
	if services, err := ops.ListProjectServicesDirect(ctx, client, projectID); err == nil {
		for _, svc := range services {
			pools[svc.Name] = topology.IsPoolType(svc.ServiceStackTypeInfo.ServiceStackTypeVersionName)
		}
	}

	var results []workflow.AutoMountInfo
	for _, target := range state.Bootstrap.Plan.Targets {
		hostname := target.Runtime.DevHostname
		if hostname == "" || pools[hostname] {
			continue
		}
		result, mountErr := ops.MountService(ctx, client, projectID, mounter, hostname)
		if mountErr != nil {
			results = append(results, workflow.AutoMountInfo{
				Hostname: hostname,
				Status:   "FAILED",
				Error:    mountErr.Error(),
			})
			continue
		}
		results = append(results, workflow.AutoMountInfo{
			Hostname:  hostname,
			MountPath: result.MountPath,
			Status:    result.Status,
		})
		// Post-mount git lifecycle: init /var/www/.git/ container-side with
		// deploy identity. GLC-1 is enforced here (every managed runtime
		// service gets .git/ initialized at bootstrap), so subsequent
		// deploys don't race to init or re-config.
		//
		// Best-effort: errors are logged to stderr rather than surfaced in
		// AutoMountInfo. The mount is semantically separate from the git
		// init; recording a git-init hiccup as a mount failure would mis-
		// attribute it. The deploy safety-net (buildSSHCommand) re-inits
		// on demand, so a transient SSH failure here doesn't block any
		// downstream deploy.
		if sshDeployer != nil {
			if initErr := ops.InitServiceGit(ctx, sshDeployer, hostname); initErr != nil {
				fmt.Fprintf(os.Stderr, "zcp: InitServiceGit %s: %v\n", hostname, initErr)
			}
			if state.Bootstrap.Route == workflow.BootstrapRouteAdopt {
				adoptRepoBaseline(ctx, client, projectID, sshDeployer, engine.StateDir(), hostname)
			}
		}
	}
	return results
}

// adoptRepoBaseline preserves a content HEAD or snapshots the files found
// at adoption (docs/spec-workflows.md §8 GLC-7, G2) and persists
// the marker + the provenance ops.AdoptRepoBaseline reports on the
// hostname's ServiceMeta. Best-effort, same posture as InitServiceGit
// above: errors go to stderr, never to AutoMountInfo.
//
// appVersionID comes from ListServicesDirect: this runs moments after
// adopt/import.
func adoptRepoBaseline(ctx context.Context, client platform.Client, projectID string, ssh ops.SSHDeployer, stateDir, hostname string) {
	services, err := ops.ListProjectServicesDirect(ctx, client, projectID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "zcp: AdoptRepoBaseline %s: list services: %v\n", hostname, err)
		return
	}
	var appVersionID string
	for _, s := range services {
		if s.Name == hostname && s.ActiveAppVersion != nil {
			appVersionID = s.ActiveAppVersion.ID
			break
		}
	}
	if appVersionID == "" {
		return // no active appVersion yet — nothing to baseline against
	}
	provenance, adoptErr := ops.AdoptRepoBaseline(ctx, ssh, hostname)
	if adoptErr != nil {
		fmt.Fprintf(os.Stderr, "zcp: AdoptRepoBaseline %s: %v\n", hostname, adoptErr)
		return
	}
	if metaErr := workflow.UpsertServiceMeta(stateDir, hostname, func(m *workflow.ServiceMeta, _ bool) error {
		m.SetRepoBaseline(appVersionID, provenance)
		return nil
	}); metaErr != nil {
		fmt.Fprintf(os.Stderr, "zcp: persist repo baseline %s: %v\n", hostname, metaErr)
	}
}

// populateStacks injects the schema-derived stack catalog into a bootstrap response.
func populateStacks(ctx context.Context, resp *workflow.BootstrapResponse, schemaCache *schema.Cache) {
	if resp == nil || schemaCache == nil {
		return
	}
	if list := knowledge.FormatStackList(schemaCache.Get(ctx)); list != "" {
		resp.AvailableStacks = list
	}
}

// handleClassicPlan completes the classic route's discover step with the
// explicit plan the call carries: in a Mate the plan creates its parts pooled
// (pooled_part.go, docs/spec-mate.md §2.8b B-9); elsewhere the plan is
// preflighted and recorded for the provision step.
func handleClassicPlan(ctx context.Context, engine *workflow.Engine, schemas *schema.Schemas, input WorkflowInput, steps bootstrapSteps, birth *pooledBirth) *mcp.CallToolResult {
	client, schemaCache, projectID, rt := steps.client, steps.schemaCache, steps.projectID, steps.rt
	if rt.MateEnabled && len(input.Plan) > 0 {
		input.Plan = completedMatePlan(input.Plan)
		return handleMatePooledPlan(ctx, engine, schemas, input, steps, birth)
	}
	if pe := explicitPlanPreflight(ctx, client, projectID, input.Plan, steps.sshDeployer, rt); pe != nil {
		return convertError(pe, WithRecoveryStatus())
	}
	resp, err := engine.BootstrapCompletePlan(input.Plan, schemas, nil)
	if err != nil {
		pe := platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("Plan validation failed: %v", err),
			"Provide valid plan: [{runtime: {devHostname, type}, dependencies: [{hostname, type, resolution}]}]. Hostnames: lowercase a-z0-9, max 25 chars.")
		pe.Subcode = bootstrapPlanSubcode(err)
		return convertError(pe, WithRecoveryStatus())
	}
	if needsStacks(resp) {
		populateStacks(ctx, resp, schemaCache)
	}
	return bootstrapResult(ctx, resp, engine, client, projectID, rt)
}
