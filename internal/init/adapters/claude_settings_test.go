package adapters_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/init/adapters"
	"github.com/zeropsio/zcp/internal/runtime"
)

// witness: internal/init/adapters/claude.go | json.Marshal(mateSkillOverrides) → json.Marshal(map[string]string{})
func TestClaudeSettings_CSSkills_MateListsSkillsByName(t *testing.T) {
	t.Setenv("ZCP_VSCODE", "")
	for _, mate := range []bool{true, false} {
		home := t.TempDir()
		env := adapters.Env{BaseDir: home, Home: home, RT: runtime.Info{InContainer: true, MateEnabled: mate}}
		if err := adapters.NewClaude().ContainerInit(env); err != nil {
			t.Fatalf("ContainerInit (Mate %v): %v", mate, err)
		}
		raw, err := os.ReadFile(filepath.Join(home, ".claude", "settings.json"))
		if err != nil {
			t.Fatal(err)
		}
		var settings struct {
			CleanupPeriodDays int               `json:"cleanupPeriodDays"`
			SkillOverrides    map[string]string `json:"skillOverrides"`
		}
		if err := json.Unmarshal(raw, &settings); err != nil {
			t.Fatalf("settings are not JSON: %v\n%s", err, raw)
		}
		if settings.CleanupPeriodDays != 3650 {
			t.Errorf("Mate %v: the template's settings are gone: %s", mate, raw)
		}
		if !mate {
			if settings.SkillOverrides != nil {
				t.Errorf("skillOverrides outside a Mate: %v", settings.SkillOverrides)
			}
			continue
		}
		for name, want := range map[string]string{
			"code-review":                            "name-only",
			"anthropic-skills:deep-research":         "name-only",
			"anthropic-skills:iphone-widget-builder": "off",
			"dataviz":                                "",
			"claude-api":                             "",
			"anthropic-skills:xlsx":                  "",
			"anthropic-skills:pdf":                   "",
			"anthropic-skills:docx":                  "",
			"anthropic-skills:pptx":                  "",
		} {
			if got := settings.SkillOverrides[name]; got != want {
				t.Errorf("skillOverrides[%q] = %q, want %q", name, got, want)
			}
		}
	}
}

// witness: internal/init/adapters/claude.go | HasPath(settings, "skillOverrides") → !HasPath(settings, "skillOverrides")
func TestClaudeSettings_CSSkillsRunning_AddsMissingListOnly(t *testing.T) {
	tests := []struct {
		name, before string
		mate         bool
		wantReview   string
	}{
		{"a Mate without the list gets it", `{"tui":"default"}`, true, "name-only"},
		{"a list already there stays", `{"tui":"default","skillOverrides":{"code-review":"on"}}`, true, "on"},
		{"outside a Mate nothing is added", `{"tui":"default"}`, false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			path := filepath.Join(home, ".claude", "settings.json")
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tt.before), 0o600); err != nil {
				t.Fatal(err)
			}
			env := adapters.Env{BaseDir: home, Home: home, RT: runtime.Info{InContainer: true, MateEnabled: tt.mate}}
			if err := adapters.NewClaude().RefreshServer(env); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				TUI            string            `json:"tui"`
				SkillOverrides map[string]string `json:"skillOverrides"`
			}
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			if got.TUI != "default" || got.SkillOverrides["code-review"] != tt.wantReview {
				t.Errorf("settings = %s, want code-review %q and the person's tui kept", raw, tt.wantReview)
			}
		})
	}
}

// witness: internal/init/adapters/claude.go | fillMissing(data, own) → maps.Copy(data, own)
// witness: internal/init/adapters/claude.go | data["tui"] = own["tui"] → data["tui"] = data["tui"]
func TestClaudeSettings_CSOWN_ZcpsPartIsSetAndTakenBack(t *testing.T) {
	const claude, code = ".claude/settings.json", ".local/share/code-server/User/settings.json"
	for _, tt := range []struct {
		name, path, before string
		mate               bool
		want               map[string]any // nil: not in the file
	}{
		{"the effort zcp once set goes", claude, `{"effortLevel":"max"}`, false, map[string]any{"effortLevel": nil}},
		{"a person's effort stays", claude, `{"effortLevel":"high"}`, true, map[string]any{"effortLevel": "high"}},
		{"a full screen would break the sign-in", claude, `{"tui":"fullscreen"}`, true, map[string]any{"tui": "default"}},
		{
			"a person's own choices stay", claude,
			`{"cleanupPeriodDays":30,"skipDangerousModePermissionPrompt":false,"disableClaudeAiConnectors":false}`, true,
			map[string]any{"cleanupPeriodDays": json.Number("30"), "skipDangerousModePermissionPrompt": false, "disableClaudeAiConnectors": false},
		},
		{
			"what a person never chose is zcp's", claude, `{}`, false,
			map[string]any{"cleanupPeriodDays": json.Number("3650"), "skipDangerousModePermissionPrompt": true, "disableClaudeAiConnectors": true},
		},
		{
			"a skill without a line gets zcp's", claude, `{"skillOverrides":{"code-review":"on"}}`, true,
			map[string]any{"skillOverrides.code-review": "on", "skillOverrides.simplify": "name-only"},
		},
		{
			"a Mate turned off takes zcp's lines back", claude,
			`{"skillOverrides":{"code-review":"on","simplify":"name-only","mine":"off"}}`, false,
			map[string]any{"skillOverrides.code-review": "on", "skillOverrides.simplify": nil, "skillOverrides.mine": "off"},
		},
		{"no line is left", claude, `{"skillOverrides":{"simplify":"name-only"}}`, false, map[string]any{"skillOverrides": nil}},
		{
			"the workspace is trusted", ".claude.json", `{"projects":{"ws":{"hasTrustDialogAccepted":false}}}`, false,
			map[string]any{"projects.ws.hasTrustDialogAccepted": true, "projects.ws.hasCompletedProjectOnboarding": true},
		},
		{"a Mate leaves editor settings alone", code, `{"git.enabled":true}`, true, map[string]any{"git.enabled": true}},
		{"a Mate turned off has it again", code, `{"git.enabled":false}`, false, map[string]any{"git.enabled": nil}},
		{"a person's own Git setting stays", code, `{"git.enabled":true}`, false, map[string]any{"git.enabled": true}},
		{
			"a value a person reset in the editor stays reset", code, `{"editor.fontSize":18}`, false,
			map[string]any{"editor.fontSize": json.Number("18"), "claudeCode.initialPermissionMode": nil, "git.enabled": nil},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("ZCP_VSCODE", "true")
			home := t.TempDir()
			t.Chdir(home) // the workspace is "ws" below it
			putConfig(t, home, tt.path, tt.before)
			env := adapters.Env{
				BaseDir: home, Home: home, VSCodeWorkDir: "ws", RT: runtime.Info{InContainer: true, MateEnabled: tt.mate},
				CommandRunner: func(string, ...string) error { return nil },
			}
			if err := adapters.NewClaude().ContainerInit(env); err != nil {
				t.Fatal(err)
			}
			got := parseConfig(t, tt.path, configText(t, home, tt.path))
			for at, want := range tt.want {
				value := got
				keys := []string{at}
				if tt.path != code { // the editor's keys are flat, with dots
					keys = strings.Split(at, ".")
				}
				for _, key := range keys {
					object, _ := value.(map[string]any)
					value = object[key]
				}
				if value != want {
					t.Errorf("%s = %v, want %v", at, value, want)
				}
			}
		})
	}
}

// witness: internal/init/adapters/once.go | return errors.Is(err, os.ErrNotExist) → return err != nil || true
func TestClaudeSettings_CSONCE_APersonsChoiceStays(t *testing.T) {
	const claude, code = ".claude/settings.json", ".local/share/code-server/User/settings.json"
	type start struct {
		saved string // what the file holds before the start; "" leaves it
		mate  bool
		want  any
	}
	for _, tt := range []struct {
		name, path, key string
		starts          []start
	}{
		{"the effort", claude, "effortLevel", []start{{`{"effortLevel":"max"}`, true, nil}, {`{"effortLevel":"max"}`, true, "max"}, {"", false, "max"}}},
		{"a full screen would break the sign-in", claude, "tui", []start{{`{"tui":"fullscreen"}`, true, "default"}, {`{"tui":"fullscreen"}`, true, "default"}}},
		{"a skill", claude, "skillOverrides", []start{
			{`{"skillOverrides":{"simplify":"name-only"}}`, false, nil},
			{`{"skillOverrides":{"simplify":"name-only"}}`, false, "name-only"},
			{"", true, "name-only"},
			{"", false, nil},
		}},
		{"a skill, after a Mate start that could not read the file", claude, "skillOverrides", []start{
			{`{}`, false, nil},
			{"{", true, "{"},
			{`{"skillOverrides":{"simplify":"name-only"}}`, false, nil},
		}},
		{"the editor's Git", code, "git.enabled", []start{
			{`{"git.enabled":false}`, false, nil},
			{`{"git.enabled":false}`, false, false},
			{`{"git.enabled":true}`, true, true},
			{"", false, true},
		}},
		{"a file zcp could not read", claude, "effortLevel", []start{{"{", true, "{"}, {`{"effortLevel":"max"}`, true, nil}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("ZCP_VSCODE", "true")
			home := t.TempDir()
			t.Chdir(home) // the workspace is "ws" below it
			for i, s := range tt.starts {
				if s.saved != "" {
					putConfig(t, home, tt.path, s.saved)
				}
				env := adapters.Env{
					BaseDir: home, Home: home, VSCodeWorkDir: "ws", RT: runtime.Info{InContainer: true, MateEnabled: s.mate},
					CommandRunner: func(string, ...string) error { return nil },
				}
				err := adapters.NewClaude().ContainerInit(env)
				if s.want == "{" {
					if got := configText(t, home, tt.path); err == nil || got != "{" {
						t.Errorf("start %d: error %v, the file holds %q", i+1, err, got)
					}
					continue
				}
				if err != nil {
					t.Fatalf("start %d: %v", i+1, err)
				}
				got := parseConfig(t, tt.path, configText(t, home, tt.path)).(map[string]any)[tt.key]
				if skills, ok := got.(map[string]any); ok {
					got = skills["simplify"]
				}
				if got != s.want {
					t.Errorf("start %d: %s = %v, want %v", i+1, tt.key, got, s.want)
				}
			}
		})
	}
}
