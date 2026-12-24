package tools

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
)

// BW-REFUSED — A wait whose read Zerops refuses answers the refusal in Zerops' words with the process id, never a timeout.
// witness: internal/tools/manage.go | case ctx.Err() != nil, known && pe.Code == platform.ErrAPITimeout: → case err != nil:
// witness: internal/tools/deploy_poll.go | result.TimedOut, result.Refused = cut.TimedOut, cut.Refused → result.TimedOut = cut.Refused != ""
func TestWait_BWRefused_SaysTheRefusalWithItsProcess(t *testing.T) {
	t.Parallel()
	refusal := platform.NewPlatformError(platform.ErrPermissionDenied, "Insufficient permissions", "")
	for _, tc := range []struct {
		tool, processID string
		args            map[string]any
	}{
		{"zerops_manage", "proc-restart-svc-1", map[string]any{"action": "restart", "serviceHostname": "api"}},
		{"zerops_delete", "proc-delete-svc-1", map[string]any{"serviceHostname": "api", "consent": "api"}},
		{"zerops_scale", "proc-scale-svc-1", map[string]any{"serviceHostname": "api", "minRam": 1}},
		{"zerops_env", "", map[string]any{"action": "set", "serviceHostname": "api", "variables": []string{"KEY=value"}, "skipRestart": true, "sensitive": false}},
		{"zerops_subdomain", "", map[string]any{"serviceHostname": "api", "action": "enable"}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			t.Parallel()
			api := platform.ServiceStack{ID: "svc-1", Name: "api", Status: platform.ReadServiceStatus("ACTIVE"),
				ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"},
				Ports:                []platform.Port{{Port: 3000, Protocol: "tcp"}}}
			client := platform.NewMock().WithServices([]platform.ServiceStack{api}).WithService(&api).
				WithProject(&platform.Project{ID: "proj-1", Name: "demo", SubdomainHost: "abc1.prg1.zerops.app"}).
				WithAutoscalingProcess(&platform.Process{ID: "proc-scale-svc-1", Status: platform.ProcessStatusPending}).
				WithError("GetProcess", refusal)
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterManage(srv, client, "proj-1", runtime.Info{})
			RegisterDelete(srv, client, "proj-1", "", nil, runtime.Info{}, nil)
			RegisterScale(srv, client, "proj-1", runtime.Info{}, nil)
			RegisterEnv(srv, client, "proj-1", "zcp")
			RegisterSubdomain(srv, client, okHTTP, "proj-1", "", runtime.Info{})
			result := callTool(t, srv, tc.tool, tc.args)
			text := getTextContent(t, result)
			var answer struct {
				ID      string `json:"id"`
				Process *struct {
					ID string `json:"id"`
				} `json:"process"`
				TimedOut bool `json:"timedOut"`
			}
			if err := json.Unmarshal([]byte(text), &answer); err != nil || result.IsError {
				t.Fatalf("answer %s: %v", text, err)
			}
			id := answer.ID
			if answer.Process != nil {
				id = answer.Process.ID
			}
			if id == "" || (tc.processID != "" && id != tc.processID) {
				t.Fatalf("process id %q in %s", id, text)
			}
			if !strings.Contains(text, "Zerops refused to read process "+id+": Insufficient permissions (PERMISSION_DENIED)") {
				t.Errorf("the refusal is not said: %s", text)
			}
			if answer.TimedOut || strings.Contains(text, "timed out") || strings.Contains(text, "poll window") {
				t.Errorf("a refusal reads as a timeout: %s", text)
			}
		})
	}
	t.Run("deploy", func(t *testing.T) {
		t.Parallel()
		client := platform.NewMock().WithError("ListServiceAppVersions", refusal)
		result := &ops.DeployResult{Status: "BUILD_TRIGGERED", TargetService: "api", TargetServiceID: "svc-1"}
		KeptCallDeps{Client: client, ProjectID: "proj-1"}.followDeploy(t.Context(), result, "", nil)
		if !strings.Contains(result.Refused, "Zerops refused to read the build of this deploy: Insufficient permissions (PERMISSION_DENIED)") || result.TimedOut || !result.EndUnknown() {
			t.Errorf("refused %q, timed out %v: want the refusal, and no timeout", result.Refused, result.TimedOut)
		}
	})
}
