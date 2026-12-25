package ops

import (
	"maps"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/ops/wiring"
)

// witness: internal/ops/preview_service.go | for _, section := range []string{"run", "build"} { → for _, section := range []string{"run"} {
func TestWire_WRBuildList_APreviewBuildsWithItsWiredBuildValues(t *testing.T) {
	t.Parallel()
	const body = `zerops:
  - setup: webpool
    run:
      envVariables:
        API: http://apistage:3000
  - setup: web
    build:
      envVariables:
        VITE_API_URL: https://apistage-a001-3000.prg1.zerops.app
    run:
      start: node server.js
      envVariables:
        API_HOST: apistage
        DB: ${db_connectionString}
`
	names := wiring.Names{Parts: []string{"apistage", "webstage"}, SubdomainHost: "a001.prg1.zerops.app"}
	place := wiring.Place{Rows: map[string]wiring.Row{"apistage": {Host: "apic15",
		Addresses: map[int]string{3000: "https://apic15-a001-3000.prg1.zerops.app"}, Ports: map[int]int{3000: 3000}}}}
	wired, err := WirePreviewSetup(body, "web", nil, func(v string) string { return names.Wire(v, place) })
	if err != nil {
		t.Fatal(err)
	}
	type lists struct {
		EnvVariables map[string]string `yaml:"envVariables"`
	}
	var doc struct {
		Zerops []struct {
			Setup string `yaml:"setup"`
			Build lists  `yaml:"build"`
			Run   lists  `yaml:"run"`
		} `yaml:"zerops"`
	}
	if err := yaml.Unmarshal([]byte(wired), &doc); err != nil {
		t.Fatal(err)
	}
	want := map[string][2]map[string]string{
		"webpool": {nil, {"API": "http://apistage:3000"}},
		"web":     {{"VITE_API_URL": "https://apic15-a001-3000.prg1.zerops.app"}, {"API_HOST": "apic15", "DB": "${db_connectionString}"}},
	}
	for _, entry := range doc.Zerops {
		if !maps.Equal(entry.Build.EnvVariables, want[entry.Setup][0]) || !maps.Equal(entry.Run.EnvVariables, want[entry.Setup][1]) {
			t.Errorf("%s: build %v run %v, want %v", entry.Setup, entry.Build.EnvVariables, entry.Run.EnvVariables, want[entry.Setup])
		}
	}
}

// TestWirePreviewSetup_WRBuildShared_ABuildReadsTheSharedAddressOfTheChange: a
// build reads a project's variable by its plain name, so the change's value is
// written there; a name the build declares keeps its own.
// witness: internal/ops/preview_service.go | if build != nil && len(shared) > 0 { → if build != nil && len(shared) > 9 {
// witness: internal/ops/preview_service.go | if value, ok := shared[ref[2:len(ref)-1]]; ok { → if value, ok := shared[ref[2:len(ref)-1]]; ok && false {
func TestWirePreviewSetup_WRBuildShared_ABuildReadsTheSharedAddressOfTheChange(t *testing.T) {
	t.Parallel()
	shared := map[string]string{"API_URL": "http://apic15:3000"}
	for _, tt := range []struct {
		name, build string
		want        map[string]any
	}{
		{"its commands read it", "      buildCommands: [\"echo $API_URL\"]\n", map[string]any{"API_URL": "http://apic15:3000"}},
		{"its list reads it", "      envVariables: {VITE_API: \"${API_URL}/v1\", MODE: \"${MODE}\", N: 1}\n",
			map[string]any{"API_URL": "http://apic15:3000", "VITE_API": "http://apic15:3000/v1", "MODE": "${MODE}", "N": 1}},
		{"its list declares it", "      envVariables: {API_URL: https://example.com}\n", map[string]any{"API_URL": "https://example.com"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			wired, err := WirePreviewSetup("zerops:\n  - setup: web\n    build:\n      base: nodejs@24\n"+tt.build, "web", shared, func(v string) string { return v })
			var doc struct {
				Zerops []struct {
					Build struct {
						EnvVariables map[string]any `yaml:"envVariables"`
					} `yaml:"build"`
				} `yaml:"zerops"`
			}
			if err == nil {
				err = yaml.Unmarshal([]byte(wired), &doc)
			}
			if err != nil || !maps.Equal(doc.Zerops[0].Build.EnvVariables, tt.want) {
				t.Errorf("the build has %v, %v; want %v", doc.Zerops, err, tt.want)
			}
		})
	}
}
