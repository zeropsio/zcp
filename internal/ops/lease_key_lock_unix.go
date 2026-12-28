//go:build unix

package ops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// leaseKeyLockPoll is how often an acquire waiting for a key's lock tries it
// again.
const leaseKeyLockPoll = 50 * time.Millisecond

func lockLeaseKey(ctx context.Context, path string) (func(), error) {
	return lockKey(ctx, path, "lease", nil)
}

func lockKey(ctx context.Context, path, kind string, onWait func()) (func(), error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open %s lock: %w", kind, err)
	}
	waiting := false
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return func() {
				_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
				_ = f.Close()
			}, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			_ = f.Close()
			return nil, fmt.Errorf("take %s lock: %w", kind, err)
		}
		if !waiting && onWait != nil {
			onWait()
			waiting = true
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, fmt.Errorf("wait for %s lock: %w", kind, ctx.Err())
		case <-time.After(leaseKeyLockPoll):
		}
	}
}
