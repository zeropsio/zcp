package ops

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/state"
	"github.com/zeropsio/zcp/internal/state/leases"
)

func writeLeaseIntent(stateDir string, rp *resolvedPool, keyLock string, now time.Time) (leases.Intent, error) {
	in, err := leases.CreateIntent(state.At(cmp.Or(stateDir, ".")), rp.svc.Name, rp.svc.ID, keyLock, now)
	var write *leases.IntentWriteError
	if errors.As(err, &write) {
		return leases.Intent{}, fmt.Errorf("write the reservation's intent: %w", write.Err)
	}
	return in, err
}

func finishLeaseIntent(in leases.Intent) {
	if err := in.Remove(); err != nil && !errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintf(os.Stderr, "[zcp] remove the reservation intent of pool %s: %v\n", in.Pool, err)
	}
}

// reservedNothing is whether an acquire's error is the orchestrator's own
// refusal, which reserves nothing; any other (no answer, an answer zcp could
// not read, a server error) may have reserved a container under the key.
func reservedNothing(err error) bool {
	var se *platform.SwarmError
	return errors.As(err, &se) && se.Status >= http.StatusBadRequest && se.Status < http.StatusInternalServerError
}

// sweepLeaseIntents resolves the intents of rp's pool whose writers are
// gone (DP-3): an intent whose key lock is free, or is held, the caller's
// own key lock. Each is asked again of the orchestrator with its key and
// start:false. A container a lease record names is the writer's lease, and
// only the intent goes; any other answer is handed back unreset, clean and
// never used, and the intent goes with it. A full pool, or a pool created
// again since, holds nothing under the key; any other failure keeps the
// intent for the next sweep. It says what it handed back. Where no key
// lock tells a writer still reserving from one gone, it sweeps nothing.
func sweepLeaseIntents(ctx context.Context, d LeaseDeps, rp *resolvedPool, held string) string {
	if !leases.KeysSupported {
		return ""
	}
	var notes []string
	dir := state.At(cmp.Or(d.StateDir, "."))
	intents, _ := leases.Intents(dir, rp.svc.Name)
	for _, in := range intents {
		if d.reservationStartPassed() {
			break // the acquire's own reservation may no longer start (DP-39)
		}
		if in.KeyLock != filepath.Base(held) {
			unlock, err := leases.TryIntentKey(dir, in)
			if err != nil {
				continue // its writer is still reserving
			}
			note := resolveLeaseIntent(ctx, d, rp, in)
			unlock()
			notes = append(notes, note)
			continue
		}
		notes = append(notes, resolveLeaseIntent(ctx, d, rp, in))
	}
	return joinNotes(notes...)
}

type intentReplayKey struct{}

// ReplayingIntent is whether ctx is the sweep's ask of an earlier
// reservation again, under its intent's key: never the outcome of the
// acquire the sweep runs in.
func ReplayingIntent(ctx context.Context) bool { return ctx.Value(intentReplayKey{}) != nil }

// resolveLeaseIntent asks the orchestrator for in's reservation again, under
// in's key lock, and settles it.
func resolveLeaseIntent(ctx context.Context, d LeaseDeps, rp *resolvedPool, in leases.Intent) string {
	if !in.Present() {
		return "" // its writer finished meanwhile
	}
	if in.PoolServiceID != rp.svc.ID {
		finishLeaseIntent(in)
		return ""
	}
	ctx, cancel := context.WithTimeout(context.WithValue(context.WithoutCancel(ctx), intentReplayKey{}, true), LeaseCallTimeout)
	defer cancel()
	got, err := rp.api.Acquire(ctx, platform.SwarmAcquireRequest{Clean: true, Key: in.Key})
	var se *platform.SwarmError
	switch {
	case errors.As(err, &se) && se.Reason == platform.SwarmReasonAllReserved:
		finishLeaseIntent(in)
		return ""
	case err != nil:
		fmt.Fprintf(os.Stderr, "[zcp] a reservation zcp never recorded on pool %s stays to resolve: %v\n", in.Pool, err)
		return ""
	}
	if got.Replayed != nil {
		fmt.Fprintf(os.Stderr, "[zcp] pool %s answered the reservation of %s as replayed=%t\n", in.Pool, in.StartedAt, *got.Replayed)
	}
	records, err := readLeaseRecords(d.StateDir)
	if err != nil {
		return ""
	}
	// The record must hold the lease answered: one naming the container under
	// another lease (lost, or released and not yet dropped) keeps nothing of
	// this reservation.
	if slices.ContainsFunc(records, func(r leases.Record) bool {
		return r.PoolServiceID == rp.svc.ID && r.ContainerID == got.Container.ID && r.Lease == got.Lease.Secret()
	}) {
		finishLeaseIntent(in)
		return ""
	}
	if _, err := rp.api.Release(ctx, got.Container.ID, got.Lease.Secret(), false); err != nil {
		fmt.Fprintf(os.Stderr, "[zcp] hand back container %s of pool %s that zcp reserved and never recorded: %v\n", got.Container.ID, in.Pool, err)
		return ""
	}
	finishLeaseIntent(in)
	return fmt.Sprintf("zcp handed back container #%d of pool %s, which a zcp reserved at %s and stopped before recording", got.Container.Number, in.Pool, in.StartedAt)
}
