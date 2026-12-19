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

// browserWalkShare: a waiting call gives up while 1/browserWalkShare of its
// time is left (20 s of the default 120 s). One that got the browser with
// less would be cut mid-walk and recycle the browser every call shares, so
// it answers busy without touching it.
const browserWalkShare = 6

// waitBrowserLock takes the exclusive lock at path, waiting until ctx ends
// or only its walk's share of the time is left, and answers the call's wait
// (waitBrowserTurn). flock is per open file, so it serialises calls in one
// process and across processes alike, and the kernel drops it when its
// holder dies.
func waitBrowserLock(ctx context.Context, path, callPath string) (func(), BrowserQueue, error) {
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline.Add(-time.Until(deadline)/browserWalkShare))
		defer cancel()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, BrowserQueue{}, fmt.Errorf("browser lock directory: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, BrowserQueue{}, fmt.Errorf("browser lock: %w", err)
	}
	queue, err := waitBrowserTurn(ctx, func() (bool, error) {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		switch {
		case err == nil:
			return true, nil
		case errors.Is(err, unix.EWOULDBLOCK):
			return false, nil
		default:
			return false, fmt.Errorf("browser lock: %w", err)
		}
	}, callPath)
	if err != nil {
		_ = f.Close()
		return nil, queue, err
	}
	return func() { _ = f.Close() }, queue, nil
}
