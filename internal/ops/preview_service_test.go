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
	wired, err := WirePreviewSetup(body, "web", func(v string) string { return names.Wire(v, place) })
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
