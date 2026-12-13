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
