package ops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/platform/watch"
	"github.com/zeropsio/zcp/internal/topology"
)

// ProgressCallback is called by PollProcess to report progress.
type ProgressCallback func(message string, progress, total float64)

// ProcessGetter is what a process wait needs of a platform client: the
// process, and the project's pushes. Both platform.Client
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

// lookBound bounds one read, so an unanswered read cannot hold the whole wait.
const lookBound = platform.DefaultAPITimeout

// wait reads one thing at Zerops until it has ended: at once, then after each
// pause of watch.LookPause. A direct read is right within a second of the end,
// but Zerops' pushes and searches can be minutes late. A push therefore only
// makes the next read sooner, and a missing push delays nothing.
//
// If Zerops does not answer a read (platform.ClassUnreachable), the wait reads
// again. Any other error ends the wait.
type wait[T any] struct {
	timeout time.Duration
	// pushes makes the next read sooner at each push. It may be nil.
	pushes func(context.Context) (<-chan struct{}, error)
	// also makes the next read sooner once, when it closes. It may be nil.
	also <-chan struct{}
	// read answers the thing and whether it has ended. Its ctx ends at lookBound.
	read func(context.Context) (T, bool, error)
	// waiting gets the last answer after each read that did not end the wait.
	// Before the first answer it gets T's zero value. It may be nil.
	waiting func(last T, elapsed time.Duration, silent *silence)
	// name is what the journal calls the thing; without it nothing is journaled.
	// endedAt is its status and the end time Zerops recorded.
	name    string
	endedAt func(T) string
}

// silence is a run of reads that Zerops did not answer: the first one's time and error.
type silence struct {
	since time.Time
	cause error
}

// String is a clause to append to a message. A nil silence gives "".
func (s *silence) String() string {
	if s == nil {
		return ""
	}
	return ", Zerops has not answered since " + s.since.UTC().Format(time.RFC3339)
}

// waitUpError is errWaitUp with the silence the wait ended in.
type waitUpError struct{ silent *silence }

func (e *waitUpError) Error() string {
	if e.silent == nil {
		return errWaitUp.Error()
	}
	return fmt.Sprintf("%v%v: %v", errWaitUp, e.silent, e.silent.cause)
}

func (e *waitUpError) Is(target error) bool { return target == errWaitUp }

// silentClause is the clause (silence.String) for a wait that ran out of time.
func silentClause(err error) string {
	var up *waitUpError
	if !errors.As(err, &up) {
		return ""
	}
	return up.silent.String()
}

func (w wait[T]) journal(line string) {
	if w.name != "" {
		watch.Journal(w.name + ": " + line)
	}
}

// await reads until the thing has ended or Zerops refuses a read. When the
// time is up it reads once more, then returns the last answer with errWaitUp.
func (w wait[T]) await(ctx context.Context) (T, error) {
	start := time.Now()
	up := time.NewTimer(w.timeout)
	defer up.Stop()
	session, closeSession := context.WithCancel(ctx)
	defer closeSession()
	var (
		last   T
		silent *silence
		wakes  <-chan struct{}
		opened bool
		by     = "its first look"
		timeUp bool
	)
	for {
		look, endLook := context.WithTimeout(ctx, lookBound)
		got, final, err := w.read(look)
		endLook()
		switch {
		case err != nil && ctx.Err() == nil && platform.ClassOf(err) == platform.ClassUnreachable:
			if silent == nil {
				silent = &silence{since: time.Now(), cause: err}
				w.journal(fmt.Sprintf("Zerops did not answer a read, asking again: %v", err))
			}
		case err != nil:
			w.journal(fmt.Sprintf("following stopped after %s: %v", time.Since(start).Round(time.Millisecond), err))
			if ctx.Err() != nil {
				got = last
			}
			return got, err
		default:
			last, silent = got, nil
			if final {
				at := ""
				if w.endedAt != nil {
					at = w.endedAt(got)
				}
				w.journal(fmt.Sprintf("ended%s, seen by %s after %s", at, by, time.Since(start).Round(time.Millisecond)))
				return got, nil
			}
		}
		if err := ctx.Err(); err != nil {
			w.journal(fmt.Sprintf("following stopped after %s: %v", time.Since(start).Round(time.Millisecond), err))
			return last, err
		}
		if timeUp {
			w.journal(fmt.Sprintf("not ended after %s, no longer followed%v", w.timeout, silent))
			return last, &waitUpError{silent: silent}
		}
		if !opened {
			opened = true
			w.journal("followed by its reads")
			if w.pushes != nil {
				if wakes, err = w.pushes(session); err != nil {
					watch.Journal(fmt.Sprintf("the project's pushes did not open, the wait goes on by its reads: %v", err))
				}
			}
		}
		if w.waiting != nil {
			w.waiting(last, time.Since(start), silent)
		}
		pause := time.NewTimer(watch.LookPause(time.Since(start)))
		select {
		case <-ctx.Done():
			pause.Stop()
			w.journal(fmt.Sprintf("following stopped after %s: %v", time.Since(start).Round(time.Millisecond), ctx.Err()))
			return last, ctx.Err()
		case <-up.C:
			timeUp, by = true, "its last look"
		case <-pause.C:
			by = "a look"
		case <-wakes:
			by = "a push"
		case <-w.also:
			w.also, by = nil, "its push's end"
		}
		pause.Stop()
	}
}

// ServiceReader reads one service and the project's pushes.
type ServiceReader interface {
	GetService(ctx context.Context, serviceID string) (*platform.ServiceStack, error)
	Pushes(ctx context.Context) (<-chan struct{}, error)
}

// ErrServiceSettling is a service still settling (ServiceStatus.Settling)
// when AwaitServiceSettled's bound was up.
var ErrServiceSettling = errors.New("the service is still settling")

// AwaitServiceSettled reads the service until its status is no longer on
// Zerops's way to running (ServiceStatus.Settling), by the one wait. A
// deploy's process can end before the service reads ACTIVE (a first deploy
// read READY_TO_DEPLOY or CREATING a moment after its build FINISHED), so its
// end alone does not say the service runs. The service still settling at
// bound answers ErrServiceSettling beside the last read; when Zerops answered
// no read at all, the error is the wait's and names its silence.
func AwaitServiceSettled(ctx context.Context, client ServiceReader, serviceID string, bound time.Duration) (*platform.ServiceStack, error) {
	read := func(ctx context.Context) (*platform.ServiceStack, bool, error) {
		svc, err := client.GetService(ctx, serviceID)
		if err != nil {
			return nil, false, fmt.Errorf("read service %s: %w", serviceID, err)
		}
		return svc, !svc.Status.Settling(), nil
	}
	svc, err := wait[*platform.ServiceStack]{timeout: bound, pushes: client.Pushes, read: read}.await(ctx)
	if svc != nil && errors.Is(err, errWaitUp) {
		return svc, ErrServiceSettling
	}
	return svc, err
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

// PollBuild follows the version that selectBuild identifies until the build ends.
// If the wait ends early, it returns the last build it saw alongside the error.
func PollBuild(
	ctx context.Context,
	client platform.Client,
	result *DeployResult,
	onProgress ProgressCallback,
) (*platform.AppVersionEvent, error) {
	return pollBuildFollowing(ctx, client, result, onProgress, buildWait)
}

// pushEndJoin bounds how long a returning wait waits for its cancelled push
// reader: a killed ssh client returns at once, one held open by a child it
// left is not waited for longer.
const pushEndJoin = 5 * time.Second

// pollBuildFollowing is pollBuild beside the push's own end (pushEnd, nil for
// none): until the build appears, zcli's exit wakes the wait too, and a
// non-zero one ends it as a PushEndedError with zcli's words; once the build
// appears the push's wait is stopped (BW-PUSH-END).
func pollBuildFollowing(
	ctx context.Context,
	client platform.Client,
	deploy *DeployResult,
	onProgress ProgressCallback,
	cfg waitConfig,
) (*platform.AppVersionEvent, error) {
	serviceStackID, pushEnd := deploy.TargetServiceID, deploy.pushEnd
	var word atomic.Pointer[pushWord]
	var pushEnded chan struct{}
	stopEnd := func(string) {}
	if pushEnd != nil {
		endCtx, cancel := context.WithCancel(ctx)
		ended := make(chan struct{})
		pushEnded = ended
		// The push's reader ends before the wait returns: cancelled, its SSH
		// read returns, so no call of the caller's SSH runs after its deploy
		// (an ssh client that outlives its kill is left after pushEndJoin).
		defer func() {
			cancel()
			select {
			case <-ended:
			case <-time.After(pushEndJoin):
			}
		}()
		var appeared atomic.Pointer[string]
		stopEnd = func(status string) {
			appeared.CompareAndSwap(nil, &status)
			cancel()
		}
		started := time.Now()
		go func() {
			w := pushEnd(endCtx)
			word.Store(&w)
			close(ended)
			said := "no exit read"
			switch {
			case appeared.Load() != nil:
				said = "stopped: the build appeared at " + *appeared.Load()
			case w.seen:
				said = fmt.Sprintf("zcli exit %d", w.rc)
			}
			fmt.Fprintf(os.Stderr, "[zcp] push end on service %s after %d ms: %s\n", serviceStackID, time.Since(started).Milliseconds(), said)
		}()
	}
	told := ""
	var seen *platform.AppVersionEvent
	read := func(ctx context.Context) (*platform.AppVersionEvent, bool, error) {
		build, err := selectBuild(ctx, client, deploy.buildQuery())
		if err != nil {
			return nil, false, fmt.Errorf("poll build for service %s: %w", serviceStackID, err)
		}
		seen = build
		if buildAppeared(build) {
			if deploy.buildSeen != nil && build.ID != told {
				told = build.ID
				deploy.buildSeen(told)
			}
			stopEnd(build.Status.String())
			tellBuildStarted(ctx, client, build)
		} else if w := word.Load(); w != nil && w.seen && w.rc != 0 {
			return build, false, &PushEndedError{ServiceID: serviceStackID, ExitCode: w.rc, Words: w.words}
		}
		return build, build != nil && isBuildTerminal(build), nil
	}
	var waiting func(*platform.AppVersionEvent, time.Duration, *silence)
	if onProgress != nil {
		waiting = func(build *platform.AppVersionEvent, elapsed time.Duration, silent *silence) {
			status := "waiting"
			if build != nil {
				status = build.Status.String()
			}
			onProgress(fmt.Sprintf("Build %s: %s%v", serviceStackID, status, silent), waitProgress(elapsed, cfg), 100)
		}
	}
	build, err := wait[*platform.AppVersionEvent]{
		timeout: cfg.timeout, pushes: client.Pushes, also: pushEnded, read: read, waiting: waiting,
		name: "build on service " + serviceStackID, endedAt: buildEndedAt,
	}.await(ctx)
	if err != nil && build == nil {
		build = seen // a refused read answers nothing of the build it was following
	}
	if errors.Is(err, errWaitUp) {
		return build, platform.NewPlatformError(
			platform.ErrAPITimeout,
			fmt.Sprintf("Build for service %s timed out after %s%s", serviceStackID, cfg.timeout, silentClause(err)),
			"Check build status manually with zerops_events",
		)
	}
	return build, err
}

// buildAppeared reports whether build is past its upload: Zerops has a build
// process for it, so zcli's request for the build was taken.
func buildAppeared(build *platform.AppVersionEvent) bool {
	return build != nil && (build.Build != nil || !build.Status.Is(platform.AppVersionStatusUploading))
}

// buildEndedAt is a build's status and the end time Zerops recorded. A failed
// build has both times, so its failure time is read first.
func buildEndedAt(build *platform.AppVersionEvent) string {
	at := " " + build.Status.String()
	if build.Build == nil {
		return at
	}
	for _, t := range []*string{build.Build.PipelineFailed, build.Build.PipelineFinish} {
		if t != nil {
			return at + " at " + *t + " by Zerops"
		}
	}
	return at
}

// buildQuery identifies a push by its recorded version or by the earliest
// version it could have made. Integrations supply a time, zcli a sequence.
type buildQuery struct {
	ServiceID, BuildID string
	FromSequence       int
	PushedAt           time.Time
	ProjectID, Commit  string // the commit pushed, when known, and where versions are named
}

func (d *DeployResult) buildQuery() buildQuery {
	return buildQuery{ServiceID: d.TargetServiceID, BuildID: d.buildID, FromSequence: d.buildFrom}
}

// selectBuild reads the recorded version or discovers the first eligible build
// on the service's direct list. If the recorded version is missing, it returns nil.
// A known commit decides first: the version named after it is the build, and one
// named after another commit never is.
func selectBuild(ctx context.Context, client platform.Client, query buildQuery) (*platform.AppVersionEvent, error) {
	versions, err := client.ListServiceAppVersions(ctx, query.ServiceID)
	if err != nil {
		return nil, err
	}
	if query.BuildID != "" {
		return namedBuild(versions, query.BuildID), nil
	}
	var names map[string]string
	if query.Commit != "" {
		processes, err := client.GetProjectProcessesDirect(ctx, query.ProjectID)
		if err != nil {
			return nil, err
		}
		names = ProcessVersionNames(processes)
	}
	since := query.PushedAt.Truncate(time.Second) // Zerops records creation in whole seconds.
	var own *platform.AppVersionEvent
	var firstAt time.Time
	var ownNamed bool // own carries the pushed commit's name
	for i := range versions {
		v := &versions[i]
		if v.ServiceStackID != query.ServiceID || v.Sequence < query.FromSequence {
			continue
		}
		var created time.Time
		if !since.IsZero() {
			created, err = time.Parse(time.RFC3339Nano, v.Created)
			if err != nil || created.Before(since) {
				continue
			}
		}
		named := topology.VersionBuiltFrom(names[v.ID], query.Commit)
		if !named && (ownNamed || query.Commit != "" && topology.VersionNamesCommit(names[v.ID])) {
			continue
		}
		if own == nil || named != ownNamed || earlierBuild(v, created, own, firstAt) {
			own, firstAt, ownNamed = v, created, named
		}
	}
	if query.Commit != "" && !ownNamed && !buildAppeared(own) {
		return nil, nil //nolint:nilnil // a version still uploading is not named yet, so it may be another push's
	}
	if own == nil {
		return nil, nil //nolint:nilnil // no build of this push is listed yet
	}
	return namedBuild(versions, own.ID), nil
}

// earlierBuild reports whether v precedes own. A zcli deploy's versions carry no
// time: one of them past its upload goes before one still uploading, which an
// earlier push may have left. A version found by time may still be uploading
// while a later push's builds, so there the first created stays first.
func earlierBuild(v *platform.AppVersionEvent, created time.Time, own *platform.AppVersionEvent, firstAt time.Time) bool {
	if firstAt.IsZero() && buildAppeared(v) != buildAppeared(own) {
		return buildAppeared(v)
	}
	if !created.Equal(firstAt) {
		return created.Before(firstAt)
	}
	return v.Sequence < own.Sequence
}

// namedBuild is the version id among a service's versions, nil while it is not
// listed. One a newer version replaced since landed.
func namedBuild(versions []platform.AppVersionEvent, id string) *platform.AppVersionEvent {
	for _, build := range versions {
		if id == "" || build.ID != id {
			continue
		}
		if build.Status.Is(platform.BuildStatusBackup) {
			build.Status = platform.AppVersionStatusActive.Status()
		}
		return &build
	}
	return nil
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
	return ev.Source == platform.AppVersionSourceNone && ev.Build == nil
}

// isBuildTerminal is whether a build has ended: ACTIVE, or failed or
// cancelled (PipelineFailed). A status zcp does not know has not ended, so a wait
// on it runs to its bound.
func isBuildTerminal(event *platform.AppVersionEvent) bool {
	return event.PipelineFailed() || event.Status.Runs()
}

func pollProcess(
	ctx context.Context,
	client ProcessGetter,
	processID string,
	onProgress ProgressCallback,
	cfg waitConfig,
) (*platform.Process, error) {
	read := func(ctx context.Context) (*platform.Process, bool, error) {
		proc, err := client.GetProcess(ctx, processID)
		if err != nil {
			return nil, false, fmt.Errorf("poll process %s: %w", processID, err)
		}
		return proc, !IsProcessLive(proc.Status), nil
	}
	var waiting func(*platform.Process, time.Duration, *silence)
	if onProgress != nil {
		waiting = func(proc *platform.Process, elapsed time.Duration, silent *silence) {
			message := "Process " + processID + ": "
			if proc == nil {
				message += "not read yet"
			} else {
				message += proc.Status
				if v := proc.AppVersion; v != nil {
					message += ", app version " + v.ID + " " + v.Status.String()
				}
				message += ProcessElapsedSuffix(proc, time.Now())
			}
			message += silent.String()
			onProgress(message, waitProgress(elapsed, cfg), 100)
		}
	}
	proc, err := wait[*platform.Process]{
		timeout: cfg.timeout, pushes: client.Pushes, read: read, waiting: waiting,
		name: "process " + processID, endedAt: processEndedAt,
	}.await(ctx)
	switch {
	case errors.Is(err, errWaitUp):
		return nil, platform.NewPlatformError(
			platform.ErrAPITimeout,
			fmt.Sprintf("Process %s timed out after %s%s", processID, cfg.timeout, silentClause(err)),
			"Check process status manually with zerops_process",
		)
	case err != nil:
		return nil, err
	}
	return proc, nil
}

// processEndedAt is a process's status and the end time Zerops recorded.
func processEndedAt(proc *platform.Process) string {
	at := " " + proc.Status
	if proc.Finished != nil {
		at += " at " + *proc.Finished + " by Zerops"
	}
	return at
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
