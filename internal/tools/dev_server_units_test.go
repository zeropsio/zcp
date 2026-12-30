package tools

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/devservertest"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// witness: internal/tools/dev_server.go | serve only the intended public directory, never the repository root → serve the repository root
func TestDevServer_DSTStatic_CommandGuidanceProtectsGitHistory(t *testing.T) {
	guidance := devServerInputSchema().Properties["command"].Description
	for _, want := range []string{
		"serve only the intended public directory",
		"never the repository root",
		"Before sharing a Draft, verify",
		"blocks access to Git metadata (.git)",
	} {
		if !strings.Contains(guidance, want) {
			t.Errorf("command guidance lacks %q", want)
		}
	}
}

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
	if !refused.IsError || !strings.Contains(refusal, "does not list run") || !strings.Contains(refusal, "acquire the branch again") {
		t.Fatalf("older supervisor refusal = %s", refusal)
	}
	if older.Declaration != declaration || older.Servers["dos"] != nil {
		t.Fatalf("refused start changed state: declaration %s, server %+v", older.Declaration, older.Servers["dos"])
	}
}

// witness: internal/ops/lease_overlay.go | r.Set[name] = append(r.Set[name], PartReach{Part: part, At: at}) → r.Set[name] = append(r.Set[name], PartReach{Part: part, At: wired})
func TestDevServerTool_WRSet_NamesThePartNeverTheValue(t *testing.T) {
	restore := ops.OverrideHTTPReadyConfigForTest(1*time.Millisecond, 50*time.Millisecond)
	defer restore()
	dir := t.TempDir()
	writeWiringLeases(t, dir)
	for pool, stage := range map[string]string{"hqpool": "hqstage", "webpool": "webstage", "apipool": "apistage"} {
		meta := &workflow.ServiceMeta{Hostname: pool, DevPool: &workflow.DevPoolRef{ServiceID: "svc-" + pool}, Stages: []topology.StageRef{{Hostname: stage}}}
		if err := workflow.WriteServiceMeta(dir, meta); err != nil {
			t.Fatal(err)
		}
	}
	c := devservertest.NewSupervised(`{"version":1,"servers":[{"name":"web","port":3000,"command":"pnpm dev"}]}`)
	c.YAML = `zerops:
  - setup: webpool
    run:
      envVariables:
        HQ_URL: http://reader:p4ssw0rd@hqstage:4000/api
        API_HOST: apistage
`
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDevServer(srv, DevServerDeps{Client: leasePoolMock(false), HTTPClient: okHTTP, ProjectID: "proj-1", SSH: c, StateDir: dir, vouch: vouchHeld})

	result := callTool(t, srv, "zerops_dev_server", map[string]any{"action": "start", "hostname": "webpool-3", "name": "web"})
	text := getTextContent(t, result)
	if result.IsError {
		t.Fatalf("start: %s", text)
	}
	var got struct {
		Message string `json:"message"`
		Reaches struct {
			Set                map[string][]ops.PartReach `json:"set"`
			LeftToContainerEnv []string                   `json:"leftToContainerEnv"`
		} `json:"reaches"`
	}
	if err := json.Unmarshal([]byte(text), &got); err != nil {
		t.Fatalf("parse result: %v\n%s", err, text)
	}
	want := []ops.PartReach{{Part: "hqstage", At: "node-id-7.runtime.hqpool.zerops"}}
	if !slices.Equal(got.Reaches.Set["HQ_URL"], want) || len(got.Reaches.Set) != 1 {
		t.Errorf("reaches.set = %v, want HQ_URL reaching hqstage at hqpool-7's container hostname", got.Reaches.Set)
	}
	if !slices.Equal(got.Reaches.LeftToContainerEnv, []string{"API_HOST"}) {
		t.Errorf("reaches.leftToContainerEnv = %v, want [API_HOST]", got.Reaches.LeftToContainerEnv)
	}
	if !strings.Contains(got.Message, "HQ_URL") || !strings.Contains(got.Message, "API_HOST") {
		t.Errorf("message %q names neither variable", got.Message)
	}
	if got := c.Overlay()["HQ_URL"]; got != "http://reader:p4ssw0rd@node-id-7.runtime.hqpool.zerops:4000/api" {
		t.Errorf("the overlay sets HQ_URL = %q, want the value wired to hqpool-7", got)
	}
	for _, secret := range []string{"p4ssw0rd", "hq-secret", "web-secret"} {
		if strings.Contains(text, secret) {
			t.Errorf("the result carries %q:\n%s", secret, text)
		}
	}
}
