package server

import (
	"context"
	"fmt"
	"io"
	"log/slog"
)

// newLogger is the logger of zcp's MCP server and the SDK it runs on, written
// to w at ZCP_LOG_LEVEL's level, without the SDK's line for a client's
// server/discover probe (sdkLogHandler).
func newLogger(w io.Writer) *slog.Logger {
	return slog.New(sdkLogHandler{slog.NewTextHandler(w, &slog.HandlerOptions{Level: logLevel()})})
}

// sdkLogMethodBeforeInitialize is the go-sdk's message for a request it
// refuses before the client's initialize (mcp.ServerSession.handle).
const sdkLogMethodBeforeInitialize = "method invalid during initialization"

// discoverMethod is the request a client on a newer MCP protocol sends
// before initialize, to learn what the server speaks.
const discoverMethod = "server/discover"

// sdkLogHandler writes every record its handler writes except the SDK's
// error for server/discover before initialize: Claude Code probes it at every
// session start, the SDK's refusal is the answer it reads and it goes on to
// initialize, so the line is no error of zcp's, yet the agent's MCP log
// showed it as one in every session. Any other method before initialize
// stays an error.
type sdkLogHandler struct{ slog.Handler }

func (h sdkLogHandler) Handle(ctx context.Context, r slog.Record) error {
	if isDiscoverProbe(r) {
		return nil
	}
	if err := h.Handler.Handle(ctx, r); err != nil {
		return fmt.Errorf("write log record: %w", err)
	}
	return nil
}

func (h sdkLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return sdkLogHandler{h.Handler.WithAttrs(attrs)}
}

func (h sdkLogHandler) WithGroup(name string) slog.Handler {
	return sdkLogHandler{h.Handler.WithGroup(name)}
}

// isDiscoverProbe reports whether r is the SDK refusing server/discover
// before initialize.
func isDiscoverProbe(r slog.Record) bool {
	if r.Message != sdkLogMethodBeforeInitialize {
		return false
	}
	probe := false
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "method" {
			probe = a.Value.String() == discoverMethod
			return false
		}
		return true
	})
	return probe
}
