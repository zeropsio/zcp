package workflow

import (
	"slices"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/deployend"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

func deploySession(t *testing.T, attempts ...DeployAttempt) string {
	t.Helper()
	dir := t.TempDir()
	ws := NewWorkSession("p1", string(EnvContainer), "task", []string{"appdev"})
	ws.CreatedAt = "2026-04-26T09:00:00Z"
	if err := SaveWorkSession(dir, ws); err != nil {
		t.Fatal(err)
	}
	for _, attempt := range attempts {
		if err := RecordDeployAttempt(dir, "appdev", attempt); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func deploysOf(t *testing.T, dir string) (*WorkSession, []DeployAttempt) {
	t.Helper()
	ws, err := CurrentWorkSession(dir)
	if err != nil || ws == nil {
		t.Fatalf("session = %v, %v", ws, err)
	}
	return ws, ws.Deploys["appdev"]
}

// witness: internal/workflow/work_session.go | for at > 0 && begunAfter( → for false && begunAfter(
func TestDeploys_DOLast_TheOneThatBeganLastDecides(t *testing.T) {
	first := DeployAttempt{AttemptedAt: "2026-04-26T10:00:00Z", End: landed("v1", "2026-04-26T10:09:00Z")}
	second := DeployAttempt{AttemptedAt: "2026-04-26T10:01:00Z", End: failed(platform.BuildStatusBuildFailed, "npm ci failed")}
	for name, ended := range map[string][]DeployAttempt{"in order": {first, second}, "the first one last": {second, first}} {
		t.Run(name, func(t *testing.T) {
			ws, deploys := deploysOf(t, deploySession(t, ended...))
			if len(deploys) != 2 || !deploys[1].End.Failed() {
				t.Fatalf("deploys = %+v, want the failed one last", deploys)
			}
			ws.Verifies = map[string][]VerifyAttempt{"appdev": {{AttemptedAt: "2026-04-26T10:10:00Z", PassedAt: "2026-04-26T10:10:00Z", Passed: true}}}
			if EvaluateAutoClose(t.TempDir(), ws) {
				t.Error("the task closes on a deploy that failed")
			}
		})
	}
}

// witness: internal/workflow/work_session.go | if attempt.End.Version() != "" { → if true {
func TestDeploys_DOOpen_ARefusedOneHidesNoRunningBuild(t *testing.T) {
	now := time.Date(2026, 4, 26, 10, 5, 0, 0, time.UTC)
	building := &platform.AppVersionEvent{ID: "v1", Status: platform.BuildStatusBuilding.Status()}
	runs := DeployAttempt{AttemptedAt: "2026-04-26T10:00:00Z", End: deployend.Unseen("appdev", building, "", now)}
	refused := DeployAttempt{AttemptedAt: "2026-04-26T10:04:00Z", End: deployend.NotSent("appdev", topology.FailureClassConfig, "no such setup", "", now)}
	newer := DeployAttempt{AttemptedAt: "2026-04-26T10:04:00Z", End: landed("v2", "2026-04-26T10:04:30Z")}

	dir := deploySession(t, runs, refused)
	ws, _ := deploysOf(t, dir)
	open, found := OpenDeploy(ws, "appdev")
	if !found || open.End.Version() != "v1" {
		t.Fatalf("open = %+v, %t, want v1", open, found)
	}
	if err := SettleDeploy(dir, "appdev", open, landed("v1", "2026-04-26T10:06:00Z")); err != nil {
		t.Fatal(err)
	}
	if _, deploys := deploysOf(t, dir); len(deploys) != 2 || !deploys[0].End.Deployed() || !deploys[1].End.Failed() {
		t.Errorf("deploys = %+v, want v1 deployed in its own place", deploys)
	}

	ws, _ = deploysOf(t, deploySession(t, runs, newer))
	if open, found := OpenDeploy(ws, "appdev"); found {
		t.Errorf("a deploy that a newer version followed is still asked about: %+v", open)
	}
}

// witness: internal/workflow/build_plan.go | return cmp.Compare(a.kind, b.kind) → return -cmp.Compare(a.kind, b.kind)
func TestPlan_DONext_OpenThenFailedThenMissingThenVerify(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 4, 26, 10, 5, 0, 0, time.UTC)
	unread := func(service string) deployend.End { return deployend.Unseen(service, nil, "not allowed", now) }
	info := func(end deployend.End) []DeployInfo { return []DeployInfo{{At: end.At(), End: end}} }
	deploys := map[string][]DeployInfo{
		"open":   info(unread("open")),
		"failed": info(failed(platform.BuildStatusBuildFailed, "npm ci failed")),
		"verify": info(landed("v1", "2026-04-26T10:00:00Z")),
		"later":  info(unread("later")),
	}
	want := []string{"open", "failed", "missing", "verify", "later"}
	services := make([]ServiceSnapshot, 0, len(want))
	for _, host := range want {
		services = append(services, ServiceSnapshot{Hostname: host, RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeSimple})
	}
	for _, order := range [][]string{want, {"later", "verify", "missing", "failed", "open"}, {"missing", "later", "open", "verify", "failed"}} {
		env := StateEnvelope{Phase: PhaseDevelopActive, Services: services, WorkSession: &WorkSessionSummary{
			Services: order, Deploys: deploys, Roles: map[string]string{"later": RoleDeferred},
		}}
		got := make([]string, 0, len(want))
		for _, step := range developSteps(env) {
			got = append(got, step.host)
		}
		if !slices.Equal(got, want) {
			t.Errorf("named %v: steps %v, want %v", order, got, want)
		}
		if plan := BuildPlan(env); plan.Primary.Tool != "zerops_workflow" || plan.Primary.Args["targetService"] != "open" {
			t.Errorf("named %v: primary %+v, want the open deploy's end", order, plan.Primary)
		}
	}
}

// witness: internal/workflow/deploy_intent_targets.go | if len(hosts) == 0 { → if len(hosts) < 99 {
func TestPlan_DOPushed_ASourceIsPlannedAsWhatItsPushesBuild(t *testing.T) {
	t.Parallel()
	env := StateEnvelope{
		Phase: PhaseDevelopActive,
		Services: []ServiceSnapshot{
			{Hostname: "appdev", Deployed: true, RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Stages: []topology.StageRef{{Hostname: "appstage", SetupName: "prod"}}, CloseDeployMode: topology.CloseModeAuto, GitPushState: topology.GitPushConfigured, BuildIntegration: topology.BuildIntegrationActions},
			{Hostname: "appstage", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStage},
		},
		WorkSession: &WorkSessionSummary{Services: []string{"appdev"}},
	}
	if steps := developSteps(env); len(steps) != 1 || steps[0].host != "appstage" {
		t.Errorf("steps = %+v, want appstage alone", steps)
	}
}

// witness: internal/workflow/build_plan.go | case last.End.Cancelled(): → case false:
func TestPlan_DOCancelled_NoDeployIsPlannedOverACancel(t *testing.T) {
	t.Parallel()
	env := planEnvelope(PhaseDevelopActive)
	cancelled := failed(platform.AppVersionStatusCanceled, "")
	env.WorkSession = &WorkSessionSummary{Services: []string{"appdev"}, Deploys: map[string][]DeployInfo{"appdev": {{End: cancelled}}}}
	plan := BuildPlan(env)
	if plan.Primary.Tool != "" || plan.Primary.Label != cancelled.Next() {
		t.Errorf("the plan says %+v, the deploy's end %q", plan.Primary, cancelled.Next())
	}
}
