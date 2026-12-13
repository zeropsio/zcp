package tools

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

func TestCheckProvision_AllServicesExist_Pass(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "s1", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE")},
		{ID: "s2", Name: "appstage", Status: platform.ReadServiceStatus("NEW")},
		{ID: "s3", Name: "db", Status: platform.ReadServiceStatus("ACTIVE")},
	}).WithServiceEnv("s3", []platform.ServiceEnvVar{{Key: "connectionString", Content: "pg://..."}})

	plan := &workflow.ServicePlan{
		Targets: []workflow.BootstrapTarget{{
			Runtime: workflow.RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "appstage"},
			Dependencies: []workflow.Dependency{
				{Hostname: "db", Type: "postgresql@16", Mode: "NON_HA", Resolution: "CREATE"},
			},
		}},
	}

	checker := checkProvision(mock, nil, "proj-1", nil)
	result, err := checker(context.Background(), plan, nil)
	if err != nil {
		t.Fatalf("checker error: %v", err)
	}
	if !result.Passed {
		t.Errorf("expected pass, got fail: %s", result.Summary)
		for _, c := range result.Checks {
			t.Logf("  %s: %s %s", c.Name, c.Status, c.Detail)
		}
	}
}

// TestCheckProvision_SearchLagsTheDirectRead_Pass: right after an import the
// service search (Elasticsearch) can still read a service CREATING that a
// direct read already sees ACTIVE — the state the agent just waited for
// through zerops_discover. The check reads the project's services lag-free,
// so it agrees with discover instead of failing the step.
func TestCheckProvision_SearchLagsTheDirectRead_Pass(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "s1", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE")},
		{ID: "s2", Name: "appstage", Status: platform.ReadServiceStatus("NEW")},
		{ID: "s3", Name: "db", Status: platform.ReadServiceStatus("CREATING")},
	}).WithServicesDirect([]platform.ServiceStack{
		{ID: "s1", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE")},
		{ID: "s2", Name: "appstage", Status: platform.ReadServiceStatus("NEW")},
		{ID: "s3", Name: "db", Status: platform.ReadServiceStatus("ACTIVE")},
	}).WithServiceEnv("s3", []platform.ServiceEnvVar{{Key: "connectionString", Content: "pg://..."}})

	plan := &workflow.ServicePlan{
		Targets: []workflow.BootstrapTarget{{
			Runtime: workflow.RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "appstage"},
			Dependencies: []workflow.Dependency{
				{Hostname: "db", Type: "postgresql@16", Mode: "NON_HA", Resolution: "CREATE"},
			},
		}},
	}

	checker := checkProvision(mock, nil, "proj-1", nil)
	result, err := checker(context.Background(), plan, nil)
	if err != nil {
		t.Fatalf("checker error: %v", err)
	}
	if !result.Passed {
		t.Errorf("expected pass on the direct read's ACTIVE, got fail: %s", result.Summary)
		for _, c := range result.Checks {
			t.Logf("  %s: %s %s", c.Name, c.Status, c.Detail)
		}
	}
}

func TestCheckProvision_ActiveStatus_Pass(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "s1", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE")},
		{ID: "s2", Name: "appstage", Status: platform.ReadServiceStatus("READY_TO_DEPLOY")},
		{ID: "s3", Name: "db", Status: platform.ReadServiceStatus("ACTIVE")},
	}).WithServiceEnv("s3", []platform.ServiceEnvVar{{Key: "connectionString", Content: "pg://..."}})

	plan := &workflow.ServicePlan{
		Targets: []workflow.BootstrapTarget{{
			Runtime: workflow.RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "appstage"},
			Dependencies: []workflow.Dependency{
				{Hostname: "db", Type: "postgresql@16", Mode: "NON_HA", Resolution: "CREATE"},
			},
		}},
	}

	checker := checkProvision(mock, nil, "proj-1", nil)
	result, err := checker(context.Background(), plan, nil)
	if err != nil {
		t.Fatalf("checker error: %v", err)
	}
	if !result.Passed {
		t.Errorf("expected pass for ACTIVE status, got fail: %s", result.Summary)
		for _, c := range result.Checks {
			t.Logf("  %s: %s %s", c.Name, c.Status, c.Detail)
		}
	}
}

func TestCheckProvision_MissingService_Fail(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "s1", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE")},
	})

	plan := &workflow.ServicePlan{
		Targets: []workflow.BootstrapTarget{{
			Runtime: workflow.RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "appstage"},
			Dependencies: []workflow.Dependency{
				{Hostname: "db", Type: "postgresql@16", Resolution: "CREATE"},
			},
		}},
	}

	checker := checkProvision(mock, nil, "proj-1", nil)
	result, err := checker(context.Background(), plan, nil)
	if err != nil {
		t.Fatalf("checker error: %v", err)
	}
	if result.Passed {
		t.Error("expected fail for missing db service")
	}

	hasFail := false
	for _, c := range result.Checks {
		if c.Status == "fail" && c.Name == "db_exists" {
			hasFail = true
		}
	}
	if !hasFail {
		t.Error("expected a fail check for db_exists")
	}
}

func TestCheckProvision_NoEnvVars_Fail(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "s1", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE")},
		{ID: "s2", Name: "db", Status: platform.ReadServiceStatus("ACTIVE")},
	})
	// db has no env vars configured

	plan := &workflow.ServicePlan{
		Targets: []workflow.BootstrapTarget{{
			Runtime: workflow.RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "appstage"},
			Dependencies: []workflow.Dependency{
				{Hostname: "db", Type: "postgresql@16", Resolution: "CREATE"},
			},
		}},
	}

	checker := checkProvision(mock, nil, "proj-1", nil)
	result, err := checker(context.Background(), plan, nil)
	if err != nil {
		t.Fatalf("checker error: %v", err)
	}
	if result.Passed {
		t.Error("expected fail for missing env vars on db")
	}
}

func TestCheckProvision_SharedStorage_SkipEnvCheck(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "s1", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE")},
		{ID: "s2", Name: "files", Status: platform.ReadServiceStatus("ACTIVE")},
	})
	// shared-storage has no env vars — should not be checked

	plan := &workflow.ServicePlan{
		Targets: []workflow.BootstrapTarget{{
			Runtime: workflow.RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "simple"},
			Dependencies: []workflow.Dependency{
				{Hostname: "files", Type: "shared-storage@1", Resolution: "CREATE"},
			},
		}},
	}

	checker := checkProvision(mock, nil, "proj-1", nil)
	result, err := checker(context.Background(), plan, nil)
	if err != nil {
		t.Fatalf("checker error: %v", err)
	}
	if !result.Passed {
		t.Errorf("expected pass (storage should skip env check): %s", result.Summary)
		for _, c := range result.Checks {
			t.Logf("  %s: %s %s", c.Name, c.Status, c.Detail)
		}
	}
}

func TestCheckProvision_ObjectStorage_SkipEnvCheck(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "s1", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE")},
		{ID: "s2", Name: "storage", Status: platform.ReadServiceStatus("ACTIVE")},
	})

	plan := &workflow.ServicePlan{
		Targets: []workflow.BootstrapTarget{{
			Runtime: workflow.RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "simple"},
			Dependencies: []workflow.Dependency{
				{Hostname: "storage", Type: "object-storage@1", Resolution: "CREATE"},
			},
		}},
	}

	checker := checkProvision(mock, nil, "proj-1", nil)
	result, err := checker(context.Background(), plan, nil)
	if err != nil {
		t.Fatalf("checker error: %v", err)
	}
	if !result.Passed {
		t.Errorf("expected pass (object-storage should skip env check): %s", result.Summary)
	}
}

func TestCheckProvision_NilPlan_ReturnsNil(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock()
	checker := checkProvision(mock, nil, "proj-1", nil)
	result, err := checker(context.Background(), nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != nil {
		t.Error("expected nil result for nil plan")
	}
}

func TestCheckProvision_APIError_ReturnsError(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().WithError("ListServicesDirect", fmt.Errorf("API down"))
	plan := &workflow.ServicePlan{
		Targets: []workflow.BootstrapTarget{{
			Runtime: workflow.RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "appstage"},
		}},
	}
	checker := checkProvision(mock, nil, "proj-1", nil)
	_, err := checker(context.Background(), plan, nil)
	if err == nil {
		t.Fatal("expected error from API failure")
	}
}

func TestBuildStepChecker_UnknownStep_ReturnsNil(t *testing.T) {
	t.Parallel()
	checker := buildStepChecker("discover", nil, nil, "", nil, nil, "", nil, runtime.Info{})
	if checker != nil {
		t.Error("expected nil checker for unknown step 'discover'")
	}
}

func TestBuildStepChecker_KnownSteps(t *testing.T) {
	t.Parallel()
	// Option A: only provision has a checker. Discover and close have no checker;
	// retry on provision hard-stops and escalates to the user rather than iterating.
	tests := []struct {
		step    string
		wantNil bool
	}{
		{"provision", false},
		{"close", true},
		{"discover", true},
		{"unknown", true},
	}
	for _, tt := range tests {
		t.Run(tt.step, func(t *testing.T) {
			t.Parallel()
			mock := platform.NewMock()
			checker := buildStepChecker(tt.step, mock, nil, "proj-1", nil, nil, t.TempDir(), nil, runtime.Info{})
			if tt.wantNil && checker != nil {
				t.Errorf("expected nil checker for step %q", tt.step)
			}
			if !tt.wantNil && checker == nil {
				t.Errorf("expected non-nil checker for step %q", tt.step)
			}
		})
	}
}

func TestCheckProvision_StoresDiscoveredEnvVars(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	eng := workflow.NewEngine(dir, workflow.EnvLocal, nil)

	// Start a bootstrap session.
	_, err := eng.BootstrapStart("proj-1", "test intent")
	if err != nil {
		t.Fatalf("BootstrapStart: %v", err)
	}

	// Submit plan to complete discover step.
	_, err = eng.BootstrapCompletePlan([]workflow.BootstrapTarget{{
		Runtime: workflow.RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "appstage"},
		Dependencies: []workflow.Dependency{
			{Hostname: "db", Type: "postgresql@16", Mode: "NON_HA", Resolution: "CREATE"},
		},
	}}, nil, nil)
	if err != nil {
		t.Fatalf("BootstrapCompletePlan: %v", err)
	}

	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "s1", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE")},
		{ID: "s2", Name: "appstage", Status: platform.ReadServiceStatus("NEW")},
		{ID: "s3", Name: "db", Status: platform.ReadServiceStatus("ACTIVE")},
	}).WithServiceEnv("s3", []platform.ServiceEnvVar{
		{Key: "connectionString", Content: "pg://..."},
		{Key: "port", Content: "5432"},
		{Key: "user", Content: "zerops"},
	})

	state, err := eng.GetState()
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}

	checker := checkProvision(mock, nil, "proj-1", eng)
	result, err := checker(context.Background(), state.Bootstrap.Plan, state.Bootstrap)
	if err != nil {
		t.Fatalf("checker error: %v", err)
	}
	if !result.Passed {
		t.Errorf("expected pass: %s", result.Summary)
	}

	// Verify env vars were stored.
	state, err = eng.GetState()
	if err != nil {
		t.Fatalf("GetState after check: %v", err)
	}
	if state.Bootstrap.DiscoveredEnvVars == nil {
		t.Fatal("DiscoveredEnvVars should not be nil after provision check")
	}
	dbVars := state.Bootstrap.DiscoveredEnvVars["db"]
	if len(dbVars) != 3 {
		t.Errorf("db env vars: want 3, got %d", len(dbVars))
	}
}

// TestEnvelope_DeployHistory_SuppliedForNonRunning_Table pins the R1/R3
// DeployHistory supply point (docs/spec-workflows.md §8 R1/R3): checkProvision
// classifies every service at READY_TO_DEPLOY/FAILED via
// ops.ComputeRecoveryState and stores the shape → none|failed|ok mapping via
// engine.StoreDiscoveredDeployHistory, alongside StoreDiscoveredStatuses. A
// RUNNING service gets no map entry (defaults to "ok" downstream,
// bootstrap_guide_assembly.go's deployHistoryFor) and — the busy-truth
// invariant (CLAUDE.md trap) — never triggers a recovery-state read at all:
// GetProjectProcessesDirect (ComputeRecoveryState's liveProcessForHostname
// probe) is called exactly once per READY_TO_DEPLOY/FAILED hostname, never
// for the RUNNING one.
func TestEnvelope_DeployHistory_SuppliedForNonRunning_Table(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	eng := workflow.NewEngine(dir, workflow.EnvLocal, nil)

	_, err := eng.BootstrapStart("proj-1", "test intent")
	if err != nil {
		t.Fatalf("BootstrapStart: %v", err)
	}
	_, err = eng.BootstrapCompletePlan([]workflow.BootstrapTarget{{
		Runtime: workflow.RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "dev"},
	}}, nil, nil)
	if err != nil {
		t.Fatalf("BootstrapCompletePlan: %v", err)
	}

	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "s-appdev", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE")},
		{ID: "s-fresh", Name: "freshsvc", Status: platform.ReadServiceStatus("READY_TO_DEPLOY")},
		{ID: "s-failed", Name: "failedsvc", Status: platform.ReadServiceStatus("FAILED")},
	}).WithAppVersionEvents([]platform.AppVersionEvent{
		{ID: "av-1", ServiceStackID: "s-failed", Status: platform.BuildStatusBuildFailed, Created: "2026-05-05T10:00:00Z"},
	})

	state, err := eng.GetState()
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}

	checker := checkProvision(mock, nil, "proj-1", eng)
	result, err := checker(context.Background(), state.Bootstrap.Plan, state.Bootstrap)
	if err != nil {
		t.Fatalf("checker error: %v", err)
	}
	if !result.Passed {
		t.Errorf("expected pass: %s", result.Summary)
		for _, c := range result.Checks {
			t.Logf("  %s: %s %s", c.Name, c.Status, c.Detail)
		}
	}

	state, err = eng.GetState()
	if err != nil {
		t.Fatalf("GetState after check: %v", err)
	}
	dh := state.Bootstrap.DiscoveredDeployHistory
	if got := dh["freshsvc"]; got != "none" {
		t.Errorf("freshsvc deployHistory = %q, want %q", got, "none")
	}
	if got := dh["failedsvc"]; got != "failed" {
		t.Errorf("failedsvc deployHistory = %q, want %q", got, "failed")
	}
	if got, ok := dh["appdev"]; ok {
		t.Errorf("appdev (RUNNING) must carry no deployHistory entry, got %q", got)
	}
	if got := mock.CallCounts["GetProjectProcessesDirect"]; got != 2 {
		t.Errorf("GetProjectProcessesDirect calls: want 2 (freshsvc+failedsvc only, never appdev/RUNNING), got %d", got)
	}
}

func TestCheckProvision_ExistingRuntime_StageActive_Pass(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "s1", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE")},
		{ID: "s2", Name: "appstage", Status: platform.ReadServiceStatus("ACTIVE")},
		{ID: "s3", Name: "cache", Status: platform.ReadServiceStatus("ACTIVE")},
	}).WithServiceEnv("s3", []platform.ServiceEnvVar{{Key: "port", Content: "6379"}})

	plan := &workflow.ServicePlan{
		Targets: []workflow.BootstrapTarget{{
			Runtime: workflow.RuntimeTarget{DevHostname: "appdev", Type: "python@3.12", IsExisting: true},
			Dependencies: []workflow.Dependency{
				{Hostname: "cache", Type: "valkey@7.2", Mode: "NON_HA", Resolution: "CREATE"},
			},
		}},
	}

	checker := checkProvision(mock, nil, "proj-1", nil)
	result, err := checker(context.Background(), plan, nil)
	if err != nil {
		t.Fatalf("checker error: %v", err)
	}
	if !result.Passed {
		t.Errorf("expected pass for existing runtime with ACTIVE stage, got fail: %s", result.Summary)
		for _, c := range result.Checks {
			t.Logf("  %s: %s %s", c.Name, c.Status, c.Detail)
		}
	}
}

func TestCheckProvision_ExistingRuntime_StageRunning_Pass(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "s1", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE")},
		{ID: "s2", Name: "appstage", Status: platform.ReadServiceStatus("ACTIVE")},
		{ID: "s3", Name: "queue", Status: platform.ReadServiceStatus("ACTIVE")},
	}).WithServiceEnv("s3", []platform.ServiceEnvVar{{Key: "connectionString", Content: "nats://..."}})

	plan := &workflow.ServicePlan{
		Targets: []workflow.BootstrapTarget{{
			Runtime: workflow.RuntimeTarget{DevHostname: "appdev", Type: "python@3.12", IsExisting: true},
			Dependencies: []workflow.Dependency{
				{Hostname: "queue", Type: "nats@2.10", Mode: "NON_HA", Resolution: "CREATE"},
			},
		}},
	}

	checker := checkProvision(mock, nil, "proj-1", nil)
	result, err := checker(context.Background(), plan, nil)
	if err != nil {
		t.Fatalf("checker error: %v", err)
	}
	if !result.Passed {
		t.Errorf("expected pass for existing runtime with RUNNING stage, got fail: %s", result.Summary)
		for _, c := range result.Checks {
			t.Logf("  %s: %s %s", c.Name, c.Status, c.Detail)
		}
	}
}

func TestCheckProvision_NewRuntime_StageActive_Pass(t *testing.T) {
	t.Parallel()
	// Stage can be ACTIVE even for new runtime (re-bootstrap or mixed adoption).
	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "s1", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE")},
		{ID: "s2", Name: "appstage", Status: platform.ReadServiceStatus("ACTIVE")},
	})

	plan := &workflow.ServicePlan{
		Targets: []workflow.BootstrapTarget{{
			Runtime: workflow.RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", IsExisting: false},
		}},
	}

	checker := checkProvision(mock, nil, "proj-1", nil)
	result, err := checker(context.Background(), plan, nil)
	if err != nil {
		t.Fatalf("checker error: %v", err)
	}
	if !result.Passed {
		t.Error("stage ACTIVE should pass — valid for re-bootstrap or mixed adoption")
	}
}

func TestCheckProvision_ExistsDep_StoresEnvVars(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	eng := workflow.NewEngine(dir, workflow.EnvLocal, nil)

	_, err := eng.BootstrapStart("proj-1", "exists dep env var test")
	if err != nil {
		t.Fatalf("BootstrapStart: %v", err)
	}
	_, err = eng.BootstrapCompletePlan([]workflow.BootstrapTarget{{
		Runtime: workflow.RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", IsExisting: true, BootstrapMode: "standard", ExplicitStage: "appstage"},
		Dependencies: []workflow.Dependency{
			{Hostname: "db", Type: "postgresql@16", Resolution: "EXISTS"},
		},
	}}, nil, nil)
	if err != nil {
		t.Fatalf("BootstrapCompletePlan: %v", err)
	}

	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "s1", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE")},
		{ID: "s2", Name: "appstage", Status: platform.ReadServiceStatus("ACTIVE")},
		{ID: "s3", Name: "db", Status: platform.ReadServiceStatus("ACTIVE")},
	}).WithServiceEnv("s3", []platform.ServiceEnvVar{
		{Key: "connectionString", Content: "pg://..."},
		{Key: "port", Content: "5432"},
		{Key: "user", Content: "zerops"},
	})

	state, err := eng.GetState()
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}

	checker := checkProvision(mock, nil, "proj-1", eng)
	result, err := checker(context.Background(), state.Bootstrap.Plan, state.Bootstrap)
	if err != nil {
		t.Fatalf("checker error: %v", err)
	}
	if !result.Passed {
		t.Errorf("expected pass: %s", result.Summary)
		for _, c := range result.Checks {
			t.Logf("  %s: %s %s", c.Name, c.Status, c.Detail)
		}
	}

	state, err = eng.GetState()
	if err != nil {
		t.Fatalf("GetState after check: %v", err)
	}
	if state.Bootstrap.DiscoveredEnvVars == nil {
		t.Fatal("DiscoveredEnvVars should not be nil after provision check")
	}
	dbVars := state.Bootstrap.DiscoveredEnvVars["db"]
	if len(dbVars) != 3 {
		t.Errorf("db env vars: want 3, got %d", len(dbVars))
	}
}

func TestCheckProvision_ExistsDep_NoEnvVars_Fail(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "s1", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE")},
		{ID: "s2", Name: "db", Status: platform.ReadServiceStatus("ACTIVE")},
	})
	// db has no env vars — EXISTS dep should still require them.

	plan := &workflow.ServicePlan{
		Targets: []workflow.BootstrapTarget{{
			Runtime: workflow.RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", IsExisting: true, BootstrapMode: "simple"},
			Dependencies: []workflow.Dependency{
				{Hostname: "db", Type: "postgresql@16", Resolution: "EXISTS"},
			},
		}},
	}

	checker := checkProvision(mock, nil, "proj-1", nil)
	result, err := checker(context.Background(), plan, nil)
	if err != nil {
		t.Fatalf("checker error: %v", err)
	}
	if result.Passed {
		t.Error("expected fail for missing env vars on EXISTS dep")
	}
	hasEnvFail := false
	for _, c := range result.Checks {
		if c.Name == "db_env_vars" && c.Status == statusFail {
			hasEnvFail = true
		}
	}
	if !hasEnvFail {
		t.Error("expected db_env_vars fail check")
	}
}

func TestCheckProvision_MixedResolution_StoresBoth(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	eng := workflow.NewEngine(dir, workflow.EnvLocal, nil)

	_, err := eng.BootstrapStart("proj-1", "mixed resolution test")
	if err != nil {
		t.Fatalf("BootstrapStart: %v", err)
	}
	_, err = eng.BootstrapCompletePlan([]workflow.BootstrapTarget{{
		Runtime: workflow.RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", IsExisting: true, BootstrapMode: "standard", ExplicitStage: "appstage"},
		Dependencies: []workflow.Dependency{
			{Hostname: "db", Type: "postgresql@16", Resolution: "EXISTS"},
			{Hostname: "cache", Type: "valkey@7.2", Mode: "NON_HA", Resolution: "CREATE"},
		},
	}}, nil, nil)
	if err != nil {
		t.Fatalf("BootstrapCompletePlan: %v", err)
	}

	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "s1", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE")},
		{ID: "s2", Name: "appstage", Status: platform.ReadServiceStatus("ACTIVE")},
		{ID: "s3", Name: "db", Status: platform.ReadServiceStatus("ACTIVE")},
		{ID: "s4", Name: "cache", Status: platform.ReadServiceStatus("ACTIVE")},
	}).WithServiceEnv("s3", []platform.ServiceEnvVar{
		{Key: "connectionString", Content: "pg://..."},
		{Key: "port", Content: "5432"},
	}).WithServiceEnv("s4", []platform.ServiceEnvVar{
		{Key: "connectionString", Content: "redis://..."},
		{Key: "port", Content: "6379"},
	})

	state, err := eng.GetState()
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}

	checker := checkProvision(mock, nil, "proj-1", eng)
	result, err := checker(context.Background(), state.Bootstrap.Plan, state.Bootstrap)
	if err != nil {
		t.Fatalf("checker error: %v", err)
	}
	if !result.Passed {
		t.Errorf("expected pass: %s", result.Summary)
		for _, c := range result.Checks {
			t.Logf("  %s: %s %s", c.Name, c.Status, c.Detail)
		}
	}

	state, err = eng.GetState()
	if err != nil {
		t.Fatalf("GetState after check: %v", err)
	}
	if state.Bootstrap.DiscoveredEnvVars == nil {
		t.Fatal("DiscoveredEnvVars should not be nil")
	}
	if len(state.Bootstrap.DiscoveredEnvVars["db"]) != 2 {
		t.Errorf("db env vars: want 2, got %d", len(state.Bootstrap.DiscoveredEnvVars["db"]))
	}
	if len(state.Bootstrap.DiscoveredEnvVars["cache"]) != 2 {
		t.Errorf("cache env vars: want 2, got %d", len(state.Bootstrap.DiscoveredEnvVars["cache"]))
	}
}

func TestCheckProvision_SimpleMode_NoStage_Pass(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "s1", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE")},
		{ID: "s2", Name: "db", Status: platform.ReadServiceStatus("ACTIVE")},
	}).WithServiceEnv("s2", []platform.ServiceEnvVar{{Key: "connectionString", Content: "pg://..."}})

	plan := &workflow.ServicePlan{
		Targets: []workflow.BootstrapTarget{{
			Runtime: workflow.RuntimeTarget{DevHostname: "appdev", Type: "php-nginx@8.4", BootstrapMode: "simple"},
			Dependencies: []workflow.Dependency{
				{Hostname: "db", Type: "postgresql@16", Mode: "NON_HA", Resolution: "CREATE"},
			},
		}},
	}

	checker := checkProvision(mock, nil, "proj-1", nil)
	result, err := checker(context.Background(), plan, nil)
	if err != nil {
		t.Fatalf("checker error: %v", err)
	}
	if !result.Passed {
		t.Errorf("expected pass for simple mode (no stage): %s", result.Summary)
		for _, c := range result.Checks {
			t.Logf("  %s: %s %s", c.Name, c.Status, c.Detail)
		}
	}
}

func TestCheckProvision_DevMode_NoStage_Pass(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "s1", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE")},
		{ID: "s2", Name: "db", Status: platform.ReadServiceStatus("ACTIVE")},
	}).WithServiceEnv("s2", []platform.ServiceEnvVar{{Key: "connectionString", Content: "pg://..."}})

	plan := &workflow.ServicePlan{
		Targets: []workflow.BootstrapTarget{{
			Runtime: workflow.RuntimeTarget{DevHostname: "appdev", Type: "python@3.12", BootstrapMode: "dev"},
			Dependencies: []workflow.Dependency{
				{Hostname: "db", Type: "postgresql@16", Mode: "NON_HA", Resolution: "CREATE"},
			},
		}},
	}

	checker := checkProvision(mock, nil, "proj-1", nil)
	result, err := checker(context.Background(), plan, nil)
	if err != nil {
		t.Fatalf("checker error: %v", err)
	}
	if !result.Passed {
		t.Errorf("expected pass for dev mode (no stage): %s", result.Summary)
		for _, c := range result.Checks {
			t.Logf("  %s: %s %s", c.Name, c.Status, c.Detail)
		}
	}
}

func TestCheckProvision_StoreEnvVarsError_Fail(t *testing.T) {
	t.Parallel()
	// Engine without bootstrap session — StoreDiscoveredEnvVars will fail.
	eng := workflow.NewEngine(t.TempDir(), workflow.EnvLocal, nil)

	plan := &workflow.ServicePlan{
		Targets: []workflow.BootstrapTarget{{
			Runtime: workflow.RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "appstage"},
			Dependencies: []workflow.Dependency{
				{Hostname: "db", Type: "postgresql@16", Mode: "NON_HA", Resolution: "CREATE"},
			},
		}},
	}

	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "s1", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE")},
		{ID: "s2", Name: "appstage", Status: platform.ReadServiceStatus("NEW")},
		{ID: "s3", Name: "db", Status: platform.ReadServiceStatus("ACTIVE")},
	}).WithServiceEnv("s3", []platform.ServiceEnvVar{
		{Key: "connectionString", Content: "pg://..."},
	})

	checker := checkProvision(mock, nil, "proj-1", eng)
	result, err := checker(context.Background(), plan, &workflow.BootstrapState{})
	if err != nil {
		t.Fatalf("checker error: %v", err)
	}
	if result.Passed {
		t.Error("expected fail when StoreDiscoveredEnvVars errors")
	}
	// Verify the env_store check is present.
	found := false
	for _, c := range result.Checks {
		if c.Name == "db_env_store" && c.Status == statusFail {
			found = true
		}
	}
	if !found {
		t.Error("expected db_env_store fail check in results")
		for _, c := range result.Checks {
			t.Logf("  %s: %s %s", c.Name, c.Status, c.Detail)
		}
	}
}

func TestCheckProvision_TypeMismatch_Fail(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		planType    string
		apiType     string
		isRuntime   bool // true = runtime mismatch, false = dependency mismatch
		depHostname string
		depType     string
		apiDepType  string
	}{
		{
			name:      "runtime_type_mismatch",
			planType:  "nodejs@22",
			apiType:   "postgresql@16",
			isRuntime: true,
		},
		{
			name:        "dependency_type_mismatch",
			planType:    "nodejs@22",
			apiType:     "nodejs@22",
			isRuntime:   false,
			depHostname: "db",
			depType:     "postgresql@16",
			apiDepType:  "mariadb@10.11",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			services := []platform.ServiceStack{
				{
					ID: "s1", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE"),
					ServiceStackTypeInfo: platform.ServiceTypeInfo{
						ServiceStackTypeVersionName: tt.apiType,
					},
				},
			}
			var deps []workflow.Dependency
			if !tt.isRuntime {
				services = append(services, platform.ServiceStack{
					ID: "s2", Name: tt.depHostname, Status: platform.ReadServiceStatus("ACTIVE"),
					ServiceStackTypeInfo: platform.ServiceTypeInfo{
						ServiceStackTypeVersionName: tt.apiDepType,
					},
				})
				deps = append(deps, workflow.Dependency{
					Hostname:   tt.depHostname,
					Type:       tt.depType,
					Resolution: "SHARED",
				})
			}
			mock := platform.NewMock().WithServices(services)
			if !tt.isRuntime {
				mock = mock.WithServiceEnv("s2", []platform.ServiceEnvVar{{Key: "port", Content: "5432"}})
			}

			plan := &workflow.ServicePlan{
				Targets: []workflow.BootstrapTarget{{
					Runtime:      workflow.RuntimeTarget{DevHostname: "appdev", Type: tt.planType, BootstrapMode: "simple"},
					Dependencies: deps,
				}},
			}

			checker := checkProvision(mock, nil, "proj-1", nil)
			result, err := checker(context.Background(), plan, nil)
			if err != nil {
				t.Fatalf("checker error: %v", err)
			}
			if result.Passed {
				t.Error("expected fail for type mismatch")
			}
			hasTypeFail := false
			for _, c := range result.Checks {
				if c.Status == statusFail && (c.Name == "appdev_type" || c.Name == tt.depHostname+"_type") {
					hasTypeFail = true
				}
			}
			if !hasTypeFail {
				t.Error("expected a _type fail check")
				for _, c := range result.Checks {
					t.Logf("  %s: %s %s", c.Name, c.Status, c.Detail)
				}
			}
		})
	}
}

func TestCheckProvision_TypeMatch_Pass(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{
			ID: "s1", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE"),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{
				ServiceStackTypeVersionName: "nodejs@22",
			},
		},
		{
			ID: "s2", Name: "appstage", Status: platform.ReadServiceStatus("NEW"),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{
				ServiceStackTypeVersionName: "nodejs@22",
			},
		},
		{
			ID: "s3", Name: "db", Status: platform.ReadServiceStatus("ACTIVE"),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{
				ServiceStackTypeVersionName: "postgresql@16",
			},
		},
	}).WithServiceEnv("s3", []platform.ServiceEnvVar{{Key: "connectionString", Content: "pg://..."}})

	plan := &workflow.ServicePlan{
		Targets: []workflow.BootstrapTarget{{
			Runtime: workflow.RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: "standard", ExplicitStage: "appstage"},
			Dependencies: []workflow.Dependency{
				{Hostname: "db", Type: "postgresql@16", Mode: "NON_HA", Resolution: "CREATE"},
			},
		}},
	}

	checker := checkProvision(mock, nil, "proj-1", nil)
	result, err := checker(context.Background(), plan, nil)
	if err != nil {
		t.Fatalf("checker error: %v", err)
	}
	if !result.Passed {
		t.Errorf("expected pass when types match, got fail: %s", result.Summary)
		for _, c := range result.Checks {
			t.Logf("  %s: %s %s", c.Name, c.Status, c.Detail)
		}
	}
}

func TestIsManagedNonStorage(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		serviceType string
		want        bool
	}{
		{"postgresql", "postgresql@16", true},
		{"valkey", "valkey@7.2", true},
		{"shared_storage", "shared-storage@1", false},
		{"object_storage", "object-storage@1", false},
		{"nodejs", "nodejs@22", false},
		{"nats", "nats@2.10", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := isManagedNonStorage(tt.serviceType); got != tt.want {
				t.Errorf("isManagedNonStorage(%q) = %v, want %v", tt.serviceType, got, tt.want)
			}
		})
	}
}

func TestManagedEnvReadiness_LocalStorage_DoesNotRequireConnectionEnvs(t *testing.T) {
	t.Parallel()
	if isManagedNonStorage("local-storage:single@1") {
		t.Error("Local Storage was treated as a connection-env managed dependency")
	}
}

// TestCheckProvision_BoxDependency_ActivePassesWithoutAnEnvRead pins that a
// Zerops Box planned beside the runtime passes provision once ACTIVE (its
// status after import, live-verified 2026-10-24) and that its env is never
// read: a Box's variables are the workspace key and the volume key, which zcp
// never reads (docs/spec-workflows.md §8 PS-12, PS-15).
func TestCheckProvision_BoxDependency_ActivePassesWithoutAnEnvRead(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "s1", Name: "api", Status: platform.ReadServiceStatus("ACTIVE")},
			{ID: "s2", Name: "sandbox", Status: platform.ReadServiceStatus("ACTIVE"),
				ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "ubuntu/zbox@1"}},
		}).
		WithError("GetServiceEnv", errors.New("a Box's env must never be read"))

	plan := &workflow.ServicePlan{
		Targets: []workflow.BootstrapTarget{{
			Runtime: workflow.RuntimeTarget{DevHostname: "api", Type: "nodejs@22", BootstrapMode: "simple"},
			Dependencies: []workflow.Dependency{
				{Hostname: "sandbox", Type: "zbox@1", Resolution: "CREATE"},
			},
		}},
	}

	checker := checkProvision(mock, nil, "proj-1", nil)
	result, err := checker(context.Background(), plan, nil)
	if err != nil {
		t.Fatalf("checker error: %v", err)
	}
	if !result.Passed {
		for _, c := range result.Checks {
			t.Logf("  %s: %s %s", c.Name, c.Status, c.Detail)
		}
		t.Errorf("a Box dependency that is ACTIVE must pass provision without an env read: %s", result.Summary)
	}
}
