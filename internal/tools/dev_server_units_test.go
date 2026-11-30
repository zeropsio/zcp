package tools

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/ops/devservertest"
)

// witness: internal/tools/dev_server.go | explainLeasePreview(resp, states) → _ = states
// witness: internal/ops/dev_server.go | if leasePreviewPortReserved(p, want.Port) { → if false {
func TestDevServer_DSTLeasePreview_OneAddressAndReservedPorts(t *testing.T) {
	const (
		declaration = `{"version":1,"previewPortBase":9000,"servers":[{"name":"devpool","port":3999,"command":"npx --yes node-http-server@9.0.2 --port 3999","service":"devpool","preview":true},{"name":"dos","port":3000,"command":"python3 -m http.server 3000","service":"devpool"}]}`
		draftURL    = "https://devpool-abc1-9003.prg1.zerops.app"
	)
	tests := []struct {
		name      string
		args      map[string]any
		wantError bool
		want      []string
	}{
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
				SSH: container, StateDir: dir, vouch: vouchHeld,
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
			if got.PreviewURL != "" || got.SubdomainURL != "" || len(got.PublicAccess) != 0 {
				t.Errorf("public claims = preview %q, subdomain %q, access %s; want none", got.PreviewURL, got.SubdomainURL, got.PublicAccess)
			}
		})
	}
}
