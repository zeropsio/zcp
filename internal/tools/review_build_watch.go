package tools

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/runtime"
)

type previewWork struct {
	app     string
	build   hq.PreviewBuild
	read    func() (hq.MateStateDocument, error)
	changed <-chan struct{}
	waits   previewWaits
	log     func(string)
	taken   func() // tells the observer that the Take is not to be sent again
	line    *previewLine
	place   *previewPlace
}

func (w *previewWork) joinLine(stages []hq.PreviewStage) {
	if w.line != nil && w.place == nil {
		w.place = w.line.join(w.build.ID, stages)
	}
}

func (w *previewWork) heldStages() {
	if w.place != nil {
		w.line.mu.Lock()
		if !w.place.holding {
			w.place.holding = true
			close(w.place.held)
		}
		w.line.mu.Unlock()
	}
}

func (w *previewWork) holdingBuild() string {
	if w.place == nil {
		return ""
	}
	w.line.mu.Lock()
	defer w.line.mu.Unlock()
	for _, earlier := range w.place.ahead {
		if earlier.holding {
			return earlier.buildID
		}
	}
	return ""
}

// leaveLine frees the build's turn.
func (w *previewWork) leaveLine() {
	if w.place != nil {
		w.line.leave(w.place)
		w.place = nil
	}
}

// tookOnce frees the queue's turn: HQ answered the Take or may have recorded it.
func (w *previewWork) tookOnce() {
	if taken := w.taken; taken != nil {
		w.taken = nil
		taken()
	}
}

// previewLine orders the observer's taken builds that wait for a stage. A
// build keeps its place from its Take until it releases its stages or stops.
type previewLine struct {
	mu     sync.Mutex
	places []*previewPlace
}

type previewPlace struct {
	buildID string
	parts   []string
	ahead   []*previewPlace // Earlier builds needing at least one of the same stages.
	left    chan struct{}
	held    chan struct{} // closed when this place first holds its stages
	holding bool          // guarded by the line's mutex
}

func (l *previewLine) join(buildID string, stages []hq.PreviewStage) *previewPlace {
	place := &previewPlace{buildID: buildID, left: make(chan struct{}), held: make(chan struct{})}
	for _, stage := range stages {
		place.parts = append(place.parts, stage.Part)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, earlier := range l.places {
		if slices.ContainsFunc(earlier.parts, func(part string) bool { return slices.Contains(place.parts, part) }) {
			place.ahead = append(place.ahead, earlier)
		}
	}
	l.places = append(l.places, place)
	return place
}

func (l *previewLine) leave(place *previewPlace) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.places = slices.DeleteFunc(l.places, func(p *previewPlace) bool { return p == place })
	place.holding = false
	close(place.left)
}

// turn waits until every earlier build for the same stage has left the line.
// A build outside the observer has no place and no turn to wait for. onWait is
// called once if an earlier build is still in the line. onHeld reports each
// such build that takes its stages while this place still waits behind it.
func (p *previewPlace) turn(ctx context.Context, onWait func(), onHeld func(string)) error {
	if p == nil {
		return nil
	}
	for _, earlier := range p.ahead {
		select {
		case <-earlier.left:
			continue
		default:
		}
		if onWait != nil {
			onWait()
			onWait = nil
		}
		select {
		case <-earlier.left:
			continue
		case <-earlier.held:
			// A build that already left no longer holds up this one.
			select {
			case <-earlier.left:
				continue
			default:
			}
			if onHeld != nil {
				onHeld(earlier.buildID)
			}
			select {
			case <-earlier.left:
			case <-ctx.Done():
				return fmt.Errorf("wait behind an earlier Preview build: %w", ctx.Err())
			}
		case <-ctx.Done():
			return fmt.Errorf("wait behind an earlier Preview build: %w", ctx.Err())
		}
	}
	return nil
}

// previewJobState is where the observer has a build. Only the observer writes
// it, by the rows B1 to B6 of docs/spec-mate.md §2.8a.6.
type previewJobState uint8

const (
	jobTaking    previewJobState = iota // its Take may still be sent: it has the queue's one turn
	jobTaken                            // HQ answered the Take or may have recorded it
	jobWithdrawn                        // cancelled, and gone when its worker ends
	jobToTake                           // ended before HQ can have recorded a Take: a link wake starts it again
	jobEnded
)

type previewJob struct {
	head           string
	changed, ready chan struct{}
	cancel         context.CancelFunc
	next           time.Time
	state          previewJobState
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
	read    func() (hq.MateStateDocument, error)
	log     func(string)
	deps    func(context.Context) (devGitDeps, bool)
	jobs    map[string]*previewJob
	retry   chan previewRetry
	done    chan previewDone
	taken   chan *previewJob
	line    previewLine
	workers sync.WaitGroup
}

// KeepMatePreviewBuild watches the link's actionable list. The observer owns
// one runner per build ID and the clock for their bounded retries.
func KeepMatePreviewBuild(ctx context.Context, env func() func(string) string, standupDone <-chan struct{}, log func(string)) {
	rt := runtime.DetectFrom(env())
	if !rt.InContainer || !rt.MateEnabled {
		return
	}
	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	changed := watchMateState(watchCtx, hqIdentity(rt).State.Watch, func(err error) {
		log(fmt.Sprintf("Preview build state watch: %v", err))
	})
	o := previewObserver{read: func() (hq.MateStateDocument, error) {
		return hqIdentity(runtime.DetectFrom(env())).ReadMateState()
	}, log: log, deps: liveDevGitDeps(env, log), jobs: make(map[string]*previewJob),
		retry: make(chan previewRetry), done: make(chan previewDone)}
	o.run(watchCtx, changed, standupDone)
}

func (o *previewObserver) run(ctx context.Context, changed, standupDone <-chan struct{}) {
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
	o.look(ctx, true)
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
		case _, open := <-changed:
			if !open {
				changed = nil
				continue
			}
			o.look(ctx, true)
		case _, open := <-standupDone:
			if !open {
				standupDone = nil
				continue
			}
			o.look(ctx, true)
		case retry := <-o.retry:
			retry.job.next, retry.job.ready = retry.at, retry.ready
		case now := <-alarm:
			for _, job := range o.jobs {
				if !job.next.IsZero() && !job.next.After(now) {
					job.next = time.Time{}
					job.ready <- struct{}{}
				}
			}
		case job := <-o.taken:
			if job.state == jobTaking {
				job.state = jobTaken
			}
			o.look(ctx, false)
		case result := <-o.done:
			o.end(result.id, result.job)
			if result.err != nil {
				o.log(result.err.Error())
			}
			o.look(ctx, false)
		}
	}
}

// end settles a job whose worker ended.
func (o *previewObserver) end(id string, job *previewJob) {
	job.next = time.Time{}
	if job.state == jobTaken {
		job.state = jobEnded
		return
	}
	if job.state == jobTaking {
		job.state = jobToTake
		select {
		case <-job.changed: // A link wake came before the worker ended.
		default:
			return
		}
	}
	delete(o.jobs, id)
}

func (o *previewObserver) look(ctx context.Context, woke bool) {
	doc, err := o.read()
	if err != nil {
		if !errors.Is(err, hq.ErrMateStateAbsent) {
			o.log(fmt.Sprintf("read Preview build state: %v", err))
		}
		return
	}
	if doc.Link != hq.MateLinkLinked || doc.Mate == nil || doc.Mate.PreviewBuilds == nil {
		return
	}
	for id, job := range o.jobs {
		if woke && job.state == jobToTake {
			delete(o.jobs, id)
			continue
		}
		build := previewBuildOn(doc.Mate, id)
		if doc.Mate.AppID == nil || build == nil || build.Head != job.head || previewAdmission(doc.Link, *build) == previewIgnore {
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
	if doc.Mate.AppID == nil {
		return
	}
	// HQ supplies the list oldest first. Hold one turn through Take so
	// worker scheduling cannot reverse that order.
	for _, build := range doc.Mate.PreviewBuilds {
		action := previewAdmission(doc.Link, build)
		if o.jobs[build.ID] != nil || action == previewIgnore {
			continue
		}
		if action == previewTake && (o.turnHeld() || previewMain(doc.Mate, build.Repo) == "") {
			continue
		}
		if d, ok := o.deps(ctx); ok {
			o.start(ctx, d, doc.Mate, build)
		}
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

func (o *previewObserver) start(ctx context.Context, d devGitDeps, mate *hq.MateState, build hq.PreviewBuild) {
	run, cancel := context.WithCancel(ctx)
	job := &previewJob{head: build.Head, changed: make(chan struct{}, 1), cancel: cancel, state: jobTaken}
	o.jobs[build.ID] = job
	work := previewWork{app: *mate.AppID, build: build, read: o.read, changed: job.changed, log: o.log, line: &o.line, waits: previewWaits{retryAt: func(ctx context.Context, at time.Time) error {
		ready := make(chan struct{}, 1)
		select {
		case o.retry <- previewRetry{job: job, at: at, ready: ready}:
		case <-ctx.Done():
			return fmt.Errorf("schedule Preview retry: %w", ctx.Err())
		}
		return previewChanged(ctx, ready)
	}}}
	if build.State == hq.PreviewBuildQueued {
		job.state = jobTaking
		work.taken = func() {
			select {
			case o.taken <- job:
			case <-ctx.Done():
			}
		}
	} else {
		// A resumed build is taken already. HQ's list gives its place.
		stages := make([]hq.PreviewStage, len(build.Parts))
		for i, part := range build.Parts {
			stages[i] = part.PreviewStage
		}
		work.joinLine(stages)
	}
	o.workers.Go(func() {
		defer cancel()
		var err error
		defer func() {
			work.leaveLine()
			switch {
			case recover() != nil:
				err = fmt.Errorf("run Preview build %s: stopped unexpectedly", build.ID)
			case err != nil && run.Err() == nil:
				err = fmt.Errorf("run Preview build %s: %w", build.ID, err)
			default:
				err = nil
			}
			select {
			case o.done <- previewDone{id: build.ID, job: job, err: err}:
			case <-ctx.Done():
			}
		}()
		err = o.execute(run, d, &work)
	})
}

// Before Take, a bad stage inventory cannot be sent as an empty stage set:
// an empty set would publish a version. Use the existing backoff before any
// write to HQ, then leave the unsent Take for the next observer pass. A build
// taken before a restart ends with its Finish.
func (o *previewObserver) execute(ctx context.Context, d devGitDeps, work *previewWork) error {
	hqc, err := hq.Open(d.httpClient, hqIdentity(d.rt))
	if err != nil {
		return fmt.Errorf("open HQ: %w", err)
	}
	for {
		bindings, err := preparePreviewBuild(ctx, d, hqc, *work)
		if err == nil {
			return executePreviewBuild(ctx, d, hqc, work, bindings)
		}
		// Without its stages the build waits for none and holds up no other.
		work.leaveLine()
		if ctx.Err() == nil {
			o.log(fmt.Sprintf("Preview build %s: %v", work.build.ID, err))
		}
		delay := reviewRetryDelay(work.waits.stage)
		if delay == 0 && work.build.State == hq.PreviewBuildBuilding {
			return finishUnreadPreviewBuild(ctx, hqc, work)
		}
		if delay == 0 {
			return fmt.Errorf("the stage inventory was unavailable before Take")
		}
		work.waits.stage++
		if err := work.waits.until(ctx, time.Now().Add(delay)); err != nil {
			return fmt.Errorf("wait for stage inventory: %w", err)
		}
	}
}
