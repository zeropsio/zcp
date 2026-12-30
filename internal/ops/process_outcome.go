package ops

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

// ProcessOutcome is how a Zerops process stands, read from its status. It is
// the one reading of a process status: a caller branches on it, never on the
// status string, so a failed, canceled or unknown process never passes as
// done (docs/spec-mate.md §3.6).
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

// ErrZeropsFailed is a process Zerops itself failed: its own error, not the
// code's or the configuration's, so the same step may be done again.
var ErrZeropsFailed = errors.New("Zerops itself failed it, not the code") //nolint:staticcheck // Zerops is a name.

// zeropsOwnErrors are the error codes of a process that say Zerops' own side
// failed: its internal error, named or as an HTTP server status.
var zeropsOwnErrors = regexp.MustCompile(`^(internalServerError|5\d\d)$`)

// ZeropsFailed reports whether Zerops itself failed the process. It is the one
// reading of that: every other failed process is the person's to fix.
func ZeropsFailed(p platform.Process) bool {
	return ProcessOutcomeOf(p.Status) == ProcessFailed && zeropsOwnErrors.MatchString(p.ErrorCode) && Unready(p) == 0
}

// Unready is how long a readiness check had, where the process built a version
// that did not pass it; 0 for any other process. Zerops ends a check that hangs,
// or has 12 minutes or more, with its own internal error, so the code alone does
// not tell.
func Unready(p platform.Process) time.Duration {
	if ProcessOutcomeOf(p.Status) != ProcessFailed || p.AppVersion == nil || p.ErrorCode != platform.ProcessErrorReadiness && !zeropsOwnErrors.MatchString(p.ErrorCode) {
		return 0
	}
	return p.AppVersion.ReadinessRanOut
}

// UnreadyCause says that a version did not pass its readiness check within the
// time it had.
func UnreadyCause(within time.Duration) string {
	said := within.String()
	if strings.HasSuffix(said, "m0s") {
		said = strings.TrimSuffix(said, "0s")
	}
	if strings.HasSuffix(said, "h0m") {
		said = strings.TrimSuffix(said, "0m")
	}
	return "The new version was built, but its readiness check did not pass within " + said + "."
}

// unreadyReason is what Zerops said of the check and which version runs. Where
// Zerops gave no reason, a try of the check that passes after Zerops gave up
// still puts the new version live, with the earlier one named as active.
func unreadyReason(p platform.Process) string {
	if p.ErrorCode == platform.ProcessErrorReadiness && p.FailReason != nil {
		return "Any earlier version keeps running. The check's last answer: " + strings.TrimPrefix(*p.FailReason, platform.ProcessErrorReadiness+": ")
	}
	return "Zerops gave no reason (process " + p.ID + "): it ends so a check that hangs or is given 12 minutes or more. One that passes late still puts the new version live, so look at which version answers."
}

// ZeropsFailedVersion is the newest process that drove version when Zerops
// itself failed it, "" otherwise.
func ZeropsFailedVersion(processes []platform.Process, version string) string {
	if newest := newestOfVersion(processes, version); newest != nil && ZeropsFailed(*newest) {
		return newest.ID
	}
	return ""
}

// UnreadyVersion is the newest process that drove version when the version did
// not pass its readiness check, nil otherwise.
func UnreadyVersion(processes []platform.Process, version string) *platform.Process {
	if newest := newestOfVersion(processes, version); newest != nil && Unready(*newest) > 0 {
		return newest
	}
	return nil
}

func newestOfVersion(processes []platform.Process, version string) *platform.Process {
	var newest *platform.Process
	var at time.Time
	for i, p := range processes {
		if version == "" || p.AppVersion == nil || p.AppVersion.ID != version {
			continue
		}
		created, _ := parseTimestamp(p.Created)
		if newest == nil || created.After(at) {
			newest, at = &processes[i], created
		}
	}
	return newest
}
