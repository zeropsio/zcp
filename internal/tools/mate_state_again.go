package tools

import (
	"context"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
)

// ReadAgainOn hands every read from in to out and, on each tell from again,
// the last read once more: a merged change's copies and previews wait on
// main's preview running the merge (mergedMainWaits), a moment a publish of
// the runs value sees and no read of HQ's carries, so the observer that
// judges them judges the read it last had again. out has room for one read, a
// newer replacing one not yet taken, as ShareMateState hands them; it closes
// when in closes or ctx ends.
func ReadAgainOn(ctx context.Context, in <-chan hq.MateRead, again <-chan struct{}, out chan hq.MateRead) {
	defer close(out)
	var last *hq.MateRead
	for {
		select {
		case <-ctx.Done():
			return
		case read, open := <-in:
			if !open {
				return
			}
			last = &read
			handOver(out, read)
		case <-again:
			if last != nil {
				handOver(out, *last)
			}
		}
	}
}

// mergedWake tells fire when a merged change's wait may have ended: at each
// publish of the runs value that moves a main's preview (ops.OnRunsMainMoved)
// and just past the earliest bound a wait named (wakeMergedAt).
var mergedWake struct {
	mu    sync.Mutex
	fire  func()
	at    time.Time
	timer *time.Timer
}

// mergedWakeSlack is how long past a bound its wake comes, so the judgement
// it starts finds the bound passed.
var mergedWakeSlack = time.Second

// WakeMergedWaits names what judges a merged change's copies and previews
// again (nil for nothing).
func WakeMergedWaits(fire func()) {
	mergedWake.mu.Lock()
	mergedWake.fire = fire
	if mergedWake.timer != nil {
		mergedWake.timer.Stop()
		mergedWake.timer, mergedWake.at = nil, time.Time{}
	}
	mergedWake.mu.Unlock()
	ops.OnRunsMainMoved(fire)
}

// wakeMergedAt asks for one wake just past until, unless one comes sooner.
func wakeMergedAt(until time.Time) {
	mergedWake.mu.Lock()
	defer mergedWake.mu.Unlock()
	if mergedWake.fire == nil || !mergedWake.at.IsZero() && !until.Before(mergedWake.at) {
		return
	}
	if mergedWake.timer != nil {
		mergedWake.timer.Stop()
	}
	mergedWake.at = until
	mergedWake.timer = time.AfterFunc(time.Until(until)+mergedWakeSlack, func() {
		mergedWake.mu.Lock()
		fire := mergedWake.fire
		mergedWake.at, mergedWake.timer = time.Time{}, nil
		mergedWake.mu.Unlock()
		if fire != nil {
			fire()
		}
	})
}
