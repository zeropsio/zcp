package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/workflow"
)

// witness: internal/tools/standup.go | hqc.Once().RecipeTier(ctx, hq.RecipeTierMate) → hqc.RecipeTier(ctx, hq.RecipeTierMate)
func TestStandup_SBHQRetry_AServiceRestartDoesNotHideTheNextAnswer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		hqc := previewTestHQ(t, func(*http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return previewTestRefusal(http.StatusServiceUnavailable, hqUnavailableBody), nil
			}
			return previewTestRefusal(http.StatusForbidden, `{"code":"key_refused"}`), nil
		})
		var messages []string
		progress := newStandupProgress(func(message string, _, _ float64) {
			messages = append(messages, message)
		})
		start := time.Now()
		_, stop := (standupDeps{hqWait: time.Second}).readTier(t.Context(), hqc, progress)
		if calls != 2 || stop == nil || stop.class != platform.ClassRefused || time.Since(start) != 0 || !strings.Contains(strings.Join(messages, " "), "asking again") {
			t.Errorf("after %s, %d calls, stop %+v, progress %v, want one immediate retry and the refusal", time.Since(start), calls, stop, messages)
		}
	})
}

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

// witness: internal/tools/standup.go | if p.DevPool || !half.dev || svc.IsLive() { → if p.DevPool || host != p.Dev.Hostname || svc.IsLive() {
func TestStandup_SBDevLive_EveryClassicDevServiceMustRun(t *testing.T) {
	t.Parallel()
	pair := workflow.MateTierPair{
		Dev:         workflow.MateTierRuntime{Hostname: "webdev"},
		DevServices: []workflow.MateTierRuntime{{Hostname: "apidev"}},
		Stages:      []workflow.MateTierRuntime{{Hostname: "webstage"}},
	}
	for _, tc := range []struct {
		stopped, failedHost string
	}{
		{"apidev", "apidev"},
		{"webdev", "webdev"},
		{"webstage", ""},
	} {
		t.Run(tc.stopped, func(t *testing.T) {
			t.Parallel()
			live := bootLive(builtService("webdev"), builtService("apidev"), builtService("webstage"))
			live[tc.stopped].Status = platform.ReadServiceStatus("STOPPED")
			sp := &standupPair{pair: pair, dev: live["webdev"]}
			ok := (standupDeps{}).presentAndRunning(sp, standupSource{}, live)
			wantReady := tc.failedHost == ""
			if ok != wantReady || sp.failedHost != tc.failedHost || (sp.failed == "") != wantReady {
				t.Fatalf("ready = %t, failed host = %q, failure = %q, want failed host %q", ok, sp.failedHost, sp.failed, tc.failedHost)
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
			KeepStandupOnRecipeMerge(t.Context(), reads, nil, func() { ran <- struct{}{} })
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
		KeepStandupOnRecipeMerge(t.Context(), reads, nil, func() { ran <- struct{}{} })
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
		KeepStandupOnRecipeMerge(t.Context(), reads, nil, func() { ran <- struct{}{} })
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
// witness: internal/tools/standup_pooled.go | return repo.Landing }) { → return false && repo.Landing }) {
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
	// As HQ answers them: app first, its stage without a commit.
	for _, w := range []struct{ name, repos, want string }{
		{"a held stage, nothing landing",
			`[{"name":"app","mainHead":"a2","stageHead":null},{"name":"group","mainHead":"b1","stageHead":null}]`, "Update on its merged app builds it"},
		{"a held stage, a change landed in app and not in group",
			`[{"name":"app","mainHead":"a2","stageHead":null,"landing":true},{"name":"group","mainHead":"b1","stageHead":null}]`, "Merge again on that change finishes it"},
		{"a held stage, a change landed in web and not in app",
			`[{"name":"app","mainHead":"a2","stageHead":null},{"name":"web","mainHead":"c2","stageHead":null,"landing":true}]`, "Merge again on that change finishes it"},
		{"a following stage, a change landed in app and not in group",
			`[{"name":"app","mainHead":"a2","stageHead":null,"landing":true},{"name":"group","mainHead":"b1"}]`, "Merge again on that change finishes it"},
	} {
		var repos []hq.MateRepo
		if err := json.Unmarshal([]byte(w.repos), &repos); err != nil {
			t.Fatal(err)
		}
		if got := stageWithoutCommit("appstage", repos); !strings.Contains(got, w.want) {
			t.Errorf("%s: said %q, want %q in it", w.name, got, w.want)
		}
	}
}

// witness: internal/tools/standup_pooled.go | found.seen == seenFailed → found.seen != seenAbsent
func TestStandup_NPStageFailed_TheAgentsCallBuildsAFailedMainAgain(t *testing.T) {
	t.Parallel()
	main, older := strings.Repeat("a", 40), strings.Repeat("b", 40)
	following := &hq.MateRepo{Name: "app", MainHead: &main, StageHead: hq.StageHead{Named: true, Commit: &main}}
	svc := platform.ServiceStack{ID: "s1", Name: "appstage", ProjectID: "p1", Status: platform.ReadServiceStatus("ACTIVE"),
		ActiveAppVersion: &platform.ActiveAppVersionDigest{ID: "v1", Source: "GIT", Built: true}}
	version := func(id, commit, status string) platform.AppVersionEvent {
		return platform.AppVersionEvent{ID: id, ServiceStackID: "s1", Name: ops.AppVersionName(commit), Status: platform.ReadVersionStatus(status)}
	}
	old := version("v1", older, platform.AppVersionStatusActive.String())
	for _, c := range []struct {
		name     string
		versions []platform.AppVersionEvent
		repo     *hq.MateRepo
		bound    time.Duration
		want     bool
	}{
		{"main failed, older code runs", []platform.AppVersionEvent{version("v2", main, platform.BuildStatusDeployFailed.String()), old}, following, 0, true},
		{"the service's own run", []platform.AppVersionEvent{version("v2", main, platform.BuildStatusDeployFailed.String()), old}, following, time.Minute, true},
		{"main never deployed here", []platform.AppVersionEvent{old}, following, 0, false},
		{"main still builds", []platform.AppVersionEvent{version("v2", main, platform.BuildStatusBuilding.String()), old}, following, 0, false},
		{"held with nothing pinned", []platform.AppVersionEvent{version("v2", main, platform.BuildStatusDeployFailed.String()), old},
			&hq.MateRepo{Name: "app", MainHead: &main, StageHead: hq.StageHead{Named: true}}, 0, false},
		{"HQ unread", []platform.AppVersionEvent{version("v2", main, platform.BuildStatusDeployFailed.String()), old}, nil, 0, false},
	} {
		mock := platform.NewMock().WithServices([]platform.ServiceStack{svc}).WithService(&svc).
			WithServiceAppVersions("s1", c.versions).WithAppVersionEvents(c.versions)
		d := standupDeps{batch: batchDeployer{client: mock, projectID: "p1"}, runBound: c.bound}
		if _, got, err := d.stageDeployFailed(t.Context(), &svc, c.repo); err != nil || got != c.want {
			t.Errorf("%s: deploy failed %t, want %t", c.name, got, c.want)
		}
	}
}

// witness: internal/tools/standup_boot.go | (named || !hasClassic) { → st.Verdict != nil {
func TestStandupBoot_SBLeftFailure_AFailureOfAServiceNoPartRunsIsJudgedAgain(t *testing.T) {
	t.Parallel()
	failed := func(hosts ...string) mate.StandupStatus {
		st := mate.StandupStatus{State: mate.StandupFailed}
		for _, host := range hosts {
			st.Services = append(st.Services, mate.StandupService{Hostname: host, State: mate.StepFailed})
		}
		return st
	}
	for _, tc := range []struct {
		name string
		st   mate.StandupStatus
		want bool
	}{
		{"failed on a tool the tier pairs with nothing", failed("mailpit"), true},
		{"failed on a part of the tier", failed("mailpit", "apistage"), true},
		{"failed naming no service", failed(), true},
		{"done", mate.StandupStatus{State: mate.StandupDone}, false},
	} {
		d, progress, _ := bootSetup(t)
		if err := mate.UpdateStandup(d.statusPath, func(st *mate.StandupStatus) { *st = tc.st }); err != nil {
			t.Fatal(err)
		}
		job := d.bootRun(t.Context(), t.Context(), progress)
		if job != nil {
			job()
		}
		if got := job != nil; got != tc.want {
			t.Errorf("%s: judged again = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// heldPool records the containers a scale asks of the mock's pool.
type heldPool struct {
	*platform.Mock
	mu   sync.Mutex
	most []int32
}

func (h *heldPool) SetAutoscaling(_ context.Context, _ string, params platform.AutoscalingParams) (*platform.Process, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.most = append(h.most, *params.HorizontalMaxCount)
	return nil, nil //nolint:nilnil // applied at once: no process
}

// SB-OWNSETUP — see standup_boot_SENTENCES.md.
// witness: internal/tools/standup_pooled.go | gaps = setup.gaps.Stage → gaps = setup.gaps.Pool
// witness: internal/tools/standup_pooled.go | is missing or incomplete.", sp.pair.RepoName) → is missing or incomplete.", sp.repository)
// witness: internal/tools/standup_pooled.go | live[s.host].ID, setup.previewPorts); err → live[s.host].ID, 0); err
func TestStandupBuild_SBOwnSetup_ABrokenPoolHoldsBackNoPreview(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	const stage = "zerops:\n  - setup: site\n    run:\n      base: nodejs@22\n  - setup: sitepool\n    run:\n      base: nodejs@22\n      start: zcp-devsup run\n"
	const port = "        - port: %d\n          httpSupport: true\n"
	three := stage + "      ports:\n" + fmt.Sprintf(port, 4001) + fmt.Sprintf(port, 4002) + fmt.Sprintf(port, 4003)
	for _, tt := range []struct {
		name, yaml string
		pool       bool // the pool is built
		most       []int32
	}{
		{name: "no preview port", yaml: stage},
		{name: "three preview ports", yaml: three, pool: true, most: []int32{3}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lab := newNewPartLab(t, false)
			lab.hq.landAs("app", "Ada", "ada@example.invalid", "Set up development", map[string]string{
				"zerops.yaml": tt.yaml, devsup.DeclarationPath: `{"version": 1, "previewPortBase": 4000, "servers": []}`})
			pool, site := liveRuntime("svc-pool", "sitepool", "swarm@1"), liveRuntime("svc-stage", "sitestage", "nodejs@22")
			pool.ActiveAppVersion, site.ActiveAppVersion = nil, nil
			pool.CurrentAutoscaling = &platform.CustomAutoscaling{HorizontalMaxCount: 10}
			client := &heldPool{Mock: platform.NewMock().WithServices([]platform.ServiceStack{pool, site})}
			d := standupDeps{batch: batchDeployer{client: client, projectID: labMate, stateDir: t.TempDir()},
				readBearer: func(context.Context, string) (string, error) { return "bearer", nil },
				source:     reviewTestSource{yaml: tt.yaml, repository: labApp + "/app"}}
			pair := standupSource{appID: labApp}.pair(workflow.MateTierPair{DevPool: true, RepoName: "app", Dev: workflow.MateTierRuntime{Hostname: "sitepool", Setup: "sitepool"},
				Stages: []workflow.MateTierRuntime{{Hostname: "sitestage", Setup: "site"}}})
			rows := newStandupVerdictRows(newStandupStatus(filepath.Join(t.TempDir(), "status.json")), pooledServices([]*standupPair{pair}))
			hqc, err := hq.Open(lab.hq.client(), lab.birth.d.identity())
			if err != nil {
				t.Fatal(err)
			}

			got := d.buildPooled(t.Context(), hqc, []*standupPair{pair}, nil, rows, newStandupProgress(nil)).verdict.Rows

			if built := got[0].AppVersionID != ""; built != tt.pool {
				t.Errorf("the pool is built: %t, want %t (%+v)", built, tt.pool, got[0])
			}
			if got[1].AppVersionID == "" {
				t.Errorf("the stage is not built: %+v", got[1])
			}
			if !tt.pool && (!strings.Contains(got[0].Cause, "app") || strings.Contains(got[0].Cause, labApp) || !strings.Contains(got[0].Next, "4001")) {
				t.Errorf("cause %q, next %q: want the repository without the application's id, and the port in the step", got[0].Cause, got[0].Next)
			}
			if !slices.Equal(client.most, tt.most) {
				t.Errorf("the pool is held at %v, want %v", client.most, tt.most)
			}
		})
	}
}

func bootSetup(t *testing.T, other ...platform.ServiceStack) (standupDeps, *standupProgress, *platform.Mock) {
	t.Helper()
	app, main := "app", standupHead
	read := hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "api", MainHead: &main}, {Name: hq.RecipeRepo, MainHead: &main}}})
	id := hq.Identity{Origin: "https://hq.example", OrgID: "org", ProjectID: "project", Key: "test", State: taskStateSource{read: read}}
	tier := strings.Replace(gateTier, "    SHARED: hello", "", 1)
	server := gateHQ{answer: func(r *http.Request) (*http.Response, error) {
		if strings.HasPrefix(r.URL.Path, "/git/") {
			return previewTestAnswer(""), nil
		}
		return previewTestAnswer(gateJSON(t, hq.RecipeTier{State: hq.RecipePresent, MainHead: main, ImportYAML: tier})), nil
	}}
	pool, stage := builtService("apipool"), builtService("apistage")
	pool.ServiceStackTypeInfo.ServiceStackTypeVersionName = "swarm@1"
	pool.ID, stage.ID = pool.Name, stage.Name
	name := ops.AppVersionName(main)
	stage.ActiveAppVersion.Name = &name
	client := platform.NewMock().WithServices(append(other, pool, stage, builtService("redis")))
	path := filepath.Join(t.TempDir(), "status.json")
	d := standupDeps{
		identity: func() hq.Identity { return id }, statusPath: path, status: newStandupStatus(path),
		batch:      batchDeployer{client: client, projectID: id.ProjectID, stateDir: t.TempDir(), httpClient: server},
		readBearer: func(context.Context, string) (string, error) { return "ready", nil },
		runBound:   time.Minute, hqWait: -1,
	}
	progress := newStandupProgress(nil)
	progress.status = d.status
	return d, progress, client
}

func bootSection(t *testing.T, d standupDeps, progress *standupProgress, prior mate.StandupStatus) mate.StandupStatus {
	t.Helper()
	if err := mate.UpdateStandup(d.statusPath, func(st *mate.StandupStatus) { *st = prior }); err != nil {
		t.Fatal(err)
	}
	if err := mate.MarkLaunch(d.statusPath, time.Date(2026, 10, 1, 18, 1, 0, 0, time.UTC), func(int, string) bool { return false }); err != nil {
		t.Fatal(err)
	}
	if job := d.bootRun(t.Context(), t.Context(), progress); job != nil {
		job()
	}
	got, err := mate.ReadStatus(d.statusPath)
	if err != nil {
		t.Fatal(err)
	}
	return got.Standup
}

// witness: internal/tools/standup.go | if stop != nil && stop.nothing { → if stop != nil && stop.nothing && stop.err != nil {
func TestStandupBoot_SBEmpty_OnlyConfirmedAbsenceLeavesNoFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		answer hq.Doer
		empty  bool
	}{
		{"no recipe", refusingDoer{200, hqtest.Recipe(t, "tier.absent")}, true},
		{"no app", refusingDoer{403, `{"code":"forbidden","reason":"mate_not_in_app"}`}, true},
		{"no pair", refusingDoer{200, `{"state":"present","importYaml":"services: [{hostname: db, type: postgresql@17}]"}`}, true},
		{"unknown", refusingDoer{200, `{}`}, false},
		{"malformed", refusingDoer{200, `{"state":"present","importYaml":"["}`}, false},
		{"silent", checkLogDoer(func(*http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded }), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, p, client := bootSetup(t)
			client.WithServices(nil)
			d.batch.httpClient = tc.answer
			for _, state := range []string{mate.StandupIdle, mate.StandupDone} {
				prior := mate.StandupStatus{State: state, StartedAt: "2026-10-01T18:00:00Z"}
				if err := mate.UpdateStandup(d.statusPath, func(st *mate.StandupStatus) { *st = prior }); err != nil {
					t.Fatal(err)
				}
				before, _ := mate.ReadStatus(d.statusPath)
				if !d.run(t.Context(), p).IsError {
					t.Fatal("expected a refusal")
				}
				got, err := mate.ReadStatus(d.statusPath)
				if err != nil || tc.empty && !reflect.DeepEqual(got.Standup, before.Standup) || !tc.empty && (got.Standup.State != mate.StandupFailed || got.Standup.Error == "") {
					t.Errorf("after %s got %s, expected unchanged = %t", state, got.Standup.State, tc.empty)
				}
			}
			prior := mate.StandupStatus{State: mate.StandupFailed, StartedAt: "2026-10-01T18:00:00Z"}
			got := bootSection(t, d, p, prior)
			if (got.State == mate.StandupIdle) != tc.empty {
				t.Errorf("boot got %s", got.State)
			}
			d.batch.httpClient = checkLogDoer(func(r *http.Request) (*http.Response, error) {
				if err := mate.UpdateStandup(d.statusPath, func(st *mate.StandupStatus) { st.StartedAt = "2026-10-02T18:00:00Z" }); err != nil {
					t.Fatal(err)
				}
				return tc.answer.Do(r)
			})
			if got := bootSection(t, d, p, prior); got.State != mate.StandupFailed || got.StartedAt == prior.StartedAt {
				t.Error("lost newer failure")
			}
		})
	}
}

// witness: internal/tools/standup_boot.go | (named || !hasClassic) { → len(st.Services) > 0 {
func TestStandupBoot_SBRecheck_ACutAfterTheLastBuildNeedsUsablePools(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ bearer, status, want string }{
		{"ready", "ACTIVE", mate.StandupDone},
		{"ready", "STOPPED", mate.StandupDone}, // zcp stops a pool nobody uses
		{"", "ACTIVE", mate.StandupFailed},
	} {
		synctest.Test(t, func(t *testing.T) {
			d, p, client := bootSetup(t)
			live := listedServices(t, client)
			live[0].Status = platform.ReadServiceStatus(tc.status)
			client.WithServices(live)
			d.readBearer = func(context.Context, string) (string, error) { return tc.bearer, nil }
			prior := mate.StandupStatus{State: mate.StandupRunning, StartedAt: "2026-10-01T18:00:00Z",
				Verdict: &mate.StandupVerdict{Headline: mate.HeadlineDone, Rows: []mate.StandupRow{
					{Hostname: "apipool", Kind: mate.RowPool, State: mate.RowDone},
					{Hostname: "apistage", Kind: mate.RowStage, State: mate.RowDone},
				}},
			}
			got := bootSection(t, d, p, prior)
			if got.State != tc.want || got.StartedAt != prior.StartedAt || got.Verdict == nil || string(got.Verdict.Headline) != tc.want || client.CallCount("BuildAndDeployAppVersion") != 0 {
				t.Errorf("got %s, want %s with fresh verdict and no builds", got.State, tc.want)
			}
		})
	}
}

// witness: internal/tools/standup_pooled.go | case failed && !d.retryFailedStage: → case failed && d.retryFailedStage:
// witness: internal/tools/standup_pooled.go | in.Unready = found.unready → in.Unready = 0
func TestStandupBoot_SBTarget_AnOlderStageCannotClearTheFailedTarget(t *testing.T) {
	t.Parallel()
	d, p, client := bootSetup(t)
	live := listedServices(t, client)
	pool, stage := &live[0], &live[1]
	pool.ActiveAppVersion = nil
	pool.Status = platform.ReadServiceStatus("READY_TO_DEPLOY")
	old := ops.AppVersionName(strings.Repeat("b", 40))
	stage.ActiveAppVersion.Name = &old
	failed := platform.AppVersionEvent{ID: "v2", ServiceStackID: stage.ID, Name: ops.AppVersionName(standupHead), Status: platform.BuildStatusDeployFailed.Status()}
	av := "av-apipool-zcp " + standupHead
	client.WithServices(live).WithAppVersionEvents([]platform.AppVersionEvent{failed}).
		WithServiceAppVersions(pool.ID, []platform.AppVersionEvent{{ID: av, ServiceStackID: pool.ID, Status: platform.AppVersionStatusActive.Status()}}).
		WithProcess(&platform.Process{ID: "build-" + av, Status: platform.ProcessStatusFinished}).
		WithProjectProcesses([]platform.Process{{ID: "p2", ActionName: "stack.build", Status: platform.ProcessStatusFailed, ErrorCode: platform.ProcessErrorReadiness,
			ServiceStacks: []platform.ServiceStackRef{{ID: stage.ID}}, AppVersion: &platform.ProcessAppVersion{ID: "v2", Name: failed.Name, ReadinessRanOut: 5 * time.Minute}}})
	files, err := ops.SetupFiles([]ops.PoolPart{{Part: "api", Pool: "apipool", Stage: "apistage", DevType: "nodejs@22", StageType: "nodejs@22"}}, schema.Embedded(), "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	server := d.batch.httpClient.(gateHQ)
	server.files = files
	d.batch.httpClient = server
	d.source = reviewTestSource{yaml: files["zerops.yaml"], repository: "app/api"}
	got := bootSection(t, d, p, mate.StandupStatus{State: mate.StandupIdle})
	if got.State != mate.StandupFailed || got.Verdict == nil || got.Verdict.Headline != mate.HeadlineFailed || len(got.Verdict.Rows) != 2 ||
		got.Verdict.Rows[0].State != mate.RowDone || got.Verdict.Rows[1].AppVersionID != "v2" || got.Verdict.Rows[1].Next == "" ||
		client.CallCount("BuildAndDeployAppVersion") != 1 {
		t.Fatalf("setup %s, builds %d, want the failed target and only the pool built", got.State, client.CallCount("BuildAndDeployAppVersion"))
	}
	if row := got.Verdict.Rows[1]; !strings.Contains(row.Cause, "readiness check did not pass within 5m") {
		t.Errorf("cause %q, want the readiness check the failed target did not pass", row.Cause)
	}
	pool.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: av, Source: "GIT", Built: true}
	pool.Status = platform.ReadServiceStatus("ACTIVE")
	client.WithServices(live)
	got = bootSection(t, d, p, got)
	if got.State != mate.StandupFailed || got.Verdict == nil || got.Verdict.Rows[1].AppVersionID != "v2" || client.CallCount("BuildAndDeployAppVersion") != 1 {
		t.Fatal("a restart treated older code as a repair or repeated the failed deploy")
	}
	stage.ActiveAppVersion = nil
	stage.Status = platform.ReadServiceStatus("READY_TO_DEPLOY")
	client.WithServices(live)
	got = bootSection(t, d, p, got)
	if got.State != mate.StandupFailed || client.CallCount("BuildAndDeployAppVersion") != 1 {
		t.Fatal("boot repeated or cleared the failed target without an older version")
	}
	stage.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: "v1", Source: "GIT", Built: true, Name: &old}
	stage.Status = platform.ReadServiceStatus("ACTIVE")
	client.WithServices(live).WithError("BuildAndDeployAppVersion", context.Canceled)
	d.runBound = 0
	if d.run(t.Context(), p).IsError || client.CallCount("BuildAndDeployAppVersion") != 2 {
		t.Error("the explicit call did not try the failed stage again")
	}
}

// witness: internal/tools/standup_boot.go | return !svc.IsLive() → return false
// witness: internal/tools/standup_boot.go | if svc == nil { → if svc != nil && !svc.IsLive() { return true }; if svc == nil {
// witness: internal/tools/standup_boot.go | return !svc.HasDeployedCode() || err != nil || bearer == "" → return !svc.HasDeployedCode() || err == nil || bearer == ""
// witness: internal/tools/standup_boot.go | return !svc.HasDeployedCode() || err != nil || bearer == "" → return err != nil || bearer == ""
// witness: internal/tools/standup_boot.go | return !svc.HasDeployedCode() || err != nil || bearer == "" → return !svc.HasDeployedCode() || err != nil || bearer == "never"
// witness: internal/tools/standup.go | progress.st().begin(left, d.called) → progress.st().begin(mate.StandupStatus{Verdict: left.Verdict}, d.called)
// witness: internal/tools/standup.go | outcome.verdict = rows.own() → outcome.verdict = rows.verdict()
func TestStandupBoot_SBOutside_ThePooledRunCannotClearAnotherFailure(t *testing.T) {
	t.Parallel()
	draft, classic := builtService("draftpool"), builtService("webdev")
	draft.ServiceStackTypeInfo.ServiceStackTypeVersionName = "swarm@1"
	classic.Status = platform.ReadServiceStatus("STOPPED")
	draftRow := mate.StandupStatus{State: mate.StandupFailed, Error: draft.Name, Verdict: &mate.StandupVerdict{Headline: mate.HeadlineFailed,
		Rows: []mate.StandupRow{{Hostname: draft.Name, Kind: mate.RowPool, State: mate.RowFailed}}}}
	for bearer, want := range map[string]string{"ready": mate.StandupDone, "": mate.StandupFailed} {
		d, p, _ := bootSetup(t, draft)
		d.readBearer = func(_ context.Context, pool string) (string, error) {
			if pool == draft.Name {
				return bearer, nil
			}
			return "ready", nil
		}
		if got := bootSection(t, d, p, draftRow); got.State != want {
			t.Errorf("a built Draft pool with bearer %q left the setup %s, want %s", bearer, got.State, want)
		}
	}
	draft.Status = platform.ReadServiceStatus("STOPPED")
	d, p, _ := bootSetup(t, draft)
	if got := bootSection(t, d, p, draftRow); got.State != mate.StandupDone {
		t.Errorf("a built Draft pool asleep left the setup %s", got.State)
	}
	draft.ActiveAppVersion = nil
	for _, svc := range []platform.ServiceStack{classic, draft} {
		d, p, _ := bootSetup(t, svc)
		prior := mate.StandupStatus{State: mate.StandupFailed, Error: svc.Name}
		if svc.Name == draft.Name {
			prior.Verdict = &mate.StandupVerdict{Headline: mate.HeadlineFailed, Rows: []mate.StandupRow{{Hostname: svc.Name, Kind: mate.RowPool, State: mate.RowFailed}}}
		} else {
			prior.Services = []mate.StandupService{{Hostname: svc.Name, State: mate.StepFailed}}
		}
		if got := bootSection(t, d, p, prior); got.State != mate.StandupFailed || got.Error != svc.Name {
			t.Errorf("lost %s failure", svc.Name)
		}
		prior.StartedAt = "2026-10-01T18:00:00Z"
		own := mate.StandupRow{Hostname: "apipool", Kind: mate.RowPool, State: mate.RowFailed}
		if prior.Verdict == nil {
			prior.Verdict = &mate.StandupVerdict{Headline: mate.HeadlineFailed}
		}
		prior.Verdict.Rows = append(prior.Verdict.Rows, own)
		if err := mate.UpdateStandup(d.statusPath, func(st *mate.StandupStatus) { *st = prior }); err != nil {
			t.Fatal(err)
		}
		answer := getTextContent(t, d.run(t.Context(), p))
		got, err := mate.ReadStatus(d.statusPath)
		if err != nil {
			t.Fatal(err)
		}
		if st := got.Standup; st.State != mate.StandupFailed || !strings.Contains(st.Error, svc.Name) || strings.Contains(st.Error, own.Hostname) || st.StartedAt == prior.StartedAt {
			t.Errorf("the explicit run left %s, %q from %s, want only %s's failure", st.State, st.Error, st.StartedAt, svc.Name)
		}
		if !strings.Contains(answer, `"standUp":"done"`) {
			t.Errorf("the answer counts another run's failure: %s", answer)
		}
	}
	web := builtService("webdev")
	src := standupSource{gate: &tierGate{live: bootLive(web)}, tier: workflow.MateTier{Pairs: []workflow.MateTierPair{{Dev: workflow.MateTierRuntime{Hostname: "webdev"}}}}}
	if got := (standupDeps{}).failuresLeft(t.Context(), mate.StandupStatus{Services: []mate.StandupService{{Hostname: "webdev", State: mate.StepFailed}}}, src, false); len(got.Services) != 1 {
		t.Error("lost the failure of the tier's running classic pair")
	}
}

// reposUnread answers the application and misses the later read of the repositories alone.
type reposUnread struct{ taskStateSource }

func (s reposUnread) Read(parts ...hq.MatePart) hq.MateRead {
	if len(parts) == 1 && parts[0] == hq.MatePartRepos {
		return hq.MateRead{Cause: &hq.UnavailableError{Code: "unavailable"}}
	}
	return s.read
}

// witness: internal/tools/standup_pooled.go | svc.HasDeployedCode() && !d.failedBefore[s.host]: → false:
// witness: internal/tools/standup_pooled.go | svc.HasDeployedCode() && !d.failedBefore[s.host]: → svc.HasDeployedCode():
func TestStandupBoot_SBUnread_AMissedReadIsNoFailedDeploy(t *testing.T) {
	t.Parallel()
	for failed, want := range map[string]string{"apipool": mate.StandupDone, "apistage": mate.StandupFailed} {
		d, p, client := bootSetup(t)
		id := d.identity()
		id.State = reposUnread{id.State.(taskStateSource)}
		d.identity = func() hq.Identity { return id }
		prior := mate.StandupStatus{State: mate.StandupFailed, Verdict: &mate.StandupVerdict{Headline: mate.HeadlineFailed,
			Rows: []mate.StandupRow{{Hostname: failed, Kind: mate.RowStage, State: mate.RowFailed}}}}
		if got := bootSection(t, d, p, prior); got.State != want || client.CallCount("BuildAndDeployAppVersion") != 0 {
			t.Errorf("%s failed before: setup %s (%s), want %s and no build", failed, got.State, got.Error, want)
		}
	}
}

// witness: internal/tools/standup.go | d.called = d.status.stamp() → d.called = ""
func TestStandup_SBCalled_TheSectionStartsWithTheCall(t *testing.T) {
	t.Parallel()
	d, p, _ := bootSetup(t)
	at := time.Date(2026, 10, 1, 18, 0, 0, 0, time.UTC)
	var late atomic.Bool
	d.status.now = func() time.Time {
		if late.Load() {
			return at.Add(time.Minute)
		}
		return at
	}
	server := d.batch.httpClient.(gateHQ)
	answer := server.answer
	server.answer = func(r *http.Request) (*http.Response, error) {
		late.Store(true)
		return answer(r)
	}
	d.batch.httpClient = server
	d.run(t.Context(), p)
	got, err := mate.ReadStatus(d.statusPath)
	if err != nil {
		t.Fatal(err)
	}
	if want := at.Format(time.RFC3339); got.Standup.StartedAt != want || got.Standup.CallStartedAt != want {
		t.Errorf("started %s, called %s, want both %s", got.Standup.StartedAt, got.Standup.CallStartedAt, want)
	}
}
