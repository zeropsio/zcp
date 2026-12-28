package disk

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// ErrHeld is the answer of a lock another holder kept past the wait.
var ErrHeld = errors.New("the lock was still held")

// Always waits for a lock until its holder lets go or the context ends.
const Always time.Duration = -1

// Lock is how a lock file is made and waited for. The kernel frees it with its
// holder's process. Two takes in one process wait for each other as well.
type Lock struct {
	// Dir is the mode of the folders made for it, 0 when none is made.
	Dir fs.FileMode
	// File is the mode of the lock file.
	File fs.FileMode
	// For is how long a taken lock is waited for: 0 asks once.
	For time.Duration
	// Every is the time between two asks. 0 with Always lets the kernel wake
	// the waiter, and then ctx does not end the wait.
	Every time.Duration
	// Shared lets other shared holders in beside this one.
	Shared bool
	// Waits is called once when the lock is found taken.
	Waits func()
}

// Take holds the lock file name until release. The wait ends with ctx.
func Take(ctx context.Context, d Dir, name string, l Lock) (release func(), err error) {
	return take(ctx.Done(), ctx.Err, d, name, l)
}

// TakeWithin is Take that waits its l.For whatever becomes of the caller's
// context: for a lock its holders keep only to read or write one small file.
func TakeWithin(d Dir, name string, l Lock) (release func(), err error) {
	return take(nil, nil, d, name, l)
}

func take(done <-chan struct{}, ended func() error, d Dir, name string, l Lock) (release func(), err error) {
	path, err := at(d, name)
	if err != nil {
		return nil, err
	}
	if l.Dir != 0 {
		if err := os.MkdirAll(filepath.Dir(path), l.Dir); err != nil {
			return nil, fmt.Errorf("create %s: %w", filepath.Dir(path), err)
		}
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, l.File)
	if err != nil {
		return nil, fmt.Errorf("open lock: %w", err)
	}
	if err := wait(done, ended, f, l); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		unlock(f)
		_ = f.Close()
	}, nil
}

func wait(done <-chan struct{}, ended func() error, f *os.File, l Lock) error {
	deadline := time.Now().Add(l.For)
	for first := true; ; first = false {
		held, err := tryLock(f, l.Shared)
		if err != nil {
			return fmt.Errorf("take lock: %w", err)
		}
		if held {
			return nil
		}
		if first && l.Waits != nil {
			l.Waits()
		}
		if l.For == Always && l.Every == 0 {
			if err := lock(f, l.Shared); err != nil {
				return fmt.Errorf("take lock: %w", err)
			}
			return nil
		}
		pause := l.Every
		if l.For != Always {
			left := time.Until(deadline)
			if left <= 0 {
				return fmt.Errorf("%w after %s", ErrHeld, l.For)
			}
			pause = min(pause, left)
		}
		select {
		case <-done:
			return ended()
		case <-time.After(pause):
		}
	}
}
