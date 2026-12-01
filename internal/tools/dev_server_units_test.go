package tools

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops/devservertest"
	"github.com/zeropsio/zcp/internal/runtime"
)

// witness: internal/tools/dev_server.go | r.DraftURL = copyURL → r.PreviewURL = copyURL
func TestDevServer_DSTLeasePreview_OneAddressAndReservedPorts(t *testing.T) {
	// non-parallel: the Mate status path is process environment.
	t.Setenv(mate.EnvStatusFile, filepath.Join(t.TempDir(), "status.json"))
	const (
		declaration = `{"version":1,"previewPortBase":9000,"servers":[{"name":"devpool","port":3999,"command":"npx --yes node-http-server@9.0.2 --port 3999","service":"devpool","preview":true},{"name":"dos","port":3000,"command":"python3 -m http.server 3000","service":"devpool"}]}`
		draftURL    = "https://devpool-abc1-9003.prg1.zerops.app"
	)
	tests := []struct {
		name        string
		args        map[string]any
		inMate      bool
		wantError   bool
		want        []string
		wantDraft   string
		wantPreview string
	}{
		{
			name:      "the running Mate draft has a Draft address",
			args:      map[string]any{"action": "status", "hostname": "devpool-3", "name": "devpool"},
			inMate:    true,
			want:      []string{"Draft address in a browser at " + draftURL},
			wantDraft: draftURL,
		},
		{
			name:        "a standalone lease keeps its address field",
			args:        map[string]any{"action": "status", "hostname": "devpool-3", "name": "devpool"},
			wantPreview: draftURL,
		},
		{
			name: "a non-preview server names the one Draft address",
			args: map[string]any{"action": "start", "hostname": "devpool-3", "name": "dos"},
			want: []string{"dos has no public address", "preview port 9003", "devpool at " + draftURL,
				"already serves this checkout", "reload " + draftURL, `"preview": true`},
		},
		{
			name:      "a pool preview port is reserved",
			args:      map[string]any{"action": "start", "hostname": "devpool-3", "name": "collision", "command": "python3 -m http.server 9002", "port": 9002},
			wantError: true,
			want:      []string{"Port 9002 is reserved", "9001 through 9010", "Draft address is " + draftURL},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeDevpoolLeaseFile(t, dir)
			container := devservertest.NewSupervised(declaration)
			container.Servers["devpool"].PreviewPort = 9003
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterDevServer(srv, DevServerDeps{
				Client: leasePoolMock(true), HTTPClient: okHTTP, ProjectID: "proj-1",
				SSH: container, StateDir: dir, vouch: vouchHeld, RtInfo: runtime.Info{MateEnabled: tt.inMate},
			})

			result := callTool(t, srv, "zerops_dev_server", tt.args)
			text := getTextContent(t, result)
			if result.IsError != tt.wantError {
				t.Errorf("error = %v, want %v: %s", result.IsError, tt.wantError, text)
			}
			if container.Declaration != declaration {
				t.Errorf("declaration changed:\n%s", container.Declaration)
			}
			if tt.wantError {
				for _, want := range tt.want {
					if !strings.Contains(text, want) {
						t.Errorf("result does not contain %q: %s", want, text)
					}
				}
				return
			}
			var got struct {
				Message      string          `json:"message"`
				DraftURL     string          `json:"draftUrl"`
				PreviewURL   string          `json:"previewUrl"`
				SubdomainURL string          `json:"subdomainUrl"`
				PublicAccess json.RawMessage `json:"publicAccess"`
			}
			if err := json.Unmarshal([]byte(text), &got); err != nil {
				t.Fatalf("parse result: %v", err)
			}
			for _, want := range tt.want {
				if !strings.Contains(got.Message, want) {
					t.Errorf("message does not contain %q: %s", want, got.Message)
				}
			}
			if got.DraftURL != tt.wantDraft || got.PreviewURL != tt.wantPreview {
				t.Errorf("Draft/Preview addresses = %q/%q, want %q/%q", got.DraftURL, got.PreviewURL, tt.wantDraft, tt.wantPreview)
			}
			if tt.wantDraft == "" && tt.wantPreview == "" && (got.SubdomainURL != "" || len(got.PublicAccess) != 0) {
				t.Errorf("public claims = preview %q, subdomain %q, access %s; want none", got.PreviewURL, got.SubdomainURL, got.PublicAccess)
			}
			t.Logf("Draft address %q, Preview address %q", got.DraftURL, got.PreviewURL)
		})
	}
}

// witness: internal/ops/dev_server.go | runtimeEntry := p.lease != nil && !isDeclared && leaseHasDeclaredPreview(ds.Declared, p.lease.Pool) → runtimeEntry := false
// witness: internal/ops/dev_server.go | if runtimeEntry && !ds.Supervisor.Supports(devsup.CapabilityRun) { → if false {
func TestDevServer_DSTLeaseRuntime_StartDoesNotEditRepository(t *testing.T) {
	const declaration = `{"version":1,"previewPortBase":9000,"servers":[{"name":"devpool","port":3999,"command":"python3 -m http.server 3999","service":"devpool","preview":true}]}`
	dir := t.TempDir()
	writeDevpoolLeaseFile(t, dir)
	container := devservertest.NewSupervised(declaration)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDevServer(srv, DevServerDeps{
		Client: leasePoolMock(true), HTTPClient: okHTTP, ProjectID: "proj-1",
		SSH: container, StateDir: dir, vouch: vouchHeld,
	})

	first := callTool(t, srv, "zerops_dev_server", map[string]any{
		"action": "start", "hostname": "devpool-3", "name": "dos",
		"command": "python3 -m http.server 3000", "port": 3000, "healthPath": "/ready",
	})
	if first.IsError {
		t.Fatalf("first start: %s", getTextContent(t, first))
	}
	second := callTool(t, srv, "zerops_dev_server", map[string]any{
		"action": "start", "hostname": "devpool-3", "name": "dos",
	})
	if second.IsError {
		t.Fatalf("second start: %s", getTextContent(t, second))
	}
	if container.Declaration != declaration {
		t.Fatalf("lease start changed the tracked declaration:\n%s", container.Declaration)
	}
	state := container.Servers["dos"]
	if state == nil || state.Source != "runtime" || state.Command != "python3 -m http.server 3000" || state.Port != 3000 || state.HealthPath != "/ready" {
		t.Fatalf("runtime state = %+v", state)
	}

	olderDir := t.TempDir()
	writeDevpoolLeaseFile(t, olderDir)
	older := devservertest.NewSupervised(declaration)
	capabilities := older.Capabilities[:0]
	for _, capability := range older.Capabilities {
		if capability != "run" {
			capabilities = append(capabilities, capability)
		}
	}
	older.Capabilities = capabilities
	olderServer := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDevServer(olderServer, DevServerDeps{
		Client: leasePoolMock(true), HTTPClient: okHTTP, ProjectID: "proj-1",
		SSH: older, StateDir: olderDir, vouch: vouchHeld,
	})
	refused := callTool(t, olderServer, "zerops_dev_server", map[string]any{
		"action": "start", "hostname": "devpool-3", "name": "dos",
		"command": "python3 -m http.server 3000", "port": 3000,
	})
	refusal := getTextContent(t, refused)
	if !refused.IsError || !strings.Contains(refusal, "does not list run") || !strings.Contains(refusal, "roll the pool out") {
		t.Fatalf("older supervisor refusal = %s", refusal)
	}
	if older.Declaration != declaration || older.Servers["dos"] != nil {
		t.Fatalf("refused start changed state: declaration %s, server %+v", older.Declaration, older.Servers["dos"])
	}
}
