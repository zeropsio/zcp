package ops

import (
	"errors"
	"slices"

	"github.com/zeropsio/zcp/internal/platform"
)

// copyFate answers whether a copy whose files were saved still has them. The
// save is deleted only at copyStands and lets older saves make room only at
// copyGone. An outcome nobody wrote down stays copyUnknown and deletes nothing.
type copyFate int

const (
	copyUnknown copyFate = iota
	// copyStands: nothing was sent and the copy, read after the save, has the
	// files, or the answer is a refusal that comes before any change.
	copyStands
	// copyGone: the return is confirmed, or the container is no longer ours.
	copyGone
)

// poolRefusals are the orchestrator's refusals of a return that come before it
// touches the container. Any other one can follow a reset that emptied it. A
// held-by-other counts only once a renew says the lease is ours (returnHeld).
var poolRefusals = []string{"container-busy", "command-running", platform.SwarmReasonNoPrimarySnapshot}

// zeropsRefusals are the answers to a write that say Zerops did nothing: too
// many calls, and a connection that never opened (mapWriteError).
var zeropsRefusals = []string{platform.ErrAPIRateLimited, platform.ErrNetworkError}

func changedNothing(err error) bool {
	var se *platform.SwarmError
	if errors.As(err, &se) {
		return slices.Contains(poolRefusals, se.Reason)
	}
	var pe *platform.PlatformError
	return errors.As(err, &pe) && slices.Contains(zeropsRefusals, pe.Code)
}

func (s *savedCopy) is(fate copyFate) {
	if s != nil {
		s.fate = fate
	}
}

// sending is right before a call that can take the copy. It gives back what was
// known before, which a refusal that changed nothing puts back.
func (s *savedCopy) sending() copyFate {
	if s == nil {
		return copyUnknown
	}
	before := s.fate
	s.fate = copyUnknown
	return before
}

// told is what the orchestrator just answered about the copy's lease. Only a
// lease it confirms leaves the fate as it was: copyStands is one reading, and
// holds no longer than the next answer.
func (s *savedCopy) told(own leaseOwnership) {
	switch {
	case own.lost():
		s.is(copyGone)
	case own == leaseUnverified:
		s.is(copyUnknown)
	}
}

// keptUnknown is said beside a save whose copy may still have its files.
const keptUnknown = "zcp does not know whether the copy still has them."

// recovery says where the files are, "" while the copy has them.
func (s *savedCopy) recovery() string {
	switch {
	case s == nil || s.note == "" || s.fate == copyStands:
		return ""
	case s.fate == copyGone:
		return s.note
	default:
		return s.note + " " + keptUnknown
	}
}
