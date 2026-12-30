package tools

import (
	"context"
	"time"

	"github.com/zeropsio/zcp/internal/deployend"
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
	runs := result.End.Deployed() && !result.ReachesNewContainersOnly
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
	recordEndedAttempt(d.StateDir, target, endedAttempt(sent.Attempt, result), sent.TakenUp)
}

// endedAttempt is attempt as result tells it ended.
func endedAttempt(attempt workflow.DeployAttempt, result *ops.DeployResult) workflow.DeployAttempt {
	attempt.SHA, attempt.Dirty, attempt.End = result.SHA, result.Dirty, result.End
	return attempt
}

// recordEndedAttempt writes down how an attempt on target ended. The work
// session of one taken up ended with the zcp that began it: only the target's
// first deploy is marked.
func recordEndedAttempt(stateDir, target string, attempt workflow.DeployAttempt, takenUp bool) {
	if !takenUp {
		_ = workflow.RecordDeployAttempt(stateDir, target, attempt)
	} else if attempt.End.Deployed() {
		_, _, _ = workflow.RecordExternalDeploy(stateDir, target)
	}
}

// refusedPush records a deploy whose push did not go through and answers its
// end, and why it did not, as its error tells it.
func refusedPush(stateDir, target string, attempt workflow.DeployAttempt, err error, configFile string) (deployend.End, *topology.DeployFailureClassification) {
	attempt.End = notSent(target, err, attempt.Strategy, configFile, "")
	_ = workflow.RecordDeployAttempt(stateDir, target, attempt)
	return attempt.End, classifyTransportError(err, attempt.Strategy, configFile)
}

// tellFailedEnd writes into result how a version that does not run ended: the
// last lines of the failed phase's log with the one that names the cause, and
// what comes next. by is the process that put the version up again, nil for a
// build; the version's build log is then of an earlier deploy.
func (d KeptCallDeps) tellFailedEnd(ctx context.Context, result *ops.DeployResult, version *platform.AppVersionEvent, by *platform.Process, configFile string, lines int) {
	const wholeBuildLog = 200
	var logs []string
	phase := version.FailedPhase()
	switch {
	case d.LogFetcher == nil:
	case phase == platform.VersionPhaseInit:
		result.RuntimeLogs = ops.FetchFailedStartLogs(ctx, d.Client, d.LogFetcher, d.ProjectID, result.TargetServiceID, containerCreationAnchor(version), lines)
		if len(result.RuntimeLogs) > 0 {
			result.RuntimeLogsSource = "runtime_container"
		}
	case by == nil:
		logs, result.BuildLogs = ops.FetchBuildLogTail(ctx, d.Client, d.LogFetcher, d.ProjectID, version, wholeBuildLog, lines)
		if len(result.BuildLogs) > 0 {
			result.BuildLogsSource = buildContainerSource
		}
	}
	var cause deployend.Cause
	var unready *platform.Process
	if by != nil {
		switch {
		case ops.ZeropsFailed(*by):
			cause.ZeropsProcess = by.ID
		case ops.Unready(*by) > 0:
			unready = by
		}
	} else if processes, err := d.Client.GetProjectProcessesDirect(ctx, d.ProjectID); err != nil {
		cause.Unread = err.Error()
	} else {
		cause.ZeropsProcess = ops.ZeropsFailedVersion(processes, version.ID)
		unready = ops.UnreadyVersion(processes, version.ID)
	}
	if phase != "" || cause.ZeropsProcess != "" {
		result.FailureClassification = ops.ClassifyDeployFailure(ops.FailureInput{
			Phase: ops.DeployFailurePhase(phase), NothingBuilt: version.FailedBeforeBuild(), BuildLogs: logs, RuntimeLogs: result.RuntimeLogs, ConfigFile: configFile,
			ZeropsProcess: cause.ZeropsProcess, Unready: unready,
		})
		cause.Classified = result.FailureClassification
	}
	end := deployend.Read(result.TargetService, version, cause, time.Now())
	if by != nil {
		end = end.ByProcess(by.ID)
	}
	result.SetEnd(end)
}
