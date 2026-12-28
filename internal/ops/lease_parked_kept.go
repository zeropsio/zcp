package ops

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/state/leases"
)

// parkedKeptFor is how long the refusal of a release nobody pressed stands for
// a parked copy without starting it again. Within it a stopped container's
// disk changes only through an unpark, which forgets the refusal in this
// process; one another process unparked and parked again is read once it is
// over.
const parkedKeptFor = 6 * time.Hour

// parkedCopy is a parked lease as a release at head read it.
type parkedCopy struct{ stateDir, alias, containerID, acquiredAt, head string }

// parkedRefusal is why the release that started the copy left it held; err is
// nil for a copy that was clean but not at the settled head.
type parkedRefusal struct {
	at  time.Time
	err error
}

// parkedKept holds the refusals of this process. Losing them costs one start
// per copy.
var parkedKept = struct {
	sync.Mutex
	copies map[parkedCopy]parkedRefusal
}{copies: map[parkedCopy]parkedRefusal{}}

func parkedCopyOf(d LeaseDeps, rec leases.Record, head string) parkedCopy {
	return parkedCopy{stateDir: d.StateDir, alias: rec.Alias(), containerID: rec.ContainerID, acquiredAt: rec.AcquiredAt, head: head}
}

// keptWhileParked is the refusal a release at head had from a member that is
// still parked, so starting it would read the same.
func keptWhileParked(d LeaseDeps, members []*releaseMember, head string) (parkedRefusal, bool) {
	parkedKept.Lock()
	defer parkedKept.Unlock()
	for _, m := range members {
		if m.verdict.own != leaseOurs || m.verdict.container.Status != platform.SwarmContainerStopped {
			continue
		}
		if kept, ok := parkedKept.copies[parkedCopyOf(d, m.rec, head)]; ok && d.now().Sub(kept.at) < parkedKeptFor {
			return kept, true
		}
	}
	return parkedRefusal{}, false
}

// keepParked remembers the refusal cause for each copy the release started and
// read that itself holds the branch back.
func keepParked(ctx context.Context, d LeaseDeps, members []*releaseMember, head string, moved bool, cause error) {
	if !slices.ContainsFunc(members, func(m *releaseMember) bool { return m.wake.started }) {
		return
	}
	err := unsavedRefusal(ctx, d, members, cause)
	parkedKept.Lock()
	defer parkedKept.Unlock()
	for _, m := range members {
		holds := m.work.any() || moved && !m.settled
		if m.wake.started && m.err == nil && m.guard.lost == "" && holds {
			parkedKept.copies[parkedCopyOf(d, m.rec, head)] = parkedRefusal{at: d.now(), err: err}
		}
	}
}

// forgetParked drops what was kept of the lease's copy.
func forgetParked(d LeaseDeps, rec leases.Record) {
	parkedKept.Lock()
	defer parkedKept.Unlock()
	for key := range parkedKept.copies {
		if key == parkedCopyOf(d, rec, key.head) {
			delete(parkedKept.copies, key)
		}
	}
}
