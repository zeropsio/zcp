package tools

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/ops/wiring"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/recipe"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
	"gopkg.in/yaml.v3"
)

// SC-CALLS — A part's stage the project does not run yet is given every
// variable its dev pool's setup points at a part with, its own included, and none that its
// own setup or entry reaches or names already.
// witness: internal/tools/stage_calls.go | reached := map[string]bool{} → reached := map[string]bool{at.Hostname: true}
// witness: internal/tools/stage_calls.go | if declared || held || given { → if declared && false || held || given {
// witness: internal/tools/stage_calls.go | if declared || held || given { → if declared || held && false || given {
// witness: internal/tools/stage_calls.go | 		if _, declared := stageRun[name]; !declared { → 		if _, declared := stageRun[name]; declared {
func TestStageCalls_SCCalls_AStageIsBornWithTheCallsItsPoolDeclares(t *testing.T) {
	t.Parallel()
	const api = "http://apistage:3000"
	for _, tt := range []struct {
		name, pool, stage string
		own, want         map[string]string
	}{
		{name: "a call", pool: "API_URL: " + api, want: map[string]string{"API_URL": api}},
		{name: "two variables of one part", pool: "API_URL: " + api + "\n        SSR_API: " + api, want: map[string]string{"API_URL": api, "SSR_API": api}},
		{name: "no part of the application", pool: "DB: postgresql://db:5432"},
		{name: "itself", pool: "SELF: http://webstage:3000", want: map[string]string{"SELF": "http://webstage:3000"}},
		{name: "the stage's setup reaches it", pool: "API_URL: " + api, stage: "BACKEND: " + api},
		{name: "the stage's setup names it otherwise", pool: "API_URL: " + api, stage: "API_URL: ${SHARED_API}"},
		{name: "its entry reaches it", pool: "API_URL: " + api, own: map[string]string{"BACKEND": api}},
		{name: "its entry's name of it is the setup's", pool: "API_URL: " + api, stage: "BACKEND: x", own: map[string]string{"BACKEND": api}, want: map[string]string{"API_URL": api}},
		{name: "its entry holds the name", pool: "API_URL: " + api, own: map[string]string{"API_URL": "x"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			body := "zerops:\n  - setup: webpool\n    run:\n      envVariables:\n        " + tt.pool + "\n  - setup: web\n    run:\n      base: nodejs@22\n"
			if tt.stage != "" {
				body += "      envVariables:\n        " + tt.stage + "\n"
			}
			got := stageCalls(body, "webpool", topology.StageRef{Hostname: "webstage", SetupName: "web"}, wiring.Names{Parts: []string{"apistage", "webstage"}}, tt.own)
			if !maps.Equal(got, tt.want) {
				t.Errorf("calls = %v, want %v", got, tt.want)
			}
		})
	}
}

// PP-MAIN-CALLS — A part born onto a main that holds every setup has its stage
// imported with the calls its pool's setup declares, a public address of a part
// born beside it spelled out; one on a seeded main imports none, and a project
// that does not read refuses the import, since a stage is imported once.
// witness: internal/tools/pooled_part.go | stage["vault"] = vault → stage["was"] = vault
// witness: internal/tools/stage_calls.go | calls[name] = names.Wire(value, place) → calls[name] = value
// witness: internal/tools/stage_calls.go | return nil, fmt.Errorf("read the project: %w", err) → return nil, nil
func TestPooledPlan_PPMainCalls_AStageBuiltFromMainIsBornWithItsCalls(t *testing.T) {
	t.Parallel()
	const body = "zerops:\n  - setup: webpool\n    run:\n      envVariables:\n        API_URL: http://apistage:3000\n        PUBLIC_API: ${apistage_zeropsSubdomain}/v1\n        CMS_URL: http://cmsstage:80\n        LOG: debug\n" +
		"  - setup: web\n    run:\n      base: nodejs@22\n  - setup: apipool\n    run:\n      base: nodejs@22\n" +
		"  - setup: api\n    run:\n      base: nodejs@22\n      ports:\n        - port: 3000\n          httpSupport: true\n"
	for _, tt := range []struct {
		name   string
		main   birthMain
		unread bool
		want   map[string]string
	}{
		{name: "main holds every setup", main: birthMain{head: "c1", zeropsYaml: body}, want: map[string]string{
			"API_URL": "http://apistage:3000", "PUBLIC_API": "https://apistage-a012-3000.prg1.zerops.app/v1", "CMS_URL": "http://cmsstage:80"}},
		{name: "a seeded main"},
		{name: "a project that does not read", main: birthMain{head: "c1", zeropsYaml: body}, unread: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{
				Hostname: "cmspool", Mode: topology.PlanModeStandard, BootstrapSession: "test", BootstrappedAt: "2026-12-24", PrimarySetupName: "cmspool",
				Stages: []topology.StageRef{{Hostname: "cmsstage", SetupName: "cms"}},
				HQ:     &workflow.HQRepoRef{AppID: labApp, Repo: "cms"}, DevPool: &workflow.DevPoolRef{ServiceID: "svc-cms"},
			}); err != nil {
				t.Fatal(err)
			}
			client := platform.NewMock().WithImportResult(&platform.ImportResult{}).WithProject(&platform.Project{ID: "p1", SubdomainHost: "a012.prg1.zerops.app"})
			birth := pooledBirth{main: tt.main, appID: labApp, d: standupDeps{batch: batchDeployer{client: client, projectID: "p1", stateDir: stateDir,
				rtInfo: runtime.Info{ServiceName: "zcp"},
			}}}
			if tt.unread {
				client.WithError("GetProject", errors.New("no answer"))
			}
			err := birth.importParts(t.Context(), pooledPartsFromPlan(pooledParts("web", "api")), nil)
			if tt.unread {
				if err == nil || client.CapturedImportYAML != "" {
					t.Errorf("an unread project imported the parts (err %v):\n%s", err, client.CapturedImportYAML)
				}
				return
			}
			if err != nil {
				t.Fatalf("import the parts: %v", err)
			}
			var imported struct {
				Services []struct {
					Hostname string            `yaml:"hostname"`
					Vault    map[string]string `yaml:"vault"`
				} `yaml:"services"`
			}
			if err := yaml.Unmarshal([]byte(client.CapturedImportYAML), &imported); err != nil {
				t.Fatalf("decode the import: %v", err)
			}
			got := map[string]map[string]string{}
			for _, svc := range imported.Services {
				got[svc.Hostname] = svc.Vault
			}
			if !maps.Equal(got["webstage"], tt.want) || len(got["apistage"]) > 0 || got["webpool"]["API_URL"] != "" {
				t.Errorf("imported vaults = %v, want of the calls webstage's alone, %v", got, tt.want)
			}
		})
	}
}

// RC-STAGE-CALLS — The recipe gives a stage the project does not run yet the
// calls its dev pool's setup declares, in every environment with that
// environment's own name of the part.
// witness: internal/tools/stage_calls.go | if _, running := live[stage.Hostname]; running { → if _, running := live[stage.Hostname]; !running {
func TestGroupRecipeInputs_RCStageCalls_AStageNotRunYetIsBornWithItsCalls(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	services := make([]platform.ServiceStack, 0, 3)
	services = append(services, liveRuntime("svc-zcp", "zcp", "zcp@1"))
	for _, part := range []string{"web", "api"} {
		if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{
			Hostname: part + "pool", Mode: topology.PlanModeStandard, BootstrapSession: "test", BootstrappedAt: "2026-12-24", PrimarySetupName: part + "pool",
			Stages:       []topology.StageRef{{Hostname: part + "stage", SetupName: part}},
			GitPushState: topology.GitPushConfigured, RemoteURL: testHQAddress + "/git/" + testHQOrg + "/" + labApp + "/app.git",
			HQ: &workflow.HQRepoRef{AppID: labApp, Repo: "app"}, DevPool: &workflow.DevPoolRef{ServiceID: "svc-" + part},
		}); err != nil {
			t.Fatal(err)
		}
		services = append(services, liveRuntime("svc-"+part, part+"pool", "swarm@1"))
	}
	metas, err := workflow.ListServiceMetas(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	const body = "zerops:\n  - setup: webpool\n    run:\n      base: nodejs@22\n      envVariables:\n        API_URL: http://apistage:3000\n  - setup: web\n    run:\n      base: nodejs@22\n      start: node .\n" +
		"  - setup: apipool\n    run:\n      base: nodejs@22\n  - setup: api\n    run:\n      base: nodejs@22\n      start: node .\n"
	client := platform.NewMock().WithProject(&platform.Project{ID: "p1", Name: "acme-mate-1", Status: "ACTIVE", Mode: "SERIOUS"}).WithServices(services)

	inputs, warnings, err := composeGroupRecipeInputs(t.Context(), client, "p1", "acme", t.TempDir(), testHQAddress, testHQOrg, labApp, "zcp", "", metas, metas,
		func(context.Context, string) (recipeMainSetup, error) { return recipeMainSetup{ZeropsYAML: body}, nil }, nil, nil)
	if err != nil {
		t.Fatalf("composeGroupRecipeInputs: %v (warnings %v)", err, warnings)
	}
	layout, _, err := bundle.BuildGroupRecipe(inputs)
	if err != nil {
		t.Fatal(err)
	}
	for place, want := range map[string]string{hq.RecipeTierMate: "API_URL: http://apistage:3000", hq.RecipeTierStage: "API_URL: http://api:3000", hq.RecipeTierProduction: "API_URL: http://api:3000"} {
		i := slices.IndexFunc(layout.Tiers, func(tier recipe.Tier) bool {
			return strings.Contains(hq.RecipeTierPaths[place], " — "+tier.Title+"/")
		})
		if i < 0 || !strings.Contains(layout.Tiers[i].ImportYAML, want) {
			t.Errorf("the %s tier misses %q: %+v", place, want, layout.Tiers)
		}
	}
}
