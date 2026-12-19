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

// holderWords names the call the queue last saw holding the browser.
func (q BrowserQueue) holderWords() string {
	if len(q.Behind) == 0 {
		return "another call"
	}
	return "call " + q.Behind[len(q.Behind)-1]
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
		queue.saw(readBrowserCallID(callPath))
		select {
		case <-ctx.Done():
			queue.Waited = time.Since(begun)
			return queue, fmt.Errorf("the browser is busy with %s for longer than this call can wait: %w", queue.holderWords(), ctx.Err())
		case <-time.After(browserLockPoll):
		}
	}
}
