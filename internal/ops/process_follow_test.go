package ops

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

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

// witness: internal/ops/process.go | return results, ids[i:], nil → return results, ids[i:i+1], nil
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
