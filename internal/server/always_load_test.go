package server

import (
	"context"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/knowledge"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
)

// witness: internal/server/always_load.go | copied.Meta[antigravityAlwaysLoad] = true → copied.Meta[antigravityAlwaysLoad] = false
func TestAlwaysLoadTools_AL1_EveryListedToolIsMarked(t *testing.T) {
	// Non-parallel: t.Chdir keeps server.New's state directory under TempDir.
	t.Chdir(t.TempDir())
	store, err := knowledge.GetEmbeddedStore()
	if err != nil {
		t.Fatalf("knowledge store: %v", err)
	}
	mock := platform.NewMock().WithProject(&platform.Project{ID: "p1", Name: "test"}).WithServices(nil)
	authInfo := &auth.Info{ProjectID: "p1", Key: func() string { return "test" }, APIHost: "localhost"}
	srv := New(context.Background(), mock, authInfo, store, platform.NewMockLogFetcher(), nil, nil, runtime.Info{}, nil)
	st, ct := mcp.NewInMemoryTransports()
	if _, err := srv.MCPServer().Connect(t.Context(), st, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0.1"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	listed, err := session.ListTools(t.Context(), &mcp.ListToolsParams{})
	if err != nil || len(listed.Tools) == 0 {
		t.Fatalf("tools/list = %+v, %v", listed, err)
	}
	for _, tool := range listed.Tools {
		if tool.Meta["antigravity/alwaysLoad"] != true {
			t.Errorf("%s: _meta = %v, want antigravity/alwaysLoad true", tool.Name, tool.Meta)
		}
	}
}
