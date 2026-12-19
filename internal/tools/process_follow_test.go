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

// witness: internal/tools/import.go | 	case len(unseen) > 0 || len(unread) > 0: → 	case false:
func TestImportTool_PFImport_AProcessNotSeenToEndIsNamed(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithImportResult(&platform.ImportResult{
			ProjectID: "proj-1",
			ServiceStacks: []platform.ImportedServiceStack{
				{ID: "svc-1", Name: "api", Processes: []platform.Process{{ID: "p-1", ActionName: "stack.create", Status: "PENDING"}}},
				{ID: "svc-2", Name: "db", Processes: []platform.Process{{ID: "p-2", ActionName: "stack.create", Status: "PENDING"}}},
			},
		}).
		WithProcess(&platform.Process{ID: "p-1", Status: platform.ProcessStatusFinished})
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterImport(srv, mock, "proj-1", testEngine(t), "", nil, runtime.Info{})
	result := callTool(t, srv, "zerops_import", map[string]any{"content": "services:\n  - hostname: api\n    type: nodejs@20\n  - hostname: db\n    type: postgresql@16\n"})
	var parsed ops.ImportResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &parsed); err != nil {
		t.Fatalf("parse result: %v", err)
	}
	if strings.Contains(parsed.Summary, "All") || !strings.Contains(parsed.Summary, "p-2 (stack.create db") {
		t.Errorf("summary = %q, want p-2 named as not seen to end", parsed.Summary)
	}
	if parsed.NextActions != nextActionImportUnseen {
		t.Errorf("next = %q, want the follow of the unseen processes", parsed.NextActions)
	}
}

// witness: internal/tools/workflow_launch_production.go | proc, err := ops.FollowProcess(ctx, admin, pid, nil) → proc, err := ops.PollProcess(ctx, admin, pid, nil)
func TestPollImportedServices_PFLaunch_AStoppedFollowIsAWarningNotAFailure(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().WithError("GetProcess", platform.NewPlatformError(platform.ErrAPITimeout, "no answer", ""))
	state := &launchState{ImportedServices: []importedServiceEntry{{ID: "svc1", Name: "app", ProcessIDs: []string{"p1"}}}}
	if err := pollImportedServices(t.Context(), mock, state); err != nil {
		t.Fatalf("a follow that stopped failed the launch: %v", err)
	}
	if len(state.Warnings) != 1 || !strings.Contains(state.Warnings[0], "p1") || !strings.Contains(state.Warnings[0], "app") {
		t.Errorf("warnings = %v, want app's p1 named as still running", state.Warnings)
	}
}
