// Tests for: ops/progress.go — PollProcess with step-up intervals.
package ops

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

// TestPollProcess_WaitsThroughRollbackingCanceling pins that the poll loop's
// terminal check is IsProcessLive, not the narrower cancel-eligibility set: a
// process passing through ROLLBACKING / CANCELING is still in flight, so the poll
// must keep going to the true terminal state (FAILED here) instead of returning a
// non-terminal status as "done" (which would make wait report a rolling-back
// process as settled).
func TestPollProcess_WaitsThroughRollbackingCanceling(t *testing.T) {
	t.Parallel()
	seq := newSequencer(
		platform.ProcessStatusRunning,
		platform.ProcessStatusRollbacking,
		platform.ProcessStatusCanceling,
		platform.ProcessStatusFailed,
	)
	cfg := testConfig()
	cfg.timeout = 2 * time.Second
	proc, err := pollProcess(context.Background(), seq, "proc-1", nil, cfg)
	if err != nil {
		t.Fatalf("pollProcess: %v", err)
	}
	if proc.Status != platform.ProcessStatusFailed {
		t.Errorf("poll must wait through ROLLBACKING/CANCELING to the terminal state; got %q", proc.Status)
	}
}

// newSequencer returns a *platform.Mock configured so that successive
// GetProcess("proc-1") calls progress through the given statuses
// (statuses[0] on call 1, statuses[1] on call 2, etc.; the last status
// sticks once the sequence is exhausted).
//
// Pre-Phase-3.1 this was a wrapper struct (processSequencer) that
// embedded *platform.Mock and overrode GetProcess with its own idx
// counter. After Phase 3.1 platform.Mock owns the scenario API
// natively (WithProcessScenario / scenarioStatusAt); this helper
// became a thin shim. Two parallel patterns collapse to one.
func newSequencer(statuses ...string) *platform.Mock {
	if len(statuses) == 0 {
		panic("newSequencer requires at least one status")
	}
	mock := platform.NewMock().WithProcess(&platform.Process{
		ID:         "proc-1",
		ActionName: "test",
		Created:    "2025-01-01T00:00:00Z",
	})
	transitions := make([]platform.ProcessTransition, 0, len(statuses)-1)
	for i, status := range statuses[1:] {
		transitions = append(transitions, platform.ProcessTransition{
			AtCall: i + 2, // statuses[1] becomes call 2, statuses[2] call 3, etc.
			Status: status,
		})
	}
	mock.WithProcessScenario("proc-1", platform.ProcessScenario{
		InitialStatus: statuses[0],
		Transitions:   transitions,
	})
	return mock
}

func testConfig() waitConfig {
	return waitConfig{timeout: 50 * time.Millisecond}
}

func TestPollProcess_ImmediateFinish(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		status string
	}{
		{name: statusFinished, status: statusFinished},
		{name: statusFailed, status: statusFailed},
		{name: "CANCELED", status: statusCanceled},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			seq := newSequencer(tt.status)
			ctx := context.Background()

			proc, err := pollProcess(ctx, seq, "proc-1", nil, testConfig())
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if proc.Status != tt.status {
				t.Errorf("status = %s, want %s", proc.Status, tt.status)
			}
		})
	}
}

func TestPollProcess_PollThenFinish(t *testing.T) {
	t.Parallel()

	seq := newSequencer("PENDING", "RUNNING", statusFinished)
	ctx := context.Background()

	proc, err := pollProcess(ctx, seq, "proc-1", nil, testConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if proc.Status != statusFinished {
		t.Errorf("status = %s, want FINISHED", proc.Status)
	}
}

func TestPollProcess_Failed(t *testing.T) {
	t.Parallel()

	reason := "build error"
	// Inline construction (instead of newSequencer + per-element mutation) —
	// FailReason has to ride on the base Process record because the
	// scenario API keys only Status across calls.
	mock := platform.NewMock().
		WithProcess(&platform.Process{
			ID:         "proc-1",
			ActionName: "test",
			Created:    "2025-01-01T00:00:00Z",
			FailReason: &reason,
		}).
		WithProcessScenario("proc-1", platform.ProcessScenario{
			InitialStatus: "PENDING",
			Transitions:   []platform.ProcessTransition{{AtCall: 2, Status: statusFailed}},
		})
	ctx := context.Background()

	proc, err := pollProcess(ctx, mock, "proc-1", nil, testConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if proc.Status != statusFailed {
		t.Errorf("status = %s, want FAILED", proc.Status)
	}
	if proc.FailReason == nil || *proc.FailReason != reason {
		t.Errorf("failReason = %v, want %q", proc.FailReason, reason)
	}
}

func TestPollProcess_ContextCanceled(t *testing.T) {
	t.Parallel()

	// Always returns PENDING — never terminates on its own.
	seq := newSequencer("PENDING")
	ctx, cancel := context.WithCancel(context.Background())

	// The first progress receipt proves the poll has observed the process.
	_, err := pollProcess(ctx, seq, "proc-1", func(string, float64, float64) { cancel() }, testConfig())
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if err != context.Canceled {
		t.Errorf("error = %v, want context.Canceled", err)
	}
}

func TestPollProcess_CallbackCalled(t *testing.T) {
	t.Parallel()

	seq := newSequencer("PENDING", "RUNNING", statusFinished)
	ctx := context.Background()

	var mu sync.Mutex
	var calls []string
	cb := func(message string, progress, total float64) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, message)
		if total != 100 {
			t.Errorf("total = %v, want 100", total)
		}
	}

	proc, err := pollProcess(ctx, seq, "proc-1", cb, testConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if proc.Status != statusFinished {
		t.Errorf("status = %s, want FINISHED", proc.Status)
	}

	mu.Lock()
	defer mu.Unlock()
	// Callback is emitted only for in-progress states — terminal states (FINISHED,
	// FAILED, CANCELED) are returned directly without a progress notification to
	// avoid a client-side race in Claude Code's MCP JS SDK: its _onresponse
	// synchronously deletes the progress handler while _onnotification dispatches
	// via microtask, so a same-chunk progress+response sequence fires
	// "Received a progress notification for an unknown token" and tears down the
	// stdio transport. Sequence PENDING, RUNNING, FINISHED → 2 callbacks.
	if len(calls) != 2 {
		t.Errorf("callback called %d times, want 2", len(calls))
	}
	for _, msg := range calls {
		if msg == "Process proc-1: "+statusFinished {
			t.Errorf("terminal-state callback emitted (%q) — would race with tool response", msg)
		}
	}
}

func TestPollProcess_NilCallback(t *testing.T) {
	t.Parallel()

	seq := newSequencer(statusFinished)
	ctx := context.Background()

	// Must not panic with nil callback.
	proc, err := pollProcess(ctx, seq, "proc-1", nil, testConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if proc.Status != statusFinished {
		t.Errorf("status = %s, want FINISHED", proc.Status)
	}
}

func TestPollProcess_Timeout(t *testing.T) {
	t.Parallel()

	seq := newSequencer("PENDING") // Never terminates.
	ctx := context.Background()

	cfg := testConfig()
	cfg.timeout = 10 * time.Millisecond

	_, err := pollProcess(ctx, seq, "proc-1", nil, cfg)
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}

	var pe *platform.PlatformError
	if !errorAs(err, &pe) {
		t.Fatalf("expected PlatformError, got %T: %v", err, err)
	}
	if pe.Code != platform.ErrAPITimeout {
		t.Errorf("code = %s, want %s", pe.Code, platform.ErrAPITimeout)
	}
}

// TestPollProcess_GetProcessError verifies that API errors are propagated.
func TestPollProcess_GetProcessError(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithError("GetProcess", fmt.Errorf("connection refused"))
	ctx := context.Background()

	_, err := pollProcess(ctx, mock, "proc-1", nil, testConfig())
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

// --- PollBuild tests ---

// appVersionSequencer wraps platform.Mock and overrides ListServiceAppVersions
// to return a sequence of app version event slices for PollBuild tests.
type appVersionSequencer struct {
	*platform.Mock
	mu         sync.Mutex
	sequence   [][]platform.AppVersionEvent
	idx        int
	beforePoll func()
}

func (s *appVersionSequencer) ListServiceAppVersions(_ context.Context, _ string) ([]platform.AppVersionEvent, error) {
	if s.beforePoll != nil {
		s.beforePoll()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.idx >= len(s.sequence) {
		return s.sequence[len(s.sequence)-1], nil
	}
	events := s.sequence[s.idx]
	s.idx++
	return events, nil
}

func newBuildSequencer(statuses ...string) *appVersionSequencer {
	seq := make([][]platform.AppVersionEvent, len(statuses))
	for i, s := range statuses {
		seq[i] = []platform.AppVersionEvent{
			{
				ID:             fmt.Sprintf("av-%d", i),
				ProjectID:      "proj-1",
				ServiceStackID: "svc-1",
				Status:         s,
				Sequence:       i + 1,
				Created:        "2025-01-01T00:00:00Z",
				LastUpdate:     "2025-01-01T00:00:00Z",
			},
		}
	}
	return &appVersionSequencer{
		Mock:     platform.NewMock(),
		sequence: seq,
	}
}

func TestPollBuild_ImmediateActive(t *testing.T) {
	t.Parallel()

	seq := newBuildSequencer(statusActive)
	ctx := context.Background()

	event, err := pollBuild(ctx, seq, "svc-1", 0, nil, testConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if event.Status != statusActive {
		t.Errorf("status = %s, want ACTIVE", event.Status)
	}
}

func TestPollBuild_ImmediateFailed(t *testing.T) {
	t.Parallel()

	seq := newBuildSequencer(statusBuildFailed)
	ctx := context.Background()

	event, err := pollBuild(ctx, seq, "svc-1", 0, nil, testConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if event.Status != statusBuildFailed {
		t.Errorf("status = %s, want BUILD_FAILED", event.Status)
	}
}

func TestPollBuild_BuildingThenActive(t *testing.T) {
	t.Parallel()

	seq := newBuildSequencer(statusBuilding, statusBuilding, statusActive)
	ctx := context.Background()

	event, err := pollBuild(ctx, seq, "svc-1", 0, nil, testConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if event.Status != statusActive {
		t.Errorf("status = %s, want ACTIVE", event.Status)
	}
}

func TestPollBuild_UploadingThroughActive(t *testing.T) {
	t.Parallel()

	// UPLOADING is an in-progress state — the poller must wait through it.
	// A stuck UPLOADING from a killed push gets reused by the next attempt,
	// so the poller sees UPLOADING → BUILDING → ACTIVE.
	seq := newBuildSequencer("UPLOADING", "UPLOADING", statusBuilding, statusActive)
	ctx := context.Background()

	event, err := pollBuild(ctx, seq, "svc-1", 0, nil, testConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if event.Status != statusActive {
		t.Errorf("status = %s, want ACTIVE", event.Status)
	}
}

func TestPollBuild_FullLifecycleThroughActive(t *testing.T) {
	t.Parallel()

	// Full AppVersion lifecycle: UPLOADING → WAITING_TO_BUILD → BUILDING →
	// PREPARING_RUNTIME → WAITING_TO_DEPLOY → DEPLOYING → ACTIVE.
	// All intermediate states must be treated as in-progress.
	seq := newBuildSequencer(
		"UPLOADING", "WAITING_TO_BUILD", "WAITING_TO_BUILD",
		statusBuilding, "PREPARING_RUNTIME", "WAITING_TO_DEPLOY",
		"DEPLOYING", statusActive,
	)
	// Hold every poll until the test observes it; the held time is unrelated
	// to the poll's injected clock.
	entered, release := make(chan struct{}), make(chan struct{})
	seq.beforePoll = func() { entered <- struct{}{}; <-release }
	ctx := context.Background()
	type result struct {
		event *platform.AppVersionEvent
		err   error
	}
	done := make(chan result, 1)
	go func() {
		event, err := pollBuild(ctx, seq, "svc-1", 0, nil, testConfig())
		done <- result{event, err}
	}()
	for range 8 {
		select {
		case <-entered:
			release <- struct{}{}
		case got := <-done:
			t.Fatalf("poll ended before all lifecycle states: %+v", got)
		}
	}
	got := <-done
	event, err := got.event, got.err
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if event.Status != statusActive {
		t.Errorf("status = %s, want ACTIVE", event.Status)
	}
}

func TestPollBuild_WaitingToBuild_IsInProgress(t *testing.T) {
	t.Parallel()

	// WAITING_TO_BUILD occurs when a deploy is queued behind another build.
	// The poller must wait, not treat it as terminal (which caused double deploys).
	seq := newBuildSequencer("WAITING_TO_BUILD", "WAITING_TO_BUILD", statusBuilding, statusActive)
	ctx := context.Background()

	event, err := pollBuild(ctx, seq, "svc-1", 0, nil, testConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if event.Status != statusActive {
		t.Errorf("status = %s, want ACTIVE", event.Status)
	}
}

func TestPollBuild_NoEventThenAppears(t *testing.T) {
	t.Parallel()

	// First call returns no events, second returns ACTIVE.
	seq := &appVersionSequencer{
		Mock: platform.NewMock(),
		sequence: [][]platform.AppVersionEvent{
			{}, // no events yet
			{
				{
					ID:             "av-1",
					ProjectID:      "proj-1",
					ServiceStackID: "svc-1",
					Status:         statusActive,
					Sequence:       1,
					Created:        "2025-01-01T00:00:00Z",
					LastUpdate:     "2025-01-01T00:00:00Z",
				},
			},
		},
	}
	ctx := context.Background()

	event, err := pollBuild(ctx, seq, "svc-1", 0, nil, testConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if event.Status != statusActive {
		t.Errorf("status = %s, want ACTIVE", event.Status)
	}
}

func TestPollBuild_Timeout(t *testing.T) {
	t.Parallel()

	seq := newBuildSequencer(statusBuilding) // Never terminates.
	ctx := context.Background()

	cfg := testConfig()
	cfg.timeout = 10 * time.Millisecond

	event, err := pollBuild(ctx, seq, "svc-1", 0, nil, cfg)
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	// Given up, it still names the build it followed: the client follows it on.
	if event == nil || event.ID != "av-0" || event.Status != statusBuilding {
		t.Errorf("event = %+v, want the BUILDING build av-0", event)
	}

	var pe *platform.PlatformError
	if !errorAs(err, &pe) {
		t.Fatalf("expected PlatformError, got %T: %v", err, err)
	}
	if pe.Code != platform.ErrAPITimeout {
		t.Errorf("code = %s, want %s", pe.Code, platform.ErrAPITimeout)
	}
}

func TestPollBuild_ContextCanceled(t *testing.T) {
	t.Parallel()

	seq := newBuildSequencer(statusBuilding)
	ctx, cancel := context.WithCancel(context.Background())

	event, err := pollBuild(ctx, seq, "svc-1", 0, func(string, float64, float64) { cancel() }, testConfig())
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if event == nil || event.ID != "av-0" {
		t.Errorf("event = %+v, want the build av-0 it followed", event)
	}
	if err != context.Canceled {
		t.Errorf("error = %v, want context.Canceled", err)
	}
}

func TestPollBuild_SearchError(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithError("SearchAppVersions", fmt.Errorf("connection refused"))
	ctx := context.Background()

	_, err := pollBuild(ctx, mock, "svc-1", 0, nil, testConfig())
	if err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestPollBuild_CallbackCalled(t *testing.T) {
	t.Parallel()

	seq := newBuildSequencer(statusBuilding, statusActive)
	ctx := context.Background()

	var mu sync.Mutex
	var calls []string
	cb := func(message string, progress, total float64) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, message)
		if total != 100 {
			t.Errorf("total = %v, want 100", total)
		}
	}

	event, err := pollBuild(ctx, seq, "svc-1", 0, cb, testConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if event.Status != statusActive {
		t.Errorf("status = %s, want ACTIVE", event.Status)
	}

	mu.Lock()
	defer mu.Unlock()
	// Callback is emitted only for in-progress build states — terminal states
	// (ACTIVE, failed pipeline) are returned directly. See pollProcess callback
	// test for the full rationale (Claude Code MCP JS race on same-chunk
	// progress+response). Sequence BUILDING, ACTIVE → 1 callback.
	if len(calls) != 1 {
		t.Errorf("callback called %d times, want 1", len(calls))
	}
	for _, msg := range calls {
		if msg == "Build svc-1: "+statusActive {
			t.Errorf("terminal-state callback emitted (%q) — would race with tool response", msg)
		}
	}
}

func TestPollBuild_PublicFunction(t *testing.T) {
	t.Parallel()

	// Immediate ACTIVE — no actual waiting needed.
	seq := newBuildSequencer(statusActive)
	ctx := context.Background()

	event, err := PollBuild(ctx, seq, &DeployResult{TargetServiceID: "svc-1"}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if event.Status != statusActive {
		t.Errorf("status = %s, want ACTIVE", event.Status)
	}
}

// errorAs is a test helper that wraps errors.As to avoid importing errors.
func errorAs(err error, target any) bool {
	if t, ok := target.(**platform.PlatformError); ok {
		for err != nil {
			if pe, ok := err.(*platform.PlatformError); ok {
				*t = pe
				return true
			}
			// Check for wrapped errors.
			if uw, ok := err.(interface{ Unwrap() error }); ok {
				err = uw.Unwrap()
			} else {
				return false
			}
		}
	}
	return false
}

// --- Defensive polling tests ---

func TestPollBuild_UnknownStatus_TerminatesImmediately(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		status string
	}{
		{"PREPARING_RUNTIME_FAILED", "PREPARING_RUNTIME_FAILED"},
		{"WEIRD_STATUS", "WEIRD_STATUS"},
		{"CANCELED", "CANCELED"},
		{"UNKNOWN_FUTURE_STATUS", "UNKNOWN_FUTURE_STATUS"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			seq := newBuildSequencer(tt.status)
			ctx := context.Background()

			event, err := pollBuild(ctx, seq, "svc-1", 0, nil, testConfig())
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if event.Status != tt.status {
				t.Errorf("status = %s, want %s", event.Status, tt.status)
			}
		})
	}
}

func TestPollProcess_UnknownStatus_TerminatesImmediately(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		status string
	}{
		{"SOME_NEW_STATUS", "SOME_NEW_STATUS"},
		{"WEIRD_STATUS", "WEIRD_STATUS"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			seq := newSequencer(tt.status)
			ctx := context.Background()

			proc, err := pollProcess(ctx, seq, "proc-1", nil, testConfig())
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if proc.Status != tt.status {
				t.Errorf("status = %s, want %s", proc.Status, tt.status)
			}
		})
	}
}

func TestPollBuild_PipelineFailedTimestamp_Terminates(t *testing.T) {
	t.Parallel()

	// Status is still BUILDING but PipelineFailed is set — should terminate immediately.
	failed := "2025-01-01T00:01:00Z"
	seq := &appVersionSequencer{
		Mock: platform.NewMock(),
		sequence: [][]platform.AppVersionEvent{
			{
				{
					ID:             "av-1",
					ProjectID:      "proj-1",
					ServiceStackID: "svc-1",
					Status:         statusBuilding,
					Sequence:       1,
					Created:        "2025-01-01T00:00:00Z",
					LastUpdate:     "2025-01-01T00:01:00Z",
					Build: &platform.BuildInfo{
						PipelineFailed: &failed,
					},
				},
			},
		},
	}
	ctx := context.Background()

	event, err := pollBuild(ctx, seq, "svc-1", 0, nil, testConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if event.Status != statusBuilding {
		t.Errorf("status = %s, want BUILDING (PipelineFailed overrides)", event.Status)
	}
	if event.Build == nil || event.Build.PipelineFailed == nil {
		t.Error("expected PipelineFailed to be set")
	}
}

func TestPollBuild_ImmediatePreparingRuntimeFailed(t *testing.T) {
	t.Parallel()

	// The original bug: PREPARING_RUNTIME_FAILED should terminate immediately.
	seq := newBuildSequencer("PREPARING_RUNTIME_FAILED")
	ctx := context.Background()

	event, err := pollBuild(ctx, seq, "svc-1", 0, nil, testConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if event.Status != "PREPARING_RUNTIME_FAILED" {
		t.Errorf("status = %s, want PREPARING_RUNTIME_FAILED", event.Status)
	}
}

// TestPollProcess_PublicFunction verifies the public PollProcess uses defaults.
func TestPollProcess_PublicFunction(t *testing.T) {
	t.Parallel()

	// Immediate finish — no actual waiting needed.
	seq := newSequencer(statusFinished)
	ctx := context.Background()

	proc, err := PollProcess(ctx, seq, "proc-1", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if proc.Status != statusFinished {
		t.Errorf("status = %s, want FINISHED", proc.Status)
	}
}

// witness: internal/ops/progress.go | if versions[i].Sequence < buildFrom { → if versions[i].Sequence < 0 {
func TestPollBuild_BWOwn_OlderActiveVersion_NotTheDeploysBuild(t *testing.T) {
	t.Parallel()

	old := platform.AppVersionEvent{ID: "av-old", ServiceStackID: "svc-1", Source: "CLI", Status: statusActive, Sequence: 7, Build: &platform.BuildInfo{}}
	backup := old
	backup.Status = "BACKUP"
	own := func(status string) platform.AppVersionEvent {
		return platform.AppVersionEvent{ID: "av-own", ServiceStackID: "svc-1", Source: "CLI", Status: status, Sequence: 8, Build: &platform.BuildInfo{}}
	}
	tests := []struct {
		name     string
		reads    [][]platform.AppVersionEvent
		wantID   string
		wantStat string
	}{
		{"own build not yet listed, then deployed", [][]platform.AppVersionEvent{{old}, {own("BUILDING"), old}, {own(statusActive), backup}}, "av-own", statusActive},
		{"own build failed beside the old active one", [][]platform.AppVersionEvent{{old}, {own(statusBuildFailed), old}}, "av-own", statusBuildFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			seq := &appVersionSequencer{Mock: platform.NewMock(), sequence: tt.reads}
			event, err := pollBuild(context.Background(), seq, "svc-1", 8, nil, testConfig())
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if event.ID != tt.wantID || event.Status != tt.wantStat {
				t.Errorf("build = %s %s, want %s %s", event.ID, event.Status, tt.wantID, tt.wantStat)
			}
		})
	}
}

// witness: internal/ops/progress.go | case <-wakes: → case <-time.After(time.Millisecond):
func TestPollProcess_BWPush_ReadsAgainOnlyOnAPush(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		push      bool
		wantReads int
		wantErr   bool
	}{
		{"a push after the process ended wakes the read that answers it", true, 2, false},
		{"no push: one more read when the time is up", false, 2, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				pushes := make(chan struct{})
				mock := &countedReads{Mock: platform.NewMock().WithPushes(pushes).
					WithProcess(&platform.Process{ID: "proc-1", Status: platform.ProcessStatusRunning})}
				type answer struct {
					proc *platform.Process
					err  error
				}
				done := make(chan answer, 1)
				go func() {
					proc, err := pollProcess(t.Context(), mock, "proc-1", nil, waitConfig{timeout: 10 * time.Minute})
					done <- answer{proc, err}
				}()
				time.Sleep(5 * time.Minute)
				synctest.Wait()
				if got := int(mock.reads.Load()); got != 1 {
					t.Fatalf("reads in five quiet minutes = %d, want 1", got)
				}
				if tt.push {
					mock.WithProcess(&platform.Process{ID: "proc-1", Status: platform.ProcessStatusFinished})
					pushes <- struct{}{}
				}
				got := <-done
				if reads := int(mock.reads.Load()); reads != tt.wantReads {
					t.Errorf("reads = %d, want %d", reads, tt.wantReads)
				}
				if (got.err != nil) != tt.wantErr {
					t.Fatalf("err = %v, want error %v", got.err, tt.wantErr)
				}
				if !tt.wantErr && got.proc.Status != platform.ProcessStatusFinished {
					t.Errorf("status = %s, want FINISHED", got.proc.Status)
				}
			})
		})
	}
}

// countedReads counts the process reads a wait makes.
type countedReads struct {
	*platform.Mock
	reads atomic.Int32
}

func (c *countedReads) GetProcess(ctx context.Context, id string) (*platform.Process, error) {
	c.reads.Add(1)
	return c.Mock.GetProcess(ctx, id)
}
