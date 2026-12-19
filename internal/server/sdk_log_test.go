package server

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// lockedBuffer is a bytes.Buffer the SDK's goroutines and the test share.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestSDKLog_SL1_DiscoverBeforeInitializeIsRefusedQuietly: Claude Code probes
// server/discover before initialize at every session start (every active
// customer Mate's MCP log, 2026-12-13..18); the SDK still refuses it — the
// answer the client reads before it initializes — but zcp's log holds no
// line for it, while tools/list before initialize stays logged as the SDK's
// error.
// witness: internal/server/sdk_log.go | 	if isDiscoverProbe(r) { → 	if isDiscoverProbe(r) && false {
func TestSDKLog_SL1_DiscoverBeforeInitializeIsRefusedQuietly(t *testing.T) {
	t.Parallel()
	var logged lockedBuffer
	srv := mcp.NewServer(&mcp.Implementation{Name: "zcp", Version: "test"},
		&mcp.ServerOptions{Logger: slog.New(sdkLogHandler{slog.NewTextHandler(&logged, nil)})})
	st, ct := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(t.Context(), st, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	conn, err := ct.Connect(t.Context())
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	for i, method := range []string{discoverMethod, "tools/list"} {
		id, err := jsonrpc.MakeID(float64(i + 1))
		if err != nil {
			t.Fatalf("make id: %v", err)
		}
		if err := conn.Write(t.Context(), &jsonrpc.Request{ID: id, Method: method}); err != nil {
			t.Fatalf("write %s: %v", method, err)
		}
		msg, err := conn.Read(t.Context())
		if err != nil {
			t.Fatalf("read the answer to %s: %v", method, err)
		}
		resp, ok := msg.(*jsonrpc.Response)
		if !ok || resp.Error == nil {
			t.Fatalf("%s before initialize answered %#v, want the SDK's refusal", method, msg)
		}
	}
	got := logged.String()
	if strings.Contains(got, discoverMethod) {
		t.Errorf("log = %q, want no line for %s", got, discoverMethod)
	}
	if !strings.Contains(got, sdkLogMethodBeforeInitialize) || !strings.Contains(got, "method=tools/list") {
		t.Errorf("log = %q, want the SDK's error for tools/list before initialize", got)
	}
}
