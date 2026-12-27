// Tests for: tools/hq_recipe_access.go — a part closed or opened after the
// tiers landed reaches them (recipe_parts_SENTENCES.md).
package tools

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/recipe"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// asks records what a person asked of appstage's public address.
func (l *hqLab) asks(intent topology.PublicAccessIntent) {
	l.t.Helper()
	if _, err := workflow.ChangePublicAccess(l.stateDir, "appstage", func(rec topology.PublicAccessRecord) topology.PublicAccessRecord {
		rec.Intent = intent
		return rec
	}); err != nil {
		l.t.Fatal(err)
	}
}

// stageAccess is what each tier at ref says of the app's main preview, or of
// the runtime made from it.
func (l *hqLab) stageAccess(ref string) (mate, stage, production string) {
	files := l.hq.recipeFiles(ref)
	paths := hq.RecipeTierPaths
	return bundle.TierPublicAccess(files[paths[hq.RecipeTierMate]], "appstage"),
		bundle.TierPublicAccess(files[paths[hq.RecipeTierStage]], "app"),
		bundle.TierPublicAccess(files[paths[hq.RecipeTierProduction]], "app")
}

// everywhere says that each tier serves the part as open says.
func everywhere(open bool, tiers ...string) bool {
	return !slices.ContainsFunc(tiers, func(value string) bool { return value != strconv.FormatBool(open) })
}

// serves is the lab's project with the app's main preview open or closed.
func (l *hqLab) serves(open bool) *platform.Mock {
	l.t.Helper()
	client := recipeReconcileClient()
	services, err := client.ListServicesDirect(l.t.Context(), labMate)
	if err != nil {
		l.t.Fatal(err)
	}
	for i := range services {
		services[i].SubdomainAccess = open && services[i].Name == "appstage"
	}
	return client.WithServices(services)
}

// newLandedRecipeLab is the recipe lab with its first recipe on main, its app
// open there.
func newLandedRecipeLab(t *testing.T) *hqLab {
	t.Helper()
	lab := newRecipeLab(t)
	lab.hq.seed(hq.RecipeRepo)
	if outcome := lab.proposeRecipe(lab.serves(true)); outcome.Change != 1 {
		t.Fatalf("the first recipe was not proposed: %+v", outcome)
	}
	lab.hq.mergeChange(hq.RecipeRepo, 1)
	return lab
}

// witness: internal/tools/hq_recipe_links.go | outcome, proposed := recipeWithAccess(ctx, comp, outcome) → proposed := false
// witness: internal/tools/hq_recipe_access.go | composed := tierHostname(tierHosts, file.Path, o.host) → composed := o.host
func TestGroupRecipe_NPAccessLater_APartClosedLaterIsClosedInEveryTier(t *testing.T) {
	t.Parallel()
	lab := newLandedRecipeLab(t)
	main := lab.hq.recipeFiles("main")
	if mate, stage, production := lab.stageAccess("main"); !everywhere(true, mate, stage, production) {
		t.Fatalf("the first recipe opens the app %q, %q, %q, want it open everywhere", mate, stage, production)
	}

	lab.asks(topology.PublicAccessNone)
	outcome := lab.proposeRecipe(lab.serves(false))

	change := lab.hq.changeIn(hq.RecipeRepo, 2)
	if change == nil || change.Title != recipeAccessTitle {
		t.Fatalf("change #2 = %+v, want %q (said %q)", change, recipeAccessTitle, outcome.Line)
	}
	if mate, stage, production := lab.stageAccess(recipeBranch(2)); !everywhere(false, mate, stage, production) {
		t.Errorf("the proposal opens the app %q, %q, %q, want it closed everywhere", mate, stage, production)
	}
	for path, body := range lab.hq.recipeFiles(recipeBranch(2)) {
		if back := strings.Replace(body, "enableSubdomainAccess: false", "enableSubdomainAccess: true", 1); !sameTierBesideStamp(back, main[path]) {
			t.Errorf("%s: the proposal changes more than who can open the app:\n%s", path, body)
		}
	}
	if !strings.Contains(outcome.Line, accessWhereItRuns) {
		t.Errorf("the pass does not say what the change leaves as it is: %q", outcome.Line)
	}

	lab.hq.mergeChange(hq.RecipeRepo, 2)
	lab.proposeRecipe(lab.serves(false))
	if owed := recipeAccessOwedIn(lab.stateDir); len(owed) != 0 || lab.hq.changeIn(hq.RecipeRepo, 3) != nil {
		t.Errorf("once main holds it the recipe is still owed %+v", owed)
	}
}

// A person who closes the proposal is not asked again; the next answer about
// the part is a new one. An answer taken back while its proposal is open
// leaves that proposal adding nothing.
// witness: internal/tools/hq_recipe_access.go | if recipeAccessDeclined(ctx, comp, t, o) { → if false {
// witness: internal/tools/hq_recipe_access.go | if ours || len(edits) > 0 { → if len(edits) > 0 {
// witness: internal/tools/hq_recipe_access.go | err = errors.Join(err, settleTierAccess(comp.stateDir, o, true, written.number)) → _ = o
func TestGroupRecipe_NPAccessDeclined_AClosedProposalIsNotMadeAgain(t *testing.T) {
	t.Parallel()
	lab := newLandedRecipeLab(t)
	lab.asks(topology.PublicAccessNone)
	lab.proposeRecipe(lab.serves(false))
	lab.hq.closeChange(hq.RecipeRepo, 2)
	lab.proposeRecipe(lab.serves(false))
	if change := lab.hq.changeIn(hq.RecipeRepo, 3); change != nil {
		t.Fatalf("a proposal a person closed was made again as %+v", change)
	}

	lab.asks(topology.PublicAccessSubdomain)
	lab.asks(topology.PublicAccessNone)
	lab.proposeRecipe(lab.serves(false))
	if change := lab.hq.changeIn(hq.RecipeRepo, 3); change == nil || change.Title != recipeAccessTitle {
		t.Fatalf("change #3 = %+v, want the new answer proposed", change)
	}
	lab.asks(topology.PublicAccessSubdomain)
	outcome := lab.proposeRecipe(lab.serves(true))
	if mate, stage, production := lab.stageAccess(recipeBranch(3)); !everywhere(true, mate, stage, production) {
		t.Errorf("the open proposal opens the app %q, %q, %q after the answer was taken back (said %q)", mate, stage, production, outcome.Line)
	}
}

// witness: internal/tools/hq_recipe_access.go | closed == o.pool, want == strconv.FormatBool(closed): → closed == o.pool, want != strconv.FormatBool(closed):
// witness: internal/tools/hq_recipe_access.go | case want == "" && closed == o.pool, → case want == "" && !closed,
// witness: internal/tools/hq_recipe_access.go | case want == "" && closed && now == strconv.FormatBool(true): → case false:
func TestRecipeTiersAccess_NPAccessWaits_AnAnswerNotServedYetStaysOwed(t *testing.T) {
	t.Parallel()
	path := hq.RecipeTierPaths[hq.RecipeTierMate]
	entry := func(line string) string { return "services:\n  - hostname: appstage\n    type: nodejs@22\n" + line }
	const open, closed = "    enableSubdomainAccess: true\n", "    enableSubdomainAccess: false\n"
	for _, tc := range []struct {
		name, intent, composed, main string
		carried, held                bool
	}{
		{"asked open, served closed", "subdomain", closed, closed, false, false},
		{"asked open, nothing served", "subdomain", "", closed, false, false},
		{"asked closed, still served open", "none", open, open, false, false},
		{"asked closed, a part with no address, main open", "none", "", open, true, false},
		{"asked closed, a part with no address, main closed", "none", "", closed, false, true},
		{"asked closed, a part with no address, main silent", "none", "", "", false, true},
		{"asked closed, main silent", "none", closed, "", true, false},
		{"asked open, main closed", "subdomain", open, closed, true, false},
		{"asked open, main open", "subdomain", open, open, false, true},
		{"a pool asked open, main closed", "subdomain", "", closed, true, false},
		{"a pool asked open, main silent", "subdomain", "", "", false, true},
		{"a pool asked open, still closed", "subdomain", closed, closed, false, false},
		{"a pool asked closed, main silent", "none", closed, "", true, false},
		{"a pool asked closed, still served open", "none", "", "", false, false},
	} {
		tiers := recipeTiers{composed: []recipe.File{{Path: path, Body: entry(tc.composed)}}, main: map[string]string{path: entry(tc.main)}}
		_, carried, held := tiers.access([]recipeAccessOwed{{host: "appstage", intent: tc.intent, pool: strings.HasPrefix(tc.name, "a pool")}}, nil)
		if carried["appstage"] != tc.carried || held["appstage"] != tc.held {
			t.Errorf("%s: carried %v, held %v, want %v and %v", tc.name, carried, held, tc.carried, tc.held)
		}
	}
}

// witness: internal/tools/hq_recipe_access.go | tier.refused = append(tier.refused, err.Error()) → _ = err
// witness: internal/tools/hq_recipe_access.go | if t.uncomposed { → if false {
func TestRecipeTiersAccess_NPAccessShape_NoTierIsPassedOver(t *testing.T) {
	t.Parallel()
	path := hq.RecipeTierPaths[hq.RecipeTierMate]
	composed := []recipe.File{{Path: path, Body: "services:\n  - hostname: appstage\n    enableSubdomainAccess: false\n"}}
	for _, tc := range []struct {
		name, main    string
		edits, refuse int
	}{
		{"a comment after its hostname", "services:\n  - hostname: appstage # the shop\n    enableSubdomainAccess: true\n", 1, 0},
		{"its type before its hostname", "services:\n  - type: nodejs@22\n    hostname: appstage\n    enableSubdomainAccess: true\n", 1, 0},
		{"its fields in braces", "services:\n  - {hostname: appstage, enableSubdomainAccess: true}\n", 0, 1},
		{"a file that does not parse", "services:\n  - hostname: appstage\n\t:\n", 0, 1},
	} {
		tiers, _, held := recipeTiers{composed: composed, main: map[string]string{path: tc.main}}.access([]recipeAccessOwed{{host: "appstage", intent: "none"}}, nil)
		if len(tiers) != 1 || held["appstage"] || len(tiers[0].edits) != tc.edits || len(tiers[0].refused) != tc.refuse {
			t.Errorf("%s: tiers %+v, held %v, want %d edits, %d refused and nothing held", tc.name, tiers, held, tc.edits, tc.refuse)
		}
	}
	closed := recipeTiers{composed: composed, main: map[string]string{path: composed[0].Body}, uncomposed: true}
	if _, _, held := closed.access([]recipeAccessOwed{{host: "appstage", intent: "none"}}, nil); held["appstage"] {
		t.Error("the answer counts as held while main has a tier this Mate does not compose")
	}
}

// witness: internal/tools/hq_recipe_access.go | case carried[o.host] && !written.edited: → case carried[o.host]:
func TestGroupRecipe_NPAccessEdited_AnAnswerAPersonsBranchLacksStaysOwed(t *testing.T) {
	t.Parallel()
	lab := newLandedRecipeLab(t)
	lab.asks(topology.PublicAccessNone)
	lab.proposeRecipe(lab.serves(false))
	lab.hq.editRecipeChange(2, recipeProdTier, theMatesWords, "recipe: production in our own words")
	lab.asks(topology.PublicAccessSubdomain)
	lab.asks(topology.PublicAccessNone)
	lab.proposeRecipe(lab.serves(false))
	if owed := recipeAccessOwedIn(lab.stateDir); len(owed) != 1 || owed[0].change != 0 {
		t.Errorf("the recipe is owed %+v, want the answer still owed under no change: the branch a person edited does not take it", owed)
	}
}

// A tier whose entry the edit refuses keeps the closing owed: through the merge
// of what the other tiers took, a pass that writes nothing, and until the entry
// is edited by hand.
// witness: internal/tools/hq_recipe_access.go | func(host string, _ bool) bool { return lacked[host] } → func(string, bool) bool { return false }
func TestGroupRecipe_NPAccessRefused_ARefusedEditStaysOwed(t *testing.T) {
	t.Parallel()
	lab := newLandedRecipeLab(t)
	stage := hq.RecipeTierPaths[hq.RecipeTierStage]
	written := lab.hq.recipeFiles("main")[stage]
	lab.hq.landOnMain(hq.RecipeRepo, map[string]string{stage: strings.Replace(written, "enableSubdomainAccess: true", "enableSubdomainAccess: yes", 1)})
	owed := func(when string, want ...int) {
		t.Helper()
		owing := recipeAccessOwedIn(lab.stateDir)
		changes := make([]int, 0, len(owing))
		for _, o := range owing {
			changes = append(changes, o.change)
		}
		if !slices.Equal(changes, want) {
			t.Fatalf("%s the recipe is owed under %v, want %v", when, changes, want)
		}
	}

	lab.asks(topology.PublicAccessNone)
	said := lab.proposeRecipe(lab.serves(false)).Line
	owed("while the other tiers are proposed", 2)
	if !strings.Contains(said, "Still owed") {
		t.Errorf("the pass does not say what stays owed: %q", said)
	}
	lab.hq.mergeChange(hq.RecipeRepo, 2)
	said = lab.proposeRecipe(lab.serves(false)).Line
	owed("once the other tiers are merged", 2)
	if lab.hq.changeIn(hq.RecipeRepo, 3) != nil || !strings.Contains(said, "Still owed") {
		t.Errorf("a pass with nothing it can write said %q", said)
	}

	lab.hq.landOnMain(hq.RecipeRepo, map[string]string{stage: written})
	lab.proposeRecipe(lab.serves(false))
	owed("once the entry can be edited", 3)
	lab.hq.mergeChange(hq.RecipeRepo, 3)
	if mate, onStage, production := lab.stageAccess("main"); !everywhere(false, mate, onStage, production) {
		t.Errorf("main opens the app %q, %q, %q, want it closed everywhere", mate, onStage, production)
	}
	lab.proposeRecipe(lab.serves(false))
	owed("once every tier holds it")
}

// A tier people run the part in under another name is closed under that name.
// witness: internal/tools/hq_recipe_access.go | return names → return nil
func TestGroupRecipe_NPAccessRenamed_APartRenamedInOneTierIsClosedThere(t *testing.T) {
	t.Parallel()
	lab := newLandedRecipeLab(t)
	lab.hq.landOnMain(hq.RecipeRepo, map[string]string{recipeProdTier: strings.Replace(lab.hq.recipeFiles("main")[recipeProdTier], "hostname: app\n", "hostname: shop\n", 1)})
	lab.asks(topology.PublicAccessNone)
	outcome := lab.proposeRecipe(lab.serves(false))
	mate, stage, _ := lab.stageAccess(recipeBranch(2))
	production := bundle.TierPublicAccess(lab.hq.recipeFiles(recipeBranch(2))[recipeProdTier], "shop")
	if !everywhere(false, mate, stage, production) {
		t.Errorf("the proposal opens the app %q, %q, %q, want it closed under each tier's own name (said %q)", mate, stage, production, outcome.Line)
	}
}

// An opening whose change a person wrote on can still land after the part is
// closed again, so the closing stays owed until that change is settled.
// witness: internal/tools/hq_recipe_access.go | case held[o.host] && written.number == 0: → case held[o.host]:
func TestGroupRecipe_NPAccessReopened_AnOpeningStillPendingKeepsTheClosingOwed(t *testing.T) {
	t.Parallel()
	lab := newLandedRecipeLab(t)
	lab.asks(topology.PublicAccessNone)
	lab.proposeRecipe(lab.serves(false))
	lab.hq.mergeChange(hq.RecipeRepo, 2)
	lab.proposeRecipe(lab.serves(false))

	lab.asks(topology.PublicAccessSubdomain)
	lab.proposeRecipe(lab.serves(true))
	lab.hq.editRecipeChange(3, recipeProdTier, theMatesWords, "recipe: production in our own words")
	lab.asks(topology.PublicAccessNone)
	lab.proposeRecipe(lab.serves(false))
	lab.hq.mergeChange(hq.RecipeRepo, 3)
	lab.proposeRecipe(lab.serves(false))
	if change := lab.hq.changeIn(hq.RecipeRepo, 4); change == nil {
		t.Fatal("the opening landed and nothing closes the part again")
	}
	if mate, stage, production := lab.stageAccess(recipeBranch(4)); !everywhere(false, mate, stage, production) {
		t.Errorf("the proposal opens the app %q, %q, %q, want it closed everywhere", mate, stage, production)
	}
}

// Closing a change unmerged declines what it carried, not an answer recorded
// under it that its branch never took.
// witness: internal/tools/hq_recipe_access.go | len(tier.edits) > 0 && holds[tier.path] → len(tier.edits) > 0
func TestGroupRecipe_NPAccessNotCarried_AClosedChangeDeclinesOnlyWhatItHeld(t *testing.T) {
	t.Parallel()
	lab := newLandedRecipeLab(t)
	lab.asks(topology.PublicAccessNone)
	lab.proposeRecipe(lab.serves(false))
	lab.asks(topology.PublicAccessSubdomain)
	lab.proposeRecipe(lab.serves(true))
	lab.hq.editRecipeChange(2, recipeProdTier, theMatesWords, "recipe: production in our own words")
	lab.hq.closeChange(hq.RecipeRepo, 2)

	lab.asks(topology.PublicAccessNone)
	if err := workflow.UpdateServiceMeta(lab.stateDir, "appstage", func(m *workflow.ServiceMeta) error {
		m.TierAccessOwed["appstage"] = 2
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	outcome := lab.proposeRecipe(lab.serves(false))
	if change := lab.hq.changeIn(hq.RecipeRepo, 3); change == nil || change.Title != recipeAccessTitle {
		t.Errorf("change #3 = %+v, want the closing proposed (said %q)", change, outcome.Line)
	}
}

// A part closed or opened asks for a pass at once, one the recipe does not
// carry for none, and the switch says how far it goes.
// witness: internal/tools/hq_recipe_follow.go | return recipeCall{records: true} → return recipeCall{}
// witness: internal/tools/hq_recipe_follow.go | fmt.Sprintf("%s %d", m.PublicAccessFor(host).Intent, change) → fmt.Sprintf("%d", change)
// witness: internal/tools/subdomain.go | if action == actionDisable { → if false {
func TestRecipeFollower_NPAccessCall_AClosingAsksForAPass(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		wired      bool
		was        topology.PublicAccessIntent
		owed       bool
		action     string
		want       int
		saysHowFar bool
	}{
		{"a part closed", true, topology.PublicAccessSubdomain, false, actionDisable, 1, true},
		{"a closed part closed again", true, topology.PublicAccessNone, false, actionDisable, 1, true},
		{"a closed part opened while the recipe is owed the closing", true, topology.PublicAccessNone, true, actionEnable, 1, true},
		{"an open part opened again", true, topology.PublicAccessSubdomain, false, actionEnable, 0, false},
		{"a part with no repository in HQ", false, topology.PublicAccessSubdomain, false, actionDisable, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := pairStateDir(t)
			if err := workflow.UpdateServiceMeta(stateDir, "appdev", func(m *workflow.ServiceMeta) error {
				if tc.wired {
					m.HQ = &workflow.HQRepoRef{Repo: "appdev"}
				}
				m.SetPublicAccess("appstage", topology.PublicAccessRecord{Intent: tc.was})
				if tc.owed {
					m.OweTierAccess("appstage")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			f, passes := newFollowedPasses(t, stateDir, 0)
			var said string
			call(t, f, toolSubdomain, map[string]any{"serviceHostname": "appstage", "action": tc.action}, func() {
				if err := recordExplicitPublicAccess(stateDir, "appstage", tc.action); err != nil {
					t.Error(err)
				}
				said = accessInEnvironments(stateDir, "appstage", tc.action)
			}, false)
			if got := passes.settle(); got != tc.want || (said != "") != tc.saysHowFar {
				t.Errorf("asked for %d passes and said %q, want %d and a word %v", got, said, tc.want, tc.saysHowFar)
			}
		})
	}
}
