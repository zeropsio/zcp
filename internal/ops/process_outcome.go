package ops

import (
	"fmt"

	"github.com/zeropsio/zcp/internal/platform"
)

// ProcessOutcome is how a Zerops process stands, read from its status. It is
// the one reading of a process status: a caller branches on it, never on the
// status string, so a failed, canceled or unknown process never passes as
// done (docs/spec-mate.md §1, Zerops is an unreliable dependency).
type ProcessOutcome string

const (
	// ProcessRunning is a process still in flight: pending, running,
	// rolling back or being canceled.
	ProcessRunning ProcessOutcome = "running"
	// ProcessFinished is the one end that did what was asked.
	ProcessFinished ProcessOutcome = "finished"
	// ProcessFailed is a process Zerops ended as failed.
	ProcessFailed ProcessOutcome = "failed"
	// ProcessCanceled is a process canceled before it ended.
	ProcessCanceled ProcessOutcome = "canceled"
	// ProcessUnknown is a status zcp does not know. It has not ended:
	// nothing reads it as done or as over.
	ProcessUnknown ProcessOutcome = "unknown"
)

// ProcessOutcomeOf reads a process status, normalised by the platform
// adapter, as its outcome.
func ProcessOutcomeOf(status string) ProcessOutcome {
	switch status {
	case platform.ProcessStatusPending, platform.ProcessStatusRunning,
		platform.ProcessStatusRollbacking, platform.ProcessStatusCanceling:
		return ProcessRunning
	case platform.ProcessStatusFinished:
		return ProcessFinished
	case platform.ProcessStatusFailed:
		return ProcessFailed
	case platform.ProcessStatusCanceled:
		return ProcessCanceled
	default:
		return ProcessUnknown
	}
}

// Ended reports whether the process will change no more: finished, failed or
// canceled.
func (o ProcessOutcome) Ended() bool {
	return o == ProcessFinished || o == ProcessFailed || o == ProcessCanceled
}

// ProcessEndError is nil for a process that finished, and otherwise says how
// it stands, with the reason Zerops gave when it gave one.
func ProcessEndError(status string, failReason *string) error {
	outcome := ProcessOutcomeOf(status)
	said := "it " + string(outcome)
	switch outcome {
	case ProcessFinished:
		return nil
	case ProcessRunning:
		said = "it has not ended"
	case ProcessUnknown:
		said = fmt.Sprintf("Zerops answered status %q, which zcp does not know", status)
	case ProcessFailed, ProcessCanceled:
	}
	if failReason != nil && *failReason != "" {
		said += ": " + *failReason
	}
	return fmt.Errorf("%s", said)
}
