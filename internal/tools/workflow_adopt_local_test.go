// Tests for: workflow_adopt_local.go — the action="adopt-local" subaction
// that upgrades a local-only meta to local-stage by linking one runtime.
package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

func TestHandleAdoptLocal_ContainerEnv_Refused(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mock := platform.NewMock()

	result, _, err := handleAdoptLocal(
		context.Background(), mock, "p1", dir,
		WorkflowInput{TargetService: "api"},
		runtime.Info{InContainer: true},
	)
	if err != nil {
		t.Fatalf("handleAdoptLocal: %v", err)
	}
	if !result.IsError {
		t.Fatalf("container env should refuse adopt-local; got: %s", getTextContent(t, result))
	}
	text := getTextContent(t, result)
	if !strings.Contains(text, "local env") {
		t.Errorf("error should explain local-only scope; got:\n%s", text)
	}
}

func TestHandleAdoptLocal_MissingTarget_Refused(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{
		Hostname: "myproject", Mode: topology.PlanModeLocalOnly, BootstrappedAt: "2026-04-01",
	}); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
	mock := platform.NewMock()

	result, _, _ := handleAdoptLocal(
		context.Background(), mock, "p1", dir,
		WorkflowInput{},
		runtime.Info{},
	)
	if !result.IsError {
		t.Fatalf("missing targetService should error; got: %s", getTextContent(t, result))
	}
}

func TestHandleAdoptLocal_NoLocalMeta_Refused(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mock := platform.NewMock()

	result, _, _ := handleAdoptLocal(
		context.Background(), mock, "p1", dir,
		WorkflowInput{TargetService: "api"},
		runtime.Info{},
	)
	if !result.IsError {
		t.Fatalf("missing local meta should error; got: %s", getTextContent(t, result))
	}
	text := getTextContent(t, result)
	if !strings.Contains(text, "Auto-adopt") && !strings.Contains(text, "restart") {
		t.Errorf("error should hint at auto-adopt / restart; got:\n%s", text)
	}
}

func TestHandleAdoptLocal_AlreadyLinked_Refused(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// local-stage already — can't re-link via adopt-local.
	if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{
		Hostname: "myproject", Stages: []topology.StageRef{{Hostname: "existing"}}, Mode: topology.PlanModeLocalStage,
		BootstrappedAt: "2026-04-01",
	}); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
	mock := platform.NewMock()

	result, _, _ := handleAdoptLocal(
		context.Background(), mock, "p1", dir,
		WorkflowInput{TargetService: "other"},
		runtime.Info{},
	)
	if !result.IsError {
		t.Fatalf("already-linked meta should error; got: %s", getTextContent(t, result))
	}
	text := getTextContent(t, result)
	if !strings.Contains(text, "already linked") {
		t.Errorf("error should say 'already linked'; got:\n%s", text)
	}
}

func TestHandleAdoptLocal_TargetNotARuntime_Refused(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{
		Hostname: "myproject", Mode: topology.PlanModeLocalOnly, BootstrappedAt: "2026-04-01",
	}); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
	// The target is a managed service — reject, not a deploy target.
	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{
			ID: "db-1", Name: "db", Status: platform.ReadServiceStatus("ACTIVE"),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{
				ServiceStackTypeVersionName:  "postgresql@16",
				ServiceStackTypeCategoryName: "USER",
			},
		},
	})

	result, _, _ := handleAdoptLocal(
		context.Background(), mock, "p1", dir,
		WorkflowInput{TargetService: "db"},
		runtime.Info{},
	)
	if !result.IsError {
		t.Fatalf("managed-service target should error; got: %s", getTextContent(t, result))
	}
	text := getTextContent(t, result)
	if !strings.Contains(text, "managed service") {
		t.Errorf("error should explain managed-service rejection; got:\n%s", text)
	}
}

func TestHandleAdoptLocal_TargetNotFound_Refused(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{
		Hostname: "myproject", Mode: topology.PlanModeLocalOnly, BootstrappedAt: "2026-04-01",
	}); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
	mock := platform.NewMock() // no services at all

	result, _, _ := handleAdoptLocal(
		context.Background(), mock, "p1", dir,
		WorkflowInput{TargetService: "ghost"},
		runtime.Info{},
	)
	if !result.IsError {
		t.Fatalf("missing target should error; got: %s", getTextContent(t, result))
	}
	text := getTextContent(t, result)
	if !strings.Contains(text, "not found") {
		t.Errorf("error should say 'not found'; got:\n%s", text)
	}
}

func TestHandleAdoptLocal_LinksRuntime_UpgradesMode(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{
		Hostname: "myproject", Mode: topology.PlanModeLocalOnly,
		BootstrappedAt:  "2026-04-01",
		CloseDeployMode: topology.CloseModeManual,
	}); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{
			ID: "rt-1", Name: "apistage", Status: platform.ReadServiceStatus("ACTIVE"),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{
				ServiceStackTypeVersionName:  "nodejs@22",
				ServiceStackTypeCategoryName: "USER",
			},
			ActiveAppVersion: &platform.ActiveAppVersionDigest{ID: "av-1", Source: "CLI", Built: true},
		},
	})

	result, _, _ := handleAdoptLocal(
		context.Background(), mock, "p1", dir,
		WorkflowInput{TargetService: "apistage"},
		runtime.Info{},
	)
	if result.IsError {
		t.Fatalf("expected success; got: %s", getTextContent(t, result))
	}
	got, _ := workflow.ReadServiceMeta(dir, "myproject")
	if got.Mode != topology.PlanModeLocalStage {
		t.Errorf("Mode = %q, want local-stage", got.Mode)
	}
	if got.FirstStage().Hostname != "apistage" {
		t.Errorf("StageHostname = %q, want apistage", got.FirstStage().Hostname)
	}
	// Previous forced-manual close-mode reset because linkage expands options;
	// cleared to unset so the develop-strategy-review atom prompts on the
	// next status round-trip.
	if got.CloseDeployMode != topology.CloseModeUnset {
		t.Errorf("CloseDeployMode = %q, want unset after link (router prompts)", got.CloseDeployMode)
	}
	if got.CloseDeployModeConfirmed {
		t.Error("CloseDeployModeConfirmed should be cleared after link")
	}
	// ACTIVE target stamps FirstDeployedAt.
	if got.FirstDeployedAt == "" {
		t.Error("FirstDeployedAt empty — ACTIVE target at link time must stamp")
	}
}

// TestHandleAdoptLocal_StageStartedWithoutCode_NoStamp: linking a stage that
// holds only the startWithoutCode placeholder (ACTIVE, nothing deployed) leaves
// the first deploy ahead instead of stamping one that never happened.
func TestHandleAdoptLocal_StageStartedWithoutCode_NoStamp(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{
		Hostname: "myproject", Mode: topology.PlanModeLocalOnly,
		BootstrappedAt: "2026-04-01",
	}); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
	mock := platform.NewMock().WithServicesDirect([]platform.ServiceStack{
		{
			ID: "rt-1", Name: "apistage", Status: platform.ReadServiceStatus("ACTIVE"),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{
				ServiceStackTypeVersionName:  "nodejs@22",
				ServiceStackTypeCategoryName: "USER",
			},
			ActiveAppVersion: &platform.ActiveAppVersionDigest{ID: "av-1", Source: platform.AppVersionSourceNone},
		},
	})

	result, _, _ := handleAdoptLocal(
		context.Background(), mock, "p1", dir,
		WorkflowInput{TargetService: "apistage"},
		runtime.Info{},
	)
	if result.IsError {
		t.Fatalf("expected success; got: %s", getTextContent(t, result))
	}
	got, _ := workflow.ReadServiceMeta(dir, "myproject")
	if got.FirstStage().Hostname != "apistage" {
		t.Errorf("StageHostname = %q, want apistage", got.FirstStage().Hostname)
	}
	if got.FirstDeployedAt != "" {
		t.Errorf("FirstDeployedAt stamped for a stage holding only its placeholder; got %q", got.FirstDeployedAt)
	}
}

// A Swarm pool or Zerops Box is not an app runtime (spec-workflows.md §8
// PS-2): adopt-local refuses it as a local-stage deploy target and leaves the
// local meta untouched.
func TestAdoptLocal_PoolTarget_Refused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ host, typ, category string }{
		{"pool", "swarm@1", "USER"},
		{"poolvm", "swarm-vm@1", "USER"},
		{"box", "ubuntu/zbox@1", "STANDARD"},
	} {
		t.Run(tc.typ, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{
				Hostname: "myproject", Mode: topology.PlanModeLocalOnly, BootstrappedAt: "2026-04-01",
			}); err != nil {
				t.Fatalf("WriteServiceMeta: %v", err)
			}
			mock := platform.NewMock().WithServices([]platform.ServiceStack{
				poolSandboxStack("s1", tc.host, tc.typ, tc.category),
			})

			result, _, _ := handleAdoptLocal(
				context.Background(), mock, "p1", dir,
				WorkflowInput{TargetService: tc.host},
				runtime.Info{},
			)
			if !result.IsError {
				t.Fatalf("%s target should be refused; got: %s", tc.typ, getTextContent(t, result))
			}
			if text := getTextContent(t, result); !strings.Contains(text, "not an app runtime") {
				t.Errorf("refusal should say the target is not an app runtime; got:\n%s", text)
			}
			metas, err := workflow.ListServiceMetas(dir)
			if err != nil || len(metas) != 1 || metas[0].Mode != topology.PlanModeLocalOnly {
				t.Errorf("local meta must stay local-only after refusal; metas=%+v err=%v", metas, err)
			}
		})
	}
}
