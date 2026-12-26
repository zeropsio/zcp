package tools

import (
	"cmp"
	"context"
	"time"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// sentDeploy is a deploy whose end zcp saw, whichever way its code was sent.
type sentDeploy struct {
	Target  string
	Result  *ops.DeployResult
	Attempt workflow.DeployAttempt
	// TakenUp is a deploy another zcp began.
	TakenUp bool
	// EndedAt is when the deploy ended, "" for now.
	EndedAt string
	// Move is what the deploy changed in the dev setup, MoveError why it could not.
	Move      devSetupMove
	MoveError string
	// Shipped is the code a person's deploy sent. It is nil where none was sent:
	// for a version put up again and for zcp's own redeploy.
	Shipped *deployShipped
	// StandUp is a deploy of a Mate's stand-up. It gets no advice for an agent,
	// and the stand-up fills the code volume itself after its last deploy.
	StandUp bool
	// Public has the target's public access decided once it runs.
	Public bool
}

// endDeploy adds to the answer what the end of a deploy asks of a person or
// agent, does the steps a running target needs, and records the attempt. A pool
// takes no such step: its hostname names no one container
// (docs/spec-workflows.md §8 DP-7).
func (d KeptCallDeps) endDeploy(ctx context.Context, sent sentDeploy) {
	result, target := sent.Result, sent.Target
	runs := result.Status == platform.BuildStatusDeployed && !result.ReachesNewContainersOnly
	agents := sent.Shipped != nil && !sent.StandUp
	warn := func(warning string) {
		if warning != "" {
			result.Warnings = append(result.Warnings, warning)
		}
	}
	if told := sent.Move.told(result); told != "" {
		result.Message = told + " " + result.Message
	}
	warn(sent.MoveError)
	if agents && d.SSH != nil {
		warn(codeVolumeSteerFor(d.StateDir, target))
	}
	if agents && runs {
		warn(repoDeliveryDivergenceWarning(ctx, d.StateDir, target, *sent.Shipped))
	}
	if sent.Public && runs {
		var listening []bool
		if sent.Shipped != nil {
			listening = deployListener(ctx, d.SSH, d.StateDir, target, result)
		}
		ensurePublicAccess(ctx, d.Client, d.HTTPClient, d.ProjectID, d.StateDir, target, result, listening...)
	}
	if agents && runs {
		fillCodeVolumeAfterDeploy(ctx, d.SSH, d.StateDir, target, result)
	}
	at := cmp.Or(sent.EndedAt, time.Now().UTC().Format(time.RFC3339))
	recordEndedAttempt(d.StateDir, target, endedAttempt(sent.Attempt, result, at), sent.TakenUp)
}

// endedAttempt is attempt with the end result tells, reached at the time at. A
// deploy whose end zcp did not see has no failure class, because its build may
// still run.
func endedAttempt(attempt workflow.DeployAttempt, result *ops.DeployResult, at string) workflow.DeployAttempt {
	attempt.SHA, attempt.Dirty = result.SHA, result.Dirty
	attempt.AppVersionID = cmp.Or(result.AppVersionID, attempt.AppVersionID)
	switch {
	case result.Status == platform.BuildStatusDeployed:
		attempt.SucceededAt = at
	case result.EndUnknown():
		attempt.Error = deployBuildInFlightMsg
	default:
		attempt.Error = "deploy status " + result.Status
		if attempt.Strategy == deployStrategyGitPush {
			attempt.Error = "integration build " + result.Status
		}
		attempt.FailureClass = failedPhaseClass(platform.VersionPhase(result.FailedPhase))
		if c := result.FailureClassification; c != nil && c.Category == topology.FailureClassOther {
			attempt.FailureClass = c.Category
		}
	}
	return attempt
}

// recordEndedAttempt writes down how an attempt on target ended. The work
// session of one taken up ended with the zcp that began it: only the target's
// first deploy is marked.
func recordEndedAttempt(stateDir, target string, attempt workflow.DeployAttempt, takenUp bool) {
	if !takenUp {
		_ = workflow.RecordDeployAttempt(stateDir, target, attempt)
	} else if attempt.SucceededAt != "" {
		_, _, _ = workflow.RecordExternalDeploy(stateDir, target)
	}
}

// failedPhaseClass is the class an attempt that failed in phase is recorded
// with. A runtime that did not prepare asks for the same fix as one that did
// not start.
func failedPhaseClass(phase platform.VersionPhase) topology.FailureClass {
	switch phase {
	case platform.VersionPhaseBuild:
		return topology.FailureClassBuild
	case platform.VersionPhasePrepare, platform.VersionPhaseInit:
		return topology.FailureClassStart
	default:
		return topology.FailureClassOther
	}
}

// refusedPush records a deploy whose push did not go through and answers why it
// did not, as its error tells it.
func refusedPush(stateDir, target string, attempt workflow.DeployAttempt, err error, configFile string) *topology.DeployFailureClassification {
	attempt.Error, attempt.FailureClass = err.Error(), topology.FailureClassNetwork
	classification := classifyTransportError(err, attempt.Strategy, configFile)
	if classification != nil {
		attempt.FailureClass = classification.Category
	}
	_ = workflow.RecordDeployAttempt(stateDir, target, attempt)
	return classification
}

// tellFailedEnd writes into result how a version that does not run ended: the
// phase that failed, the last lines of that phase's log with the one that names the
// cause, and what to do next.
func (d KeptCallDeps) tellFailedEnd(ctx context.Context, result *ops.DeployResult, version *platform.AppVersionEvent, configFile string, lines int) {
	const wholeBuildLog = 200
	var logs []string
	phase := ops.FailedPhase(version)
	result.Status, result.FailedPhase = version.Status.String(), string(phase)
	switch {
	case d.LogFetcher == nil:
	case phase == platform.VersionPhaseInit:
		result.RuntimeLogs = ops.FetchFailedStartLogs(ctx, d.Client, d.LogFetcher, d.ProjectID, result.TargetServiceID, containerCreationAnchor(version), lines)
		if len(result.RuntimeLogs) > 0 {
			result.RuntimeLogsSource = "runtime_container"
		}
	default:
		logs, result.BuildLogs = ops.FetchBuildLogTail(ctx, d.Client, d.LogFetcher, d.ProjectID, version, wholeBuildLog, lines)
		if len(result.BuildLogs) > 0 {
			result.BuildLogsSource = buildContainerSource
		}
	}
	zeropsProcess := ""
	if processes, err := d.Client.GetProjectProcessesDirect(ctx, d.ProjectID); err == nil {
		zeropsProcess = ops.ZeropsFailedVersion(processes, version.ID)
	}
	if phase != "" || zeropsProcess != "" {
		result.FailureClassification = ops.ClassifyDeployFailure(ops.FailureInput{
			Phase: ops.DeployFailurePhase(phase), BuildLogs: logs, RuntimeLogs: result.RuntimeLogs, ConfigFile: configFile,
			ZeropsProcess: zeropsProcess,
		})
	}
	result.Suggestion = deploySuggestionForStatus(version.Status)
	result.NextActions = deployNextActionForStatus(version.Status)
	if c := result.FailureClassification; c != nil && c.SuggestedAction != "" {
		result.Suggestion, result.NextActions = c.SuggestedAction, c.SuggestedAction
	}
	if left := result.AfterFailure(); left != "" {
		result.Suggestion += " " + left
		result.NextActions += " " + left
	}
}
