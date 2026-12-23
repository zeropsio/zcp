// Tests for: tools/draft_values.go, tools/draft_secret.go: the managed service
// a Draft's code reads travels with the Draft, and no secret of Stage or
// Production is asked for before the merge (recipe_parts_SENTENCES.md).
package tools

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/recipe"
)

// labCache is a cache the Mate added to its project, in no tier on main.
func labCache() platform.ServiceStack {
	return platform.ServiceStack{ID: "svc-cache", Name: "cache", Status: platform.ReadServiceStatus("ACTIVE"),
		ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "valkey:single@7", ServiceStackTypeCategoryName: "USER"}}
}

// draftServiceLab is the lab whose tiers are on main and whose open Draft on
// "words" reads a cache main neither lists nor reads.
func draftServiceLab(t *testing.T) (*hqLab, platform.Client, int) {
	t.Helper()
	lab, _ := newPartsLab(t)
	lab.pushBranch("words", map[string]string{"zerops.yaml": labZeropsYAMLReading("cache_hostname")})
	opened, text, isError := lab.openChangeFrom("words", "Keep the words")
	if isError {
		t.Fatal(text)
	}
	return lab, recipeReconcileClient(labCache()), opened.PullRequest
}

// witness: internal/tools/draft_values.go | 	for _, host := range t.services { → 	for _, host := range t.services[:0] {
// witness: internal/tools/draft_values.go | 	for _, host := range t.brought { → 	for _, host := range t.brought[:0] {
func TestDraftValues_DVService_AManagedServiceTravelsWithTheDraftThatReadsIt(t *testing.T) {
	t.Parallel()
	lab, client, number := draftServiceLab(t)
	main := lab.hq.recipeFiles("main")

	answer := lab.handOverWith(client)

	if got := lab.hq.recipeFiles("main"); !maps.Equal(got, main) {
		t.Error("the hand-over wrote main of the recipe repository")
	}
	for _, path := range hq.RecipeTierPaths {
		if body := lab.hq.recipeFiles("words")[path]; !bundle.TierListsService(body, "cache") || strings.Count(body, "hostname: db\n") != 1 {
			t.Errorf("%s of the Draft, want the cache beside what main lists:\n%s", path, body)
		}
	}
	if got := lab.hq.changeIn("appdev", number).Body; !strings.Contains(got, "Brings the service `cache` to the app's environments when it merges.") {
		t.Errorf("description = %q (said %q), want the cache named", got, answer.Message)
	}
	head := lab.hq.git(t.Context(), lab.hq.repoDir(labApp, hq.RecipeRepo), "rev-parse", "refs/heads/words")
	lab.handOverWith(client)
	if got := lab.hq.git(t.Context(), lab.hq.repoDir(labApp, hq.RecipeRepo), "rev-parse", "refs/heads/words"); got != head {
		t.Error("a hand-over that brings the same wrote the branch again")
	}

	// Another Draft brought the same cache first: it is main's, not this one's.
	brought := lab.hq.recipeFiles("words")
	lab.pushBranch("words", map[string]string{"zerops.yaml": labZeropsYAMLReading("OTHER")})
	lab.handOverWith(client)
	if got := lab.hq.recipeFiles("words"); !maps.Equal(got, main) {
		t.Error("the Draft reads the cache no more, and its branch in the recipe repository differs from main")
	}
	if got := lab.hq.changeIn("appdev", number).Body; strings.Contains(got, "Brings ") {
		t.Errorf("description = %q, want no service named", got)
	}
	tiers := map[string]string{}
	for _, path := range hq.RecipeTierPaths {
		tiers[path] = brought[path]
	}
	lab.hq.landOnMain(hq.RecipeRepo, tiers)
	lab.pushBranch("words", map[string]string{"zerops.yaml": labZeropsYAMLReading("cache_port") + "# again\n"})
	lab.handOverWith(client)
	if got := lab.hq.changeIn("appdev", number).Body; strings.Contains(got, "Brings ") {
		t.Errorf("description = %q, want nothing brought: main lists the cache", got)
	}
}

// witness: internal/tools/hq_recipe_managed.go | if branch == "" || names.mainReadsService(host, mains...) { → if true {
// witness: internal/tools/hq_recipe_managed.go | if !names.mainReadsService(m.Hostname, mains...) { → if false {
func TestGroupRecipeService_DVOneWay_AServiceADraftReadsIsNoChangeOfItsOwn(t *testing.T) {
	t.Parallel()
	lab, client, _ := draftServiceLab(t)

	if outcome := lab.proposeRecipe(client); outcome.Change != 0 || strings.Contains(outcome.Line, "cache") {
		t.Errorf("a pass speaks of a service that travels with a Draft: %+v", outcome)
	}
	if answer, text := lab.proposeService(client, "cache"); answer != nil || !strings.Contains(text, "this Mate's Draft #") || !strings.Contains(text, "travels with it") {
		t.Errorf("service=cache = %+v %s, want it refused naming the Draft", answer, text)
	}
}

// witness: internal/tools/hq_recipe_managed.go | unread = append(unread, m.Hostname) → _ = unread
func TestGroupRecipeService_DVAlone_AServiceNoCodeReadsIsProposedOnlyWhenAsked(t *testing.T) {
	t.Parallel()
	lab, _ := newPartsLab(t)
	client := recipeReconcileClient(labCache())

	if outcome := lab.proposeRecipe(client); outcome.Change != 0 || !strings.Contains(outcome.Line, "no code reads cache yet") {
		t.Errorf("outcome = %+v, want the line that says when it travels", outcome)
	}
	if answer, text := lab.proposeService(client, "cache"); answer == nil || answer.Change == 0 {
		t.Errorf("a service asked for by itself was not proposed: %s", text)
	}
}

// witness: internal/tools/draft_secret.go | if err != nil || !names.onlyDraft(key) { → if true {
func TestAppPropose_DVSecret_ADraftsSecretIsAskedForAfterTheMerge(t *testing.T) {
	t.Parallel()
	lab, _ := draftValuesLab(t)
	lab.pushBranch("words", map[string]string{"index.js": "send(process.env.SMTP_PASSWORD)\n"})
	opened, text, isError := lab.openChangeFrom("words", "Send the words")
	if isError {
		t.Fatal(text)
	}
	app := observedApp{doer: lab.hq.client(), rt: lab.rt}
	lab.snapshotMate(t.Context())

	err := app.ofDraft(t.Context(), "app", "SMTP_PASSWORD")

	if err == nil || !strings.Contains(err.Error(), "this Mate's Draft #") {
		t.Errorf("a secret only a Draft names = %v, want it refused naming the Draft", err)
	}
	if err := app.ofDraft(t.Context(), "app", "NOBODY_READS"); err != nil {
		t.Errorf("a key no code names = %v, want the card", err)
	}
	lab.hq.mergeChange("appdev", opened.PullRequest)
	lab.snapshotMate(t.Context())
	if err := app.ofDraft(t.Context(), "app", "SMTP_PASSWORD"); err != nil {
		t.Errorf("once merged = %v, want the card", err)
	}
}

// witness: internal/tools/hq_recipe_required.go | return !bundle.TierListsService(body, u.Host) || names.onlyDraft(u.Key) → return false
// witness: internal/tools/hq_recipe_required.go | return !bundle.TierHoldsValue(body, "", u.Key) → return false
func TestGroupRecipe_DVToSet_APersonIsAskedForMainsValuesAlone(t *testing.T) {
	t.Parallel()
	lab, client := draftValuesLab(t)
	stage := recipe.Tier{Index: 3, Title: "Stage", ToSet: []recipe.Unset{
		{Key: "MAINS"}, {Key: "DRAFTS"}, {Host: "app", Key: "SMTP_PASSWORD"}, {Host: "app", Key: "STRIPE_KEY"}, {Host: "cache", Key: "CACHE_TOKEN"},
	}}
	body := lab.hq.recipeFiles("main")[stage.ImportPath()]
	lab.hq.landOnMain(hq.RecipeRepo, map[string]string{stage.ImportPath(): strings.Replace(body, "services:\n", "  vault:\n    MAINS: \"\"\nservices:\n", 1)})
	lab.pushBranch("words", map[string]string{"index.js": "send(process.env.SMTP_PASSWORD, process.env.DRAFTS)\n"})
	if _, text, isError := lab.openChangeFrom("words", "Send the words"); isError {
		t.Fatal(text)
	}
	lab.snapshotMate(t.Context())
	comp, outcome, ok := composeGroupRecipe(t.Context(), client, lab.hq.client(), lab.rt, lab.stateDir, lab.schemas)
	if !ok {
		t.Fatalf("the recipe does not compose: %+v", outcome)
	}
	defer comp.close()

	got, err := recipeToSetOnMain(t.Context(), comp, recipe.Layout{Tiers: []recipe.Tier{stage}})

	if err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(stage.ToSet))
	for _, u := range got.Tiers[0].ToSet {
		keys = append(keys, u.Key)
	}
	if want := []string{"MAINS", "STRIPE_KEY"}; !slices.Equal(keys, want) {
		t.Errorf("asked for %q, want %q: a Draft's come with its merge", keys, want)
	}
}
