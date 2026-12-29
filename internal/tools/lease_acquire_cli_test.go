// Tests for: internal/tools/lease_acquire_cli.go — the writer lease wire (DP-39).
package tools

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
)

func acquireCLIDeps(t *testing.T, orch http.Handler) ops.LeaseDeps {
	t.Helper()
	client := platform.NewMock().
		WithServices([]platform.ServiceStack{swarmPoolService("svc-pool", "devpool", "ACTIVE")}).
		WithServiceEnv("svc-pool", []platform.ServiceEnvVar{{Key: "API_TOKEN", Content: leaseTestToken, Sensitive: true}})
	return ops.LeaseDeps{ProjectID: "proj-1", Client: client, StateDir: t.TempDir(),
		Swarm: ops.NewSwarmFactory(&http.Client{Transport: leaseHandlerTransport{handler: orch}}),
		Env:   func(string) (string, bool) { return "", false },
	}
}

// witness: internal/tools/lease_acquire_cli.go | Reused: v.Reused, → Reused: false,
func TestAcquireLeaseAnswer_WriterCopy_ReportsIdentityAndReuse(t *testing.T) {
	t.Parallel()
	deps := acquireCLIDeps(t, &fakeOrchestrator{})
	var id string
	for _, reused := range []bool{false, true} {
		answer, code := AcquireLeaseAnswer(t.Context(), deps, "devpool", leaseTestRepo, "crew/writer", time.Time{})
		raw, err := json.Marshal(answer)
		if err != nil || code != 0 {
			t.Fatalf("exit %d, answer %s, marshal %v", code, raw, err)
		}
		stamp := acquiredAtOf(t, deps.StateDir, "devpool-3")
		if !reused {
			id = answer.Lease.ID
			decoded, err := hex.DecodeString(id)
			if err != nil || len(decoded) != 16 {
				t.Fatal("the writer did not receive a 16-byte hex lease id")
			}
		}
		want := acquiredLeaseIdentity{ID: id, Alias: "devpool-3", Pool: "devpool", Branch: "crew/writer", Repo: leaseTestRepo,
			AcquiredAt: stamp, ContainerHostname: "node-id-3.runtime.devpool.zerops"}
		var wire struct {
			Lease  acquiredLeaseIdentity `json:"lease"`
			Reused *bool                 `json:"reused"`
		}
		if err := json.Unmarshal(raw, &wire); err != nil || stamp == "" || wire.Lease != want || wire.Reused == nil || *wire.Reused != reused {
			t.Fatalf("want lease %+v, reused %t, got %s", want, reused, raw)
		}
		var fields map[string]json.RawMessage
		var lease map[string]string
		if json.Unmarshal(raw, &fields) != nil || json.Unmarshal(fields["lease"], &lease) != nil || len(fields) != 2 || len(lease) != 7 {
			t.Fatalf("unexpected fields in writer answer")
		}
		if _, err := os.Stat(filepath.Join(deps.StateDir, leaseSessionsDir)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("CLI acquire created an MCP session directory or could not check it: %v", err)
		}
	}
}

// witness: internal/tools/lease_acquire_cli.go | return r.declined → return true
// witness: internal/tools/lease_acquire_cli.go | r.Code = platform.ErrLeasePoolFull → r.Code = failure.Code
func TestAcquireLeaseAnswer_FailedAcquire_DistinguishesReservation(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		orch     http.Handler
		ssh      ops.SSHDeployer
		wantExit int
		wantCode string
	}{
		{"full pool", fullPoolOrchestrator{}, nil, 3, platform.ErrLeasePoolFull},
		{"checkout after reservation", &fakeOrchestrator{}, &leaseStubSSH{fn: func(string) ([]byte, error) {
			return nil, errors.New("checkout failed")
		}}, 1, platform.ErrSSHDeployFailed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			deps := acquireCLIDeps(t, tt.orch)
			deps.SSH = tt.ssh
			answer, exit := AcquireLeaseAnswer(t.Context(), deps, "devpool", leaseTestRepo, "crew/writer", time.Time{})
			raw, err := json.Marshal(answer)
			if exit != tt.wantExit || err != nil || strings.Contains(string(raw), leaseTestToken) || strings.Contains(string(raw), leaseTestLease) {
				t.Fatalf("unexpected exit %d, marshal error %v, or secret in answer", exit, err)
			}
			switch exit {
			case 3:
				if answer.Refused == nil || answer.Refused.Code != tt.wantCode {
					t.Fatalf("full pool refusal: %s", raw)
				}
			case 1:
				if answer.Refused != nil || answer.Error == "" || answer.LeaseReleaseFailure == nil || answer.Code != tt.wantCode {
					t.Fatalf("failure after reservation: %s", raw)
				}
			}
		})
	}
}

// witness: internal/ops/lease_group.go | case r.HolderID == "" && d.mateAcquire: → case r.HolderID != "" && d.mateAcquire:
func TestAcquireLeaseAnswer_AgentHeldKey_RefusesTakeover(t *testing.T) {
	t.Parallel()
	deps := acquireCLIDeps(t, &fakeOrchestrator{})
	for _, branch := range []string{"shared", "next"} {
		_, err := ops.LeaseAcquireGroupChange(t.Context(), deps, []string{"devpool"}, leaseTestRepo, branch)
		if err != nil {
			t.Fatal(err)
		}
		answer, code := AcquireLeaseAnswer(t.Context(), deps, "devpool", leaseTestRepo, branch, time.Time{})
		if code != 3 || answer.Refused == nil || answer.Refused.Code != platform.ErrPermissionDenied {
			t.Fatalf("unexpected takeover answer, exit %d", code)
		}
		deps.SSH = &guardSSH{}
		change, err := ops.LeaseReleaseChange(t.Context(), deps, "devpool-3", ops.LeaseReleaseBy{Branch: branch}, ops.LeaseDiscard{Asked: true})
		deps.SSH = nil
		if err != nil || len(change.Leases) != 1 {
			t.Fatalf("agent lost its lease: %v", err)
		}
	}
}

// blockedAcquireOrchestrator holds its reservation answer until release
// closes, so the acquire that called it keeps the key's lock meanwhile.
type blockedAcquireOrchestrator struct {
	*fakeOrchestrator
	entered chan struct{}
	release chan struct{}
}

func (o blockedAcquireOrchestrator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.URL.Path == "/container/acquire" {
		close(o.entered)
		<-o.release
	}
	o.fakeOrchestrator.ServeHTTP(w, r)
}

// countedAcquire counts the reservations asked of the orchestrator.
type countedAcquire struct {
	ops.SwarmAPI
	calls *atomic.Int32
}

func (c countedAcquire) Acquire(ctx context.Context, req platform.SwarmAcquireRequest) (platform.SwarmAcquired, error) {
	c.calls.Add(1)
	return c.SwarmAPI.Acquire(ctx, req)
}

// witness: internal/ops/lease_group.go | return LeaseAcquireOutcome{}, leaseKeyBusyRefusal(branch, poolNames) → return LeaseAcquireOutcome{}, err
func TestAcquireLeaseAnswer_ReservationStartPassed_RefusesReservingNothing(t *testing.T) {
	t.Parallel()
	first := blockedAcquireOrchestrator{fakeOrchestrator: &fakeOrchestrator{}, entered: make(chan struct{}), release: make(chan struct{})}
	deps := acquireCLIDeps(t, first)
	firstDone := make(chan int, 1)
	go func() {
		_, code := AcquireLeaseAnswer(t.Context(), deps, "devpool", leaseTestRepo, "crew/writer", time.Time{})
		firstDone <- code
	}()
	<-first.entered

	// A second Apply of the same builder waits for the first's key lock
	// until its latest reservation start passes, and asks for no container.
	var calls atomic.Int32
	second := deps
	inner := ops.NewSwarmFactory(&http.Client{Transport: leaseHandlerTransport{handler: &fakeOrchestrator{}}})
	second.Swarm = func(url, bearer string) ops.SwarmAPI {
		return countedAcquire{SwarmAPI: inner(url, bearer), calls: &calls}
	}
	answer, code := AcquireLeaseAnswer(t.Context(), second, "devpool", leaseTestRepo, "crew/writer", time.Now().Add(200*time.Millisecond))
	close(first.release)
	want := acquireRefusal{Code: platform.ErrAPITimeout,
		Message: "Another Apply for this builder on pool devpool is still running.", Suggestion: "Try Apply again in a minute."}
	if code != LeaseAcquireExitRefused || answer.Refused == nil || *answer.Refused != want || answer.acquiredLease != nil || calls.Load() != 0 {
		t.Fatalf("want exit 3 with %+v and no reservation asked, got exit %d, refusal %+v, error %q, %d reservations", want, code, answer.Refused, answer.Error, calls.Load())
	}
	if got := <-firstDone; got != LeaseAcquireExitHeld {
		t.Fatalf("the first Apply ended with exit %d, want 0", got)
	}
}

// sweptFullPool is a full pool whose orchestrator answers a key an earlier
// zcp's intent kept: the first ask fails, a later one answers its
// reservation of #3, which a release hands back.
type sweptFullPool struct {
	fullPoolOrchestrator
	asked atomic.Int32
}

const sweptKey = "0123456789abcdef0123456789abcde9"

func (o *sweptFullPool) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/container/acquire" && r.Header.Get(platform.SwarmIdempotencyHeader) == sweptKey:
		if o.asked.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"id":"c-3","number":3,"hostname":"node-id-3.runtime.devpool.zerops","status":"ACTIVE","serviceId":"svc-pool","lockState":"reserved","lease":"fedcba9876543210fedcba9876543210","replayed":true}`))
	case r.Method == http.MethodPost && r.URL.Path == "/container/c-3/release":
		_, _ = w.Write([]byte(`{"id":"c-3","number":3,"hostname":"node-id-3.runtime.devpool.zerops","status":"ACTIVE","lockState":"free"}`))
	default:
		o.fullPoolOrchestrator.ServeHTTP(w, r)
	}
}

// A full pool exits 3 even when the sweep in its refusal handed an earlier
// zcp's reservation back after the acquire was declined.
//
// witness: internal/tools/lease_acquire_cli.go | 	if ops.ReplayingIntent(ctx) { → 	if false {
func TestAcquireLeaseAnswer_LASweepOutcome_ASweepNeverAnswersTheAcquire(t *testing.T) {
	t.Parallel()
	orch := &sweptFullPool{}
	deps := acquireCLIDeps(t, orch)
	raw, err := json.Marshal(map[string]string{"pool": "devpool", "poolServiceId": "svc-pool", "keyLock": "lease-gone.lock", "key": sweptKey, "startedAt": "then"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(deps.StateDir, "lease-intents"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deps.StateDir, "lease-intents", "left.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	answer, exit := AcquireLeaseAnswer(t.Context(), deps, "devpool", leaseTestRepo, "crew/writer", time.Time{})

	if asked := orch.asked.Load(); asked != 2 || exit != 3 || answer.Refused == nil {
		t.Fatalf("key asked %d time(s), exit %d, refused %v: want the refusal's sweep to hand #3 back and the full pool to exit 3", asked, exit, answer.Refused != nil)
	}
}
