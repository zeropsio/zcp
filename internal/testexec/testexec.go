// Package testexec owns how a test writes a file it then runs.
package testexec

import (
	"os"
	"syscall"
)

// WriteFile writes an executable (a stub, a hook, a fake binary) that a test
// runs, holding syscall.ForkLock while the file is open for writing. A child
// forked meanwhile by a parallel test would inherit that descriptor until its
// own exec, and while it holds it every exec of the file fails with ETXTBSY
// ("Text file busy"): CI run 50506480946 stopped release v9.544.0 on it.
// Every test writes its executables here (TX-ONEWRITER).
func WriteFile(path string, data []byte, perm os.FileMode) error {
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()
	return os.WriteFile(path, data, perm)
}
