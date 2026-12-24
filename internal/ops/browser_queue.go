package ops

import (
	"context"
	"fmt"
	"slices"
	"time"
)

// browserLockPoll is how often a waiting call retries the browser lock.
const browserLockPoll = 50 * time.Millisecond

// browserQueueLimit is how long a call waits for its turn: as long as the
// longest call can hold the browser.
const browserQueueLimit = browserMaxTimeout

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
	return fmt.Sprintf("the browser is busy: this container has one browser, and it runs one call at a time. This call waited in the queue %d s%s, and %s. Nothing of this call ran. Call again after that call ends",
		int(q.Waited.Seconds()), behind, holds)
}

// waitBrowserTurn retries take every browserLockPoll until it takes the
// browser, limit passes or ctx ends, reading the call file at callPath
// (publishBrowserCall) after each refused take, and answers the call's wait:
// how long and behind which calls.
func waitBrowserTurn(ctx context.Context, limit time.Duration, take func() (bool, error), callPath string) (BrowserQueue, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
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
