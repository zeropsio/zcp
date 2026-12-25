// Tests for: tools/hq_recipe_waiting.go — a part whose setup main of its
// repository lacks is left out of the app's environments, named, and comes
// in once main has it (docs/spec-mate.md §10.10, the recipe proposal's
// states).
package tools

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// scratchRuntime is a temporary dev-only part beside the lab's app.
var scratchRuntime = platform.ServiceStack{ID: "svc-scratch", Name: "scratch", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22", ServiceStackTypeCategoryName: "USER"}}

// waitingLab is an app of two parts whose recipe repository has no main: the
// lab's pair, and scratch, a dev service with no stage whose repository
// holds only HQ's first commit.
func waitingLab(t *testing.T) (*hqLab, platform.Client) {
	t.Helper()
	lab := newRecipeLab(t)
	lab.hq.unbornRecipe()
	lab.hq.seed("scratch")
	if err := workflow.WriteServiceMeta(lab.stateDir, &workflow.ServiceMeta{
		Hostname: "scratch", Mode: topology.PlanModeDev, BootstrappedAt: "2026-12-20", PrimarySetupName: "scratch",
		GitPushState: topology.GitPushConfigured, RemoteURL: lab.hq.url + "/git/" + labOrg + "/" + labApp + "/scratch.git", HQ: &workflow.HQRepoRef{AppID: labApp, Repo: "scratch"},
	}); err != nil {
		t.Fatal(err)
	}
	return lab, recipeReconcileClient(scratchRuntime)
}

// tiersListing are the tiers of ref that list host.
func tiersListing(lab *hqLab, ref, host string) []string {
	files, listing := lab.hq.recipeFiles(ref), []string{}
	for tier, path := range hq.RecipeTierPaths {
		if bundle.TierListsService(files[path], host) {
			listing = append(listing, tier)
		}
	}
	return listing
}

// The first proposal holds both parts, no main having a setup yet. Once the
// app's main has one, the same proposal is written without the temporary
// part, so Core can land it; status names the part and what to tell the
// person. A setup merged for it later proposes it as a new part, and one
// deleted leaves no word behind.
// witness: internal/tools/hq_recipe.go | if handOver == nil && draft == nil && → if false &&
func TestGroupRecipe_RPWaitPart_ATemporaryPartHoldsNoEnvironmentBack(t *testing.T) {
	requireGitForLab(t)
	t.Parallel()
	landed := func(t *testing.T) (*hqLab, platform.Client) {
		t.Helper()
		lab, client := waitingLab(t)
		if outcome := lab.proposeRecipe(client); outcome.Change != 1 {
			t.Fatalf("the first recipe was not proposed: %+v", outcome)
		}
		if tiersListing(lab, recipeBranch(1), "scratch") == nil || len(readRecipeRecord(lab.stateDir).Waiting) != 0 {
			t.Fatal("the first proposal leaves a part out while no main has a setup")
		}

		lab.hq.landOnMain("appdev", map[string]string{"zerops.yaml": setupsYAML("api", "prod")})
		outcome := lab.proposeRecipe(client)
		if got := tiersListing(lab, recipeBranch(1), "scratch"); len(got) != 0 {
			t.Fatalf("change #1 still lists scratch in %v (%+v)", got, outcome)
		}
		if got := tiersListing(lab, recipeBranch(1), "app"); len(got) == 0 {
			t.Fatalf("change #1 lost the app's own part (%+v)", outcome)
		}
		steps := strings.Join(recipeStatusSteps(lab.stateDir, nil), "\n")
		if !strings.Contains(steps, `"scratch"`) || !strings.Contains(steps, "tell them so") {
			t.Fatalf("status = %q, want it to name scratch and what to tell the person", steps)
		}
		lab.hq.mergeChange(hq.RecipeRepo, 1)
		if outcome := lab.proposeRecipe(client); outcome.Change != 0 || lab.hq.changeIn(hq.RecipeRepo, 2) != nil {
			t.Fatalf("the pass after the landing proposed again: %+v", outcome)
		}
		return lab, client
	}
	t.Run("its setup is merged", func(t *testing.T) {
		t.Parallel()
		lab, client := landed(t)
		lab.hq.landOnMain("scratch", map[string]string{"zerops.yaml": setupsYAML("scratch")})
		outcome := lab.proposeRecipe(client)
		if lab.hq.changeIn(hq.RecipeRepo, 2) == nil || len(tiersListing(lab, recipeBranch(2), "scratch")) == 0 {
			t.Fatalf("the part whose setup reached main is not proposed: %+v", outcome)
		}
		if waiting := readRecipeRecord(lab.stateDir).Waiting; len(waiting) != 0 {
			t.Errorf("still waiting = %+v", waiting)
		}
	})
	t.Run("it is deleted", func(t *testing.T) {
		t.Parallel()
		lab, _ := landed(t)
		if err := workflow.DeleteServiceMeta(lab.stateDir, "scratch"); err != nil {
			t.Fatal(err)
		}
		outcome := lab.proposeRecipe(lab.mock)
		if waiting := readRecipeRecord(lab.stateDir).Waiting; len(waiting) != 0 || lab.hq.changeIn(hq.RecipeRepo, 2) != nil {
			t.Errorf("after the part is deleted: waiting %+v, outcome %+v, want nothing", waiting, outcome)
		}
	})
}

// A stage beside one main builds waits alone, and the call for it says so.
// witness: internal/tools/hq_recipe_waiting.go | 		if len(out) == 0 || len(runs) > 0 { → 		if len(out) == 0 {
func TestGroupRecipe_RPWaitStage_OneStageOfAPairWaitsAlone(t *testing.T) {
	requireGitForLab(t)
	t.Parallel()
	lab, _ := newPartsLab(t)
	client := addWorker(t, lab)
	lab.hq.landOnMain("appdev", map[string]string{"zerops.yaml": setupsYAML("prod")})

	outcome := lab.proposeRecipe(client)
	waiting := readRecipeRecord(lab.stateDir).Waiting
	if len(waiting) != 1 || waiting[0] != (recipeWaitingPart{Host: "workerstage", Repo: "appdev", Setup: "worker"}) {
		t.Fatalf("waiting = %+v (%+v), want workerstage alone", waiting, outcome)
	}
	if outcome.Change != 0 || len(outcome.Required) != 0 {
		t.Errorf("the pass = %+v, want nothing proposed or required of the part main builds", outcome)
	}
	if answer, text := lab.proposeService(client, "workerstage"); answer != nil || !strings.Contains(text, "has no setup") {
		t.Errorf("service=workerstage = %s, want why it waits", text)
	}
}
