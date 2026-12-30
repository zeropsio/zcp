// Tests for the Mate's lease release wire (DP-35 and DP-40).
package tools

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/testhttp"
)

// writeLeaseSession records pid as a session that acquired (reused false) or
// reused alias, acquired at acquiredAt, the way an acquire records its own.
func writeLeaseSession(t *testing.T, stateDir, alias, acquiredAt string, pid int, reused bool) {
	t.Helper()
	dir := filepath.Join(stateDir, leaseSessionsDir, alias)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(leaseSession{AcquiredAt: acquiredAt, PID: pid, At: acquiredAt, Reused: reused})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(pid)+".json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// acquiredAtOf is alias's acquire time as zcp's records keep it.
func acquiredAtOf(t *testing.T, stateDir, alias string) string {
	t.Helper()
	info, ok, err := ops.LeaseTarget(stateDir, alias)
	if err != nil || !ok {
		t.Fatalf("lease %s: %v, %v", alias, ok, err)
	}
	return info.AcquiredAt
}

// witness: internal/tools/lease_release_cli.go | return n == 0 → return n <= 1
func TestLeaseRelease_LRSharing_RefusesOnlyTheSharedHolding(t *testing.T) {
	t.Parallel()
	const acquiredAt = "2026-10-23T18:00:00Z"
	const shared = "hqpool-3"
	const other = "webpool-7"
	const repo = "https://git.example.com/team/repo"
	dir := t.TempDir()
	writeContractLeaseRecord(t, dir, "hqpool", "svc-hqpool", "c-3", 3, "feature", repo, "", nil)
	writeContractLeaseRecord(t, dir, "webpool", "svc-webpool", "c-7", 7, "feature", repo, "", nil)
	writeLeaseSession(t, dir, shared, acquiredAt, 4242, true)
	// Both pools are gone from the project. An otherwise releasable lease is
	// reported lost and its record is dropped without reaching a container.
	deps := ops.LeaseDeps{Client: platform.NewMock(), ProjectID: "proj-1", StateDir: dir}
	alive := func(pid int, _ string) bool { return pid == 4242 }

	answer, code := releaseLeaseIDAnswer(t.Context(), deps, shared+"/"+acquiredAt, alive)
	if code != LeaseReleaseExitRefused || len(answer.Refused) != 1 || answer.Refused[0].Lease != shared ||
		answer.Refused[0].InUse == nil || answer.Refused[0].InUse.Sessions != 1 {
		t.Errorf("shared release exit %d (%s), want refusal for %s with 1 live session", code, answer.Error, shared)
	}
	answer, code = releaseLeaseIDAnswer(t.Context(), deps, other+"/"+acquiredAt, alive)
	if code != LeaseReleaseExitReleased || len(answer.Released) != 1 || answer.Released[0].Lease != other ||
		answer.Released[0].Outcome != ops.LeaseOutcomeLost {
		t.Errorf("other release exit %d (%s), want only %s reported lost", code, answer.Error, other)
	}
	if left := leaseRecordsLeft(t, dir); !slices.Equal(left, []string{shared}) {
		t.Errorf("remaining leases %v, want only %s", left, shared)
	}
}

// TestLeaseReleaseAnswer_Contract: `zcp lease release --json` answers, by its
// exit code, one of three shapes — released (every lease the call released,
// by alias, with what became of its container), refused (each lease that
// keeps the branch: its unsaved files and commits, or how many other live
// sessions share it) or an error — and a branch zcp holds no lease of fails
// saying so (exit 1), never an empty success.
func TestLeaseReleaseAnswer_Contract(t *testing.T) {
	t.Parallel()
	alive := func(pid int, _ string) bool { return pid == 4242 }
	tests := []struct {
		name     string
		files    map[string]string
		sessions func(t *testing.T, stateDir string)
		branch   string
		repo     string
		wantCode int
		wantJSON string
		wantLeft []string
	}{
		{
			name: "clean", branch: "feat-x", wantCode: LeaseReleaseExitReleased,
			wantJSON: `{"released":[{"lease":"hqpool-3","outcome":"kept-warm"},{"lease":"webpool-7","outcome":"kept-warm"}]}`,
		},
		{
			name: "nothing held of the branch", branch: "gone-already", wantCode: LeaseReleaseExitFailed,
			wantLeft: []string{"hqpool-3", "webpool-7"},
		},
		{
			name: "uncommitted files in one", branch: "feat-x", files: map[string]string{"webpool-7": "?? notes.txt\n M src/app.ts\n"},
			wantCode: LeaseReleaseExitRefused,
			wantJSON: `{"refused":[{"lease":"webpool-7","unsaved":{"files":["?? notes.txt"," M src/app.ts"],"commits":[]}}]}`,
			wantLeft: []string{"hqpool-3", "webpool-7"},
		},
		{
			name: "another live session reused one", branch: "feat-x",
			sessions: func(t *testing.T, stateDir string) {
				t.Helper()
				writeLeaseSession(t, stateDir, "hqpool-3", acquiredAtOf(t, stateDir, "hqpool-3"), 4242, true)
			},
			wantCode: LeaseReleaseExitRefused,
			wantJSON: `{"refused":[{"lease":"hqpool-3","inUse":{"sessions":1}}]}`,
			wantLeft: []string{"hqpool-3", "webpool-7"},
		},
		{
			name: "the session that reused it has ended", branch: "feat-x",
			sessions: func(t *testing.T, stateDir string) {
				t.Helper()
				writeLeaseSession(t, stateDir, "webpool-7", acquiredAtOf(t, stateDir, "webpool-7"), 4343, true)
			},
			wantCode: LeaseReleaseExitReleased,
			wantJSON: `{"released":[{"lease":"hqpool-3","outcome":"kept-warm"},{"lease":"webpool-7","outcome":"kept-warm"}]}`,
		},
		{
			name: "a session of an earlier lease under the alias", branch: "feat-x",
			sessions: func(t *testing.T, stateDir string) {
				t.Helper()
				writeLeaseSession(t, stateDir, "hqpool-3", "2026-01-01T00:00:00Z", 4242, true)
			},
			wantCode: LeaseReleaseExitReleased,
			wantJSON: `{"released":[{"lease":"hqpool-3","outcome":"kept-warm"},{"lease":"webpool-7","outcome":"kept-warm"}]}`,
		},
		{
			name: "the acquirer's own session", branch: "feat-x",
			sessions: func(t *testing.T, stateDir string) {
				t.Helper()
				writeLeaseSession(t, stateDir, "hqpool-3", acquiredAtOf(t, stateDir, "hqpool-3"), 4242, false)
			},
			wantCode: LeaseReleaseExitReleased,
			wantJSON: `{"released":[{"lease":"hqpool-3","outcome":"kept-warm"},{"lease":"webpool-7","outcome":"kept-warm"}]}`,
		},
		{
			name: "a repo that is no clone URL", branch: "feat-x", repo: "git@github.com:acme/app.git",
			wantCode: LeaseReleaseExitFailed, wantLeft: []string{"hqpool-3", "webpool-7"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv, deps := leaseReleaseTestServer(t, &guardSSH{files: tt.files})
			res := callTool(t, srv, "zerops_lease", map[string]any{"action": "acquire", "pools": []string{"webpool", "hqpool"}, "repo": leaseTestRepo, "branch": "feat-x"})
			if res.IsError {
				t.Fatalf("group acquire failed: %s", getTextContent(t, res))
			}
			if tt.sessions != nil {
				tt.sessions(t, deps.StateDir)
			}

			answer, code := releaseLeaseBranchAnswer(t.Context(), deps, tt.repo, tt.branch, alive)

			raw, err := json.Marshal(answer)
			if err != nil {
				t.Fatal(err)
			}
			if code != tt.wantCode {
				t.Fatalf("exit %d, want %d: %s", code, tt.wantCode, raw)
			}
			if tt.wantJSON != "" && string(raw) != tt.wantJSON {
				t.Errorf("answer\n got %s\nwant %s", raw, tt.wantJSON)
			}
			if tt.wantCode == LeaseReleaseExitFailed {
				var shape map[string]any
				// Its error with the failure's wire (code, suggestion,
				// diagnostic, class), never a released or refused list.
				err := json.Unmarshal(raw, &shape)
				_, released := shape["released"]
				_, refused := shape["refused"]
				if err != nil || shape["error"] == "" || shape["code"] == "" || released || refused {
					t.Errorf("a failure answers its error and code only: %s", raw)
				}
			}
			if left := leaseRecordsLeft(t, deps.StateDir); !slices.Equal(left, tt.wantLeft) {
				t.Errorf("leases left = %v, want %v", left, tt.wantLeft)
			}
		})
	}
}

// TestLeaseTool_Acquire_RecordsItsSession: inside a Mate every acquire records
// this zcp session against each lease it answers — the one it took, and one it
// returned reused — so `zcp lease release` can tell a lease another live
// session shares; outside a Mate nothing is recorded.
func TestLeaseTool_Acquire_RecordsItsSession(t *testing.T) {
	t.Parallel()
	for _, mate := range []bool{true, false} {
		t.Run(strconv.FormatBool(mate), func(t *testing.T) {
			t.Parallel()
			srv, _, stateDir := groupLeaseServerSSHIn(t, &guardSSH{}, credentialRT(mate))
			for range 2 {
				if res := callTool(t, srv, "zerops_lease", map[string]any{"action": "acquire", "pools": []string{"webpool", "hqpool"}, "repo": leaseTestRepo, "branch": "feat-x"}); res.IsError {
					t.Fatalf("acquire failed: %s", getTextContent(t, res))
				}
			}
			for _, alias := range []string{"hqpool-3", "webpool-7"} {
				sessions := readLeaseSessions(stateDir, alias)
				if !mate {
					if len(sessions) != 0 {
						t.Errorf("%s: outside a Mate sessions were recorded: %+v", alias, sessions)
					}
					continue
				}
				if len(sessions) != 1 || sessions[0].PID != os.Getpid() || sessions[0].Reused || sessions[0].AcquiredAt != acquiredAtOf(t, stateDir, alias) {
					t.Errorf("%s: sessions = %+v, want this one session as the acquirer, its reuse keeping that", alias, sessions)
				}
			}
		})
	}
}

// witness: internal/ops/lease.go | return r.HolderID == id → return r.HolderID != id
func TestReleaseLeaseID_Holder_ControlsRelease(t *testing.T) {
	t.Parallel()
	const branch = "crew/writer"
	const alias = "devpool-3"
	for _, tt := range []struct {
		name, files, wire string
		lost              bool
		exit              int
	}{
		{"clean", "", `{"released":[{"lease":"devpool-3","outcome":"reset"}]}`, false, 0},
		{"unsaved", "?? notes.txt\n", `{"refused":[{"lease":"devpool-3","unsaved":{"files":["?? notes.txt"],"commits":[]}}]}`, false, 3},
		{"platform ended", "", `{"released":[{"lease":"devpool-3","outcome":"lost"}]}`, true, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			orch := &fakeOrchestrator{}
			deps := acquireCLIDeps(t, orch)
			got, code := AcquireLeaseAnswer(t.Context(), deps, "devpool", leaseReleaseHQRepo, branch, time.Time{})
			if code != 0 {
				t.Fatalf("acquire exit %d: %s", code, got.Error)
			}
			id := got.Lease.ID
			if tt.lost {
				orch.reserved = false
				lost, code := AcquireLeaseAnswer(t.Context(), deps, "devpool", leaseReleaseHQRepo, branch, time.Time{})
				want := acquireRefusal{
					Code:       platform.ErrPrerequisiteMissing,
					Message:    "Container devpool-3 on pool devpool is no longer this Mate's for branch crew/writer.",
					Suggestion: "Remove this builder from the crew and Apply, then add it again.",
				}
				if code != LeaseAcquireExitRefused || lost.Refused == nil || *lost.Refused != want {
					t.Fatalf("lost acquire exit %d, refusal %+v, want exit 3 and %+v", code, lost.Refused, want)
				}
			}
			denied := func(err error) {
				t.Helper()
				var pe *platform.PlatformError
				if !errors.As(err, &pe) || pe.Code != platform.ErrPermissionDenied || !strings.Contains(pe.Message, alias) {
					t.Fatalf("want a holder refusal for %s, got %v", alias, err)
				}
			}
			_, err := ops.LeaseAcquireGroupChange(t.Context(), deps, []string{"devpool"}, leaseReleaseHQRepo, branch)
			denied(err)
			for _, force := range []bool{false, true} {
				_, err = ops.LeaseReleaseChange(t.Context(), deps, alias, ops.LeaseReleaseBy{}, ops.LeaseDiscard{Asked: force})
				denied(err)
				_, err = releaseLeaseBranch(t.Context(), deps, "", branch, ops.LeaseDiscard{Asked: force}, nil)
				denied(err)
			}
			check := func(answer LeaseReleaseAnswer, exit, wantExit int, want string) {
				t.Helper()
				raw, err := json.Marshal(answer)
				if err != nil || string(raw) != want || exit != wantExit {
					t.Fatalf("exit %d, %s; want %d, %s", exit, raw, wantExit, want)
				}
			}
			answer, exit := ReleaseLeaseBranchAnswer(t.Context(), deps, "", branch)
			if exit != LeaseReleaseExitFailed || !strings.Contains(answer.Error, alias) {
				t.Fatalf("branch release of a Mate-held lease: exit %d, %q; want 1 naming %s", exit, answer.Error, alias)
			}
			answer, exit = ReleaseLeaseIDAnswer(t.Context(), deps, "stale-id")
			check(answer, exit, 0, noLeaseOfIDWire)
			if !tt.lost {
				// Without SSH a live lease cannot pass the unsaved-work guard.
				answer, exit = ReleaseLeaseIDAnswer(t.Context(), deps, id)
				if exit != 1 || answer.Error == "" {
					t.Fatal("unreadable checkout was released")
				}
			}
			deps.SSH = &guardSSH{files: map[string]string{alias: tt.files}}
			answer, exit = ReleaseLeaseIDAnswer(t.Context(), deps, id)
			check(answer, exit, tt.exit, tt.wire)
			answer, exit = ReleaseLeaseIDAnswer(t.Context(), deps, id)
			if tt.exit == 3 {
				check(answer, exit, tt.exit, tt.wire)
			} else {
				check(answer, exit, 0, noLeaseOfIDWire)
			}
		})
	}
}

// noLeaseOfIDWire is the answer of a release by an id zcp holds no lease of.
const noLeaseOfIDWire = `{"released":[],"none":"This zcp holds no lease of that id, so nothing was released."}`

// witness: internal/ops/lease.go | if r.HolderID != "" && r.matchesTaskLeaseID(id) { → if r.HolderID == "" && r.matchesTaskLeaseID(id) {
// witness: internal/tools/lease_release_cli.go | if outcome == ops.LeaseOutcomeReturned { → if outcome == ops.LeaseOutcomeLost {
func TestReleaseLease_LRUnmatched_SaysSoNeverAnEmptySuccess(t *testing.T) {
	t.Parallel()
	const branch = "never-pushed"
	const alias = "devpool-3"
	deps := acquireCLIDeps(t, &fakeOrchestrator{})
	got, code := AcquireLeaseAnswer(t.Context(), deps, "devpool", leaseReleaseHQRepo, branch, time.Time{})
	if code != 0 || got.Lease.Alias != alias {
		t.Fatalf("acquire exit %d: %s", code, got.Error)
	}
	mateHeld := func(what string, answer LeaseReleaseAnswer, exit int) {
		t.Helper()
		if exit != LeaseReleaseExitFailed || answer.Failure == nil || answer.Failure.Code != platform.ErrPermissionDenied ||
			!strings.Contains(answer.Error, alias) || len(answer.Released) != 0 {
			t.Errorf("%s: exit %d, %q; want 1, PERMISSION_DENIED naming %s", what, exit, answer.Error, alias)
		}
	}
	answer, exit := ReleaseLeaseBranchAnswer(t.Context(), deps, "", branch)
	mateHeld("by branch", answer, exit)
	answer, exit = ReleaseLeaseIDAnswer(t.Context(), deps, alias+"/"+got.Lease.AcquiredAt)
	mateHeld("by alias/acquiredAt", answer, exit)
	if left := leaseRecordsLeft(t, deps.StateDir); !slices.Equal(left, []string{alias}) {
		t.Errorf("leases left = %v, want %s still held", left, alias)
	}
	answer, exit = ReleaseLeaseBranchAnswer(t.Context(), deps, "", "held-by-nobody")
	if exit != LeaseReleaseExitFailed || !strings.Contains(answer.Error, "holds no lease of branch held-by-nobody") {
		t.Errorf("branch nobody holds: exit %d, %q; want 1 saying so", exit, answer.Error)
	}
	answer, exit = ReleaseLeaseIDAnswer(t.Context(), deps, "stale-id")
	raw, err := json.Marshal(answer)
	if err != nil || exit != 0 || string(raw) != noLeaseOfIDWire {
		t.Errorf("id nobody holds: exit %d, %s; want 0 and %s", exit, raw, noLeaseOfIDWire)
	}
	deps.SSH = &guardSSH{files: map[string]string{alias: ""}}
	ends := filepath.Join(deps.StateDir, "leases-ended")
	if err := os.WriteFile(ends, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, exit := ReleaseLeaseIDAnswer(t.Context(), deps, got.Lease.ID); exit == 0 {
		t.Fatal("missing end write failure")
	}
	if err := os.Remove(ends); err != nil {
		t.Fatal(err)
	}
	answer, exit = ReleaseLeaseIDAnswer(t.Context(), deps, got.Lease.ID)
	if exit != 0 || len(answer.Released) != 0 || !strings.Contains(answer.None, alias+" was already returned") {
		t.Fatalf("recovered return: %+v", answer)
	}
	saved := ops.LeaseChange{Leases: []ops.LeaseView{{Alias: alias, State: ops.LeaseStateReleased, Recovery: "Saved upload in kept."}}}
	if answer, _ := releaseLeaseAnswer(saved, nil, ""); !strings.Contains(answer.None, "Saved upload in kept.") {
		t.Errorf("a returned copy's saved files are not named: %q", answer.None)
	}
}

const leaseReleaseHQRepo = "https://hq.example/git/org-1/app-1/appdev"

// leaseRecordsLeft is the aliases zcp still records leases of, sorted.
func leaseRecordsLeft(t *testing.T, stateDir string) []string {
	t.Helper()
	leases, err := ops.LeaseBranches(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(leases))
	for _, l := range leases {
		out = append(out, l.Alias)
	}
	return out
}

func leaseReleaseTestServer(t *testing.T, ssh ops.SSHDeployer) (*mcp.Server, ops.LeaseDeps) {
	t.Helper()
	orchs := map[string]*poolOrchestrator{
		"hqpool":  {pool: "hqpool", token: "hq-orchestrator-fixture", number: 3},
		"webpool": {pool: "webpool", token: "web-orchestrator-fixture", number: 7},
	}
	urls := map[string]string{}
	for name, o := range orchs {
		hs := httptest.NewServer(o)
		t.Cleanup(hs.Close)
		urls["http://orch."+name+".zerops"] = hs.URL
	}
	mock := platform.NewMock().
		WithProject(&platform.Project{ID: "proj-1", Name: "proj"}).
		WithServices([]platform.ServiceStack{
			{ID: "svc-hqpool", Name: "hqpool", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "swarm@1", ServiceStackTypeCategoryName: "USER"}},
			{ID: "svc-webpool", Name: "webpool", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "swarm@1", ServiceStackTypeCategoryName: "USER"}},
		}).
		WithServiceEnv("svc-hqpool", []platform.ServiceEnvVar{{Key: "API_TOKEN", Content: orchs["hqpool"].token, Sensitive: true}}).
		WithServiceEnv("svc-webpool", []platform.ServiceEnvVar{{Key: "API_TOKEN", Content: orchs["webpool"].token, Sensitive: true}})
	factory := func(baseURL, token string) ops.SwarmAPI {
		return platform.NewSwarmClient(urls[baseURL], token, testhttp.Own(t))
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	stateDir := t.TempDir()
	registerLeaseTool(t, srv, mock, "proj-1", stateDir, factory, nil, ssh, runtime.Info{})
	deps := LeaseDepsFor(mock, "proj-1", stateDir, factory, nil, ssh, runtime.Info{})
	// The warm policy's creates and clones outlive the release that starts
	// them; they finish before the state dir is removed.
	var background sync.WaitGroup
	deps.Warm.Go = background.Go
	t.Cleanup(background.Wait)
	return srv, deps
}

// countingHandler counts the requests that reach the orchestrator.
type countingHandler struct {
	mu       sync.Mutex
	requests int
	next     http.Handler
}

func (h *countingHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	h.requests++
	h.mu.Unlock()
	h.next.ServeHTTP(w, r)
}

func (h *countingHandler) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.requests
}

// noLeaseHeldWire is the answer of a release --if-held the Mate holds no lease of.
const noLeaseHeldWire = `{"released":[],"none":"This zcp holds no lease of that branch on that pool for the Mate, so nothing was released."}`

// witness: internal/tools/lease_release_cli.go | if id == "" { → if id == "-" {
func TestReleaseLease_LRIfHeld_ReleasesTheHoldingNeverAcquires(t *testing.T) {
	t.Parallel()
	const branch = "crewtree/writer"
	wire := func(t *testing.T, answer LeaseReleaseAnswer, exit, wantExit int, want string) {
		t.Helper()
		raw, err := json.Marshal(answer)
		if err != nil || string(raw) != want || exit != wantExit {
			t.Fatalf("exit %d, %s; want %d, %s", exit, raw, wantExit, want)
		}
	}
	t.Run("held", func(t *testing.T) {
		t.Parallel()
		deps := acquireCLIDeps(t, &fakeOrchestrator{})
		if got, code := AcquireLeaseAnswer(t.Context(), deps, "devpool", leaseReleaseHQRepo, branch, time.Time{}); code != 0 {
			t.Fatalf("acquire exit %d: %s", code, got.Error)
		}
		deps.SSH = &guardSSH{files: map[string]string{"devpool-3": ""}}
		answer, exit := ReleaseLeaseHeldAnswer(t.Context(), deps, "devpool", leaseReleaseHQRepo, branch)
		wire(t, answer, exit, 0, `{"released":[{"lease":"devpool-3","outcome":"reset"}]}`)
		answer, exit = ReleaseLeaseHeldAnswer(t.Context(), deps, "devpool", leaseReleaseHQRepo, branch)
		wire(t, answer, exit, 0, noLeaseHeldWire)
	})
	for _, status := range []string{"ACTIVE", "STOPPED"} {
		t.Run("none held, pool "+status, func(t *testing.T) {
			t.Parallel()
			orch := &countingHandler{next: &fakeOrchestrator{}}
			deps := acquireCLIDeps(t, orch)
			mock := platform.NewMock().
				WithServices([]platform.ServiceStack{swarmPoolService("svc-pool", "devpool", status)}).
				WithServiceEnv("svc-pool", []platform.ServiceEnvVar{{Key: "API_TOKEN", Content: leaseTestToken, Sensitive: true}})
			// A Mate's acquire refuses before its wake while no HQ link is
			// named; the running pool's case reaches the orchestrator instead.
			deps.Client, deps.MateEnabled = mock, status == "STOPPED"
			answer, exit := ReleaseLeaseHeldAnswer(t.Context(), deps, "devpool", leaseReleaseHQRepo, branch)
			wire(t, answer, exit, 0, noLeaseHeldWire)
			if n := orch.count(); n != 0 {
				t.Errorf("the orchestrator was asked %d times, want never", n)
			}
			if n := mock.CallCount("StartService"); n != 0 {
				t.Errorf("the pool was started %d times, want never", n)
			}
			if left := leaseRecordsLeft(t, deps.StateDir); len(left) != 0 {
				t.Errorf("leases recorded %v, want none", left)
			}
		})
	}
}
