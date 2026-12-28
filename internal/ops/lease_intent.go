package ops

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/state/leases"
)

// leaseIntentsDir holds the intents of reservations in flight, under the
// state directory.
const leaseIntentsDir = "lease-intents"

// leaseIntent is one reservation in flight (DP-3): written, mode 0600, under
// the key lock of its acquire before the orchestrator is asked, and removed
// once the lease is recorded or its container handed back. One its writer
// left behind is a reservation whose zcp died between the orchestrator
// reserving and zcp recording it; the sweep (sweepLeaseIntents) finds that
// reservation again by its key. Key is as secret as a lease: it is kept here
// and sent in its header alone.
type leaseIntent struct {
	Pool          string `json:"pool"`
	PoolServiceID string `json:"poolServiceId"`
	// KeyLock is the base name of the key lock its writer held while the
	// reservation was in flight: free again, the writer is gone.
	KeyLock   string `json:"keyLock"`
	Key       string `json:"key"`
	StartedAt string `json:"startedAt"`

	path string
}

// writeLeaseIntent writes the intent of a reservation on rp under keyLock,
// with a fresh key of 128 random bits, before the reservation is asked.
func writeLeaseIntent(stateDir string, rp *resolvedPool, keyLock string, now time.Time) (leaseIntent, error) {
	var key, name [16]byte
	if _, err := rand.Read(key[:]); err != nil {
		return leaseIntent{}, fmt.Errorf("make a reservation key: %w", err)
	}
	if _, err := rand.Read(name[:8]); err != nil {
		return leaseIntent{}, fmt.Errorf("name the reservation's intent: %w", err)
	}
	in := leaseIntent{Pool: rp.svc.Name, PoolServiceID: rp.svc.ID, KeyLock: filepath.Base(keyLock),
		Key: hex.EncodeToString(key[:]), StartedAt: now.UTC().Format(time.RFC3339Nano)}
	dir := filepath.Join(stateDir, leaseIntentsDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return leaseIntent{}, fmt.Errorf("create %s: %w", dir, err)
	}
	data, err := json.Marshal(in)
	if err != nil {
		return leaseIntent{}, fmt.Errorf("encode the reservation's intent: %w", err)
	}
	in.path = filepath.Join(dir, hex.EncodeToString(name[:8])+".json")
	f, err := os.OpenFile(in.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return leaseIntent{}, fmt.Errorf("write the reservation's intent: %w", err)
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(in.path)
		return leaseIntent{}, fmt.Errorf("write the reservation's intent: %w", err)
	}
	return in, nil
}

// done removes the intent: its reservation is recorded, handed back, or was
// never made.
func (in leaseIntent) done() {
	if err := os.Remove(in.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(os.Stderr, "[zcp] remove the reservation intent of pool %s: %v\n", in.Pool, err)
	}
}

// readLeaseIntents is every intent of pool in the state directory; one that
// cannot be read is left alone.
func readLeaseIntents(stateDir, pool string) []leaseIntent {
	dir := filepath.Join(stateDir, leaseIntentsDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []leaseIntent
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		in, ok := readLeaseIntent(filepath.Join(dir, e.Name()))
		if ok && in.Pool == pool {
			out = append(out, in)
		}
	}
	return out
}

func readLeaseIntent(path string) (leaseIntent, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return leaseIntent{}, false
	}
	var in leaseIntent
	if json.Unmarshal(raw, &in) != nil || in.Key == "" {
		return leaseIntent{}, false
	}
	in.path = path
	return in, true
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
	if !leaseKeyLocksHeld {
		return ""
	}
	var notes []string
	for _, in := range readLeaseIntents(d.StateDir, rp.svc.Name) {
		if d.reservationStartPassed() {
			break // the acquire's own reservation may no longer start (DP-39)
		}
		if in.KeyLock != filepath.Base(held) {
			unlock, err := lockLeaseFileWithin(filepath.Join(d.StateDir, leaseLocksDir, in.KeyLock), 0)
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
func resolveLeaseIntent(ctx context.Context, d LeaseDeps, rp *resolvedPool, in leaseIntent) string {
	if _, ok := readLeaseIntent(in.path); !ok {
		return "" // its writer finished meanwhile
	}
	if in.PoolServiceID != rp.svc.ID {
		in.done()
		return ""
	}
	ctx, cancel := context.WithTimeout(context.WithValue(context.WithoutCancel(ctx), intentReplayKey{}, true), LeaseCallTimeout)
	defer cancel()
	got, err := rp.api.Acquire(ctx, platform.SwarmAcquireRequest{Clean: true, Key: in.Key})
	var se *platform.SwarmError
	switch {
	case errors.As(err, &se) && se.Reason == platform.SwarmReasonAllReserved:
		in.done()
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
		in.done()
		return ""
	}
	if _, err := rp.api.Release(ctx, got.Container.ID, got.Lease.Secret(), false); err != nil {
		fmt.Fprintf(os.Stderr, "[zcp] hand back container %s of pool %s that zcp reserved and never recorded: %v\n", got.Container.ID, in.Pool, err)
		return ""
	}
	in.done()
	return fmt.Sprintf("zcp handed back container #%d of pool %s, which a zcp reserved at %s and stopped before recording", got.Container.Number, in.Pool, in.StartedAt)
}
