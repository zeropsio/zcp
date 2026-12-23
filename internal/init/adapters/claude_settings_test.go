package adapters_test

import (
	"encoding/json"
	"os"
	"path/filepath"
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
