package workflow

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/knowledge"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
)

// witness: internal/workflow/bootstrap_guide_assembly.go | stage: main's preview, runs main → stage: preview
func TestBootstrapGuide_BGURLs_LabelsStageByEnvironment(t *testing.T) {
	t.Parallel()
	urls := []RuntimeURL{
		{Hostname: "appdev", Role: RuntimeURLRoleDev, URL: "https://dev.example"},
		{Hostname: "appstage", Role: RuntimeURLRoleStage, URL: "https://stage.example", Handoff: true},
	}
	const draft = "Once the draft is ready, tell the person they can open it in Mate."
	const missing = "No runtime URL could be resolved yet — subdomain access may still be propagating. Re-check via `zerops_workflow action=\"status\"` or `zerops_discover`.\n"
	const footer = "\nA hostname not listed above could not be resolved yet — this never blocks close; re-check via `zerops_discover` if needed.\n"
	const standalone = "## Runtime URLs\n\n" +
		"**Hand this URL back to the user as their " + "preview** — a copy with test data, never \"online\", \"live\" or \"stage\", nothing to install or share (stage half — the dev container is idle by design, do not hand that one back): https://stage.example\n\n" +
		"| Hostname | Role | URL |\n|---|---|---|\n" +
		"| `appdev` | dev | https://dev.example |\n" +
		"| `appstage` | stage (handoff) | https://stage.example |\n" + footer
	const mate = "## Runtime URLs\n\n" + draft + "\n\n" +
		"| Hostname | Role | URL |\n|---|---|---|\n" +
		"| `appdev` | dev | https://dev.example |\n" +
		"| `appstage` | stage: main's preview, runs main | https://stage.example |\n" + footer
	for _, tc := range []struct {
		name string
		urls []RuntimeURL
		mate bool
		want string
	}{
		{"mate stage", urls, true, mate},
		{"mate unresolved", nil, true, "## Runtime URLs\n\n" + draft + "\n\n" + missing},
		{"standalone stage", urls, false, standalone},
		{"standalone unresolved", nil, false, "## Runtime URLs\n\n" + missing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := FormatRuntimeURLsForGuide(tc.urls, tc.mate, draft); got != tc.want {
				t.Errorf("guide = %q, want %q", got, tc.want)
			}
		})
	}
}

// witness: internal/workflow/engine.go | if e.recipeCorpus != nil && !e.mate { → if e.recipeCorpus != nil {
func TestBootstrapDiscover_BGMateClassic_NoRecipeRouteInAMate(t *testing.T) {
	t.Parallel()
	const intent = "Build a Laravel weather dashboard"
	store, err := knowledge.NewStore(map[string]*knowledge.Document{
		"zerops://recipes/laravel-minimal": {
			URI:        "zerops://recipes/laravel-minimal",
			Title:      "Laravel Minimal",
			Languages:  []string{"php"},
			Frameworks: []string{"laravel"},
			ImportYAML: "services:\n  - hostname: appdev\n    type: php-apache@8.4\n  - hostname: appstage\n    type: php-apache@8.4\n",
		},
	})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	routes := func(eng *Engine) []BootstrapRoute {
		resp, err := eng.BootstrapDiscover("proj-1", intent, nil, runtime.Info{})
		if err != nil {
			t.Fatalf("BootstrapDiscover: %v", err)
		}
		got := make([]BootstrapRoute, 0, len(resp.RouteOptions))
		for _, o := range resp.RouteOptions {
			got = append(got, o.Route)
		}
		return got
	}
	if got := routes(NewEngine(t.TempDir(), EnvContainer, store)); !slices.Contains(got, BootstrapRouteRecipe) {
		t.Fatalf("standalone menu %v lacks the recipe", got)
	}
	mate := NewMateEngine(t.TempDir(), EnvContainer, store)
	if got := routes(mate); slices.Contains(got, BootstrapRouteRecipe) || !slices.Contains(got, BootstrapRouteClassic) {
		t.Fatalf("Mate menu %v must offer classic and no recipe", got)
	}
	if _, err := mate.BootstrapStartWithRoute("proj-1", intent, BootstrapRouteRecipe, "laravel-minimal"); err == nil || !strings.Contains(err.Error(), "route=classic") {
		t.Fatalf("Mate recipe route: err = %v, want a refusal naming route=classic", err)
	}
}

// witness: internal/workflow/bootstrap_guide_assembly.go | step == StepDiscover && b.inMate && → step == StepDiscover &&
// witness: internal/workflow/synthesize.go | "{shared-rows}", topology.SharedRows) → "{shared-rows}", "")
func TestBootstrapStart_BGContainers_OnlyAMatesPlanIsForTwoContainers(t *testing.T) {
	t.Parallel()
	const said = "Every part runs in two or more containers"
	for name, tc := range map[string]struct {
		engine *Engine
		want   bool
	}{
		"in a Mate":      {NewMateEngine(t.TempDir(), EnvContainer, nil), true},
		"outside a Mate": {NewEngine(t.TempDir(), EnvContainer, nil), false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			resp, err := tc.engine.BootstrapStart("proj-1", "a guest book")
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(resp.Current.DetailedGuide, said); got != tc.want {
				t.Errorf("the plan speaks of two containers: %v, want %v", got, tc.want)
			}
			if got := strings.Contains(resp.Current.DetailedGuide, topology.SharedRows); got != tc.want {
				t.Errorf("the plan names what is shared: %v, want %v", got, tc.want)
			}
		})
	}
}

// witness: internal/workflow/bootstrap_guide_assembly.go | if state.Bootstrap.Plan.Repository != "" { → if false {
// witness: internal/workflow/bootstrap_guide_assembly.go | from, stage, branch = "the Draft's branch", → from, stage, branch = "main",
// witness: internal/workflow/bootstrap_guide_assembly.go | trunk := plan.trunkName() → trunk := defaultTrunk
func TestBootstrapGuide_BGPooled_ClosingSaysWhatWasBuiltWhere(t *testing.T) {
	t.Parallel()
	targets := []BootstrapTarget{{Runtime: RuntimeTarget{
		DevHostname: "apppool", ExplicitStage: "appstage", Type: "nodejs@22", BootstrapMode: "standard", IsExisting: true,
	}}}
	for _, tc := range []struct {
		name, draft, trunk string
		want               []string
	}{
		{name: "built from main", want: []string{
			"built from repository \"app\" at the head of its main",
			"What runs where (for you, not the person)",
			"**apppool**: the part's dev pool (nodejs@22 toolchain), built from main",
			"**appstage** (nodejs@22): the part's main's preview, running main.",
			"pools=[\"apppool\"]",
		}},
		{name: "riding on a Draft", draft: "mate/p1/3", want: []string{
			"at the head of the Draft's branch \"mate/p1/3\"",
			"built from the Draft's branch; a lease",
			"**appstage** (nodejs@22): the part's main's preview, imported once the Draft merges.",
			"branch=\"mate/p1/3\"",
		}},
		{name: "built from another trunk", trunk: "trunk", want: []string{"at the head of its trunk", "built from trunk; a lease", "running trunk."}},
		{name: "riding on a Draft of another trunk", draft: "mate/p1/3", trunk: "trunk", want: []string{"while trunk lacks them"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			state := &WorkflowState{Bootstrap: &BootstrapState{Plan: &ServicePlan{Targets: targets, Repository: "app", Draft: tc.draft, Birth: &PooledBirth{Trunk: tc.trunk}}}}
			got := BuildTransitionMessage(state)
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("closing lacks %q:\n%s", want, got)
				}
			}
			for _, forbidden := range []string{"adopted as they are", "nothing deployed", "deployed=false", "first deploy for"} {
				if strings.Contains(got, forbidden) {
					t.Errorf("closing says %q:\n%s", forbidden, got)
				}
			}
		})
	}
}

// BG-CLOSING — see bootstrap_guide_SENTENCES.md.
// witness: internal/workflow/pooled_words.go | placeholder = true → placeholder = false
// witness: internal/workflow/pooled_words.go | nothingToApprove + closedWords(closed) → nothingToApprove
// witness: internal/workflow/pooled_words.go | if born.MainEmpty { → if !born.MainEmpty {
// witness: internal/workflow/pooled_words.go | cmp.Or(p.Birth.Trunk, defaultTrunk) → defaultTrunk
func TestBootstrapGuide_BGClosing_ThePersonIsToldWhereTheirCodeRuns(t *testing.T) {
	t.Parallel()
	const app, api = "https://app.example", "https://api.example"
	urls := []RuntimeURL{{Hostname: "appstage", URL: app}, {Hostname: "apistage", URL: api}}
	stage := func(part string, shows StageShows, cause string) PooledStage {
		return PooledStage{Hostname: part + "stage", Part: part, Shows: shows, Cause: cause}
	}
	runs := stage("app", StageShowsMain, "")
	for _, tc := range []struct {
		name       string
		plan       ServicePlan
		unresolved []string
		want       []string
		never      []string
	}{
		{name: "one part runs main", plan: ServicePlan{Birth: &PooledBirth{Stages: []PooledStage{runs}}},
			want: []string{
				"> Done, it runs at [this address](https://app.example). It is on main now. The code is as it was, so there is nothing to approve.\n>\n> The address stays, and anyone you send it to can open it. When you want something in the code changed, I prepare it as a Draft and you look at it first.",
				"Open https://app.example. Once it shows the app", "end your turn",
			}, never: []string{"GitHub", "does not run yet"}},
		{name: "kept on GitHub", plan: ServicePlan{Birth: &PooledBirth{OnGitHub: true, Stages: []PooledStage{runs}}},
			want: []string{"It is on main in your GitHub repository.", "What you add to main on GitHub builds here by itself."}, never: []string{"It is on main now"}},
		{name: "kept on GitHub on another trunk", plan: ServicePlan{Birth: &PooledBirth{OnGitHub: true, Trunk: "trunk", Stages: []PooledStage{runs}}},
			want: []string{"It is on trunk in your GitHub repository.", "What you add to trunk on GitHub", "\"Draft\" and \"trunk\" kept"}, never: []string{" main"}},
		{name: "none runs on another trunk", plan: ServicePlan{Birth: &PooledBirth{Trunk: "trunk", Stages: []PooledStage{stage("app", "", "it lacks a database.")}}},
			want: []string{"code is on trunk and does not run yet", "The code is on trunk, but"}, never: []string{" main"}},
		{name: "several parts, one with no page", plan: ServicePlan{Birth: &PooledBirth{Stages: []PooledStage{stage("web", StageShowsMain, ""), stage("api", StageShowsMain, ""), stage("worker", StageShowsMain, "")}}},
			want: []string{"Done, it runs: `api` at [this address](https://api.example), `web`, which has no page, and `worker`, which has no page. It is on main now.", "The address stays"}},
		{name: "a part planned closed", plan: ServicePlan{Targets: []BootstrapTarget{{Runtime: RuntimeTarget{DevHostname: "apppool", PublicAccess: "subdomain"}}, {Runtime: RuntimeTarget{DevHostname: "webpool", PublicAccess: "none"}}}, Birth: &PooledBirth{Stages: []PooledStage{runs, stage("web", StageShowsMain, "")}}},
			want: []string{"`web`, which has no page", "nothing to approve. `web` has no public address, so nobody outside the app can open it. If something else should, tell me and I give it one.\n"}},
		{name: "one of two does not run", plan: ServicePlan{Birth: &PooledBirth{Stages: []PooledStage{runs, stage("api", "", "it lacks a database.")}}},
			want: []string{"Done, it runs at [this address](https://app.example)", "`api` (it lacks a database)", "fix it in this turn"}, never: []string{"end your turn"}},
		{name: "none runs", plan: ServicePlan{Birth: &PooledBirth{Stages: []PooledStage{stage("app", "", "it lacks a database.")}}},
			want: []string{"does not run yet: `app` (it lacks a database)", "Give them no address"}, never: []string{"Done, it runs", app}},
		{name: "the placeholder alone", plan: ServicePlan{Birth: &PooledBirth{Stages: []PooledStage{stage("app", StageShowsPlaceholder, "")}}},
			want: []string{"Give them no address and never say it runs", "When they asked for an app, go on in this turn", "write each route's page as an `import()`", "> The place for your app is ready, and there is nothing in it yet.", "Then end your turn."}, never: []string{"Done, it runs", app}},
		{name: "the address did not read", plan: ServicePlan{Birth: &PooledBirth{Stages: []PooledStage{stage("web", StageShowsMain, "")}}}, unresolved: []string{"webstage"},
			want: []string{"Read the address of webstage first", "[this address](<the address of webstage>)"}, never: []string{"no page"}},
		{name: "recorded by an older zcp", want: []string{"No stage is known to run the person's code"}, never: []string{"Done, it runs", app}},
		{name: "riding on a Draft", plan: ServicePlan{Draft: "mate/p1/1", Birth: &PooledBirth{Draft: 1}},
			want: []string{"its handover", "are Draft #1's change, so hand it over in this turn even when you change nothing yourself", "write the part's own build, files, port and start there and keep `cache: true` in its build", "do not end your turn"}, never: []string{"Done, it runs", app}},
		{name: "riding on a Draft of an empty main", plan: ServicePlan{Draft: "mate/p1/1", Birth: &PooledBirth{Draft: 1, MainEmpty: true}},
			want: []string{"its handover", "write what they asked for on that branch first"}, never: []string{"even when you change nothing", app}},
		{name: "riding on a Draft of an empty trunk", plan: ServicePlan{Draft: "mate/p1/1", Birth: &PooledBirth{Draft: 1, MainEmpty: true, Trunk: "trunk"}},
			want: []string{"no code on trunk yet", "The stage of trunk runs", "or trunk shows that page"}, never: []string{" main", "Main "}},
		{name: "the placeholder alone on another trunk", plan: ServicePlan{Birth: &PooledBirth{Trunk: "trunk", Stages: []PooledStage{stage("app", StageShowsPlaceholder, "")}}},
			want: []string{"The code on trunk is only the setup Mate wrote"}, never: []string{" main", "Main "}},
		{name: "a placeholder beside a part that runs on another trunk", plan: ServicePlan{Birth: &PooledBirth{Trunk: "trunk", Stages: []PooledStage{runs, stage("api", StageShowsPlaceholder, "")}}},
			want: []string{"no code of its own on trunk"}, never: []string{" main", "Main "}},
		{name: "a new part on a Draft of a set up main", plan: ServicePlan{Draft: "mate/p1/1", Birth: &PooledBirth{}},
			want: []string{"its handover"}, never: []string{"even when you change nothing", app}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := PooledClosing(&tc.plan, urls, tc.unresolved)
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("closing lacks %q:\n%s", want, got)
				}
			}
			for _, never := range tc.never {
				if strings.Contains(got, never) {
					t.Errorf("closing says %q:\n%s", never, got)
				}
			}
		})
	}
}

// BG-FIRSTDRAFT — see bootstrap_guide_SENTENCES.md.
// witness: internal/workflow/pooled_words.go | trunk := d.TrunkName() → trunk := defaultTrunk
// witness: internal/workflow/pooled_words.go | + then + closedWords(d.Closed) → + then
// witness: internal/workflow/bootstrap_outputs.go | if meta.BornOnDraft != nil { → {
func TestBootstrapGuide_BGFirstDraft_ThePairKeepsTheDraftItWasBornOn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		birth BirthDraft
		want  string
	}{
		{BirthDraft{Number: 1}, "Done, it runs in Draft #1. Your code is on main as it was. The Draft adds the settings it runs with here.\n\nHave a look at it. Once it is on main, it runs from there, at a new address that stays and that you can send on."},
		{BirthDraft{Number: 2, OnGitHub: true}, "Done, it runs in Draft #2. The main branch of your GitHub repository is as it was. The Draft adds the settings it runs with here.\n\nHave a look at it. It goes to GitHub as a pull request. Once it is on main, it runs from there, at a new address that stays and that you can send on."},
		{BirthDraft{Number: 2, OnGitHub: true, Trunk: "trunk"}, "Done, it runs in Draft #2. The trunk branch of your GitHub repository is as it was. The Draft adds the settings it runs with here.\n\nHave a look at it. It goes to GitHub as a pull request. Once it is on trunk, it runs from there, at a new address that stays and that you can send on."},
		{BirthDraft{Number: 1, Pageless: true}, "Done, it runs in Draft #1. Your code is on main as it was. The Draft adds the settings it runs with here.\n\nIt has no page to open. Once it is on main, it runs from there."},
		{BirthDraft{Number: 1, Closed: []string{"api", "mail"}}, "Done, it runs in Draft #1. Your code is on main as it was. The Draft adds the settings it runs with here.\n\nHave a look at it. Once it is on main, it runs from there, at a new address that stays and that you can send on. `api` and `mail` have no public address, so nobody outside the app can open them. If something else should, tell me and I give them one."},
		{BirthDraft{Number: 1, OnGitHub: true, MainEmpty: true}, "Done, it runs in Draft #1. The repository was empty, so there is nothing on main yet.\n\nHave a look at it. It goes to GitHub as a pull request. Once it is on main, it runs from there, at a new address that stays and that you can send on."},
	} {
		if got := tc.birth.FirstWords(); got != tc.want {
			t.Errorf("first words of %+v = %q, want %q", tc.birth, got, tc.want)
		}
	}

	worker := BootstrapTarget{Runtime: RuntimeTarget{DevHostname: "workpool", PublicAccess: "none"}}
	for _, tc := range []struct {
		targets []BootstrapTarget
		want    bool
	}{
		{[]BootstrapTarget{worker}, true},
		{[]BootstrapTarget{worker, {Runtime: RuntimeTarget{DevHostname: "apppool"}}}, false},
		{nil, false},
	} {
		plan := &ServicePlan{Targets: tc.targets, Birth: &PooledBirth{Draft: 3}}
		if got := plan.birthDraft(); got.Pageless != tc.want {
			t.Errorf("%d targets: pageless = %v, want %v", len(tc.targets), got.Pageless, tc.want)
		}
	}

	dir := t.TempDir()
	target := BootstrapTarget{Runtime: RuntimeTarget{DevHostname: "apppool", ExplicitStage: "appstage", IsExisting: true}}
	plan := &ServicePlan{Draft: "mate/p1/3", Birth: &PooledBirth{Draft: 3, Trunk: "trunk"}}
	born := &ServiceMeta{Hostname: "apppool", BootstrappedAt: "2026-12-22", BornOnDraft: plan.birthDraft()}
	for _, meta := range []*ServiceMeta{born, {Hostname: "apppool", BootstrappedAt: "2026-12-22"}} {
		if err := writeTargetMeta(dir, target, meta); err != nil {
			t.Fatal(err)
		}
	}
	if got := PairBornOnDraft(dir, 3); got == nil || got.BornOnDraft.Number != 3 || got.BornOnDraft.Trunk != "trunk" {
		t.Errorf("born on #3 = %+v, want it kept by a later write of the pair", got)
	}
	if got := PairBornOnDraft(dir, 4); got != nil {
		t.Errorf("born on #4 = %+v, want none", got)
	}
}

// witness: internal/workflow/pooled_words.go | GitHubStopped: p.Birth.GitHubStopped, → GitHubStopped: false,
func TestPooledBirth_PBStopped_SavedRepliesSayMergingWaits(t *testing.T) {
	t.Parallel()
	var plan ServicePlan
	if err := json.Unmarshal([]byte(`{"birth":{"onGitHub":true,"githubStopped":true,"trunk":"trunk","stages":[{"hostname":"appstage","part":"app","shows":"main"}]}}`), &plan); err != nil {
		t.Fatal(err)
	}
	check := func(got, where string) {
		t.Helper()
		if !strings.Contains(got, where) || !strings.Contains(got, "GitHub connection has stopped") || !strings.Contains(got, "Merging waits") || strings.Contains(got, "pull request") || strings.Contains(got, "builds here by itself") {
			t.Errorf("wrong stopped reply: %s", got)
		}
	}
	check(PooledClosing(&plan, nil, nil), "it runs")
	check(buildPooledTransitionMessage(&plan), "trunk")
	plan.Birth.Draft = 3
	for _, empty := range []bool{true, false} {
		plan.Birth.MainEmpty = empty
		check(plan.birthDraft().FirstWords(), "Draft #3")
	}
}
