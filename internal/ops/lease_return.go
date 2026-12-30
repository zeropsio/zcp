package ops

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

func setLeaseReturn(stateDir string, rec leaseRecord, at string) error {
	unlock, err := lockLeaseRecord(stateDir, rec.alias())
	if err != nil {
		return fmt.Errorf("lock return of %s: %w", rec.alias(), err)
	}
	defer unlock()
	current, found, kept := leaseRecordToKeep(stateDir, rec)
	if !found || kept != "" {
		return fmt.Errorf("cannot record the return of %s because its record is missing, unreadable or belongs to another lease", rec.alias())
	}
	if current.ReturningAt == at {
		return nil
	}
	if current.ReturningAt != rec.ReturningAt {
		return fmt.Errorf("another call changed the return of %s", rec.alias())
	}
	current.ReturningAt = at
	if err := writeLeaseRecordLocked(stateDir, current); err != nil {
		return fmt.Errorf("record the return of %s: %w", rec.alias(), err)
	}
	return nil
}

func (rec leaseRecord) keyPath(stateDir string) string {
	return leaseKeyLockPath(stateDir, recordRepo(rec), recordBranch(rec), rec.PoolHostname)
}

// A status read during a reset can still see the reservation. Only after
// the returning call lets go of its key can that read clear the intention.
func (d LeaseDeps) resumeHolding(rec leaseRecord) error {
	path := rec.keyPath(d.StateDir)
	if d.heldKey != path {
		unlock, err := lockLeaseFileWithin(path, 0)
		if err != nil {
			return fmt.Errorf("cannot resume %s while its release may still be running: %w", rec.alias(), err)
		}
		defer unlock()
	}
	return setLeaseReturn(d.StateDir, rec, "")
}

type leaseReturn struct {
	refused error
	lost    string
}

// A refusal permits a fallback. An unanswered request permits one only
// after the orchestrator confirms that the lease still holds the container.
func returnHeld(ctx context.Context, d LeaseDeps, rp *resolvedPool, rec leaseRecord, send func() error) (leaseReturn, error) {
	at := time.Now().UTC().Format(time.RFC3339Nano)
	rec.ReturningAt = ""
	if err := setLeaseReturn(d.StateDir, rec, at); err != nil {
		return leaseReturn{}, err
	}
	rec.ReturningAt = at
	before := d.kept.sending()
	err := send()
	if err == nil {
		return leaseReturn{}, nil
	}
	var se *platform.SwarmError
	if !errors.As(err, &se) || se.Status >= http.StatusInternalServerError || se.Status == http.StatusRequestTimeout {
		d.heldKey = rec.keyPath(d.StateDir)
		switch v := readLeaseOwnership(ctx, d, rec); {
		case v.own.lost():
			return leaseReturn{lost: v.why}, nil
		case v.own == leaseUnverified:
			return leaseReturn{}, fmt.Errorf("the return of %s is unconfirmed: %w", rec.alias(), v.err)
		default:
			return leaseReturn{refused: err}, nil
		}
	}
	if changedNothing(err) {
		d.kept.is(before)
	}
	lost := se.Reason == platform.SwarmReasonUnknownLease || se.Reason == platform.SwarmReasonContainerNotFound
	if clearErr := setLeaseReturn(d.StateDir, rec, ""); clearErr != nil {
		return leaseReturn{}, clearErr
	}
	if lost {
		return leaseReturn{lost: "the orchestrator no longer held this container for this lease"}, nil
	}
	rec.ReturningAt = ""
	switch v, held := heldByOtherAsked(ctx, d, rp, rec, err); {
	case held && v.own.lost():
		return leaseReturn{lost: v.why}, nil
	case held && v.own == leaseUnverified:
		return leaseReturn{}, heldByOtherUnverifiedRefusal(rec.alias(), "released", v)
	case held:
		d.kept.is(before)
	}
	return leaseReturn{refused: err}, nil
}

func deleteHeld(ctx context.Context, d LeaseDeps, rp *resolvedPool, rec leaseRecord) (leaseReturn, error) {
	return returnHeld(ctx, d, rp, rec, func() error { return rp.api.Delete(ctx, rec.ContainerID, rec.Lease) })
}
