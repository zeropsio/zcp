package tools

import (
	"encoding/json"
	"net/http/httptest"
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
// witness: internal/tools/lease.go | next := joinNext(idleTakeWords(idle), → next := joinNext("",
// witness: internal/tools/lease.go | forgetLeaseSessions(deps.StateDir, take.Leases) → _ = take
// witness: internal/tools/lease_sessions.go | removeLeaseSessions(dir, func(acquiredAt string) bool { return acquiredAt == v.AcquiredAt }) → removeLeaseSessions(dir, func(string) bool { return true })
func TestLeaseTool_LATook_SaysWhoseIdleCopyWent(t *testing.T) {
	const repo, acquired = "https://github.com/acme/web", "2026-10-23T18:00:00Z"
	orch := &warmPoolOrchestrator{max: 1}
	orch.add(4)
	orch.containers[0].lock, orch.containers[0].lease = "reserved", leaseTestLease
	ssh := &leaseStubSSH{fn: func(command string) ([]byte, error) {
		switch {
		case strings.Contains(command, "@@zcp-lease activity"):
			return []byte("@@zcp-lease activity 1792756800 \n@@zcp-lease status\n@@zcp-lease unpushed\n0\n@@zcp-lease only-here\n\n@@zcp-lease only-here-read 0\n@@zcp-lease preview\n" +
				`{"version":"v9.500.0","formats":[1],"capabilities":["env","activity"]}` + "\n@@zcp-devsup version 0\n" +
				`{"format":1,"declaration":{"version":1},"servers":{}}` + "\n@@zcp-devsup status 0\n"), nil
		case strings.Contains(command, "rev-list --count"):
			return []byte("0\n"), nil
		}
		return nil, nil
	}}
	hs := httptest.NewServer(orch)
	t.Cleanup(hs.Close)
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
	t.Setenv(servingFileEnv, quiet)
	recordLeaseSessions(stateDir, []ops.LeaseView{{Alias: "devpool-4", AcquiredAt: acquired}})
	// Another conversation acquired the container's next lease meanwhile.
	const next = "2026-12-24T08:00:00Z"
	nextRaw, err := json.Marshal(leaseSession{PID: 1, AcquiredAt: next})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, leaseSessionsDir, "devpool-4", "1.json"), nextRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	deps := leaseDeps(mock, "proj-1", stateDir, func(_, token string) ops.SwarmAPI { return platform.NewSwarmClient(hs.URL, token, hs.Client()) }, nil, ssh)
	deps.ConversationsSilent = conversationsSilent(stateDir, "own")
	var background sync.WaitGroup
	deps.Warm.Go = background.Go
	t.Cleanup(background.Wait)
	registerLease(srv, deps, testhttp.Own(t), runtime.Info{}, serverWork{})

	res := callTool(t, srv, "zerops_lease", map[string]any{"action": "acquire", "pool": "devpool", "repo": repo, "branch": "new-work"})

	text := getTextContent(t, res)
	if res.IsError {
		t.Fatalf("acquire: %s", text)
	}
	got := leaseResultOf(t, text)
	if len(got.Leases) != 1 || got.Leases[0].Branch != "new-work" {
		t.Fatalf("leases = %+v, want one of new-work", got.Leases)
	}
	for _, want := range []string{"Pool devpool was full, so zcp released devpool-4 of office-hours: nobody had used it for ", " and all its work is pushed.",
		"zerops_lease action=acquire pool=devpool branch=office-hours takes a copy of it again."} {
		if !strings.Contains(got.NextActions, want) {
			t.Errorf("nextActions lack %q:\n%s", want, got.NextActions)
		}
	}
	if sessions := readLeaseSessions(stateDir, "devpool-4"); len(sessions) != 1 || sessions[0].AcquiredAt != next {
		t.Errorf("sessions of devpool-4 = %+v, want the next lease's alone", sessions)
	}
}
