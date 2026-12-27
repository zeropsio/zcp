package ops

import (
	"context"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// TestWaitProcesses_AllTerminal pins that WaitProcesses blocks until every given
// process reaches a terminal state and returns each final status. Two processes,
// each transitioning RUNNING -> FINISHED, settle.
func TestWaitProcesses_AllTerminal(t *testing.T) {
	mock := platform.NewMock().
		WithProcess(&platform.Process{ID: "p1", ActionName: "stack.build", Status: platform.ProcessStatusRunning}).
		WithProcess(&platform.Process{ID: "p2", ActionName: "stack.enableSubdomainAccess", Status: platform.ProcessStatusRunning}).
		WithProcessScenario("p1", platform.ProcessScenario{InitialStatus: platform.ProcessStatusRunning, Transitions: []platform.ProcessTransition{{AtCall: 1, Status: platform.ProcessStatusFinished}}}).
		WithProcessScenario("p2", platform.ProcessScenario{InitialStatus: platform.ProcessStatusRunning, Transitions: []platform.ProcessTransition{{AtCall: 1, Status: platform.ProcessStatusFinished}}})

	res, err := WaitProcesses(context.Background(), mock, []string{"p1", "p2", "p1"}, nil) // dup p1 dropped
	if err != nil {
		t.Fatalf("WaitProcesses: %v", err)
	}
	if !res.Settled || res.TimedOut {
		t.Errorf("want settled, got %+v", res)
	}
	if len(res.Processes) != 2 {
		t.Fatalf("want 2 results (dedup), got %+v", res.Processes)
	}
	for _, p := range res.Processes {
		if p.Status != platform.ProcessStatusFinished {
			t.Errorf("process %s status = %q, want FINISHED", p.ProcessID, p.Status)
		}
	}
}

// TestWaitProcesses_FailedReported pins that a FAILED process settles (waiting is
// over) but the message flags it, so "done waiting" is never read as "succeeded".
func TestWaitProcesses_FailedReported(t *testing.T) {
	mock := platform.NewMock().
		WithProcess(&platform.Process{ID: "p1", ActionName: "stack.build", Status: platform.ProcessStatusFailed})

	res, err := WaitProcesses(context.Background(), mock, []string{"p1"}, nil)
	if err != nil {
		t.Fatalf("WaitProcesses: %v", err)
	}
	if !res.Settled {
		t.Errorf("a FAILED terminal process still settles the wait; got %+v", res)
	}
	if !strings.Contains(res.Message, "FAILED") {
		t.Errorf("message must flag the failure; got %q", res.Message)
	}
}

// TestWaitProcesses_NoTargets rejects an empty wait set.
func TestWaitProcesses_NoTargets(t *testing.T) {
	mock := platform.NewMock()
	_, err := WaitProcesses(context.Background(), mock, []string{"", ""}, nil)
	if err == nil {
		t.Fatal("want INVALID_PARAMETER for no process to wait on")
	}
}

// TestWaitServiceSettled_WaitsResolvedLiveSet is the core service-wait pin: the
// service's currently-live set (a RUNNING build) is resolved once, then waited to
// terminal — settling with the build's final status. (The build process advances
// RUNNING -> FINISHED across GetProcess calls; the resolved set is fixed at call
// time.)
func TestWaitServiceSettled_WaitsResolvedLiveSet(t *testing.T) {
	const svcID = "svc1"
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: svcID, Name: "appdev"}}).
		WithProjectProcesses([]platform.Process{{
			ID: "build-1", ActionName: "stack.build", Status: platform.ProcessStatusRunning,
			ServiceStacks: []platform.ServiceStackRef{{ID: svcID, Name: "appdev"}},
			Created:       "2026-06-30T10:00:00Z",
			AppVersion:    &platform.ProcessAppVersion{Status: platform.BuildStatusBuilding.Status()},
		}}).
		WithProcess(&platform.Process{ID: "build-1", ActionName: "stack.build", Status: platform.ProcessStatusRunning}).
		WithProcessScenario("build-1", platform.ProcessScenario{InitialStatus: platform.ProcessStatusRunning, Transitions: []platform.ProcessTransition{{AtCall: 1, Status: platform.ProcessStatusFinished}}})

	res, err := WaitServiceSettled(context.Background(), mock, "proj-1", "appdev", nil)
	if err != nil {
		t.Fatalf("WaitServiceSettled: %v", err)
	}
	if !res.Settled || res.TimedOut {
		t.Errorf("want settled, got %+v", res)
	}
	if len(res.Processes) != 1 || res.Processes[0].ProcessID != "build-1" || res.Processes[0].Status != platform.ProcessStatusFinished {
		t.Errorf("want the build reported FINISHED, got %+v", res.Processes)
	}
}

type changingProcesses struct {
	*platform.Mock
	next []platform.Process
}

func (c changingProcesses) GetProjectProcessesDirect(ctx context.Context, projectID string) ([]platform.Process, error) {
	first, err := c.Mock.GetProjectProcessesDirect(ctx, projectID)
	c.WithProjectProcesses(c.next)
	return first, err
}

// witness: internal/ops/activity.go | for i, p := range processes { → processes, _ = client.GetProjectProcessesDirect(ctx, projectID); for i, p := range processes {
func TestWaitServiceSettled_BWSnapshot_ReportsOnlyTheWorkItResolved(t *testing.T) {
	t.Parallel()
	building := loadDirectFixture(t, "direct_building")
	terminal := loadDirectFixture(t, "direct_terminal")
	finished := terminal.Processes[0]
	target := finished.ServiceStacks[0]
	service := platform.ServiceStack{ID: target.ID, Name: target.Name}
	later := loadDirectFixture(t, "direct_multi").Processes[1]
	later.ServiceStacks = []platform.ServiceStackRef{target}
	for _, tc := range []struct {
		name        string
		first, next []platform.Process
	}{
		{"build starts after resolution", terminal.Processes, append([]platform.Process{later}, terminal.Processes...)},
		{"build ends after resolution", building.Processes, terminal.Processes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mock := platform.NewMock().WithServices([]platform.ServiceStack{service}).
				WithProjectProcesses(tc.first).WithProcess(&finished)
			res, err := WaitServiceSettled(t.Context(), changingProcesses{mock, tc.next}, "proj-1", service.Name, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !res.Settled || len(res.Processes) != 1 || res.Processes[0].ProcessID != finished.ID || res.Processes[0].Status != "FINISHED" {
				t.Fatalf("want only %s FINISHED, got %s", finished.ID, res.Message)
			}
		})
	}
}

// witness: internal/ops/activity.go | return ti.After(tj) → return ti.Before(tj)
func TestWaitServiceSettled_BWAgain_ACutOffCallIsAnsweredByItsService(t *testing.T) {
	t.Parallel()
	ended := "2026-06-30T10:00:12Z"
	on := func(id, action, created string) platform.Process {
		return platform.Process{
			ID: id, ActionName: action, Status: platform.ProcessStatusFinished, Created: created, Finished: &ended,
			ServiceStacks: []platform.ServiceStackRef{{ID: "svc1", Name: "appdev"}},
		}
	}
	tests := []struct {
		name     string
		services []platform.ServiceStack
		last     platform.Process
	}{
		{"its restart ended meanwhile", []platform.ServiceStack{{ID: "svc1", Name: "appdev"}}, on("restart-1", "stack.restart", "2026-06-30T10:00:00Z")},
		{"its delete ended and the service is gone", nil, on("delete-1", "stack.delete", "2026-06-30T10:00:00Z")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mock := platform.NewMock().WithServices(tt.services).
				WithProjectProcesses([]platform.Process{on("older", "stack.build", "2026-06-30T09:00:00Z"), tt.last})
			res, err := WaitServiceSettled(context.Background(), mock, "proj-1", "appdev", nil)
			if err != nil {
				t.Fatalf("WaitServiceSettled: %v", err)
			}
			if !res.Settled || len(res.Processes) != 1 || res.Processes[0].ProcessID != tt.last.ID {
				t.Fatalf("answer = %+v, want its last process %s", res, tt.last.ID)
			}
			if !strings.Contains(res.Message, tt.last.ActionName+" FINISHED at "+ended) {
				t.Errorf("message %q does not say how %s ended and when", res.Message, tt.last.ActionName)
			}
		})
	}
}

// TestWaitServiceSettled_FailedBeforeFirstRead_Flagged pins the no-mislead
// contract: a build that FAILED before the wait even saw it live (the <1s
// fast-fail) — so ProjectActivity reports no live op on the first read — must
// still surface the failure, not return a clean "settled".
func TestWaitServiceSettled_FailedBeforeFirstRead_Flagged(t *testing.T) {
	const svcID = "svc1"
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: svcID, Name: "appdev"}}).
		WithProjectProcesses([]platform.Process{{
			ID: "build-fail", ActionName: "stack.build", Status: platform.ProcessStatusFailed,
			ServiceStacks: []platform.ServiceStackRef{{ID: svcID, Name: "appdev"}},
			Created:       "2026-06-30T10:00:00Z",
		}})

	res, err := WaitServiceSettled(context.Background(), mock, "proj-1", "appdev", nil)
	if err != nil {
		t.Fatalf("WaitServiceSettled: %v", err)
	}
	if !res.Settled {
		t.Errorf("a service with only terminal processes settles; got %+v", res)
	}
	if len(res.Processes) != 1 || res.Processes[0].Status != platform.ProcessStatusFailed {
		t.Fatalf("the freshly-failed build must be surfaced; got %+v", res.Processes)
	}
	if !strings.Contains(res.Message, "FAILED") {
		t.Errorf("settled message must flag the failure; got %q", res.Message)
	}
}

// TestWaitServiceSettled_ResolutionTimeout_SoftNotError pins the wait primitive's
// no-error contract on a transient slow read: an API_TIMEOUT from the activity
// resolution must come back as a soft TimedOut result the agent can re-call, NOT
// a hard tool error (the regression the resolve-once refactor introduced by
// dropping the loop's soft-timeout branch).
func TestWaitServiceSettled_ResolutionTimeout_SoftNotError(t *testing.T) {
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc1", Name: "appdev"}}).
		WithError("GetProjectProcessesDirect", platform.NewPlatformError(platform.ErrAPITimeout, "slow", "retry"))

	res, err := WaitServiceSettled(context.Background(), mock, "proj-1", "appdev", nil)
	if err != nil {
		t.Fatalf("a transient activity-read timeout must be soft, not a hard error; got err=%v", err)
	}
	if res == nil || !res.TimedOut || res.Settled {
		t.Errorf("want a soft TimedOut result; got %+v", res)
	}
}

// TestWaitServiceSettled_UnknownHost rejects a hostname absent from the project.
func TestWaitServiceSettled_UnknownHost(t *testing.T) {
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc1", Name: "appdev"}})
	_, err := WaitServiceSettled(context.Background(), mock, "proj-1", "ghost", nil)
	if err == nil {
		t.Fatal("want INVALID_PARAMETER for unknown hostname")
	}
}
