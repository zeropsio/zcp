// Tests for: ops/process_outcome.go — one reading of a Zerops process status.
package ops

import (
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/ops/process_outcome.go | return ProcessCanceled → return ProcessFinished
// witness: internal/ops/process_outcome.go | return ProcessUnknown → return ProcessFailed
// witness: internal/ops/process_outcome.go | return o == ProcessFinished || o == ProcessFailed || o == ProcessCanceled → return o != ProcessRunning
func TestProcessOutcome_BWOutcome_EveryStatusReadsAsOneOutcome(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status string
		want   ProcessOutcome
		ended  bool
	}{
		{"PENDING", ProcessRunning, false},
		{"RUNNING", ProcessRunning, false},
		{"ROLLBACKING", ProcessRunning, false},
		{"CANCELING", ProcessRunning, false},
		{"FINISHED", ProcessFinished, true},
		{"FAILED", ProcessFailed, true},
		{"CANCELED", ProcessCanceled, true},
		{"CANCELLED", ProcessUnknown, false},
		{"DONE", ProcessUnknown, false},
		{"", ProcessUnknown, false},
	} {
		got := ProcessOutcomeOf(tc.status)
		if got != tc.want || got.Ended() != tc.ended || IsProcessLive(tc.status) == tc.ended {
			t.Errorf("status %q reads %s (ended %t, live %t), want %s (ended %t)", tc.status, got, got.Ended(), IsProcessLive(tc.status), tc.want, tc.ended)
		}
	}
	reason := "disk full"
	if err := ProcessEndError(platform.ProcessStatusFinished, nil); err != nil {
		t.Errorf("a finished process is an error: %v", err)
	}
	for _, status := range []string{platform.ProcessStatusFailed, platform.ProcessStatusCanceled, platform.ProcessStatusRunning, "NEW"} {
		if err := ProcessEndError(status, &reason); err == nil {
			t.Errorf("a %q process is no error", status)
		}
	}
}

// witness: internal/ops/process_outcome.go | zeropsOwnErrors.MatchString(p.ErrorCode) && Unready(p) == 0 → zeropsOwnErrors.MatchString(p.ErrorCode)
func TestUnready_ZFUnready_ACheckThatRanOutIsNotZeropsFailure(t *testing.T) {
	t.Parallel()
	for code, want := range map[string]time.Duration{"500": 12 * time.Minute, "containerAction": 12 * time.Minute, "commandExec": 0} {
		p := platform.Process{ID: "p", Status: "FAILED", ErrorCode: code, AppVersion: &platform.ProcessAppVersion{ID: "v", ReadinessRanOut: 12 * time.Minute}}
		if got := Unready(p); got != want || ZeropsFailed(p) || (UnreadyVersion([]platform.Process{p}, "v") != nil) != (want > 0) {
			t.Errorf("%s: unready after %s, Zerops' own %t; want %s and never Zerops' own", code, got, ZeropsFailed(p), want)
		}
	}
}

// witness: internal/ops/process_outcome.go | ^(internalServerError|5\d\d)$ → ^(internalServerError)$
// witness: internal/ops/process_outcome.go | ProcessOutcomeOf(p.Status) == ProcessFailed && zerops → zerops
// witness: internal/ops/process_outcome.go | created.After(at) → at.After(created)
func TestZeropsFailed_ZFOwn_OnlyZeropsOwnErrorIsNotThePersons(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status, code string
		want         bool
	}{
		{"FAILED", "500", true},
		{"FAILED", "503", true},
		{"FAILED", "internalServerError", true},
		{"FAILED", "commandExec", false},
		{"FAILED", "containerAction", false},
		{"FAILED", "zeropsYamlSetupNotFound", false},
		{"FAILED", "5000", false},
		{"FAILED", "400", false},
		{"FAILED", "", false},
		{"CANCELED", "500", false},
		{"RUNNING", "500", false},
	} {
		p := platform.Process{ID: "p", Status: tc.status, ErrorCode: tc.code, AppVersion: &platform.ProcessAppVersion{ID: "v"}}
		if got := ZeropsFailed(p); got != tc.want {
			t.Errorf("%s %q is Zerops' own: %t, want %t", tc.status, tc.code, got, tc.want)
		}
		if got := ZeropsFailedVersion([]platform.Process{p}, "v") == "p"; got != tc.want {
			t.Errorf("%s %q names the version's process: %t, want %t", tc.status, tc.code, got, tc.want)
		}
	}
	if got := ZeropsFailedVersion([]platform.Process{{ID: "p", Status: "FAILED", ErrorCode: "500", AppVersion: &platform.ProcessAppVersion{ID: "other"}}}, "v"); got != "" {
		t.Errorf("another version's process %q is taken for v's", got)
	}
	again := []platform.Process{
		{ID: "first", Status: "FAILED", ErrorCode: "500", Created: "2026-12-26T17:00:00Z", AppVersion: &platform.ProcessAppVersion{ID: "v"}},
		{ID: "second", Status: "FAILED", ErrorCode: "commandExec", Created: "2026-12-26T17:05:00Z", AppVersion: &platform.ProcessAppVersion{ID: "v"}},
	}
	if got := ZeropsFailedVersion(again, "v"); got != "" {
		t.Errorf("the code failed v after process %q, which still speaks for it", got)
	}
}
