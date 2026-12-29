package tools

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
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
// witness: internal/tools/stage_calls.go | calls[name] = names.Wire(value, place) → calls[name], _ = value, place
// witness: internal/tools/stage_calls.go | return names, place, nil, fmt.Errorf("read the project: %w", err) → return names, place, nil, nil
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

// PP-LATER-CALLS — A part born later is called by the stages that ran before
// it: each gets the variables its pool's setup points at the new part with, is
// built again from the commit it runs, and the plan's answer says so. A name it
// or the project holds stays, and a stage with no such call is left alone.
// witness: internal/tools/stage_calls.go | return !slices.ContainsFunc(names.PointsAt(value) → return slices.ContainsFunc(names.PointsAt(value)
// witness: internal/tools/stage_calls.go | return v.Key == name }) → return v.Key == name && false })
// witness: internal/tools/stage_calls.go | stageCalls(body, cmp.Or(m.PrimarySetupName, m.Hostname) → stageCalls(body, cmp.Or(m.Hostname)
// witness: internal/tools/stage_calls.go | own[v.Key] = v.Content → own[v.Content] = v.Content
// witness: internal/tools/stage_calls.go | path.Base(repository), nil); commit == "" { → path.Base(repository), nil); commit != "" {
// witness: internal/tools/stage_calls.go | heads = mainHeads(d.identity().ReadMate(hq.MatePartRepos)) → heads = nil
// witness: internal/tools/stage_calls.go | gaining(client, d.batch.stateDir, []string{svc.Name}) → gaining(client, d.batch.stateDir, nil)
// witness: internal/tools/stage_calls.go | if len(stored) == 0 { → if stored == nil {
// witness: internal/tools/stage_calls.go | newest = newest && !v.Status.Is(platform.BuildStatusBackup) → newest = true
// witness: internal/tools/stage_calls.go | Over: &runs.ID, → Over: nil,
func TestPooledPlan_PPLaterCalls_AStageThatRanBeforeCallsTheNewPart(t *testing.T) {
	t.Parallel()
	const commit = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const body = "zerops:\n  - setup: webpool\n    run:\n      envVariables:\n        API_URL: http://apistage:3000\n        CMS_URL: http://cmsstage:80\n" +
		"  - setup: web\n    build:\n      base: nodejs@22\n      buildCommands: [\"true\"]\n      deployFiles: ./\n    run:\n      base: nodejs@22\n      start: node .\n" +
		"  - setup: apipool\n    run:\n      base: nodejs@22\n  - setup: api\n    run:\n      base: nodejs@22\n"
	for _, tt := range []struct {
		name          string
		version       string // webstage's, "" for no code
		main          string
		own, project  string // the variable it, or the project, holds
		setup         string // its pool's setup, "" for the pool's name
		draft, broken bool
		taken         bool // Zerops holds the name by now, whatever a read said
		given, built  bool
		heads         bool // HQ names the commit as main's
		putBack       bool // a newer version gave way to the one it runs
		overtaken     bool
		says          string
	}{
		{name: "it runs a commit", version: topology.AppVersionPrefix + commit, main: body, given: true, built: true, says: "being built again"},
		{name: "it runs main's short name", version: "main " + commit[:7], main: body, heads: true, given: true, built: true, says: "being built again"},
		{name: "it runs a short name HQ does not hold", version: "main bbbbbbb", main: body, heads: true, given: true, says: "deploy it again"},
		{name: "a person put an older version back", version: topology.AppVersionPrefix + commit, main: body, putBack: true, given: true, says: "deploy it again"},
		{name: "another version goes live during upload", version: topology.AppVersionPrefix + commit, main: body, overtaken: true, given: true, says: "deploy it again"},
		{name: "it runs no commit", version: "by hand", main: body, given: true, says: "deploy it again"},
		{name: "its pool keeps its dev service's setup", version: topology.AppVersionPrefix + commit, main: strings.ReplaceAll(body, "webpool", "webdev"), setup: "webdev", given: true, built: true, says: "being built again"},
		{name: "it runs no code", main: body, given: true, says: "has the variables"},
		{name: "it holds the name", version: topology.AppVersionPrefix + commit, main: body, own: "API_URL"},
		{name: "the project holds the name", version: topology.AppVersionPrefix + commit, main: body, project: "API_URL"},
		{name: "main holds no setups", version: topology.AppVersionPrefix + commit},
		{name: "the parts ride on a Draft", version: topology.AppVersionPrefix + commit, main: body, draft: true},
		{name: "a person saved the name meanwhile", version: topology.AppVersionPrefix + commit, main: body, taken: true},
		{name: "Zerops does not take it", version: topology.AppVersionPrefix + commit, main: body, broken: true, says: "set API_URL=http://apistage:3000 on it"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			services := make([]platform.ServiceStack, 0, 3)
			services = append(services, liveRuntime("svc-apistage", "apistage", "nodejs@22"))
			for _, part := range []string{"web", "cms"} {
				if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{
					Hostname: part + "pool", Mode: topology.PlanModeStandard, BootstrapSession: "test", BootstrappedAt: "2026-12-24", PrimarySetupName: cmp.Or(tt.setup, part+"pool"),
					Stages: []topology.StageRef{{Hostname: part + "stage", SetupName: part}},
					HQ:     &workflow.HQRepoRef{AppID: labApp, Repo: "code"}, DevPool: &workflow.DevPoolRef{ServiceID: "svc-" + part},
				}); err != nil {
					t.Fatal(err)
				}
				stage := liveRuntime("svc-"+part+"stage", part+"stage", "nodejs@22")
				if tt.version != "" {
					stage.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: "av-" + part, Source: "CLI", Built: true, Name: &tt.version}
				}
				services = append(services, stage)
			}
			client := platform.NewMock().WithProject(&platform.Project{ID: "p1", SubdomainHost: "a012.prg1.zerops.app"}).WithServices(services).
				WithProcess(&platform.Process{ID: "proc-envset-svc-webstage", Status: platform.ProcessStatusFinished})
			if tt.putBack {
				client.WithServiceAppVersions("svc-webstage", []platform.AppVersionEvent{
					{ID: "av-newer", Sequence: 2, Status: platform.BuildStatusBackup.Status()}, {ID: "av-web", Sequence: 1, Status: platform.AppVersionStatusActive.Status()}})
			}
			if tt.own != "" {
				client.WithServiceEnv("svc-webstage", []platform.ServiceEnvVar{{Key: tt.own, Content: "x"}})
			}
			if tt.project != "" {
				client.WithProjectEnv([]platform.ProjectEnvVar{{Key: tt.project, Content: "x"}})
			}
			if tt.broken {
				client.WithError("CreateServiceEnvVar", errors.New("no answer"))
			}
			if tt.taken {
				client.WithError("CreateServiceEnvVar", &platform.PlatformError{Code: platform.ErrAPIError, APICode: "userDataDuplicateKey", Message: "not unique"})
			}
			birth := pooledBirth{main: birthMain{zeropsYaml: tt.main}, appID: labApp, progress: newStandupProgress(nil), d: standupDeps{
				source: reviewTestSource{yaml: body, repository: labApp + "/code", commit: commit},
				batch:  batchDeployer{client: client, projectID: "p1", stateDir: stateDir, rtInfo: runtime.Info{ServiceName: "zcp"}}}}
			var uploading *standupFailingBuilds
			if tt.overtaken {
				uploading = &standupFailingBuilds{Mock: client, duringUpload: func(mock *platform.Mock) {
					stage := liveRuntime("svc-webstage", "webstage", "nodejs@22")
					stage.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: "av-new", Source: "CLI", Built: true}
					mock.WithService(&stage)
				}}
				birth.d.batch.client = uploading
			}
			if tt.heads {
				id := hqIdentity(runtime.Info{HQ: &runtime.HQLink{Origin: "https://hq.example.test", ProjectID: "p1", Key: "key", StatePath: filepath.Join(t.TempDir(), "state.json"),
					HTTP: hqtest.StateHQ(`{"rev":1,"projectId":"p1","appId":"`+labApp+`","repos":[{"name":"code","mainHead":"`+commit+`"}]}`, nil)}})
				birth.d.identity = func() hq.Identity { return id }
			}
			if tt.draft {
				birth.draft = &planDraft{branch: "add-api"}
			}

			said := birth.callNewParts(t.Context(), pooledPartsFromPlan(pooledParts("api")), nil, "code")
			if uploading != nil && (len(uploading.at) != 0 || client.CallCounts["DeleteAppVersion"] != 1) {
				t.Errorf("%d builds and %d deletions, want only the stale upload deleted", len(uploading.at), client.CallCounts["DeleteAppVersion"])
			}

			held, err := client.GetServiceEnv(t.Context(), "svc-webstage")
			if err != nil {
				t.Fatal(err)
			}
			var given []string
			for _, v := range held {
				if v.Key != tt.own {
					given = append(given, v.Key+"="+v.Content)
				}
			}
			var want []string
			if tt.given {
				want = []string{"API_URL=http://apistage:3000"}
			}
			if !slices.Equal(given, want) {
				t.Errorf("webstage was given %v, want %v", given, want)
			}
			if built := client.CallCounts["BuildAndDeployAppVersion"]; (built == 1) != tt.built || built > 1 {
				t.Errorf("%d builds, want of webstage alone: %v (%s)", built, tt.built, said)
			}
			if gained, err := gainedIn(stateDir).take("webstage"); err != nil || gained != (tt.given || tt.broken || tt.taken) {
				t.Errorf("webstage is recorded to start again: %v, %v", gained, err)
			}
			if tt.says == "" && said != "" || !strings.Contains(said, tt.says) || strings.Contains(said, "cmsstage") {
				t.Errorf("the plan's answer says %q, want %q", said, tt.says)
			}
		})
	}
}

// RC-STAGE-CALLS — The recipe gives a stage the project does not run yet the
// calls its dev pool's setup declares, in every environment with that
// environment's own name of the part.
// witness: internal/tools/stage_calls.go | if _, running := live[stage.Hostname]; running { → if _, running := live[stage.Hostname]; !running {
// witness: internal/tools/hq_recipe_inputs.go | []string{drafted, yamlBody} → []string{drafted[:0], yamlBody}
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
	// The Draft being handed over adds a call to a part main holds already.
	drafted := strings.Replace(body, "- setup: apipool\n    run:\n      base: nodejs@22\n", "- setup: apipool\n    run:\n      base: nodejs@22\n      envVariables:\n        WEB_URL: http://webstage:3000\n", 1)
	client := platform.NewMock().WithProject(&platform.Project{ID: "p1", Name: "acme-mate-1", Status: "ACTIVE", Mode: "SERIOUS"}).WithServices(services)

	inputs, warnings, err := composeGroupRecipeInputs(t.Context(), client, "p1", "acme", t.TempDir(), testHQAddress, testHQOrg, labApp, "zcp", "", metas, metas,
		func(context.Context, string) (recipeMainSetup, error) { return recipeMainSetup{ZeropsYAML: body}, nil },
		func(context.Context, string) (recipeMainSetup, error) {
			return recipeMainSetup{ZeropsYAML: drafted}, nil
		}, nil)
	if err != nil {
		t.Fatalf("composeGroupRecipeInputs: %v (warnings %v)", err, warnings)
	}
	layout, _, err := bundle.BuildGroupRecipe(inputs)
	if err != nil {
		t.Fatal(err)
	}
	for place, want := range map[string][]string{
		hq.RecipeTierMate:       {"API_URL: http://apistage:3000", "WEB_URL: http://webstage:3000"},
		hq.RecipeTierStage:      {"API_URL: http://api:3000", "WEB_URL: http://web:3000"},
		hq.RecipeTierProduction: {"API_URL: http://api:3000", "WEB_URL: http://web:3000"},
	} {
		i := slices.IndexFunc(layout.Tiers, func(tier recipe.Tier) bool {
			return strings.Contains(hq.RecipeTierPaths[place], " — "+tier.Title+"/")
		})
		if i < 0 || slices.ContainsFunc(want, func(call string) bool { return !strings.Contains(layout.Tiers[i].ImportYAML, call) }) {
			t.Errorf("the %s tier misses %q: %+v", place, want, layout.Tiers)
		}
	}
}
