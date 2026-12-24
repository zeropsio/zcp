package ops

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/ops/process_follow.go | if err != nil && pollMayStillRun(err) { → if err != nil && false {
func TestFollowProcess_BWStill_AStoppedFollowNamesTheRunningProcess(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		err       error
		wantStill bool
	}{
		{"a read Zerops did not answer", platform.NewPlatformError(platform.ErrAPITimeout, "no answer", ""), true},
		{"a process Zerops does not know", platform.NewPlatformError(platform.ErrProcessNotFound, "no such process", ""), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				mock := platform.NewMock().WithPushes(make(chan struct{})).WithError("GetProcess", tt.err)
				_, err := FollowProcess(t.Context(), mock, "proc-7", nil)
				if err == nil {
					t.Fatal("a follow that read nothing answered the process")
				}
				var running *StillRunningError
				if got := errors.As(err, &running); got != tt.wantStill {
					t.Fatalf("still running = %t, want %t: %v", got, tt.wantStill, err)
				}
				if tt.wantStill && (!slices.Equal(running.ProcessIDs, []string{"proc-7"}) || !strings.Contains(err.Error(), "proc-7") || !strings.Contains(err.Error(), "no failure")) {
					t.Errorf("answer = %v, want proc-7 named as still running, no failure", err)
				}
			})
		})
	}
}

// witness: internal/ops/process.go | pending = append(pending, ids[i]) → pending = []string{ids[i]}
func TestWaitProcesses_BWPending_ATimedOutWaitNamesEveryProcessNotSeenToEnd(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		mock := platform.NewMock().WithPushes(make(chan struct{})).
			WithProcess(&platform.Process{ID: "p-1", Status: platform.ProcessStatusRunning}).
			WithProcess(&platform.Process{ID: "p-2", Status: platform.ProcessStatusRunning})
		got, err := WaitProcesses(t.Context(), mock, []string{"p-1", "p-2"}, nil)
		if err != nil {
			t.Fatalf("a wait that ran out failed: %v", err)
		}
		if !got.TimedOut || !slices.Equal(got.Pending, []string{"p-1", "p-2"}) {
			t.Fatalf("wait = timedOut %t pending %v, want both processes pending", got.TimedOut, got.Pending)
		}
		if !strings.Contains(got.Message, "p-1, p-2") {
			t.Errorf("message = %q, want both ids", got.Message)
		}
	})
}

// witness: internal/ops/process_follow.go | following.Go(func() { → func(run func()) { run() }(func() {
func TestWaitProcesses_BWEach_TellsEachEndAsItComes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		mock := platform.NewMock().WithPushes(make(chan struct{})).
			WithProcess(&platform.Process{ID: "p-slow", ActionName: "stack.create", Status: platform.ProcessStatusRunning}).
			WithProcess(&platform.Process{ID: "p-quick", ActionName: "stack.start", Status: platform.ProcessStatusFinished})
		var told []string
		got, err := WaitProcesses(t.Context(), mock, []string{"p-slow", "p-quick"}, func(message string, _, _ float64) {
			told = append(told, message)
			if strings.Contains(message, "1 of 2 ended") {
				mock.WithProcess(&platform.Process{ID: "p-slow", ActionName: "stack.create", Status: platform.ProcessStatusFailed})
			}
		})
		if err != nil || !got.Settled {
			t.Fatalf("wait = %+v, %v; told %q", got, err, told)
		}
		if !slices.Contains(told, "Process p-quick: stack.start FINISHED, 1 of 2 ended") {
			t.Errorf("told %q, want the quick one's end while the slow one runs", told)
		}
		if got.Processes[0].ProcessID != "p-slow" || got.Processes[0].Status != platform.ProcessStatusFailed || got.Processes[1].ProcessID != "p-quick" {
			t.Errorf("whole = %+v, want both ends in the asked order", got.Processes)
		}
	})
}

// witness: internal/ops/handback.go | ProcessOutcomeOf(p.Status).Ended() → false
func TestPollBuild_BWBuildEnded_AnEndedBuildIsNotHandedBack(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		mock := platform.NewMock().WithPushes(make(chan struct{})).
			WithServiceAppVersions("svc-1", []platform.AppVersionEvent{{ID: "av-2", ProjectID: "proj-1", ServiceStackID: "svc-1", Status: platform.AppVersionStatusActive.Status(), Build: &platform.BuildInfo{}, Sequence: 2}}).
			WithProjectProcesses([]platform.Process{
				{ID: "p-ours", ActionName: "stack.build", Status: platform.ProcessStatusFinished, AppVersion: &platform.ProcessAppVersion{ID: "av-2"}},
			})
		var told []StartedProcess
		ctx := WithHandBack(t.Context(), func(p []StartedProcess) { told = append(told, p...) })
		build, err := PollBuild(ctx, mock, &DeployResult{TargetServiceID: "svc-1", buildFrom: 2}, nil)
		if err != nil || build == nil || !build.Status.Is(platform.AppVersionStatusActive) {
			t.Fatalf("build = %+v, err %v; want av-2 ACTIVE", build, err)
		}
		if len(told) != 0 {
			t.Errorf("handed back %v, want the build's own end", told)
		}
	})
}

// witness: internal/ops/handback.go | if p.AppVersion == nil || p.AppVersion.ID != build.ID { → if p.AppVersion == nil {
func TestPollBuild_BWBuildID_NamesTheProcessThatDrivesTheBuild(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		mock := platform.NewMock().WithPushes(make(chan struct{})).
			WithServiceAppVersions("svc-1", []platform.AppVersionEvent{{ID: "av-2", ProjectID: "proj-1", ServiceStackID: "svc-1", Status: platform.BuildStatusBuilding.Status(), Sequence: 2}}).
			WithProjectProcesses([]platform.Process{
				{ID: "p-other", ActionName: "stack.build", AppVersion: &platform.ProcessAppVersion{ID: "av-9"}},
				{ID: "p-ours", ActionName: "stack.build", Status: "RUNNING", AppVersion: &platform.ProcessAppVersion{ID: "av-2"},
					ServiceStacks: []platform.ServiceStackRef{{ID: "svc-build", Name: "buildapi"}, {ID: "svc-1", Name: "api"}}},
			})
		var told [][]StartedProcess
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		ctx = WithHandBack(ctx, func(p []StartedProcess) { told = append(told, p) })
		_, _ = PollBuild(ctx, mock, &DeployResult{TargetServiceID: "svc-1", buildFrom: 2}, nil)
		if len(told) != 1 || !slices.Equal(told[0], []StartedProcess{{ProcessID: "p-ours", Action: "stack.build", Status: "RUNNING", Service: "api", AppVersionID: "av-2"}}) {
			t.Errorf("told %v, want p-ours once", told)
		}
	})
}
