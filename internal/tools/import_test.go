// Tests for: import.go — zerops_import MCP tool handler.

package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

func TestImportTool_Content(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithImportResult(&platform.ImportResult{
			ProjectID:   "proj-1",
			ProjectName: "myproject",
			ServiceStacks: []platform.ImportedServiceStack{
				{ID: "svc-1", Name: "api", Processes: []platform.Process{
					{ID: "p-1", ActionName: "serviceStackImport", Status: "RUNNING"},
				}},
			},
		}).
		WithProcess(&platform.Process{
			ID:         "p-1",
			ActionName: "serviceStackImport",
			Status:     platform.ProcessStatusFinished,
		})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterImport(srv, mock, "proj-1", testEngine(t), "", nil, runtime.Info{})

	yaml := "services:\n  - hostname: api\n    type: nodejs@20\n"
	result := callTool(t, srv, "zerops_import", map[string]any{"content": yaml})

	if result.IsError {
		t.Errorf("unexpected IsError: %s", getTextContent(t, result))
	}

	var parsed ops.ImportResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &parsed); err != nil {
		t.Fatalf("parse result: %v", err)
	}
	if parsed.Summary == "" {
		t.Error("expected non-empty summary after polling")
	}
	if len(parsed.Processes) != 1 {
		t.Fatalf("expected 1 process, got %d", len(parsed.Processes))
	}
	if parsed.Processes[0].Status != platform.ProcessStatusFinished {
		t.Errorf("process status = %s, want FINISHED", parsed.Processes[0].Status)
	}
}

func TestImportTool_MissingContentAndFile(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock()

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterImport(srv, mock, "proj-1", testEngine(t), "", nil, runtime.Info{})

	result := callTool(t, srv, "zerops_import", nil)

	if !result.IsError {
		t.Error("expected IsError when no content or filePath is provided")
	}
}

func TestImportTool_PollMultipleSuccess(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithImportResult(&platform.ImportResult{
			ProjectID:   "proj-1",
			ProjectName: "myproject",
			ServiceStacks: []platform.ImportedServiceStack{
				{ID: "svc-1", Name: "api", Processes: []platform.Process{
					{ID: "p-1", ActionName: "serviceStackImport", Status: "PENDING"},
				}},
				{ID: "svc-2", Name: "db", Processes: []platform.Process{
					{ID: "p-2", ActionName: "serviceStackImport", Status: "PENDING"},
				}},
			},
		}).
		WithProcess(&platform.Process{
			ID:     "p-1",
			Status: platform.ProcessStatusFinished,
		}).
		WithProcess(&platform.Process{
			ID:     "p-2",
			Status: platform.ProcessStatusFinished,
		})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterImport(srv, mock, "proj-1", testEngine(t), "", nil, runtime.Info{})

	yaml := "services:\n  - hostname: api\n    type: nodejs@20\n  - hostname: db\n    type: postgresql@16\n"
	result := callTool(t, srv, "zerops_import", map[string]any{"content": yaml})

	if result.IsError {
		t.Errorf("unexpected IsError: %s", getTextContent(t, result))
	}

	var parsed ops.ImportResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &parsed); err != nil {
		t.Fatalf("parse result: %v", err)
	}
	if parsed.Summary != "All 2 processes completed successfully" {
		t.Errorf("summary = %q, want 'All 2 processes completed successfully'", parsed.Summary)
	}
	for i, p := range parsed.Processes {
		if p.Status != platform.ProcessStatusFinished {
			t.Errorf("process[%d] status = %s, want FINISHED", i, p.Status)
		}
	}
}

// witness: internal/tools/import.go | ops.TellStarted(ctx, started...) → ops.TellStarted(ctx, started[:1]...)
func TestImportTool_PFHandBackAll_NamesEveryProcess(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		mock := platform.NewMock().WithPushes(make(chan struct{})).
			WithImportResult(&platform.ImportResult{ProjectID: "proj-1", ServiceStacks: []platform.ImportedServiceStack{
				{ID: "svc-1", Name: "api", Processes: []platform.Process{{ID: "hb-import-1", ActionName: "stack.create", Status: "PENDING"}}},
				{ID: "svc-2", Name: "db", Processes: []platform.Process{{ID: "hb-import-2", ActionName: "stack.create", Status: "PENDING"}}},
			}}).
			WithProcess(&platform.Process{ID: "hb-import-1", Status: platform.ProcessStatusRunning}).
			WithProcess(&platform.Process{ID: "hb-import-2", Status: platform.ProcessStatusRunning})
		srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
		srv.AddReceivingMiddleware((&HandedCalls{}).Middleware)
		RegisterImport(srv, mock, "proj-1", testEngine(t), "", nil, runtime.Info{})
		text := getTextContent(t, callTool(t, srv, "zerops_import", map[string]any{"follow": false,
			"content": "services:\n  - hostname: api\n    type: nodejs@20\n  - hostname: db\n    type: postgresql@16\n"}))
		var handed handedAnswer
		if err := json.Unmarshal([]byte(text), &handed); err != nil || !slices.Equal(handed.Processes, []ops.StartedProcess{
			{ProcessID: "hb-import-1", Action: "stack.create", Status: "PENDING", Service: "api"},
			{ProcessID: "hb-import-2", Action: "stack.create", Status: "PENDING", Service: "db"},
		}) {
			t.Errorf("answer %s, want both processes", text)
		}
		mock.WithProcess(&platform.Process{ID: "hb-import-1", Status: platform.ProcessStatusFinished}).
			WithProcess(&platform.Process{ID: "hb-import-2", Status: platform.ProcessStatusFinished})
		time.Sleep(time.Minute) // the handed call sees the ends and stops
	})
}

func TestImportTool_PollPartialFailure(t *testing.T) {
	t.Parallel()
	failReason := "service type not found"
	mock := platform.NewMock().
		WithImportResult(&platform.ImportResult{
			ProjectID:   "proj-1",
			ProjectName: "myproject",
			ServiceStacks: []platform.ImportedServiceStack{
				{ID: "svc-1", Name: "api", Processes: []platform.Process{
					{ID: "p-1", ActionName: "serviceStackImport", Status: "PENDING"},
				}},
				{ID: "svc-2", Name: "db", Processes: []platform.Process{
					{ID: "p-2", ActionName: "serviceStackImport", Status: "PENDING"},
				}},
			},
		}).
		WithProcess(&platform.Process{
			ID:     "p-1",
			Status: platform.ProcessStatusFinished,
		}).
		WithProcess(&platform.Process{
			ID:         "p-2",
			Status:     platform.ProcessStatusFailed,
			FailReason: &failReason,
		})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterImport(srv, mock, "proj-1", testEngine(t), "", nil, runtime.Info{})

	yaml := "services:\n  - hostname: api\n    type: nodejs@20\n  - hostname: db\n    type: postgresql@16\n"
	result := callTool(t, srv, "zerops_import", map[string]any{"content": yaml})

	if result.IsError {
		t.Errorf("unexpected IsError: %s", getTextContent(t, result))
	}

	var parsed ops.ImportResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &parsed); err != nil {
		t.Fatalf("parse result: %v", err)
	}
	if parsed.Summary != "1/2 processes completed, 1 failed" {
		t.Errorf("summary = %q, want '1/2 processes completed, 1 failed'", parsed.Summary)
	}
	if parsed.Processes[1].Status != platform.ProcessStatusFailed {
		t.Errorf("process[1] status = %s, want FAILED", parsed.Processes[1].Status)
	}
	if parsed.Processes[1].FailReason == nil || *parsed.Processes[1].FailReason != failReason {
		t.Errorf("process[1] failReason = %v, want %q", parsed.Processes[1].FailReason, failReason)
	}
}

func TestImportTool_NoWorkflowSession_Blocked(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock()
	stateDir := t.TempDir()
	engine := workflow.NewEngine(stateDir, workflow.EnvLocal, nil)

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterImport(srv, mock, "proj-1", engine, stateDir, nil, runtime.Info{})

	result := callTool(t, srv, "zerops_import", map[string]any{"content": "services:\n  - hostname: api\n    type: nodejs@20\n"})
	if !result.IsError {
		t.Error("expected IsError when no workflow context")
	}
	text := getTextContent(t, result)
	if !strings.Contains(text, "WORKFLOW_REQUIRED") {
		t.Errorf("expected WORKFLOW_REQUIRED, got: %s", text)
	}
}

func TestImportTool_WithWorkflowSession_Succeeds(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithImportResult(&platform.ImportResult{
			ProjectID:   "proj-1",
			ProjectName: "myproject",
			ServiceStacks: []platform.ImportedServiceStack{
				{ID: "svc-1", Name: "api", Processes: []platform.Process{
					{ID: "p-1", ActionName: "serviceStackImport", Status: "RUNNING"},
				}},
			},
		}).
		WithProcess(&platform.Process{ID: "p-1", Status: platform.ProcessStatusFinished})

	dir := t.TempDir()
	engine := workflow.NewEngine(dir, workflow.EnvLocal, nil)
	if _, err := engine.Start("proj-1", "develop", "test"); err != nil {
		t.Fatalf("start session: %v", err)
	}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterImport(srv, mock, "proj-1", engine, dir, nil, runtime.Info{})

	result := callTool(t, srv, "zerops_import", map[string]any{"content": "services:\n  - hostname: api\n    type: nodejs@20\n"})
	if result.IsError {
		t.Errorf("unexpected IsError with active session: %s", getTextContent(t, result))
	}
}

func TestImportTool_WithWorkSession_Succeeds(t *testing.T) {
	mock := platform.NewMock().
		WithImportResult(&platform.ImportResult{
			ProjectID:   "proj-1",
			ProjectName: "myproject",
			ServiceStacks: []platform.ImportedServiceStack{
				{ID: "svc-1", Name: "api", Processes: []platform.Process{
					{ID: "p-1", ActionName: "serviceStackImport", Status: "RUNNING"},
				}},
			},
		}).
		WithProcess(&platform.Process{ID: "p-1", Status: platform.ProcessStatusFinished})

	stateDir := t.TempDir()
	ws := workflow.NewWorkSession("proj-1", "container", "test", []string{"appdev"})
	if err := workflow.SaveWorkSession(stateDir, ws); err != nil {
		t.Fatalf("save work session: %v", err)
	}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterImport(srv, mock, "proj-1", nil, stateDir, nil, runtime.Info{})

	result := callTool(t, srv, "zerops_import", map[string]any{"content": "services:\n  - hostname: api\n    type: nodejs@20\n"})
	if result.IsError {
		t.Errorf("unexpected IsError with develop marker: %s", getTextContent(t, result))
	}
}

// A Mate's project holds one zcp service, the Mate's own container (spec-mate
// §6.6): an import into it that declares another — inline or from a file —
// is refused naming it, and nothing is imported. Outside a Mate a zcp service
// imports as any other.
func TestImportTool_RefusesAZcpServiceIntoAMate(t *testing.T) {
	t.Parallel()
	const zcpYAML = "services:\n  - hostname: api\n    type: nodejs@20\n  - hostname: helper\n    type: zcp@1\n"
	tests := []struct {
		name   string
		mate   bool
		input  map[string]any
		refuse bool
	}{
		{"a zcp service into a Mate", true, map[string]any{"content": zcpYAML}, true},
		{"a zcp service from a file into a Mate", true, map[string]any{"filePath": "FILE"}, true},
		{"a runtime into a Mate", true, map[string]any{"content": "services:\n  - hostname: api\n    type: nodejs@20\n"}, false},
		{"a zcp service outside a Mate", false, map[string]any{"content": zcpYAML}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if tt.input["filePath"] == "FILE" {
				path := filepath.Join(t.TempDir(), "import.yaml")
				if err := os.WriteFile(path, []byte(zcpYAML), 0o600); err != nil {
					t.Fatal(err)
				}
				tt.input = map[string]any{"filePath": path}
			}
			mock := platform.NewMock().
				WithImportResult(&platform.ImportResult{ProjectID: "proj-1", ServiceStacks: []platform.ImportedServiceStack{{ID: "svc-1", Name: "api"}}})
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			registerImport(srv, mock, "proj-1", testEngine(t), "", nil, runtime.Info{MateEnabled: tt.mate}, nil)
			result := callTool(t, srv, "zerops_import", tt.input)
			text := getTextContent(t, result)
			if !tt.refuse {
				if result.IsError {
					t.Errorf("refused: %s", text)
				}
				return
			}
			if !result.IsError || !strings.Contains(text, "helper") || !strings.Contains(text, "holds one Mate") {
				t.Errorf("want a refusal naming helper, got: %s", text)
			}
			if mock.CallCounts["ImportServices"] != 0 {
				t.Error("a refused import reached the platform")
			}
		})
	}
}

// TestImportTool_IMGitBuild_RefusesAGitBuildIntoAMate: inside a Mate a runtime built
// straight from git (any host) is refused before anything applies, naming
// the ask; outside a Mate, or without buildFromGit, the import goes on.
// witness: internal/tools/import.go | if len(builds) == 0 { → if len(builds) >= 0 {
// witness: internal/ops/bundle/group_shape.go | strings.ToLower(name), "recipe-"), "-app") → strings.ToLower(name), "recipe-"), "")
func TestImportTool_IMGitBuild_RefusesAGitBuildIntoAMate(t *testing.T) {
	t.Parallel()
	const gitYAML = "project:\n  envVariables:\n    A: b\nservices:\n  - hostname: docs\n    type: nodejs@22\n    buildFromGit: https://github.com/zeropsio/docs@kh-mate\n"
	tests := []struct {
		name   string
		mate   bool
		yaml   string
		refuse bool
	}{
		{"a GitHub build into a Mate", true, gitYAML, true},
		{"another host into a Mate", true, "services:\n  - hostname: web\n    type: static\n    buildFromGit: https://gitlab.com/acme/web\n", true},
		{"a runtime without git into a Mate", true, "services:\n  - hostname: api\n    type: nodejs@20\n", false},
		{"a GitHub build outside a Mate", false, gitYAML, false},
		{"a build address with a credential", true, "services:\n  - hostname: api\n    type: nodejs@22\n    buildFromGit: https://x-access-token:sekret-9f3a@github.com/acme/api\n", true},
		{"a git build beside a service whose type is no string", true, "project:\n  envVariables:\n    A: b\nservices:\n  - hostname: api\n    type: nodejs@22\n    buildFromGit: https://github.com/acme/api\n  - hostname: odd\n    type:\n      name: nodejs\n", true},
		{"the bundled mailpit utility into a Mate", true, mailpitImportYAML(t), false},
		{"mailpit from the repository our recipes build it from", true, "services:\n  - hostname: mailpit\n    type: go@1\n    buildFromGit: https://github.com/zerops-recipe-apps/mailpit-app\n", false},
		{"an app repository that is no dev tool", true, "services:\n  - hostname: shop\n    type: go@1\n    buildFromGit: https://github.com/zerops-recipe-apps/shop-app\n", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mock := platform.NewMock().
				WithImportResult(&platform.ImportResult{ProjectID: "proj-1", ServiceStacks: []platform.ImportedServiceStack{{ID: "svc-1", Name: "docs"}}})
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			registerImport(srv, mock, "proj-1", testEngine(t), "", nil, runtime.Info{MateEnabled: tt.mate}, nil)
			result := callTool(t, srv, "zerops_import", map[string]any{"content": tt.yaml})
			text := getTextContent(t, result)
			if !tt.refuse {
				if result.IsError {
					t.Errorf("refused: %s", text)
				}
				return
			}
			if !result.IsError || !strings.Contains(text, "zerops_origin action=request") || !strings.Contains(text, "Nothing was imported") {
				t.Errorf("want a refusal naming the ask, got: %s", text)
			}
			if strings.Contains(text, "sekret") || strings.Contains(text, "github.com/acme") || strings.Contains(text, "zeropsio/docs") {
				t.Errorf("the refusal repeats a build address: %s", text)
			}
			for call, n := range mock.CallCounts {
				if n != 0 {
					t.Errorf("a refused import called the platform: %s x%d", call, n)
				}
			}
		})
	}
}

// TestImportTool_IMDocFirst_AForbiddenDocumentIsRefusedBeforeTheWorkflow: a git
// build into a Mate is refused for what it is with no workflow open.
// witness: internal/tools/import.go | if blocked := refuseGitBuildInAMate(rt, input); blocked != nil { → if blocked := refuseGitBuildInAMate(rt, input); blocked != nil && engine.HasActiveSession() {
func TestImportTool_IMDocFirst_AForbiddenDocumentIsRefusedBeforeTheWorkflow(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	registerImport(srv, platform.NewMock(), "proj-1", workflow.NewEngine(stateDir, workflow.EnvLocal, nil), stateDir, nil, runtime.Info{MateEnabled: true}, nil)

	result := callTool(t, srv, "zerops_import", map[string]any{"content": "services:\n  - hostname: lint\n    type: nodejs@22\n    buildFromGit: https://github.com/acme/lint\n"})
	if text := getTextContent(t, result); !result.IsError || !strings.Contains(text, "straight from git") || strings.Contains(text, "WORKFLOW_REQUIRED") {
		t.Errorf("want the document's own refusal, got: %s", text)
	}
}

// mailpitImportYAML is the bundled mailpit recipe's import document, as an
// agent following internal/knowledge/recipes/mailpit.md imports it.
func mailpitImportYAML(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("../knowledge/recipes/mailpit.import.yml")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestOverrideRecipeSteer_AsksOnlyForWhatLanded: an override's steer speaks
// for a service only once its every process finished — a failed or
// canceled change landed nothing the recipe could carry.
func TestOverrideRecipeSteer_AsksOnlyForWhatLanded(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		processes []ops.ImportProcessOutput
		wantAsked []string
	}{
		{"finished", []ops.ImportProcessOutput{{Service: "search", Status: platform.ProcessStatusFinished}}, []string{"search"}},
		{"failed", []ops.ImportProcessOutput{{Service: "search", Status: platform.ProcessStatusFailed}}, nil},
		{"canceled", []ops.ImportProcessOutput{{Service: "search", Status: platform.ProcessStatusCanceled}}, nil},
		{"still running", []ops.ImportProcessOutput{{Service: "search", Status: platform.ProcessStatusRunning}}, nil},
		{"one of a service's processes failed", []ops.ImportProcessOutput{
			{Service: "search", Status: platform.ProcessStatusFinished},
			{Service: "search", Status: platform.ProcessStatusFailed},
			{Service: "db", Status: platform.ProcessStatusFinished},
		}, []string{"db"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var asked []string
			steer := func(_ context.Context, host string) string {
				asked = append(asked, host)
				return host + " differs"
			}
			got := overrideRecipeSteer(context.Background(), steer, &ops.ImportResult{Processes: tt.processes})
			if !slices.Equal(asked, tt.wantAsked) || len(got) != len(tt.wantAsked) {
				t.Errorf("asked %v (said %v), want %v", asked, got, tt.wantAsked)
			}
		})
	}
}

// TestImportTool_BoxCapacityFailure_NamesTheRegionRule — a Zerops Box can be
// created only in a project in region prg1 (owner-stated platform fact,
// 2026-10-24); in any other region its create fails with the platform's "not
// enough hardware capacity" message (live: ny1, 5 of 5 on 2026-10-24, and on
// 2026-10-23), which reads like a passing shortage. The import keeps the
// message as is and adds a warning naming the rule — for a Box failing that
// way only, read from the import YAML and the polled processes, with no read
// of the project's region (spec-workflows.md §8 PS-10).
func TestImportTool_BoxCapacityFailure_NamesTheRegionRule(t *testing.T) {
	t.Parallel()
	const capacity = "containerAction: Sorry, there is currently not enough hardware capacity to run your container. If the issue persists, please contact support."
	tests := []struct {
		name     string
		boxType  string
		boxFail  string
		apiFail  string
		wantWarn bool
	}{
		{"a Box failing on capacity, bare type", "zbox@1", capacity, "", true},
		{"a Box failing on capacity, prefixed type", "ubuntu/zbox@1", capacity, "", true},
		{"a Box failing on something else", "ubuntu/zbox@1", "serviceStackTypeNotFound: service stack type not found", "", false},
		{"a runtime failing on capacity", "ubuntu/zbox@1", "", capacity, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			proc := func(id, reason string) *platform.Process {
				if reason == "" {
					return &platform.Process{ID: id, Status: platform.ProcessStatusFinished}
				}
				r := reason
				return &platform.Process{ID: id, Status: platform.ProcessStatusFailed, FailReason: &r}
			}
			mock := platform.NewMock().
				WithImportResult(&platform.ImportResult{
					ProjectID: "proj-1", ProjectName: "myproject",
					ServiceStacks: []platform.ImportedServiceStack{
						{ID: "svc-box", Name: "box", Processes: []platform.Process{{ID: "p-box", ActionName: "stack.create", Status: "PENDING"}}},
						{ID: "svc-api", Name: "api", Processes: []platform.Process{{ID: "p-api", ActionName: "stack.create", Status: "PENDING"}}},
					},
				}).
				WithProcess(proc("p-box", tt.boxFail)).
				WithProcess(proc("p-api", tt.apiFail))
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterImport(srv, mock, "proj-1", testEngine(t), "", nil, runtime.Info{})

			yaml := "services:\n  - hostname: box\n    type: " + tt.boxType + "\n  - hostname: api\n    type: nodejs@22\n"
			result := callTool(t, srv, "zerops_import", map[string]any{"content": yaml})
			text := getTextContent(t, result)
			if result.IsError {
				t.Fatalf("unexpected IsError: %s", text)
			}
			var parsed ops.ImportResult
			if err := json.Unmarshal([]byte(text), &parsed); err != nil {
				t.Fatalf("parse result: %v", err)
			}
			for _, p := range parsed.Processes {
				want := map[string]string{"box": tt.boxFail, "api": tt.apiFail}[p.Service]
				if want != "" && (p.FailReason == nil || *p.FailReason != want) {
					t.Errorf("%s failReason = %v, want the platform's message as is: %q", p.Service, p.FailReason, want)
				}
			}
			warns := strings.Join(parsed.Warnings, "\n")
			named := strings.Contains(warns, "prg1") && strings.Contains(warns, "box") && strings.Contains(warns, "Zerops Box")
			if named != tt.wantWarn {
				t.Errorf("region rule named = %v, want %v; warnings: %v", named, tt.wantWarn, parsed.Warnings)
			}
		})
	}
}
