package tools

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/runtime"
)

type previewWork struct {
	app           string
	build         hq.PreviewBuild
	read          func() (hq.MateStateDocument, error)
	changed       <-chan struct{}
	retryAt       func(context.Context, time.Time) error
	takeAttempted bool
}

type previewJob struct {
	head           string
	changed, ready chan struct{}
	cancel         context.CancelFunc
	next           time.Time
	done, retired  bool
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
	read    func() (hq.MateStateDocument, error)
	log     func(string)
	deps    func(context.Context) (devGitDeps, bool)
	jobs    map[string]*previewJob
	retry   chan previewRetry
	done    chan previewDone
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

	o.look(ctx)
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
			o.look(ctx)
		case _, open := <-standupDone:
			if !open {
				standupDone = nil
				continue
			}
			o.look(ctx)
		case retry := <-o.retry:
			retry.job.next = retry.at
		case now := <-alarm:
			for _, job := range o.jobs {
				if !job.next.IsZero() && !job.next.After(now) {
					job.next = time.Time{}
					job.ready <- struct{}{}
				}
			}
		case result := <-o.done:
			result.job.done = true
			result.job.next = time.Time{}
			if result.job.retired || result.beforeTake {
				delete(o.jobs, result.id)
			}
			if result.err != nil {
				o.log(result.err.Error())
			}
		}
	}
}

func (o *previewObserver) look(ctx context.Context) {
	doc, err := o.read()
	if err != nil || doc.Link != hq.MateLinkLinked || doc.Mate == nil || doc.Mate.PreviewBuilds == nil {
		return
	}
	for id, job := range o.jobs {
		build := previewBuildOn(doc.Mate, id)
		if doc.Mate.AppID == nil || build == nil || build.Head != job.head || previewAdmission(doc.Link, *build) == previewIgnore {
			job.cancel()
			job.retired = true
			if job.done {
				delete(o.jobs, id)
			}
			continue
		}
		if !job.done {
			select {
			case job.changed <- struct{}{}:
			default:
			}
		}
	}
	if doc.Mate.AppID == nil {
		return
	}
	for _, build := range doc.Mate.PreviewBuilds {
		action := previewAdmission(doc.Link, build)
		if o.jobs[build.ID] != nil || action == previewIgnore {
			continue
		}
		if action == previewTake && previewMain(doc.Mate, build.Repo) == "" {
			continue
		}
		if d, ok := o.deps(ctx); ok {
			o.start(ctx, d, doc.Mate, build)
		}
	}
}

func (o *previewObserver) start(ctx context.Context, d devGitDeps, mate *hq.MateState, build hq.PreviewBuild) {
	run, cancel := context.WithCancel(ctx)
	job := &previewJob{head: build.Head, changed: make(chan struct{}, 1), ready: make(chan struct{}, 1), cancel: cancel}
	o.jobs[build.ID] = job
	work := previewWork{app: *mate.AppID, build: build, read: o.read, changed: job.changed, retryAt: func(ctx context.Context, at time.Time) error {
		select {
		case o.retry <- previewRetry{job: job, at: at}:
		case <-ctx.Done():
			return fmt.Errorf("schedule Preview retry: %w", ctx.Err())
		}
		return previewChanged(ctx, job.ready)
	}}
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
			case o.done <- previewDone{id: build.ID, job: job, beforeTake: build.State == hq.PreviewBuildQueued && !work.takeAttempted, err: err}:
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
		bindings, err := preparePreviewBuild(ctx, d, hqc, *work)
		if err == nil {
			return executePreviewBuild(ctx, d, hqc, work, bindings)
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
