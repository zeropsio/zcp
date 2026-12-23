package tools

import (
	"encoding/json"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
)

// handBackServer serves the tools that follow a process over one service.
func handBackServer(client platform.Client) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	srv.AddReceivingMiddleware((&HandedCalls{}).Middleware)
	RegisterManage(srv, client, "proj-1", runtime.Info{})
	RegisterDelete(srv, client, "proj-1", "", nil, runtime.Info{}, nil)
	RegisterScale(srv, client, "proj-1", runtime.Info{}, nil)
	RegisterSubdomain(srv, client, okHTTP, "proj-1", "", runtime.Info{})
	RegisterProcess(srv, client, "proj-1")
	return srv
}

// witness: internal/tools/handback.go | if follow { → if follow || !follow {
// witness: internal/tools/handback.go | answer.Results = append(answer.Results, answerText(handed.answer)) → _ = answerText(handed.answer)
func TestHandBack_PFHandBack_AnswersTheIdsAndTheWaitBringsTheResult(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		tool, process, result string
		args                  map[string]any
	}{
		{"zerops_manage", "proc-restart-", "nextActions", map[string]any{"action": "restart", "serviceHostname": "api", "follow": false}},
		{"zerops_delete", "proc-delete-", "FINISHED", map[string]any{"serviceHostname": "api", "consent": "api", "follow": "false"}},
		{"zerops_scale", "proc-scale-", "nextActions", map[string]any{"serviceHostname": "api", "minRam": 1, "follow": false}},
		{"zerops_subdomain", "proc-subdomain-enable-", "subdomainUrls", map[string]any{"serviceHostname": "api", "action": "enable", "follow": false}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				serviceID := "hb-" + tc.tool
				id := tc.process + serviceID
				api := platform.ServiceStack{ID: serviceID, Name: "api", Status: platform.ReadServiceStatus("ACTIVE"),
					ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"},
					Ports:                []platform.Port{{Port: 3000, Protocol: "tcp"}}}
				running := platform.Process{ID: id, ActionName: "stack.act", Status: platform.ProcessStatusRunning}
				client := platform.NewMock().WithPushes(make(chan struct{})).
					WithServices([]platform.ServiceStack{api}).WithService(&api).
					WithProject(&platform.Project{ID: "proj-1", Name: "demo", SubdomainHost: "abc1.prg1.zerops.app"}).
					WithAutoscalingProcess(&platform.Process{ID: id, Status: platform.ProcessStatusPending}).
					WithProcess(&running)
				srv := handBackServer(client)

				var handed handedAnswer
				text := getTextContent(t, callTool(t, srv, tc.tool, tc.args))
				if err := json.Unmarshal([]byte(text), &handed); err != nil || len(handed.Processes) != 1 || handed.Processes[0].ProcessID != id {
					t.Fatalf("answer %s, want %s handed back while it runs", text, id)
				}
				if !strings.Contains(handed.NextActions, id) || !strings.Contains(handed.Message, "not ended") {
					t.Errorf("answer %s does not say what to ask next", text)
				}

				ended := running
				ended.Status = platform.ProcessStatusFinished
				client.WithProcess(&ended)
				var waited struct {
					Settled bool              `json:"settled"`
					Results []json.RawMessage `json:"results"`
				}
				text = getTextContent(t, callTool(t, srv, "zerops_process", map[string]any{"action": "wait", "processIds": []string{id}}))
				if err := json.Unmarshal([]byte(text), &waited); err != nil || !waited.Settled || len(waited.Results) != 1 {
					t.Fatalf("wait answered %s, want the end and the call's result", text)
				}
				if got := string(waited.Results[0]); !strings.Contains(got, tc.result) {
					t.Errorf("the call's result %s, want its %s", got, tc.result)
				}
			})
		})
	}
}

// witness: internal/tools/handback.go | return handed.answer, nil, err → return jsonResult("not ended"), nil, err
func TestHandBack_PFHandBackNone_ACallThatStartedNothingAnswersAsAnyOther(t *testing.T) {
	t.Parallel()
	srv := handBackServer(platform.NewMock().WithServices(nil))
	result := callTool(t, srv, "zerops_manage", map[string]any{"action": "restart", "serviceHostname": "gone", "follow": false})
	if text := getTextContent(t, result); !result.IsError || strings.Contains(text, "not ended") {
		t.Errorf("answer %s, want the refusal", text)
	}
}
