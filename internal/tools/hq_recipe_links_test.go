// Tests for: tools/hq_recipe_links.go — a link between the app's parts, set
// as a stage's own variable after the tiers landed, reaching every tier on
// main wired for it (recipe_parts_SENTENCES.md).
package tools

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/recipe"
	"github.com/zeropsio/zcp/internal/topology"
)

// The app's link to the api, set on its stage after the tiers landed,
// reaches each tier as that tier names the api: apistage on the AI Agent
// tier, api on Stage and Small Production. A value main's entry has stays
// (Stage's address a person wrote), and neither a value naming the runtime
// itself, a managed service nor a dev pool's own variable is a link.
// witness: internal/tools/hq_recipe_links.go | tier.wire(file.Body, bundle.TierLinkValues(body, file.Body)) → tier.wire(file.Body, bundle.TierCallerValues(body, file.Body, nil))
// witness: internal/ops/bundle/group_parts.go | return slices.DeleteFunc(slices.Clone(parts), func(part string) bool { return part == caller }) → return parts
func TestRecipeTiersLinks_NPLinks_AStagesLinkReachesEveryTierWiredForIt(t *testing.T) {
	t.Parallel()
	paths := hq.RecipeTierPaths
	app := func(host, api string) string {
		return callerApp(host, "      API_URL: http://"+api+":8080\n      DB_HOST: db\n      GREETING: hello\n      SELF_URL: http://"+host+":3000\n")
	}
	pool := poolEntry("apppool") + "    vault:\n      API_URL: http://apistage:8080\n"
	tiers := recipeTiers{
		place: topology.CanonicalRepoURL,
		composed: []recipe.File{
			{Path: paths[hq.RecipeTierMate], Body: tierBody("shop-mate", dbEntry, pool, app("appstage", "apistage"), poolEntry("apipool"), tierEntry("apistage", "nodejs@22", shopRepo, "api"))},
			{Path: paths[hq.RecipeTierStage], Body: tierBody("shop-stage", dbEntry, app("app", "api"), tierEntry("api", "nodejs@22", shopRepo, "api"))},
			{Path: paths[hq.RecipeTierProduction], Body: tierBody("shop-production", dbEntry, app("app", "api"), tierEntry("api", "nodejs@22", shopRepo, "api"))},
		},
		main: map[string]string{
			paths[hq.RecipeTierMate]:       tierBody("shop-mate", dbEntry, poolEntry("apppool"), callerApp("appstage", "      GREETING: hello\n"), poolEntry("apipool"), tierEntry("apistage", "nodejs@22", shopRepo, "api")),
			paths[hq.RecipeTierStage]:      tierBody("shop-stage", dbEntry, callerApp("app", "      API_URL: https://api.example.org\n"), tierEntry("api", "nodejs@22", shopRepo, "api")),
			paths[hq.RecipeTierProduction]: tierBody("shop-production", dbEntry, callerApp("app", ""), tierEntry("api", "nodejs@22", shopRepo, "api")),
		},
	}
	planned := tiers.links()
	want := []string{"0 — AI Agent: gives appstage API_URL", "4 — Small Production: gives app API_URL"}
	if got := serviceTierEdits(planned); !slices.Equal(got, want) {
		t.Errorf("edits = %q, want %q", got, want)
	}
	wantVault := map[string]map[string]string{
		paths[hq.RecipeTierMate]:       {"API_URL": "http://apistage:8080", "GREETING": "hello"},
		paths[hq.RecipeTierStage]:      {"API_URL": "https://api.example.org"},
		paths[hq.RecipeTierProduction]: {"API_URL": "http://api:8080"},
	}
	for _, tier := range planned {
		host := "app"
		if tier.path == paths[hq.RecipeTierMate] {
			host = "appstage"
			if vault := tierVaultsOf(t, tier.body)["apppool"]; len(vault) != 0 {
				t.Errorf("the app's dev pool gained %v:\n%s", vault, tier.body)
			}
		}
		if got := tierVaultsOf(t, tier.body)[host]; !maps.Equal(got, wantVault[tier.path]) {
			t.Errorf("%s: %s's vault = %v, want %v\n%s", tier.path, host, got, wantVault[tier.path], tier.body)
		}
	}
}

// The Mate's app stage gains a link to the worker after the tiers landed: the
// pass a variable set asks for proposes it to every tier, wired for each, as
// the Mate's one change titled for it, every other line as main has it; once
// it merged, the next pass proposes nothing.
// witness: internal/tools/hq_recipe.go | 	outcome = recipeWithLinks(ctx, comp, recipeWithNewParts(ctx, comp, outcome)) → 	outcome = recipeWithNewParts(ctx, comp, outcome)
func TestGroupRecipeFollow_NPLinksFollow_ALinkSetAfterTheTiersLandedIsProposed(t *testing.T) {
	t.Parallel()
	lab := newRecipeLab(t)
	lab.hq.seed(hq.RecipeRepo)
	client := addWorker(t, lab)
	if outcome := lab.proposeRecipe(client); outcome.Change != 1 {
		t.Fatalf("the first recipe was not proposed: %+v", outcome)
	}
	lab.hq.mergeChange(hq.RecipeRepo, 1)
	main := lab.hq.recipeFiles("main")

	linked := recipeReconcileClient(workerStage).WithServiceEnv("svc-appstage", []platform.ServiceEnvVar{
		{Key: "WORKER_URL", Content: "http://workerstage:8080", Type: platform.ServiceEnvUser},
	})
	said := lab.followRecipe(linked, "zerops_env", json.RawMessage(`{"action":"set"}`))

	change := lab.hq.changeIn(hq.RecipeRepo, 2)
	if change == nil || change.Title != recipeLinksTitle {
		t.Fatalf("change #2 = %+v, want the links proposed as %q (said %q)", change, recipeLinksTitle, said)
	}
	proposed := lab.hq.recipeFiles(recipeBranch(2))
	wantLink := map[string][2]string{
		hq.RecipeTierPaths[hq.RecipeTierMate]:       {"appstage", "http://workerstage:8080"},
		hq.RecipeTierPaths[hq.RecipeTierStage]:      {"app", "http://worker:8080"},
		hq.RecipeTierPaths[hq.RecipeTierProduction]: {"app", "http://worker:8080"},
	}
	for path, body := range proposed {
		link, tier := wantLink[path]
		if !tier {
			if body != main[path] {
				t.Errorf("%s changed, which carries no link", path)
			}
			continue
		}
		if got := tierVaultsOf(t, body)[link[0]]["WORKER_URL"]; got != link[1] {
			t.Errorf("%s: %s's WORKER_URL = %q, want %q\n%s", path, link[0], got, link[1], body)
		}
		if back := strings.Replace(body, "    vault:\n      WORKER_URL: "+link[1]+"\n", "", 1); !sameTierBesideStamp(back, main[path]) {
			t.Errorf("%s: the proposal changes more than %s's link:\n%s", path, link[0], body)
		}
	}

	lab.hq.mergeChange(hq.RecipeRepo, 2)
	if said := lab.followRecipe(linked, "zerops_env", json.RawMessage(`{"action":"set"}`)); lab.hq.changeIn(hq.RecipeRepo, 3) != nil {
		t.Errorf("a pass over a main carrying the link opened change #3 (said %q)", said)
	}
}

// sameTierBesideStamp reports whether two tier files read the same once
// zcp's mark, which follows each of its edits, is left out.
func sameTierBesideStamp(a, b string) bool {
	unmarked := func(body string) string {
		var kept []string
		for line := range strings.SplitSeq(body, "\n") {
			if !strings.HasPrefix(line, "# zcp-recipe: ") {
				kept = append(kept, line)
			}
		}
		return strings.Join(kept, "\n")
	}
	return unmarked(a) == unmarked(b)
}
