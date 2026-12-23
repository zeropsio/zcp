package tools

import (
	"slices"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/workflow"
)

// bootTier is an application's AI Agent tier of two pooled parts.
var bootTier = workflow.MateTier{Pairs: []workflow.MateTierPair{
	{DevPool: true, Dev: workflow.MateTierRuntime{Hostname: "apipool"}, Stages: []workflow.MateTierRuntime{{Hostname: "apistage"}}},
	{DevPool: true, Dev: workflow.MateTierRuntime{Hostname: "shoppool"}, Stages: []workflow.MateTierRuntime{{Hostname: "shopstage"}}},
}}

func bootLive(services ...platform.ServiceStack) map[string]*platform.ServiceStack {
	live := map[string]*platform.ServiceStack{}
	for i := range services {
		live[services[i].Name] = &services[i]
	}
	return live
}

func builtService(host string) platform.ServiceStack {
	return platform.ServiceStack{Name: host, Status: platform.ReadServiceStatus("ACTIVE"), ActiveAppVersion: &platform.ActiveAppVersionDigest{ID: host + "-v1", Source: "GIT", Built: true}}
}

// witness: internal/tools/standup.go | if live[rt.Hostname] == nil { → if svc := live[rt.Hostname]; svc == nil || serviceBeingCreated(svc.Status) {
func TestStandupBoot_SBImport_APartTheProjectLacksIsImportedOnce(t *testing.T) {
	t.Parallel()
	classic := workflow.MateTierPair{Dev: workflow.MateTierRuntime{Hostname: "webdev"}, Stages: []workflow.MateTierRuntime{{Hostname: "webstage"}}}
	for _, tc := range []struct {
		name       string
		live       map[string]*platform.ServiceStack
		wantRun    bool
		wantImport map[string][]string
	}{
		{"a part the project lacks, the other built", bootLive(builtService("apipool"), builtService("apistage")), true,
			map[string][]string{"shoppool": {"shoppool", "shopstage"}}},
		{"a part whose stage alone is missing", bootLive(builtService("apipool"), builtService("apistage"), builtService("shoppool")), true,
			map[string][]string{"shoppool": {"shopstage"}}},
		{"a part the import is still creating", bootLive(builtService("apipool"), builtService("apistage"),
			platform.ServiceStack{Name: "shoppool", Status: platform.ReadServiceStatus("CREATING")}, platform.ServiceStack{Name: "shopstage", Status: platform.ReadServiceStatus("CREATING")}), true, nil},
		{"every part built", bootLive(builtService("apipool"), builtService("apistage"), builtService("shoppool"), builtService("shopstage")), false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := pooledPartToBuild(bootTier, tc.live); got != tc.wantRun {
				t.Errorf("the boot runs = %v, want %v", got, tc.wantRun)
			}
			for _, p := range append(slices.Clone(bootTier.Pairs), classic) {
				if got := pooledServicesToImport(p, tc.live); !slices.Equal(got, tc.wantImport[p.Dev.Hostname]) {
					t.Errorf("%s imports %v, want %v", p.Dev.Hostname, got, tc.wantImport[p.Dev.Hostname])
				}
			}
		})
	}
}

// witness: internal/tools/standup.go | if svc := live[dev.Hostname]; svc != nil && ((!p.DevPool && !svc.IsLive()) || (p.DevPool && serviceBeingCreated(svc.Status))) { → if svc := live[dev.Hostname]; svc == nil || ((!p.DevPool && !svc.IsLive()) || (p.DevPool && serviceBeingCreated(svc.Status))) {
func TestStandupWait_SBNoWait_OnlyForWhatTheImportIsCreating(t *testing.T) {
	t.Parallel()
	classic := workflow.MateTier{Pairs: []workflow.MateTierPair{
		{Dev: workflow.MateTierRuntime{Hostname: "webdev"}, Stages: []workflow.MateTierRuntime{{Hostname: "webstage"}}},
	}}
	for _, tc := range []struct {
		name string
		tier workflow.MateTier
		live map[string]*platform.ServiceStack
		want []string
	}{
		{"a pooled part the project lacks", bootTier, bootLive(builtService("apipool"), builtService("apistage")), nil},
		{"a pool the import is still creating", bootTier, bootLive(platform.ServiceStack{Name: "apipool", Status: platform.ReadServiceStatus("CREATING")}, builtService("apistage"), builtService("shoppool"), builtService("shopstage")), []string{"apipool"}},
		{"a dev half the project lacks", classic, bootLive(platform.ServiceStack{Name: "webstage", Status: platform.ReadServiceStatus("READY_TO_DEPLOY")}), nil},
		{"a dev half not running yet", classic, bootLive(platform.ServiceStack{Name: "webdev", Status: platform.ReadServiceStatus("CREATING")}, platform.ServiceStack{Name: "webstage", Status: platform.ReadServiceStatus("READY_TO_DEPLOY")}), []string{"webdev"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := runtimesNotUp(tc.tier, tc.live); !slices.Equal(got, tc.want) {
				t.Errorf("waits for %v, want %v", got, tc.want)
			}
		})
	}
}

// NP-MERGED — Once the Draft that added a part merged, the stand-up the
// recipe repository's merge runs imports the part's stage the project lacks
// and builds it; while the part rides on its Draft, the stand-up of its plan
// builds its pool alone.
// witness: internal/tools/standup.go | sp.draft = s.drafts[p.RepoName] → sp.draft = "add-site"
func TestStandup_NPMerged_AMergeOfGroupImportsAndBuildsTheNewPartsStage(t *testing.T) {
	t.Parallel()
	pair := workflow.MateTierPair{DevPool: true, RepoName: "app", Dev: workflow.MateTierRuntime{Hostname: "sitepool"},
		Stages: []workflow.MateTierRuntime{{Hostname: "sitestage", Setup: "site"}}}
	live := bootLive(builtService("sitepool"))
	if got := pooledServicesToImport(pair, live); !slices.Equal(got, []string{"sitestage"}) {
		t.Errorf("the merged tier imports %v, want the stage the project lacks", got)
	}
	merged := standupSource{appID: "app-1"}.pair(pair)
	if got := merged.bornStages(); len(got) != 1 || got[0].Hostname != "sitestage" {
		t.Errorf("the stand-up after the merge builds stages %+v, want sitestage", got)
	}
	drafted := standupSource{appID: "app-1", drafts: map[string]string{"app": "add-site"}}.pair(pair)
	if got := drafted.bornStages(); len(got) != 0 {
		t.Errorf("the plan's stand-up builds stages %+v of a Draft's part, want its pool alone", got)
	}
}

// witness: internal/tools/standup_recipe_merged.go | if !first && moved != "" && (moved != was || codeMoved) { → if !first && moved != "" && (moved != was && was != "" || codeMoved) {
// witness: internal/tools/standup_recipe_merged.go | first := !started → first := started
// witness: internal/tools/standup_recipe_merged.go | if !first && moved != "" && (moved != was || codeMoved) { → if !first && moved != "" && (moved == was || codeMoved) {
func TestStandup_NPMergeTrigger_AMoveOfTheRecipesMainRunsTheStandup(t *testing.T) {
	t.Parallel()
	failed := hq.MateRead{Cause: &hq.UnavailableError{Code: "unavailable"}}
	at := func(main string) hq.MateRead {
		if main == "" {
			// HQ made the recipe repository; no recipe landed on it yet.
			return hq.HeardMateRead(hq.MateFacts{Repos: []hq.MateRepo{{Name: hq.RecipeRepo}}})
		}
		return hq.HeardMateRead(hq.MateFacts{Repos: []hq.MateRepo{{Name: "app", MainHead: &main}, {Name: hq.RecipeRepo, MainHead: &main}}})
	}
	type step struct {
		read hq.MateRead
		runs bool
	}
	for _, tt := range []struct {
		name  string
		steps []step
	}{
		{"the start's main, then merges", []step{
			{at("a1"), false}, // the service's start: the boot's stand-up covers it
			{at("a1"), false},
			{failed, false},
			{at("b2"), true}, // the merge of a change into group
			{at("b2"), false},
			{at("c3"), true},
		}},
		{"no main at the start, then the first recipe", []step{
			{at(""), false},
			{at(""), false},
			{failed, false},
			{at("a1"), true},
		}},
		{"a failed first read", []step{
			{failed, false},
			{at("a1"), true}, // the main may have moved while unread
			{at("a1"), false},
		}},
	} {
		reads := make(chan hq.MateRead)
		ran := make(chan struct{}, 8)
		done := make(chan struct{})
		go func() {
			defer close(done)
			KeepStandupOnRecipeMerge(t.Context(), reads, func() { ran <- struct{}{} })
		}()
		for i, s := range tt.steps {
			reads <- s.read
			reads <- failed // handed over only once the step's stand-up returned
			select {
			case <-ran:
				if !s.runs {
					t.Errorf("%s, read %d: the stand-up ran though the recipe's main did not move", tt.name, i)
				}
			default:
				if s.runs {
					t.Errorf("%s, read %d: the recipe's main moved and no stand-up ran", tt.name, i)
				}
			}
		}
		close(reads)
		<-done
	}
}

// witness: internal/tools/standup_recipe_merged.go | codeMoved = code != nil && codeMainsMoved(code, mains) → codeMoved = code == nil && codeMainsMoved(code, mains)
func TestStandup_NPCodeTrigger_AMoveOfACodeMainRunsTheStandupOnceTheRecipeHasMain(t *testing.T) {
	t.Parallel()
	failed := hq.MateRead{Cause: &hq.UnavailableError{Code: "unavailable"}}
	steps := []struct {
		name string
		read hq.MateRead
		runs bool
	}{
		{"the service's start", codeMainRead("g1", "a1"), false},
		{"a push to the code main", codeMainRead("g1", "a2"), true},
		{"nothing moved", codeMainRead("g1", "a2"), false},
		{"a read that failed", failed, false},
		{"the same mains after it", codeMainRead("g1", "a2"), false},
		{"a push while the recipe has no main", codeMainRead("", "a3"), false},
	}
	reads := make(chan hq.MateRead)
	ran := make(chan struct{}, 8)
	done := make(chan struct{})
	go func() {
		defer close(done)
		KeepStandupOnRecipeMerge(t.Context(), reads, func() { ran <- struct{}{} })
	}()
	for _, s := range steps {
		reads <- s.read
		reads <- failed // handed over only once the step's stand-up returned
		select {
		case <-ran:
			if !s.runs {
				t.Errorf("%s: the stand-up ran though no main moved", s.name)
			}
		default:
			if s.runs {
				t.Errorf("%s: a code main moved and no stand-up ran", s.name)
			}
		}
	}
	close(reads)
	<-done
}

// stagedCodeMainRead is codeMainRead with HQ naming app's stageHead: stage,
// or null where stage is "".
func stagedCodeMainRead(appMain, stage string) hq.MateRead {
	recipeMain := "g1"
	head := hq.StageHead{Named: true}
	if stage != "" {
		head.Commit = &stage
	}
	repos := []hq.MateRepo{{Name: hq.RecipeRepo, MainHead: &recipeMain}, {Name: "app", MainHead: &appMain, StageHead: head}}
	return hq.HeardMateRead(hq.MateFacts{Repos: repos})
}

// witness: internal/tools/standup_recipe_merged.go | mains[repo.Name] = main + " " + repo.Stage() → mains[repo.Name] = main
func TestStandup_NPStageMove_APushAnUpdateAndFollowingAgainEachRunTheStandup(t *testing.T) {
	t.Parallel()
	steps := []struct {
		name string
		read hq.MateRead
		runs bool
	}{
		{"the service's start, the stage following main", stagedCodeMainRead("a1", "a1"), false},
		{"a push while it follows", stagedCodeMainRead("a2", "a2"), true},
		{"the person holds it on a2", stagedCodeMainRead("a2", ""), true},
		{"a push to the held stage's main, for its pool", stagedCodeMainRead("a3", ""), true},
		{"the same read again", stagedCodeMainRead("a3", ""), false},
		{"Update to main's head", stagedCodeMainRead("a3", "a3"), true},
		{"a push while held on a3", stagedCodeMainRead("a4", "a3"), true},
		{"the person lets it follow main again", stagedCodeMainRead("a4", "a4"), true},
	}
	failed := hq.MateRead{Cause: &hq.UnavailableError{Code: "unavailable"}}
	reads := make(chan hq.MateRead)
	ran := make(chan struct{}, 16)
	done := make(chan struct{})
	go func() {
		defer close(done)
		KeepStandupOnRecipeMerge(t.Context(), reads, func() { ran <- struct{}{} })
	}()
	for _, s := range steps {
		reads <- s.read
		reads <- failed // handed over only once the step's stand-up returned
		select {
		case <-ran:
			if !s.runs {
				t.Errorf("%s: the stand-up ran though neither main nor stage moved", s.name)
			}
		default:
			if s.runs {
				t.Errorf("%s: a main or stage moved and no stand-up ran", s.name)
			}
		}
	}
	close(reads)
	<-done
}

// witness: internal/tools/standup_pooled.go | if stage != "" && repo.MainHead != nil && stage == *repo.MainHead { → if stage != "" {
// witness: internal/tools/standup_pooled.go | if repo == nil || !repo.StageHead.Named { → if repo == nil {
// witness: internal/tools/standup_pooled.go | if s.kind != mate.RowStage || draft != "" { → if draft != "" {
func TestStageTarget_NPStageHeld_AStageIsBuiltAtTheCommitHQNamesForIt(t *testing.T) {
	t.Parallel()
	main, older := "a2", "a1"
	cases := []struct {
		name string
		repo *hq.MateRepo
		want string
	}{
		{"HQ unread", nil, "tip"},
		{"an HQ naming no stageHead", &hq.MateRepo{Name: "app", MainHead: &main}, "tip"},
		{"an HQ naming no stageHead nor main", &hq.MateRepo{Name: "app"}, "tip"},
		{"following: HQ names main", &hq.MateRepo{Name: "app", MainHead: &main, StageHead: hq.StageHead{Named: true, Commit: &main}}, "tip"},
		{"held on an older commit", &hq.MateRepo{Name: "app", MainHead: &main, StageHead: hq.StageHead{Named: true, Commit: &older}}, older},
		{"held with nothing pinned", &hq.MateRepo{Name: "app", MainHead: &main, StageHead: hq.StageHead{Named: true}}, ""},
	}
	for _, c := range cases {
		if got := stageTargetOf(c.repo, "tip"); got != c.want {
			t.Errorf("%s: built at %q, want %q", c.name, got, c.want)
		}
	}
	held := &hq.MateRepo{Name: "app", MainHead: &main, StageHead: hq.StageHead{Named: true}}
	rows := []struct {
		name  string
		s     pooledService
		draft string
		want  string
	}{
		{"its stage, held", pooledService{host: "appstage", kind: mate.RowStage}, "", ""},
		{"its pool, the stage held", pooledService{host: "apppool", kind: mate.RowPool}, "", "tip"},
		{"a Draft's new part", pooledService{host: "appstage", kind: mate.RowStage}, "add-site", "tip"},
	}
	for _, r := range rows {
		if got := rowTargetOf(r.s, r.draft, held, "tip"); got != r.want {
			t.Errorf("%s: built at %q, want %q", r.name, got, r.want)
		}
	}
}

// witness: internal/tools/standup_values.go | isStage := i > 0 → isStage := i >= 0
// witness: internal/tools/standup_values.go | if !isStage || len(keys)+len(projectKeys) == 0 || !svc.IsLive() || !svc.HasDeployedCode() { → if !isStage || len(keys) == 0 || !svc.IsLive() || !svc.HasDeployedCode() {
func TestStandupBoot_SBValues_AMateMadeBeforeGetsWhatTheTierBroughtIn(t *testing.T) {
	t.Parallel()
	tier := func(project, stage string) string {
		return "#zeropsPreprocessor=on\nproject:\n  name: shop\n" + project + "services:\n  - hostname: apipool\n    type: swarm@1\n  - hostname: apistage\n    type: nodejs@22\n" + stage
	}
	const secret = "  vault:\n    SHARED: {value: <@generateRandomString(<24>)>, sensitive: true}\n"
	const link = "    vault:\n      API_URL: http://apistage:8080\n"
	pooled := workflow.MateTier{Pairs: bootTier.Pairs[:1]}
	for _, tc := range []struct {
		name         string
		yaml         string
		stage        string
		wantSet      int
		wantRestarts int
	}{
		{"a secret on the project and a link on the stage", tier(secret, link), "ACTIVE", 2, 1},
		{"a secret on the project alone", tier(secret, ""), "ACTIVE", 1, 1},
		{"a link on a stage not running", tier("", link), "STOPPED", 1, 0},
		{"nothing lacking", tier("", ""), "ACTIVE", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pool, stage := builtService("apipool"), builtService("apistage")
			pool.ID, stage.ID, stage.Status = "svc-pool", "svc-stage", platform.ReadServiceStatus(tc.stage)
			mock := platform.NewMock().WithServices([]platform.ServiceStack{pool, stage}).
				WithProcess(&platform.Process{ID: "proc-projenvset", Status: platform.ProcessStatusFinished}).
				WithProcess(&platform.Process{ID: "proc-envset-svc-stage", Status: platform.ProcessStatusFinished})
			d := standupDeps{batch: batchDeployer{client: mock, projectID: "proj-1"}}
			d.addTierValues(t.Context(), standupSource{tier: pooled, tierYAML: tc.yaml}, bootLive(pool, stage), nil)
			if got := mock.CallCount("CreateProjectEnv") + mock.CallCount("CreateServiceEnvVar"); got != tc.wantSet {
				t.Errorf("%d writes, want %d", got, tc.wantSet)
			}
			if got := mock.CallCount("RestartService"); got != tc.wantRestarts {
				t.Errorf("%d restarts, want %d", got, tc.wantRestarts)
			}
		})
	}
}
