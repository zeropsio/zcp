package bundle

import (
	"strings"
	"testing"
)

// importTypesOfPublication is the part of the published import schema's
// service types these tests read: runtimes only with their OS, static also
// bare, and a version Alpine does not ship.
var importTypesOfPublication = []string{
	"alpine/static", "alpine/static@1.0", "static", "ubuntu/static", "ubuntu/static@1.0",
	"alpine/nodejs@24", "ubuntu/nodejs@24", "ubuntu/python@3.14", "swarm@1",
}

// TestStageTypeOfRunBase_GSUnbornOS_ABareBaseTakesTheSpellingAnImportCreates: a stage typed by
// its setup's run.base is typed as an import creates it — a bare base with a
// version on Alpine, or Ubuntu where Alpine lacks it, on the OS the
// deprecated run.os names when the setup names one; a base naming its OS or
// listed bare stays as written, and one nothing spells too.
// witness: internal/ops/bundle/group.go | oses = []string{named} → oses = []string{"alpine"}
func TestStageTypeOfRunBase_GSUnbornOS_ABareBaseTakesTheSpellingAnImportCreates(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		base, runOS string
		types       []string
		want        string
	}{
		{base: "static@1.0", types: importTypesOfPublication, want: "alpine/static@1.0"},
		{base: "static@1.0", runOS: "ubuntu", types: importTypesOfPublication, want: "ubuntu/static@1.0"},
		{base: "python@3.14", types: importTypesOfPublication, want: "ubuntu/python@3.14"},
		{base: "static", types: importTypesOfPublication, want: "static"},
		{base: "ubuntu/static@1.0", types: importTypesOfPublication, want: "ubuntu/static@1.0"},
		{base: "cobol@1", types: importTypesOfPublication, want: "cobol@1"},
		{base: "static@1.0", want: "static@1.0"},
	} {
		if got := stageTypeOfRunBase(tc.base, tc.runOS, tc.types); got != tc.want {
			t.Errorf("stageTypeOfRunBase(%q, %q) = %q, want %q", tc.base, tc.runOS, got, tc.want)
		}
	}
}

// unbornStageYAML is main's zerops.yaml after a Draft that brought a part
// with no tier merged (2026-12-20): the pool's setup and the stage's, whose
// run.base names no OS.
const unbornStageYAML = `zerops:
  - setup: apppool
    run:
      base: nodejs@24
      start: zcp-devsup run
  - setup: app
    build:
      base: python@3.14
      buildCommands:
        - python3 package.py
      deployFiles: dist/site/~
    run:
      base: static@1.0
`

// TestBuildGroupRecipe_GSUnbornType_AStageNotRunYetIsTypedAsAnImportCreatesIt (spec-mate §2.8b
// B-2, B-10): the first recipe after a Draft that brought a part merged
// carries the stage no build has born yet typed as the import schema spells
// it, so the recipe proposes, its merge stands the stage up, and main runs.
// It broke when the AI Agent tier typed appstage `static@1.0`, which the
// published import schema refuses, so no recipe was ever proposed.
// witness: internal/ops/bundle/group.go | facts.serviceType = stageTypeOfRunBase(base, runOS, importTypes) → facts.serviceType = stageTypeOfRunBase(base, runOS, nil)
func TestBuildGroupRecipe_GSUnbornType_AStageNotRunYetIsTypedAsAnImportCreatesIt(t *testing.T) {
	t.Parallel()
	inputs := GroupRecipeInputs{
		Name: "site", Title: "site", MateProjectName: "Site - Demo", MateProjectID: "p-demo", CorePackage: "LIGHT",
		Runtimes:           []GroupRuntime{poolPart("app", queueRepo, unbornStageYAML, "", "app", nil)},
		ImportServiceTypes: importTypesOfPublication,
	}
	inputs.Runtimes[0].Stages[0].SubdomainEnabled = false
	layout, _, err := BuildGroupRecipe(inputs)
	if err != nil {
		t.Fatalf("BuildGroupRecipe: %v", err)
	}
	if got := tierServiceTypes(t, tierDocBody(t, layout, "AI Agent"))["appstage"]; got != "alpine/static@1.0" {
		t.Errorf("AI Agent appstage type = %q, want alpine/static@1.0", got)
	}
	for _, title := range []string{"Stage", "Small Production"} {
		if got := tierServiceTypes(t, tierDocBody(t, layout, title))["app"]; got != "alpine/static@1.0" {
			t.Errorf("tier %q app type = %q, want alpine/static@1.0", title, got)
		}
	}
}

// TestSetupRunBase_GSUnbornInherit_BaseAndOSAreEachTheNearestSetupsThatNamesThem: a setup's run.base and
// its run.os are read as the platform resolves its extends, so a child naming
// only the OS over a parent naming the base is typed on the child's OS, the
// other way round, and by the last of several parents that names one.
// witness: internal/ops/bundle/group.go | runOS, _ = run["os"].(string) → runOS = ""
// witness: internal/ops/bundle/extends.go | out = mergeYAML(out, resolve(p, path)) → out = resolve(p, path)
func TestSetupRunBase_GSUnbornInherit_BaseAndOSAreEachTheNearestSetupsThatNamesThem(t *testing.T) {
	t.Parallel()
	const body = `zerops:
  - setup: base
    run:
      base: nodejs@24
  - setup: app
    extends: base
    run:
      os: ubuntu
  - setup: osbase
    run:
      os: ubuntu
  - setup: web
    extends: osbase
    run:
      base: static@1.0
  - setup: lost
    extends: nowhere
    run:
      os: ubuntu
  - setup: both
    extends: [base, osbase]
  - setup: later
    extends: [base, web]
`
	for _, tc := range []struct{ setup, base, runOS string }{
		{"app", "nodejs@24", "ubuntu"},
		{"web", "static@1.0", "ubuntu"},
		{"base", "nodejs@24", ""},
		{"lost", "", ""},
		{"both", "nodejs@24", "ubuntu"},
		{"later", "static@1.0", "ubuntu"},
	} {
		if base, runOS := setupRunBase(body, tc.setup); base != tc.base || runOS != tc.runOS {
			t.Errorf("setupRunBase(%q) = (%q, %q), want (%q, %q)", tc.setup, base, runOS, tc.base, tc.runOS)
		}
	}
}

// TestBuildGroupRecipe_GSUnbornOpen_AStageNotRunYetOpensAsItsPartIsOpened: a stage the project
// does not run yet carries its subdomain access into the Stage and Small
// Production tiers as its part is opened, so the stand-up imports it with an
// address the person opens. It broke when only a running stage's access was
// read: the first main preview had no address. A dev service's own access
// opens no part: a part recorded closed was opened beside its open dev service.
// witness: internal/ops/bundle/group.go | facts.subdomain = stage != nil && stage.SubdomainEnabled → facts.subdomain = false
// witness: internal/ops/bundle/group.go | facts.subdomain = stage != nil && stage.SubdomainEnabled → facts.subdomain = r.SubdomainEnabled || stage != nil && stage.SubdomainEnabled
func TestBuildGroupRecipe_GSUnbornOpen_AStageNotRunYetOpensAsItsPartIsOpened(t *testing.T) {
	t.Parallel()
	inputs := GroupRecipeInputs{
		Name: "site", Title: "site", MateProjectName: "Site - Demo", MateProjectID: "p-demo", CorePackage: "LIGHT",
		Runtimes:           []GroupRuntime{poolPart("app", queueRepo, unbornStageYAML, "", "app", nil)},
		ImportServiceTypes: importTypesOfPublication,
	}
	inputs.Runtimes[0].Stages[0].SubdomainEnabled = true
	layout, _, err := BuildGroupRecipe(inputs)
	if err != nil {
		t.Fatalf("BuildGroupRecipe: %v", err)
	}
	for _, title := range []string{"Stage", "Small Production"} {
		if !strings.Contains(tierDocBody(t, layout, title), "enableSubdomainAccess: true") {
			t.Errorf("tier %q carries the part with no subdomain access", title)
		}
	}

	dev := &inputs.Runtimes[0]
	dev.DevHostname, dev.DevPool, dev.ServiceType, dev.SubdomainEnabled = "appdev", false, "nodejs@24", true
	dev.Stages[0].SubdomainEnabled = false
	if layout, _, err = BuildGroupRecipe(inputs); err != nil {
		t.Fatalf("BuildGroupRecipe beside a dev service: %v", err)
	}
	for _, title := range []string{"Stage", "Small Production"} {
		if strings.Contains(tierDocBody(t, layout, title), "enableSubdomainAccess: true") {
			t.Errorf("tier %q opens a closed part because its dev service is open", title)
		}
	}
}

// TestBuildGroupRecipe_GSKeptClosed_APartKeptClosedSaysSo: a part kept closed
// on purpose is written closed into the Stage and Small Production tiers,
// whether or not its stage runs; one nobody opened leaves the field out. It
// broke when a closed part left it out too: HQ reads that as unsaid and
// opened the API at the first release.
// witness: internal/ops/bundle/group.go | entry["enableSubdomainAccess"] = false → delete(entry, "enableSubdomainAccess")
// witness: internal/ops/bundle/group.go | facts.closed = stage != nil && stage.SubdomainClosed → facts.closed = false
// witness: internal/ops/bundle/group.go | subdomain: stage.SubdomainEnabled, closed: stage.SubdomainClosed} → subdomain: stage.SubdomainEnabled}
func TestBuildGroupRecipe_GSKeptClosed_APartKeptClosedSaysSo(t *testing.T) {
	t.Parallel()
	for _, runs := range []string{"", "alpine/static@1.0"} {
		for _, closed := range []bool{true, false} {
			inputs := GroupRecipeInputs{
				Name: "site", Title: "site", MateProjectName: "Site - Demo", MateProjectID: "p-demo", CorePackage: "LIGHT",
				Runtimes:           []GroupRuntime{poolPart("app", queueRepo, unbornStageYAML, runs, "app", nil)},
				ImportServiceTypes: importTypesOfPublication,
			}
			inputs.Runtimes[0].Stages[0].SubdomainEnabled, inputs.Runtimes[0].Stages[0].SubdomainClosed = false, closed
			layout, _, err := BuildGroupRecipe(inputs)
			if err != nil {
				t.Fatalf("BuildGroupRecipe: %v", err)
			}
			for _, title := range []string{"Stage", "Small Production"} {
				body := tierDocBody(t, layout, title)
				if strings.Contains(body, "enableSubdomainAccess: false") != closed || strings.Contains(body, "enableSubdomainAccess: true") {
					t.Errorf("tier %q of a part whose stage runs %q, kept closed %v:\n%s", title, runs, closed, body)
				}
			}
		}
	}
}

// TestBuildGroupRecipe_GSDevClosed_ADevHalfKeptClosedSaysSo: the entry of a dev
// half kept closed says so on the AI Agent tier, whatever its stage's says, and
// where a pair has no stage, on every tier its dev service stands for the part.
// witness: internal/ops/bundle/group_shape.go | if r.SubdomainClosed { → if false {
// witness: internal/ops/bundle/group.go | subdomain: r.SubdomainEnabled, closed: r.SubdomainClosed} → subdomain: r.SubdomainEnabled}
func TestBuildGroupRecipe_GSDevClosed_ADevHalfKeptClosedSaysSo(t *testing.T) {
	t.Parallel()
	pool := poolPart("app", queueRepo, unbornStageYAML, "alpine/static@1.0", "app", nil)
	alone := GroupRuntime{DevHostname: "app", ServiceType: "nodejs@24", RepoURL: queueRepo, SetupName: "app", ZeropsYAMLBody: unbornStageYAML}
	for _, tt := range []struct {
		runtime GroupRuntime
		// closed is how many entries of each tier say closed.
		closed map[string]int
	}{
		{pool, map[string]int{"AI Agent": 1}},
		{alone, map[string]int{"AI Agent": 1, "Stage": 1, "Small Production": 1}},
	} {
		for _, closed := range []bool{true, false} {
			tt.runtime.SubdomainClosed = closed
			layout, _, err := BuildGroupRecipe(GroupRecipeInputs{
				Name: "site", Title: "site", MateProjectName: "Site - Demo", MateProjectID: "p-demo", CorePackage: "LIGHT",
				Runtimes: []GroupRuntime{tt.runtime}, ImportServiceTypes: importTypesOfPublication,
			})
			if err != nil {
				t.Fatalf("BuildGroupRecipe: %v", err)
			}
			for _, title := range []string{"AI Agent", "Stage", "Small Production"} {
				want := 0
				if closed {
					want = tt.closed[title]
				}
				if body := tierDocBody(t, layout, title); strings.Count(body, "enableSubdomainAccess: false") != want {
					t.Errorf("tier %q of %s kept closed %v, want %d closed entries:\n%s", title, tt.runtime.DevHostname, closed, want, body)
				}
			}
		}
	}
}
