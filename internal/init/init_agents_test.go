package init_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	zcpinit "github.com/zeropsio/zcp/internal/init"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/testexec"
)

// openCodeBeforeCodemode is the opencode.json an OpenCode Mate set up before
// zcp wrote codemode (read on one, 2026-12-20).
const openCodeBeforeCodemode = `{
  "$schema": "https://opencode.ai/config.json",
  "mcp": {"zerops": {"type": "local", "command": ["zcp", "serve"], "enabled": true}},
  "permission": {"zerops_*": "allow"},
  "instructions": ["AGENTS.md"]
}
`

// claudeAtRunTime is a ~/.claude.json and settings.json as Claude Code and its
// person leave them in a running Mate: a project-local server, an approved key.
const (
	claudeAtRunTime = `{"mcpServers":{"zerops":{"command":"zcp","args":["serve"],"old":true}},"projects":{"/var/www":{"mcpServers":{"mine":{"command":"mine"}},"allowedTools":["Bash"]}},"customApiKeyResponses":{"approved":["k"],"rejected":[]}}`
	claudeSettings  = `{"model":"opus","hooks":{"Stop":[]}}`
)

// AA-REFRESH: a running Mate gets the agents' zcp server entries from the
// environment it is given, and nothing else of theirs changes.
// witness: internal/init/init_container.go | LookPath: look, → LookPath: adapters.DefaultLookPath,
// witness: internal/init/init_container.go | 	}, true) → 	}, false)
// witness: internal/init/init_container.go | if err := generateAgentsShell(baseDir, rt); err != nil { → if err := error(nil); err != nil {
func TestRunAgentAdapters_AARefresh_WritesOnlyTheServerEntries(t *testing.T) {
	home := t.TempDir()
	bin := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", filepath.Join(t.TempDir(), "bare"))
	t.Setenv("ANTHROPIC_API_KEY", "")
	for name, version := range map[string]string{"opencode": "2.6.4", "codex": "codex-cli 0.140.0"} {
		if err := testexec.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\necho '"+version+"'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	openCodeConfig := filepath.Join(home, ".config", "opencode", "opencode.json")
	claudeJSON := filepath.Join(home, ".claude.json")
	settings := filepath.Join(home, ".claude", "settings.json")
	for path, body := range map[string]string{openCodeConfig: openCodeBeforeCodemode, claudeJSON: claudeAtRunTime, settings: claudeSettings} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	container := map[string]string{"PATH": bin}
	project := t.TempDir()
	refresh := func() {
		zcpinit.RunAgentAdapters(t.Context(), project, runtime.Info{InContainer: true, MateEnabled: true}, func(k string) string { return container[k] })
	}

	refresh()

	var openCode struct {
		MCP map[string]struct {
			Codemode *bool `json:"codemode"`
		} `json:"mcp"`
		Permission map[string]string `json:"permission"`
	}
	readJSON(t, openCodeConfig, &openCode)
	if c := openCode.MCP["zerops"].Codemode; c == nil || *c {
		t.Errorf("opencode.json mcp.zerops.codemode = %v, want false", c)
	}
	if openCode.Permission["zerops_*"] != "allow" {
		t.Errorf("opencode.json lost the zerops_* rule: %v", openCode.Permission)
	}
	codex, err := os.ReadFile(filepath.Join(home, ".codex", "config.toml"))
	if err != nil || !strings.Contains(string(codex), "[mcp_servers.zerops]") {
		t.Errorf("codex config.toml has no zerops server (err %v):\n%s", err, codex)
	}
	var claude struct {
		MCPServers map[string]map[string]any `json:"mcpServers"`
		Projects   map[string]struct {
			MCPServers   map[string]any `json:"mcpServers"`
			AllowedTools []string       `json:"allowedTools"`
		} `json:"projects"`
		CustomAPIKeyResponses *struct {
			Approved []string `json:"approved"`
		} `json:"customApiKeyResponses"`
	}
	readJSON(t, claudeJSON, &claude)
	if _, old := claude.MCPServers["zerops"]["old"]; old || claude.MCPServers["zerops"]["command"] != "zcp" {
		t.Errorf(".claude.json mcpServers.zerops = %v, want zcp's entry", claude.MCPServers["zerops"])
	}
	entry := claude.Projects["/var/www"]
	if _, ok := entry.MCPServers["mine"]; !ok || len(entry.AllowedTools) != 1 {
		t.Errorf(".claude.json project entry changed: %+v", entry)
	}
	if claude.CustomAPIKeyResponses == nil || len(claude.CustomAPIKeyResponses.Approved) != 1 {
		t.Errorf(".claude.json approved keys changed: %+v", claude.CustomAPIKeyResponses)
	}
	var set map[string]any
	readJSON(t, settings, &set)
	hooks, _ := set["hooks"].(map[string]any)
	if set["model"] != "opus" || hooks["Stop"] == nil || set["skillOverrides"] == nil || len(set) != 3 {
		t.Errorf("~/.claude/settings.json = %v, want the person's model and hooks and zcp's skillOverrides", set)
	}

	if zshenv, err := os.ReadFile(filepath.Join(home, ".zshenv")); err != nil || !strings.Contains(string(zshenv), "setopt no_nomatch") {
		t.Errorf("~/.zshenv has no section for the agents' shell (err %v):\n%s", err, zshenv)
	}

	// A second release finds nothing to change and writes no file, so a
	// person's comment in config.toml stays.
	codexConfig := filepath.Join(home, ".codex", "config.toml")
	commented := append([]byte("# [mcp_servers.later]\n# command = \"later\"\n"), codex...)
	if err := os.WriteFile(codexConfig, commented, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	for _, path := range []string{openCodeConfig, claudeJSON, settings} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	refresh()
	for _, path := range []string{openCodeConfig, claudeJSON, settings} {
		if info, err := os.Stat(path); err != nil || !info.ModTime().Equal(old) {
			t.Errorf("%s written again by an unchanged release (err %v)", path, err)
		}
	}
	if b, _ := os.ReadFile(codexConfig); string(b) != string(commented) {
		t.Errorf("codex config.toml rewritten by an unchanged release:\n%s", b)
	}
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("parse %s: %v\n%s", path, err, b)
	}
}

// AA-CODEXROOT: `zcp init` runs in the workspace with ".", and the link to
// the rules is absolute there too: it opens from Codex's home, and turning
// Mate off removes it.
// witness: internal/init/init_container.go | 		env.BaseDir = abs → 		_ = abs
func TestRunAgentAdapters_AACodexRoot_LinksFromARelativeRoot(t *testing.T) {
	home, bin, project := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", filepath.Join(t.TempDir(), "bare"))
	if err := testexec.WriteFile(filepath.Join(bin, "codex"), []byte("#!/bin/sh\necho 'codex-cli 0.140.0'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	rules := filepath.Join(project, ".zcp", "AGENTS.zcp.md")
	if err := os.MkdirAll(filepath.Dir(rules), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rules, []byte("zcp's rules"), 0o444); err != nil {
		t.Fatal(err)
	}
	t.Chdir(project)
	link := filepath.Join(home, ".codex", "AGENTS.md")
	run := func(mate bool) {
		zcpinit.RunAgentAdapters(t.Context(), ".", runtime.Info{InContainer: true, MateEnabled: mate}, func(k string) string { return map[string]string{"PATH": bin}[k] })
	}

	run(true)
	if text, err := os.ReadFile(link); err != nil || string(text) != "zcp's rules" {
		t.Errorf("Codex reads %q through the link (err %v), want zcp's rules", text, err)
	}
	run(false)
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Errorf("Lstat after Mate is off = %v, want no link", err)
	}
}
