// Tests for: tools/hq_recipe_parts.go — a change to the app's set of parts
// reaching the tiers on main as a targeted "add/remove service X" proposal
// (spec-mate §2.8a.5), run against a fake HQ that serves real git
// (hq_lab_test.go).
package tools

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/recipe"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// workerStage is the stage of the part a Mate adds to the lab's app.
var workerStage = platform.ServiceStack{ID: "svc-workerstage", Name: "workerstage", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22", ServiceStackTypeCategoryName: "USER"}}

// newPartsLab is the recipe lab whose one-part app's recipe landed on main,
// and which the group then edited by hand: Stage's runtime renamed to shop
// with a comment of its own, and a comment in every tier's project — so
// every tier is the group's, which zcp reaches only by a targeted proposal.
func newPartsLab(t *testing.T) (*hqLab, map[string]string) {
	t.Helper()
	lab := newRecipeLab(t)
	lab.hq.seed(hq.RecipeRepo)
	if outcome := lab.proposeRecipe(lab.mock); outcome.Change != 1 {
		t.Fatalf("the first recipe was not proposed: %+v", outcome)
	}
	lab.hq.mergeChange(hq.RecipeRepo, 1)
	stagePath := hq.RecipeTierPaths[hq.RecipeTierStage]
	main := lab.hq.recipeFiles("main")
	stage := main[stagePath]
	edited := strings.Replace(stage, "  - hostname: app\n", "  # the storefront, renamed by hand\n  - hostname: shop\n", 1)
	edited = strings.Replace(edited, "project:\n  name: ", "project:\n  # edited by the group\n  name: ", 1)
	if edited == stage || !strings.Contains(edited, "hostname: shop") {
		t.Fatalf("the Stage tier does not read as the composer writes it:\n%s", stage)
	}
	edits := map[string]string{stagePath: edited}
	for _, tier := range []string{hq.RecipeTierMate, hq.RecipeTierProduction} {
		path := hq.RecipeTierPaths[tier]
		edits[path] = strings.Replace(main[path], "project:\n  name: ", "project:\n  # edited by the group\n  name: ", 1)
	}
	lab.hq.landOnMain(hq.RecipeRepo, edits)
	return lab, lab.hq.recipeFiles("main")
}

// setupsYAML is a zerops.yaml declaring each setup on Node.js.
func setupsYAML(setups ...string) string {
	var b strings.Builder
	b.WriteString("zerops:\n")
	for _, setup := range setups {
		b.WriteString("  - setup: " + setup + "\n    run:\n      base: nodejs@22\n      start: node server.js\n")
	}
	return b.String()
}

// labWorkerSetup declares the worker's setup after a zerops.yaml's others.
const labWorkerSetup = "  - setup: worker\n    run:\n      base: nodejs@22\n      start: node server.js\n"

// addWorker makes the lab's pair two parts: a worker stage, its setup
// recorded and on main, running in the project.
func addWorker(t *testing.T, lab *hqLab) platform.Client {
	t.Helper()
	return addWorkerAs(t, lab, workerStage)
}

// addWorkerAs is addWorker with the worker's stage as given.
func addWorkerAs(t *testing.T, lab *hqLab, stage platform.ServiceStack) platform.Client {
	t.Helper()
	lab.hq.landOnMain("appdev", map[string]string{"zerops.yaml": setupsYAML("prod", "worker")})
	// The Mate's checkout follows main, so a branch cut from it holds them.
	if out, err := lab.devGit().ExecSSH(t.Context(), "appdev", "cd /var/www && git pull -q --ff-only origin main"); err != nil {
		t.Fatalf("follow main: %v\n%s", err, out)
	}
	if err := workflow.UpdateServiceMeta(lab.stateDir, "appdev", func(m *workflow.ServiceMeta) error {
		m.Stages = append(m.Stages, topology.StageRef{Hostname: stage.Name, SetupName: "worker"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return recipeReconcileClient(stage)
}

// proposeService is the agent's group-recipe service=host over the lab.
func (l *hqLab) proposeService(client platform.Client, host string) (*hqServiceAnswer, string) {
	l.t.Helper()
	l.snapshotMate(l.t.Context())
	result, _, _ := handleGroupRecipeService(l.t.Context(), client, l.hq.client(), l.rt, l.stateDir, host, l.schemas)
	l.snapshotMate(l.t.Context())
	text := getTextContent(l.t, result)
	if result.IsError {
		return nil, text
	}
	var answer hqServiceAnswer
	if err := json.Unmarshal([]byte(text), &answer); err != nil {
		l.t.Fatalf("parse: %v\n%s", err, text)
	}
	return &answer, text
}

type hqServiceAnswer struct {
	Change  int      `json:"change"`
	Branch  string   `json:"branch"`
	Tiers   []string `json:"tiers"`
	Message string   `json:"message"`
}

// A one-part app's first change proposes no tier edit: the recipe on main
// carries its one part, so the reconcile says nothing and a targeted call
// has nothing to propose.
func TestGroupRecipeService_OnePart_ProposesNoTierEdit(t *testing.T) {
	t.Parallel()
	lab, main := newPartsLab(t)

	if outcome := lab.proposeRecipe(lab.mock); outcome.Line != "" || outcome.Change != 0 {
		t.Errorf("reconcile over a one-part app = %+v, want nothing said or proposed", outcome)
	}
	answer, text := lab.proposeService(lab.mock, "appstage")
	if answer == nil || answer.Change != 0 || len(answer.Tiers) != 0 {
		t.Errorf("service=appstage = %s, want nothing to propose", text)
	}
	if lab.hq.changeIn(hq.RecipeRepo, 2) != nil || !equalFiles(lab.hq.recipeFiles("main"), main) {
		t.Error("a one-part app touched the recipe repository")
	}
}

// Adding or removing a part proposes exactly "add/remove service X" to
// existing tiers and leaves every other line, hand edits included,
// unchanged.
func TestGroupRecipeService_AddThenRemovePart_OnlyThatService(t *testing.T) {
	t.Parallel()
	lab, main := newPartsLab(t)
	client := addWorker(t, lab)

	// The reconcile adds no whole tier: a part no tier holds is its own new
	// part, proposed as the Mate's recipe change, never left to a call.
	outcome := lab.proposeRecipe(client)
	if !strings.Contains(outcome.Line, "this Mate's new parts workerstage are proposed") || strings.Contains(outcome.Line, `service="workerstage"`) {
		t.Fatalf("reconcile after adding a part = %+v, want workerstage proposed by the pass itself", outcome)
	}

	answer, text := lab.proposeService(client, "workerstage")
	if answer == nil || answer.Change != 2 || answer.Branch != recipeBranch(2) {
		t.Fatalf("service=workerstage = %s", text)
	}
	if !strings.Contains(text, `action=\"status\" names`) || strings.Contains(text, "lands the change on main by itself") || strings.Contains(text, "reviews and merges") {
		t.Errorf("service=workerstage = %s, want it to leave where the change lands to status, naming no outcome", text)
	}
	if change := lab.hq.changeIn(hq.RecipeRepo, 2); change == nil || change.Title != "Add workerstage to the app's environments" {
		t.Fatalf("change #2 = %+v", change)
	}
	added := lab.hq.recipeFiles(recipeBranch(2))
	wantAdded := map[string]string{
		hq.RecipeTierPaths[hq.RecipeTierMate]:       "workerstage",
		hq.RecipeTierPaths[hq.RecipeTierStage]:      "worker",
		hq.RecipeTierPaths[hq.RecipeTierProduction]: "worker",
	}
	for path, body := range added {
		host, targeted := wantAdded[path]
		if !targeted {
			if body != main[path] {
				t.Errorf("%s changed, which no tier edit names", path)
			}
			continue
		}
		var setup string
		for _, held := range bundle.HeldRuntimes(body, topology.CanonicalRepoURL) {
			if held.Hostname == host {
				setup = held.SetupName
			}
		}
		if setup != "worker" {
			t.Errorf("%s: %s builds setup %q, want worker:\n%s", path, host, setup, body)
		}
		// Every other line is main's: taking the service out gives main back.
		if back, err := bundle.RemoveTierService(body, host); err != nil || back != main[path] {
			t.Errorf("%s: the proposal changes more than service %s (%v):\n%s", path, host, err, body)
		}
	}
	if stage := added[hq.RecipeTierPaths[hq.RecipeTierStage]]; !strings.Contains(stage, "hostname: shop") || strings.Contains(stage, "hostname: app\n") {
		t.Errorf("the hostname the tier holds was recomputed:\n%s", stage)
	}

	// It lands; the Mate deletes the worker's stage and the
	// tiers lose exactly that service again.
	lab.hq.mergeChange(hq.RecipeRepo, 2)
	if err := workflow.UpdateServiceMeta(lab.stateDir, "appdev", func(m *workflow.ServiceMeta) error {
		m.Stages = m.Stages[:1]
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A part that is only gone from the project stays in the tiers, and no
	// step asks to take it out; one zerops_delete deleted is meant to go: a
	// required step, never only a line.
	if outcome := lab.proposeRecipe(lab.mock); len(outcome.Required) > 0 {
		t.Errorf("reconcile without the part = %+v, want no step", outcome)
	}
	if err := markRecipeDeleted(lab.stateDir, "workerstage"); err != nil {
		t.Fatal(err)
	}
	if outcome := lab.proposeRecipe(lab.mock); !strings.Contains(strings.Join(outcome.Required, "\n"), `action="group-recipe" service="workerstage"`) {
		t.Fatalf("reconcile after removing a part = %+v, want the required step to service=workerstage", outcome)
	}
	answer, text = lab.proposeService(lab.mock, "workerstage")
	if answer == nil || answer.Change != 3 {
		t.Fatalf("service=workerstage after removal = %s", text)
	}
	if removed := lab.hq.recipeFiles(recipeBranch(3)); !equalFiles(removed, main) {
		t.Errorf("removing the part does not bring the tiers back to what main held before it: %v", diffPaths(main, removed))
	}
}

// retitle gives the Mate's change number in the recipe repository title, as
// an older zcp titled it.
func (f *fakeHQ) retitle(number int, title string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.find(labApp, hq.RecipeRepo, number, "").Title = title
}

// A proposal zcp opened as "Update <host> in the app's environments", before
// it titled one by what it does, stays the Mate's own while it is open: the
// call for its managed service moves it forward under that title, and the
// pass moves its new parts forward rather than waiting for it as another
// proposal.
// witness: internal/tools/hq_recipe_parts.go | 		tiers, title = planned, recipeProposalTitle(open, planned, host) → 		tiers, title = planned, recipeServiceTitle(planned, host)
// witness: internal/tools/hq_recipe_parts.go | recipeProposalTitle(openRecipeChange(comp.state), tiers, hosts...), → recipeServiceTitle(tiers, hosts...),
func TestGroupRecipeService_NPTitleKept_AProposalTitledBeforeStaysTheMatesOwn(t *testing.T) {
	requireGitForLab(t)
	t.Parallel()
	t.Run("a managed service", func(t *testing.T) {
		t.Parallel()
		lab, _ := newPartsLab(t)
		client := recipeReconcileClient(cacheService)
		if answer, text := lab.proposeService(client, "cache"); answer == nil || answer.Change != 2 {
			t.Fatalf("service=cache = %s", text)
		}
		const before = "Update cache in the app's environments"
		lab.hq.retitle(2, before)
		answer, text := lab.proposeService(client, "cache")
		if answer == nil || answer.Change != 2 || strings.Contains(text, "one recipe proposal open at a time") {
			t.Fatalf("service=cache with its proposal open as %q = %s, want change #2 moved forward", before, text)
		}
		if change := lab.hq.changeIn(hq.RecipeRepo, 2); change == nil || change.Title != before {
			t.Errorf("change #2 = %+v, want it still titled %q", change, before)
		}
	})
	t.Run("new parts", func(t *testing.T) {
		t.Parallel()
		lab, _ := newPartsLab(t)
		client := addWorker(t, lab)
		if outcome := lab.proposeRecipe(client); outcome.Change != 2 && !strings.Contains(outcome.Line, "change #2") {
			t.Fatalf("reconcile after adding a part = %+v, want workerstage proposed as change #2", outcome)
		}
		const before = "Update workerstage in the app's environments"
		lab.hq.retitle(2, before)

		outcome := lab.proposeRecipe(client)
		if strings.Contains(outcome.Line, "wait for its change #2") || outcome.newParts == nil || outcome.newParts.Change != 2 {
			t.Errorf("reconcile with the new part's proposal open as %q = %+v (new parts %+v), want change #2 moved forward as the Mate's own", before, outcome, outcome.newParts)
		}
		if change := lab.hq.changeIn(hq.RecipeRepo, 2); change == nil || change.Title != before {
			t.Errorf("change #2 = %+v, want it still titled %q", change, before)
		}
	})
}

// jobsStage is the stage of a second part a Mate adds beside the worker.
var jobsStage = platform.ServiceStack{ID: "svc-jobsstage", Name: "jobsstage", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22", ServiceStackTypeCategoryName: "USER"}}

// The pass proposes two new parts as one change; the agent's call for one
// of them moves that change forward whole, under its title, both parts in
// it.
// witness: internal/tools/hq_recipe_parts.go | 		if recipeProposes(open, host) { → 		if recipeProposesOnly(open, host) {
func TestGroupRecipeService_NPWhole_OneOfSeveralNewPartsMovesTheirChange(t *testing.T) {
	requireGitForLab(t)
	t.Parallel()
	lab, _ := newPartsLab(t)
	lab.hq.landOnMain("appdev", map[string]string{"zerops.yaml": setupsYAML("prod", "worker", "jobs")})
	if err := workflow.UpdateServiceMeta(lab.stateDir, "appdev", func(m *workflow.ServiceMeta) error {
		m.Stages = append(m.Stages, topology.StageRef{Hostname: "workerstage", SetupName: "worker"}, topology.StageRef{Hostname: "jobsstage", SetupName: "jobs"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	client := recipeReconcileClient(workerStage, jobsStage)
	outcome := lab.proposeRecipe(client)
	change := lab.hq.changeIn(hq.RecipeRepo, 2)
	if outcome.newParts == nil || outcome.newParts.Change != 2 || change == nil || len(recipeTitleHosts(change.Title)) != 2 {
		t.Fatalf("reconcile after adding two parts = %+v (new parts %+v, change #2 %+v), want both proposed as change #2", outcome, outcome.newParts, change)
	}
	title := change.Title

	answer, text := lab.proposeService(client, "workerstage")
	if answer == nil || answer.Change != 2 {
		t.Fatalf("service=workerstage with both new parts open as change #2 = %s, want change #2 moved forward", text)
	}
	if change := lab.hq.changeIn(hq.RecipeRepo, 2); change == nil || change.Title != title {
		t.Errorf("change #2 = %+v, want it still titled %q", change, title)
	}
	agent := lab.hq.recipeFiles(recipeBranch(2))[hq.RecipeTierPaths[hq.RecipeTierMate]]
	for _, host := range []string{"workerstage", "jobsstage"} {
		if !bundle.TierListsService(agent, host) {
			t.Errorf("change #2's AI Agent tier lost %s:\n%s", host, agent)
		}
	}
}

// recipePreviewYAML is the lab app's zerops.yaml once its stages deploy Mate's
// preview variants: each variant extends the setup production builds and
// changes only the framing (docs/spec-mate.md, the preview pane).
const recipePreviewYAML = `zerops:
  - setup: api
    run:
      base: nodejs@22
      start: zcp-devsup run
  - setup: prod
    run:
      base: nodejs@22
      start: node server.js
  - setup: preview
    extends: prod
    run:
      routing:
        headers:
          - for: "/"
            values:
              Content-Security-Policy: "frame-ancestors 'self' https://mate.zerops.io https://*.zerops.app"
  - setup: worker
    run:
      base: nodejs@22
      start: node worker.js
  - setup: workerpreview
    extends: worker
    run:
      routing:
        headers:
          - for: "/"
            values:
              Content-Security-Policy: "frame-ancestors 'self' https://mate.zerops.io https://*.zerops.app"
`

// RP-DRAFTRUNS
// witness: internal/tools/hq_recipe.go | if !slices.ContainsFunc(own, func(o bundle.GroupRuntime) bool { return o.DevHostname == r.DevHostname }) { → if true {
func TestGroupRecipe_RPDraftRuns_ADraftPartTheProjectRunsComposesOnce(t *testing.T) {
	lab, _ := newPartsLab(t)
	lab.snapshotMate(t.Context())
	again := bundle.GroupRuntime{DevHostname: "appdev", ServiceType: "nodejs@22", RepoURL: "https://example.invalid/acme/app", SetupName: "appdev"}
	comp, outcome, ok := composeGroupRecipePass(t.Context(), lab.mock, lab.hq.client(), lab.rt, lab.stateDir, lab.schemas, false, nil, []bundle.GroupRuntime{again})
	if !ok {
		t.Fatalf("compose with the Draft's part the project runs: %+v", outcome)
	}
	t.Cleanup(comp.close)
	if n := len(slices.DeleteFunc(slices.Clone(comp.inputs.Runtimes), func(r bundle.GroupRuntime) bool { return r.DevHostname != "appdev" })); n != 1 {
		t.Errorf("appdev composes %d times, want once", n)
	}
}

// composeLabWithYAML composes the lab's recipe as composeGroupRecipe does, the
// pair's zerops.yaml read as yaml — the lab mounts no checkout.
func composeLabWithYAML(t *testing.T, lab *hqLab, client platform.Client, yaml string) groupRecipeComposition {
	t.Helper()
	lab.snapshotMate(t.Context())
	comp, outcome, ok := composeGroupRecipe(t.Context(), client, lab.hq.client(), lab.rt, lab.stateDir, lab.schemas)
	if !ok {
		t.Fatalf("compose: %+v", outcome)
	}
	t.Cleanup(comp.close)
	comp.inputs.Runtimes[0].ZeropsYAMLBody = yaml
	layout, _, err := bundle.BuildGroupRecipe(comp.inputs)
	if err != nil {
		t.Fatalf("compose with the zerops.yaml: %v", err)
	}
	if comp.files, err = recipe.Build(layout); err != nil {
		t.Fatal(err)
	}
	return comp
}

// A stage that deploys Mate's preview variant is the same part as the setup
// the variant extends: the AI Agent tier carries the stage building the
// variant, the group environments the part building the setup it extends
// (bundle.groupEnvironmentSetup). So a stage that starts deploying a variant
// changes no part — the reconcile proposes nothing over main — and a part the
// Mate gains with a variant is ONE new part, adding the stage to the AI Agent
// tier and the extended setup's runtime to Stage and Small Production.
func TestGroupRecipeService_PreviewVariant_IsThePartOfTheSetupItExtends(t *testing.T) {
	t.Run("a stage that starts deploying the variant changes no part", func(t *testing.T) {
		lab, _ := newPartsLab(t)
		lab.hq.landOnMain("appdev", map[string]string{"zerops.yaml": recipePreviewYAML})
		if err := workflow.UpdateServiceMeta(lab.stateDir, "appdev", func(m *workflow.ServiceMeta) error {
			m.SetStageSetup("appstage", "preview")
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		comp := composeLabWithYAML(t, lab, lab.mock, recipePreviewYAML)
		steer, err := recipePartSteer(t.Context(), comp)
		if err != nil {
			t.Fatal(err)
		}
		if steer != "" {
			t.Errorf("steer = %q, want nothing: the stage builds the variant of the part main carries", steer)
		}
	})
	t.Run("a part gained with a variant is one proposal over every tier", func(t *testing.T) {
		lab, _ := newPartsLab(t)
		lab.hq.landOnMain("appdev", map[string]string{"zerops.yaml": recipePreviewYAML})
		if err := workflow.UpdateServiceMeta(lab.stateDir, "appdev", func(m *workflow.ServiceMeta) error {
			m.Stages = append(m.Stages, topology.StageRef{Hostname: "workerstage", SetupName: "workerpreview"})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		comp := composeLabWithYAML(t, lab, recipeReconcileClient(workerStage), recipePreviewYAML)
		read, err := readRecipeTiers(t.Context(), comp)
		if err != nil {
			t.Fatal(err)
		}
		part, found := read.partOf("workerstage")
		if !found {
			t.Fatalf("part of workerstage = %+v, not found", part)
		}
		tiers := read.plan([]recipePart{part})
		want := []string{"0 — AI Agent: adds workerstage", "3 — Stage: adds worker", "4 — Small Production: adds worker"}
		if got := serviceTierEdits(tiers); strings.Join(got, "; ") != strings.Join(want, "; ") {
			t.Errorf("service=workerstage edits = %q, want %q", got, want)
		}
		recipe, err := readRecipeTiers(t.Context(), comp)
		if err != nil {
			t.Fatal(err)
		}
		if parts := recipe.newParts(); len(parts) != 1 || parts[0].host != "workerstage" {
			t.Errorf("new parts = %+v, want the one part workerstage, never a second one for the extended setup's runtime", parts)
		}
	})
}

// A tier on main written while HQ served the application's repositories at
// another host names them at that host, under the organisation's path: the
// pass reads each as the repository HQ serves at its address now, so it
// finds every part carried and proposes no edit — never one that removes
// the parts from the tiers as though they were another repository's.
// witness: internal/tools/hq_recipe_parts.go | place: comp.tierRepo} → place: topology.CanonicalRepoURL}
func TestRecipePartSteer_NPFormerHost_ATierNamingHQsFormerHostIsTheSameRepository(t *testing.T) {
	const formerHQ = "https://53h3i3i53j9t767n7kibd1tj0t0.prg1-zerops.zone"
	lab, main := newPartsLab(t)
	edits := map[string]string{}
	for _, tier := range []string{hq.RecipeTierMate, hq.RecipeTierStage, hq.RecipeTierProduction} {
		path := hq.RecipeTierPaths[tier]
		lines := make([]string, 0, strings.Count(main[path], "\n")+1)
		for line := range strings.SplitSeq(main[path], "\n") {
			if before, ref, found := strings.Cut(line, "buildFromGit: "); found {
				at := strings.Index(ref, "/git/")
				if at < 0 {
					t.Fatalf("%s builds from %q, no HQ repository", path, ref)
				}
				line = before + "buildFromGit: " + formerHQ + ref[at:]
			}
			lines = append(lines, line)
		}
		written := strings.Join(lines, "\n")
		if written == main[path] || strings.Count(written, formerHQ+"/git/"+labOrg+"/") == 0 {
			t.Fatalf("%s names no repository at the former host under the organisation's path:\n%s", path, written)
		}
		edits[path] = written
	}
	lab.hq.landOnMain(hq.RecipeRepo, edits)
	lab.snapshotMate(t.Context())
	comp, outcome, ok := composeGroupRecipe(t.Context(), lab.mock, lab.hq.client(), lab.rt, lab.stateDir, lab.schemas)
	if !ok {
		t.Fatalf("compose: %+v", outcome)
	}
	t.Cleanup(comp.close)
	steer, err := recipePartSteer(t.Context(), comp)
	if err != nil {
		t.Fatal(err)
	}
	if steer != "" {
		t.Errorf("steer = %q, want nothing: main's tiers carry the Mate's parts, named at HQ's former host", steer)
	}
	tiers, err := readRecipeTiers(t.Context(), comp)
	if err != nil {
		t.Fatal(err)
	}
	if parts := tiers.newParts(); len(parts) != 0 {
		t.Errorf("new parts = %+v, want none: the tiers carry the app's one part", parts)
	}
	if outcome := lab.proposeRecipe(lab.mock); outcome.Change != 0 || strings.Contains(outcome.Line, "removes") {
		t.Errorf("the pass over main = %+v, want no change and no removal asked", outcome)
	}
}

func equalFiles(a, b map[string]string) bool { return len(diffPaths(a, b)) == 0 }

// diffPaths names the paths a and b hold differently.
func diffPaths(a, b map[string]string) []string {
	var out []string
	for path, body := range a {
		if b[path] != body {
			out = append(out, path)
		}
	}
	for path := range b {
		if _, ok := a[path]; !ok {
			out = append(out, path)
		}
	}
	return out
}
