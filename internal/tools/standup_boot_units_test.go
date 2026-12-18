package tools

import (
	"slices"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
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

// witness: internal/tools/standup_recipe_merged.go | if was != "" && moved != was { → if was != "" && moved == was {
// witness: internal/tools/standup_recipe_merged.go | if was != "" && moved != was { → if moved != was {
func TestStandup_NPMergeTrigger_AMoveOfTheRecipesMainRunsTheStandup(t *testing.T) {
	t.Parallel()
	at := func(main string) hq.MateRead {
		return hq.HeardMateRead(hq.MateFacts{Repos: []hq.MateRepo{{Name: "app", MainHead: &main}, {Name: hq.RecipeRepo, MainHead: &main}}})
	}
	reads := make(chan hq.MateRead)
	ran := make(chan string, 8)
	var main string
	done := make(chan struct{})
	go func() {
		defer close(done)
		KeepStandupOnRecipeMerge(t.Context(), reads, func() { ran <- main })
	}()
	for _, step := range []struct {
		main string
		runs bool
	}{
		{"a1", false}, // the service's start: the boot's stand-up covers it
		{"a1", false}, // a read naming the same main
		{"b2", true},  // the merge of a change into group
		{"b2", false},
		{"c3", true},
	} {
		main = step.main
		reads <- at(step.main)
		reads <- hq.HeardMateRead(hq.MateFacts{}) // a read naming no recipe main moves nothing
		select {
		case got := <-ran:
			if !step.runs {
				t.Errorf("main %s: the stand-up ran though the recipe's main did not move", got)
			}
		default:
			if step.runs {
				t.Errorf("main %s: the recipe's main moved and no stand-up ran", step.main)
			}
		}
	}
	close(reads)
	<-done
}
