package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// witness: internal/tools/env_pool.go | if l.Pool == pool { → if l.Pool != pool {
// witness: internal/tools/env_pool.go | keeps the value it started with until zerops_dev_server action=restart hostname=<lease> → has the new value
func TestEnvChange_EPHeld_APoolsAnswerNamesTheLeasesThatKeepTheOldValue(t *testing.T) {
	t.Parallel()
	const restart = "keeps the value it started with until zerops_dev_server action=restart hostname=<lease>"
	tests := []struct {
		name       string
		leases     bool
		unread     bool
		args       map[string]any
		want, miss []string
	}{
		{
			name: "a set names the pool's held leases and no other pool's", leases: true,
			args: map[string]any{"action": "set", "serviceHostname": "apipool", "variables": []any{"FEATURE=on"}},
			want: []string{restart, "Held now: apipool-1 (login), apipool-2 (main)."},
			miss: []string{"webpool-3", "origin/main"},
		},
		{
			name: "a delete names them too", leases: true,
			args: map[string]any{"action": "delete", "serviceHostname": "apipool", "variables": []any{"DATABASE_URL"}, "skipRestart": true},
			want: []string{restart, "Held now: apipool-1 (login), apipool-2 (main).", "the key is deleted"},
			miss: []string{"the value is stored"},
		},
		{
			name: "a request says it before the person saves", leases: true,
			args: map[string]any{"action": "request", "serviceHostname": "apipool", "key": "MAPS_KEY", "label": "Maps key", "why": "Draws the map."},
			want: []string{"Once saved: ", restart, "Held now: apipool-1 (login), apipool-2 (main)."},
		},
		{
			name: "a pool with no held lease says so",
			args: map[string]any{"action": "set", "serviceHostname": "apipool", "variables": []any{"FEATURE=on"}},
			want: []string{"No lease of it is held now."},
		},
		{
			name: "a lease record that cannot be read hides no lease", leases: true, unread: true,
			args: map[string]any{"action": "set", "serviceHostname": "apipool", "variables": []any{"FEATURE=on"}},
			want: []string{restart, "zerops_lease action=status names the held leases."},
			miss: []string{"Held now", "No lease"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			text := poolEnvAnswer(t, tt.leases, tt.unread, tt.args)
			for _, want := range tt.want {
				if !strings.Contains(text, want) {
					t.Errorf("answer misses %q:\n%s", want, text)
				}
			}
			for _, miss := range tt.miss {
				if strings.Contains(text, miss) {
					t.Errorf("answer says %q:\n%s", miss, text)
				}
			}
		})
	}
}

// witness: internal/tools/env_pool.go | a branch without the line merges origin/main first → nothing else is needed
func TestEnvChange_EPDeleted_AHeldLeaseGetsMainsValueThroughItsBranch(t *testing.T) {
	t.Parallel()
	text := poolEnvAnswer(t, true, false, map[string]any{"action": "delete", "serviceHostname": "apipool", "variables": []any{"DATABASE_URL"}})
	for _, want := range []string{"DATABASE_URL is no longer apipool's own variable", "from the zerops.yaml of its own branch", "a branch without the line merges origin/main first"} {
		if !strings.Contains(text, want) {
			t.Errorf("answer misses %q:\n%s", want, text)
		}
	}
}

// EP-UNBORN — A variable set on a main's preview a Draft adds, which the
// project does not run yet, is refused with where the merge takes it from; a
// name no pair has is refused with the services there are.
// witness: internal/tools/env.go | convertError(unbornStageError(err, options.stateDir, input.ServiceHostname)) → convertError(err)
// witness: internal/tools/unborn_stage.go | slices.Contains(meta.StageHostnames(), host) → !slices.Contains(meta.StageHostnames(), "")
func TestEnvChange_EPUnborn_AStageADraftAddsTakesItsVariablesFromItsEntry(t *testing.T) {
	t.Parallel()
	for host, want := range map[string]string{
		"webstage": "webstage does not run in this project yet",
		"wbstage":  "Available services: ",
	} {
		t.Run(host, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{
				Hostname: "webpool", DevPool: &workflow.DevPoolRef{ServiceID: "svc-web"}, Mode: topology.PlanModeStandard, BootstrappedAt: "2026-12-24",
				Stages: []topology.StageRef{{Hostname: "webstage", SetupName: "web"}}, HQ: &workflow.HQRepoRef{AppID: "app-1", Repo: "web"},
			}); err != nil {
				t.Fatal(err)
			}
			mock := platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc-web", Name: "webpool", Status: platform.ReadServiceStatus("ACTIVE")}})
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterEnv(srv, mock, "proj-1", "zcp", WithVaultAsks(stateDir))
			result := callTool(t, srv, "zerops_env", map[string]any{"action": "set", "serviceHostname": host, "variables": []any{"API_URL=http://apistage:3000"}})
			if text := getTextContent(t, result); !result.IsError || !strings.Contains(text, want) {
				t.Errorf("answer = %s, want a refusal saying %q", text, want)
			}
		})
	}
}

// poolEnvAnswer is the nextActions of a zerops_env call on pool apipool;
// leases holds two leases of it and one of webpool, unread breaks one record.
func poolEnvAnswer(t *testing.T, leases, unread bool, args map[string]any) string {
	t.Helper()
	stateDir := t.TempDir()
	if leases {
		writeLeaseRecordFile(t, stateDir, "apipool", "svc-api", "ctr-1", 1, "login")
		writeLeaseRecordFile(t, stateDir, "apipool", "svc-api", "ctr-2", 2, "")
		writeLeaseRecordFile(t, stateDir, "webpool", "svc-web", "ctr-3", 3, "login")
	}
	if unread {
		if err := os.WriteFile(filepath.Join(stateDir, "leases", "apipool-2.json"), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mock := platform.NewMock().
		WithProject(&platform.Project{ID: "proj-1", Name: "p", Status: "ACTIVE"}).
		WithServices([]platform.ServiceStack{swarmPoolService("svc-api", "apipool", "ACTIVE"), swarmPoolService("svc-web", "webpool", "ACTIVE")}).
		WithServiceEnv("svc-api", []platform.ServiceEnvVar{{ID: "env-1", Key: "DATABASE_URL", Content: "postgres"}}).
		WithProcess(&platform.Process{ID: "proc-envset-svc-api", Status: platform.ProcessStatusFinished}).
		WithProcess(&platform.Process{ID: "proc-envdel-env-1", Status: platform.ProcessStatusFinished})
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterEnv(srv, mock, "proj-1", "zcp", WithVaultAsks(stateDir))
	result := callTool(t, srv, "zerops_env", args)
	text := getTextContent(t, result)
	if result.IsError {
		t.Fatalf("zerops_env failed: %s", text)
	}
	var resp struct {
		NextActions string `json:"nextActions"`
	}
	if err := json.Unmarshal([]byte(text), &resp); err != nil {
		t.Fatalf("parse: %v\n%s", err, text)
	}
	return resp.NextActions
}
