package tools

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/deployend"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/workflow"
)

// deployStrategyRollbackLabel is the DeployAttempt.Strategy label for the
// GF-8 rollback path (docs/spec-workflows.md §12.6 GF-8): re-activating a
// SPECIFIC recorded appVersion by id. Distinct from
// deployStrategyAppVersionLabel ("appversion", deploy_ssh.go's R2
// newest-only recovery) so attempt history tells the two mechanisms
// apart.
const deployStrategyRollbackLabel = "rollback"

// putUpAgain reports a deploy that puts a built version up and builds none.
func putUpAgain(strategy string) bool {
	return strategy == deployStrategyRollbackLabel || strategy == deployStrategyAppVersionLabel
}

// reactivateOn re-activates appVersionID on the service named hostname, read
// by a direct listing, and hands ops.ReactivateAppVersion that service.
func reactivateOn(ctx context.Context, client platform.Client, projectID, hostname, appVersionID string) (*ops.Reactivation, error) {
	services, err := ops.ListProjectServicesDirect(ctx, client, projectID)
	if err != nil {
		return nil, fmt.Errorf("reactivate app version: %w", err)
	}
	svc, err := ops.FindService(services, hostname)
	if err != nil {
		return nil, fmt.Errorf("reactivate app version: %w", err)
	}
	return ops.ReactivateAppVersion(ctx, client, *svc, appVersionID)
}

// runAppVersion is zerops_deploy appVersion=<...>, which puts up an app version
// that is built already: no rebuild, no re-import, no source resolution. SSH
// (container) and local calls share it; mode is what the result calls them.
//
//   - "latest" is the R2 in-place recovery (docs/spec-workflows.md §8 R2): the
//     target's newest app version (ops.RedeployLastAppVersion). Its public
//     access is decided once it runs: the import's own subdomain-enable process
//     is CANCELED on a never-activated service (live-verified), so this is the
//     first chance to switch it on.
//   - An app version's id is a rollback (§12.6 GF-8): that SPECIFIC recorded
//     version is re-activated (ops.ReactivateAppVersion). The platform's active
//     app version is the authority for what runs.
//
// Once Zerops took the request the call is kept, so another zcp finishes it.
func runAppVersion(ctx context.Context, d KeptCallDeps, target, setup, appVersion, mode string) *mcp.CallToolResult {
	steps := appVersionSteps{Target: target, Public: appVersion == appVersionLatest,
		Attempt: workflow.DeployAttempt{AttemptedAt: time.Now().UTC().Format(time.RFC3339), Strategy: deployStrategyRollbackLabel}}
	var err error
	if steps.Public {
		steps.Attempt.Strategy, steps.Attempt.Setup = deployStrategyAppVersionLabel, setup
		steps.Put, err = ops.RedeployLastAppVersion(ctx, d.Client, d.ProjectID, target, setup)
	} else {
		steps.Put, err = reactivateOn(ctx, d.Client, d.ProjectID, target, appVersion)
	}
	if steps.Put != nil && platform.IsUncertain(err) {
		// The version may still go up, so its end is open until it is read.
		steps.Attempt.End = deployend.Unseen(target, &platform.AppVersionEvent{ID: steps.Put.Result.AppVersionID}, err.Error(), time.Now())
		saveErr := workflow.RecordDeployAttempt(d.StateDir, target, steps.Attempt)
		ws, readErr := workflow.CurrentWorkSession(d.StateDir)
		open, ok := workflow.OpenDeploy(ws, target)
		retained := saveErr == nil && readErr == nil && ok && open.Strategy == steps.Attempt.Strategy &&
			open.AttemptedAt == steps.Attempt.AttemptedAt && open.End.Version() == steps.Attempt.End.Version()
		if !retained {
			end := steps.Attempt.End.InspectVersion()
			tool, args := end.Call()
			return convertError(err, WithEnd(end), WithRecovery(&RecoveryHint{Tool: tool, Action: "fetch", Args: args}))
		}
		return convertError(err, WithEnd(steps.Attempt.End), WithRecoveryStatus())
	}
	if err != nil {
		end, _ := refusedPush(d.StateDir, target, steps.Attempt, err, "")
		return convertError(err, WithEnd(end), WithRecoveryStatus())
	}
	steps.Put.Result.Mode = mode

	ctx = deployFollowUpContext(ctx)
	kept := keepCall(ctx, keptAppVersion, steps, steps.Put.Process.ProcessID)
	defer kept.done()
	return finishAppVersion(ctx, d, steps, false)
}

// keptAppVersion is the tool of the record a kept runAppVersion has.
const keptAppVersion = "zerops_deploy_appversion"

// appVersionSteps is an app version Zerops is putting up: what following its
// process and the steps after it need.
type appVersionSteps struct {
	Put     *ops.Reactivation      `json:"put"`
	Target  string                 `json:"target"`
	Attempt workflow.DeployAttempt `json:"attempt"`
	// Public has the target's public access decided once it runs.
	Public bool `json:"public,omitempty"`
}

// finishAppVersion follows the process that puts the version up to its end and
// does the steps after it; takenUp is a call another zcp began.
func finishAppVersion(ctx context.Context, d KeptCallDeps, steps appVersionSteps, takenUp bool) *mcp.CallToolResult {
	result, process := steps.Put.Result, steps.Put.Process.ProcessID
	version, proc, err := steps.Put.Follow(ctx, d.Client)
	switch {
	case err != nil:
		last := &platform.AppVersionEvent{ID: result.AppVersionID}
		if running := (*ops.StillRunningError)(nil); errors.As(err, &running) {
			last.Status = platform.BuildStatusDeploying.Status()
		}
		result.SetEnd(deployend.Unseen(steps.Target, last, refusedRead(ctx, err, "process "+process), time.Now()).ByProcess(process))
	case version.Status.Runs():
		result.SetEnd(deployend.Read(steps.Target, version, deployend.Cause{}, time.Now()).ByProcess(process))
		result.Message = steps.Put.Done
	default:
		d.tellFailedEnd(ctx, result, version, proc, "", 50)
	}
	d.endDeploy(ctx, sentDeploy{Target: steps.Target, Result: result, Attempt: steps.Attempt, TakenUp: takenUp, Public: steps.Public})
	return jsonResult(deploySSHResponse{
		DeployResult:     result,
		WorkSessionState: sessionAnnotationsForRuntime(d.StateDir, d.RtInfo),
		Envelope:         freshEnvelope(ctx, d.StateDir, d.Client, d.ProjectID, d.RtInfo),
	})
}
