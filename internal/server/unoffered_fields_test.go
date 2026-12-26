package server

import (
	"context"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/knowledge"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/tools"
)

// witness: internal/server/unoffered_fields.go | delete(copied.Properties, field) → _ = field
func TestToolsList_UF1_AMateIsNotOfferedFieldsItRefuses(t *testing.T) {
	// Non-parallel: t.Chdir keeps server.New's state directory under TempDir.
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	store, err := knowledge.GetEmbeddedStore()
	if err != nil {
		t.Fatalf("knowledge store: %v", err)
	}
	mate := runtime.Info{InContainer: true, ServiceID: "s1", MateEnabled: true}
	fields := tools.UnofferedFields(mate)["zerops_workflow"]
	if len(fields) == 0 {
		t.Fatal("no unoffered fields in a Mate")
	}
	for _, tc := range []struct {
		name    string
		rt      runtime.Info
		offered bool
	}{
		{"Mate", mate, false},
		{"container without a Mate", runtime.Info{InContainer: true, ServiceID: "s1"}, true},
		{"laptop", runtime.Info{}, true},
	} {
		mock := platform.NewMock().WithProject(&platform.Project{ID: "p1", Name: "test"}).WithServices(nil)
		authInfo := &auth.Info{ProjectID: "p1", Key: func() string { return "test" }, APIHost: "localhost"}
		srv := New(context.Background(), mock, authInfo, store, platform.NewMockLogFetcher(), nil, nil, tc.rt, nil)
		t.Cleanup(srv.Stop)
		st, ct := mcp.NewInMemoryTransports()
		if _, err := srv.MCPServer().Connect(t.Context(), st, nil); err != nil {
			t.Fatalf("%s: server connect: %v", tc.name, err)
		}
		session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0.1"}, nil).Connect(t.Context(), ct, nil)
		if err != nil {
			t.Fatalf("%s: client connect: %v", tc.name, err)
		}
		t.Cleanup(func() { _ = session.Close() })
		listed, err := session.ListTools(t.Context(), &mcp.ListToolsParams{})
		if err != nil {
			t.Fatalf("%s: tools/list: %v", tc.name, err)
		}
		found := false
		for _, tool := range listed.Tools {
			if tool.Name != "zerops_workflow" {
				continue
			}
			found = true
			properties := tool.InputSchema.(map[string]any)["properties"].(map[string]any)
			for _, field := range fields {
				if _, ok := properties[field]; ok != tc.offered {
					t.Errorf("%s: field %s offered = %v, want %v", tc.name, field, ok, tc.offered)
				}
			}
			for _, field := range []string{"action", "runtimeScaling"} {
				if properties[field] == nil {
					t.Errorf("%s: %s is not offered", tc.name, field)
				}
			}
		}
		if !found {
			t.Fatalf("%s: zerops_workflow is not listed", tc.name)
		}
		if tc.offered {
			continue
		}
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "zerops_workflow", Arguments: map[string]any{
			"action": "git-push-setup", "service": "appdev", "remoteUrl": "https://github.com/a/b.git", "gitToken": "x",
		}})
		if err != nil || !res.IsError {
			t.Fatalf("a call with an unoffered field = %+v, %v, want the handler's refusal", res, err)
		}
		if text := res.Content[0].(*mcp.TextContent).Text; !strings.Contains(text, "HQ") {
			t.Errorf("refusal = %q, want the handler's words about HQ", text)
		}
	}
}
