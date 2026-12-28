//go:build unix

package disk

import (
	"os/signal"
	"syscall"
)

const limitsFileSize = true

// limitFileSize fails every write of this process past size, as a full disk.
func limitFileSize(size uint64) error {
	signal.Ignore(syscall.SIGXFSZ)
	return syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: size, Max: size})
}
