package tools

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// deployFollowUpContext frees a started deploy from its caller: the build poll
// and every step after it (public access, supervisor, attempt record) run on a
// context that outlives the tool call, so a caller that drops mid-build
// (client tool-call timeout, closed connection) still leaves a stage with its
// subdomain and a recorded deploy. The poll's own timeout bounds the work.
func deployFollowUpContext(ctx context.Context) context.Context {
	return context.WithoutCancel(ctx)
}

const buildContainerSource = "build_container"

// pollDeployBuild polls build status after deploy trigger and updates result in-place.
// sshDeployer can be nil (local mode) — WaitSSHReady is skipped when nil.
// stateDir is used to resolve ServiceMeta for the target so the post-success
// next-action pointer can branch on (mode, runtimeClass) — empty stateDir
// is acceptable (recipe-authoring scaffolds, freshly-imported services
// without a bootstrap session); next_actions falls back to generic
// `zerops_verify` guidance in that path. configFile is the repo's config
// file name the failure classification's text names ("" keeps it).
func pollDeployBuild(
	ctx context.Context,
	client platform.Client,
	projectID string,
	result *ops.DeployResult,
	onProgress ops.ProgressCallback,
	logFetcher platform.LogFetcher,
	sshDeployer ops.SSHDeployer,
	stateDir, configFile string,
) {
	if result.TargetServiceID == "" {
		return
	}

	event, err := ops.PollBuild(ctx, client, result, onProgress)
	var pushEnded *ops.PushEndedError
	if errors.As(err, &pushEnded) {
		// zcli's own exit, before Zerops showed a build: the deploy failed
		// with zcli's words (BW-PUSH-END).
		result.Status = deployStatusPushFailed
		result.FailedPhase = "push"
		result.Message = pushEnded.Error()
		result.Suggestion = "Zerops showed no build of this deploy: fix what zcli names and deploy again. When zcli says Zerops did not answer, read zerops_events first: a build of this version may still start."
		result.NextActions = result.Suggestion
		if event != nil {
			result.AppVersionID = event.ID
			result.BuildStatus = event.Status
		}
		return
	}
	if err != nil {
		// Timeout, cancellation or a refused read — keep the BUILD_TRIGGERED status,
		// naming the build that runs on so the client follows it.
		result.TimedOut = true
		build := "the build of this deploy"
		if event != nil {
			result.AppVersionID = event.ID
			result.BuildStatus = event.Status
			build += " (app version " + event.ID + ")"
		}
		if cut := waitCutBy(ctx, err, build, fmt.Sprintf(`zerops_process action="wait" service=%q`, result.TargetService)); cut.Refused != "" {
			result.Warnings = append(result.Warnings, cut.Refused)
		}
		return
	}

	result.AppVersionID = event.ID
	result.BuildStatus = event.Status
	result.BuildDuration = calcBuildDuration(event)

	if event.Status == platform.AppVersionStatusActive {
		result.Status = platform.BuildStatusDeployed
		result.MonitorHint = ""
		// Post-deploy message is runtime-class-agnostic and strategy-agnostic
		// (invariant DS-01, plans/dev-server-canonical-primitive.md):
		// reports only what the platform told us, no liveness claims, no
		// next-tool pointer. The next-tool pointer is OWNED exclusively by
		// `result.NextActions` (set below via deploySuccessNextActions,
		// which IS mode-aware: deferred-start runtimes are pointed at
		// dev_server start first; everything else at the verify tool).
		// The Message previously trailed a verify-tool pointer — that hint
		// contradicted NextActions on dev-mode dynamic runtimes and
		// produced the verify-before-dev-server 502 trap seen in 10+ eval
		// runs across the 20260517-20260519 suite. Single source of truth
		// for next-tool now lives on NextActions; pinned by
		// TestDeployPostMessageHonesty.
		// A dirty working tree is recorded as HEAD plus uncommitted changes.
		// Deploy history is held in ZCP attempts, never in git tags.
		switch {
		case result.SHA != "" && result.Dirty:
			// A dirty working-tree deploy never claims "deployed commit
			// X" — that implies exactly X's tree shipped, which a dirty
			// tree contradicts (docs/spec-workflows.md §4.9).
			result.Message = fmt.Sprintf("recorded: HEAD %s + uncommitted changes → %s (appVersion %s)",
				shortSHA(result.SHA), result.TargetService, event.ID)
		case result.SHA != "":
			result.Message = fmt.Sprintf("deployed %s → %s (appVersion %s)",
				shortSHA(result.SHA), result.TargetService, event.ID)
		default:
			result.Message = fmt.Sprintf("Successfully deployed to %s.", result.TargetService)
		}
		if result.SourceService == result.TargetService {
			// Strategy-agnostic fact: a self-deploy replaces the container,
			// which drops any prior SSH sessions. Agents holding open sessions
			// from before the deploy need to reconnect. Appended after every
			// message shape — under GLC-1/2 a container self-deploy always
			// has a repo, so SHA is set and the default branch never runs.
			result.Message += " New container replaced old — prior SSH sessions are gone."
		}
		mode, class := resolveDeployTargetTopology(stateDir, result.TargetService, result.TargetServiceType)
		result.NextActions = deploySuccessNextActions(result, mode, class)
		// Fetch build warnings/errors even on success (best-effort).
		// Surfaces issues like silent build failures, missing deployFiles output.
		if logFetcher != nil {
			// Limit=100: client-side tag filter is already scoping to this
			// build; 100 is comfortable headroom for chatty builds.
			buildWarnings := ops.FetchBuildWarnings(ctx, client, logFetcher, projectID, event, 100)
			if len(buildWarnings) > 0 {
				result.BuildLogs = buildWarnings
				result.BuildLogsSource = buildContainerSource
			}
		}
		if sshDeployer != nil {
			if err := ops.WaitSSHReady(ctx, sshDeployer, result.TargetService); err != nil {
				result.Warnings = append(result.Warnings,
					fmt.Sprintf("Deployed, but %s", err.Error()))
			} else {
				result.SSHReady = true
				root := ""
				if meta, _ := workflow.FindServiceMeta(stateDir, result.TargetService); meta != nil {
					root = meta.WorkingDirFor(result.TargetService)
				}
				result.NextActions = deployNextActionsFor(ctx, sshDeployer, root, result, mode, class)
			}
		}
	} else {
		// Any non-ACTIVE status is a failure — preserve actual API status.
		result.Status = event.Status
		result.FailedPhase = failedPhaseForStatus(event.Status)
		if logFetcher != nil {
			// Fetch logs from the right container based on failure phase.
			// BUILD_FAILED + PREPARING_RUNTIME_FAILED: the build's log has the
			// stderr (the prepare phase logs under the build's tag).
			// DEPLOY_FAILED: runtime container has the initCommand stderr.
			switch event.Status {
			case platform.BuildStatusDeployFailed:
				// Anchor the runtime log fetch to the current container's
				// creation so stale crashes from a previous deploy's
				// container do not bleed in.
				creation := containerCreationAnchor(event)
				result.RuntimeLogs = ops.FetchRuntimeLogs(ctx, client, logFetcher, projectID, result.TargetServiceID, creation, 50)
				if len(result.RuntimeLogs) > 0 {
					result.RuntimeLogsSource = "runtime_container"
				}
			default:
				result.BuildLogs = ops.FetchBuildLogs(ctx, client, logFetcher, projectID, event, 50)
				if len(result.BuildLogs) > 0 {
					result.BuildLogsSource = buildContainerSource
				}
			}
		}
		hasLogs := len(result.BuildLogs) > 0 || len(result.RuntimeLogs) > 0
		// Classifier reads phase + logs and emits the structured guidance.
		// It is the SINGLE OWNER of deploy-failure guidance (P7) — agents read
		// failureClassification FIRST (ticket E2). Best-effort: nil only when no
		// phase maps (e.g. CANCELED). buildLogs / runtimeLogs / failedPhase
		// remain on the response for diagnostic depth — classification is the
		// hint, not a replacement.
		phase := ops.FailurePhaseFromStatus(event.Status)
		if phase != "" {
			result.FailureClassification = ops.ClassifyDeployFailure(ops.FailureInput{
				Phase:       phase,
				Status:      event.Status,
				Strategy:    "", // strategy already drove which deploy path got us here; classifier only needs it for transport
				BuildLogs:   result.BuildLogs,
				RuntimeLogs: result.RuntimeLogs,
				ConfigFile:  configFile,
			})
		}
		// Suggestion / NextActions are sourced from the classifier owner when
		// it produced a classification, so the three response fields never
		// diverge (the buildLogs-contradiction class, eval 20260505-151844).
		// The hand-authored fallback covers only the no-classification case
		// (CANCELED / unknown status — no phase, hence no baseline).
		if result.FailureClassification != nil && result.FailureClassification.SuggestedAction != "" {
			result.Suggestion = result.FailureClassification.SuggestedAction
			result.NextActions = result.FailureClassification.SuggestedAction
		} else {
			result.Suggestion = deploySuggestionForStatus(event.Status, hasLogs)
			result.NextActions = deployNextActionForStatus(event.Status, hasLogs)
		}
	}
}

// deployStatusPushFailed is a deploy whose zcli push failed after its upload
// and before Zerops showed its build.
const deployStatusPushFailed = "PUSH_FAILED"

// platformBuildToken is the Zerops platform's canonical "build" identifier —
// the same wire string surfaces as a failure-PHASE id (here), a timeline
// event-TYPE (workflow_record_deploy.go), and a zerops.yaml setup-block KEY
// (launch_prod_setup_derive.go). One token, three reader contexts; kept as a
// single const so goconst sees one owner rather than three drifting literals.
const platformBuildToken = "build"

// failedPhaseForStatus maps app version status to a short phase identifier.
func failedPhaseForStatus(status string) string {
	switch status {
	case platform.BuildStatusBuildFailed:
		return platformBuildToken
	case platform.BuildStatusPreparingRuntimeFail:
		return "prepare"
	case platform.BuildStatusDeployFailed:
		return "init"
	}
	return ""
}

// containerCreationAnchor returns the Since anchor for a version's runtime
// log: Build.ContainerCreationStart, else Build.PipelineStart. Both come
// before the version's container logs anything. The pipeline's end
// (PipelineFinish, PipelineFailed) never does: a deploy that failed ends its
// pipeline after its container ran, so every line it logged lies before it.
//
// Zero time means no anchor available; the caller receives unanchored
// (best-effort) runtime logs rather than an error.
func containerCreationAnchor(event *platform.AppVersionEvent) time.Time {
	if event == nil || event.Build == nil {
		return time.Time{}
	}
	for _, raw := range []*string{
		event.Build.ContainerCreationStart,
		event.Build.PipelineStart,
	} {
		if raw == nil {
			continue
		}
		if t, err := time.Parse(time.RFC3339, *raw); err == nil {
			return t
		}
	}
	return time.Time{}
}

// calcBuildDuration computes the build pipeline duration from event build info.
func calcBuildDuration(event *platform.AppVersionEvent) string {
	if event.Build == nil || event.Build.PipelineStart == nil {
		return ""
	}
	start, err := time.Parse(time.RFC3339, *event.Build.PipelineStart)
	if err != nil {
		return ""
	}
	var endStr string
	switch {
	case event.Build.PipelineFinish != nil:
		endStr = *event.Build.PipelineFinish
	case event.Build.PipelineFailed != nil:
		endStr = *event.Build.PipelineFailed
	default:
		return ""
	}
	end, err := time.Parse(time.RFC3339, endStr)
	if err != nil {
		return ""
	}
	return end.Sub(start).Truncate(time.Second).String()
}

// resolveDeployTargetTopology returns (mode, runtimeClass) for the
// deploy target by reading ServiceMeta from stateDir + classifying the
// platform service type. Empty values when meta is absent (recipe
// authoring, fresh imports without a bootstrap session) — callers
// branch on these so the empty-meta path falls through to a generic
// next-action pointer rather than asserting incorrect topology.
//
// Mode is target-relative via ServiceMeta.ModeFor — for a standard
// pair (m.Mode = ModeStandard, m.Stages populated), a deploy
// targeting the stage hostname projects as ModeStage even though the
// pair meta carries ModeStandard. Reading m.Mode directly here would
// read the dev-half's deferred-start semantics onto the stage runtime
// (which runs run.start), and the post-deploy next-action handler
// would emit a "start dev server" hint on a runtime where that tool
// doesn't apply. Same shape applies to `deploy_subdomain.go::
// ensurePublicAccess` and `subdomain.go::skipDeferredStartProbe`,
// which now use ModeFor for the same reason.
func resolveDeployTargetTopology(stateDir, target, typeVersion string) (topology.Mode, topology.RuntimeClass) {
	if stateDir == "" || target == "" {
		return "", ""
	}
	meta, _ := workflow.FindServiceMeta(stateDir, target)
	if meta == nil {
		return "", ""
	}
	class := topology.RuntimeClassFor(typeVersion)
	return meta.ModeFor(target), class
}
