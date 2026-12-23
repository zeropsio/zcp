package ops

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

// waitTotalBudget bounds a single zerops_process action="wait" call. Matches the
// build wait's horizon (buildWait) — long enough for a real build to
// finish, short enough that a wedged op returns a soft "still running" the agent
// can re-call rather than hanging the session. Progress notifications keep the
// MCP connection alive across it (same as the deploy/import long-polls).
const waitTotalBudget = 15 * time.Minute

// Local aliases of platform process/build status values — kept so call
// sites stay readable without sprinkling the platform. prefix everywhere.
const (
	statusBuilding    = platform.BuildStatusBuilding
	statusBuildFailed = platform.BuildStatusBuildFailed
	statusCanceled    = platform.ProcessStatusCanceled
)

// ProcessStatusResult contains the status of a process.
type ProcessStatusResult struct {
	ProcessID  string  `json:"processId"`
	Action     string  `json:"actionName"`
	Status     string  `json:"status"`
	Created    string  `json:"created"`
	Started    *string `json:"started,omitempty"`
	Finished   *string `json:"finished,omitempty"`
	FailReason *string `json:"failReason,omitempty"`
}

// ProcessCancelResult contains the result of a process cancellation.
type ProcessCancelResult struct {
	ProcessID    string `json:"processId"`
	Status       string `json:"status"`
	AppVersionID string `json:"appVersionId,omitempty"`
	Phase        string `json:"phase,omitempty"`
	Message      string `json:"message"`
}

// GetProcessStatus retrieves the current status of an async process.
func GetProcessStatus(ctx context.Context, client platform.Client, processID string) (*ProcessStatusResult, error) {
	if processID == "" {
		return nil, platform.NewPlatformError(platform.ErrInvalidParameter,
			"Process ID is required", "Provide a valid process ID")
	}

	p, err := client.GetProcess(ctx, processID)
	if err != nil {
		var pe *platform.PlatformError
		if errors.As(err, &pe) {
			return nil, pe
		}
		return nil, platform.NewPlatformError(platform.ErrProcessNotFound,
			fmt.Sprintf("Process '%s' not found", processID), "Check the process ID")
	}

	return &ProcessStatusResult{
		ProcessID:  p.ID,
		Action:     p.ActionName,
		Status:     p.Status,
		Created:    p.Created,
		Started:    p.Started,
		Finished:   p.Finished,
		FailReason: p.FailReason,
	}, nil
}

// CancelProcess cancels a running or pending process.
// Returns PROCESS_ALREADY_TERMINAL if the process is in a terminal state.
func CancelProcess(ctx context.Context, client platform.Client, processID string) (*ProcessCancelResult, error) {
	if processID == "" {
		return nil, platform.NewPlatformError(platform.ErrInvalidParameter,
			"Process ID is required", "Provide a valid process ID")
	}

	p, err := client.GetProcess(ctx, processID)
	if err != nil {
		var pe *platform.PlatformError
		if errors.As(err, &pe) {
			return nil, pe
		}
		return nil, platform.NewPlatformError(platform.ErrProcessNotFound,
			fmt.Sprintf("Process '%s' not found", processID), "Check the process ID")
	}

	if !isProcessCancelable(p.Status) {
		return nil, platform.NewPlatformError(platform.ErrProcessAlreadyTerminal,
			fmt.Sprintf("Process '%s' is already %s", processID, p.Status),
			"Only PENDING or RUNNING processes can be canceled")
	}

	if p.Status == platform.ProcessStatusRunning && p.ActionName == actionStackBuild && p.AppVersion != nil && p.AppVersion.ID != "" {
		return cancelRunningBuild(ctx, client, p)
	}

	_, err = client.CancelProcess(ctx, processID)
	if err != nil {
		var pe *platform.PlatformError
		if errors.As(err, &pe) {
			return nil, pe
		}
		return nil, fmt.Errorf("cancel process %s: %w", processID, err)
	}

	return &ProcessCancelResult{
		ProcessID: processID,
		Status:    statusCanceled,
		Message:   fmt.Sprintf("Process %s canceled", processID),
	}, nil
}

func cancelRunningBuild(ctx context.Context, client platform.Client, p *platform.Process) (*ProcessCancelResult, error) {
	version := p.AppVersion
	wait := fmt.Sprintf(`zerops_process action="wait" processId=%q`, p.ID)
	if !isBuildPhaseCancelable(version.Status) {
		return nil, platform.NewPlatformError(platform.ErrProcessNotCancelable,
			fmt.Sprintf("Process %s cannot be canceled while app version %s is in phase %q", p.ID, version.ID, version.Status),
			"Zerops offers build cancellation only while the version is uploading, waiting to build or building. Use "+wait+" to wait for the process to end.")
	}

	if err := client.CancelAppVersionBuild(ctx, version.ID); err != nil {
		return nil, fmt.Errorf("cancel build for app version %s: %w", version.ID, err)
	}
	// Only what is known: Zerops accepted the request, and the process as read
	// right after it. A running build has been seen to go on to FINISHED after
	// an accepted cancel, so this never says it stops.
	status, phase := p.Status, version.Status
	if current, err := client.GetProcess(ctx, p.ID); err == nil {
		status = current.Status
		if current.AppVersion != nil {
			phase = current.AppVersion.Status
		}
	}
	return &ProcessCancelResult{
		ProcessID:    p.ID,
		Status:       status,
		AppVersionID: version.ID,
		Phase:        phase,
		Message:      fmt.Sprintf("Zerops accepted the build cancel request; read right after it, the process is %s and app version %s is %s. Use %s to see how the process ends.", status, version.ID, phase, wait),
	}, nil
}

// isBuildPhaseCancelable matches the Zerops console's isBuildInProgress in
// frontend-legacy at c88b8fefb, libs/zui/src/process-item/process-item.component.ts.
func isBuildPhaseCancelable(phase string) bool {
	switch phase {
	case platform.AppVersionStatusUploading, platform.BuildStatusWaitingToBuild, platform.BuildStatusBuilding:
		return true
	default:
		return false
	}
}

// isProcessCancelable reports whether a process can still be canceled: only
// PENDING or RUNNING. This is DELIBERATELY NARROWER than ops.IsProcessLive (which
// also counts ROLLBACKING/CANCELING as in-flight): you cannot cancel a process
// that is already rolling back or canceling. Cancel-eligibility ONLY — the poll
// loop uses IsProcessLive so it waits through a rollback/cancel to the true
// terminal state, never returning a non-terminal ROLLBACKING/CANCELING as "done".
func isProcessCancelable(status string) bool {
	switch status {
	case platform.ProcessStatusPending, platform.ProcessStatusRunning:
		return true
	default:
		return false
	}
}

// WaitResult is the outcome of zerops_process action="wait": the final (or
// last-observed) status of each process waited on, plus whether the wait SETTLED
// (every target reached terminal / the service drained) or TIMED OUT still
// in-flight. A timeout is NOT an error — the agent re-calls wait or checks
// status. A FAILED process IS reported with settled=true, and the message flags
// it, so "done waiting" can never be misread as "succeeded".
type WaitResult struct {
	Processes []ProcessStatusResult `json:"processes"`
	Settled   bool                  `json:"settled"`
	TimedOut  bool                  `json:"timedOut,omitempty"`
	// Pending names, on a TimedOut wait, every process not seen to end: the
	// one the wait was on and those it never reached.
	Pending []string `json:"pending,omitempty"`
	Message string   `json:"message"`
}

// WaitProcesses blocks until each given process reaches a terminal state
// (reusing PollProcess), then returns their final statuses. The wait set is
// FIXED at call time — duplicate/empty IDs are dropped, and an op that starts
// later is NOT picked up (deterministic; immune to unrelated churn like an
// autoscale or a crash-restart loop). A poll/total-budget timeout returns a soft
// TimedOut result (not an error), so a slow build never surfaces as a failure.
// onProgress may be nil.
func WaitProcesses(ctx context.Context, client ProcessGetter, processIDs []string, onProgress ProgressCallback) (*WaitResult, error) {
	ids := dedupeNonEmpty(processIDs)
	if len(ids) == 0 {
		return nil, platform.NewPlatformError(platform.ErrInvalidParameter,
			"No process to wait on", "Provide processId, processIds, or service")
	}
	ctx, cancel := context.WithTimeout(ctx, waitTotalBudget)
	defer cancel()

	results, pending, err := waitForProcessSet(ctx, client, ids, onProgress)
	if err != nil {
		return nil, err
	}
	if len(pending) > 0 {
		return timedOutWait(results, pending,
			fmt.Sprintf("Process %s still running after the wait budget — not a failure; re-call wait, or check zerops_process action=\"status\".", strings.Join(pending, ", "))), nil
	}
	return &WaitResult{
		Processes: results,
		Settled:   true,
		Message:   settledMessage(results, fmt.Sprintf("%d process(es) reached a terminal state.", len(results))),
	}, nil
}

// WaitServiceSettled resolves the service's CURRENTLY-live process set once and
// waits exactly that set to terminal. Because the DIRECT read surfaces every
// concurrent op at-creation (build + the subdomain-enable queued behind it +
// create), the resolved set is complete — there is nothing to "catch later", and
// not re-polling for new ops keeps the wait deterministic and immune to unrelated
// churn (an autoscale, a crash-restart loop) that would otherwise never settle.
// `service=<host>` is hostname-grain sugar over WaitProcesses: it resolves the
// fixed set for the agent (freshly, server-side) instead of the agent threading
// process IDs. A poll/total-budget timeout returns a soft TimedOut result.
// onProgress may be nil.
func WaitServiceSettled(ctx context.Context, client platform.Client, projectID, hostname string, onProgress ProgressCallback) (*WaitResult, error) {
	if hostname == "" {
		return nil, platform.NewPlatformError(platform.ErrInvalidParameter,
			"Service hostname required", "Provide service=<hostname>")
	}
	ctx, cancel := context.WithTimeout(ctx, waitTotalBudget)
	defer cancel()

	services, err := client.ListServicesDirect(ctx, projectID)
	if err != nil {
		// A slow/timed-out read is "still in flight, re-call", not a failure —
		// same soft contract the poll path honors (a hard error here would break
		// the wait primitive's no-error promise on a transient API hiccup).
		if isWaitTimeout(err) {
			return timedOutWait(nil, nil, fmt.Sprintf("Service %q — read timed out before resolving its work; re-call wait, or re-run zerops_discover.", hostname)), nil
		}
		return nil, fmt.Errorf("wait service %s: list services: %w", hostname, err)
	}
	var targetID string
	for i := range services {
		if services[i].Name == hostname {
			targetID = services[i].ID
			break
		}
	}
	if targetID == "" {
		// Zerops keeps the processes of a deleted service, so a delete call that
		// was cut off is answered from them.
		ended, err := newestProcessOf(ctx, client, projectID, func(ref platform.ServiceStackRef) bool { return ref.Name == hostname })
		if err != nil {
			return nil, fmt.Errorf("wait service %s: it is not in this project; read its last process: %w", hostname, err)
		}
		if ended == nil {
			return nil, platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("No service %q in this project", hostname),
				"Check the hostname with zerops_discover")
		}
		if !IsProcessLive(ended.Status) {
			return settledService(fmt.Sprintf("Service %q is not in this project.", hostname), ended), nil
		}
		return waitServiceProcesses(ctx, client, hostname, []string{ended.ID}, onProgress)
	}

	activity, err := ProjectActivity(ctx, client, projectID, map[string]string{targetID: hostname})
	if err != nil {
		if isWaitTimeout(err) {
			return timedOutWait(nil, nil, fmt.Sprintf("Service %q — activity read timed out; re-call wait, or re-run zerops_discover.", hostname)), nil
		}
		return nil, fmt.Errorf("wait service %s: %w", hostname, err)
	}
	live := activity[hostname]
	if len(live) == 0 {
		// The process of a call that was cut off may have ended before this read,
		// so the answer names the service's newest process.
		ended, err := newestProcessOf(ctx, client, projectID, func(ref platform.ServiceStackRef) bool { return ref.ID == targetID })
		base := fmt.Sprintf("Service %q settled — no live process.", hostname)
		if err != nil {
			base += fmt.Sprintf(" Its last process was not read: %v.", err)
		}
		return settledService(base, ended), nil
	}

	ids := make([]string, 0, len(live))
	for _, op := range live {
		ids = append(ids, op.ProcessID)
	}
	return waitServiceProcesses(ctx, client, hostname, ids, onProgress)
}

// waitServiceProcesses waits the service's resolved process set to its end.
func waitServiceProcesses(ctx context.Context, client ProcessGetter, hostname string, ids []string, onProgress ProgressCallback) (*WaitResult, error) {
	results, pending, err := waitForProcessSet(ctx, client, ids, onProgress)
	if err != nil {
		return nil, fmt.Errorf("wait service %s: %w", hostname, err)
	}
	if len(pending) > 0 {
		return timedOutWait(results, pending,
			fmt.Sprintf("Service %q still has work in flight (processId=%s) after the wait budget — re-call wait, or re-run zerops_discover.", hostname, strings.Join(pending, ", "))), nil
	}
	return &WaitResult{
		Processes: results,
		Settled:   true,
		Message:   settledMessage(results, fmt.Sprintf("Service %q settled — waited %d in-flight op(s).", hostname, len(results))),
	}, nil
}

// waitForProcessSet follows every id of the FIXED set to its end at once
// (FollowEach). Returns the final statuses of those that ended and the ids
// still in flight when the wait's time was up (soft — the caller turns it into
// a TimedOut result), both in the order of ids. A read Zerops refused ends the
// whole wait. ids must already be deduped/non-empty.
func waitForProcessSet(ctx context.Context, client ProcessGetter, ids []string, onProgress ProgressCallback) (results []ProcessStatusResult, pending []string, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ended := make([]*platform.Process, len(ids))
	FollowEach(ctx, client, ids, onProgress, func(i int, proc *platform.Process, perr error) string {
		switch {
		case err != nil:
		case perr == nil:
			ended[i] = proc
			return proc.ActionName + " " + proc.Status
		case !isWaitTimeout(perr):
			err = fmt.Errorf("wait process %s: %w", ids[i], perr)
			cancel()
		}
		return ""
	})
	if err != nil {
		return nil, nil, err
	}
	for i, proc := range ended {
		if proc == nil {
			pending = append(pending, ids[i])
			continue
		}
		results = append(results, toStatusResult(proc))
	}
	return results, pending, nil
}

// newestProcessOf returns the project's newest process on a service that `of`
// matches, or nil when there is none.
func newestProcessOf(ctx context.Context, client platform.Client, projectID string, of func(platform.ServiceStackRef) bool) (*platform.Process, error) {
	procs, err := client.GetProjectProcessesDirect(ctx, projectID)
	if err != nil {
		return nil, err
	}
	var newest *platform.Process
	for i := range procs {
		if slices.ContainsFunc(procs[i].ServiceStacks, of) && (newest == nil || procs[i].Created > newest.Created) {
			newest = &procs[i]
		}
	}
	return newest, nil
}

// settledService answers for a service with no live process. It names the last
// process (nil for none) and warns when that process did not finish.
func settledService(base string, last *platform.Process) *WaitResult {
	if last == nil {
		return &WaitResult{Settled: true, Message: base}
	}
	results := []ProcessStatusResult{toStatusResult(last)}
	base += fmt.Sprintf(" Its last process: %s%s (processId=%s).", last.ActionName, processEndedAt(last), last.ID)
	return &WaitResult{Processes: results, Settled: true, Message: settledMessage(results, base)}
}

// toStatusResult projects a polled Process onto the agent-facing status shape.
func toStatusResult(p *platform.Process) ProcessStatusResult {
	return ProcessStatusResult{
		ProcessID:  p.ID,
		Action:     p.ActionName,
		Status:     p.Status,
		Created:    p.Created,
		Started:    p.Started,
		Finished:   p.Finished,
		FailReason: p.FailReason,
	}
}

// dedupeNonEmpty returns the input IDs with blanks and duplicates removed,
// preserving first-seen order.
func dedupeNonEmpty(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// isWaitTimeout reports whether an error means "still in flight, not a failure":
// the PollProcess API_TIMEOUT or the total-budget context deadline.
func isWaitTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var pe *platform.PlatformError
	return errors.As(err, &pe) && pe.Code == platform.ErrAPITimeout
}

func timedOutWait(results []ProcessStatusResult, pending []string, msg string) *WaitResult {
	return &WaitResult{Processes: results, Settled: false, TimedOut: true, Pending: pending, Message: msg}
}

// settledMessage flags any process that did not finish so the agent never
// reads "done waiting" as "succeeded".
func settledMessage(results []ProcessStatusResult, base string) string {
	var failed []string
	for _, r := range results {
		if ProcessOutcomeOf(r.Status) != ProcessFinished {
			failed = append(failed, r.ProcessID+" "+r.Status)
		}
	}
	if len(failed) > 0 {
		return base + fmt.Sprintf(" WARNING: %d operation(s) did not finish (%s) — check zerops_logs / zerops_events before proceeding.", len(failed), strings.Join(failed, ", "))
	}
	return base
}
