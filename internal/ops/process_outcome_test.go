// Tests for: ops/process_outcome.go — one reading of a Zerops process status.
package ops

import (
	"testing"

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
