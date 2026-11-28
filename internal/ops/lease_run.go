package ops

import "github.com/zeropsio/zcp/internal/topology"

// VersionRunRecord binds a request to its run for replay, including after it ends.
type VersionRunRecord struct {
	Run     topology.VersionRun `json:"run"`
	Request string              `json:"request"`
}

type VersionRunEvent uint8

const (
	// The run verb owns admission, placement, checkout and install.
	VersionRunAdmitted VersionRunEvent = iota + 1
	VersionRunPlaced
	VersionRunCheckedOut
	VersionRunInstalled
	// The dev servers' start result owns the move to running. A failed step
	// of the run can end it at any start phase.
	VersionRunServersStarted
	VersionRunStartFailed
	// The stop operation owns this event, including a stop during replacement.
	// It is emitted after the places have been released.
	VersionRunStopFinished
)

// AdvanceVersionRun applies one lifecycle event. Stale events leave the
// record untouched, including a start result that arrives after a stop.
func AdvanceVersionRun(run topology.VersionRun, event VersionRunEvent, reason string) (topology.VersionRun, bool) {
	state, phase := run.State, run.Phase
	starting := state == topology.VersionRunStarting
	var allowed bool
	switch event {
	case VersionRunAdmitted:
		allowed = state == ""
		state, phase = topology.VersionRunStarting, topology.VersionRunPlace
	case VersionRunPlaced:
		allowed = starting && phase == topology.VersionRunPlace
		phase = topology.VersionRunCheckout
	case VersionRunCheckedOut:
		allowed = starting && phase == topology.VersionRunCheckout
		phase = topology.VersionRunInstall
	case VersionRunInstalled:
		allowed = starting && phase == topology.VersionRunInstall
		phase = topology.VersionRunStart
	case VersionRunServersStarted:
		allowed = starting && phase == topology.VersionRunStart
		state = topology.VersionRunRunning
	case VersionRunStartFailed:
		allowed = starting
		state = topology.VersionRunFailed
	case VersionRunStopFinished:
		allowed = versionRunActive(run)
		state = topology.VersionRunStopped
	}
	if !allowed {
		return run, false
	}
	run.State, run.Phase = state, phase
	if state == topology.VersionRunFailed {
		run.Reason = reason
	}
	return run, true
}

func versionRunActive(run topology.VersionRun) bool {
	return run.State == topology.VersionRunStarting || run.State == topology.VersionRunRunning
}
