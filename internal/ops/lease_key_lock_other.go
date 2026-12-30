//go:build !unix

package ops

import (
	"context"
	"errors"
	"time"
)

// leaseKeyLocksHeld is false: no lock here is ever held.
const leaseKeyLocksHeld = false

// diskFree is never asked: no save is made without a lock.
func diskFree(string) (int64, error) { return 0, errors.ErrUnsupported }

// lockLeaseKey is a no-op on non-Unix platforms, like the alias lock: a lease
// needs the container side (sudo, sshfs) only Unix has.
func lockLeaseKey(context.Context, string) (func(), error) {
	return func() {}, nil
}

func lockKey(context.Context, string, string, func()) (func(), error) {
	return func() {}, nil
}

// lockLeaseFileWithin is a no-op on non-Unix platforms, like lockLeaseKey.
func lockLeaseFileWithin(string, time.Duration) (func(), error) {
	return func() {}, nil
}
