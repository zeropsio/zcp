//go:build unix

package ops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// browserLockPoll is how often a waiting call retries the browser lock.
	browserLockPoll = 50 * time.Millisecond
	// browserWalkShare: a waiting call gives up while 1/browserWalkShare of
	// its time is left (20 s of the default 120 s). One that got the browser
	// with less would be cut mid-walk and recycle the browser every call
	// shares, so it answers busy without touching it.
	browserWalkShare = 6
)

// waitBrowserLock takes the exclusive lock at path, waiting until ctx ends
// or only its walk's share of the time is left. flock is per open file, so
// it serialises calls in one process and across processes alike, and the
// kernel drops it when its holder dies. While it waits it reads the call
// file at callPath (publishBrowserCall) on every retry, and it answers its
// wait: how long and behind which calls.
func waitBrowserLock(ctx context.Context, path, callPath string) (func(), BrowserQueue, error) {
	begun := time.Now()
	var queue BrowserQueue
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline.Add(-time.Until(deadline)/browserWalkShare))
		defer cancel()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, queue, fmt.Errorf("browser lock directory: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, queue, fmt.Errorf("browser lock: %w", err)
	}
	blocked := false
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			if blocked {
				queue.Waited = time.Since(begun)
			}
			return func() { _ = f.Close() }, queue, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			_ = f.Close()
			return nil, queue, fmt.Errorf("browser lock: %w", err)
		}
		blocked = true
		queue.saw(readBrowserCallID(callPath))
		select {
		case <-ctx.Done():
			_ = f.Close()
			queue.Waited = time.Since(begun)
			return nil, queue, fmt.Errorf("the browser is busy with %s for longer than this call can wait: %w", queue.holderWords(), ctx.Err())
		case <-time.After(browserLockPoll):
		}
	}
}
