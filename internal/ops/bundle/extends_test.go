package bundle

import (
	"maps"
	"slices"
	"testing"
)

// resolvedYAML is a zerops.yaml whose setups inherit in every way the platform
// resolves: one parent, several, and a key taken out.
const resolvedYAML = `zerops:
  - setup: base
    build:
      envVariables: {API_URL: "${api_zeropsSubdomain}", MODE: prod}
    run:
      base: nodejs@24
      ports: [{port: 3000, httpSupport: true}]
      envVariables: {API_URL: "${api_zeropsSubdomain}", TOKEN: a, MODE: prod}
  - setup: left
    extends: base
    run:
      envVariables: {LEFT: "1"}
  - setup: right
    extends: base
    run:
      envVariables: {MODE: right}
  - setup: both
    extends: [left, right]
  - setup: worker
    extends: base
    build: {envVariables: null}
    run:
      ports: null
      envVariables: {TOKEN: null, API_URL: null}
  - setup: bare
    extends: base
    run: {envVariables: null}
`

// witness: internal/ops/bundle/extends.go | 		if v == nil { → 		if false {
// witness: internal/ops/bundle/extends.go | !slices.Contains(path, parent) { → !slices.Contains(path, parent) && len(out) == 0 {
func TestResolvedSetup_GSExtends_EveryReaderReadsASetupAsThePlatformBuildsIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		setup    string
		ports    []int
		run      []string // the variables it runs with
		variable string   // its MODE as it runs, "" for none
		built    []string // the values its build reads
		reads    int      // its references to another service's address
	}{
		{"base", []int{3000}, []string{"API_URL", "MODE", "TOKEN"}, "prod", []string{"${api_zeropsSubdomain}", "prod"}, 2},
		{"both", []int{3000}, []string{"API_URL", "LEFT", "MODE", "TOKEN"}, "right", []string{"${api_zeropsSubdomain}", "prod"}, 2},
		{"worker", nil, []string{"MODE"}, "prod", nil, 0},
		{"bare", []int{3000}, nil, "", []string{"${api_zeropsSubdomain}", "prod"}, 1},
	} {
		t.Run(tc.setup, func(t *testing.T) {
			t.Parallel()
			if got := setupHTTPPorts(resolvedYAML, tc.setup); !slices.Equal(got, tc.ports) {
				t.Errorf("ports %v, want %v", got, tc.ports)
			}
			if got := slices.Sorted(maps.Keys(SetupRunKeys(resolvedYAML, tc.setup))); !slices.Equal(got, tc.run) {
				t.Errorf("runs with %v, want %v", got, tc.run)
			}
			mode := ""
			for _, v := range setupVariables(resolvedYAML, tc.setup) {
				if v.name == "run.envVariables.MODE" {
					mode = v.value
				}
			}
			if mode != tc.variable {
				t.Errorf("MODE %q, want %q", mode, tc.variable)
			}
			if got := BuildReadValues(resolvedYAML, tc.setup, nil); !slices.Equal(got, tc.built) {
				t.Errorf("its build reads %q, want %q", got, tc.built)
			}
			if got := setupSubdomainRefs(resolvedYAML, tc.setup); len(got) != tc.reads {
				t.Errorf("reads the addresses %v, want %d", got, tc.reads)
			}
		})
	}
	inputs := GroupRecipeInputs{
		Name: "site", Title: "site", MateProjectName: "Site - Demo", MateProjectID: "p-demo", CorePackage: "LIGHT",
		Runtimes:           []GroupRuntime{poolPart("app", queueRepo, unbornStageYAML+"  - setup: site\n    extends: [app, apppool]\n", "", "site", nil)},
		ImportServiceTypes: importTypesOfPublication,
	}
	layout, _, err := BuildGroupRecipe(inputs)
	if err != nil {
		t.Fatal(err)
	}
	for _, title := range []string{"Stage", "Small Production"} {
		if got := tierServiceTypes(t, tierDocBody(t, layout, title))["app"]; got != "alpine/nodejs@24" {
			t.Errorf("tier %q runs the part of two parents as %q, want alpine/nodejs@24", title, got)
		}
	}
}
