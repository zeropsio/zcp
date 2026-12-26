package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/zeropsio/zcp/internal/deployend"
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

// FollowDeploy waits for the build of a sent deploy and tells in result how it
// ended. An empty configFile keeps the config file's usual name in the advice.
// A deploy to a pool reaches only the containers the pool creates later, so
// none is probed by the pool's hostname (docs/spec-workflows.md §8 DP-7, PS-3).
func (d KeptCallDeps) FollowDeploy(ctx context.Context, result *ops.DeployResult, configFile string, onProgress ops.ProgressCallback) {
	if result.TargetServiceID == "" {
		return
	}
	version, err := ops.PollBuild(ctx, d.Client, result, onProgress)
	var pushEnded *ops.PushEndedError
	switch {
	case errors.As(err, &pushEnded):
		// zcli's own exit, before Zerops showed a build (BW-PUSH-END).
		result.SetEnd(notSent(result.TargetService, pushEnded, "", configFile, pushEndedNext))
		result.Message = pushEnded.Error()
	case err != nil:
		result.SetEnd(deployend.Unseen(result.TargetService, version, refusedRead(ctx, err, "the build of this deploy"), time.Now()))
	case version.Status.Runs() && !version.PipelineFailed():
		result.BuildDuration = calcBuildDuration(version)
		result.SetEnd(deployend.Read(result.TargetService, version, deployend.Cause{}, time.Now()))
		d.tellRunning(ctx, result, version)
	default:
		result.BuildDuration = calcBuildDuration(version)
		d.tellFailedEnd(ctx, result, version, nil, configFile, 50)
	}
}

// pushEndedNext is the step after a push that zcli ended before a build showed.
const pushEndedNext = "Zerops showed no build of this deploy: fix what zcli names and deploy again. When zcli says Zerops did not answer, read zerops_events first: a build of this version may still start."

// notSent is the end of a deploy whose push err ended before a build; next is
// the step when the classifier has none of its own.
func notSent(target string, err error, strategy, configFile, next string) deployend.End {
	class := topology.FailureClassNetwork
	if c := classifyTransportError(err, strategy, configFile); c != nil {
		class = c.Category
		next = cmp.Or(next, c.SuggestedAction)
	}
	return deployend.NotSent(target, class, err.Error(), next, time.Now())
}

// refusedRead is why a wait on what could not read its end, "" when only its
// time ran out.
func refusedRead(ctx context.Context, err error, what string) string {
	return waitCutBy(ctx, err, what, "").Refused
}

// tellRunning writes into result that version runs on its target: only what
// Zerops told, with no claim that the app answers. The next tool is named by
// NextActions alone, because the message cannot tell a dev server that is
// still to be started from an app that runs (invariant DS-01).
func (d KeptCallDeps) tellRunning(ctx context.Context, result *ops.DeployResult, version *platform.AppVersionEvent) {
	switch {
	case result.SHA != "" && result.Dirty:
		// "deployed commit X" would claim exactly X's tree shipped
		// (docs/spec-workflows.md §4.9).
		result.Message = fmt.Sprintf("recorded: HEAD %s + uncommitted changes → %s (appVersion %s)",
			shortSHA(result.SHA), result.TargetService, version.ID)
	case result.SHA != "":
		result.Message = fmt.Sprintf("deployed %s → %s (appVersion %s)",
			shortSHA(result.SHA), result.TargetService, version.ID)
	default:
		result.Message = fmt.Sprintf("Successfully deployed to %s.", result.TargetService)
	}
	if result.SourceService == result.TargetService {
		result.Message += " New container replaced old — prior SSH sessions are gone."
	}
	mode, class := resolveDeployTargetTopology(d.StateDir, result.TargetService, result.TargetServiceType)
	result.NextActions = deploySuccessNextActions(result, mode, class)
	if d.LogFetcher != nil {
		// A build that runs can still have warned, for example of missing deployFiles.
		if warnings := ops.FetchBuildWarnings(ctx, d.Client, d.LogFetcher, d.ProjectID, version, 100); len(warnings) > 0 {
			result.BuildLogs, result.BuildLogsSource = warnings, buildContainerSource
		}
	}
	if result.ReachesNewContainersOnly {
		var ownLease string
		if lease, fromLease := leaseOf(d.StateDir, result.SourceService); fromLease && lease.Pool == result.TargetService {
			ownLease = lease.Alias
		}
		sayPoolImageOnly(result, result.TargetService, ownLease)
		return
	}
	if d.SSH == nil {
		return
	}
	if err := ops.WaitSSHReady(ctx, d.SSH, result.TargetService); err != nil {
		result.Warnings = append(result.Warnings, fmt.Sprintf("Deployed, but %s", err.Error()))
		return
	}
	result.SSHReady = true
	root := ""
	if meta, _ := workflow.FindServiceMeta(d.StateDir, result.TargetService); meta != nil {
		root = meta.WorkingDirFor(result.TargetService)
	}
	result.NextActions = deployNextActionsFor(ctx, d.SSH, root, result, mode, class)
}

// platformBuildToken is Zerops' "build": a live operation's action
// (standup_status.go) and a zerops.yaml setup-block key
// (launch_prod_setup_derive.go).
const platformBuildToken = "build"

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
