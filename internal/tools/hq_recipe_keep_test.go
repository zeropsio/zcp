// Tests for: tools/hq_recipe_keep.go — a service the setup files list stays
// there until somebody means to take it out.
package tools

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/recipe"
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
// witness: internal/tools/hq_recipe_own.go | t.keepTierServices(mainBody, file.Body) → file.Body, error(nil)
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

	body, err := recipeTiers{place: place}.keepTierServices(main, composed)

	if err != nil || !bundle.TierListsService(body, "files") || bundle.TierVaultValue(body, "app", "S3_KEY") != "${files_accessKeyId}" || !bundle.TierHoldsValue(body, "app", "S3_URL") || bundle.TierHoldsValue(body, "app", "OLD") {
		t.Errorf("kept = %v\n%s", err, body)
	}
}

// KS-MEANT: a service zerops_delete deleted here leaves the setup files by
// its own change, which says that it goes: the pass keeps it and names the
// call, the call takes out that service alone, and calling again leaves the
// change as it is.
// Breaks: the app keeps a database everybody gave up, or loses one with no
// word of it.
//
// witness: internal/tools/hq_recipe_keep.go | tier.removed = edited, []string{host} → tier.removed = edited, []string(nil)
func TestGroupRecipe_KSMeant_AServiceDeletedThroughZcpLeavesByItsOwnChange(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ host, stage string }{{"orders", "orders"}, {"mailerstage", "mailer"}} {
		t.Run(tc.host, func(t *testing.T) {
			t.Parallel()
			lab := newRecipeLab(t)
			main := landFullerRecipe(t, lab)
			if err := markRecipeDeleted(lab.stateDir, tc.host); err != nil {
				t.Fatal(err)
			}
			client := recipeReconcileClient()

			outcome := lab.proposeRecipe(client)
			if outcome.Change != 0 || !strings.Contains(strings.Join(outcome.Required, "\n"), `action="group-recipe" service="`+tc.host+`"`) {
				t.Fatalf("after the delete = %+v, want the step that names the call and no change", outcome)
			}
			answer, text := lab.proposeService(client, tc.host)
			if answer == nil || answer.Change == 0 || !strings.Contains(answer.Message, "goes from the app's setup") {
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
			if marks, err := readRecipeDeleted(lab.stateDir); err != nil || len(marks) != 0 {
				t.Errorf("the mark stays: %v %v", marks, err)
			}
		})
	}
}

// KS-DECLINED: a removal the person closed is not asked for again.
// Breaks: a person who said the database stays is asked at every pass.
//
// witness: internal/tools/hq_recipe_parts.go | meant = slices.DeleteFunc( → _ = slices.DeleteFunc(
func TestGroupRecipe_KSDeclined_ARemovalAPersonClosedIsNotAskedAgain(t *testing.T) {
	t.Parallel()
	lab := newRecipeLab(t)
	landFullerRecipe(t, lab)
	lab.landReading("cache")
	if err := markRecipeDeleted(lab.stateDir, "orders"); err != nil {
		t.Fatal(err)
	}
	client := recipeReconcileClient()
	answer, text := lab.proposeService(client, "orders")
	if answer == nil || answer.Change == 0 {
		t.Fatal(text)
	}
	lab.hq.closeChange(hq.RecipeRepo, answer.Change)

	if outcome := lab.proposeRecipe(client); outcome.Change != 0 || len(outcome.Required) > 0 {
		t.Errorf("after the person closed it = %+v", outcome)
	}
	withCache := recipeReconcileClient(cacheService)
	other := lab.proposeRecipe(withCache)
	if other.Change == 0 {
		t.Fatalf("the cache was not proposed: %+v", other)
	}
	lab.hq.mergeChange(hq.RecipeRepo, other.Change)
	if outcome := lab.proposeRecipe(withCache); outcome.Change != 0 || len(outcome.Required) > 0 {
		t.Errorf("once another recipe change merged = %+v", outcome)
	}
}

// KS-BACK: a removal still open when the project runs the service again takes
// nothing out, and closes by itself.
// Breaks: a person who had the database made again accepts the old change and
// the environments lose it.
//
// witness: internal/tools/hq_recipe_waiting.go | if recipeRemoves(open) { → if recipeRemoves(open) && false {
func TestGroupRecipe_KSBack_ARemovalEndsWhenTheServiceRunsAgain(t *testing.T) {
	t.Parallel()
	lab := newRecipeLab(t)
	landFullerRecipe(t, lab)
	lab.landReading("orders")
	if err := markRecipeDeleted(lab.stateDir, "orders"); err != nil {
		t.Fatal(err)
	}
	answer, text := lab.proposeService(recipeReconcileClient(), "orders")
	if answer == nil || answer.Change == 0 {
		t.Fatal(text)
	}
	if outcome := lab.proposeRecipe(recipeReconcileClient()); equalFiles(lab.hq.recipeFiles(recipeBranch(answer.Change)), lab.hq.recipeFiles("main")) {
		t.Fatalf("a removal still meant was withdrawn: %+v", outcome)
	}
	orders := platform.ServiceStack{ID: "svc-orders", Name: "orders", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "postgresql:single@18", ServiceStackTypeCategoryName: "USER"}}

	outcome := lab.proposeRecipe(recipeReconcileClient(orders))

	if !equalFiles(lab.hq.recipeFiles(recipeBranch(answer.Change)), lab.hq.recipeFiles("main")) || !strings.Contains(outcome.Line, "stays in the app's setup") {
		t.Errorf("change #%d still takes orders out: %+v", answer.Change, outcome)
	}
}

// KS-MATEONLY: a utility the person said serves only this Mate leaves Stage
// by the same call, and stays on the AI Agent tier.
// Breaks: the person's answer never reaches the environments.
//
// witness: internal/tools/hq_recipe_keep.go | runs && !comp.inputs.MateOnly[host] → runs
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
// witness: internal/tools/hq_recipe_parts.go | onMain = t.deletedStageIn(composedBody, body, part) → onMain = ""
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
	if tiers := tiersWith(entry("mailer", "mailer", "prod")); len(tiers[1].removed) > 0 {
		t.Errorf("removal = %+v, want a mailer this Mate runs left", tiers)
	}
}

// KS-MARK: a finished zerops_delete is kept as meaning the app lets the
// service go.
// Breaks: a deleted database stays in the setup files and no step says so.
//
// witness: internal/tools/delete.go | markRecipeDeleted(stateDir, steps.Hostname) → error(nil)
func TestFinishDelete_KSMark_KeepsThatTheServiceWasMeantToGo(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(stateDir, hqStateDir), 0o700); err != nil {
		t.Fatal(err)
	}
	process := &platform.Process{ID: "p1", Status: "FINISHED", ServiceStacks: []platform.ServiceStackRef{{ID: "svc-orders", Name: "orders"}}}
	client := recipeReconcileClient().WithProcess(process)

	finishDelete(t.Context(), client, labMate, stateDir, deleteSteps{ServiceID: "svc-orders", Hostname: "orders", Process: process}, nil, nil)

	if marks, err := readRecipeDeleted(stateDir); err != nil || !slices.Equal(marks, []string{"orders"}) {
		t.Errorf("marks = %v %v, want orders", marks, err)
	}
}
