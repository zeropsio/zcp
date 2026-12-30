package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/deployend"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// recordDeployResult is the structured response of action="record-deploy".
//
// SubdomainAccessEnabled / SubdomainURL are the outcome of the public access
// that a service's first deploy turns on. WorkSessionState is the session after
// the write, nil when none is open.
type recordDeployResult struct {
	Hostname               string                                `json:"hostname"`
	Stamped                bool                                  `json:"stamped"`
	FirstDeployedAt        string                                `json:"firstDeployedAt"`
	Build                  string                                `json:"build,omitempty"` // the build read and when it was created
	End                    deployend.End                         `json:"end,omitzero"`
	Note                   string                                `json:"note,omitempty"`
	NextActions            string                                `json:"nextActions,omitempty"`
	FailureClassification  *topology.DeployFailureClassification `json:"failureClassification,omitempty"`
	BuildLogs              []string                              `json:"buildLogs,omitempty"`
	RuntimeLogs            []string                              `json:"runtimeLogs,omitempty"`
	SubdomainAccessEnabled bool                                  `json:"subdomainAccessEnabled,omitempty"`
	SubdomainURL           string                                `json:"subdomainUrl,omitempty"`
	Warnings               []string                              `json:"warnings,omitempty"`
	WorkSessionState       *WorkSessionState                     `json:"workSessionState,omitempty"`
}

// recordDeployStrategy labels a deploy that only record-deploy wrote down.
const recordDeployStrategy = "record-deploy"

// handleRecordDeploy reads how a deploy of the target service ended and writes
// that down, whatever it is: one whose end zcp did not see, or one made outside
// zcp (zcli, CI/CD). The deploy it reads is the session's own open one, or the
// service's newest build. It needs no work session, and only a deploy that went
// up stamps the service's first deploy and turns on its public access.
func handleRecordDeploy(ctx context.Context, d KeptCallDeps, input WorkflowInput) (*mcp.CallToolResult, any, error) {
	if input.TargetService == "" {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			"action=\"record-deploy\" requires targetService",
			"Pass targetService=\"<hostname>\" — the runtime service whose deploy you ask about."), WithRecoveryStatus()), nil, nil
	}
	host, others := recordedHost(d.StateDir, input.TargetService)
	resp := recordDeployResult{Hostname: host}
	if host != input.TargetService {
		resp.Warnings = append(resp.Warnings,
			fmt.Sprintf("record-deploy: input targetService=%q is a push source; its push builds the build target %q. Reading %q. Pass the build-target hostname directly next time.",
				input.TargetService, host, host))
	}
	if len(others) > 0 {
		resp.Warnings = append(resp.Warnings,
			"record-deploy: the push also builds "+strings.Join(others, ", ")+", whose end is not written down yet. Call record-deploy for each of them too.")
	}

	ws, _ := workflow.CurrentWorkSession(d.StateDir)
	open, isOpen := workflow.OpenDeploy(ws, host)
	meta, _ := workflow.FindServiceMeta(d.StateDir, host)
	if meta == nil && !isOpen {
		resp.Note = "no service meta found — service is not yet bootstrapped or adopted; record-deploy is a no-op"
		resp.WorkSessionState = sessionAnnotationsForRuntime(d.StateDir, d.RtInfo)
		return jsonResult(resp), nil, nil
	}
	ended, version, refusal := d.readDeployEnd(ctx, host, open, lastPushTo(ws, host))
	if refusal != nil {
		return refusal, nil, nil
	}
	end := ended.End
	resp.End, resp.Build = end, buildCreated(*version)
	resp.FailureClassification, resp.BuildLogs, resp.RuntimeLogs = ended.FailureClassification, ended.BuildLogs, ended.RuntimeLogs
	if meta != nil {
		resp.FirstDeployedAt = meta.FirstDeployedAt
	}

	if end.Deployed() {
		stamped, firstAt, err := workflow.RecordExternalDeploy(d.StateDir, host)
		if err != nil {
			return convertError(platform.NewPlatformError(
				platform.ErrPermissionDenied,
				"failed to record external deploy: "+err.Error(),
				"Check ZCP state directory permissions; meta is written under .zcp/state/services/<hostname>.json."),
				WithRecoveryStatus()), nil, err
		}
		resp.Stamped, resp.FirstDeployedAt = stamped, firstAt
		resp.Note = "already stamped — no change"
		if stamped {
			resp.Note = "FirstDeployedAt freshly stamped — ServiceSnapshot.Deployed flips to true on next envelope build"
		}
	} else {
		resp.Note, resp.NextActions = end.Line(), end.Next()
		if version.Status.Is(platform.AppVersionStatusUploading) && version.Build == nil {
			resp.NextActions += " When it stays so, look at what sent it: an upload that was cut never becomes a build, and then a new deploy of " + host + " is right."
		}
	}

	begun := buildBegan(*version, time.Now())
	var err error
	if isOpen && (open.End.Version() == "" || end.Version() == "" || open.End.Version() == end.Version()) {
		err = workflow.SettleDeploy(d.StateDir, host, open, end)
	} else {
		err = workflow.RecordDeployAttempt(d.StateDir, host, workflow.DeployAttempt{AttemptedAt: begun, Strategy: recordDeployStrategy, End: end})
	}
	switch {
	case errors.Is(err, workflow.ErrBegunBeforeTask):
		resp.Warnings = append(resp.Warnings,
			fmt.Sprintf("record-deploy: this build began at %s, before the open task, so it does not count as the task's deploy. Deploy the task's own change.", begun))
	case err != nil && !errors.Is(err, workflow.ErrHostnameOutOfScope):
		resp.Warnings = append(resp.Warnings, "record-deploy: work-session record-keeping failed: "+err.Error())
	}

	if resp.Stamped && d.HTTPClient != nil {
		dr := &ops.DeployResult{}
		ensurePublicAccess(ctx, d.Client, d.HTTPClient, d.ProjectID, d.StateDir, host, dr)
		resp.SubdomainAccessEnabled = dr.SubdomainAccessEnabled
		resp.SubdomainURL = dr.SubdomainURL
		resp.Warnings = append(resp.Warnings, dr.Warnings...)
	}

	resp.WorkSessionState = sessionAnnotationsForRuntime(d.StateDir, d.RtInfo)

	// Typed output stays nil: Claude Code REPLACES the model-facing text
	// with structuredContent when the SDK marshals one (docs/spec-mate.md).
	return jsonResult(resp), nil, nil
}

// recordedHost is the service whose deploy a record-deploy of asked is about:
// asked itself while a deploy of it is open, the service its push builds
// otherwise. others are the further stages whose end that push still owes.
func recordedHost(stateDir, asked string) (host string, others []string) {
	ws, _ := workflow.CurrentWorkSession(stateDir)
	if _, open := workflow.OpenDeploy(ws, asked); open {
		return asked, nil
	}
	if meta, _ := workflow.FindServiceMeta(stateDir, asked); meta != nil && meta.Hostname == asked {
		var owed []string
		for _, build := range deployBuildHosts(asked, anticipatedBuilds(meta)) {
			if push, open := workflow.OpenDeploy(ws, build); open && push.Strategy == deployStrategyGitPush {
				owed = append(owed, build)
			}
		}
		if len(owed) > 0 {
			return owed[0], owed[1:]
		}
	}
	if build, _ := resolveBuildTargetForHost(stateDir, asked); build != "" {
		return build, nil
	}
	return asked, nil
}

// sentPush is when a deploy was sent and the commit a git push sent, "" when
// none is known.
type sentPush struct {
	at     time.Time
	commit string
}

// lastPushTo is the last push of ws whose commit host builds from, or its last
// deploy of host that is still open. It is zero when ws made neither.
func lastPushTo(ws *workflow.WorkSession, host string) sentPush {
	var last sentPush
	if ws == nil {
		return last
	}
	for _, attempt := range ws.Deploys[host] {
		at, err := time.Parse(time.RFC3339, attempt.AttemptedAt)
		counts := attempt.End.Open() || attempt.Strategy == deployStrategyGitPush && attempt.End.Deployed()
		if err == nil && counts && !at.Before(last.at) {
			last = sentPush{at: at}
			if attempt.Strategy == deployStrategyGitPush {
				last.commit = attempt.SHA
			}
		}
	}
	return last
}

// readDeployEnd reads from Zerops how a deploy of host ended: the open attempt,
// or host's newest build when that names none. A newest build older than
// pushed, or not known to be of its commit, is no answer: the push's own has not
// appeared yet. The refusal is ready to return and says that the end is not known.
func (d KeptCallDeps) readDeployEnd(ctx context.Context, host string, attempt workflow.DeployAttempt, pushed sentPush) (*ops.DeployResult, *platform.AppVersionEvent, *mcp.CallToolResult) {
	refuse := func(said, suggestion string, end deployend.End) (*ops.DeployResult, *platform.AppVersionEvent, *mcp.CallToolResult) {
		return nil, nil, convertError(platform.NewPlatformError(platform.ErrPrerequisiteMissing, "record-deploy: "+said, suggestion), WithRecoveryStatus(), WithEnd(end))
	}
	notRead := func(err error) (*ops.DeployResult, *platform.AppVersionEvent, *mcp.CallToolResult) {
		return refuse("the build of "+host+" could not be read: "+err.Error(),
			"Retry record-deploy, or call zerops_events to inspect the latest appVersion status.",
			deployend.Unseen(host, nil, err.Error(), time.Now()))
	}
	service, err := ops.LookupService(ctx, d.Client, d.ProjectID, host)
	if err != nil {
		return notRead(err)
	}
	result := &ops.DeployResult{TargetService: host, TargetServiceID: service.ID}
	open := attempt.End
	var version *platform.AppVersionEvent
	var by *platform.Process // puts an older version up again
	unanswered := open.Open() && open.Process() == "" && open.Version() != "" && putUpAgain(attempt.Strategy)
	switch {
	case open.Open() && open.Process() != "":
		by, err = d.Client.GetProcess(ctx, open.Process())
	case unanswered:
		asked, _ := time.Parse(time.RFC3339, attempt.AttemptedAt)
		by, err = ops.PutUpProcess(ctx, d.Client, d.ProjectID, service.ID, open.Version(), asked)
	}
	if err != nil {
		return notRead(err)
	}
	if unanswered && by == nil {
		if version, err = ops.VersionLeftDown(ctx, d.Client, service.ID, open.Version()); err != nil {
			return notRead(err)
		}
	}
	if version != nil {
		again := open.Version()
		setup := ""
		if attempt.Strategy == deployStrategyAppVersionLabel {
			again = appVersionLatest
			if attempt.Setup != "" {
				setup = fmt.Sprintf(" setup=%q", attempt.Setup)
			}
		}
		result.SetEnd(deployend.NotSent(host, topology.FailureClassNetwork, "Zerops started no process that puts version "+open.Version()+" up",
			fmt.Sprintf("Ask for it again: zerops_deploy targetService=%q appVersion=%q%s.", host, again, setup), time.Now()))
		return result, version, nil
	}
	if by != nil {
		version = ops.ReactivatedVersion(service.ID, open.Version(), by)
	} else if version, err = ops.ServiceBuild(ctx, d.Client, service.ID, open.Version()); err != nil {
		return notRead(err)
	}
	unseen := deployend.Unseen(host, nil, "", time.Now())
	if version == nil {
		return refuse(fmt.Sprintf("no build found for service %q — there is nothing to record yet", host),
			"Push first via zerops_deploy strategy=\"git-push\" (or wait for the external deployer to run), then call record-deploy again.", unseen)
	}
	created, createdErr := time.Parse(time.RFC3339, version.Created)
	if createdErr == nil && created.Before(pushed.at) && version.ID != open.Version() {
		return refuse(fmt.Sprintf("the newest build of %s (%s, %s) is older than the push of %s: the build of that push has not appeared yet",
			host, buildCreated(*version), version.Status, pushed.at.UTC().Format(time.RFC3339)),
			"Poll zerops_events serviceHostname=\""+host+"\" until a build created after the push appears, then call record-deploy again. If none appears, the push started no build: check the repository's integration.", unseen)
	}
	if pushed.commit != "" && open.Version() == "" {
		own, err := ops.BuildOfCommit(ctx, d.Client, d.ProjectID, service, pushed.commit, pushed.at)
		if err != nil {
			return notRead(err)
		}
		if own == nil {
			return refuse(fmt.Sprintf("no build of %s is known to be of the pushed commit %s yet; the newest is %s, %s",
				host, shortSHA(pushed.commit), buildCreated(*version), version.Status),
				"Poll zerops_events serviceHostname=\""+host+"\" until the build of that commit appears, then call record-deploy again. If none appears, check the repository's CI runs.", unseen)
		}
		version = own
	}
	if version.PipelineFailed() {
		d.tellFailedEnd(ctx, result, version, by, "", 50)
		return result, version, nil
	}
	end := deployend.Read(host, version, deployend.Cause{}, time.Now())
	if by != nil {
		end = end.ByProcess(by.ID)
	}
	result.SetEnd(end)
	return result, version, nil
}

// buildBegan is when build began, as the work session records it; now when
// Zerops does not name it.
func buildBegan(build platform.AppVersionEvent, now time.Time) string {
	if at, err := time.Parse(time.RFC3339, build.Created); err == nil {
		now = at
	}
	return now.UTC().Format(time.RFC3339)
}

// buildCreated names a build by its version and when it was created.
func buildCreated(build platform.AppVersionEvent) string {
	return fmt.Sprintf("%s, created %s", build.ID, build.Created)
}
