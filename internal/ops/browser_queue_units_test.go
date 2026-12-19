package ops

import (
	"context"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// queueRunner answers the turn its queue says, as the production runner does
// once its lock wait ends.
type queueRunner struct {
	queue BrowserQueue
}

func (*queueRunner) LookPath() (string, error) { return "/fake/agent-browser", nil }

func (q *queueRunner) Acquire(context.Context, string) (BrowserTurn, error) {
	return BrowserTurn{Release: func(bool) (string, error) { return "", nil }, Queue: q.queue}, nil
}

func (*queueRunner) Run(context.Context, string, time.Duration, []bool) (string, string, bool, error) {
	return `[]`, "", false, nil
}

// witness: internal/ops/browser_queue.go | 		queue.saw(readBrowserCallID(callPath)) → 		queue.saw("")
func TestBrowserQueue_BQWait_AQueuedCallSaysItsWaitAndWhoItWaitedBehind(t *testing.T) {
	call := filepath.Join(t.TempDir(), "default.call")
	synctest.Test(t, func(t *testing.T) {
		alone, err := waitBrowserTurn(context.Background(), func() (bool, error) { return true, nil }, call)
		if err != nil || alone.Waited != 0 || alone.Behind != nil {
			t.Errorf("a call that took the browser at once: %+v, %v; want no wait", alone, err)
		}

		var held atomic.Bool
		held.Store(true)
		withdraw, err := publishBrowserCall(call, BrowserCall{ID: "toolu_first", Client: "claude-code"}, "", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		got := make(chan BrowserQueue, 1)
		go func() {
			q, err := waitBrowserTurn(context.Background(), func() (bool, error) { return !held.Load(), nil }, call)
			if err != nil {
				t.Errorf("queued call: %v", err)
			}
			got <- q
		}()
		// The holder lets go between two of the waiter's retries.
		const holding = 3*time.Second + browserLockPoll/2
		time.Sleep(holding)
		withdraw()
		held.Store(false)
		q := <-got
		if q.Waited < holding || q.Waited > holding+browserLockPoll {
			t.Errorf("waited %v, want the %v the call waited", q.Waited, holding)
		}
		if !slices.Equal(q.Behind, []string{"toolu_first"}) {
			t.Errorf("behind %v, want [toolu_first]", q.Behind)
		}

		defer OverrideBrowserRunnerForTest(&queueRunner{queue: q})()
		r, err := BrowserBatch(context.Background(), BrowserBatchInput{URL: "https://example.com"})
		if err != nil {
			t.Fatal(err)
		}
		if r.QueuedMs != q.Waited.Milliseconds() || !slices.Equal(r.QueuedBehind, q.Behind) {
			t.Errorf("result queuedMs %d, queuedBehind %v; want %d, %v", r.QueuedMs, r.QueuedBehind, q.Waited.Milliseconds(), q.Behind)
		}
	})
}
