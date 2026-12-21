package tools

import (
	"context"

	"github.com/zeropsio/zcp/internal/hq"
)

// ReadAgainOn hands every read from in to out and, on each tell from again,
// the last read once more: a merged change's copies and previews wait on
// main's preview running the merge (mergedMainWaits), a moment the runs
// keeper sees (mateRuns.mainMoved) and no read of HQ's carries, so the
// observer that judges them judges the read it last had again. out has room
// for one read, a newer replacing one not yet taken, as ShareMateState hands
// them; it closes when in closes or ctx ends.
func ReadAgainOn(ctx context.Context, in <-chan hq.MateRead, again <-chan struct{}, out chan hq.MateRead) {
	defer close(out)
	var last *hq.MateRead
	hand := func(read hq.MateRead) {
		select {
		case out <- read:
		default:
			select {
			case <-out:
			default:
			}
			out <- read
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case read, open := <-in:
			if !open {
				return
			}
			last = &read
			hand(read)
		case <-again:
			if last != nil {
				hand(*last)
			}
		}
	}
}
