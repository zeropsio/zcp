package tools

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/deployend"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/devservertest"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// landed is the end of version, which went up at the time at.
func landed(version, at string) deployend.End {
	seen, _ := time.Parse(time.RFC3339, at)
	return deployend.Read("app", &platform.AppVersionEvent{ID: version, Status: platform.AppVersionStatusActive.Status(), Created: at,
		Build: &platform.BuildInfo{PipelineStart: &at, PipelineFinish: &at}}, deployend.Cause{}, seen)
}

// stillBuilding is a deploy whose wait ran out: version builds on, or none
// showed when it is "".
func stillBuilding(version string) deployend.End {
	if version == "" {
		return deployend.Unseen("app", nil, "", time.Now())
	}
	return deployend.Unseen("app", &platform.AppVersionEvent{ID: version, Status: platform.BuildStatusBuilding.Status()}, "", time.Now())
}

// notBuilt is a deploy that ended before a build, for the reason said.
func notBuilt(said string) deployend.End {
	return deployend.NotSent("app", topology.FailureClassConfig, said, "", time.Now())
}

// witness: internal/ops/deploy_batch.go | out.Summary = deployend.Tally(ends) → out.Summary = deployend.Tally(ends[:1])
func TestDeployEnds_DEMixed_ABuildThatStillRunsIsNoFailureOfTheBatch(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		client := platform.NewMock().WithPushes(make(chan struct{})).WithServices([]platform.ServiceStack{
			{ID: "svc-src", Name: "appdev"}, {ID: "svc-api", Name: "api"}, {ID: "svc-web", Name: "web"},
		}).WithAppVersionEvents([]platform.AppVersionEvent{
			{ID: "av-api", ServiceStackID: "svc-api", Status: platform.AppVersionStatusActive.Status(), Sequence: 1},
			{ID: "av-web", ServiceStackID: "svc-web", Status: platform.BuildStatusBuilding.Status(), Sequence: 1},
		})
		stateDir := t.TempDir()
		neverDeployed(t, stateDir, "appdev", "api", "web")
		d := batchDeployer{client: client, httpClient: okHTTP, projectID: "proj-1", sshDeployer: &stubSSH{output: []byte("ok")}, authInfo: deployEndAuth, stateDir: stateDir}
		batch := d.deploy(t.Context(), nil, []ops.DeployBatchTarget{
			{SourceService: "appdev", TargetService: "api", Setup: "prod"}, {SourceService: "appdev", TargetService: "web", Setup: "prod"}}, nil)
		if batch.Summary != "1 deployed, 1 still building" || batch.Failed != 0 {
			t.Errorf("batch = %q, %d failed, want one deployed and one still building", batch.Summary, batch.Failed)
		}
	})
}

// witness: internal/tools/deploy_git_push.go | said = append(said, one.End.Line()) → _ = one.End.Line()
func TestDeployEnds_DEPushed_TheFailedOneIsNamedWhicheverIsFirst(t *testing.T) {
	t.Parallel()
	for name, statuses := range map[string]map[string]string{
		"the failed one first": {"svc-web": "BUILD_FAILED", "svc-worker": "ACTIVE"},
		"the failed one last":  {"svc-worker": "BUILD_FAILED", "svc-web": "ACTIVE"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				stateDir := writeThreeStageGitPushPair(t, topology.BuildIntegrationActions)
				if err := workflow.SaveWorkSession(stateDir, workflow.NewWorkSession("proj-1", string(workflow.EnvContainer), "ship it", []string{"appdev"})); err != nil {
					t.Fatal(err)
				}
				pushedAt, failed := time.Now(), ""
				events := make([]platform.AppVersionEvent, 0, len(statuses))
				for id, status := range statuses {
					events = append(events, platform.AppVersionEvent{ID: "av-" + id, ProjectID: "proj-1", ServiceStackID: id, Status: platform.ReadVersionStatus(status), Created: pushedAt.Add(time.Second).Format(time.RFC3339)})
					if status == "BUILD_FAILED" {
						failed = map[string]string{"svc-web": "webstage", "svc-worker": "workerstage"}[id]
					}
				}
				result := &ops.GitPushResult{Status: "PUSHED"}
				finishGitPushWithBuildWatch(t.Context(), KeptCallDeps{Client: threeStageServices().WithPushes(make(chan struct{})).WithAppVersionEvents(events), ProjectID: "proj-1", StateDir: stateDir},
					&gitPushSteps{Result: result, Input: DeploySSHInput{TargetService: "appdev", Strategy: "git-push"}, PushedAt: pushedAt}, false, nil, nil)
				if result.FailureClassification == nil || !strings.Contains(result.NextActions, "On "+failed+": ") || !strings.Contains(result.Message, failed+": deploy failed in the build") {
					t.Errorf("message %q, next %q, want the failure of %s", result.Message, result.NextActions, failed)
				}
				if !strings.Contains(result.Message, "apistage: deploy not known") || strings.Contains(result.Message, "apistage: deploy failed") {
					t.Errorf("message %q, want apistage not known", result.Message)
				}
				session, err := workflow.CurrentWorkSession(stateDir)
				if err != nil {
					t.Fatal(err)
				}
				if last := session.Deploys[failed]; len(last) != 1 || !last[0].End.Failed() {
					t.Errorf("%s has %+v written, want its failure", failed, last)
				}
				if last := session.Deploys["apistage"]; len(last) != 1 || !last[0].End.Open() {
					t.Errorf("apistage has %+v written, want a deploy still open", last)
				}
			})
		})
	}
}

// witness: internal/tools/dev_server_migrate.go | if end.Open() { → if false {
func TestDeployEnds_DESupervisor_ARedeployThatStillBuildsIsNoFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		c := &devservertest.Container{YAMLFile: "zerops.yaml", YAML: todaysDevSetup}
		srv, _ := migrationToolServer(t, c, platform.BuildStatusBuilding.String())
		a := callDevServer(t, srv, map[string]any{"action": "start", "hostname": "appdev", "command": "bun index.ts", "port": 3000})
		if a.Running || a.Reason != reasonMigrationDeployOpen || a.MigratedToSupervisor != nil {
			t.Errorf("answer = %+v, want %s and no move yet", a, reasonMigrationDeployOpen)
		}
		if !strings.Contains(a.Message, "deploy still building") || strings.Contains(a.Message, "fix") || strings.Contains(a.Message, "fail") {
			t.Errorf("message = %q, want a build that still runs", a.Message)
		}
	})
}

// The record is as zcp wrote it before a deploy had an end.
// witness: internal/ops/deploy_common.go | json:"buildId,omitempty" → json:"build,omitempty"
func TestDeployEnds_DEKept_TheVersionBeforesRecordIsFinished(t *testing.T) {
	t.Parallel()
	for status, others := range map[string]string{"ACTIVE": "BUILD_FAILED", "BUILD_FAILED": "ACTIVE"} {
		stateDir := t.TempDir()
		neverDeployed(t, stateDir, "app")
		client := platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc-app", Name: "app"}}).WithAppVersionEvents([]platform.AppVersionEvent{
			{ID: "av-2", ServiceStackID: "svc-app", Status: platform.ReadVersionStatus(others), Sequence: 2},
			{ID: "av-1", ServiceStackID: "svc-app", Status: platform.ReadVersionStatus(status), Sequence: 1},
			{ID: "av-0", ServiceStackID: "svc-app", Status: platform.ReadVersionStatus(others), Sequence: 0},
		})
		keepSteps(stateDir, "proj-1", keptDeploySSH, map[string]any{
			"deploy": map[string]any{"buildFrom": 0, "buildId": "av-1", "result": map[string]any{
				"status": "BUILD_TRIGGERED", "mode": "ssh", "sourceService": "app", "targetService": "app", "targetServiceId": "svc-app",
				"message": "Build triggered from app to app via SSH", "monitorHint": "Build runs asynchronously."}},
			"input":   map[string]any{"targetService": "app", "setup": "prod"},
			"attempt": map[string]any{"attemptedAt": "2026-01-01T10:00:00Z", "setup": "prod", "strategy": "zcli"},
		}).release()
		takenUpBy(t, client, stateDir)
		if got := markedDeployed(t, stateDir, "app"); got != (status == "ACTIVE") {
			t.Errorf("%s: marked deployed %t, want %t", status, got, !got)
		}
	}
}
