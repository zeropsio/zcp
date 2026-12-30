package tools

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/deployend"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// witness: internal/tools/workflow_record_deploy.go | if createdErr == nil && created.Before(pushed.at) && version.ID != open.Version() { → if createdErr == nil && created.Before(time.Time{}) {
// witness: internal/tools/workflow_record_deploy.go | && attempt.End.Deployed() → && attempt.End.Failed()
func TestRecordDeploy_BWRecordPush_RefusesABuildOlderThanThePush(t *testing.T) {
	dir := t.TempDir()
	if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{Hostname: "appdev", Mode: topology.PlanModeStandard, BootstrappedAt: "2026-11-25",
		CloseDeployMode: topology.CloseModeAuto, GitPushState: topology.GitPushConfigured, RemoteURL: "https://git.example.com/a/app",
		Stages: []topology.StageRef{{Hostname: "app", SetupName: "app"}, {Hostname: "worker", SetupName: "worker"}}}); err != nil {
		t.Fatal(err)
	}
	ws := workflow.NewWorkSession("proj-1", string(workflow.EnvContainer), "ship it", []string{"appdev", "app"})
	ws.CreatedAt = "2026-12-23T03:00:00Z"
	if err := workflow.SaveWorkSession(dir, ws); err != nil {
		t.Fatal(err)
	}
	for stage, end := range map[string]deployend.End{"app": stillBuilding(""), "worker": landed("av-1", "2026-12-23T04:00:12Z")} {
		if err := workflow.RecordDeployAttempt(dir, stage, workflow.DeployAttempt{AttemptedAt: "2026-12-23T04:00:10Z", Strategy: deployStrategyGitPush, End: end}); err != nil {
			t.Fatal(err)
		}
	}
	if session, _ := workflow.CurrentWorkSession(dir); lastPushTo(session, "worker").at.IsZero() {
		t.Error("the push is not known as one to the pair's second stage")
	}
	for created, lands := range map[string]bool{"2026-12-23T04:00:09.900Z": false, "2026-12-23T04:00:14.100Z": true} {
		client := aiKeyMock().WithServiceAppVersions("svc-app", []platform.AppVersionEvent{
			{ID: "av-2", ServiceStackID: "svc-app", Source: "GIT", Status: platform.AppVersionStatusActive.Status(), Sequence: 2, Build: &platform.BuildInfo{}, Created: created}})
		result, _, err := handleRecordDeploy(t.Context(), KeptCallDeps{Client: client, ProjectID: "proj-1", StateDir: dir}, WorkflowInput{TargetService: "appdev"})
		if err != nil {
			t.Fatal(err)
		}
		text := getTextContent(t, result)
		if result.IsError == lands || !strings.Contains(text, "av-2, created "+created) {
			t.Errorf("a build of %s: error %v, %s", created, result.IsError, text)
		}
		if older := strings.Contains(text, "is older than the push of 2026-12-23T04:00:10Z"); older == lands {
			t.Errorf("a build of %s: says it is older: %v", created, older)
		}
	}
}

// witness: internal/tools/workflow_record_deploy.go | !at.Before(last.at) → at.After(last.at)
func TestRecordDeploy_BWRecordTie_UsesTheLastPushInTheSameSecond(t *testing.T) {
	const at = "2026-12-23T04:00:10Z"
	for name, first := range map[string]deployend.End{"open": stillBuilding(""), "deployed": landed("av-1", at)} {
		ws := &workflow.WorkSession{Deploys: map[string][]workflow.DeployAttempt{"app": {
			{AttemptedAt: at, Strategy: deployStrategyGitPush, SHA: "1111111", End: first},
			{AttemptedAt: at, Strategy: deployStrategyGitPush, SHA: "2222222", End: stillBuilding("")},
		}}}
		if got := lastPushTo(ws, "app"); got.commit != "2222222" || got.at.Format(time.RFC3339) != at {
			t.Errorf("first push %s: build lookup uses %+v, want 2222222 at %s", name, got, at)
		}
	}
}

// witness: internal/tools/workflow_record_deploy.go | AttemptedAt: begun, → AttemptedAt: time.Now().UTC().Format(time.RFC3339),
// witness: internal/tools/workflow_record_deploy.go | case errors.Is(err, workflow.ErrBegunBeforeTask): → case false:
func TestRecordDeploy_BWRecordTime_CountsForTheTaskItBeganIn(t *testing.T) {
	const taskOpened = "2026-12-23T03:00:00Z"
	finish := "2026-12-23T04:01:00.200Z"
	for created, counts := range map[string]bool{"2026-12-23T02:59:00.900Z": false, "2026-12-23T03:59:00.900Z": true} {
		dir := t.TempDir()
		if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{Hostname: "app", Mode: topology.PlanModeSimple, BootstrappedAt: "2026-11-25"}); err != nil {
			t.Fatal(err)
		}
		ws := workflow.NewWorkSession("proj-1", string(workflow.EnvContainer), "ship it", []string{"app"})
		ws.CreatedAt = taskOpened
		if err := workflow.SaveWorkSession(dir, ws); err != nil {
			t.Fatal(err)
		}
		client := aiKeyMock().WithServiceAppVersions("svc-app", []platform.AppVersionEvent{
			{ID: "av-2", ServiceStackID: "svc-app", Source: "GIT", Status: platform.AppVersionStatusActive.Status(), Sequence: 2,
				Build: &platform.BuildInfo{PipelineFinish: &finish}, Created: created, LastUpdate: "2026-12-23T09:00:00Z"}})
		result, _, err := handleRecordDeploy(t.Context(), KeptCallDeps{Client: client, ProjectID: "proj-1", StateDir: dir}, WorkflowInput{TargetService: "app"})
		if err != nil || result.IsError {
			t.Fatalf("a build of %s: %v, %s", created, err, getTextContent(t, result))
		}
		if says := strings.Contains(getTextContent(t, result), "does not count as the task's deploy"); says == counts {
			t.Errorf("a build of %s: the answer says it does not count: %t", created, says)
		}
		now, err := workflow.CurrentWorkSession(dir)
		if err != nil {
			t.Fatal(err)
		}
		attempts := now.Deploys["app"]
		if counts != (len(attempts) == 1) {
			t.Errorf("a build of %s: the task holds %+v", created, attempts)
		}
		other := workflow.NewWorkSession("proj-1", string(workflow.EnvContainer), "another part", []string{"web"})
		if err := workflow.SaveWorkSession(dir, other); err != nil {
			t.Fatal(err)
		}
		if result, _, err := handleRecordDeploy(t.Context(), KeptCallDeps{Client: client, ProjectID: "proj-1", StateDir: dir}, WorkflowInput{TargetService: "app"}); err != nil || strings.Contains(getTextContent(t, result), "does not count") {
			t.Errorf("a service outside the task is told of the task's deploy: %v", err)
		}
		if counts && len(attempts) == 1 && (attempts[0].AttemptedAt != "2026-12-23T03:59:00Z" || !attempts[0].End.At().Equal(time.Date(2026, 12, 23, 4, 1, 0, 200_000_000, time.UTC))) {
			t.Errorf("the attempt = %+v, want the build's own times", attempts[0])
		}
	}
}

// witness: internal/tools/workflow_record_deploy.go | if end.Deployed() { → if true {
func TestRecordDeploy_BWRecord_ReadsTheServicesOwnVersionList(t *testing.T) {
	t.Parallel()
	for status, lands := range map[string]bool{platform.AppVersionStatusActive.String(): true, platform.BuildStatusBuildFailed.String(): false, platform.BuildStatusBuilding.String(): false} {
		dir := t.TempDir()
		if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{Hostname: "app", Mode: topology.PlanModeSimple, BootstrappedAt: "2026-11-25"}); err != nil {
			t.Fatal(err)
		}
		client := aiKeyMock().WithServiceAppVersions("svc-app", []platform.AppVersionEvent{
			{ID: "av-2", ServiceStackID: "svc-app", Source: "CLI", Status: platform.ReadVersionStatus(status), Sequence: 2, Build: &platform.BuildInfo{}, Created: "2026-01-01T00:00:00Z"}})
		result, _, err := handleRecordDeploy(t.Context(), KeptCallDeps{Client: client, ProjectID: "proj-1", StateDir: dir}, WorkflowInput{TargetService: "app"})
		if err != nil || result.IsError {
			t.Fatalf("a %s build: %v %s", status, err, getTextContent(t, result))
		}
		if meta, _ := workflow.FindServiceMeta(dir, "app"); (meta.FirstDeployedAt != "") != lands {
			t.Errorf("a %s build: first deploy %q", status, meta.FirstDeployedAt)
		}
	}
	if _, _, none := (KeptCallDeps{Client: aiKeyMock(), ProjectID: "proj-1"}).readDeployEnd(t.Context(), "app", workflow.DeployAttempt{}, sentPush{}); none == nil {
		t.Error("a service with no build is recorded as deployed")
	}
}

// witness: internal/tools/workflow_record_deploy.go | if attempt.Setup != "" { → if false {
func TestRecordDeploy_BWRecordSetup_RetryKeepsTheSelectedSetup(t *testing.T) {
	client := aiKeyMock().WithServiceAppVersions("svc-app", []platform.AppVersionEvent{
		{ID: "av-1", ServiceStackID: "svc-app", Status: platform.BuildStatusDeployFailed.Status()},
	})
	d := KeptCallDeps{Client: client, ProjectID: "proj-1"}
	asked := time.Date(2026, 12, 23, 4, 0, 10, 0, time.UTC)
	for setup, want := range map[string]string{
		"prod": `targetService="app" appVersion="latest" setup="prod".`,
		"":     `targetService="app" appVersion="latest".`,
	} {
		attempt := workflow.DeployAttempt{AttemptedAt: asked.Format(time.RFC3339), Strategy: deployStrategyAppVersionLabel, Setup: setup,
			End: deployend.Unseen("app", &platform.AppVersionEvent{ID: "av-1"}, "lost answer", asked)}
		result, _, refusal := d.readDeployEnd(t.Context(), "app", attempt, sentPush{})
		if refusal != nil {
			t.Fatal(getTextContent(t, refusal))
		}
		if got := result.End.Next(); !strings.Contains(got, want) {
			t.Errorf("setup %q: retry %q, want %q", setup, got, want)
		}
	}
}

// witness: internal/tools/workflow_record_deploy.go | last.commit = attempt.SHA → last.commit = attempt.SHA[:0]
// witness: internal/ops/logs_build.go | if topology.VersionBuiltFrom(version.Name, commit) { → if false {
func TestRecordDeploy_BWRecordCommit_ReadsTheBuildOfThePushedCommit(t *testing.T) {
	const ours, theirs = "1111111aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "2222222bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for _, tc := range []struct {
		name    string
		built   bool // our build is there, and failed
		refused bool
		says    string
	}{
		{"ours failed before another's success", true, false, "av-ours"},
		{"ours has not appeared", false, true, "no build of app is known to be of the pushed commit 1111111"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{Hostname: "app", Mode: topology.PlanModeSimple, BootstrappedAt: "2026-11-25",
				GitPushState: topology.GitPushConfigured, BuildIntegration: topology.BuildIntegrationActions}); err != nil {
				t.Fatal(err)
			}
			ws := workflow.NewWorkSession("proj-1", string(workflow.EnvLocal), "ship it", []string{"app"})
			ws.CreatedAt = "2026-12-23T03:00:00Z"
			if err := workflow.SaveWorkSession(dir, ws); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = workflow.DeleteWorkSession(dir, os.Getpid()) })
			if err := recordGitPush(dir, []string{"app"}, "", ours, time.Date(2026, 12, 23, 4, 0, 0, 0, time.UTC)); err != nil {
				t.Fatal(err)
			}
			versions := []platform.AppVersionEvent{{ID: "av-theirs", ServiceStackID: "svc-app", Source: "CLI", Status: platform.AppVersionStatusActive.Status(), Sequence: 2,
				Build: &platform.BuildInfo{}, Created: "2026-12-23T04:00:30Z"}}
			if tc.built {
				versions = append(versions, platform.AppVersionEvent{ID: "av-ours", ServiceStackID: "svc-app", Source: "CLI", Status: platform.BuildStatusBuildFailed.Status(), Sequence: 1,
					Build: &platform.BuildInfo{}, Created: "2026-12-23T04:00:10Z"})
			}
			client := aiKeyMock().WithServiceAppVersions("svc-app", versions).WithProjectProcesses([]platform.Process{
				{ID: "p-1", AppVersion: &platform.ProcessAppVersion{ID: "av-theirs", Name: "main " + theirs[:7]}},
				{ID: "p-2", AppVersion: &platform.ProcessAppVersion{ID: "av-ours", Name: "main " + ours[:7]}},
			})
			result, _, err := handleRecordDeploy(t.Context(), KeptCallDeps{Client: client, ProjectID: "proj-1", StateDir: dir}, WorkflowInput{TargetService: "app"})
			if err != nil {
				t.Fatal(err)
			}
			if said := getTextContent(t, result); result.IsError != tc.refused || !strings.Contains(said, tc.says) {
				t.Errorf("error %v, %s", result.IsError, said)
			}
			if meta, _ := workflow.FindServiceMeta(dir, "app"); meta.FirstDeployedAt != "" {
				t.Error("another push's build is recorded as this one's deploy")
			}
		})
	}
}
