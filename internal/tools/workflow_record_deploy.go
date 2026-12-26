package tools

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

// recordDeployResult is the structured response of action="record-deploy".
//
// SubdomainAccessEnabled / SubdomainURL surface the result of the
// auto-enable side-effect (deploy-strategy decomposition Phase 7): when
// stamping FirstDeployedAt also unblocks subdomain auto-enable for an
// eligible mode, the response carries the L7 route activation outcome
// alongside the stamp confirmation. Warnings carries any non-fatal
// auto-enable / probe issues so the agent can recover without a
// separate zerops_subdomain round-trip.
//
// WorkSessionState mirrors the deploy/verify response shape (F5 closure):
// record-deploy mutates the per-PID Work Session by appending a synthetic
// successful DeployAttempt, so the response surfaces the session state
// post-mutation. The agent learns immediately whether this ack auto-closed
// the session (every scope service deployed+verified) without a separate
// status round-trip. nil when no session is open or the hostname is
// out-of-scope.
type recordDeployResult struct {
	Hostname               string            `json:"hostname"`
	Stamped                bool              `json:"stamped"`
	FirstDeployedAt        string            `json:"firstDeployedAt"`
	Build                  string            `json:"build,omitempty"` // the build recorded and when it was created
	Note                   string            `json:"note,omitempty"`
	SubdomainAccessEnabled bool              `json:"subdomainAccessEnabled,omitempty"`
	SubdomainURL           string            `json:"subdomainUrl,omitempty"`
	Warnings               []string          `json:"warnings,omitempty"`
	WorkSessionState       *WorkSessionState `json:"workSessionState,omitempty"`
}

// handleRecordDeploy bridges deploys that happened outside ZCP (zcli,
// CI/CD, custom platform calls, or async builds triggered by a prior
// zerops_deploy strategy="git-push") to MCP-tracked state by stamping
// the service meta's FirstDeployedAt. After this call the develop
// envelope reports Deployed=true for the host, develop atoms gated on
// `deployStates: [never-deployed]` (e.g. develop-record-external-deploy)
// stop firing, and the Plan moves on from "Deploy" guidance.
//
// Workflow-less by design: external deployers happen outside any session
// life-cycle. Idempotent — re-stamping is a no-op that returns the
// existing timestamp. Missing meta returns a non-error response noting
// the service is not yet bootstrapped/adopted (nothing to stamp).
//
// Work-session bridge: when a develop session is active for the
// hostname, record-deploy ALSO appends a synthetic successful
// DeployAttempt so the per-session Plan dispatch (needsDeploy /
// EvaluateAutoClose) moves on. Without this, the in-flight push attempt
// recorded by zerops_deploy strategy="git-push" stays as the LAST
// attempt and the Plan keeps emitting "Deploy" guidance even after the
// agent has acked the deploy. Out-of-scope hostnames silently no-op
// (workflow-less ack of a service outside the current scope).
//
// Phase 7 of the deploy-strategy decomposition: on successful stamp
// (stamped=true), call ensurePublicAccess so the L7 route lands
// alongside the deploy stamp — same auto-enable behaviour the in-tree
// deploy paths get on first deploy. Eligibility and idempotency are
// checked inside ensurePublicAccess; record-deploy stays a no-op
// at the platform layer when the subdomain is already enabled or the
// mode doesn't qualify (e.g. ModeLocalOnly).
//
// Required input: TargetService (the runtime hostname whose meta to stamp).
func handleRecordDeploy(
	ctx context.Context,
	client platform.Client,
	httpClient ops.HTTPDoer,
	projectID, stateDir string,
	input WorkflowInput,
	rt runtime.Info,
) (*mcp.CallToolResult, any, error) {
	if input.TargetService == "" {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			"action=\"record-deploy\" requires targetService",
			"Pass targetService=\"<hostname>\" — the runtime service whose external deploy you are acknowledging."), WithRecoveryStatus()), nil, nil
	}

	// Phase 4: redirect to build target. For a standard pair under
	// git-push, the agent pushed from the dev half but Zerops rebuilt the
	// stage half — record-deploy must stamp the build target (where the
	// deploy actually landed), not the push source. resolveBuildTargetForHost
	// returns the resolved hostname; auto-correct with a warning so the
	// agent learns the right hostname for next time. Simple/single-runtime
	// modes resolve to self → no redirect.
	originalTarget := input.TargetService
	buildHost, _ := resolveBuildTargetForHost(stateDir, input.TargetService)
	redirected := false
	if buildHost != "" && buildHost != input.TargetService {
		input.TargetService = buildHost
		redirected = true
	}

	// Build-status pre-flight: gate on the latest appVersion event being
	// ACTIVE before stamping or appending a synthetic deploy attempt to the
	// work session. Push transmits ≠ build lands; agents that ack too early
	// flip Deployed=true while the webhook/actions build is still running,
	// then verify against stale code and (worst case) auto-close against an
	// unfinished deploy. The atom layer (`develop-build-observe`) tells the
	// agent to wait for ACTIVE before calling record-deploy — this is the
	// defense-in-depth.
	//
	// F1 fix (round-3 audit): the gate ran ONLY when meta.FirstDeployedAt
	// was empty (first record-deploy on a never-stamped service). Iterating
	// agents who ran zerops_deploy strategy="git-push" repeatedly and acked
	// each push with record-deploy bypassed the gate after the first stamp,
	// allowing every subsequent ack to write a synthetic SucceededAt for a
	// build that may still be in flight. Drop the FirstDeployedAt condition
	// so the gate runs on EVERY record-deploy that has a meta to read.
	//
	// Skipped when client is nil (test/mock setup with no platform reach)
	// or when no meta exists yet (handled by the no-op response below).
	var judged platform.AppVersionEvent // the build this call judged
	if client != nil {
		meta, _ := workflow.FindServiceMeta(stateDir, input.TargetService)
		if meta != nil {
			var blocked *mcp.CallToolResult
			if judged, blocked = recordDeployBuildStatusGate(ctx, client, projectID, input.TargetService, lastPushTo(stateDir, input.TargetService)); blocked != nil {
				return blocked, nil, nil
			}
		}
	}

	stamped, firstAt, recordErr := workflow.RecordExternalDeploy(stateDir, input.TargetService)
	if recordErr != nil {
		return convertError(platform.NewPlatformError(
			platform.ErrPermissionDenied,
			"failed to record external deploy: "+recordErr.Error(),
			"Check ZCP state directory permissions; meta is written under .zcp/state/services/<hostname>.json."),
			WithRecoveryStatus()), nil, recordErr
	}

	resp := recordDeployResult{
		Hostname:        input.TargetService,
		Stamped:         stamped,
		FirstDeployedAt: firstAt,
	}
	if judged.ID != "" {
		resp.Build = buildCreated(judged)
	}
	switch {
	case firstAt == "" && !stamped:
		resp.Note = "no service meta found — service is not yet bootstrapped or adopted; record-deploy is a no-op"
	case stamped:
		resp.Note = "FirstDeployedAt freshly stamped — ServiceSnapshot.Deployed flips to true on next envelope build"
	default:
		resp.Note = "already stamped — no change"
	}
	if redirected {
		resp.Warnings = append(resp.Warnings,
			fmt.Sprintf("record-deploy: input targetService=%q is a push source; the deploy landed on build target %q. Stamping %q. Pass the build-target hostname directly next time.",
				originalTarget, input.TargetService, input.TargetService))
	}

	// Work-session bridge: append a synthetic successful DeployAttempt so
	// the per-session Plan dispatch reflects the ack. RecordDeployAttempt
	// returns ErrHostnameOutOfScope when the hostname isn't in the current
	// session's scope — that's a legitimate workflow-less ack of an
	// out-of-scope deploy; we ignore it. Other errors are best-effort
	// (record-deploy stays successful even if the work-session write
	// fails).
	if firstAt != "" {
		begun, landed := buildTimes(judged, time.Now())
		if ws, err := workflow.CurrentWorkSession(stateDir); err == nil && ws != nil && workflow.BegunBefore(ws, begun) {
			resp.Warnings = append(resp.Warnings,
				fmt.Sprintf("record-deploy: this build began before the open task (%s), so it does not count as the task's deploy. Deploy the task's own change.", ws.CreatedAt))
		}
		recordErr := workflow.RecordDeployAttempt(stateDir, input.TargetService, workflow.DeployAttempt{
			AttemptedAt:  begun,
			SucceededAt:  landed,
			Strategy:     "record-deploy",
			AppVersionID: judged.ID,
		})
		if recordErr != nil && !errors.Is(recordErr, workflow.ErrHostnameOutOfScope) {
			resp.Warnings = append(resp.Warnings,
				"record-deploy: meta stamp ok, work-session record-keeping failed: "+recordErr.Error())
		}
	}

	// Phase 7: auto-enable subdomain on a fresh stamp (matches the in-tree
	// deploy paths). ensurePublicAccess mutates a *ops.DeployResult,
	// so build a synthetic and copy fields back. Eligibility, idempotency,
	// and platform-side check-before-enable all live inside the helper.
	// Append (not replace) the helper's warnings so any earlier work-
	// session bridge warning above survives.
	if stamped && client != nil && httpClient != nil {
		dr := &ops.DeployResult{}
		ensurePublicAccess(ctx, client, httpClient, projectID, stateDir, input.TargetService, dr)
		resp.SubdomainAccessEnabled = dr.SubdomainAccessEnabled
		resp.SubdomainURL = dr.SubdomainURL
		resp.Warnings = append(resp.Warnings, dr.Warnings...)
	}

	resp.WorkSessionState = sessionAnnotationsForRuntime(stateDir, rt)

	// Typed output stays nil: Claude Code REPLACES the model-facing text
	// with structuredContent when the SDK marshals one (docs/spec-mate.md).
	return jsonResult(resp), nil, nil
}

// lastPushTo is when this session last pushed a repository whose build lands
// on buildHost, zero when it did not.
func lastPushTo(stateDir, buildHost string) time.Time {
	var last time.Time
	ws, err := workflow.CurrentWorkSession(stateDir)
	if err != nil || ws == nil {
		return last
	}
	for source, attempts := range ws.Deploys {
		meta, _ := workflow.FindServiceMeta(stateDir, source)
		if source != buildHost && !slices.Contains(deployBuildHosts(source, anticipatedBuilds(meta)), buildHost) {
			continue
		}
		for _, attempt := range attempts {
			at, err := time.Parse(time.RFC3339, attempt.AttemptedAt)
			if err == nil && attempt.Strategy == deployStrategyGitPush && (attempt.Error == "" || attempt.InFlight()) && at.After(last) {
				last = at
			}
		}
	}
	return last
}

// recordDeployBuildStatusGate reads the target service's newest build from
// its own version list and refuses the record-deploy when the build
// has not landed (status != ACTIVE), or is older than pushedAt: the push's
// own build has not appeared yet. Returns the build it let pass, or a
// CallToolResult ready for verbatim return.
//
// Status mapping:
//   - `ACTIVE`                                 → proceed (build landed)
//   - `BUILDING` / `DEPLOYING` / `PREPARING_*` → refuse, agent must wait
//   - `BUILD_FAILED` / `DEPLOY_FAILED` / `*_FAILED` / `CANCELED` → refuse
//   - no build of the service                  → refuse (nothing to record)
//
// A read Zerops did not answer refuses with the error.
func recordDeployBuildStatusGate(
	ctx context.Context,
	client platform.Client,
	projectID, targetService string, pushedAt time.Time,
) (platform.AppVersionEvent, *mcp.CallToolResult) {
	var latest, none platform.AppVersionEvent
	built := false
	service, err := ops.LookupService(ctx, client, projectID, targetService)
	if err == nil {
		latest, built, err = ops.NewestServiceBuild(ctx, client, service.ID)
	}
	if err != nil {
		return none, convertError(platform.NewPlatformError(
			platform.ErrPrerequisiteMissing,
			"record-deploy: the build of "+targetService+" could not be read: "+err.Error(),
			"Retry record-deploy, or call zerops_events to inspect the latest appVersion status."),
			WithRecoveryStatus())
	}
	if !built {
		return none, convertError(platform.NewPlatformError(
			platform.ErrPrerequisiteMissing,
			fmt.Sprintf("record-deploy: no build found for service %q — there is nothing to record yet", targetService),
			"Push first via zerops_deploy strategy=\"git-push\" (or wait for the external deployer to run), then poll zerops_events until appVersion shows Status=ACTIVE before calling record-deploy."),
			WithRecoveryStatus())
	}
	judged := buildCreated(latest)
	created, createdErr := time.Parse(time.RFC3339, latest.Created)
	switch {
	case createdErr == nil && created.Before(pushedAt):
		return none, convertError(platform.NewPlatformError(
			platform.ErrPrerequisiteMissing,
			fmt.Sprintf("record-deploy: the newest build of %s (%s, %s) is older than the push of %s: the build of that push has not appeared yet",
				targetService, judged, latest.Status, pushedAt.UTC().Format(time.RFC3339)),
			"Poll zerops_events serviceHostname=\""+targetService+"\" until a build created after the push reports Status=ACTIVE, then re-run record-deploy. If none appears, the push started no build: check the repository's integration."),
			WithRecoveryStatus())
	case latest.Status.Runs():
		return latest, nil
	case latest.Status.InProgress():
		return none, convertError(platform.NewPlatformError(
			platform.ErrPrerequisiteMissing,
			fmt.Sprintf("record-deploy: latest appVersion is still in flight (status=%s) — wait for ACTIVE before recording the deploy", latest.Status),
			"Poll zerops_events serviceHostname=\""+targetService+"\" until the topmost appVersion event reports Status=ACTIVE, then re-run record-deploy. Pushes transmit instantly; webhook/actions builds run for tens of seconds."),
			WithRecoveryStatus())
	case latest.Status.Failed(), latest.Status.Cancelled():
		return none, convertError(platform.NewPlatformError(
			platform.ErrPrerequisiteMissing,
			fmt.Sprintf("record-deploy: latest appVersion did not land successfully (status=%s) — there is no successful deploy to record", latest.Status),
			"Read the failing build/deploy event's `failureClass` + `failureCause` via zerops_events serviceHostname=\""+targetService+"\" for the cause (a failed build started no runtime process, so zerops_logs is empty), fix the issue, push again, and call record-deploy after the next build reaches Status=ACTIVE. NOTE: this may also be a stale event from a previous failed attempt — if you've just pushed again, poll zerops_events again until the new build event appears at the top before retrying."),
			WithRecoveryStatus())
	default:
		return none, convertError(platform.NewPlatformError(
			platform.ErrPrerequisiteMissing,
			fmt.Sprintf("record-deploy: unexpected appVersion status %q for service %q", latest.Status, targetService),
			"Inspect via zerops_events serviceHostname=\""+targetService+"\" — record-deploy only proceeds when the latest appVersion shows Status=ACTIVE."),
			WithRecoveryStatus())
	}
}

// buildTimes is when build began and landed, as the work session records them;
// now for a time Zerops does not name.
func buildTimes(build platform.AppVersionEvent, now time.Time) (begun, landed string) {
	first := func(times ...string) string {
		for _, at := range times {
			if t, err := time.Parse(time.RFC3339, at); err == nil {
				return t.UTC().Format(time.RFC3339)
			}
		}
		return now.UTC().Format(time.RFC3339)
	}
	finished := ""
	if build.Build != nil && build.Build.PipelineFinish != nil {
		finished = *build.Build.PipelineFinish
	}
	return first(build.Created), first(finished, build.LastUpdate, build.Created)
}

// buildCreated names a build by its version and when it was created.
func buildCreated(build platform.AppVersionEvent) string {
	return fmt.Sprintf("%s, created %s", build.ID, build.Created)
}
