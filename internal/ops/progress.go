package ops

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

// ProgressCallback is called by PollProcess to report progress.
type ProgressCallback func(message string, progress, total float64)

// ProcessGetter is what a process wait needs of a platform client: the
// process, and the project's pushes to read it again on. Both platform.Client
// and platform.ProjectAdminClient satisfy it, so the one wait serves the
// bound project and launch-production's cross-project processes alike.
type ProcessGetter interface {
	GetProcess(ctx context.Context, processID string) (*platform.Process, error)
	Pushes(ctx context.Context) (<-chan struct{}, error)
}

// waitConfig is how long a wait holds before it gives up.
type waitConfig struct {
	timeout time.Duration
}

var processWait = waitConfig{timeout: 10 * time.Minute}

var buildWait = waitConfig{timeout: 15 * time.Minute}

// errWaitUp is a wait whose time ran out before its read was final.
var errWaitUp = errors.New("the wait is up")

// awaitPushes reads until read reports its answer final, reading again at
// each of the project's pushes — the session opened at the first read that is
// not final, whose connect wake covers that read — and once more when the
// wait is up (errWaitUp). It never reads on a timer: a read follows a change
// the platform pushed. waiting hears each answer that is not final, after
// every return the read allows, so a call's progress never trails its answer
// (the keep-alive owns the gap between them).
func awaitPushes[T any](
	ctx context.Context,
	open func(context.Context) (<-chan struct{}, error),
	cfg waitConfig,
	read func() (T, bool, error),
	waiting func(last T, elapsed time.Duration),
) (T, error) {
	start := time.Now()
	up := time.NewTimer(cfg.timeout)
	defer up.Stop()
	session, closeSession := context.WithCancel(ctx)
	defer closeSession()
	var wakes <-chan struct{}
	for {
		last, final, err := read()
		if err != nil || final {
			return last, err
		}
		if err := ctx.Err(); err != nil {
			return last, err
		}
		if wakes == nil {
			if wakes, err = open(session); err != nil {
				return last, fmt.Errorf("open the project's pushes: %w", err)
			}
		}
		if waiting != nil {
			waiting(last, time.Since(start))
		}
		select {
		case <-ctx.Done():
			return last, ctx.Err()
		case <-up.C:
			last, final, err = read()
			if err != nil || final {
				return last, err
			}
			return last, errWaitUp
		case <-wakes:
		}
	}
}

// waitProgress is a wait's elapsed share of its time, in percent.
func waitProgress(elapsed time.Duration, cfg waitConfig) float64 {
	return min(float64(elapsed)/float64(cfg.timeout)*100, 100)
}

// PollProcess waits for a process to end and answers it.
// onProgress may be nil (no notifications sent).
func PollProcess(
	ctx context.Context,
	client ProcessGetter,
	processID string,
	onProgress ProgressCallback,
) (*platform.Process, error) {
	return pollProcess(ctx, client, processID, onProgress, processWait)
}

// PollBuild follows the build a deploy started until it ends: the target's
// newest app version whose sequence is at least the deploy's buildFrom, read
// from the service's direct (non-search) list. A version older than the
// deploy — the previous ACTIVE one above all — is never its build, so a
// search that has not yet indexed the new version cannot pass the old one off
// as deployed (docs/spec-workflows.md §3.6).
// A wait that gives up — its time, or ctx ending — returns its error beside
// the build it was following (nil while none showed), so the caller can name it.
// onProgress may be nil (no notifications sent).
func PollBuild(
	ctx context.Context,
	client platform.Client,
	result *DeployResult,
	onProgress ProgressCallback,
) (*platform.AppVersionEvent, error) {
	return pollBuild(ctx, client, result.TargetServiceID, result.buildFrom, onProgress, buildWait)
}

func pollBuild(
	ctx context.Context,
	client platform.Client,
	serviceStackID string,
	buildFrom int,
	onProgress ProgressCallback,
	cfg waitConfig,
) (*platform.AppVersionEvent, error) {
	read := func() (*platform.AppVersionEvent, bool, error) {
		versions, err := client.ListServiceAppVersions(ctx, serviceStackID)
		if err != nil {
			return nil, false, fmt.Errorf("poll build for service %s: %w", serviceStackID, err)
		}
		build := deployBuild(versions, buildFrom)
		return build, build != nil && isBuildTerminal(build, true), nil
	}
	var waiting func(*platform.AppVersionEvent, time.Duration)
	if onProgress != nil {
		waiting = func(build *platform.AppVersionEvent, elapsed time.Duration) {
			status := "waiting"
			if build != nil {
				status = build.Status
			}
			onProgress(fmt.Sprintf("Build %s: %s", serviceStackID, status), waitProgress(elapsed, cfg), 100)
		}
	}
	build, err := awaitPushes(ctx, client.Pushes, cfg, read, waiting)
	if errors.Is(err, errWaitUp) {
		return build, platform.NewPlatformError(
			platform.ErrAPITimeout,
			fmt.Sprintf("Build for service %s timed out after %s", serviceStackID, cfg.timeout),
			"Check build status manually with zerops_events",
		)
	}
	return build, err
}

// deployBuild is the deploy's build among a service's versions: the newest
// whose sequence is at least buildFrom, nil while none is.
func deployBuild(versions []platform.AppVersionEvent, buildFrom int) *platform.AppVersionEvent {
	var latest *platform.AppVersionEvent
	for i := range versions {
		if versions[i].Sequence < buildFrom {
			continue
		}
		if latest == nil || versions[i].Sequence > latest.Sequence {
			latest = &versions[i]
		}
	}
	return latest
}

// readBuildFrom is the first sequence a build started now can have on
// serviceID. A deploy reads it before its push.
func readBuildFrom(ctx context.Context, client platform.Client, serviceID string) (int, error) {
	from, err := client.NextAppVersionSequence(ctx, serviceID)
	if err != nil {
		return 0, fmt.Errorf("read the app versions before the push: %w", err)
	}
	return from, nil
}

// isStartWithoutCodeEvent returns true if an AppVersionEvent was created by
// startWithoutCode (no real build). These events have Source="NONE" and no
// build pipeline info. They must be skipped during poll to avoid treating
// a pre-existing ACTIVE as a successful deploy result.
func isStartWithoutCodeEvent(ev *platform.AppVersionEvent) bool {
	return ev.Source == "NONE" && ev.Build == nil
}

// BuildFailed reports an observed pipeline failure or cancellation. The
// pipelineFailed timestamp is authoritative even when the status has not
// caught up. Reuse the failure-phase owner rather than another status list.
func BuildFailed(event *platform.AppVersionEvent) bool {
	if event.Build != nil && event.Build.PipelineFailed != nil {
		return true
	}
	if FailurePhaseFromStatus(event.Status) != "" {
		return true
	}
	switch event.Status {
	case platform.ProcessStatusFailed, platform.AppVersionStatusCanceled:
		return true
	}
	return false
}

// isBuildTerminal shares known lifecycle outcomes while preserving each
// observer's unknown-status policy: PollBuild stops, integration watch waits.
func isBuildTerminal(event *platform.AppVersionEvent, unknownIsTerminal bool) bool {
	return BuildFailed(event) || event.Status == "ACTIVE" ||
		(unknownIsTerminal && !isBuildInProgress(event.Status))
}

// isBuildInProgress returns true only for known in-progress build states.
// Unknown statuses are treated as terminal (fail-safe: stop polling immediately).
// Full lifecycle: UPLOADING → WAITING_TO_BUILD → BUILDING → PREPARING_RUNTIME → WAITING_TO_DEPLOY → DEPLOYING → ACTIVE
func isBuildInProgress(status string) bool {
	switch status {
	case "UPLOADING", "WAITING_TO_BUILD", "BUILDING", "PREPARING_RUNTIME", "WAITING_TO_DEPLOY", "DEPLOYING":
		return true
	default:
		return false
	}
}
func pollProcess(
	ctx context.Context,
	client ProcessGetter,
	processID string,
	onProgress ProgressCallback,
	cfg waitConfig,
) (*platform.Process, error) {
	read := func() (*platform.Process, bool, error) {
		proc, err := client.GetProcess(ctx, processID)
		if err != nil {
			return nil, false, fmt.Errorf("poll process %s: %w", processID, err)
		}
		return proc, !IsProcessLive(proc.Status), nil
	}
	var waiting func(*platform.Process, time.Duration)
	if onProgress != nil {
		waiting = func(proc *platform.Process, elapsed time.Duration) {
			message := "Process " + processID + ": " + proc.Status
			if v := proc.AppVersion; v != nil {
				message += ", app version " + v.ID + " " + v.Status
			}
			message += ProcessElapsedSuffix(proc, time.Now())
			onProgress(message, waitProgress(elapsed, cfg), 100)
		}
	}
	proc, err := awaitPushes(ctx, client.Pushes, cfg, read, waiting)
	switch {
	case errors.Is(err, errWaitUp):
		return nil, platform.NewPlatformError(
			platform.ErrAPITimeout,
			fmt.Sprintf("Process %s timed out after %s", processID, cfg.timeout),
			"Check process status manually with zerops_process",
		)
	case err != nil:
		return nil, err
	}
	return proc, nil
}

// ProcessElapsedSuffix reports whole seconds since the process started. A
// pending process has no start time, so its progress has no elapsed part.
func ProcessElapsedSuffix(proc *platform.Process, now time.Time) string {
	if proc.Started == nil {
		return ""
	}
	started, err := time.Parse(time.RFC3339, *proc.Started)
	if err != nil {
		return ""
	}
	return fmt.Sprintf(", %d s", max(0, now.Sub(started)/time.Second))
}
