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
	"github.com/zeropsio/zcp/internal/recipe"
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
// witness: internal/tools/hq_recipe_waiting.go | 		if len(out) == 0 || len(stays) > 0 { → 		if len(out) == 0 {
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
	// The first recipe holds the pair without the waiting stage.
	first := newRecipeLab(t)
	first.hq.unbornRecipe()
	client = addWorker(t, first)
	first.hq.landOnMain("appdev", map[string]string{"zerops.yaml": setupsYAML("api", "prod")})
	if outcome = first.proposeRecipe(client); outcome.Change != 1 {
		t.Fatalf("the first recipe was not proposed: %+v", outcome)
	}
	if len(tiersListing(first, recipeBranch(1), "app")) == 0 || len(tiersListing(first, recipeBranch(1), "worker")) != 0 {
		t.Errorf("the first recipe = %+v, want the app without its waiting worker", outcome)
	}
	if answer, text := lab.proposeService(recipeReconcileClient(workerStage), "workerstage"); answer != nil || !strings.Contains(text, "has no setup") {
		t.Errorf("service=workerstage = %s, want why it waits", text)
	}
}

// The dev half's setup is named again in a Draft, so main lacks the new name:
// the running part stays in the recipe and nothing is proposed.
// witness: internal/tools/hq_recipe_waiting.go | if !r.DevPool && !runs && waits( → if !r.DevPool && (runs || !runs) && waits(
// witness: internal/tools/hq_recipe_waiting.go | case carried.host(at, host) || → case
func TestGroupRecipe_RPWaitCarried_ASetupNamedAgainLeavesNoRunningPartOut(t *testing.T) {
	requireGitForLab(t)
	t.Parallel()
	lab, _ := newPartsLab(t)
	lab.hq.landOnMain("appdev", map[string]string{"zerops.yaml": setupsYAML("prod")})
	mateTier := hq.RecipeTierPaths[hq.RecipeTierMate]
	for _, named := range []struct {
		what   string
		rename func(m *workflow.ServiceMeta)
	}{
		{"the dev half's", func(m *workflow.ServiceMeta) { m.PrimarySetupName = "devnext" }},
		{"the dev half's, on a dev half main does not know,", func(*workflow.ServiceMeta) {
			lab.hq.landOnMain(hq.RecipeRepo, map[string]string{mateTier: strings.ReplaceAll(lab.hq.recipeFiles("main")[mateTier], "hostname: appdev\n", "hostname: appolddev\n")})
		}},
		{"the stage's too", func(m *workflow.ServiceMeta) { m.Stages[0].SetupName = "prodnext" }},
	} {
		if err := workflow.UpdateServiceMeta(lab.stateDir, "appdev", func(m *workflow.ServiceMeta) error {
			named.rename(m)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		outcome := lab.proposeRecipe(lab.mock)
		if waiting := readRecipeRecord(lab.stateDir).Waiting; len(waiting) != 0 || lab.hq.changeIn(hq.RecipeRepo, 2) != nil {
			t.Errorf("%s setup named again: waiting %+v, outcome %+v, want the part kept and nothing proposed", named.what, waiting, outcome)
		}
	}
}

// An open "Add" proposal of a part the Mate no longer has is brought to
// main's tree, which Core closes, so the Mate's other proposals go on.
// witness: internal/tools/hq_recipe_parts.go | if moot := recipeMootAddition(comp, t); moot != nil { → if moot := recipeMootAddition(comp, t); moot != nil && false {
func TestGroupRecipe_RPMootAdd_AProposalOfAPartThatIsGoneAddsNothing(t *testing.T) {
	requireGitForLab(t)
	t.Parallel()
	lab, _ := newPartsLab(t)
	client := addWorker(t, lab)
	if outcome := lab.proposeRecipe(client); len(tiersListing(lab, recipeBranch(2), "workerstage")) == 0 {
		t.Fatalf("the new part was not proposed: %+v", outcome)
	}
	if outcome := lab.proposeRecipe(client); len(tiersListing(lab, recipeBranch(2), "workerstage")) == 0 {
		t.Fatalf("a part the Mate still has was withdrawn: %+v", outcome)
	}
	if err := workflow.UpdateServiceMeta(lab.stateDir, "appdev", func(m *workflow.ServiceMeta) error {
		m.Stages = m.Stages[:1]
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	outcome := lab.proposeRecipe(lab.mock)
	if !equalFiles(lab.hq.recipeFiles(recipeBranch(2)), lab.hq.recipeFiles("main")) || !strings.Contains(outcome.Line, "no part of the app any more") {
		t.Errorf("change #2 still proposes a part that is gone: %+v", outcome)
	}
}

// witness: internal/tools/hq_recipe_waiting.go | 	if len(read) == 0 { → 	if true {
// witness: internal/tools/hq_recipe_waiting.go | 	return bundle.GroupPromotedHostname(p.Host) → 	return p.Host + bundle.GroupPromotedHostname("")
// witness: internal/tools/hq_recipe_waiting.go | 	if gap.OwnNames { → 	if false {
// witness: internal/tools/hq_recipe_waiting.go | 	if readsStageNames(refusal, parts) { → 	if false {
// witness: internal/tools/hq_recipe_required.go | said.Renamed || readsStageNames(refusal, waiting) → said.Renamed
func TestRecipeRequired_RPWaitRead_AReadOfAWaitingPartIsLeftAsItIs(t *testing.T) {
	t.Parallel()
	reads := func(gaps ...recipe.Gap) *bundle.TierClosureError {
		return &bundle.TierClosureError{Recipe: "app", Gaps: gaps}
	}
	refusal := reads(recipe.Gap{Title: "Stage", Service: "worker"})
	waiting := []recipeWaitingPart{{Host: "workerstage", Repo: "worker", Setup: "worker"}}
	if step := recipeClosureStep(refusal, waiting); !strings.Contains(step, "Leave what reads it as it is") {
		t.Errorf("step = %q, want the reading left for the setup's merge", step)
	}
	if step := recipeClosureStep(refusal, []recipeWaitingPart{{Host: "jobs"}}); strings.Contains(step, "Leave what reads it") {
		t.Errorf("step = %q, want no word of a part nothing reads", step)
	}
	const another = "A part has another name in each environment"
	ofMate, inStage := recipe.Gap{Title: "AI Agent", Service: "workerstage", OwnNames: true}, recipe.Gap{Title: "Stage", Service: "workerstage"}
	if step := recipeClosureStep(reads(ofMate), waiting); !strings.Contains(step, "Leave what reads it as it is") || strings.Contains(step, another) {
		t.Errorf("step = %q, want the Stage's own name left in the tier that keeps it", step)
	}
	if step := recipeClosureStep(reads(ofMate, inStage), waiting); !strings.Contains(step, "Leave what a dev pool reads as it is") || !strings.Contains(step, another) {
		t.Errorf("step = %q, want the pool's reading left and the way out of the Stage setup's", step)
	}
	byStage := reads(inStage)
	if step := recipeClosureStep(byStage, waiting); strings.Contains(step, "Leave what reads it") || !strings.Contains(step, another) {
		t.Errorf("step = %q, want the way out of a Stage's name, which no merge makes right", step)
	}
}
