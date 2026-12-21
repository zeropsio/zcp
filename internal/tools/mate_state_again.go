package tools

import (
	"context"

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

// WakeMergedWaits names what judges a merged change's copies and previews
// again (nil for nothing): each publish of the runs value that moves a main's
// preview tells it, and so does a merged change's bound (ops.WakeRunsReadersAt).
func WakeMergedWaits(fire func()) {
	ops.OnRunsMainMoved(fire)
}
