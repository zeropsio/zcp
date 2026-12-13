// Tests for: plans/analysis/ops.md § events
package ops

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

func TestEvents_MergedTimeline(t *testing.T) {
	t.Parallel()

	services := []platform.ServiceStack{
		{ID: "svc-1", Name: "api"},
		{ID: "svc-2", Name: "db"},
	}

	processes := []platform.ProcessEvent{
		{
			ID:            "p1",
			ActionName:    "stack.start",
			Status:        platform.ProcessStatusFinished,
			Created:       "2024-01-01T00:03:00Z",
			ServiceStacks: []platform.ServiceStackRef{{ID: "svc-1", Name: "api"}},
		},
		{
			ID:            "p2",
			ActionName:    "stack.restart",
			Status:        platform.ProcessStatusFinished,
			Created:       "2024-01-01T00:01:00Z",
			ServiceStacks: []platform.ServiceStackRef{{ID: "svc-2", Name: "db"}},
		},
		{
			ID:            "p3",
			ActionName:    "stack.stop",
			Status:        "PENDING",
			Created:       "2024-01-01T00:05:00Z",
			ServiceStacks: []platform.ServiceStackRef{{ID: "svc-1", Name: "api"}},
		},
	}

	appVersions := []platform.AppVersionEvent{
		{
			ID:             "av1",
			ServiceStackID: "svc-1",
			Status:         "active",
			Created:        "2024-01-01T00:02:00Z",
		},
		{
			ID:             "av2",
			ServiceStackID: "svc-1",
			Status:         "active",
			Created:        "2024-01-01T00:04:00Z",
			Build:          &platform.BuildInfo{PipelineStart: strPtr("2024-01-01T00:04:01Z")},
		},
	}

	mock := platform.NewMock().
		WithServices(services).
		WithProcessEvents(processes).
		WithAppVersionEvents(appVersions)

	result, err := Events(context.Background(), mock, nil, "proj-1", "", 50)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(result.Events) != 5 {
		t.Fatalf("expected 5 events, got %d", len(result.Events))
	}

	// Sorted descending: 00:05, 00:04, 00:03, 00:02, 00:01.
	if result.Events[0].Timestamp != "2024-01-01T00:05:00Z" {
		t.Errorf("expected first event at 00:05, got %s", result.Events[0].Timestamp)
	}
	if result.Events[4].Timestamp != "2024-01-01T00:01:00Z" {
		t.Errorf("expected last event at 00:01, got %s", result.Events[4].Timestamp)
	}

	// Check that build event (av2 with PipelineStart) is typed as "build".
	var foundBuild bool
	for _, e := range result.Events {
		if e.Timestamp == "2024-01-01T00:04:00Z" && e.Type == "build" {
			foundBuild = true
		}
	}
	if !foundBuild {
		t.Error("expected av2 to be detected as 'build' event")
	}

	// Check that deploy event (av1 without PipelineStart) is typed as "deploy".
	var foundDeploy bool
	for _, e := range result.Events {
		if e.Timestamp == "2024-01-01T00:02:00Z" && e.Type == "deploy" {
			foundDeploy = true
		}
	}
	if !foundDeploy {
		t.Error("expected av1 to be detected as 'deploy' event")
	}
}

// TestEvents_FailedAppVersion_CarriesSuggestedAction pins the Wave-1 parity fix:
// a failed appVersion event must carry the classifier's grounded SuggestedAction
// (same owner — ops.ClassifyDeployFailure — as the synchronous deploy path), not
// just FailureClass + FailureCause. Before the fix the events/discover path
// dropped the actionable next-step, so an agent diagnosing a PRE-EXISTING failure
// (found via discover/events, not deploy-poll) got "what broke" but no "what to do".
func TestEvents_FailedAppVersion_CarriesSuggestedAction(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "api"}}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{
				ID:             "av-fail",
				ServiceStackID: "svc-1",
				Status:         platform.BuildStatusBuildFailed,
				Created:        "2024-01-01T00:04:00Z",
				Build:          &platform.BuildInfo{PipelineStart: strPtr("2024-01-01T00:04:01Z")},
			},
		})

	// Non-nil fetcher → the classifier reuse fires (parity with deploy-poll).
	result, err := Events(context.Background(), mock, platform.NewMockLogFetcher(), "proj-1", "api", 50)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var fail *TimelineEvent
	for i := range result.Events {
		if result.Events[i].Status == platform.BuildStatusBuildFailed {
			fail = &result.Events[i]
			break
		}
	}
	if fail == nil {
		t.Fatalf("no BUILD_FAILED event in timeline: %+v", result.Events)
	}
	if fail.FailureClass == "" {
		t.Errorf("FailureClass empty — classifier reuse did not fire")
	}
	if fail.SuggestedAction == "" {
		t.Errorf("SuggestedAction empty — events path dropped the actionable next-step (Wave-1 parity gap)")
	}
}

func TestEvents_FilterByService(t *testing.T) {
	t.Parallel()

	services := []platform.ServiceStack{
		{ID: "svc-1", Name: "api"},
		{ID: "svc-2", Name: "db"},
	}

	processes := []platform.ProcessEvent{
		{
			ID:            "p1",
			ActionName:    "stack.start",
			Status:        platform.ProcessStatusFinished,
			Created:       "2024-01-01T00:01:00Z",
			ServiceStacks: []platform.ServiceStackRef{{ID: "svc-1", Name: "api"}},
		},
		{
			ID:            "p2",
			ActionName:    "stack.restart",
			Status:        platform.ProcessStatusFinished,
			Created:       "2024-01-01T00:02:00Z",
			ServiceStacks: []platform.ServiceStackRef{{ID: "svc-2", Name: "db"}},
		},
	}

	mock := platform.NewMock().
		WithServices(services).
		WithProcessEvents(processes).
		WithAppVersionEvents(nil)

	result, err := Events(context.Background(), mock, nil, "proj-1", "api", 50)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(result.Events) != 1 {
		t.Fatalf("expected 1 event for api, got %d", len(result.Events))
	}
	if result.Events[0].Service != "api" {
		t.Errorf("expected service=api, got %s", result.Events[0].Service)
	}
}

func TestEvents_LimitApplied(t *testing.T) {
	t.Parallel()

	services := []platform.ServiceStack{{ID: "svc-1", Name: "api"}}

	processes := make([]platform.ProcessEvent, 10)
	for i := range processes {
		processes[i] = platform.ProcessEvent{
			ID:            fmt.Sprintf("p%d", i),
			ActionName:    "stack.start",
			Status:        platform.ProcessStatusFinished,
			Created:       fmt.Sprintf("2024-01-01T00:00:%02dZ", i),
			ServiceStacks: []platform.ServiceStackRef{{ID: "svc-1"}},
		}
	}

	mock := platform.NewMock().
		WithServices(services).
		WithProcessEvents(processes).
		WithAppVersionEvents(nil)

	result, err := Events(context.Background(), mock, nil, "proj-1", "", 3)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.Events) != 3 {
		t.Errorf("expected 3 events (limit), got %d", len(result.Events))
	}
}

func TestEvents_EmptyResult(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices(nil).
		WithProcessEvents(nil).
		WithAppVersionEvents(nil)

	result, err := Events(context.Background(), mock, nil, "proj-1", "", 50)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.Events) != 0 {
		t.Errorf("expected 0 events, got %d", len(result.Events))
	}
	if result.Summary.Total != 0 {
		t.Errorf("expected total=0, got %d", result.Summary.Total)
	}
}

func TestEvents_DefaultLimit(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices(nil).
		WithProcessEvents(nil).
		WithAppVersionEvents(nil)

	result, err := Events(context.Background(), mock, nil, "proj-1", "", 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Default limit should be applied (50), but with no events it doesn't matter.
	if result.ProjectID != "proj-1" {
		t.Errorf("expected projectId=proj-1, got %s", result.ProjectID)
	}
}

func TestEvents_FilterByService_SummaryCounts(t *testing.T) {
	t.Parallel()

	services := []platform.ServiceStack{
		{ID: "svc-1", Name: "api"},
		{ID: "svc-2", Name: "db"},
	}

	processes := []platform.ProcessEvent{
		{
			ID:            "p1",
			ActionName:    "stack.start",
			Status:        platform.ProcessStatusFinished,
			Created:       "2024-01-01T00:01:00Z",
			ServiceStacks: []platform.ServiceStackRef{{ID: "svc-1", Name: "api"}},
		},
		{
			ID:            "p2",
			ActionName:    "stack.restart",
			Status:        platform.ProcessStatusFinished,
			Created:       "2024-01-01T00:02:00Z",
			ServiceStacks: []platform.ServiceStackRef{{ID: "svc-2", Name: "db"}},
		},
	}

	appVersions := []platform.AppVersionEvent{
		{
			ID:             "av1",
			ServiceStackID: "svc-1",
			Status:         "active",
			Created:        "2024-01-01T00:03:00Z",
		},
		{
			ID:             "av2",
			ServiceStackID: "svc-2",
			Status:         "active",
			Created:        "2024-01-01T00:04:00Z",
		},
	}

	mock := platform.NewMock().
		WithServices(services).
		WithProcessEvents(processes).
		WithAppVersionEvents(appVersions)

	tests := []struct {
		name          string
		service       string
		wantTotal     int
		wantProcesses int
		wantDeploys   int
	}{
		{
			name:          "filter by api returns only api counts",
			service:       "api",
			wantTotal:     2,
			wantProcesses: 1,
			wantDeploys:   1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result, err := Events(context.Background(), mock, nil, "proj-1", tt.service, 50)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if result.Summary.Total != tt.wantTotal {
				t.Errorf("Summary.Total = %d, want %d", result.Summary.Total, tt.wantTotal)
			}
			if result.Summary.Processes != tt.wantProcesses {
				t.Errorf("Summary.Processes = %d, want %d", result.Summary.Processes, tt.wantProcesses)
			}
			if result.Summary.Deploys != tt.wantDeploys {
				t.Errorf("Summary.Deploys = %d, want %d", result.Summary.Deploys, tt.wantDeploys)
			}
		})
	}
}

// TestEvents_SkipsStartWithoutCode pins the F1 fix (round-3 audit):
// appVersions created by bootstrap with `startWithoutCode: true` (Source="NONE",
// no Build info) MUST be filtered out at the timeline-construction site so
// downstream consumers (recordDeployBuildStatusGate) don't treat the pre-existing
// ACTIVE bootstrap stamp as a successful deploy. progress.go::PollBuild already
// filters at the poll site; this test pins the equivalent filter on the
// generic events path.
func TestEvents_SkipsStartWithoutCode(t *testing.T) {
	t.Parallel()

	services := []platform.ServiceStack{{ID: "svc-1", Name: "api"}}

	appVersions := []platform.AppVersionEvent{
		{
			ID:             "av-startwithoutcode",
			ServiceStackID: "svc-1",
			Status:         "ACTIVE",
			Created:        "2024-01-01T00:01:00Z",
			Source:         "NONE", // bootstrap startWithoutCode marker
			Build:          nil,
		},
		{
			ID:             "av-real-build",
			ServiceStackID: "svc-1",
			Status:         "ACTIVE",
			Created:        "2024-01-01T00:02:00Z",
			Source:         "git", // any non-"NONE" with non-nil Build
			Build:          &platform.BuildInfo{PipelineStart: strPtr("2024-01-01T00:02:01Z")},
		},
	}

	mock := platform.NewMock().
		WithServices(services).
		WithProcessEvents(nil).
		WithAppVersionEvents(appVersions)

	result, err := Events(context.Background(), mock, nil, "proj-1", "api", 50)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(result.Events) != 1 {
		t.Fatalf("expected 1 event (startWithoutCode filtered), got %d:\n%+v",
			len(result.Events), result.Events)
	}
	if result.Events[0].Timestamp != "2024-01-01T00:02:00Z" {
		t.Errorf("expected the real-build event to survive, got timestamp %s",
			result.Events[0].Timestamp)
	}
}

func TestEvents_ParallelFetchError(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithError("SearchProcesses", &platform.PlatformError{
			Code:    platform.ErrAPIError,
			Message: "search failed",
		}).
		WithServices(nil).
		WithAppVersionEvents(nil)

	_, err := Events(context.Background(), mock, nil, "proj-1", "", 50)
	if err == nil {
		t.Fatal("expected error from SearchProcesses")
	}
}

func TestEvents_FailedAppVersion_CarriesBuildLogTail(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "api"}}).
		WithLogAccess(&platform.LogAccess{URL: "https://log.example.com/logs"}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{
				ID:             "av-fail",
				ServiceStackID: "svc-1",
				Status:         platform.BuildStatusBuildFailed,
				Created:        "2024-01-01T00:04:00Z",
				Build:          &platform.BuildInfo{PipelineStart: strPtr("2024-01-01T00:04:01Z"), ServiceStackID: strPtr("svc-1")},
			},
		})
	fetcher := platform.NewMockLogFetcher().WithEntries([]platform.LogEntry{
		{Facility: "local0", Tag: "zbuilder@av-fail", Message: "npm ERR! missing script: build"},
		{Facility: "local0", Tag: "zbuilder@av-fail", Message: "npm ERR! A complete log of this run can be found in /root/.npm/_logs/x.log"},
	})
	result, err := Events(context.Background(), mock, fetcher, "proj-1", "api", 50)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var fail *TimelineEvent
	for i := range result.Events {
		if result.Events[i].Status == platform.BuildStatusBuildFailed {
			fail = &result.Events[i]
			break
		}
	}
	if fail == nil {
		t.Fatalf("no BUILD_FAILED event in timeline: %+v", result.Events)
	}
	if len(fail.BuildLogTail) == 0 || !strings.Contains(strings.Join(fail.BuildLogTail, "\n"), "missing script") {
		t.Errorf("BuildLogTail missing the fetched stderr: %+v", fail.BuildLogTail)
	}
}

// The baseline (no recognized signal) suggestion must name the field that
// actually carries the stderr on each surface — the farm observed an agent
// chasing a `buildLogs` field that an event never has.
func TestClassifyDeployFailure_BuildBaseline_NamesBuildLogTail(t *testing.T) {
	t.Parallel()
	cls := ClassifyDeployFailure(FailureInput{
		Phase:     FailurePhaseFromStatus(platform.BuildStatusBuildFailed),
		Status:    platform.BuildStatusBuildFailed,
		BuildLogs: []string{"an unrecognized failure line"},
	})
	if cls == nil {
		t.Fatal("expected a baseline classification")
	}
	if !strings.Contains(cls.SuggestedAction, "buildLogTail") || !strings.Contains(cls.SuggestedAction, "buildLogs") {
		t.Errorf("baseline SuggestedAction must name both `buildLogs` (deploy response) and `buildLogTail` (event), got %q", cls.SuggestedAction)
	}
}

// A build the platform stopped for memory restarts its builder in the same
// container, and the second run's output (here a failed source unpack) then
// fills the tail: the platform's alert must survive in the event, and the
// stack.build process's own error — absent from the activity search — must be
// read by its ID (shape verified 2026-10-16 on a BUILD_FAILED Next.js build).
func TestAFailedBuildsEventsShowThePlatformsOutOfMemoryAlertAndTheBuildProcessError(t *testing.T) {
	t.Parallel()

	const (
		granted  = "granted 8.00GB, max: 8.00GB, minFree: 1.00GB"
		oom      = "OOM Alert: Process 'next-build (v16' terminated - memory limit exceeded. Consider increasing the memory limits (min or minFree) in the service configuration."
		procErr  = "appVersionBuildFailed: deploy: failed to download application artifact: symlink ../../.agents/skills/x /build/source/.claude/skills/x: file exists"
		buildSvc = "build-svc-1"
	)
	entries := make([]platform.LogEntry, 0, 63)
	entries = append(entries,
		platform.LogEntry{Timestamp: "2026-10-16T03:53:17Z", Facility: "local0", Severity: "Informational", Tag: "zbuilder@av-fail", Message: "Creating an optimized production build ..."},
		platform.LogEntry{Timestamp: "2026-10-16T03:59:55.737Z", Facility: "local0", Severity: "Error", Message: granted},
		platform.LogEntry{Timestamp: "2026-10-16T03:59:55.737Z", Facility: "local0", Severity: "Error", Message: oom},
	)
	for i := range 60 {
		entries = append(entries, platform.LogEntry{
			Timestamp: fmt.Sprintf("2026-10-16T04:00:%02dZ", i), Facility: "local0", Severity: "Informational",
			Tag: "zbuilder@av-fail", Message: fmt.Sprintf("zbuilder usage line %d", i),
		})
	}
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "web"}}).
		WithLogAccess(&platform.LogAccess{URL: "https://log.example.com/logs"}).
		WithProcessEvents([]platform.ProcessEvent{{
			ID: "proc-build", ActionName: "stack.build", Status: platform.ProcessStatusFailed, Created: "2026-10-16T03:51:30Z",
			ServiceStacks: []platform.ServiceStackRef{{ID: "svc-1", Name: "web"}},
		}}).
		WithProcess(&platform.Process{ID: "proc-build", ActionName: "stack.build", Status: platform.ProcessStatusFailed, FailReason: strPtr(procErr)}).
		WithAppVersionEvents([]platform.AppVersionEvent{{
			ID: "av-fail", ServiceStackID: "svc-1", Status: platform.BuildStatusBuildFailed, Created: "2026-10-16T03:51:33Z",
			Build: &platform.BuildInfo{PipelineStart: strPtr("2026-10-16T03:51:33.711Z"), ServiceStackID: strPtr(buildSvc)},
		}})

	result, err := Events(context.Background(), mock, platform.NewMockLogFetcher().WithEntries(entries), "proj-1", "web", 50)
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	var build, proc *TimelineEvent
	for i := range result.Events {
		switch result.Events[i].Type {
		case eventTypeBuild:
			build = &result.Events[i]
		case eventTypeProcess:
			proc = &result.Events[i]
		}
	}
	if build == nil || proc == nil {
		t.Fatalf("timeline lacks the build or its process: %+v", result.Events)
	}
	for _, line := range []string{granted, oom} {
		if !slices.Contains(build.BuildLogTail, line) {
			t.Errorf("build event's buildLogTail lacks the platform's line %q:\n%q", line, build.BuildLogTail)
		}
	}
	if !strings.Contains(build.FailureCause, "OOM Alert: Process 'next-build (v16' terminated") {
		t.Errorf("failureCause = %q, want it to quote the platform's out-of-memory alert", build.FailureCause)
	}
	if proc.FailReason != procErr {
		t.Errorf("stack.build process failReason = %q, want the process's own error %q", proc.FailReason, procErr)
	}
}
