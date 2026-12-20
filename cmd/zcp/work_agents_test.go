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
	"time"

	"github.com/zeropsio/zcp/internal/content"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/testexec"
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

// WA-RELEASE: zcp work's start writes the release's text into zcp's rules
// file and moves AGENTS.md off the old managed block, keeping what lies
// outside the markers.
// witness: cmd/zcp/work_agents.go | rt.ProjectName = name → rt.ProjectName = name[:0]
func TestRefreshAgentsAtWork_WaRelease_RewritesManagedBlock(t *testing.T) {
	t.Parallel()
	root, rt := workAgentsRoot(t)
	refreshAgentsAtWork(t.Context(), workAgents{
		rt:          rt,
		committed:   func(context.Context) bool { return true },
		agentConfig: func(runtime.Info) {},
		chief:       func() (bool, error) { return false, nil },
		projectName: func(context.Context) (string, error) { return "App - Tim", nil },
		logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	b, err := os.ReadFile(filepath.Join(root, "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(b), "# My own notes\n\n"+content.MateRulesPointer+"\nKept below.\n"; got != want {
		t.Errorf("AGENTS.md =\n%s\nwant\n%s", got, want)
	}
	rules, err := os.ReadFile(content.MateRulesPath(root))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rules), "**Tim**") || strings.Contains(string(rules), "Describe each pushed revision") {
		t.Errorf("the rules file lacks the release's text:\n%s", rules)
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
		committed:   func(context.Context) bool { return true },
		agentConfig: func(runtime.Info) {},
		chief:       func() (bool, error) { return false, nil },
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

// WA-CHIEF-UNKNOWN: when HQ does not say whether this Mate is the Chief, the
// release-start refresh writes nothing rather than guess the project's block.
// witness: cmd/zcp/work_agents.go | chief, err := d.chief() → chief, err := d.chief(); err = nil
func TestRefreshAgentsAtWork_WaChiefUnknown_WritesNothing(t *testing.T) {
	t.Parallel()
	root, rt := workAgentsRoot(t)
	refreshAgentsAtWork(t.Context(), workAgents{
		rt:          rt,
		committed:   func(context.Context) bool { return true },
		agentConfig: func(runtime.Info) {},
		chief:       func() (bool, error) { return false, errors.New("hq did not answer") },
		projectName: func(context.Context) (string, error) { return "App - Tim", nil },
		logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	b, err := os.ReadFile(filepath.Join(root, "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != staleAgents {
		t.Errorf("AGENTS.md changed with the Chief unknown:\n%s", b)
	}
}

// WA-COMMITTED: a candidate's zcp work, started before the loader commits
// it, writes nothing until the agents' zcp is this zcp.
// witness: cmd/zcp/work_agents.go | if !d.committed(ctx) { → if false {
func TestRefreshAgentsAtWork_WaCommitted_CandidateWritesNothing(t *testing.T) {
	t.Parallel()
	root, rt := workAgentsRoot(t)
	refreshAgentsAtWork(t.Context(), workAgents{
		rt:          rt,
		committed:   func(context.Context) bool { return false },
		agentConfig: func(runtime.Info) { t.Error("a candidate wrote the agents' configuration") },
		chief:       func() (bool, error) { return false, nil },
		projectName: func(context.Context) (string, error) { return "App - Tim", nil },
		logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	b, err := os.ReadFile(filepath.Join(root, "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != staleAgents {
		t.Errorf("AGENTS.md changed before the commit:\n%s", b)
	}
}

// WA-CONFIG: the committed zcp's work start writes the agents' configuration
// even when HQ and Zerops answer nothing the instructions need.
// witness: cmd/zcp/work_agents.go | d.agentConfig(rt) → _ = rt
func TestRefreshAgentsAtWork_WaConfig_WritesTheAgentsConfiguration(t *testing.T) {
	t.Parallel()
	_, rt := workAgentsRoot(t)
	var got []runtime.Info
	refreshAgentsAtWork(t.Context(), workAgents{
		rt:          rt,
		committed:   func(context.Context) bool { return true },
		agentConfig: func(rt runtime.Info) { got = append(got, rt) },
		chief:       func() (bool, error) { return false, errors.New("no answer") },
		projectName: func(context.Context) (string, error) { return "", errors.New("no answer") },
		logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if len(got) != 1 || got[0] != rt {
		t.Errorf("agent configuration written for %v, want once for %v", got, rt)
	}
}

// WA-SAME: the agents' zcp is this zcp only when it is the same file.
// witness: cmd/zcp/work_agents.go | os.SameFile(a, s) → os.SameFile(a, a) || s == nil
func TestWaitCommitted_WaSame_OtherBinaryIsNot(t *testing.T) {
	t.Parallel()
	other := filepath.Join(t.TempDir(), "zcp")
	if err := testexec.WriteFile(other, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if waitCommitted(ctx, other) {
		t.Error("another binary read as this zcp")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "zcp")
	if err := os.Symlink(self, link); err != nil {
		t.Fatal(err)
	}
	if !waitCommitted(t.Context(), link) {
		t.Error("a link to this binary did not read as this zcp")
	}
}
