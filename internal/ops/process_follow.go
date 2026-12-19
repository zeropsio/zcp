package ops

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/zeropsio/zcp/internal/platform"
)

// StillRunningError is a follow of Zerops processes that stopped before they
// ended: on its own bound, a 5xx or the caller's ctx ending (pollMayStillRun).
// The processes run on at Zerops whatever zcp does, so it is no failure of
// theirs: it names each by its id and the cause the follow stopped on, and
// nothing is sent again.
type StillRunningError struct {
	ProcessIDs []string
	Cause      error
}

func (e *StillRunningError) Error() string {
	noun, them := "process", "it"
	if len(e.ProcessIDs) > 1 {
		noun, them = "processes", "them"
	}
	note := platform.ClassOf(e.Cause).Note()
	if errors.Is(e.Cause, context.DeadlineExceeded) {
		note = " (its wait ran out)"
	}
	return fmt.Sprintf("%s %s may still be running: zcp stopped following %s%s: %v. That is no failure; the outcome is in zerops_process action=status.",
		noun, strings.Join(e.ProcessIDs, ", "), them, note, e.Cause)
}

func (e *StillRunningError) Unwrap() error { return e.Cause }

// FollowProcess waits for process id to end and answers it, whatever its end.
// A follow that stops while the process may still run answers
// *StillRunningError naming it; any other error is the follow's failure.
// onProgress may be nil.
func FollowProcess(ctx context.Context, client ProcessGetter, id string, onProgress ProgressCallback) (*platform.Process, error) {
	proc, err := PollProcess(ctx, client, id, onProgress)
	if err != nil && pollMayStillRun(err) {
		return nil, &StillRunningError{ProcessIDs: []string{id}, Cause: err}
	}
	return proc, err
}
