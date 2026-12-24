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

// waitBrowserLock takes the exclusive lock at path, waiting at most limit,
// and answers the call's wait (waitBrowserTurn). flock is per open file, so it serialises calls in one
// process and across processes alike, and the kernel drops it when its
// holder dies.
func waitBrowserLock(ctx context.Context, limit time.Duration, path, callPath string) (func(), BrowserQueue, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, BrowserQueue{}, fmt.Errorf("browser lock directory: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, BrowserQueue{}, fmt.Errorf("browser lock: %w", err)
	}
	queue, err := waitBrowserTurn(ctx, limit, func() (bool, error) {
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
