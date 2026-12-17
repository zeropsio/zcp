package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/runtime"
)

const staleAgents = "# My own notes\n\n<!-- ZCP:BEGIN -->\nDescribe each pushed revision.\n<!-- ZCP:END -->\n\nKept below.\n"

func workAgentsRoot(t *testing.T) (string, runtime.Info) {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, ".zcp", "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(staleAgents), 0o600); err != nil {
		t.Fatal(err)
	}
	return root, runtime.Info{InContainer: true, MateEnabled: true, ServiceName: "zcp", StateDir: stateDir}
}

// WA-RELEASE: zcp work's start rewrites AGENTS.md's managed block with the
// release's text and keeps what lies outside the markers.
// witness: cmd/zcp/work_agents.go | rt.ProjectName = name → rt.ProjectName = ""
func TestRefreshAgentsAtWork_WaRelease_RewritesManagedBlock(t *testing.T) {
	t.Parallel()
	root, rt := workAgentsRoot(t)
	refreshAgentsAtWork(t.Context(), workAgents{
		rt:          rt,
		chief:       func() bool { return false },
		projectName: func(context.Context) (string, error) { return "App - Tim", nil },
		logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	b, err := os.ReadFile(filepath.Join(root, "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	got := string(b)
	if strings.Contains(got, "Describe each pushed revision") {
		t.Errorf("the managed block still carries the old text:\n%s", got)
	}
	for _, want := range []string{"# My own notes\n", "\nKept below.\n", "**Tim**", "<!-- ZCP:BEGIN -->", "<!-- ZCP:END -->"} {
		if !strings.Contains(got, want) {
			t.Errorf("AGENTS.md lacks %q:\n%s", want, got)
		}
	}
}

// WA-NAMELESS: without the project's name the release-start refresh writes
// nothing, so no block without the Mate's identity line is ever written.
// witness: cmd/zcp/work_agents.go | name, err := d.projectName(ctx) → name, err := "x", error(nil); _ = d.projectName
func TestRefreshAgentsAtWork_WaNameless_WritesNothing(t *testing.T) {
	t.Parallel()
	root, rt := workAgentsRoot(t)
	refreshAgentsAtWork(t.Context(), workAgents{
		rt:          rt,
		chief:       func() bool { return false },
		projectName: func(context.Context) (string, error) { return "", errors.New("no answer") },
		logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	b, err := os.ReadFile(filepath.Join(root, "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != staleAgents {
		t.Errorf("AGENTS.md changed without a project name:\n%s", b)
	}
}
