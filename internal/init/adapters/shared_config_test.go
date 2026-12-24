package adapters_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/zeropsio/zcp/internal/init/adapters"
	"github.com/zeropsio/zcp/internal/runtime"
)

// sharedConfigs are the files under a container's home that zcp and a person,
// or their agent, both save: what the person keeps there, and a part of what
// zcp adds.
var sharedConfigs = []struct{ path, mine, own string }{
	{
		".claude.json",
		`{"theme":"light","userID":12345678901234567,"mcpServers":{"mine":{"command":"mine"}},"projects":{"/ws":{"allowedTools":["Bash(a && b)"],"mcpServers":{"local":{"command":"x"}},"enabledMcpjsonServers":["on"],"disabledMcpjsonServers":["off"],"hasClaudeMdExternalIncludesApproved":true}}}`,
		`{"mcpServers":{"zerops":{"command":"zcp"}},"projects":{"/ws":{"hasTrustDialogAccepted":true,"hasCompletedProjectOnboarding":true}}}`,
	},
	{
		".claude/settings.json",
		`{"model":"opus","permissions":{"deny":["Read(./.env)"]},"hooks":{"Stop":[]},"skillOverrides":{"code-review":"on","mine":"off"}}`,
		`{"cleanupPeriodDays":3650,"tui":"default","skillOverrides":{"simplify":"name-only"}}`,
	},
	{
		".local/share/code-server/User/settings.json",
		`{"workbench.colorTheme":"Solarized Light","editor.fontSize":18,"files.autoSave":"off"}`,
		`{"git.enabled":false}`,
	},
	{
		"ws/.vscode/terminals.json",
		`{"terminals":[{"name":"mine"}]}`,
		`{}`,
	},
	{
		".local/share/code-server/extensions/extensions.json",
		`[{"identifier":{"id":"a.b"},"version":"1","metadata":{"size":12345678901234567}}]`,
		`[{"identifier":{"id":"zerops.zcp-bootstrap"}}]`,
	},
	{
		".gemini/settings.json",
		`{"theme":"GitHub","mcpServers":{"mine":{"command":"mine"}}}`,
		`{"mcpServers":{"zerops":{"command":"zcp"}}}`,
	},
	{
		".gemini/config/mcp_config.json",
		`{"mcpServers":{"mine":{"command":"mine"}}}`,
		`{"mcpServers":{"zerops":{"command":"zcp"}}}`,
	},
	{
		".gemini/antigravity-cli/settings.json",
		`{"trustedWorkspaces":["/mine"],"model":"mine"}`,
		`{"trustedWorkspaces":["/ws"]}`,
	},
	{
		".codex/config.toml",
		"model = \"mine\"\n[mcp_servers.mine]\ncommand = \"mine\"\n[mcp_servers.zerops.tools.zerops_deploy]\napproval_mode = \"approve\"\n[projects.\"/mine\"]\ntrust_level = \"untrusted\"\n",
		"[mcp_servers.zerops]\ncommand = \"zcp\"\n",
	},
	{
		".grok/config.toml",
		"[cli]\ninstaller = \"mine\"\n[mcp_servers.mine]\ncommand = \"mine\"\n",
		"[mcp_servers.zerops]\ncommand = \"zcp\"\n",
	},
}

// startAgents is what a container's start runs over home for every agent.
func startAgents(t *testing.T, home string) error {
	t.Helper()
	t.Setenv("ZCP_VSCODE", "true")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("GEMINI_API_KEY", "")
	env := adapters.Env{
		BaseDir: filepath.Join(home, "ws"), Home: home, VSCodeWorkDir: filepath.Join(home, "ws"),
		RT:            runtime.Info{InContainer: true, MateEnabled: true},
		CommandRunner: func(string, ...string) error { return nil },
	}
	return errors.Join(
		adapters.NewClaude().ContainerInit(env), adapters.NewGemini().ContainerInit(env),
		adapters.NewAntigravity().ContainerInit(env), adapters.NewCodex().ContainerInit(env),
		adapters.NewGrok().ContainerInit(env),
	)
}

// putConfig writes text at path; "/ws" stands for home's workspace.
func putConfig(t *testing.T, home, path, text string) {
	t.Helper()
	saveConfig(t, filepath.Join(home, filepath.FromSlash(path)), []byte(atHome(home, text)))
}

func atHome(home, text string) string {
	return strings.ReplaceAll(text, `"/ws"`, `"`+filepath.ToSlash(filepath.Join(home, "ws"))+`"`)
}

func parseConfig(t *testing.T, path, text string) any {
	t.Helper()
	var v any
	if strings.HasSuffix(path, ".toml") {
		var table map[string]any
		if err := toml.Unmarshal([]byte(text), &table); err != nil {
			t.Fatalf("%s: %v\n%s", path, err, text)
		}
		return table
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("%s: %v\n%s", path, err, text)
	}
	return v
}

// holds reports whether got has everything part has: keys at every level, and
// entries of a list in any place.
func holds(got, part any) bool {
	switch part := part.(type) {
	case map[string]any:
		all, ok := got.(map[string]any)
		for key, want := range part {
			if value, has := all[key]; !has || !holds(value, want) {
				return false
			}
		}
		return ok
	case []any:
		list, ok := got.([]any)
		for _, want := range part {
			found := false
			for _, value := range list {
				found = found || holds(value, want)
			}
			if !found {
				return false
			}
		}
		return ok
	}
	return reflect.DeepEqual(got, part)
}

// witness: internal/init/adapters/merge.go | if _, set := data[key]; !set { → if true {
func TestContainerInit_OFMINE_PersonsEntriesStay(t *testing.T) {
	home := t.TempDir()
	for _, f := range sharedConfigs {
		putConfig(t, home, f.path, f.mine)
	}
	for start := 1; start <= 2; start++ {
		if err := startAgents(t, home); err != nil {
			t.Fatal(err)
		}
		for _, f := range sharedConfigs {
			text := configText(t, home, f.path)
			got := parseConfig(t, f.path, text)
			if !holds(got, parseConfig(t, f.path, atHome(home, f.mine))) {
				t.Errorf("start %d: %s lost a person's entry:\n%s", start, f.path, text)
			}
			if !holds(got, parseConfig(t, f.path, atHome(home, f.own))) {
				t.Errorf("start %d: %s has not zcp's entries:\n%s", start, f.path, text)
			}
		}
	}
}

// witness: internal/init/adapters/merge.go | if old != nil && bytes.Equal(before, after) { → if old == nil && bytes.Equal(before, after) {
func TestContainerInit_OFCURRENT_ACurrentFileIsNotWritten(t *testing.T) {
	home := t.TempDir()
	if err := startAgents(t, home); err != nil {
		t.Fatal(err)
	}
	laidOut := map[string]string{}
	for _, f := range sharedConfigs {
		text := configText(t, home, f.path)
		if f.path == ".claude.json" { // Claude Code keeps the theme in settings.json and drops it here
			text = strings.Replace(text, ",\n  \"theme\": \"dark\"", "", 1)
			if strings.Contains(text, "theme") {
				t.Fatalf("the theme is not where this test drops it:\n%s", text)
			}
		}
		if strings.HasSuffix(f.path, "extensions.json") { // one installed after zcp's
			text = strings.TrimSuffix(text, "]\n") + `,{"identifier":{"id":"a.b"}}]`
		}
		if strings.HasSuffix(f.path, ".toml") {
			text = "# mine\n" + text
		} else {
			var tabs bytes.Buffer
			if err := json.Indent(&tabs, []byte(text), "", "\t"); err != nil {
				t.Fatal(err)
			}
			text = tabs.String()
		}
		putConfig(t, home, f.path, text)
		laidOut[f.path] = text
	}
	if err := startAgents(t, home); err != nil {
		t.Fatal(err)
	}
	for _, f := range sharedConfigs {
		if text := configText(t, home, f.path); text != laidOut[f.path] {
			t.Errorf("%s was written again:\n%s\nwas\n%s", f.path, text, laidOut[f.path])
		}
	}
}

// witness: internal/init/adapters/claude.go | return errors.Join(err, configureClaudeSettings(env)) → if err != nil { return err }; return configureClaudeSettings(env)
func TestContainerInit_OFBROKEN_AnUnreadableFileStands(t *testing.T) {
	for _, broken := range sharedConfigs {
		home := t.TempDir()
		text := "{\"mine\": 1, // a comment"
		putConfig(t, home, broken.path, text)
		_ = startAgents(t, home) // some say it on stderr only: the start goes on
		if got := configText(t, home, broken.path); got != text {
			t.Errorf("%s: %q was replaced with %q", broken.path, text, got)
		}
		for _, f := range sharedConfigs {
			if _, err := os.Stat(filepath.Join(home, f.path)); err != nil {
				t.Errorf("with an unreadable %s: %v", broken.path, err)
			}
		}
		if _, err := os.Lstat(filepath.Join(home, ".codex", "AGENTS.md")); err != nil {
			t.Errorf("with an unreadable %s Codex has no rules: %v", broken.path, err)
		}
	}
}

func configText(t *testing.T, home, path string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(home, filepath.FromSlash(path)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func saveJSON(t *testing.T, path string, data map[string]any) {
	t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	saveConfig(t, path, raw)
}

func saveTOML(t *testing.T, path string, data map[string]any) {
	t.Helper()
	raw, err := toml.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	saveConfig(t, path, raw)
}

func saveConfig(t *testing.T, path string, raw []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}
