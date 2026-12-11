//go:build linux || darwin

package devsup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// runLockFile in the state dir is held by the one zcp-devsup that runs on it.
const runLockFile = "run.lock"

// HoldStateDir takes the state dir's run lock for the life of the process, before
// the supervisor reads the state an earlier instance left: one zcp-devsup runs on a
// state dir at a time, by construction (RL-ONE). A second instance calls waiting
// once and blocks until the first exits, then runs; the kernel drops the lock with
// its holder's last descriptor, so a killed supervisor never leaves it held.
//
// The second is zenv's: in a pool container the platform created, zenv reruns
// run.start about 3 s after a supervisor exits, and a lease's binary swap ends
// run.start's supervisor and starts its own in that gap (docs/spec-workflows.md
// DP-13). Exiting instead of waiting made zenv rerun it every 3 s for as long as
// zcp's supervisor lived.
func HoldStateDir(dir string, waiting func()) (release func(), err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("devsup state dir: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, runLockFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("run lock: %w", err)
	}
	fd := int(f.Fd())
	err = flock(fd, unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		if waiting != nil {
			waiting()
		}
		err = flock(fd, unix.LOCK_EX)
	}
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("run lock: %w", err)
	}
	return func() { _ = f.Close() }, nil
}

func flock(fd, how int) error {
	for {
		if err := unix.Flock(fd, how); !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}
