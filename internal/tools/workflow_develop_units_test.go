package tools

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// witness: internal/tools/workflow_develop.go | case m.DevIsPool() && h == m.Hostname: → case false:
func TestDevelop_WDPoolScope_LegacyModeStillMapsPool(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		mode topology.Mode
	}{
		{name: "legacy local-stage record", mode: topology.PlanModeLocalStage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			engine := workflow.NewEngine(dir, workflow.EnvContainer, nil)
			if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{
				Hostname:         "apppool",
				Mode:             tc.mode,
				Stages:           []topology.StageRef{{Hostname: "appstage", SetupName: "app"}},
				DevPool:          &workflow.DevPoolRef{ServiceID: "svc-pool"},
				BootstrapSession: "session-1",
				BootstrappedAt:   "2026-11-30T12:00:00Z",
			}); err != nil {
				t.Fatal(err)
			}
			client := platform.NewMock().
				WithProject(&platform.Project{ID: "project-1", Name: "demo"}).
				WithServices([]platform.ServiceStack{
					{ID: "svc-pool", Name: "apppool", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeCategoryName: "USER", ServiceStackTypeVersionName: "swarm@1"}},
					{ID: "svc-stage", Name: "appstage", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeCategoryName: "USER", ServiceStackTypeVersionName: "nodejs@22"}},
				})

			result, _, err := handleDevelopBriefing(context.Background(), engine, client, "project-1",
				WorkflowInput{Intent: "fix the application", Scope: []string{"apppool"}},
				runtime.Info{InContainer: true}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if result.IsError {
				t.Fatalf("develop start refused pool scope: %s", extractText(result))
			}
			t.Cleanup(func() { _ = workflow.DeleteWorkSession(dir, os.Getpid()) })
			session, err := workflow.CurrentWorkSession(dir)
			if err != nil || session == nil {
				t.Fatalf("work session = %+v, %v", session, err)
			}
			if !slices.Equal(session.Services, []string{"appstage"}) {
				t.Fatalf("session services = %v, want [appstage]", session.Services)
			}
			if text := extractText(result); !strings.Contains(text, `apppool is the dev pool of ["appstage"]`) {
				t.Fatalf("briefing does not explain the mapped scope:\n%s", text)
			}
		})
	}
}

// witness: internal/tools/workflow_develop.go | m.Hostname == h && m.ModeFor(h) == topology.ModeStandard { → m.Hostname == h && m.ModeFor(h) == topology.ModeStandard && m.IsAdopted() {
// witness: internal/workflow/deploy_intent_targets.go | if roles[build.Hostname] != RoleOutOfScope { → if roles[build.Hostname] != RoleDeferred {
func TestDevelop_WDDevClose_CreatedPairClosesOnDevAlone(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		scope       []string
		push        topology.GitPushState
		firstDeploy string
		hq          *workflow.HQRepoRef
	}{
		{name: "first deploy", scope: []string{"appdev"}},
		{name: "explicit stage with push configured", scope: []string{"appdev", "api"}, push: topology.GitPushConfigured, firstDeploy: "2026-11-30T12:01:00Z", hq: &workflow.HQRepoRef{AppID: "app-1", Repo: "shop"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			engine := workflow.NewEngine(dir, workflow.EnvContainer, nil)
			if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{
				Hostname:         "appdev",
				Mode:             topology.PlanModeStandard,
				Stages:           []topology.StageRef{{Hostname: "api", SetupName: "api"}, {Hostname: "web", SetupName: "web"}},
				BootstrapSession: "session-1",
				BootstrappedAt:   "2026-11-30T12:00:00Z",
				CloseDeployMode:  topology.CloseModeAuto,
				GitPushState:     tc.push,
				HQ:               tc.hq,
				FirstDeployedAt:  tc.firstDeploy,
			}); err != nil {
				t.Fatal(err)
			}
			serviceType := platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}
			client := platform.NewMock().WithServices([]platform.ServiceStack{
				{ID: "svc-dev", Name: "appdev", ServiceStackTypeInfo: serviceType},
				{ID: "svc-api", Name: "api", ServiceStackTypeInfo: serviceType},
				{ID: "svc-web", Name: "web", ServiceStackTypeInfo: serviceType},
			})
			result, _, err := handleDevelopBriefing(context.Background(), engine, client, "project-1",
				WorkflowInput{Intent: "verify development", Scope: tc.scope}, runtime.Info{InContainer: true, MateEnabled: true}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if result.IsError {
				t.Fatalf("develop start failed: %s", extractText(result))
			}
			t.Cleanup(func() { _ = workflow.DeleteWorkSession(dir, os.Getpid()) })
			ws, err := workflow.CurrentWorkSession(dir)
			if err != nil || ws == nil {
				t.Fatalf("work session = %+v, %v", ws, err)
			}
			if !slices.Equal(ws.Services, []string{"api", "appdev", "web"}) || !slices.Equal(workflow.RequiredServices(ws), []string{"appdev"}) {
				t.Fatalf("services = %v, required = %v, want both stages visible and only appdev required", ws.Services, workflow.RequiredServices(ws))
			}
			const at = "2026-12-01T12:00:00Z"
			ws.Deploys = map[string][]workflow.DeployAttempt{"appdev": {{AttemptedAt: at, End: landed("av-1", at)}}}
			ws.Verifies = map[string][]workflow.VerifyAttempt{"appdev": {{AttemptedAt: at, PassedAt: at, Passed: true}}}
			if !workflow.EvaluateAutoClose(dir, ws) {
				t.Fatalf("dev deployed and verified, session still waiting: %+v", workflow.AutoCloseProgressOf(dir, ws))
			}
		})
	}
}

// A pair that pushes to a repository of its own is delivered by that push,
// which builds the stage: the session waits for it.
// witness: internal/tools/workflow_develop.go | m.GitPushState == topology.GitPushConfigured && !m.CodeInHQ() → false
func TestDevelop_WDOwnRepo_APushToItsOwnRepositoryClosesOnTheStage(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	engine := workflow.NewEngine(dir, workflow.EnvContainer, nil)
	if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{
		Hostname:         "appdev",
		Mode:             topology.PlanModeStandard,
		Stages:           []topology.StageRef{{Hostname: "api", SetupName: "api"}},
		BootstrapSession: "session-1",
		BootstrappedAt:   "2026-11-30T12:00:00Z",
		CloseDeployMode:  topology.CloseModeAuto,
		GitPushState:     topology.GitPushConfigured,
		FirstDeployedAt:  "2026-11-30T12:01:00Z",
	}); err != nil {
		t.Fatal(err)
	}
	serviceType := platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}
	client := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "svc-dev", Name: "appdev", ServiceStackTypeInfo: serviceType},
		{ID: "svc-api", Name: "api", ServiceStackTypeInfo: serviceType},
	})
	result, _, err := handleDevelopBriefing(context.Background(), engine, client, "project-1",
		WorkflowInput{Intent: "ship the form", Scope: []string{"appdev"}}, runtime.Info{InContainer: true, MateEnabled: true}, nil)
	if err != nil || result.IsError {
		t.Fatalf("develop start failed: %v, %s", err, extractText(result))
	}
	t.Cleanup(func() { _ = workflow.DeleteWorkSession(dir, os.Getpid()) })
	ws, err := workflow.CurrentWorkSession(dir)
	if err != nil || ws == nil {
		t.Fatalf("work session = %+v, %v", ws, err)
	}
	const at = "2026-12-01T12:00:00Z"
	ws.Deploys = map[string][]workflow.DeployAttempt{"api": {{AttemptedAt: at, End: landed("av-1", at)}}}
	ws.Verifies = map[string][]workflow.VerifyAttempt{"api": {{AttemptedAt: at, PassedAt: at, Passed: true}}}
	if !workflow.EvaluateAutoClose(dir, ws) {
		t.Fatalf("the push built and verified the stage, session still waiting: %+v", workflow.AutoCloseProgressOf(dir, ws))
	}
}

// witness: internal/tools/workflow_develop.go | if input.Intent == "" { → if false {
func TestDevelop_WDIntent_EmptyRefusedBeforeSession(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, intent string
	}{
		{name: "empty"},
		{name: "whitespace", intent: " \t\n "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			engine := workflow.NewEngine(dir, workflow.EnvContainer, nil)
			result, _, err := handleDevelopBriefing(context.Background(), engine, nil, "project-1",
				WorkflowInput{Intent: tc.intent, Scope: []string{"appstage"}}, runtime.Info{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			text := extractText(result)
			if !result.IsError || !strings.Contains(text, platform.ErrInvalidParameter) || !strings.Contains(strings.ToLower(text), "intent") {
				t.Fatalf("empty intent result = %s", text)
			}
			if session, err := workflow.CurrentWorkSession(dir); err != nil || session != nil {
				t.Fatalf("empty intent changed session state: %+v, %v", session, err)
			}
		})
	}
}
