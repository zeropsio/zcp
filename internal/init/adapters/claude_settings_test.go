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
