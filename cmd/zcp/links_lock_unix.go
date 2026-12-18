//go:build unix

package main

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// tryLockLinksDir takes an exclusive flock on the checkout's .zcp folder without waiting;
// ok=false with no error is a lock another writer holds.
func tryLockLinksDir(f *os.File) (bool, error) {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, unix.EWOULDBLOCK) {
		return false, nil
	}
	return false, err
}

// unlockLinksDir releases the folder's lock itself rather than leaving it to the close: flock
// belongs to the open file description, which a process forked meanwhile (any exec of this
// process, until its exec closes the copy) still holds, so a close alone can keep the lock.
// Its error is not read: the close that follows ends the lock in any case.
func unlockLinksDir(f *os.File) { _ = unix.Flock(int(f.Fd()), unix.LOCK_UN) }
