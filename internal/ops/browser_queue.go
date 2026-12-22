package ops

import (
	"context"
	"fmt"
	"slices"
	"time"
)

// browserLockPoll is how often a waiting call retries the browser lock.
const browserLockPoll = 50 * time.Millisecond

// BrowserQueue is a call's wait for the container's one browser: how long it
// waited for the lock (0 when it took it at once) and the tool calls that held
// the browser meanwhile, by id, in the order seen; a holder that published no
// id is not named.
type BrowserQueue struct {
	Waited time.Duration
	Behind []string
}

func (q *BrowserQueue) saw(id string) {
	if id != "" && !slices.Contains(q.Behind, id) {
		q.Behind = append(q.Behind, id)
	}
}

// busyWords says that the browser is a queue whose turn did not come: how long
// the call stood in it, behind how many calls it saw, and the call holder
// names, in the browser since when.
func (q BrowserQueue) busyWords(holder browserCallHolder, now time.Time) string {
	behind, holds := "", "another call holds the browser"
	if len(q.Behind) > 1 {
		behind = fmt.Sprintf(", behind at least %d calls", len(q.Behind))
	}
	if holder.CallID != "" {
		held := max(0, now.Sub(time.UnixMilli(holder.Since)))
		holds = fmt.Sprintf("call %s has held the browser for %d s", holder.CallID, int(held.Seconds()))
	}
	return fmt.Sprintf("the browser is busy: this container has one and its calls queue for it, one at a time. This call stood in the queue %d s%s and its turn did not come; %s. Nothing of this call ran: call again once that call has answered",
		int(q.Waited.Seconds()), behind, holds)
}

// waitBrowserTurn retries take every browserLockPoll until it takes the
// browser or ctx ends, reading the call file at callPath (publishBrowserCall)
// after each refused take, and answers the call's wait: how long and behind
// which calls.
func waitBrowserTurn(ctx context.Context, take func() (bool, error), callPath string) (BrowserQueue, error) {
	begun := time.Now()
	var queue BrowserQueue
	for blocked := false; ; blocked = true {
		took, err := take()
		if err != nil {
			return queue, err
		}
		if took {
			if blocked {
				queue.Waited = time.Since(begun)
			}
			return queue, nil
		}
		holder := readBrowserCall(callPath)
		queue.saw(holder.CallID)
		select {
		case <-ctx.Done():
			queue.Waited = time.Since(begun)
			return queue, fmt.Errorf("%s: %w", queue.busyWords(holder, time.Now()), ctx.Err())
		case <-time.After(browserLockPoll):
		}
	}
}
