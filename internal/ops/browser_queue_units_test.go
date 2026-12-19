//go:build unix

package ops

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// witness: internal/ops/browser_lock_unix.go | 				queue.Waited = time.Since(begun) → 				queue.Waited = 0
func TestBrowserQueue_BQWait_AQueuedCallSaysItsWaitAndWhoItWaitedBehind(t *testing.T) {
	dir := t.TempDir()
	lock, call := filepath.Join(dir, "lock"), filepath.Join(dir, "default.call")
	defer OverrideBrowserRunnerForTest(&lockingRunner{lock: lock, call: call})()
	synctest.Test(t, func(t *testing.T) {
		alone, err := BrowserBatch(context.Background(), BrowserBatchInput{URL: "https://example.com"})
		if err != nil {
			t.Fatalf("uncontended call: %v", err)
		}
		if alone.QueuedMs != 0 || alone.QueuedBehind != nil {
			t.Errorf("a call that took the browser at once: queuedMs %d, queuedBehind %v, want neither", alone.QueuedMs, alone.QueuedBehind)
		}

		unlock, _, err := waitBrowserLock(context.Background(), lock, call)
		if err != nil {
			t.Fatal(err)
		}
		withdraw, err := publishBrowserCall(call, BrowserCall{ID: "toolu_first", Client: "claude-code"}, "", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		queued := make(chan *BrowserBatchResult, 1)
		go func() {
			r, err := BrowserBatch(context.Background(), BrowserBatchInput{URL: "https://second.example.com"})
			if err != nil {
				t.Errorf("queued call: %v", err)
			}
			queued <- r
		}()
		// The holder lets go between two of the waiter's retries.
		const held = 3*time.Second + browserLockPoll/2
		time.Sleep(held)
		withdraw()
		unlock()
		r := <-queued
		if r == nil {
			return
		}
		if lo, hi := held.Milliseconds(), (held + browserLockPoll).Milliseconds(); r.QueuedMs < lo || r.QueuedMs > hi {
			t.Errorf("queuedMs = %d, want the %d-%d ms the call waited", r.QueuedMs, lo, hi)
		}
		if !slices.Equal(r.QueuedBehind, []string{"toolu_first"}) {
			t.Errorf("queuedBehind = %v, want [toolu_first]", r.QueuedBehind)
		}
	})
}
