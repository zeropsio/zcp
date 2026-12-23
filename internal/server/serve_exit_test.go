package server

import (
	"context"
	"io"
	"os"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/knowledge"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
)

// witness: internal/server/server.go | 	s.stopWithin(exitDrainBound) → 	_ = exitDrainBound
func TestServeExit_SE1_TheSessionsEndWaitsForTheServersWork(t *testing.T) {
	// Non-parallel: os.Stdin is the session serve reads, and t.Chdir keeps
	// New's state directory under TempDir.
	t.Chdir(t.TempDir())
	in, session, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stdin
	os.Stdin = in
	t.Cleanup(func() {
		os.Stdin = orig
		_ = in.Close()
	})
	store, err := knowledge.GetEmbeddedStore()
	if err != nil {
		t.Fatalf("knowledge store: %v", err)
	}
	srv := New(context.Background(), platform.NewMock().WithProject(&platform.Project{ID: "p1", Name: "test"}).WithServices(nil),
		&auth.Info{ProjectID: "p1", Key: func() string { return "test" }, APIHost: "localhost"}, store, platform.NewMockLogFetcher(), nil, nil, runtime.Info{}, nil)

	// The server's work in flight — a callers pass's reservation, handed
	// the server's own stop and spawn (tools.WithServerWorkForWorkflow) —
	// stops leasing once told to, and finishes the reservation it holds.
	told, recorded := make(chan struct{}), make(chan struct{})
	srv.background.Go(func() {
		<-srv.stopped
		close(told)
		<-recorded
	})
	served := make(chan error, 1)
	go func() { served <- srv.Run(context.Background(), io.Discard) }()

	// The provider's turn ends: the session's input closes.
	_ = session.Close()
	select {
	case <-told:
	case <-time.After(10 * time.Second):
		t.Fatal("the session ended but the server's work was never told to stop")
	}
	select {
	case <-served:
		t.Fatal("serve exited while the server's work was still finishing")
	case <-time.After(200 * time.Millisecond):
	}
	close(recorded)
	select {
	case <-served:
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not exit once the server's work ended")
	}
}

// witness: internal/server/server.go | handed := &tools.HandedCalls{Go: s.background.Go} → handed := &tools.HandedCalls{}
// witness: internal/server/server.go | srv.AddReceivingMiddleware(receive, handed.Middleware, s.observe(), → srv.AddReceivingMiddleware(s.observe(), receive, handed.Middleware,
func TestServeExit_SE2_AHandedCallIsTheServersWorkUntilItsEnd(t *testing.T) {
	// Non-parallel: t.Chdir keeps New's state directory under TempDir.
	t.Chdir(t.TempDir())
	store, err := knowledge.GetEmbeddedStore()
	if err != nil {
		t.Fatalf("knowledge store: %v", err)
	}
	api := platform.ServiceStack{ID: "se2", Name: "api", Status: platform.ReadServiceStatus("ACTIVE"),
		ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}}
	mock := platform.NewMock().WithProject(&platform.Project{ID: "p1", Name: "test"}).
		WithServices([]platform.ServiceStack{api}).WithService(&api).
		WithProcess(&platform.Process{ID: "proc-restart-se2", Status: platform.ProcessStatusRunning})
	told := &recordingEmitter{}
	srv := New(context.Background(), mock, &auth.Info{ProjectID: "p1", Key: func() string { return "test" }, APIHost: "localhost"},
		store, platform.NewMockLogFetcher(), nil, nil, runtime.Info{}, told)
	session, _ := connect(t, srv.MCPServer())
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "zerops_manage",
		Arguments: map[string]any{"action": "restart", "serviceHostname": "api", "follow": false}})
	if err != nil || result.IsError {
		t.Fatalf("the restart answered %+v (%v), want its process handed back", result, err)
	}
	ended := make(chan struct{})
	go func() { srv.WaitBackground(); close(ended) }()
	select {
	case <-ended:
		t.Fatal("the server's work ended while the handed call ran")
	case <-time.After(200 * time.Millisecond):
	}
	if len(told.events) != 0 {
		t.Errorf("telemetry was told %+v while the handed call ran", told.events)
	}
	mock.WithProcess(&platform.Process{ID: "proc-restart-se2", Status: platform.ProcessStatusFinished})
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the handed call did not end with its process")
	}
	if len(told.events) != 1 {
		t.Errorf("telemetry was told %d calls once the handed one ended, want one", len(told.events))
	}
}
