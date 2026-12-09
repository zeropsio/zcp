package ops

import (
	"testing"

	"gopkg.in/yaml.v3"
)

// witness: internal/ops/preview_service.go | strings.ReplaceAll(text, "${"+w.Stage+"_", "${"+w.Service+"_") → text
// witness: internal/ops/preview_service.go | vars[name] = w.Set[name] → vars[name] = name
func TestWirePreviewSetup_PWWiring_SetsTheChangesWiringInItsOwnSetup(t *testing.T) {
	t.Parallel()
	const body = `zerops:
  - setup: apipool
    run:
      envVariables:
        SELF: ${apistage_zeropsSubdomain}
  - setup: api
    run:
      start: node server.js
      envVariables:
        WEB_HOST: webstage
        SELF_URL: ${apistage_zeropsSubdomain}
        DB: ${db_connectionString}
        DOCS: https://apistage-1df2-3000.prg1.zerops.app
`
	wired, err := WirePreviewSetup(body, "api", PreviewWiring{
		Set:   map[string]string{"WEB_HOST": "webc15", "WEB_URL": "https://webc15-1df2.prg1.zerops.app"},
		Stage: "apistage", Service: "apic15",
	})
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Zerops []struct {
			Setup string `yaml:"setup"`
			Run   struct {
				Start        string            `yaml:"start"`
				EnvVariables map[string]string `yaml:"envVariables"`
			} `yaml:"run"`
		} `yaml:"zerops"`
	}
	if err := yaml.Unmarshal([]byte(wired), &doc); err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string]string{
		"apipool": {"SELF": "${apistage_zeropsSubdomain}"},
		"api": {
			"WEB_HOST": "webc15", "WEB_URL": "https://webc15-1df2.prg1.zerops.app",
			"SELF_URL": "${apic15_zeropsSubdomain}", "DB": "${db_connectionString}",
			"DOCS": "https://apistage-1df2-3000.prg1.zerops.app",
		},
	}
	for _, entry := range doc.Zerops {
		for name, value := range want[entry.Setup] {
			if entry.Run.EnvVariables[name] != value {
				t.Errorf("%s: %s = %q, want %q", entry.Setup, name, entry.Run.EnvVariables[name], value)
			}
		}
		if len(entry.Run.EnvVariables) != len(want[entry.Setup]) {
			t.Errorf("%s: variables = %v, want %v", entry.Setup, entry.Run.EnvVariables, want[entry.Setup])
		}
		if entry.Setup == "api" && entry.Run.Start != "node server.js" {
			t.Errorf("api start = %q", entry.Run.Start)
		}
	}
}
