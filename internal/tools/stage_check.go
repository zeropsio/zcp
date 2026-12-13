package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

// stageCheckDeps is what zerops_deploy check=true runs on.
type stageCheckDeps struct {
	client      platform.Client
	httpClient  ops.HTTPDoer
	projectID   string
	sshDeployer ops.SSHDeployer
	authInfo    *auth.Info
	logFetcher  platform.LogFetcher
	rt          runtime.Info
	stateDir    string
	vouch       leaseVouch
}

// stageCheckResponse is what a stage check answers: the service it created,
// the deploy's and verify's results, and whether the service is gone.
type stageCheckResponse struct {
	Passed  bool              `json:"passed"`
	Message string            `json:"message"`
	Check   string            `json:"check"`
	Lease   string            `json:"lease"`
	Stage   string            `json:"stage"`
	Setup   string            `json:"setup"`
	Deploy  *ops.DeployResult `json:"deploy,omitempty"`
	Verify  *ops.VerifyResult `json:"verify,omitempty"`
	Deleted bool              `json:"deleted"`
	// DeleteError is why the check service could not be deleted; the lease's
	// release deletes it then.
	DeleteError string `json:"deleteError,omitempty"`
}

// runStageCheck is zerops_deploy check=true sourceService=<lease>
// targetService=<stage> (docs/spec-mate.md §2.8e Stage check): the lease's
// revision built and run as its pair's stage would run it, on a private
// service of the stage's type created for this check, verified, and deleted
// at the end whatever the outcome. The stage itself is never written.
func runStageCheck(ctx context.Context, req *mcp.CallToolRequest, d stageCheckDeps, input DeploySSHInput) *mcp.CallToolResult {
	lease, isLease, err := checkedLeaseOf(ctx, d.stateDir, d.vouch, input.SourceService, "checked")
	switch {
	case err != nil:
		return convertError(err, WithRecoveryStatus())
	case !isLease:
		return convertError(platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("a stage check deploys from a lease, and %q is none", input.SourceService),
			"zerops_deploy sourceService=\"<your lease alias>\" targetService=\"<its pair's stage>\" check=true; zerops_lease action=status lists your leases."))
	}
	meta, _ := workflow.FindServiceMeta(d.stateDir, lease.Pool)
	stage, ok := meta.StageFor(input.TargetService)
	if !ok {
		return convertError(platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("%q is not a stage of %s's pair: a stage check runs the lease's revision as its own pair's stage runs it", input.TargetService, lease.Pool),
			fmt.Sprintf("Pass the stage of %s's pair as targetService (zerops_discover lists it).", lease.Pool)))
	}
	services, err := ops.ListProjectServicesDirect(ctx, d.client, d.projectID)
	if err != nil {
		return convertError(fmt.Errorf("stage check: list services: %w", err), WithRecoveryStatus())
	}
	stageSvc, err := ops.FindService(services, stage.Hostname)
	if err != nil {
		return convertError(fmt.Errorf("stage check: %w", err), WithRecoveryStatus())
	}
	out := stageCheckResponse{
		Check: ops.StageCheckHostname(lease.Alias),
		Lease: lease.Alias,
		Stage: stage.Hostname,
		Setup: cmp.Or(input.Setup, stage.SetupName, stage.Hostname),
	}
	// A leftover of this lease's last check goes first; a service of that
	// name zcp did not mark is refused, never deleted.
	if err := ops.ClearStageCheck(ctx, d.client, services, out.Check, lease.Alias); err != nil {
		return convertError(fmt.Errorf("stage check: %w", err), WithRecoveryStatus())
	}
	// The check owns the service from its import on: it is deleted at the
	// end whatever ended the check, an import that failed half-way included.
	func() {
		defer func() {
			if err := deleteStageCheck(ctx, d, out.Check, lease.Alias); err != nil {
				out.DeleteError = err.Error()
				return
			}
			out.Deleted = true
		}()
		importErr := ops.ImportStageCheck(ctx, d.client, d.projectID, out.Check, stageSvc.ServiceStackTypeInfo.ServiceStackTypeVersionName, lease.Alias)
		if importErr != nil {
			out.Message = fmt.Sprintf("The check service %s could not be created: %v", out.Check, importErr)
			return
		}
		runStageCheckDeploy(ctx, req, d, input, &out)
	}()
	return jsonResult(out)
}

// runStageCheckDeploy deploys the lease to the check service, follows the
// build, and verifies the service once it runs, filling out.
func runStageCheckDeploy(ctx context.Context, req *mcp.CallToolRequest, d stageCheckDeps, input DeploySSHInput, out *stageCheckResponse) {
	services, err := ops.ListProjectServicesDirect(ctx, d.client, d.projectID)
	if err != nil {
		out.Message = fmt.Sprintf("Could not read the services after creating %s: %v", out.Check, err)
		return
	}
	result, err := ops.DeploySSHFromListing(ctx, d.client, d.projectID, d.sshDeployer, leaseDeployGit(d.sshDeployer, d.httpClient, d.rt), *d.authInfo, d.stateDir, services,
		out.Lease, out.Check, out.Setup, input.WorkingDir, input.SHA)
	if err != nil {
		out.Message = fmt.Sprintf("The deploy from %s to %s did not start: %v", out.Lease, out.Check, err)
		return
	}
	// Nothing of the check service is kept in zcp's state: no deploy record,
	// no ssh wait.
	pollDeployBuild(ctx, d.client, d.projectID, result, buildProgressCallback(ctx, req), d.logFetcher, nil, "", "")
	out.Deploy = result
	switch {
	case result.TimedOut:
		out.Message = fmt.Sprintf("The build on %s was still running when the check stopped following it; the check is undecided.", out.Check)
		return
	case result.Status != statusDeployed:
		out.Message = fmt.Sprintf("The revision does not build or start on %s, set up as the change's preview of %s will be: the deploy ended %s. Its logs and failureClassification are in deploy.", out.Check, out.Stage, result.Status)
		return
	}
	// The listing read before the deploy holds the service as imported,
	// READY_TO_DEPLOY with no ports: the verify reads it as it is now.
	after, err := ops.ListProjectServicesDirect(ctx, d.client, d.projectID)
	if err != nil {
		out.Message = fmt.Sprintf("Built and deployed, but the services could not be read to verify %s: %v", out.Check, err)
		return
	}
	svc, err := ops.FindService(after, out.Check)
	if err != nil {
		out.Message = fmt.Sprintf("Could not find %s to verify: %v", out.Check, err)
		return
	}
	verified, err := ops.VerifyStageCheck(ctx, d.client, d.logFetcher, d.httpClient, d.projectID, *svc)
	if err != nil {
		out.Message = fmt.Sprintf("Built and deployed, but the verify of %s could not run: %v", out.Check, err)
		return
	}
	out.Verify = verified
	out.Passed = verified.Status == ops.StatusHealthy
	if out.Passed {
		out.Message = fmt.Sprintf("The revision builds and runs as %s runs it: deployed to %s and verified healthy.", out.Stage, out.Check)
		return
	}
	out.Message = fmt.Sprintf("Deployed to %s, but its verify is %s: read verify.checks.", out.Check, verified.Status)
}

// deleteStageCheck deletes the check service of alias, read fresh: the one
// the check created, or one its import left half-made.
func deleteStageCheck(ctx context.Context, d stageCheckDeps, hostname, alias string) error {
	services, err := ops.ListProjectServicesDirect(context.WithoutCancel(ctx), d.client, d.projectID)
	if err != nil {
		return fmt.Errorf("could not read whether %s is left: %w", hostname, err)
	}
	// One a release or a pass is already deleting is on its way out.
	if err := ops.ClearStageCheck(context.WithoutCancel(ctx), d.client, services, hostname, alias); err != nil && !errors.Is(err, ops.ErrStageCheckDeleting) {
		return fmt.Errorf("stage check cleanup: %w", err)
	}
	return nil
}
