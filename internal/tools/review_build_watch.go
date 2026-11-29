package tools

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

type previewWork struct {
	app       string
	build     hq.PreviewBuild
	read      func() (hq.MateStateDocument, error)
	changed   <-chan struct{}
	retryAt   func(context.Context, time.Time) error
	afterTake func()
	keepTake  bool // The Take was refused or may have been recorded.
}

func (w *previewWork) advanceQueue() {
	if next := w.afterTake; next != nil {
		w.afterTake = nil
		next()
	}
}

type previewJob struct {
	head                      string
	changed, ready            chan struct{}
	cancel                    context.CancelFunc
	next                      time.Time
	pass                      uint64
	done, retired, beforeTake bool
}

type previewRetry struct {
	job *previewJob
	at  time.Time
}

type previewDone struct {
	id         string
	job        *previewJob
	beforeTake bool
	err        error
}

type previewObserver struct {
	read     func() (hq.MateStateDocument, error)
	log      func(string)
	deps     func(context.Context) (devGitDeps, bool)
	jobs     map[string]*previewJob
	retry    chan previewRetry
	done     chan previewDone
	taking   *previewJob
	takeDone chan struct{}
	pass     uint64
	workers  sync.WaitGroup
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

	o.takeDone = make(chan struct{})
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
			retry.job.next = retry.at
		case now := <-alarm:
			for _, job := range o.jobs {
				if !job.next.IsZero() && !job.next.After(now) {
					job.next = time.Time{}
					job.ready <- struct{}{}
				}
			}
		case <-o.takeDone:
			o.taking = nil
			o.look(ctx, false)
		case result := <-o.done:
			result.job.done = true
			result.job.beforeTake = result.beforeTake
			result.job.next = time.Time{}
			if result.job.retired {
				delete(o.jobs, result.id)
			}
			if result.err != nil {
				o.log(result.err.Error())
			}
			if o.taking == result.job {
				o.taking = nil
				o.look(ctx, false)
			}
		}
	}
}

func (o *previewObserver) look(ctx context.Context, woke bool) {
	if woke {
		o.pass++
	}
	doc, err := o.read()
	if err != nil || doc.Link != hq.MateLinkLinked || doc.Mate == nil || doc.Mate.PreviewBuilds == nil {
		return
	}
	for id, job := range o.jobs {
		// A link wake can arrive before a worker reports that it never took
		// the build. Keep that wake available when the worker finishes.
		if job.beforeTake && job.pass != o.pass {
			delete(o.jobs, id)
			continue
		}
		build := previewBuildOn(doc.Mate, id)
		if doc.Mate.AppID == nil || build == nil || build.Head != job.head || previewAdmission(doc.Link, *build) == previewIgnore {
			job.cancel()
			job.retired = true
			if job.done {
				delete(o.jobs, id)
			}
			continue
		}
		if woke && !job.done {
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
		if action == previewTake && (o.taking != nil || previewMain(doc.Mate, build.Repo) == "") {
			continue
		}
		if d, ok := o.deps(ctx); ok {
			o.start(ctx, d, doc.Mate, build)
		}
	}
}

func (o *previewObserver) start(ctx context.Context, d devGitDeps, mate *hq.MateState, build hq.PreviewBuild) {
	run, cancel := context.WithCancel(ctx)
	job := &previewJob{head: build.Head, changed: make(chan struct{}, 1), ready: make(chan struct{}, 1), cancel: cancel, pass: o.pass}
	o.jobs[build.ID] = job
	work := previewWork{app: *mate.AppID, build: build, read: o.read, changed: job.changed, retryAt: func(ctx context.Context, at time.Time) error {
		select {
		case o.retry <- previewRetry{job: job, at: at}:
		case <-ctx.Done():
			return fmt.Errorf("schedule Preview retry: %w", ctx.Err())
		}
		return previewChanged(ctx, job.ready)
	}}
	if build.State == hq.PreviewBuildQueued {
		o.taking = job
		work.afterTake = func() {
			select {
			case o.takeDone <- struct{}{}:
			case <-ctx.Done():
			}
		}
	}
	o.workers.Go(func() {
		defer cancel()
		var err error
		defer func() {
			switch {
			case recover() != nil:
				err = fmt.Errorf("run Preview build %s: stopped unexpectedly", build.ID)
			case err != nil && run.Err() == nil:
				err = fmt.Errorf("run Preview build %s: %w", build.ID, err)
			default:
				err = nil
			}
			select {
			case o.done <- previewDone{id: build.ID, job: job, beforeTake: build.State == hq.PreviewBuildQueued && !work.keepTake, err: err}:
			case <-ctx.Done():
			}
		}()
		err = o.execute(run, d, &work)
	})
}

// Before Take, a bad stage inventory cannot be sent as an empty stage set:
// an empty set would publish a version. Use the existing backoff before any
// write to HQ, then leave the unsent Take for the next observer pass.
func (o *previewObserver) execute(ctx context.Context, d devGitDeps, work *previewWork) error {
	hqc, err := hq.Open(d.httpClient, hqIdentity(d.rt))
	if err != nil {
		return fmt.Errorf("open HQ: %w", err)
	}
	for tries := 0; ; tries++ {
		metas, err := workflow.ListServiceMetas(d.stateDir)
		var bindings []previewBinding
		if err == nil {
			bindings, err = preparePreviewBuild(ctx, d, hqc, *work, metas)
		} else {
			err = fmt.Errorf("read the stage records: %w", err)
		}
		if err == nil {
			if _, err := executePreviewBuild(ctx, d, hqc, work, bindings); err != nil {
				return fmt.Errorf("execute Preview build: %w", err)
			}
			return nil
		}
		if ctx.Err() == nil {
			o.log(fmt.Sprintf("Preview build %s: %v", work.build.ID, err))
		}
		delay := reviewRetryDelay(tries)
		if delay == 0 {
			return fmt.Errorf("the stage inventory was unavailable before Take")
		}
		if err := work.retryAt(ctx, time.Now().Add(delay)); err != nil {
			return fmt.Errorf("wait for stage inventory: %w", err)
		}
	}
}
