package tools

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/runtime"
)

type previewWork struct {
	app     string
	build   hq.PreviewBuild
	read    func() hq.MateRead
	changed <-chan struct{}
	waits   previewWaits
	report  *previewReport
	log     func(string)
	taken   func() // tells the observer that the Take is not to be sent again
	// published writes what runs once the build finished: its previews
	// built and their subdomains enabled.
	published func()
}

// logLines journals lines about the work's build.
func (w *previewWork) logLines(lines []string) {
	if w.log == nil {
		return
	}
	for _, line := range lines {
		w.log("Preview build " + w.build.ID + ": " + line)
	}
}

// tookOnce frees the queue's turn: HQ answered the Take or may have recorded it.
func (w *previewWork) tookOnce() {
	if taken := w.taken; taken != nil {
		w.taken = nil
		taken()
	}
}

// previewJobState is where the observer has a build. Only the observer writes
// it, by the rows B1 to B6 of docs/spec-mate.md §2.8a.6.
type previewJobState uint8

const (
	jobTaking    previewJobState = iota // its Take may still be sent: it has the queue's one turn
	jobTaken                            // HQ answered the Take, or may have recorded it
	jobWithdrawn                        // cancelled, and gone when its worker ends
	jobToTake                           // ended without a Take of its own: a wake, a scheduled retry or a recorded Take starts it again
	jobEnded
)

type previewJob struct {
	// build is the build as the job took it: its repositories and heads.
	build          hq.PreviewBuild
	changed, ready chan struct{}
	cancel         context.CancelFunc
	next           time.Time
	state          previewJobState
	services       bool // ended for a service main waits for: the preview pass starts it again too
}

// running is a job whose worker still has the build.
func (j *previewJob) running() bool { return j.state == jobTaking || j.state == jobTaken }

// Each wait has its own ready channel: a wait that ended early leaves its
// alarm to a channel nobody reads, never to the job's next wait.
type previewRetry struct {
	job   *previewJob
	at    time.Time
	ready chan struct{}
}

type previewDone struct {
	id  string
	job *previewJob
	err error
}

type previewObserver struct {
	read func() hq.MateRead
	// mains holds a take back until the preview pass brought the main's
	// previews to the read's mains; last is the read it looked at last.
	mains   *PreviewMains
	last    hq.MateRead
	log     func(string)
	deps    func(context.Context) (devGitDeps, bool)
	jobs    map[string]*previewJob
	retry   chan previewRetry
	done    chan previewDone
	taken   chan *previewJob
	workers sync.WaitGroup
	// again rings when a read of the observer's own that HQ did not answer is
	// asked again, tries counts them and owesWake is whether it was a wake.
	again    <-chan time.Time
	tries    int
	owesWake bool
	// A build that lacks a platform client may get no other wake.
	clientAgain <-chan time.Time
	clientTries int
}

// previewObserverParts are the parts of the Mate's state a build's work
// reads: its repositories' mains, its build, and the change's branch whose dev
// copies a passed Accept releases (releaseAcceptedCopies).
var previewObserverParts = []hq.MatePart{hq.MatePartRepos, hq.MatePartChanges, hq.MatePartPreviewBuilds}

// KeepMatePreviewBuild looks at HQ's actionable list in each read of the
// Mate's state ShareMateState hands it, the start's first, and asks HQ for it
// after the stand-up. The observer owns one runner per build ID and the clock
// for their bounded retries. It takes a build once the preview pass finished a
// read naming the same mains (PreviewMains). While it holds a build, the
// link's opening (opened) is a wake: HQ answers again.
func KeepMatePreviewBuild(ctx context.Context, env func() func(string) string, stateRead <-chan hq.MateRead, opened, standupDone <-chan struct{}, mains *PreviewMains, log func(string)) {
	rt := runtime.DetectFrom(env())
	if !rt.InContainer || !rt.MateEnabled {
		return
	}
	o := previewObserver{read: func() hq.MateRead {
		return hqIdentity(runtime.DetectFrom(env())).ReadMate(previewObserverParts...)
	}, mains: mains, log: log, deps: liveDevGitDeps(env, log), jobs: make(map[string]*previewJob),
		retry: make(chan previewRetry), done: make(chan previewDone)}
	o.run(ctx, stateRead, opened, standupDone)
}

func (o *previewObserver) run(ctx context.Context, stateRead <-chan hq.MateRead, opened, standupDone <-chan struct{}) {
	ctx, cancel := context.WithCancel(ctx)
	defer func() {
		cancel()
		o.workers.Wait()
	}()
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	o.taken = make(chan *previewJob)
	for {
		var next time.Time
		for _, job := range o.jobs {
			if !job.next.IsZero() && (next.IsZero() || job.next.Before(next)) {
				next = job.next
			}
		}
		var alarm <-chan time.Time
		if timer != nil {
			timer.Stop()
		}
		if !next.IsZero() {
			delay := max(time.Until(next), 0)
			if timer == nil {
				timer = time.NewTimer(delay)
			} else {
				timer.Reset(delay)
			}
			alarm = timer.C
		}
		select {
		case <-ctx.Done():
			return
		case read, open := <-stateRead:
			if !open {
				stateRead = nil
				continue
			}
			o.last = read
			if read.Err() == nil {
				o.again, o.owesWake = nil, false
			}
			o.look(ctx, true, read)
		case <-o.mains.wake:
			if o.last.Err() == nil {
				for id, job := range o.jobs {
					if job.services {
						delete(o.jobs, id) // the pass may have brought what it waited for
					}
				}
				o.look(ctx, false, o.last)
			}
		case <-opened:
			if len(o.jobs) > 0 {
				o.ask(ctx, true, 0)
			}
		case _, open := <-standupDone:
			if !open {
				standupDone = nil
				continue
			}
			o.ask(ctx, true, 0)
		case <-o.clientAgain:
			o.clientAgain = nil
			o.ask(ctx, false, 0)
		case <-o.again:
			o.ask(ctx, false, o.tries+1)
		case retry := <-o.retry:
			retry.job.next, retry.job.ready = retry.at, retry.ready
		case now := <-alarm:
			askAgain := false
			for id, job := range o.jobs {
				if !job.next.IsZero() && !job.next.After(now) {
					job.next = time.Time{}
					if job.state == jobToTake {
						delete(o.jobs, id)
						askAgain = true
						continue
					}
					job.ready <- struct{}{}
				}
			}
			if askAgain {
				o.ask(ctx, false, 0)
			}
		case job := <-o.taken:
			if job.state == jobTaking {
				job.state = jobTaken
			}
			o.ask(ctx, false, 0)
		case result := <-o.done:
			o.end(result.id, result.job, result.err)
			if result.err != nil {
				o.log(result.err.Error())
			}
			o.ask(ctx, false, 0)
		}
	}
}

// A wake stays due until HQ answers the observer's own read.
func (o *previewObserver) ask(ctx context.Context, woke bool, tries int) {
	read := o.read()
	woke = woke || o.owesWake
	o.again, o.tries, o.owesWake = nil, tries, false
	if retryMateRead(read.Err()) {
		o.again, o.owesWake = time.After(hqRetryDelay(tries)), woke
		if tries > 8 {
			return
		}
	} else if read.Err() == nil {
		o.last = read
		if tries > 0 {
			o.log(fmt.Sprintf("HQ answered the Preview build state after %d retries", tries))
		}
	}
	o.look(ctx, woke, read)
}

var errPreviewPartsUnavailable = errors.New("the part set was unavailable before Take")

// end settles a job whose worker ended with err.
func (o *previewObserver) end(id string, job *previewJob, err error) {
	job.next = time.Time{}
	if job.state == jobTaken && !errors.Is(err, errPreviewPrepareAgain) {
		job.state = jobEnded
		return
	}
	if job.state == jobTaking && !errors.Is(err, errPreviewMainsMoved) {
		job.state = jobToTake
		if errors.Is(err, errPreviewPartsUnavailable) {
			job.next = time.Now().Add(time.Minute)
		}
		var wait previewServiceWaitError
		job.services = errors.As(err, &wait)
		select {
		case <-job.changed: // A wake came before the worker ended.
		default:
			return
		}
	}
	delete(o.jobs, id)
}

func (o *previewObserver) look(ctx context.Context, woke bool, read hq.MateRead) {
	if err := read.Err(); err != nil {
		o.log(fmt.Sprintf("read Preview build state: %v", err))
		return
	}
	builds, buildsErr := read.PreviewBuilds()
	app, appErr := read.App()
	if buildsErr != nil || builds == nil || appErr != nil {
		return
	}
	for id, job := range o.jobs {
		build := previewBuildOn(builds, id)
		taken := build != nil && previewAdmission(*build) == previewResume
		if (woke || taken) && job.state == jobToTake {
			delete(o.jobs, id)
			continue
		}
		if app == nil || build == nil || !build.SameHeads(job.build) || previewAdmission(*build) == previewIgnore {
			job.cancel()
			if job.running() {
				job.state = jobWithdrawn
			} else if job.state != jobWithdrawn {
				delete(o.jobs, id)
			}
			continue
		}
		if woke && job.running() {
			select {
			case job.changed <- struct{}{}:
			default:
			}
		}
	}
	if app == nil {
		o.clientAgain, o.clientTries = nil, 0
		return
	}
	var d devGitDeps
	var tried, ok, waiting bool
	// HQ supplies the list oldest first. Hold one turn through Take so
	// worker scheduling cannot reverse that order.
	for _, build := range builds {
		action := previewAdmission(build)
		if o.jobs[build.ID] != nil || action == previewIgnore {
			continue
		}
		if action == previewTake && (o.turnHeld() || slices.ContainsFunc(build.Repos, func(r hq.BuildRepo) bool { return previewMain(read, r.Repo) == "" }) || !o.mains.settled(read)) {
			continue
		}
		if !tried {
			d, ok = o.deps(ctx)
			tried = true
		}
		var end *ops.PreviewEnd
		if action == previewResume && d.stateDir != "" {
			var err error
			end, err = ops.KeptPreviewEnd(d.stateDir, build.ID, build.TakeID)
			if err != nil {
				o.log(fmt.Sprintf("Preview build %s: %v", build.ID, err))
			}
		}
		if !ok && end == nil {
			waiting = true
			continue
		}
		o.start(ctx, d, *app, build, end)
	}
	if !waiting {
		o.clientAgain, o.clientTries = nil, 0
	} else if o.clientAgain == nil {
		o.clientAgain = time.After(hqRetryDelay(o.clientTries))
		o.clientTries++
	}
}

func (o *previewObserver) turnHeld() bool {
	for _, job := range o.jobs {
		if job.state == jobTaking {
			return true
		}
	}
	return false
}

func (o *previewObserver) start(ctx context.Context, d devGitDeps, app string, build hq.PreviewBuild, end *ops.PreviewEnd) {
	run, cancel := context.WithCancelCause(ctx)
	job := &previewJob{build: build, changed: make(chan struct{}, 1), cancel: func() { cancel(errPreviewWithdrawn) }, state: jobTaken}
	o.jobs[build.ID] = job
	work := previewWork{app: app, build: build, read: o.read, changed: job.changed, log: o.log, waits: previewWaits{retryAt: func(ctx context.Context, at time.Time) (<-chan struct{}, error) {
		ready := make(chan struct{}, 1)
		select {
		case o.retry <- previewRetry{job: job, at: at, ready: ready}:
			return ready, nil
		case <-ctx.Done():
			return nil, fmt.Errorf("schedule Preview retry: %w", ctx.Err())
		}
	}}, published: func() { publishMateRuns(ctx, d.client, d.rt.ProjectID, d.stateDir, d.rt) }}
	if build.State == hq.PreviewBuildQueued {
		job.state = jobTaking
		work.taken = func() {
			select {
			case o.taken <- job:
			case <-ctx.Done():
			}
		}
	}
	o.workers.Go(func() {
		defer cancel(nil)
		err := o.execute(run, d, &work, end)
		if err != nil && run.Err() == nil {
			err = fmt.Errorf("run Preview build %s: %w", build.ID, err)
		} else {
			err = nil
		}
		select {
		case o.done <- previewDone{id: build.ID, job: job, err: err}:
		case <-ctx.Done():
		}
	})
}

// Before Take, a bad part set cannot be sent as an empty one: an empty set
// would publish a version. Use the existing backoff before any
// write to HQ, then leave the unsent Take for the next observer pass. A build
// taken before a restart ends with its Finish.
func (o *previewObserver) execute(ctx context.Context, d devGitDeps, work *previewWork, end *ops.PreviewEnd) error {
	hqc, err := hq.Open(d.httpClient, hqIdentity(d.rt))
	if err != nil {
		return fmt.Errorf("open HQ: %w", err)
	}
	if end != nil {
		return resumePreviewEnd(ctx, d, hqc, work, *end)
	}
	for tries := 0; ; tries++ {
		prepared, err := preparePreviewBuild(ctx, d, hqc, *work)
		if err == nil {
			for _, line := range prepared.unwired {
				o.log(fmt.Sprintf("Preview build %s: %s", work.build.ID, line))
			}
			return executePreviewBuild(ctx, d, hqc, work, prepared)
		}
		if wait := (previewServiceWaitError)(nil); errors.As(err, &wait) {
			return err
		}
		if ctx.Err() == nil {
			o.log(fmt.Sprintf("Preview build %s: %v", work.build.ID, err))
		}
		if work.build.State == hq.PreviewBuildBuilding {
			report := work.progress(d, hqc, work.build.TakeID)
			again, err := report.unavailableWait(ctx, true, 0)
			if err == nil && again {
				continue
			}
			if err == nil {
				err = finishUnreadPreviewBuild(ctx, work)
			}
			if err != nil {
				run := previewRun{d: d, work: work, report: report, previewSources: previewSources{repos: work.build.Repos}}
				run.withdraw(ctx, err)
			}
			return err
		}
		delay := reviewRetryDelay(tries)
		if delay == 0 {
			return errPreviewPartsUnavailable
		}
		if err := work.waits.until(ctx, time.Now().Add(delay)); err != nil {
			return fmt.Errorf("wait for the part set: %w", err)
		}
	}
}
