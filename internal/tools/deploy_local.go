package tools

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// DeployLocalInput is the input type for zerops_deploy in local mode.
// No sourceService — code lives locally, not on a remote service.
//
// Strategy / RemoteURL / Branch carry the same meaning as in container
// (DeploySSHInput), so the LLM uses a single set of params regardless
// of where ZCP is running. The local git-push dispatch uses the user's
// own git config — no GIT_TOKEN, no tool-managed credential, no cross-boundary
// credential juggling.
//
// includeGit is not user-facing: local zcli push always runs with
// --no-git. Recipes that need committed history go through
// strategy=git-push, which drives the user's own git CLI.
type DeployLocalInput struct {
	TargetService string `json:"targetService"`
	Setup         string `json:"setup,omitempty"`
	WorkingDir    string `json:"workingDir,omitempty"`
	Strategy      string `json:"strategy,omitempty"`
	RemoteURL     string `json:"remoteUrl,omitempty"`
	Branch        string `json:"branch,omitempty"`
	// BreakGlass overrides the L1 push-delivery redirect (see
	// repoDeliveryRedirect).
	BreakGlass FlexBool `json:"breakGlass,omitempty"`
	// AppVersion, when set, skips source resolution. "latest" is the R2
	// in-place recovery for a never-activated buildFromGit service (docs/
	// spec-workflows.md §8 R2): the target's newest (DEPLOY_FAILED)
	// appVersion is re-deployed. Any other value is a specific appVersion
	// id: the GF-8 rollback (§12.6) — that recorded appVersion is
	// re-activated, which only succeeds when it is currently BACKUP.
	AppVersion string `json:"appVersion,omitempty"`
	// SHA, when set, deploys the EXACT git commit instead of the current
	// working tree: resolved via `git rev-parse`, its tree extracted into
	// a temp dir outside workingDir, and pushed with --version-name. On
	// success, records the revision in the deploy attempt. docs/spec-workflows.md §4.9.
	SHA string `json:"sha,omitempty"`
}

func deployLocalInputSchema() *jsonschema.Schema {
	return objectSchema(map[string]*jsonschema.Schema{
		"targetService": {Type: "string", Description: "Hostname of the Zerops service to deploy to."},
		"setup":         {Type: "string", Description: "zerops.yaml setup block name (a `setup:` key under `zerops:`). Omit when there is one setup, or one whose name matches the target hostname/role — the deploy resolves it. Pass explicitly when multiple setups exist and none matches; on a mismatch the deploy returns the available setup names to choose from."},
		"workingDir":    {Type: "string", Description: "Local path to push from. Default: current directory."},
		"strategy":      {Type: "string", Description: "Deploy strategy. Omit for default push (zerops build from the working directory). Set to 'git-push' to push committed code from your local git repo to the configured origin remote — ZCP invokes your own git, no GIT_TOKEN needed."},
		"remoteUrl":     {Type: "string", Description: "Git remote URL (HTTPS). Optional for strategy=git-push — used only when origin isn't already configured in the local repo; otherwise the existing origin is reused."},
		"branch":        {Type: "string", Description: "Git branch for strategy=git-push. Default: current HEAD branch."},
		"breakGlass":    {Type: "boolean", Description: "Override for the push-delivery redirect: a pair with git-push configured delivers via push (the repo is the source of truth); a direct deploy is refused with the recommended push call unless breakGlass=true. Reserve for fundamental reasons (git host outage, recovery)."},
		"appVersion":    {Type: "string", Description: "'latest' re-deploys the newest built artifact in place (recovery). An appVersion id of the target re-activates that BACKUP artifact without a build (rollback, ~1 min) — read candidates from zerops_events or the status rollback block, never a probed id."},
		"sha":           {Type: "string", Description: "Deploy this exact git commit instead of the working tree. Returns the resolved sha and deployed appVersionId."},
	}, "targetService")
}

// RegisterDeployLocal registers the zerops_deploy tool for local mode.
// Uses zcli push instead of SSH to deploy code from the user's machine.
// httpClient drives the post-success subdomain auto-enable hook — on first
// deploy for eligible modes (dev/stage/simple/standard/local-stage) the
// handler calls ops.Subdomain and waits for L7 readiness via
// ops.WaitHTTPReady before returning.
func RegisterDeployLocal(
	srv *mcp.Server,
	client platform.Client,
	httpClient ops.HTTPDoer,
	projectID string,
	authInfo *auth.Info,
	logFetcher platform.LogFetcher,
	stateDir string,
	engine *workflow.Engine,
	recipeProbe RecipeSessionProbe,
) {
	addFollowedTool(srv, &mcp.Tool{
		Name: "zerops_deploy",
		Description: "Push local code to Zerops — blocks until build completes. " +
			"Requires zerops.yaml and zcli installed. " +
			"Set targetService to the Zerops service hostname. " +
			"Channel-blocking: this call holds the MCP STDIO channel for the duration of the build " +
			"(typically 60–120s). Do NOT issue other zerops_* calls in the same response — they will " +
			"return `Not connected` (an MCP transport error, not a platform rejection). Serialize all deploys.",
		InputSchema: deployLocalInputSchema(),
		Annotations: &mcp.ToolAnnotations{
			Title:           "Deploy code to a service",
			DestructiveHint: boolPtr(true),
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest, input DeployLocalInput) (*mcp.CallToolResult, any, error) {
		// R2 in-place recovery (docs/spec-workflows.md §8 R2): appVersion
		// redeploy has no source to resolve — dispatch BEFORE strategy
		// validation and the adoption gate, both of which assume a local
		// source directory.
		if input.AppVersion != "" {
			if blocked := validateAppVersionParam(input.AppVersion); blocked != nil {
				return blocked, nil, nil
			}
			// A non-"latest" value is an appVersion id: rollback
			// (docs/spec-workflows.md §12.6 GF-8), not the R2 newest-only
			// recovery below.
			if input.AppVersion != appVersionLatest {
				result, blocked := runAppVersionRollback(ctx, client, projectID, stateDir, input.TargetService, input.AppVersion, "local")
				if blocked != nil {
					return blocked, nil, nil
				}
				return jsonResult(deployLocalResponse{
					DeployResult:     result,
					WorkSessionState: sessionAnnotations(stateDir),
					Envelope:         freshEnvelope(ctx, stateDir, client, projectID, runtime.Info{}),
				}), nil, nil
			}
			result, blocked := runAppVersionRedeploy(ctx, client, httpClient, projectID, stateDir, input.TargetService, input.Setup, "local")
			if blocked != nil {
				return blocked, nil, nil
			}
			return jsonResult(deployLocalResponse{
				DeployResult:     result,
				WorkSessionState: sessionAnnotations(stateDir),
				Envelope:         freshEnvelope(ctx, stateDir, client, projectID, runtime.Info{}),
			}), nil, nil
		}

		// Strategy validation. "manual" is a ServiceMeta declaration only —
		// calling zerops_deploy on a manual-strategy service is a contradiction
		// ZCP refuses to resolve silently.
		if err := validateDeployStrategyParam(input.Strategy); err != nil {
			return convertError(err, WithRecoveryStatus()), nil, nil
		}

		// Gate: target must be adopted by ZCP. Recipe-authoring sessions
		// whose Plan owns the host bypass adoption — see requireAdoption
		// for the exemption rationale.
		// deploy_local always runs in local env — pass a zero-value
		// runtime.Info to surface the adopt-local recovery hint.
		// A pool target is never adopted, so it is not asked to be (DP-7);
		// the project is listed only to tell one, once the gate refuses.
		listServices, listedServices := lazyDeployListing(ctx, client, projectID)
		if blocked := requireDeployAdoption(stateDir, runtime.Info{}, recipeProbe, listServices, input.TargetService); blocked != nil {
			return blocked, nil, nil
		}

		// Local-only projects have no Zerops-side deploy target — reject
		// push-dev (which needs a service to zcli-push into) and point the
		// user at either linking a stage or using git-push.
		// L1 terminal-act rule — same redirect as the container deploy.
		if redirect := repoDeliveryRedirect(stateDir, input.TargetService, input.Strategy, input.BreakGlass.Bool()); redirect != nil {
			return redirect, nil, nil
		}

		if err := checkLocalOnlyGate(stateDir, input.TargetService, input.Strategy); err != nil {
			return convertError(err, WithRecoveryStatus()), nil, nil
		}

		// Route: git-push dispatches to the user's own local git; no Zerops
		// build is triggered from our side.
		if input.Strategy == deployStrategyGitPush {
			return handleLocalGitPush(ctx, client, projectID, *authInfo, input, stateDir), nil, nil
		}

		// Pre-flight validation (harness). v8.85 — pre-flight echoes the
		// effective setup so zcli always invokes with --setup=<resolved>.
		//
		// Local mode: yaml lives at the project root (the user's working
		// directory), so sourceHostname is empty — there are no per-service
		// SSHFS mounts on a developer's local box.
		resolved, pfResult, pfErr := deployPreFlight(ctx, client, projectID, stateDir, "", input.TargetService, input.Setup, input.WorkingDir, true)
		if pfErr != nil {
			var blocker *workflow.ErrRequiresSetupInput
			if errors.As(pfErr, &blocker) {
				return jsonResult(buildRequiresSetupInputResponse(input.TargetService, blocker)), nil, nil
			}
			return convertError(platform.NewPlatformError(
				platform.ErrInvalidParameter,
				fmt.Sprintf("Pre-flight validation error: %v", pfErr),
				"Check zerops.yaml and service configuration"),
				WithRecoveryStatus()), nil, nil
		}
		if pfResult != nil && !pfResult.Passed {
			return convertError(
				platform.NewPlatformError(platform.ErrPreflightFailed, pfResult.Summary, ""),
				WithChecks("preflight", pfResult.Checks),
				WithRecoveryStatus(),
			), nil, nil
		}
		if resolved.setup != "" {
			input.Setup = resolved.setup
		}

		// Strategy on the local deploy path is "zcli" (zcli push from the
		// developer's machine). The local-env git-push branch lives in
		// deploy_local_git.go and records its own attempt with
		// `Strategy: "git-push"`.
		attempt := workflow.DeployAttempt{
			AttemptedAt: time.Now().UTC().Format(time.RFC3339),
			Setup:       input.Setup,
			Strategy:    deployStrategyZCLILabel,
		}

		result, err := ops.DeployLocalFromListing(ctx, client, projectID, *authInfo, listedServices(),
			input.TargetService, input.Setup, input.WorkingDir, input.SHA)
		if err != nil {
			attempt.Error = err.Error()
			// Local push failed before reaching the platform — transport-
			// layer error (e.g. zcli auth, connection).
			classification := classifyTransportError(err, deployStrategyZCLILabel, "")
			if classification != nil {
				attempt.FailureClass = classification.Category
			} else {
				attempt.FailureClass = topology.FailureClassNetwork
			}
			_ = workflow.RecordDeployAttempt(stateDir, input.TargetService, attempt)
			return convertError(err, WithRecoveryStatus(), WithFailureClassification(classification)), nil, nil
		}

		onProgress := buildProgressCallback(ctx, req)
		ctx = deployFollowUpContext(ctx)
		steps := deployLocalSteps{Target: input.TargetService, WorkingDir: input.WorkingDir, Attempt: attempt}
		var kept *keptCall
		steps.Deploy = result.Keep(func(deploy ops.KeptDeploy) {
			steps.Deploy = deploy
			kept.noteSteps(steps)
		})
		kept = keepCall(ctx, keptDeployLocal, steps)
		defer kept.over(ctx)
		return finishDeployLocal(ctx, client, httpClient, logFetcher, projectID, stateDir, steps, false, onProgress), nil, nil
	})
}

// keptDeployLocal is the tool of a kept local deploy's record.
const keptDeployLocal = "zerops_deploy-local"

// deployLocalSteps is a local deploy once its push ran: what following its
// build and the steps after it need.
type deployLocalSteps struct {
	Deploy     ops.KeptDeploy         `json:"deploy"`
	Target     string                 `json:"target"`
	WorkingDir string                 `json:"workingDir,omitempty"`
	Attempt    workflow.DeployAttempt `json:"attempt"`
}

// finishDeployLocal is settleLocalDeploy and the call's answer; takenUp is a
// deploy another zcp began.
func finishDeployLocal(ctx context.Context, client platform.Client, httpClient ops.HTTPDoer, logFetcher platform.LogFetcher, projectID, stateDir string, steps deployLocalSteps, takenUp bool, onProgress ops.ProgressCallback) *mcp.CallToolResult {
	settleLocalDeploy(ctx, client, httpClient, logFetcher, onProgress, projectID, stateDir, steps, takenUp)

	// deploy_local always runs on a developer box, so the envelope's
	// environment derives from a zero-value runtime.Info.
	return jsonResult(deployLocalResponse{
		DeployResult:     steps.Deploy.Result,
		WorkSessionState: sessionAnnotations(stateDir),
		Envelope:         freshEnvelope(ctx, stateDir, client, projectID, runtime.Info{}),
	})
}

// settleLocalDeploy follows a triggered local push to its end and applies its
// post-deploy steps — split out of RegisterDeployLocal's closure to keep it
// under the maintainability-index ceiling: a deploy to a pool says it reaches
// only the containers the pool creates later and decides no public access on
// it (docs/spec-workflows.md §8 DP-7), the break-glass warning, public access,
// and the recorded deploy attempt.
func settleLocalDeploy(
	ctx context.Context,
	client platform.Client,
	httpClient ops.HTTPDoer,
	logFetcher platform.LogFetcher,
	onProgress ops.ProgressCallback,
	projectID, stateDir string,
	steps deployLocalSteps,
	takenUp bool,
) {
	result, target, workingDir, attempt := steps.Deploy.Result, steps.Target, steps.WorkingDir, steps.Attempt
	pollDeployBuild(ctx, client, projectID, result, onProgress, logFetcher, nil, stateDir, "")
	toPool := result.ReachesNewContainersOnly
	if toPool {
		sayPoolImageOnly(result, target, "")
	}

	// L1 break-glass aftermath: a direct deploy on a push-delivering
	// pair that shipped what the repo lacks leaves the container ahead of
	// it — flag the standing reconcile push (spec-git-delivery-target §1.1).
	if result.Status == platform.BuildStatusDeployed && !toPool {
		if warn := repoDeliveryDivergenceWarning(ctx, stateDir, target, localShipped(workingDir, result)); warn != "" {
			result.Warnings = append(result.Warnings, warn)
		}
	}

	switch {
	case result.Status == platform.BuildStatusDeployed && toPool:
		// The pool is no app runtime (PS-1/PS-2): no public access is
		// decided on it.
		attempt.SucceededAt = time.Now().UTC().Format(time.RFC3339)
	case result.Status == platform.BuildStatusDeployed:
		attempt.SucceededAt = time.Now().UTC().Format(time.RFC3339)
		ensurePublicAccess(ctx, client, httpClient, projectID, stateDir, target, result)
	case result.EndUnknown():
		// In-flight (B23): build still running at poll timeout, not failed.
		attempt.Error = deployBuildInFlightMsg
	default:
		attempt.Error = fmt.Sprintf("deploy status %s", result.Status)
		attempt.FailureClass = classifyDeployStatus(result.Status)
	}
	recordEndedDeploy(stateDir, target, attempt, result, takenUp)
}

// recordEndedDeploy records what a followed deploy came to in the work
// session. One another zcp began belongs to that zcp's session, which ended
// with it: only the first-deploy mark, which outlives sessions, is kept.
func recordEndedDeploy(stateDir, target string, attempt workflow.DeployAttempt, result *ops.DeployResult, takenUp bool) {
	attempt.SHA = result.SHA
	attempt.AppVersionID = result.AppVersionID
	attempt.Dirty = result.Dirty
	if !takenUp {
		_ = workflow.RecordDeployAttempt(stateDir, target, attempt)
	} else if attempt.SucceededAt != "" {
		_, _, _ = workflow.RecordExternalDeploy(stateDir, target)
	}
}

// deployLocalResponse wraps the local-mode deploy result with the
// structured WorkSessionState lifecycle signal (F5 closure). The agent
// reads .workSessionState.status to know whether the deploy landed
// inside an open session, on an auto-closed one (typically the deploy
// that COMPLETED the session), or with no session tracking at all.
type deployLocalResponse struct {
	*ops.DeployResult
	WorkSessionState *WorkSessionState `json:"workSessionState,omitempty"`
	// Envelope is the post-mutation lifecycle state (docs/spec-mate.md §1.3).
	// Absent when its computation failed — the rest of the response is
	// unaffected.
	Envelope *workflow.StateEnvelope `json:"envelope,omitempty"`
}

// WorkSessionState is the lifecycle signal returned alongside every
// deploy/verify response. Pre-fix sessionAnnotations collapsed every non-open state
// onto one constant warning, so the agent could not distinguish "session
// never opened" from "session auto-closed seconds ago" — the auto-close
// timestamp + reason were on disk but discarded at the tool boundary.
//
// Status field is the canonical lifecycle vocabulary mirrored from the
// envelope's `develop-closed-auto` semantics:
//
//   - "open" — an active develop session is tracking this deploy.
//   - "auto-closed" — the session reached scope-all-green and ZCP closed
//     it; the agent was iterating against a session that just terminated.
//   - "none" — no session ever opened (or it was deleted/garbage-collected).
//
// ClosedAt + CloseReason populate only on "auto-closed". Progress
// populates only on "open" — the per-call snapshot of how close auto-
// close is to firing.
//
// Note carries a human-readable summary of the same data so a stringly
// rendering of the response (e.g. RenderStatus or a CLI dump) keeps the
// signal even without structured field access.
type WorkSessionState struct {
	Status      string                      `json:"status"` // "open" | "auto-closed" | "none"
	ClosedAt    string                      `json:"closedAt,omitempty"`
	CloseReason string                      `json:"closeReason,omitempty"`
	Note        string                      `json:"note,omitempty"`
	Progress    *workflow.AutoCloseProgress `json:"progress,omitempty"`
}

const sessionStatusNone = "none"

// sessionAnnotations loads the current-PID work session once and derives
// the structured lifecycle state for the deploy response. A single disk
// read serves all response annotations.
//
// Distinguishes open / auto-closed / none so the agent doesn't have to
// round-trip through `action="status"` to learn that a session
// terminated mid-iteration. Mirrors the envelope's `develop-closed-auto`
// signal so the same lifecycle vocabulary surfaces at every boundary.
//
// Close state is DERIVED, not stamped: DeriveCloseState computes auto-complete
// from the gate (or returns a persisted explicit / iteration-cap close), so the
// annotation agrees with the envelope phase + summary at every response surface
// WITHOUT a lazy stamp. The trigger-vs-state asymmetry the old MaybeFireAutoClose
// papered over is gone — there is no event to fire, the state is recomputed.
//
// The annotation is derived only from the local work session.
func sessionAnnotations(stateDir string) *WorkSessionState {
	return sessionAnnotationsForRuntime(stateDir, runtime.Info{})
}

func sessionAnnotationsForRuntime(stateDir string, rt runtime.Info) *WorkSessionState {
	state := readSessionAnnotations(stateDir, rt)
	if rt.MateEnabled && state.Status == sessionStatusNone {
		// A Mate's work needs no develop session: its copies and the handover carry it.
		state.Note = mateStageRule
	}
	return state
}

func readSessionAnnotations(stateDir string, rt runtime.Info) *WorkSessionState {
	ws, err := workflow.CurrentWorkSession(stateDir)
	if err != nil || ws == nil {
		return &WorkSessionState{
			Status: sessionStatusNone,
			Note:   noActiveSessionNote,
		}
	}
	if closed, closedAt, reason := workflow.DeriveCloseState(stateDir, ws); closed {
		note := closedSessionNote(closedAt, reason)
		if sessionHandsOverAChange(stateDir, ws, rt) {
			note += " " + hqHandoffNote(mergeGuidanceOf(hqIdentity(rt).ReadMate(hq.MatePartApp)))
		}
		return &WorkSessionState{
			Status:      "auto-closed",
			ClosedAt:    closedAt,
			CloseReason: reason,
			Note:        note,
		}
	}
	progress := workflow.AutoCloseProgressOf(stateDir, ws)
	note := ""
	if progress != nil && progress.Status == workflow.AutoCloseGated && progress.Ready == progress.Total && progress.Reason != "" {
		note = fmt.Sprintf("Scope is green but auto-close is OFF: %s", progress.Reason)
	}
	return &WorkSessionState{
		Status:   "open",
		Note:     note,
		Progress: progress,
	}
}

// sessionHandsOverAChange reports whether the session deployed a pair's stage
// and the change ledger still keeps a change in that pair's repository.
func sessionHandsOverAChange(stateDir string, ws *workflow.WorkSession, rt runtime.Info) bool {
	if rt.MateEnabled {
		return false
	}
	var changes []workflow.HQChange
	read := false
	for _, host := range ws.Services {
		if !workflow.HasSuccessfulDeployFor(ws, host) {
			continue
		}
		meta, err := workflow.FindServiceMeta(stateDir, host)
		if err != nil || meta == nil || !isStageOf(meta, host) || !hqPairWired(meta) {
			continue
		}
		if !read {
			changes, read = hqChanges(stateDir), true
		}
		if len(changesIn(changes, meta.HQ.AppID, meta.HQ.Repo)) > 0 {
			return true
		}
	}
	return false
}

// hqHandoffNote points the person to Review, or to the merge request when
// the application limits who may merge.
func hqHandoffNote(guide mergeGuidance) string {
	var change string
	switch {
	case guide.limited:
		change = "the change, by its link."
	case !guide.known:
		change = "the change to review, by its link, and that they can press Review to look it over."
	default:
		change = "the change to review, by its link, and that they can press Review to look it over and merge it."
	}
	return "In your closing message tell the person: " + change + guide.note() + " Production setup belongs to the project's card; Mate shows the available release actions. Once Mate has told you production runs a release, that address is the app: give it for anything real, and yours only as their preview."
}

const autoCompleteSessionNote = "All declared services deployed + verified — scope is green. Keep deploying into this session for more changes (nothing is lost). Call zerops_workflow action=\"close\" workflow=\"develop\" when this task is done, or action=\"start\" to begin a different task."

func closedSessionNote(closedAt, reason string) string {
	if reason == workflow.CloseReasonAutoComplete {
		return autoCompleteSessionNote
	}
	return fmt.Sprintf("Develop session lifecycle marker at %s (reason: %s). Keep deploying into this session for more changes if this task is still active (nothing is lost). Call zerops_workflow action=\"close\" workflow=\"develop\" when this task is done, or action=\"start\" to begin a different task.", closedAt, reason)
}

const mateStageRule = `In a Mate, zcp alone deploys a part's stage, which runs only main, and a change's previews, which it builds when the person accepts the change: people try your work on the lease's dev server before that. Keep any instruction to leave deployment to the person during a repair.`

const noActiveSessionNote = "No active develop session — deploy not tracked. Start one via zerops_workflow action=\"start\" workflow=\"develop\" intent=\"...\" scope=[...] to pick up auto-close + verify tracking."

// attachWorkSessionState writes the canonical lifecycle annotation into
// the response body. Used by handlers whose response shape is a
// map[string]any (close-mode, git-push-setup, build-integration) to
// match the WorkSessionState field that typed-struct responses
// (deploy_*, verify) already carry. Spec §1.3 invariant: every state
// transition is observable in the next MCP response — uniform shape
// across mutation handlers means the agent reads one lifecycle signal,
// not three different ones.
func attachWorkSessionState(body map[string]any, stateDir string) map[string]any {
	return attachWorkSessionStateForRuntime(body, stateDir, runtime.Info{})
}

func attachWorkSessionStateForRuntime(body map[string]any, stateDir string, rt runtime.Info) map[string]any {
	if state := sessionAnnotationsForRuntime(stateDir, rt); state != nil {
		body["workSessionState"] = state
	}
	return body
}
