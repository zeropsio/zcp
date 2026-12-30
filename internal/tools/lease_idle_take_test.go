package tools

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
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
	"github.com/zeropsio/zcp/internal/workflow"
)

// non-parallel: the conversation is named in the process environment.
// witness: internal/tools/lease_release.go | deps.ConversationsSilent = conversationsSilent(deps.StateDir, own) → deps.ConversationsSilent = conversationsSilent(deps.StateDir, own+"/")
// witness: internal/tools/lease_sessions.go | if err != nil || !wrote.ModTime().Before(since) { → if err != nil || wrote == nil {
func TestConversationsSilent_LASilent_ReadsEachConversationsLastTurn(t *testing.T) {
	const acquired, own = "2026-12-20T08:00:00Z", "/state/serving/own"
	since := time.Now().Add(-24 * time.Hour)
	for _, tt := range []struct {
		name     string
		sessions []string // the serving file of each conversation that took the copy
		earlier  bool     // they took an earlier lease of the alias
		caller   bool
		silent   bool
	}{
		{name: "no turn for two days", sessions: []string{"old"}, silent: true},
		{name: "a turn today", sessions: []string{"new"}},
		{name: "one of two talks", sessions: []string{"old", "new"}},
		{name: "its serving file is gone", sessions: []string{"gone"}},
		{name: "the record names no serving file", sessions: []string{""}},
		{name: "this conversation's", sessions: []string{own}, silent: true},
		{name: "nobody recorded"},
		{name: "recorded for an earlier lease", sessions: []string{"old"}, earlier: true},
		{name: "zcp's own copy of a caller", caller: true, silent: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, age := range map[string]time.Duration{"old": 48 * time.Hour, "new": time.Hour} {
				path := filepath.Join(dir, name)
				if err := os.WriteFile(path, []byte("\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(path, time.Time{}, time.Now().Add(-age)); err != nil {
					t.Fatal(err)
				}
			}
			for i, serving := range tt.sessions {
				if serving != "" && serving != own {
					serving = filepath.Join(dir, serving)
				}
				t.Setenv(servingFileEnv, serving)
				recordLeaseSessions(dir, []ops.LeaseView{{Alias: "devpool-3", AcquiredAt: acquired, Reused: i > 0}})
				// Each conversation has a zcp process of its own.
				sessions := filepath.Join(dir, leaseSessionsDir, "devpool-3")
				own := filepath.Join(sessions, strconv.Itoa(os.Getpid())+".json")
				if err := os.Rename(own, filepath.Join(sessions, strconv.Itoa(i+1)+".json")); err != nil {
					t.Fatal(err)
				}
			}
			lease := ops.LeaseTargetInfo{Alias: "devpool-3", AcquiredAt: acquired, Caller: tt.caller}
			if tt.earlier {
				lease.AcquiredAt = "2026-12-21T08:00:00Z"
			}
			t.Setenv(servingFileEnv, own)
			deps := leaseDepsIn(ops.LeaseDeps{StateDir: dir}, runtime.Info{MateEnabled: true})
			if got := deps.ConversationsSilent(lease, since); got != tt.silent {
				t.Errorf("silent = %v, want %v", got, tt.silent)
			}
		})
	}
}

// non-parallel: the conversation is named in the process environment.
// witness: internal/tools/lease.go | idleTakeWords(idle), mateTookWords(took) → "", mateTookWords(took)
// witness: internal/tools/lease_sessions.go | forgetLeaseSessions(stateDir, take.Leases) → _ = take
// witness: internal/tools/lease_sessions.go | removeLeaseSessions(dir, func(acquiredAt string) bool { return acquiredAt == v.AcquiredAt }) → removeLeaseSessions(dir, func(string) bool { return true })
// witness: internal/ops/pool_idle_take.go | notes = append(notes, v.Recovery) → notes = append(notes, v.Alias)
func TestLeaseTool_LATook_SaysWhoseIdleCopyWent(t *testing.T) {
	const recovery = "Saved upload in kept/copy until Friday"
	words := idleTakeWords([]ops.IdleTake{{Leases: []ops.LeaseView{{Alias: "devpool-4", Recovery: recovery}}}})
	if !strings.Contains(words, recovery) || strings.Contains(words, "all its work is pushed") {
		t.Errorf("idle recovery: %s", words)
	}
	const next = "2026-12-24T08:00:00Z"
	pool := newIdleTakePool(t)
	stateDir := pool.stateDir
	t.Setenv(servingFileEnv, pool.quiet)
	recordLeaseSessions(stateDir, []ops.LeaseView{{Alias: "devpool-4", AcquiredAt: idleTakeAcquired}})
	// Another conversation acquired the container's next lease meanwhile.
	nextRaw, err := json.Marshal(leaseSession{PID: 1, AcquiredAt: next})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, leaseSessionsDir, "devpool-4", "1.json"), nextRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	res := pool.acquire(t, "new-work")

	text := getTextContent(t, res)
	if res.IsError {
		t.Fatalf("acquire: %s", text)
	}
	got := leaseResultOf(t, text)
	if len(got.Leases) != 1 || got.Leases[0].Branch != "new-work" {
		t.Fatalf("leases = %+v, want one of new-work", got.Leases)
	}
	for _, want := range []string{"Pool devpool was full, so zcp released devpool-4 of office-hours: nobody had used it for ",
		"zerops_lease action=acquire pool=devpool branch=office-hours takes a copy of it again."} {
		if !strings.Contains(got.NextActions, want) {
			t.Errorf("nextActions lack %q:\n%s", want, got.NextActions)
		}
	}
	if sessions := readLeaseSessions(stateDir, "devpool-4"); len(sessions) != 1 || sessions[0].AcquiredAt != next {
		t.Errorf("sessions of devpool-4 = %+v, want the next lease's alone", sessions)
	}
}

// idleTakePool is a full pool whose one copy, devpool-4 of office-hours, zcp
// leased and nobody has used since.
type idleTakePool struct {
	orch     *warmPoolOrchestrator
	srv      *mcp.Server
	mock     *platform.Mock
	stateDir string
	// quiet is the serving file of a conversation silent for two days.
	quiet string
}

const (
	idleTakeRepo     = "https://github.com/acme/web"
	idleTakeAcquired = "2026-10-23T18:00:00Z"
)

func (p idleTakePool) acquire(t *testing.T, branch string) *mcp.CallToolResult {
	t.Helper()
	return callTool(t, p.srv, "zerops_lease", map[string]any{"action": "acquire", "pool": "devpool", "repo": idleTakeRepo, "branch": branch})
}

func newIdleTakePool(t *testing.T) idleTakePool {
	t.Helper()
	const repo, acquired = idleTakeRepo, idleTakeAcquired
	orch := &warmPoolOrchestrator{max: 1}
	orch.add(4)
	orch.containers[0].lock, orch.containers[0].lease = "reserved", leaseTestLease
	ssh := &leaseStubSSH{fn: func(command string) ([]byte, error) {
		switch {
		case strings.Contains(command, "@@zcp-lease activity"):
			return []byte("@@zcp-lease activity 1792756800 \n@@zcp-lease status\n@@zcp-lease unpushed\n0\n@@zcp-lease preview\n" +
				`{"version":"v9.500.0","formats":[1],"capabilities":["env","activity"]}` + "\n@@zcp-devsup version 0\n" +
				`{"format":1,"declaration":{"version":1},"servers":{}}` + "\n@@zcp-devsup status 0\n"), nil
		case strings.Contains(command, "rev-list --count"):
			return []byte("0\n"), nil
		}
		return nil, nil
	}}
	swarm := ops.NewSwarmFactory(&http.Client{Transport: leaseHandlerTransport{handler: orch}})
	stateDir := t.TempDir()
	mock := platform.NewMock().WithProject(&platform.Project{ID: "proj-1", Name: "proj"}).
		WithServices([]platform.ServiceStack{swarmPoolService("svc-pool", "devpool", "ACTIVE")}).
		WithServiceEnv("svc-pool", []platform.ServiceEnvVar{{Key: "API_TOKEN", Content: leaseTestToken, Sensitive: true}})
	writeLeaseRecordFileAt(t, stateDir, "devpool", "svc-pool", "c-4", 4, "office-hours", acquired)
	record := filepath.Join(stateDir, "leases", "devpool-4.json")
	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(record, []byte(strings.Replace(string(raw), "{", `{"repo":"`+repo+`",`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	quiet := filepath.Join(stateDir, "quiet")
	if err := os.WriteFile(quiet, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(quiet, time.Time{}, time.Now().Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	deps := leaseDeps(mock, "proj-1", stateDir, swarm, nil, ssh)
	deps.ConversationsSilent = conversationsSilent(stateDir, "own")
	var background sync.WaitGroup
	deps.Warm.Go = background.Go
	t.Cleanup(background.Wait)
	registerLease(srv, deps, testhttp.Own(t), runtime.Info{}, serverWork{})

	return idleTakePool{orch: orch, srv: srv, mock: mock, stateDir: stateDir, quiet: quiet}
}

// LA-TAKENTOLD: each row is a call after another conversation's acquire took
// the idle copy; a conversation told once is not told again.
// non-parallel: the conversation is named in the process environment.
// witness: internal/ops/lease_ended.go | e.Untold = slices.Delete(e.Untold, i, i+1) → _ = i
// witness: internal/ops/lease_ended.go | words += ", to make room for branch " + e.For → _ = e.For
// witness: internal/ops/lease_ended.go | !slices.Contains(ended.Untold, conversation) || !changeEndedLease( → !changeEndedLease(
// witness: internal/tools/lease.go | takenLeaseWords(stateDir, nil) → ""
// witness: internal/tools/lease.go | takenLeaseWords(stateDir, nil) → takenLeaseWords(stateDir, views)
// witness: internal/tools/lease.go | takenLeaseWords(deps.StateDir, change.Leases) → ""
// witness: internal/tools/workflow.go | taken := takenLeaseWords(engine.StateDir(), nil); taken != "" → taken := ""; taken != ""
// witness: internal/tools/lease_sessions.go | s.Serving != "" && s.Serving != own && → s.Serving != "" && own != "-" &&
// witness: internal/ops/lease_ended.go | Pushed work stays on branch %s. → All work was pushed to branch %s.
func TestLeaseTool_LATakenTold_TheConversationIsToldOnce(t *testing.T) {
	const (
		gone  = "This conversation's copy is gone: devpool-4 (branch office-hours) is released already, since "
		whose = "nobody had used the copy for "
		room  = ", to make room for branch new-work. Pushed work stays on branch office-hours. zerops_lease action=status lists the files zcp saved from it, if any. Tell the person this in one sentence. "
	)
	status := func(t *testing.T, p idleTakePool) *mcp.CallToolResult {
		t.Helper()
		return callTool(t, p.srv, "zerops_lease", map[string]any{"action": "status"})
	}
	lifecycle := func(t *testing.T, p idleTakePool) *mcp.CallToolResult {
		t.Helper()
		res, _, err := handleLifecycleStatus(t.Context(), workflow.NewEngine(p.stateDir, workflow.EnvContainer, nil), p.mock, "proj-1", runtime.Info{InContainer: true}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	again := func(t *testing.T, p idleTakePool) *mcp.CallToolResult {
		t.Helper()
		p.orch.mu.Lock()
		p.orch.max = 2
		p.orch.add(5)
		p.orch.mu.Unlock()
		return p.acquire(t, "office-hours")
	}
	const takeAgain = "zerops_lease action=acquire pool=devpool branch=office-hours takes a copy of it again."
	for _, tt := range []struct {
		name string
		// by is the conversation that calls: the one that held the copy, the
		// taker, or a third.
		by, taker string
		before    func(*testing.T, idleTakePool)
		call      func(*testing.T, idleTakePool) *mcp.CallToolResult
		want      string // how the telling ends; "" for none
	}{
		{name: "its lease status", by: "quiet", taker: "taker", call: status, want: takeAgain},
		{name: "its workflow status", by: "quiet", taker: "taker", call: lifecycle, want: takeAgain},
		{name: "its acquire of the branch", by: "quiet", taker: "taker", call: again, want: "This call took a copy of it again."},
		{name: "after an acquire refused", by: "quiet", taker: "taker", call: status, want: takeAgain, before: func(t *testing.T, p idleTakePool) {
			t.Helper()
			if res := p.acquire(t, "office-hours"); !res.IsError {
				t.Fatalf("the pool in use gave a copy: %s", getTextContent(t, res))
			}
		}},
		{name: "after a third conversation took the branch", by: "quiet", taker: "taker", call: status, want: takeAgain, before: func(t *testing.T, p idleTakePool) {
			t.Helper()
			t.Setenv(servingFileEnv, filepath.Join(p.stateDir, "third"))
			if res := again(t, p); res.IsError {
				t.Fatalf("the third conversation's acquire: %s", getTextContent(t, res))
			}
			t.Setenv(servingFileEnv, filepath.Join(p.stateDir, "quiet"))
		}},
		{name: "the taker's status", by: "taker", taker: "taker", call: status},
		{name: "a third conversation's", by: "third", taker: "taker", call: status},
		{name: "the conversation took its own copy", by: "quiet", taker: "quiet", call: status},
		{name: "no conversation named", by: "", taker: "taker", call: status},
		{name: "the record of the end not readable", by: "quiet", taker: "taker", call: status, before: func(t *testing.T, p idleTakePool) {
			t.Helper()
			paths, err := filepath.Glob(filepath.Join(p.stateDir, "leases-ended", "devpool-4.*.json"))
			if err != nil || len(paths) != 1 {
				t.Fatalf("records of the end = %v, %v", paths, err)
			}
			if err := os.WriteFile(paths[0], []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pool := newIdleTakePool(t)
			as := func(name string) {
				if name != "" {
					name = filepath.Join(pool.stateDir, name)
				}
				t.Setenv(servingFileEnv, name)
			}
			as("quiet")
			recordLeaseSessions(pool.stateDir, []ops.LeaseView{{Alias: "devpool-4", AcquiredAt: idleTakeAcquired}})
			as(tt.taker)
			if res := pool.acquire(t, "new-work"); res.IsError || strings.Contains(getTextContent(t, res), gone) {
				t.Fatalf("the taking acquire: %s", getTextContent(t, res))
			}
			// An ended lease that owes nobody anything.
			settled := filepath.Join(pool.stateDir, "leases-ended", "devpool-9.1.json")
			if err := os.WriteFile(settled, fmt.Appendf(nil, `{"alias":"devpool-9","pool":"devpool","branch":"old","state":"released","at":%q}`, time.Now().UTC().Format(time.RFC3339)), 0o600); err != nil {
				t.Fatal(err)
			}
			as(tt.by)
			if tt.before != nil {
				tt.before(t, pool)
			}
			res := tt.call(t, pool)
			text := getTextContent(t, res)
			if res.IsError {
				t.Fatalf("the call: %s", text)
			}
			if tt.want == "" {
				if strings.Contains(text, gone) {
					t.Errorf("told of the copy:\n%s", text)
				}
				return
			}
			for _, want := range []string{gone, whose, room + tt.want} {
				if !strings.Contains(text, want) {
					t.Errorf("lacks %q:\n%s", want, text)
				}
			}
			if text := getTextContent(t, status(t, pool)); strings.Contains(text, gone) {
				t.Errorf("told twice:\n%s", text)
			}
			if locks, _ := filepath.Glob(filepath.Join(pool.stateDir, "locks", "*devpool-9*")); len(locks) > 0 {
				t.Errorf("a status locked an ended lease that owes nothing: %v", locks)
			}
		})
	}
}
