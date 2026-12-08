//go:build unix

package hq

import (
	"os"

	"golang.org/x/sys/unix"
)

func lockMateState(f *os.File) error {
	unix.CloseOnExec(int(f.Fd()))
	return unix.Flock(int(f.Fd()), unix.LOCK_EX)
}
