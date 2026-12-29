package tools

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// twoLeaseSessions are two zcp sessions of one project: two servers over one
// state directory and one pool, which gives devpool-3 out every time.
func twoLeaseSessions(t *testing.T) (one, other *mcp.Server, reach func(srv *mcp.Server), stateDir string) {
	t.Helper()
	hs := httptest.NewServer(&fakeOrchestrator{})
	t.Cleanup(hs.Close)
	stateDir = t.TempDir()
	mock := platform.NewMock().
		WithProject(&platform.Project{ID: "proj-1", Name: "proj"}).
		WithServices([]platform.ServiceStack{swarmPoolService("svc-pool", "devpool", "ACTIVE")}).
		WithServiceEnv("svc-pool", []platform.ServiceEnvVar{{Key: "API_TOKEN", Content: leaseTestToken, Sensitive: true}})
	factory := func(_, token string) ops.SwarmAPI { return platform.NewSwarmClient(hs.URL, token, hs.Client()) }
	session := func() *mcp.Server {
		srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
		registerLeaseTool(t, srv, mock, "proj-1", stateDir, factory, nil, &guardSSH{}, runtime.Info{})
		return srv
	}
	reach = func(srv *mcp.Server) {
		RegisterVerify(srv, mock, nil, "proj-1", stateDir, runtime.Info{}, nil)
		RegisterMount(srv, mock, "proj-1", &stubMounter{}, runtime.Info{}, stateDir, nil, nil)
	}
	return session(), session(), reach, stateDir
}

func leaseCall(t *testing.T, srv *mcp.Server, args map[string]any) (string, bool) {
	t.Helper()
	res := callTool(t, srv, "zerops_lease", args)
	return getTextContent(t, res), res.IsError
}

// LR-REUSEDALIAS: an alias the pool gave out again releases only for the
// session that took the lease it names now, or for a call naming its branch.
// witness: internal/ops/lease.go | if err := by.refuse(d.StateDir, rec, discard.Asked); err != nil { → if err := by.refuse(d.StateDir, rec, discard.Asked); false {
// witness: internal/ops/lease_ended.go | if by.AcquiredAt != "" { → if false {
// witness: internal/ops/lease_ended.go | if by.Branch == branch { → if by.Branch != "" {
// witness: internal/tools/lease.go | 	taken.take(change.Leases) → 	_ = taken.take
func TestLeaseRelease_LRReusedAlias_NeverEndsAnotherSessionsLease(t *testing.T) {
	t.Parallel()
	one, other, _, stateDir := twoLeaseSessions(t)
	acquire := func(srv *mcp.Server, branch string) {
		t.Helper()
		if text, failed := leaseCall(t, srv, map[string]any{"action": "acquire", "pool": "devpool", "repo": leaseTestRepo, "branch": branch}); failed {
			t.Fatalf("acquire %s: %s", branch, text)
		}
	}
	held := func() string {
		lease, _, _ := ops.LeaseTarget(stateDir, "devpool-3")
		return lease.Branch
	}
	release := map[string]any{"action": "release", "lease": "devpool-3", "force": true}

	acquire(one, "mine")
	if text, failed := leaseCall(t, one, release); failed || held() != "" {
		t.Fatalf("the first release = %s, want it done", text)
	}
	acquire(other, "theirs")
	text, failed := leaseCall(t, one, release)
	if !failed || held() != "theirs" {
		t.Fatalf("a release by the alias given out again = %s with %q held, want it refused", text, held())
	}
	for _, want := range []string{"(branch mine) is released already", "of branch theirs", "zerops_lease action=release lease=devpool-3 branch=theirs"} {
		if !strings.Contains(text, want) || strings.Contains(text, "force=true") {
			t.Errorf("the refusal does not say %q: %s", want, text)
		}
	}
	if text, failed := leaseCall(t, one, map[string]any{"action": "release", "lease": "devpool-3", "branch": "mine", "force": true}); !failed || held() != "theirs" {
		t.Errorf("a release naming the ended lease's branch = %s, want it refused", text)
	}
	// Its own session releases it by the alias alone, as ever.
	if text, failed := leaseCall(t, other, release); failed || held() != "" {
		t.Errorf("the present lease's own session = %s, want it released", text)
	}
	// A session that took none — a resumed conversation — names the branch.
	acquire(other, "next")
	if text, failed := leaseCall(t, one, release); !failed || held() != "next" || !strings.Contains(text, "(branch mine) is released already") {
		t.Errorf("a release after two more leases of the alias = %s, want it refused naming the lease this session took", text)
	}
	if text, failed := leaseCall(t, one, map[string]any{"action": "release", "lease": "devpool-3", "branch": "next", "force": true}); failed || held() != "" {
		t.Errorf("a release naming the present lease's branch = %s, want it done", text)
	}
}

// LR-FORCEDAGAIN: a forced release of a branch, by its alias or by the branch
// alone, whose answer was lost and which is sent again takes no newer lease of
// that branch: only the session that took or got back the newer one forces it.
// witness: internal/ops/lease_ended.go | if !force { → if force || !force {
// witness: internal/ops/lease_group.go | return refusal == nil → return true
// witness: internal/tools/lease.go | input.Branch, discard, taken.acquiredAt) → input.Branch, discard, nil)
// witness: internal/ops/lease_ended.go | rec.HQ != nil && path.Dir(e.Repo) == path.Dir(repo) → rec.HQ == nil && path.Dir(e.Repo) == path.Dir(repo)
// witness: internal/ops/lease_ended.go | before := e.Pool == rec.PoolHostname || → before := true ||
// witness: internal/ops/lease_group.go | rec.AcquiredAt != l.AcquiredAt { → rec.AcquiredAt != l.AcquiredAt || rec.Caller {
func TestLeaseRelease_LRForcedAgain_ARepeatedForceSparesTheNewerLease(t *testing.T) {
	t.Parallel()
	for name, release := range map[string]map[string]any{
		"by the alias and the branch": {"action": "release", "lease": "devpool-3", "branch": "mine", "force": true},
		"by the branch alone":         {"action": "release", "branch": "mine", "force": true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			one, other, _, stateDir := twoLeaseSessions(t)
			held := func() string {
				lease, _, _ := ops.LeaseTarget(stateDir, "devpool-3")
				return lease.AcquiredAt
			}
			acquire := func(srv *mcp.Server) {
				t.Helper()
				if text, failed := leaseCall(t, srv, map[string]any{"action": "acquire", "pool": "devpool", "repo": leaseTestRepo, "branch": "mine"}); failed {
					t.Fatalf("acquire: %s", text)
				}
			}
			acquire(one)
			if text, failed := leaseCall(t, one, release); failed || held() != "" {
				t.Fatalf("the first release = %s, want it done", text)
			}
			acquire(other)
			newer := held()
			text, failed := leaseCall(t, one, release)
			if !failed || held() != newer {
				t.Fatalf("the release sent again = %s, want the newer lease kept", text)
			}
			for _, want := range []string{"(branch mine) is released already", "acquired at " + newer, "zerops_lease action=acquire pool=devpool branch=mine repo=" + leaseTestRepo} {
				if !strings.Contains(text, want) {
					t.Errorf("the refusal does not say %q: %s", want, text)
				}
			}
			// The way it names: the session gets the lease back, then forces it.
			acquire(one)
			if held() != newer {
				t.Fatal("the acquire the refusal names took another lease")
			}
			if text, failed := leaseCall(t, one, release); failed || held() != "" {
				t.Errorf("the force of the lease got back = %s, want it released", text)
			}
		})
	}

	// The branch's other pools, on HQ one change across the application's
	// repositories: apipool-1 is this conversation's.
	acquire := func(t *testing.T, r *callersRig, pool string) ops.LeaseView {
		t.Helper()
		change, err := ops.LeaseAcquireGroupChange(t.Context(), r.deps, []string{pool}, "", callersBranch)
		if err != nil {
			t.Fatalf("acquire of %s: %v", pool, err)
		}
		return change.Leases[0]
	}
	const web = "https://hq.example/git/org-1/" + callersApp + "/appdev"
	// force releases the branch, of repo when it names one, as a session that
	// took the lease mine.
	force := func(t *testing.T, r *callersRig, repo string, mine ops.LeaseView) error {
		t.Helper()
		_, err := ops.LeaseReleaseGroupChange(t.Context(), r.deps, repo, callersBranch, ops.LeaseDiscard{Asked: true, Named: ops.UnreadMark}, func(alias string) string {
			if alias == mine.Alias {
				return mine.AcquiredAt
			}
			return ""
		})
		return err
	}
	t.Run("another conversation's copy in the branch's other pool stays", func(t *testing.T) {
		t.Parallel()
		r := newCallersRig(t)
		if err := force(t, r, "", acquire(t, r, "apipool")); err != nil {
			t.Fatal(err)
		}
		acquire(t, r, "webpool")
		if err := force(t, r, "", ops.LeaseView{}); err == nil || len(r.leases(t)) != 1 {
			t.Errorf("the force sent again = %v, leases %v; want webpool-7 kept", err, r.leases(t))
		}
		// One that names the repository was never about the copy that ended.
		if err := force(t, r, web, ops.LeaseView{}); err != nil || len(r.leases(t)) != 0 {
			t.Errorf("the force of %s = %v, leases %v; want webpool-7 released", web, err, r.leases(t))
		}
	})
	t.Run("a copy that was there when the other one ended goes", func(t *testing.T) {
		t.Parallel()
		r := newCallersRig(t)
		acquire(t, r, "webpool")
		if _, err := ops.LeaseReleaseChange(t.Context(), r.deps, "apipool-1", ops.LeaseReleaseBy{}, ops.LeaseDiscard{}); err != nil {
			t.Fatal(err)
		}
		if err := force(t, r, "", ops.LeaseView{}); err != nil || len(r.leases(t)) != 0 {
			t.Errorf("force = %v, leases %v; want webpool-7 released", err, r.leases(t))
		}
	})
	t.Run("a copy zcp took for a caller, which an agent edits through its mount, stays until it is taken", func(t *testing.T) {
		t.Parallel()
		r := newCallersRig(t)
		for again := range 2 {
			r.c.pass(t.Context(), callersApp, callersBranch, nil)
			if !r.leases(t)["webpool-7"] {
				t.Fatalf("leases %v, want the caller's", r.leases(t))
			}
			if err := force(t, r, web, ops.LeaseView{}); (err != nil) != (again == 1) || r.leases(t)["webpool-7"] != (again == 1) {
				t.Fatalf("force %d = %v, leases %v; want the first to release webpool-7 and the one sent again refused", again+1, err, r.leases(t))
			}
		}
		if err := force(t, r, web, acquire(t, r, "webpool")); err != nil || r.leases(t)["webpool-7"] {
			t.Errorf("the force once the copy is taken = %v, leases %v; want webpool-7 released", err, r.leases(t))
		}
	})
	t.Run("a copy that does not answer is parked, taken and forced", func(t *testing.T) {
		t.Parallel()
		r := newCallersRig(t)
		if err := force(t, r, "", acquire(t, r, "apipool")); err != nil {
			t.Fatal(err)
		}
		acquire(t, r, "apipool")
		r.ssh.containers["apipool-1"].Silent = true
		if err := force(t, r, "", ops.LeaseView{}); err == nil || !strings.Contains(err.(*platform.PlatformError).Suggestion, ops.LeaseParkCall("apipool-1")) {
			t.Fatalf("force = %v, want it refused, naming the park", err)
		}
		if _, err := ops.LeasePark(t.Context(), r.deps, "apipool-1"); err != nil {
			t.Fatalf("park: %v", err)
		}
		if err := force(t, r, "", acquire(t, r, "apipool")); err != nil || len(r.leases(t)) != 0 {
			t.Errorf("force = %v, leases %v; want apipool-1 released", err, r.leases(t))
		}
	})
}

// LR-ENDEDCALL: a call on a lease that ended says so and how to take a copy
// of the branch again.
// witness: internal/tools/guard.go | return ops.LeaseTargetInfo{}, false, ops.EndedLeaseRefusal(stateDir, host) → return ops.LeaseTargetInfo{}, false, nil
// witness: internal/tools/guard.go | if ended := ops.EndedLeaseRefusal(stateDir, h); ended != nil { → if ended := ops.EndedLeaseRefusal(stateDir, h); false {
func TestEndedLease_LREndedCall_VerifyMountAndDeploySayItEnded(t *testing.T) {
	t.Parallel()
	srv, _, reach, stateDir := twoLeaseSessions(t)
	reach(srv)
	if text, failed := leaseCall(t, srv, map[string]any{"action": "acquire", "pool": "devpool", "repo": leaseTestRepo, "branch": "mine"}); failed {
		t.Fatal(text)
	}
	if text, failed := leaseCall(t, srv, map[string]any{"action": "release", "lease": "devpool-3", "force": true}); failed {
		t.Fatal(text)
	}
	// The adoption gate asks only once a service was adopted.
	if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{Hostname: "db", Mode: topology.PlanModeDev, BootstrappedAt: "2026-10-10"}); err != nil {
		t.Fatal(err)
	}
	answers := map[string]*mcp.CallToolResult{
		"zerops_verify":              callTool(t, srv, "zerops_verify", map[string]any{"serviceHostname": "devpool-3"}),
		"zerops_mount":               callTool(t, srv, "zerops_mount", map[string]any{"action": "mount", "serviceHostname": "devpool-3"}),
		"the deploy's adoption gate": requireAdoption(stateDir, runtime.Info{InContainer: true}, nil, "devpool-3"),
	}
	if _, _, err := checkedLeaseOf(t.Context(), stateDir, nil, "devpool-3", "deployed from"); err == nil {
		t.Error("a deploy from the ended lease went past its source")
	}
	for name, res := range answers {
		if res == nil {
			t.Errorf("%s answered nothing about the ended lease", name)
			continue
		}
		text := getTextContent(t, res)
		if !res.IsError || !strings.Contains(text, "(branch mine) is released already") || !strings.Contains(text, "zerops_lease action=acquire pool=devpool branch=mine") {
			t.Errorf("%s = %s, want the lease's end and the acquire that takes a copy again", name, text)
		}
	}
	if err := ops.EndedLeaseRefusal(stateDir, "devpool-9"); err != nil {
		t.Errorf("an alias zcp never held = %v, want no lease's end", err)
	}
}
