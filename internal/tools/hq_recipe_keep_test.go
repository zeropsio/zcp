// Tests for: tools/hq_recipe_keep.go — a service the setup files list stays
// there until somebody means to take it out.
package tools

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/recipe"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

var everyTier = []string{recipeAgentTier, recipeStageTier, recipeProdTier}

// landFullerRecipe lands this Mate's own recipe with what its project does
// not run: a storage the app reads, a database, and a second part.
func landFullerRecipe(t *testing.T, lab *hqLab) map[string]string {
	t.Helper()
	runtime := func(dev, stage, setup string) bundle.GroupRuntime {
		repo, err := hq.RepoURLAt(lab.rt.HQ.Origin, labOrg, labApp, dev)
		if err != nil {
			t.Fatal(err)
		}
		return bundle.GroupRuntime{
			DevHostname: dev, ServiceType: "nodejs@22", RepoURL: repo, SetupName: "api",
			Stages: []bundle.GroupStage{{Hostname: stage, SetupName: setup}},
		}
	}
	layout, _, err := bundle.BuildGroupRecipe(bundle.GroupRecipeInputs{
		Name: labApp, Title: labApp, MateProjectName: "acme-mate-1", MateProjectID: labMate,
		Runtimes: []bundle.GroupRuntime{runtime("appdev", "appstage", "prod"), runtime("mailerdev", "mailerstage", "prod")},
		ManagedServices: []bundle.ManagedServiceEntry{
			{Hostname: "db", Type: "postgresql:single@18"},
			{Hostname: "orders", Type: "postgresql:single@18"},
			{Hostname: "files", Type: "object-storage"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	built, err := recipe.Build(layout)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, file := range built {
		files[file.Path] = file.Body
	}
	for _, path := range everyTier {
		for _, host := range []string{"files", "orders", "db"} {
			if !bundle.TierListsService(files[path], host) {
				t.Fatalf("%s carries no %s:\n%s", path, host, files[path])
			}
		}
	}
	lab.hq.landRecipeAsSquash(labMate, hq.RecipeProposalTitle, 1, files)
	return files
}

// KS-STAYS: a service the setup files list and this project does not run
// stays in every tier when something else changes there, a storage, a
// database and a part alike, and what the Mate added comes in.
// Breaks: a Mate whose project was made without the storage takes it out of
// Stage and Production by adding a cache.
//
// witness: internal/tools/hq_recipe_keep.go | kept = append(kept, host) → _ = host
func TestGroupRecipe_KSStays_AServiceThisProjectDoesNotRunStaysInEveryTier(t *testing.T) {
	t.Parallel()
	lab := newRecipeLab(t)
	landFullerRecipe(t, lab)
	lab.landReading("cache")

	outcome := lab.proposeRecipe(recipeReconcileClient(cacheService))

	if outcome.Change == 0 {
		t.Fatalf("the cache was not proposed: %+v", outcome)
	}
	branch := lab.hq.recipeFiles(recipeBranch(outcome.Change))
	for path, parts := range map[string][]string{
		recipeAgentTier: {"mailerdev", "mailerstage"}, recipeStageTier: {"mailer"}, recipeProdTier: {"mailer"},
	} {
		body := branch[path]
		for _, host := range append([]string{"files", "orders", "db", "cache"}, parts...) {
			if !bundle.TierListsService(body, host) {
				t.Errorf("%s lost %s:\n%s", path, host, body)
			}
		}
		if mate, intact, _ := bundle.TierStamp(body); !intact || mate != labMate {
			t.Errorf("%s is no longer this Mate's own", path)
		}
	}
	if slices.ContainsFunc(outcome.Required, func(step string) bool { return strings.Contains(step, "removes") }) {
		t.Errorf("a step asks to take out what nobody gave up: %v", outcome.Required)
	}
}

// KS-QUIET: a project that only lacks what the setup files list proposes
// nothing and asks for no removal.
// Breaks: a new Mate made from an older setup proposes to drop a database.
//
// witness: internal/tools/hq_recipe_own.go | t.keepTierServices(file.Path, mainBody, file.Body) → file.Body, error(nil)
func TestGroupRecipe_KSQuiet_AProjectThatOnlyLacksAServiceProposesNothing(t *testing.T) {
	t.Parallel()
	lab := newRecipeLab(t)
	landFullerRecipe(t, lab)

	outcome := lab.proposeRecipe(recipeReconcileClient())

	if outcome.Change != 0 || outcome.Committed || len(outcome.Required) > 0 {
		t.Errorf("a project without the services = %+v, want nothing proposed or asked", outcome)
	}
}

// KS-VALUE: the value a runtime reads a kept service by stays with it.
// Breaks: the storage stays and the app starts without its key.
//
// witness: internal/tools/hq_recipe_keep.go | len(reads) == 0 → len(reads) >= 0
func TestGroupRecipe_KSValue_AKeptServicesValueStaysWithIt(t *testing.T) {
	t.Parallel()
	place := func(url string) string { return url }
	main := "project:\n  name: a\nservices:\n  - hostname: files\n    type: object-storage\n    priority: 10\n  - hostname: app\n    type: nodejs@22\n    buildFromGit: https://hq.example.com/git/o/a/app\n    zeropsSetup: prod\n    vault:\n      S3_KEY: ${files_accessKeyId}\n      S3_URL: http://files:9000\n      OLD: gone\n"
	composed := "project:\n  name: a\nservices:\n  - hostname: app\n    type: nodejs@22\n    buildFromGit: https://hq.example.com/git/o/a/app\n    zeropsSetup: prod\n"

	body, err := recipeTiers{place: place}.keepTierServices(recipeStageTier, main, composed)

	if err != nil || !bundle.TierListsService(body, "files") || bundle.TierVaultValue(body, "app", "S3_KEY") != "${files_accessKeyId}" || !bundle.TierHoldsValue(body, "app", "S3_URL") || bundle.TierHoldsValue(body, "app", "OLD") {
		t.Errorf("kept = %v\n%s", err, body)
	}
}

// KS-MEANT: a service leaves the setup files only by the call that names it,
// as its own change, which says that it goes: the pass keeps it and asks
// nothing, the call takes out that service alone, and calling again leaves
// the change as it is.
// Breaks: the app keeps a database everybody gave up, or loses one with no
// word of it.
//
// witness: internal/tools/hq_recipe_keep.go | tier.removed = edited, gone → tier.removed = edited, []string(nil)
func TestGroupRecipe_KSMeant_AServiceLeavesOnlyByTheCallThatNamesIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ host, stage string }{{"orders", "orders"}, {"mailerstage", "mailer"}} {
		t.Run(tc.host, func(t *testing.T) {
			t.Parallel()
			lab := newRecipeLab(t)
			main := landFullerRecipe(t, lab)
			client := recipeReconcileClient()

			outcome := lab.proposeRecipe(client)
			if outcome.Change != 0 || len(outcome.Required) > 0 {
				t.Fatalf("after the delete = %+v, want nothing proposed or asked", outcome)
			}
			answer, text := lab.proposeService(client, tc.host)
			if answer == nil || answer.Change == 0 || !strings.Contains(answer.Message, "out of the app's setup") {
				t.Fatalf("service=%s = %s", tc.host, text)
			}
			if title := lab.hq.changeIn(hq.RecipeRepo, answer.Change).Title; title != "Remove "+tc.host+" from the app's environments" {
				t.Errorf("title = %q", title)
			}
			branch := lab.hq.recipeFiles(recipeBranch(answer.Change))
			for _, path := range everyTier {
				gone := []string{tc.stage}
				if path == recipeAgentTier {
					gone = []string{tc.host}
					if tc.host != tc.stage {
						gone = append(gone, "mailerdev")
					}
				}
				want := slices.DeleteFunc(bundle.TierHostnames(main[path]), func(h string) bool { return slices.Contains(gone, h) })
				if got := bundle.TierHostnames(branch[path]); !slices.Equal(got, want) {
					t.Errorf("%s = %v, want %v", path, got, want)
				}
			}
			again, text := lab.proposeService(client, tc.host)
			if again == nil || again.Change != answer.Change || !equalFiles(lab.hq.recipeFiles(recipeBranch(answer.Change)), branch) {
				t.Errorf("calling again = %s", text)
			}
			lab.hq.mergeChange(hq.RecipeRepo, answer.Change)
			if after := lab.proposeRecipe(client); after.Change != 0 || len(after.Required) > 0 {
				t.Errorf("after it landed = %+v, want nothing", after)
			}
		})
	}
}

// KS-CLOSEDADD: a person who closed the change that added a service can still
// have it taken out once it is there, and a removal they closed is not asked
// for again.
// Breaks: the delete's answer names a call that does nothing, or a person who
// said the service stays is asked at every pass.
//
// witness: internal/tools/delete.go | resp.Setup = steps.Setup → _ = steps.Setup
func TestGroupRecipe_KSClosedAdd_ADeletedServiceStillLeavesByTheCall(t *testing.T) {
	t.Parallel()
	lab := newRecipeLab(t)
	main := landFullerRecipe(t, lab)
	lab.landReading("cache")
	withCache := recipeReconcileClient(cacheService)
	added := lab.proposeRecipe(withCache)
	if added.Change == 0 {
		t.Fatalf("the cache was not proposed: %+v", added)
	}
	proposed := lab.hq.recipeFiles(recipeBranch(added.Change))
	lab.hq.closeChange(hq.RecipeRepo, added.Change)
	landed := map[string]string{}
	for path := range main {
		landed[path] = proposed[path]
	}
	lab.hq.landRecipeAsSquash("another-mate", "Add cache to the app's environments", 90, landed)
	process := &platform.Process{ID: "p1", Status: "FINISHED", ServiceStacks: []platform.ServiceStackRef{{ID: "svc-cache", Name: "cache"}}}
	client := recipeReconcileClient().WithProcess(process)

	said := getTextContent(t, finishDelete(t.Context(), client, labMate, lab.stateDir,
		deleteSteps{ServiceID: "svc-cache", Hostname: "cache", Process: process, Setup: setupKeepsLine(lab.stateDir, "cache")}, nil, nil))
	if !strings.Contains(strings.ReplaceAll(said, `\"`, `"`), `service="cache"`) {
		t.Errorf("the delete's answer names no call: %s", said)
	}
	lab.landReading()
	if outcome := lab.proposeRecipe(client); outcome.Change != 0 || len(outcome.Required) > 0 {
		t.Errorf("after the delete = %+v, want nothing proposed or asked", outcome)
	}
	answer, text := lab.proposeService(client, "cache")
	if answer == nil || answer.Change == 0 || lab.hq.changeIn(hq.RecipeRepo, answer.Change).Title != "Remove cache from the app's environments" {
		t.Fatalf("service=cache = %s", text)
	}
	lab.hq.closeChange(hq.RecipeRepo, answer.Change)
	if outcome := lab.proposeRecipe(client); outcome.Change != 0 || len(outcome.Required) > 0 {
		t.Errorf("after the person closed the removal = %+v", outcome)
	}
}

// KS-BACK: a removal still open when the project runs a service of that name
// again takes nothing out, and closes by itself, whatever the new one's type.
// Breaks: a person who had the database made again accepts the old change and
// the environments lose it.
//
// witness: internal/tools/hq_recipe_waiting.go | if recipeRemoves(open) { → if recipeRemoves(open) && false {
// witness: internal/tools/hq_recipe.go | line != "" || err != nil { → err != nil {
func TestGroupRecipe_KSBack_ARemovalEndsWhenTheServiceRunsAgain(t *testing.T) {
	t.Parallel()
	for name, kind := range map[string]string{"as it was": "postgresql:single@18", "another type": "postgresql:single@17"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lab := newRecipeLab(t)
			landFullerRecipe(t, lab)
			lab.landReading("orders")
			answer, text := lab.proposeService(recipeReconcileClient(), "orders")
			if answer == nil || answer.Change == 0 {
				t.Fatal(text)
			}
			if outcome := lab.proposeRecipe(recipeReconcileClient()); equalFiles(lab.hq.recipeFiles(recipeBranch(answer.Change)), lab.hq.recipeFiles("main")) {
				t.Fatalf("a removal still meant was withdrawn: %+v", outcome)
			}
			orders := platform.ServiceStack{ID: "svc-orders", Name: "orders", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: kind, ServiceStackTypeCategoryName: "USER"}}

			outcome := lab.proposeRecipe(recipeReconcileClient(orders))

			if !equalFiles(lab.hq.recipeFiles(recipeBranch(answer.Change)), lab.hq.recipeFiles("main")) || !strings.Contains(outcome.Line, "stays in the app's setup") {
				t.Errorf("change #%d still takes orders out: %+v", answer.Change, outcome)
			}
		})
	}
}

// KS-UNREAD: a removal stays open while this Mate's own recipe cannot be read.
// Breaks: an unreadable zerops.yaml withdraws the change a person was asked about.
//
// witness: internal/tools/hq_recipe_waiting.go | if t.uncomposed || slices → if slices
func TestRecipeMoot_KSUnread_ARemovalWaitsForAReadableRecipe(t *testing.T) {
	t.Parallel()
	comp := groupRecipeComposition{state: recipeState{changes: []hq.MateChange{{Number: 1, State: hq.ChangeOpen, Title: "Remove orders from the app's environments"}}}}
	if moot := recipeMootProposal(comp, recipeTiers{}); moot == nil {
		t.Fatal("a removal with nothing left to take out stays open")
	}
	if moot := recipeMootProposal(comp, recipeTiers{uncomposed: true}); moot != nil {
		t.Errorf("withdrew #%d of a recipe nobody could read", moot.Number)
	}
}

// KS-PART: the call for a service takes out every service of its part, read from
// main's own tiers, and no other part's: a dev service or a dev pool goes alone
// only where the AI Agent tier lists a stage of the same part. The change names
// each service and the tier it leaves.
// Breaks: a person gives a part up and every new environment still builds it, a
// dev service deleted alone takes the running part with it, or another part,
// whose name begins the same, goes with it.
//
// witness: internal/tools/hq_recipe_main_parts.go | return p, p.stage → return p, true
// witness: internal/tools/hq_recipe_main_parts.go | if written[host] == 1 { → if written[host] > 0 {
// witness: internal/tools/hq_recipe_main_parts.go | len(beside) == 1 && !ownPart(beside[0]) → len(beside) == 1 && (true || !ownPart(beside[0]))
// witness: internal/tools/hq_recipe_parts.go | message += "\n\n" + gone + "." → _ = gone
func TestRecipeRemoval_KSPart_TheCallTakesTheWholePart(t *testing.T) {
	t.Parallel()
	tier := func(entries string) string {
		body := "services:\n"
		for entry := range strings.FieldsSeq(entries) {
			host, built, builds := strings.Cut(entry, "=")
			if !builds {
				body += "  - hostname: " + host + "\n    type: swarm@1\n"
				continue
			}
			repo, setup, _ := strings.Cut(built, ":")
			body += "  - hostname: " + host + "\n    type: nodejs@22\n    buildFromGit: https://hq.example.com/git/o/a/" + repo + "\n    zeropsSetup: " + setup + "\n"
		}
		return body
	}
	const pair = "webdev=web:dev webstage=web:prod"
	for _, tc := range []struct {
		name, agent, stage, production string
		want                           map[string]string
	}{
		{"a dev service without a stage, one setup", "webdev=web:prod", "web=web:prod", "web=web:prod", map[string]string{
			"webdev": "webdev | web | web", "web": "webdev | web | web",
		}},
		{"a dev service without a stage, a setup of its own", "webdev=web:dev", "web=web:prod", "web=web:prod", map[string]string{"webdev": "webdev | web | web"}},
		{"a pair", pair, "web=web:prod", "web=web:prod", map[string]string{
			"webdev": "webdev |  | ", "webstage": "webdev webstage | web | web", "web": "webdev webstage | web | web",
		}},
		{"a stage alone", "webstage=web:prod", "web=web:prod", "web=web:prod", map[string]string{"webstage": "webstage | web | web"}},
		{"a part people left out of Production", pair, "web=web:prod", "", map[string]string{"webstage": "webdev webstage | web | "}},
		{"one setup, names that begin the same", "webdev=web:prod webapidev=web:prod webapistage=web:prod", "webapi=web:prod web=web:prod", "webapi=web:prod web=web:prod", map[string]string{
			"webdev": "webdev | web | web", "webapistage": "webapidev webapistage | webapi | webapi", "webapidev": "webapidev |  | ",
		}},
		{"two repositories, names that begin the same", "webdev=web:dev webapidev=webapi:dev webapistage=webapi:prod", "web=web:prod webapi=webapi:prod", "web=web:prod webapi=webapi:prod", map[string]string{
			"webdev": "webdev | web | web", "webapistage": "webapidev webapistage | webapi | webapi", "webapi": "webapidev webapistage | webapi | webapi",
		}},
		{"beside another part's stage alone", "webdev=web:dev webapistage=web:api", "web=web:prod webapi=web:api", "web=web:prod webapi=web:api", map[string]string{
			"webdev": "webdev | web | web", "webapistage": "webapistage | webapi | webapi",
		}},
		{"a dev service two parts are written in", "appdev=app:dev webstage=app:web workerstage=app:worker", "web=app:web worker=app:worker", "web=app:web worker=app:worker", map[string]string{
			"appdev": "appdev |  | ", "webstage": "webstage | web | web",
		}},
		{"a dev pool and its stage", "webpool webstage=web:prod apipool apistage=web:api", "web=web:prod api=web:api", "web=web:prod api=web:api", map[string]string{
			"webpool": "webpool |  | ", "webstage": "webpool webstage | web | web",
		}},
		{"a dev pool without a stage", "webpool apipool apistage=web:api", "web=web:prod api=web:api", "web=web:prod api=web:api", map[string]string{"webpool": "webpool | web | web"}},
		{"a tier that runs it under another name", pair, "front=web:prod", "web=web:prod", map[string]string{"webstage": "webdev webstage | front | web"}},
		{"a tier that lacks it, beside another part of its setup", "webstage=web:prod workerstage=web:prod", "worker=web:prod", "web=web:prod worker=web:prod", map[string]string{
			"webstage": "webstage |  | web", "workerstage": "workerstage | worker | worker",
		}},
		{"a dev service whose part has a name of its own", "appdev=web:dev", "web=web:prod", "web=web:prod", map[string]string{"appdev": "appdev | web | web"}},
		{"a part the AI Agent tier does not list", "apistage=web:api", "web=web:prod api=web:api", "web=web:prod api=web:api", map[string]string{"web": " | web | web"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bodies := map[string]string{recipeAgentTier: tier(tc.agent), recipeStageTier: tier(tc.stage), recipeProdTier: tier(tc.production)}
			tiers := recipeTiers{place: func(url string) string { return url }, main: bodies}
			for _, path := range everyTier {
				tiers.composed = append(tiers.composed, recipe.File{Path: path, Body: "services: []\n"})
			}
			for host, want := range tc.want {
				removal := tiers.removal(groupRecipeComposition{}, host)
				gone := map[string]string{}
				message := recipeProposalMessage(removal, "shop", host)
				for _, tier := range removal {
					slices.Sort(tier.removed)
					gone[tier.path] = strings.Join(tier.removed, " ")
					if said := tierTitle(tier.path) + " without "; !strings.Contains(message, said) {
						t.Errorf("service=%s: the change does not say %q: %s", host, said, message)
					}
				}
				if got := gone[recipeAgentTier] + " | " + gone[recipeStageTier] + " | " + gone[recipeProdTier]; got != want {
					t.Errorf("service=%s takes out %q, want %q", host, got, want)
				}
			}
		})
	}
}

// KS-TWIN: the pass keeps a part this Mate does not run also where it runs
// another one built from the same repository for the same setup, and the dev
// service of a part whose stage the tier does not list.
// Breaks: a Mate that runs only the web takes the worker out of every new
// environment, and nobody asked for it.
//
// witness: internal/tools/hq_recipe_main_parts.go | if t.devHalf(held.Hostname) || bundle.TierListsService(t.main[path], held.Hostname) { → if t.devHalf(held.Hostname) {
func TestRecipeKeep_KSTwin_AnotherPartOfItsSetupStays(t *testing.T) {
	t.Parallel()
	entry := func(host, setup string) string {
		return "  - hostname: " + host + "\n    type: nodejs@22\n    buildFromGit: https://hq.example.com/git/o/a/app\n    zeropsSetup: " + setup + "\n"
	}
	agent, stage := "services:\n"+entry("webstage", "prod"), "services:\n"+entry("web", "prod")
	tiers := recipeTiers{
		place: func(url string) string { return url },
		main: map[string]string{
			recipeAgentTier: agent + entry("workerstage", "prod") + entry("mailerdev", "dev"),
			recipeStageTier: stage + entry("worker", "prod") + entry("mailer", "mail"),
		},
	}
	for path, composed := range map[string]string{recipeAgentTier: agent, recipeStageTier: stage} {
		if got, want := tiers.keptTierHosts(path, tiers.main[path], composed), bundle.TierHostnames(tiers.main[path])[1:]; !slices.Equal(got, want) {
			t.Errorf("%s keeps %v, want %v", path, got, want)
		}
	}
}

// KS-RUNS: the call takes out no service the project runs, by its own name or
// by the one Stage and Production give it.
// Breaks: the call opens a change that the next pass closes, or a person
// accepts it and the environments lose what the Mate runs.
//
// witness: internal/tools/hq_recipe_keep.go | return t.composes(h) || recipeHostRuns(comp.inputs, h) → return t.composes(h)
func TestRecipeRemoval_KSRuns_WhatTheProjectRunsStays(t *testing.T) {
	t.Parallel()
	entry := "services:\n  - hostname: %s\n    type: nodejs@22\n    buildFromGit: https://hq.example.com/git/o/a/mailer\n    zeropsSetup: prod\n"
	tiers := recipeTiers{
		place:    func(url string) string { return url },
		composed: []recipe.File{{Path: recipeAgentTier, Body: "services: []\n"}, {Path: recipeStageTier, Body: "services: []\n"}},
		main:     map[string]string{recipeAgentTier: fmt.Sprintf(entry, "mailerstage"), recipeStageTier: fmt.Sprintf(entry, "mailer")},
	}
	for _, host := range []string{"mailerstage", "mailer"} {
		if got := tiers.removal(groupRecipeComposition{inputs: bundle.GroupRecipeInputs{ProjectHostnames: []string{"mailerstage"}}}, host); recipeRemovals(got) != "" {
			t.Errorf("service=%s while mailerstage runs = %+v, want nothing taken out", host, got)
		}
		if got := tiers.removal(groupRecipeComposition{}, host); recipeRemovals(got) == "" {
			t.Errorf("service=%s once it is gone = nothing", host)
		}
	}
}

// KS-MATEONLY: a utility the person said serves only this Mate leaves Stage
// by the same call, and stays on the AI Agent tier.
// Breaks: the person's answer never reaches the environments.
//
// witness: internal/tools/hq_recipe_keep.go | return comp.inputs.MateOnly[h] → return false
func TestPlanRecipeRemoval_KSMateOnly_LeavesTheAgentTier(t *testing.T) {
	t.Parallel()
	place := func(url string) string { return url }
	entry := "services:\n  - hostname: tool\n    type: nodejs@22\n"
	t.Run("chosen", func(t *testing.T) {
		t.Parallel()
		for _, only := range []bool{true, false} {
			comp := groupRecipeComposition{inputs: bundle.GroupRecipeInputs{MateOnly: map[string]bool{"tool": only}}}
			tiers := recipeTiers{
				place:    place,
				composed: []recipe.File{{Path: recipeAgentTier, Body: entry}, {Path: recipeStageTier, Body: "services: []\n"}},
				main:     map[string]string{recipeAgentTier: entry, recipeStageTier: entry + "  - hostname: app\n    type: nodejs@22\n"},
			}.removal(comp, "tool")
			if want := map[bool]int{true: 1, false: 0}[only]; len(tiers) != want || only && (tiers[0].path != recipeStageTier || len(tiers[0].removed) != 1) {
				t.Errorf("mateOnly %v = %+v", only, tiers)
			}
		}
	})
	t.Run("its volume", func(t *testing.T) {
		t.Parallel()
		volume, other := "  - hostname: toolhome\n    type: shared-storage\n", "  - hostname: other\n    type: nodejs@22\n"
		for _, tc := range []struct {
			name, others string
			want         []string
		}{{"alone", "", []string{"tool", "toolhome"}}, {"beside another of this Mate's", other, []string{"tool"}}} {
			comp := groupRecipeComposition{inputs: bundle.GroupRecipeInputs{
				MateOnly: map[string]bool{"tool": true}, ManagedServices: []bundle.ManagedServiceEntry{{Hostname: "toolhome", Type: "shared-storage"}},
			}}
			tiers := recipeTiers{
				place:    place,
				composed: []recipe.File{{Path: recipeAgentTier, Body: entry + tc.others + volume}, {Path: recipeStageTier, Body: "services: []\n"}},
				main:     map[string]string{recipeStageTier: entry + tc.others + volume + "  - hostname: app\n    type: nodejs@22\n"},
			}.removal(comp, "tool")
			if len(tiers) != 1 || !slices.Equal(tiers[0].removed, tc.want) {
				t.Errorf("%s = %+v, want %v gone", tc.name, tiers, tc.want)
			}
		}
	})
}

// KS-PREVIEW: a deleted part whose stage built Mate's preview variant leaves
// Stage and Production too, where it built the setup the variant extends.
// Breaks: every new environment still builds the part everybody gave up.
//
// witness: internal/tools/hq_recipe_main_parts.go | (p.repo == held.RepoURL || p.repo == "") && p.name == held.Hostname → p.repo == "" && p.name == held.Hostname
func TestRecipeRemoval_KSPreview_ADeletedPartLeavesEveryTier(t *testing.T) {
	t.Parallel()
	entry := func(host, repo, setup string) string {
		return "  - hostname: " + host + "\n    type: nodejs@22\n    buildFromGit: https://hq.example.com/git/o/a/" + repo + "\n    zeropsSetup: " + setup + "\n"
	}
	tiersWith := func(composedStage string) []recipeServiceTier {
		return recipeTiers{
			place:    func(url string) string { return url },
			composed: []recipe.File{{Path: recipeAgentTier, Body: "services:\n" + entry("appstage", "app", "prod")}, {Path: recipeStageTier, Body: "services:\n" + entry("app", "app", "prod") + composedStage}},
			main: map[string]string{
				recipeAgentTier: "services:\n" + entry("appstage", "app", "prod") + entry("mailerstage", "mailer", "preview"),
				recipeStageTier: "services:\n" + entry("app", "app", "prod") + entry("mailer", "mailer", "prod"),
			},
		}.removal(groupRecipeComposition{}, "mailerstage")
	}
	if tiers := tiersWith(""); len(tiers) != 2 || !slices.Equal(tiers[0].removed, []string{"mailerstage"}) || !slices.Equal(tiers[1].removed, []string{"mailer"}) {
		t.Errorf("removal = %+v, want the part gone from both", tiers)
	}
	if tiers := tiersWith(entry("mailer", "mailer", "prod")); recipeRemovals(tiers) != "" {
		t.Errorf("removal = %+v, want a mailer this Mate runs left", tiers)
	}
}

// KS-ANSWER: a delete in a Mate says that the app's setup keeps the service
// and names the call that takes it out of there: for a pair's only stage,
// which stays the app's part while its dev service does, after that one is
// deleted too; outside a Mate, and while the service still stands, nothing.
// Breaks: a person who deleted a database finds it in every new environment,
// and nobody said so.
//
// witness: internal/tools/delete.go | if rtInfo.MateEnabled && production == "" { → if false {
func TestDeleteTool_KSAnswer_SaysTheSetupKeepsTheServiceAndNamesTheCall(t *testing.T) {
	t.Parallel()
	pair := &workflow.ServiceMeta{
		Hostname: "mailerdev", Mode: topology.PlanModeStandard, BootstrapSession: "s1", BootstrappedAt: "2026-10-14T12:00:00Z",
		Stages: []topology.StageRef{{Hostname: "mailerstage", SetupName: "prod"}},
	}
	for _, tc := range []struct {
		name, host, process string
		mate                bool
		want, not           []string
	}{
		{name: "a database", host: "orders", process: "FINISHED", mate: true, want: []string{"orders", "stays there", `service="orders"`}},
		{name: "a pair's only stage", host: "mailerstage", process: "FINISHED", mate: true, want: []string{"delete mailerdev too", `service="mailerstage"`}},
		{name: "a pair's dev service", host: "mailerdev", process: "FINISHED", mate: true, want: []string{`service="mailerdev"`, `service="mailerstage"`}},
		{name: "outside a Mate", host: "orders", process: "FINISHED", not: []string{"group-recipe"}},
		{name: "a delete that failed", host: "orders", process: "FAILED", mate: true, not: []string{"group-recipe"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			if err := workflow.WriteServiceMeta(stateDir, pair); err != nil {
				t.Fatal(err)
			}
			service := platform.ServiceStack{ID: "svc-1", Name: tc.host}
			mock := platform.NewMock().WithDeleteRemovesService(true).WithServices([]platform.ServiceStack{service}).WithService(&service).
				WithProcess(&platform.Process{ID: "proc-delete-svc-1", ActionName: "delete", Status: tc.process})
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterDelete(srv, mock, "proj-1", stateDir, nil, runtime.Info{MateEnabled: tc.mate}, nil)

			text := strings.ReplaceAll(getTextContent(t, callTool(t, srv, "zerops_delete", map[string]any{"serviceHostname": tc.host, "consent": tc.host})), `\"`, `"`)

			for _, want := range tc.want {
				if !strings.Contains(text, want) {
					t.Errorf("the answer lacks %q: %s", want, text)
				}
			}
			for _, not := range tc.not {
				if strings.Contains(text, not) {
					t.Errorf("the answer says %q: %s", not, text)
				}
			}
		})
	}
}
