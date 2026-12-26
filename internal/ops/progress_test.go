// Tests for: ops/progress.go — PollProcess with step-up intervals.
package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"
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
		{name: platform.ProcessStatusFinished, status: platform.ProcessStatusFinished},
		{name: platform.ProcessStatusFailed, status: platform.ProcessStatusFailed},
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

	seq := newSequencer("PENDING", "RUNNING", platform.ProcessStatusFinished)
	ctx := context.Background()

	proc, err := pollProcess(ctx, seq, "proc-1", nil, testConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if proc.Status != platform.ProcessStatusFinished {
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
			Transitions:   []platform.ProcessTransition{{AtCall: 2, Status: platform.ProcessStatusFailed}},
		})
	ctx := context.Background()

	proc, err := pollProcess(ctx, mock, "proc-1", nil, testConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if proc.Status != platform.ProcessStatusFailed {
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

	seq := newSequencer("PENDING", "RUNNING", platform.ProcessStatusFinished)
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
	if proc.Status != platform.ProcessStatusFinished {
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
		if msg == "Process proc-1: "+platform.ProcessStatusFinished {
			t.Errorf("terminal-state callback emitted (%q) — would race with tool response", msg)
		}
	}
}

func TestPollProcess_NilCallback(t *testing.T) {
	t.Parallel()

	seq := newSequencer(platform.ProcessStatusFinished)
	ctx := context.Background()

	// Must not panic with nil callback.
	proc, err := pollProcess(ctx, seq, "proc-1", nil, testConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if proc.Status != platform.ProcessStatusFinished {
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
				Status:         platform.ReadVersionStatus(s),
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

	seq := newBuildSequencer("ACTIVE")
	ctx := context.Background()

	event, err := pollBuild(ctx, seq, "svc-1", 0, nil, testConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !event.Status.Is(platform.AppVersionStatusActive) {
		t.Errorf("status = %s, want ACTIVE", event.Status)
	}
}

func TestPollBuild_ImmediateFailed(t *testing.T) {
	t.Parallel()

	seq := newBuildSequencer(platform.BuildStatusBuildFailed.String())
	ctx := context.Background()

	event, err := pollBuild(ctx, seq, "svc-1", 0, nil, testConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !event.Status.Is(platform.BuildStatusBuildFailed) {
		t.Errorf("status = %s, want BUILD_FAILED", event.Status)
	}
}

func TestPollBuild_BuildingThenActive(t *testing.T) {
	t.Parallel()

	seq := newBuildSequencer(platform.BuildStatusBuilding.String(), platform.BuildStatusBuilding.String(), "ACTIVE")
	ctx := context.Background()

	event, err := pollBuild(ctx, seq, "svc-1", 0, nil, testConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !event.Status.Is(platform.AppVersionStatusActive) {
		t.Errorf("status = %s, want ACTIVE", event.Status)
	}
}

func TestPollBuild_UploadingThroughActive(t *testing.T) {
	t.Parallel()

	// UPLOADING is an in-progress state — the poller must wait through it.
	// A stuck UPLOADING from a killed push gets reused by the next attempt,
	// so the poller sees UPLOADING → BUILDING → ACTIVE.
	seq := newBuildSequencer("UPLOADING", "UPLOADING", platform.BuildStatusBuilding.String(), "ACTIVE")
	ctx := context.Background()

	event, err := pollBuild(ctx, seq, "svc-1", 0, nil, testConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !event.Status.Is(platform.AppVersionStatusActive) {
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
		platform.BuildStatusBuilding.String(), "PREPARING_RUNTIME", "WAITING_TO_DEPLOY",
		"DEPLOYING", "ACTIVE",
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
	if !event.Status.Is(platform.AppVersionStatusActive) {
		t.Errorf("status = %s, want ACTIVE", event.Status)
	}
}

func TestPollBuild_WaitingToBuild_IsInProgress(t *testing.T) {
	t.Parallel()

	// WAITING_TO_BUILD occurs when a deploy is queued behind another build.
	// The poller must wait, not treat it as terminal (which caused double deploys).
	seq := newBuildSequencer("WAITING_TO_BUILD", "WAITING_TO_BUILD", platform.BuildStatusBuilding.String(), "ACTIVE")
	ctx := context.Background()

	event, err := pollBuild(ctx, seq, "svc-1", 0, nil, testConfig())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !event.Status.Is(platform.AppVersionStatusActive) {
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
					Status:         platform.AppVersionStatusActive.Status(),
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
	if !event.Status.Is(platform.AppVersionStatusActive) {
		t.Errorf("status = %s, want ACTIVE", event.Status)
	}
}

func TestPollBuild_Timeout(t *testing.T) {
	t.Parallel()

	seq := newBuildSequencer(platform.BuildStatusBuilding.String()) // Never terminates.
	ctx := context.Background()

	cfg := testConfig()
	cfg.timeout = 10 * time.Millisecond

	event, err := pollBuild(ctx, seq, "svc-1", 0, nil, cfg)
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	// Given up, it still names the build it followed: the client follows it on.
	if event == nil || event.ID != "av-0" || !event.Status.Is(platform.BuildStatusBuilding) {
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

	seq := newBuildSequencer(platform.BuildStatusBuilding.String())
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

func TestPollBuild_CallbackCalled(t *testing.T) {
	t.Parallel()

	seq := newBuildSequencer(platform.BuildStatusBuilding.String(), "ACTIVE")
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
	if !event.Status.Is(platform.AppVersionStatusActive) {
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
		if msg == "Build svc-1: "+"ACTIVE" {
			t.Errorf("terminal-state callback emitted (%q) — would race with tool response", msg)
		}
	}
}

func TestPollBuild_PublicFunction(t *testing.T) {
	t.Parallel()

	// Immediate ACTIVE — no actual waiting needed.
	seq := newBuildSequencer("ACTIVE")
	ctx := context.Background()

	event, err := PollBuild(ctx, seq, &DeployResult{TargetServiceID: "svc-1"}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !event.Status.Is(platform.AppVersionStatusActive) {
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

// witness: internal/ops/progress.go | return event.PipelineFailed() || event.Status.Runs() → return event.PipelineFailed() || event.Status.Runs() || !event.Status.InProgress()
func TestPollBuild_BWUnknown_AStatusZcpDoesNotKnowRunsTheWaitToItsBound(t *testing.T) {
	t.Parallel()
	seq := newBuildSequencer("UNKNOWN_FUTURE_STATUS")

	event, err := pollBuild(context.Background(), seq, "svc-1", 0, nil, testConfig())
	var pe *platform.PlatformError
	if !errors.As(err, &pe) || pe.Code != platform.ErrAPITimeout {
		t.Fatalf("err = %v, want the wait to run to its bound (%s)", err, platform.ErrAPITimeout)
	}
	if event == nil || event.Status.String() != "UNKNOWN_FUTURE_STATUS" {
		t.Errorf("event = %+v, want the build it followed, status as Zerops sent it", event)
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
					Status:         platform.BuildStatusBuilding.Status(),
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
	if !event.Status.Is(platform.BuildStatusBuilding) {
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
	if !event.Status.Is(platform.BuildStatusPreparingRuntimeFail) {
		t.Errorf("status = %s, want PREPARING_RUNTIME_FAILED", event.Status)
	}
}

// TestPollProcess_PublicFunction verifies the public PollProcess uses defaults.
func TestPollProcess_PublicFunction(t *testing.T) {
	t.Parallel()

	// Immediate finish — no actual waiting needed.
	seq := newSequencer(platform.ProcessStatusFinished)
	ctx := context.Background()

	proc, err := PollProcess(ctx, seq, "proc-1", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if proc.Status != platform.ProcessStatusFinished {
		t.Errorf("status = %s, want FINISHED", proc.Status)
	}
}

// witness: internal/ops/progress.go | if versions[i].Sequence < deploy.buildFrom { → if versions[i].Sequence < 0 {
// witness: internal/ops/progress.go | versions[i].Sequence < own.Sequence) → versions[i].Sequence > own.Sequence)
// witness: internal/ops/progress.go | if own == nil || buildAppeared(&versions[i]) && ( → if own == nil || (
func TestPollBuild_BWOwn_OlderActiveVersion_NotTheDeploysBuild(t *testing.T) {
	t.Parallel()

	old := platform.AppVersionEvent{ID: "av-old", ServiceStackID: "svc-1", Source: "CLI", Status: platform.AppVersionStatusActive.Status(), Sequence: 7, Build: &platform.BuildInfo{}}
	backup := old
	backup.Status = platform.BuildStatusBackup.Status()
	own := func(status string) platform.AppVersionEvent {
		return platform.AppVersionEvent{ID: "av-own", ServiceStackID: "svc-1", Source: "CLI", Status: platform.ReadVersionStatus(status), Sequence: 9, Build: &platform.BuildInfo{}}
	}
	later := func(status string) platform.AppVersionEvent {
		return platform.AppVersionEvent{ID: "av-later", ServiceStackID: "svc-1", Source: "CLI", Status: platform.ReadVersionStatus(status), Sequence: 10, Build: &platform.BuildInfo{}}
	}
	stuck := platform.AppVersionEvent{ID: "av-stuck", ServiceStackID: "svc-1", Source: "CLI", Status: platform.AppVersionStatusUploading.Status(), Sequence: 8}
	tests := []struct {
		name     string
		reads    [][]platform.AppVersionEvent
		wantID   string
		wantStat string
	}{
		{"own build not yet listed, then deployed", [][]platform.AppVersionEvent{{old}, {own("BUILDING"), old}, {own("ACTIVE"), backup}}, "av-own", "ACTIVE"},
		{"own build failed beside the old active one", [][]platform.AppVersionEvent{{old}, {own(platform.BuildStatusBuildFailed.String()), old}}, "av-own", platform.BuildStatusBuildFailed.String()},
		{"own build failed beside a later one that runs", [][]platform.AppVersionEvent{{later("ACTIVE"), own("BUILD_FAILED"), old}}, "av-own", "BUILD_FAILED"},
		{"a later build runs while own one builds", [][]platform.AppVersionEvent{{own("BUILDING"), later("ACTIVE")}, {own("BUILD_FAILED"), later("ACTIVE")}}, "av-own", "BUILD_FAILED"},
		{"an upload that never ended before own build", [][]platform.AppVersionEvent{{own("ACTIVE"), stuck}}, "av-own", "ACTIVE"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			seq := &appVersionSequencer{Mock: platform.NewMock(), sequence: tt.reads}
			event, err := pollBuild(context.Background(), seq, "svc-1", 8, nil, testConfig())
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if event.ID != tt.wantID || event.Status.String() != tt.wantStat {
				t.Errorf("build = %s %s, want %s %s", event.ID, event.Status, tt.wantID, tt.wantStat)
			}
		})
	}
}

// askedProcess is process proc-1 at Zerops as one wait asks it: it ends at
// endsAt after the wait's start, and each read answers through answer (nil
// answers every read).
type askedProcess struct {
	*platform.Mock
	start  time.Time
	endsAt time.Duration
	answer func(ctx context.Context, read int) error
	reads  atomic.Int32
}

func (p *askedProcess) GetProcess(ctx context.Context, id string) (*platform.Process, error) {
	read := int(p.reads.Add(1))
	if p.answer != nil {
		if err := p.answer(ctx, read); err != nil {
			return nil, err
		}
	}
	if time.Since(p.start) < p.endsAt {
		return &platform.Process{ID: id, Status: platform.ProcessStatusRunning}, nil
	}
	return &platform.Process{ID: id, Status: platform.ProcessStatusFinished}, nil
}

// witness: internal/platform/watch/watch.go | 	return min(max(waited/lookShare, lookFirst), lookLast) → 	return max(waited, time.Hour)
// witness: internal/ops/progress.go | 			if wakes, err = w.pushes(session); err != nil { → 			if _, err = w.pushes(session); err != nil {
// witness: internal/ops/progress.go | 				watch.Journal(fmt.Sprintf("the project's pushes did not open, the wait goes on by its reads: %v", err)) → 				return last, err
func TestPollProcess_BWLook_HearsTheEndByItsOwnReads(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		endsAt  time.Duration
		pushAt  time.Duration // zero for a socket that stays silent
		refused bool          // Zerops refuses the push session
		within  time.Duration
	}{
		{"a silent socket holds nothing", 13500 * time.Millisecond, 0, false, time.Second},
		{"a refused push session holds nothing", 13500 * time.Millisecond, 0, true, time.Second},
		{"a push makes the next look sooner", 10 * time.Millisecond, 100 * time.Millisecond, false, 90 * time.Millisecond},
		{"a long wait looks after a fiftieth of its time", 5 * time.Minute, 0, false, 6 * time.Second},
		{"and after ten seconds at most", 9*time.Minute + 30*time.Second, 0, false, 10 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				pushes := make(chan struct{}, 1)
				mock := platform.NewMock().WithPushes(pushes)
				if tt.refused {
					mock.WithError("Pushes", platform.NewPlatformError(platform.ErrAPIError, "status 400", ""))
				}
				if tt.pushAt > 0 {
					time.AfterFunc(tt.pushAt, func() { pushes <- struct{}{} })
				}
				asked := &askedProcess{Mock: mock, start: time.Now(), endsAt: tt.endsAt}
				proc, err := PollProcess(t.Context(), asked, "proc-1", nil)
				if err != nil || proc.Status != platform.ProcessStatusFinished {
					t.Fatalf("process = %+v, %v; want it FINISHED", proc, err)
				}
				if late := time.Since(asked.start) - tt.endsAt; late > tt.within {
					t.Errorf("heard %s after its end in %d reads, want within %s", late, asked.reads.Load(), tt.within)
				}
			})
		})
	}
}

// witness: internal/ops/progress.go | platform.ClassOf(err) == platform.ClassUnreachable: → platform.ClassOf(err) == "":
// witness: internal/ops/progress.go | 		look, endLook := context.WithTimeout(ctx, lookBound) → 		look, endLook := context.WithCancel(ctx)
func TestPollProcess_BWAsk_AnUnansweredReadIsAskedAgainAndARefusalEnds(t *testing.T) {
	t.Parallel()
	hangs := func(ctx context.Context) error {
		<-ctx.Done()
		return platform.NewPlatformError(platform.ErrAPITimeout, "no answer", "")
	}
	tests := []struct {
		name      string
		answer    func(ctx context.Context, read int) error
		wantReads int
		wantErr   string
	}{
		{"three reads without an answer", func(_ context.Context, read int) error {
			if read <= 3 {
				return platform.NewPlatformError(platform.ErrNetworkError, "connection reset", "")
			}
			return nil
		}, 4, ""},
		{"a read that hangs has its own end", func(ctx context.Context, read int) error {
			if read == 1 {
				return hangs(ctx)
			}
			return nil
		}, 2, ""},
		{"no read ever answered", func(ctx context.Context, _ int) error { return hangs(ctx) }, 0, "Zerops has not answered since"},
		{"a refusal", func(context.Context, int) error {
			return platform.NewPlatformError(platform.ErrPermissionDenied, "not yours", "")
		}, 1, "not yours"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				asked := &askedProcess{Mock: platform.NewMock().WithPushes(make(chan struct{})), start: time.Now(), answer: tt.answer}
				proc, err := PollProcess(t.Context(), asked, "proc-1", nil)
				if tt.wantErr == "" {
					if err != nil || proc.Status != platform.ProcessStatusFinished {
						t.Fatalf("process = %+v, %v; want it FINISHED", proc, err)
					}
				} else if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				if reads := int(asked.reads.Load()); tt.wantReads > 0 && reads != tt.wantReads {
					t.Errorf("reads = %d, want %d", reads, tt.wantReads)
				}
			})
		})
	}
}

// BW-SETTLE — A wait for a service to settle that got no answer from Zerops at all ends as the wait's own error, which says since when; still settling is said only beside a service that was read.
// witness: internal/ops/progress.go | if svc != nil && errors.Is(err, errWaitUp) { → if errors.Is(err, errWaitUp) {
func TestAwaitServiceSettled_BWSettle_NoAnswerIsNotAServiceStillSettling(t *testing.T) {
	t.Parallel()
	settling := &platform.ServiceStack{ID: "svc-1", Name: "api", Status: platform.ReadServiceStatus("CREATING")}
	for name, unanswered := range map[string]bool{"no read answered": true, "still settling": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				client := platform.NewMock().WithPushes(make(chan struct{})).WithService(settling)
				if unanswered {
					client.WithError("GetService", platform.NewPlatformError(platform.ErrAPITimeout, "no answer", ""))
				}
				svc, err := AwaitServiceSettled(t.Context(), client, "svc-1", time.Minute)
				if unanswered && (svc != nil || errors.Is(err, ErrServiceSettling) || err == nil || !strings.Contains(err.Error(), "Zerops has not answered since")) {
					t.Errorf("service %+v, err %v; want no service and the wait's silence", svc, err)
				}
				if !unanswered && (svc == nil || !errors.Is(err, ErrServiceSettling)) {
					t.Errorf("service %+v, err %v; want it still settling", svc, err)
				}
			})
		})
	}
}

// pollBuild is pollBuildFollowing with no push to read, on svc-1, the one
// service these tests name.
func pollBuild(ctx context.Context, client platform.Client, _ string, buildFrom int, onProgress ProgressCallback, cfg waitConfig) (*platform.AppVersionEvent, error) {
	return pollBuildFollowing(ctx, client, &DeployResult{TargetServiceID: "svc-1", buildFrom: buildFrom}, onProgress, cfg)
}
