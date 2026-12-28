package ops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/state"
	"github.com/zeropsio/zcp/internal/state/leases"
	"github.com/zeropsio/zcp/internal/testhttp"
)

// orphanOrchestrator is a pool's orchestrator over HTTP, as the pool's
// author describes its keys: an acquire reserves the lowest free container,
// and, when it honours keys, a repeat of a key whose reservation lives
// answers that reservation; a release ends the reservation and forgets its
// key. kill, when set, ends the first acquire's caller before it answers.
type orphanOrchestrator struct {
	t      *testing.T
	honour bool

	mu       sync.Mutex
	delay    time.Duration // how long each acquire takes to answer
	kill     func()
	held     map[int64]orphanReservation // by container number
	bodies   []string                    // every acquire's body
	keys     []string                    // every acquire's key header
	released []int64
	serial   int
}

type orphanReservation struct {
	lease, key string
}

func newOrphanOrchestrator(t *testing.T, honour bool) (*orphanOrchestrator, string) {
	t.Helper()
	o := &orphanOrchestrator{t: t, honour: honour, held: map[int64]orphanReservation{}}
	srv := httptest.NewServer(http.HandlerFunc(o.serve))
	t.Cleanup(srv.Close)
	return o, srv.URL
}

func orphanContainer(n int64, reserved bool) platform.SwarmContainer {
	c := platform.SwarmContainer{ID: fmt.Sprintf("c-%d", n), Number: n, Hostname: nodeHostname(n), Status: "ACTIVE", ServiceID: "svc-pool"}
	if reserved {
		c.LockState = "reserved"
	}
	return c
}

func (o *orphanOrchestrator) serve(w http.ResponseWriter, r *http.Request) {
	o.mu.Lock()
	defer o.mu.Unlock()
	answer := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(v); err != nil {
			o.t.Errorf("encode the answer: %v", err)
		}
	}
	var id int64
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/pool":
		answer(platform.SwarmPool{MaximumContainerCount: 4})
	case r.Method == http.MethodGet && r.URL.Path == "/container":
		list := make([]platform.SwarmContainer, 0, len(o.held))
		for n := range o.held {
			list = append(list, orphanContainer(n, true))
		}
		answer(list)
	case r.Method == http.MethodPost && r.URL.Path == "/container/acquire":
		o.acquire(r, answer)
	case r.Method == http.MethodPost && sscan(r.URL.Path, "/container/c-%d/release", &id):
		if res, ok := o.held[id]; !ok || res.lease != r.Header.Get("X-Swarm-Lease") {
			w.WriteHeader(http.StatusBadRequest)
			answer(map[string]any{"error": map[string]any{"code": "containerAction", "message": "held by other"}})
			return
		}
		delete(o.held, id)
		o.released = append(o.released, id)
		answer(orphanContainer(id, false))
	case r.Method == http.MethodPost && sscan(r.URL.Path, "/container/c-%d/renew", &id):
		if res, ok := o.held[id]; !ok || res.lease != r.Header.Get("X-Swarm-Lease") {
			w.WriteHeader(http.StatusBadRequest)
			answer(map[string]any{"error": map[string]any{"code": "containerAction", "message": "unknown lease",
				"meta": []any{map[string]any{"metadata": map[string]any{"reason": platform.SwarmReasonUnknownLease}}}}})
			return
		}
		answer(orphanContainer(id, true))
	case r.Method == http.MethodGet && sscan(r.URL.Path, "/container/c-%d", &id):
		_, reserved := o.held[id]
		answer(orphanContainer(id, reserved))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// sscan is whether path is format with a container number, read into id.
func sscan(path, format string, id *int64) bool {
	n, _ := fmt.Sscanf(path, format, id)
	return n == 1 && fmt.Sprintf(format, *id) == path
}

func (o *orphanOrchestrator) acquire(r *http.Request, answer func(any)) {
	time.Sleep(o.delay)
	o.bodies = append(o.bodies, readAll(r))
	key := r.Header.Get(platform.SwarmIdempotencyHeader)
	o.keys = append(o.keys, key)
	if o.honour && key != "" {
		for n, res := range o.held {
			if res.key == key {
				answer(map[string]any{"id": fmt.Sprintf("c-%d", n), "number": n, "hostname": nodeHostname(n), "status": "ACTIVE",
					"serviceId": "svc-pool", "lockState": "reserved", "lease": res.lease, "replayed": true})
				return
			}
		}
	}
	n := int64(1)
	for o.held[n] != (orphanReservation{}) {
		n++
	}
	o.serial++
	lease := fmt.Sprintf("lease-%d-%032d", n, o.serial)
	o.held[n] = orphanReservation{lease: lease, key: key}
	if o.kill != nil {
		// zcp dies after the orchestrator reserved, before it hears back.
		kill := o.kill
		o.kill = nil
		kill()
		return
	}
	answer(map[string]any{"id": fmt.Sprintf("c-%d", n), "number": n, "hostname": nodeHostname(n), "status": "ACTIVE",
		"serviceId": "svc-pool", "lockState": "reserved", "lease": lease})
}

func readAll(r *http.Request) string {
	var b strings.Builder
	buf := make([]byte, 512)
	for {
		n, err := r.Body.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			return b.String()
		}
	}
}

// orphanDeps is a lease fixture's deps against the orchestrator at url, over
// HTTP.
func orphanDeps(t *testing.T, url, stateDir string) LeaseDeps {
	t.Helper()
	fx := newLeaseFixture(t)
	fx.deps.StateDir = stateDir
	hc := testhttp.Own(t)
	fx.deps.Swarm = func(_, token string) SwarmAPI { return platform.NewSwarmClient(url, token, hc) }
	return fx.deps
}

const orphanChildEnv = "ZCP_TEST_ORPHAN_ORCHESTRATOR"

// orphanedReservation runs an acquire in a child zcp process that the
// orchestrator kills (SIGKILL) after reserving its container, before
// answering, and returns the state directory it left and the key its
// reservation was asked under. In the child it runs the acquire and reports
// true: the test has nothing else to do there.
func orphanedReservation(t *testing.T, o *orphanOrchestrator, url string) (child bool, stateDir, key string) {
	t.Helper()
	if childURL := os.Getenv(orphanChildEnv); childURL != "" {
		deps := orphanDeps(t, childURL, os.Getenv(orphanChildEnv+"_STATE"))
		_, err := LeaseAcquire(context.Background(), deps, testPoolHost, testRepo, "orphan")
		t.Fatalf("the child's acquire returned (%v): the orchestrator should have killed it", err)
		return true, "", ""
	}
	stateDir = t.TempDir()
	cmd := exec.CommandContext(context.Background(), os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1") //nolint:gosec // G204: this test binary, run again as the child zcp
	cmd.Env = append(os.Environ(), orphanChildEnv+"="+url, orphanChildEnv+"_STATE="+stateDir)
	var childOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &childOut, &childOut
	// The orchestrator answers under o.mu: held until kill is set, no request
	// of the child is answered before, however late this goroutine runs again.
	o.mu.Lock()
	if err := cmd.Start(); err != nil {
		o.mu.Unlock()
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	exited := make(chan struct{})
	var err error
	// The handler returns only once the child is gone: a handler that
	// returned at once let net/http answer an empty 200 that a loaded child
	// read before the signal landed.
	o.kill = func() { _ = cmd.Process.Kill(); <-exited }
	o.mu.Unlock()
	err = <-waited
	close(exited)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Success() || exit.ExitCode() != -1 {
		t.Fatalf("child = %v, want it killed by a signal mid-reservation:\n%s", err, childOut.String())
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.held) != 1 || len(o.keys) != 1 || len(o.keys[0]) != 32 {
		t.Fatalf("after the kill the orchestrator holds %d reservation(s) under keys %d, want the child's one under a 32-hex key", len(o.held), len(o.keys))
	}
	if records, err := readLeaseRecords(stateDir); err != nil || len(records) != 0 {
		t.Fatalf("records = %d (%v), want none: the child died before recording", len(records), err)
	}
	return false, stateDir, o.keys[0]
}

// leaseKeyLeaked reports where key reached something zcp answers.
func leaseKeyLeaked(t *testing.T, key string, view LeaseView, err error) {
	t.Helper()
	out, mErr := json.Marshal(view)
	if mErr != nil {
		t.Fatal(mErr)
	}
	if strings.Contains(string(out), key) || (err != nil && strings.Contains(err.Error(), key)) {
		t.Errorf("the reservation's key reached the answer: %s / %v", out, err)
	}
}

// witness: internal/ops/lease_group.go | 	swept := sweepLeaseIntents(ctx, d, rp, keyLock) → 	swept := ""
// witness: internal/ops/lease_intent.go | 	got, err := rp.api.Acquire(ctx, platform.SwarmAcquireRequest{Clean: true, Key: in.Key}) → 	got, err := rp.api.Acquire(ctx, platform.SwarmAcquireRequest{Clean: true})
// witness: internal/ops/lease_group.go | 	finishLeaseIntent(intent) // the lease is recorded → 	_ = intent
func TestLeaseAcquire_LPOrphanKeyed_AKilledAcquiresReservationGoesBackByItsKey(t *testing.T) {
	t.Parallel()
	o, url := newOrphanOrchestrator(t, true)
	child, stateDir, key := orphanedReservation(t, o, url)
	if child {
		return
	}

	view, err := LeaseAcquire(context.Background(), orphanDeps(t, url, stateDir), testPoolHost, testRepo, "next")
	if err != nil {
		t.Fatalf("next acquire: %v", err)
	}

	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.released) != 1 || o.released[0] != 1 {
		t.Errorf("released = %v, want the killed acquire's container #1 handed back", o.released)
	}
	if len(o.keys) < 2 || o.keys[1] != key || strings.Contains(o.bodies[1], key) {
		t.Errorf("the sweep did not ask again under the kept key in its header alone (keys %d)", len(o.keys))
	}
	records, _ := readLeaseRecords(stateDir)
	if len(o.held) != 1 || len(records) != 1 || o.held[records[0].ContainerNumber].lease != records[0].Lease {
		t.Errorf("the orchestrator holds %d reservation(s) for %d record(s), want exactly the next acquire's", len(o.held), len(records))
	}
	if intents, _ := leases.Intents(state.At(stateDir), testPoolHost); len(intents) != 0 {
		t.Errorf("%d intent(s) left, want none", len(intents))
	}
	if !strings.Contains(view.Note, "handed back container #1") {
		t.Errorf("note = %q, want the hand-back said", view.Note)
	}
	leaseKeyLeaked(t, key, view, err)
}

// witness: internal/ops/lease_intent.go | 	if _, err := rp.api.Release(ctx, got.Container.ID, got.Lease.Secret(), false); err != nil { → 	if false {
func TestLeaseAcquire_LPOrphanUnkeyed_AnOrchestratorIgnoringKeysLeaksNothingMore(t *testing.T) {
	t.Parallel()
	o, url := newOrphanOrchestrator(t, false)
	child, stateDir, key := orphanedReservation(t, o, url)
	if child {
		return
	}

	view, err := LeaseAcquire(context.Background(), orphanDeps(t, url, stateDir), testPoolHost, testRepo, "next")
	if err != nil {
		t.Fatalf("next acquire: %v", err)
	}

	o.mu.Lock()
	defer o.mu.Unlock()
	// The killed acquire's #1 stays reserved: no key finds it on such an
	// orchestrator. The sweep's own reservation (#2) went back.
	records, _ := readLeaseRecords(stateDir)
	if len(o.released) != 1 || o.released[0] != 2 || len(o.held) != 2 || len(records) != 1 || o.held[records[0].ContainerNumber].lease != records[0].Lease {
		t.Errorf("released %v, holding %d for %d record(s): want the sweep's extra #2 handed back and only the orphan and the next lease held", o.released, len(o.held), len(records))
	}
	if intents, _ := leases.Intents(state.At(stateDir), testPoolHost); len(intents) != 0 {
		t.Errorf("%d intent(s) left, want none", len(intents))
	}
	leaseKeyLeaked(t, key, view, err)
}

// A lease its writer recorded before dying with its intent left is its
// lease: the sweep removes the intent alone.
//
// witness: internal/ops/lease_intent.go | return r.PoolServiceID == rp.svc.ID && r.ContainerID == got.Container.ID && r.Lease == got.Lease.Secret() → return false && r.ContainerID == got.Container.ID && r.Lease == got.Lease.Secret()
func TestLeaseAcquire_LPOrphanRecorded_ARecordedLeaseIsNeverHandedBack(t *testing.T) {
	t.Parallel()
	o, url := newOrphanOrchestrator(t, true)
	stateDir := t.TempDir()
	deps := orphanDeps(t, url, stateDir)
	first, err := LeaseAcquire(context.Background(), deps, testPoolHost, testRepo, "first")
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	// Its writer died between the record and removing the intent.
	o.mu.Lock()
	in := leases.Intent{Pool: testPoolHost, PoolServiceID: "svc-pool", KeyLock: "lease-gone.lock", Key: o.keys[0], StartedAt: "then"}
	o.mu.Unlock()
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "lease-intents", "left.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := LeaseAcquire(context.Background(), deps, testPoolHost, testRepo, "second"); err != nil {
		t.Fatalf("second acquire: %v", err)
	}

	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.released) != 0 || o.held[aliasNumber(t, first.Alias)].lease == "" {
		t.Errorf("released %v: the recorded lease %s was handed back", o.released, first.Alias)
	}
	if intents, _ := leases.Intents(state.At(stateDir), testPoolHost); len(intents) != 0 {
		t.Errorf("%d intent(s) left, want none", len(intents))
	}
}

// writeOrphanIntent leaves an intent for key on the test pool, its writer gone.
func writeOrphanIntent(t *testing.T, stateDir, name, key string) {
	t.Helper()
	raw, err := json.Marshal(leases.Intent{Pool: testPoolHost, PoolServiceID: "svc-pool", KeyLock: "lease-gone.lock", Key: key, StartedAt: "then"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stateDir, "lease-intents"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "lease-intents", name), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// A record naming the container the key answers under another lease (one
// lost before the killed acquire reserved the container again) keeps
// nothing of this reservation: the sweep hands it back.
//
// witness: internal/ops/lease_intent.go | return r.PoolServiceID == rp.svc.ID && r.ContainerID == got.Container.ID && r.Lease == got.Lease.Secret() → return r.PoolServiceID == rp.svc.ID && r.ContainerID == got.Container.ID
func TestLeaseAcquire_LPOrphanStale_ARecordUnderAnotherLeaseKeepsNothing(t *testing.T) {
	t.Parallel()
	o, url := newOrphanOrchestrator(t, true)
	stateDir := t.TempDir()
	deps := orphanDeps(t, url, stateDir)
	const key = "0123456789abcdef0123456789abcdef"
	o.held[1] = orphanReservation{lease: "lease-1-now", key: key}
	if err := writeLeaseRecord(stateDir, leases.Record{PoolHostname: testPoolHost, PoolServiceID: "svc-pool", ContainerID: "c-1", ContainerNumber: 1,
		ContainerHostname: nodeHostname(1), Lease: "lease-1-then", Branch: "lost", AcquiredAt: "then"}); err != nil {
		t.Fatal(err)
	}
	writeOrphanIntent(t, stateDir, "left.json", key)
	rp, err := resolvePool(t.Context(), deps, testPoolHost)
	if err != nil {
		t.Fatal(err)
	}

	note := sweepLeaseIntents(t.Context(), deps, rp, "")

	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.released) != 1 || o.released[0] != 1 || len(o.held) != 0 {
		t.Errorf("released %v, holding %d: want the reservation under the key handed back", o.released, len(o.held))
	}
	if !strings.Contains(note, "handed back container #1") {
		t.Errorf("note = %q, want the hand-back said", note)
	}
	if intents, _ := leases.Intents(state.At(stateDir), testPoolHost); len(intents) != 0 {
		t.Errorf("%d intent(s) left, want none", len(intents))
	}
}

// A sweep that outlasts the acquire's latest start (DP-39) asks no further
// intent, and the acquire reserves nothing of its own: it is refused as
// past its start, the unswept intent kept for the next sweep.
//
// witness: internal/ops/lease_intent.go | 			break // the acquire's own reservation may no longer start (DP-39) → 			_ = d
// witness: internal/ops/lease_group.go | 	if d.reservationStartPassed() { → 	if false {
func TestLeaseAcquire_LPSweepLatestStart_ASlowSweepRefusesTheAcquire(t *testing.T) {
	t.Parallel()
	o, url := newOrphanOrchestrator(t, true)
	o.delay = 800 * time.Millisecond
	stateDir := t.TempDir()
	deps := orphanDeps(t, url, stateDir)
	writeOrphanIntent(t, stateDir, "a.json", "0123456789abcdef0123456789abcde1")
	writeOrphanIntent(t, stateDir, "b.json", "0123456789abcdef0123456789abcde2")
	deps.reserveBy = time.Now().Add(500 * time.Millisecond)

	_, err := LeaseAcquire(t.Context(), deps, testPoolHost, testRepo, "late")

	var pe *platform.PlatformError
	if !errors.As(err, &pe) || !strings.Contains(pe.Message, "latest start") {
		t.Fatalf("err = %v, want the acquire refused past its latest start", err)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.keys) != 1 || len(o.held) != 0 {
		t.Errorf("%d acquire(s) asked, %d held: want the one intent swept before the latest start and nothing reserved", len(o.keys), len(o.held))
	}
	if records, _ := readLeaseRecords(stateDir); len(records) != 0 {
		t.Errorf("records = %d, want none", len(records))
	}
	if intents, _ := leases.Intents(state.At(stateDir), testPoolHost); len(intents) != 1 {
		t.Errorf("%d intent(s) left, want the unswept one", len(intents))
	}
}

func aliasNumber(t *testing.T, alias string) int64 {
	t.Helper()
	var n int64
	if _, err := fmt.Sscanf(alias, testPoolHost+"-%d", &n); err != nil {
		t.Fatalf("alias %q: %v", alias, err)
	}
	return n
}
