// Tests for: tools/hq_recipe_front_door.go, end to end over real git (skipped
// under -short): the application's front door,
// the part people open, named at the agent's word as front-door.yaml on
// main of the recipe repository, against a fake HQ that serves real git
// (hq_lab_test.go).
package tools

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
)

// labPart is another part of the app as a person adds it to a group tier: a
// runtime built from its own repository in HQ with a setup, public where a
// tier opens it to the internet.
func labPart(host string, public bool) string {
	part := "  - hostname: " + host + "\n    type: nodejs@22\n    buildFromGit: https://hq.example.invalid/git/org-1/app-1/" + host + ".git\n    zeropsSetup: prod\n"
	if public {
		part += "    enableSubdomainAccess: true\n"
	}
	return part
}

// landTiers is the Mate's own recipe change titled title, edit applied to
// both group tiers on main, merged.
func (l *hqLab) landTiers(title string, edit func(string) string) {
	l.t.Helper()
	main := l.hq.recipeFiles("main")
	edits := map[string]string{}
	for _, path := range recipeGroupTierPaths() {
		edits[path] = edit(main[path])
	}
	l.hq.mergeChange(hq.RecipeRepo, l.hq.handOver(hq.RecipeRepo, title, "", edits))
}

// landPart is the Mate's own recipe change adding host to both group tiers
// on main, public or not, merged.
func (l *hqLab) landPart(host string, public bool) {
	l.t.Helper()
	l.landTiers("Add "+host+" to the app's environments", func(body string) string {
		return strings.TrimRight(body, "\n") + "\n" + labPart(host, public)
	})
}

// The lab apps a front door names a part of: the pair's part alone, beside
// a worker, or beside a second public part.
const (
	labOnePart = iota
	labWithWorker
	labTwoPublic
)

// newFrontDoorLab is the recipe lab whose group's first recipe landed on
// main — its Stage and Small Production run the pair's part as `app` — and,
// past labOnePart, whose group tiers open `app` to the internet and run a
// second part, `api`, beside it: a worker, or public.
func newFrontDoorLab(t *testing.T, app int) *hqLab {
	t.Helper()
	requireGitForLab(t)
	lab := newRecipeLab(t)
	lab.hq.seed(hq.RecipeRepo)
	if outcome := lab.proposeRecipe(lab.mock); outcome.Change != 1 {
		t.Fatalf("the first recipe was not proposed: %+v", outcome)
	}
	lab.hq.mergeChange(hq.RecipeRepo, 1)
	if app != labOnePart {
		main := lab.hq.recipeFiles("main")
		edits := map[string]string{}
		for _, path := range recipeGroupTierPaths() {
			body := strings.Replace(main[path], "  - hostname: app\n", "  - hostname: app\n    enableSubdomainAccess: true\n", 1)
			body = strings.TrimRight(body, "\n") + "\n" + labPart("api", app == labTwoPublic)
			if got := len(bundle.HeldRuntimes(body)); got != 2 {
				t.Fatalf("%s holds %d runtimes with api added, want 2:\n%s", path, got, body)
			}
			edits[path] = body
		}
		lab.hq.landOnMain(hq.RecipeRepo, edits)
	}
	lab.snapshotMate(t.Context())
	return lab
}

type hqFrontDoorAnswer struct {
	FrontDoor string `json:"frontDoor"`
	Change    int    `json:"change"`
	Branch    string `json:"branch"`
	Message   string `json:"message"`
}

// proposeFrontDoor is the agent's group-recipe frontDoor=host over the lab:
// its answer, or nil and the refusal's text.
func (l *hqLab) proposeFrontDoor(host string) (*hqFrontDoorAnswer, string) {
	l.t.Helper()
	l.snapshotMate(l.t.Context())
	result, _, _ := handleGroupRecipeFrontDoor(l.t.Context(), l.mock, l.hq.srv.Client(), l.rt, l.stateDir, host, l.schemas)
	l.snapshotMate(l.t.Context())
	text := getTextContent(l.t, result)
	if result.IsError {
		return nil, text
	}
	var answer hqFrontDoorAnswer
	if err := json.Unmarshal([]byte(text), &answer); err != nil {
		l.t.Fatalf("parse: %v\n%s", err, text)
	}
	return &answer, text
}

// TestGroupRecipeFrontDoor_RPDoorPropose_ProposesTheFileOverMain: the agent
// names the front door by its Mate's stage, and the Mate's change writes
// front-door.yaml naming the part as the group tiers name it, over main,
// and nothing else; over a file a person wrote, only its hostname line.
// witness: internal/tools/hq_recipe_front_door.go | file, err := frontDoorFile(held, name) → file, err := frontDoorFile(held, host)
func TestGroupRecipeFrontDoor_RPDoorPropose_ProposesTheFileOverMain(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	lab := newFrontDoorLab(t, labTwoPublic)
	main := lab.hq.recipeFiles("main")

	answer, text := lab.proposeFrontDoor("appstage")
	if answer == nil || answer.FrontDoor != "app" || answer.Change != 2 || answer.Branch != recipeBranch(2) {
		t.Fatalf("front door proposal = %s, want change #2 naming app", text)
	}
	if want := "Mate: app as the front door"; lab.hq.changeIn(hq.RecipeRepo, 2).Title != want {
		t.Errorf("change #2 title = %q, want %q", lab.hq.changeIn(hq.RecipeRepo, 2).Title, want)
	}
	proposed := lab.hq.recipeFiles(recipeBranch(2))
	if got, want := proposed[hq.RecipeFrontDoorPath], "# The part people open: Mate names its address wherever it names the application's.\nhostname: app\n"; got != want {
		t.Errorf("front-door.yaml = %q, want %q", got, want)
	}
	delete(proposed, hq.RecipeFrontDoorPath)
	if !maps.Equal(proposed, main) {
		t.Errorf("the proposal changes more than front-door.yaml: %v", added(main, proposed))
	}
	kept := newFrontDoorLab(t, labTwoPublic)
	kept.hq.landOnMain(hq.RecipeRepo, map[string]string{hq.RecipeFrontDoorPath: "# a person's own words\nhostname: api\nnote: kept\n"})
	kept.hq.nameFrontDoor("api")
	if answer, text := kept.proposeFrontDoor("appstage"); answer == nil || answer.Change != 2 {
		t.Fatalf("front door proposal over a person's file = %s, want change #2", text)
	}
	if got, want := kept.hq.recipeFiles(recipeBranch(2))[hq.RecipeFrontDoorPath], "# a person's own words\nhostname: app\nnote: kept\n"; got != want {
		t.Errorf("front-door.yaml over a person's file = %q, want %q", got, want)
	}
}

// TestGroupRecipeFrontDoor_RPDoorRefused_RefusesAHostNoGroupTierCarries: a
// host the group tiers on main run no runtime of — a managed service, the
// Mate's dev half, a name nobody gave — is refused naming the runtimes they
// run, and so is any host while main carries neither group tier; nothing is
// proposed.
// witness: internal/tools/hq_recipe_front_door.go | 	if verdict.refusal != "" { → 	if false {
func TestGroupRecipeFrontDoor_RPDoorRefused_RefusesAHostNoGroupTierCarries(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	lab := newFrontDoorLab(t, labTwoPublic)
	for _, host := range []string{"db", "appdev", "shop"} {
		answer, text := lab.proposeFrontDoor(host)
		if answer != nil || !strings.Contains(text, "run no "+host) || !strings.Contains(text, "app, api") {
			t.Errorf("frontDoor=%s = %s, want it refused naming the runtimes app, api", host, text)
		}
	}
	if lab.hq.changeIn(hq.RecipeRepo, 2) != nil {
		t.Error("a refused front door opened a change")
	}

	unborn := newRecipeLab(t)
	unborn.hq.unbornRecipe()
	if answer, text := unborn.proposeFrontDoor("appstage"); answer != nil || !strings.Contains(text, "neither a Stage nor a Small Production tier") {
		t.Errorf("frontDoor before any tier landed = %s, want it refused", text)
	}
}

// TestGroupRecipeFrontDoor_RPDoorAlready_AlreadyNamedProposesNothing: a front
// door main already names is answered so, and nothing is opened or pushed.
// witness: internal/tools/hq_recipe_front_door.go | 	if verdict.already { → 	if false {
func TestGroupRecipeFrontDoor_RPDoorAlready_AlreadyNamedProposesNothing(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	lab := newFrontDoorLab(t, labTwoPublic)
	lab.hq.landOnMain(hq.RecipeRepo, map[string]string{hq.RecipeFrontDoorPath: "# a person's own words\nhostname: app\nnote: kept\n"})
	lab.hq.nameFrontDoor("app")
	answer, text := lab.proposeFrontDoor("app")
	if answer == nil || answer.Change != 0 || !strings.Contains(answer.Message, "already the application's front door") {
		t.Fatalf("frontDoor=app over main naming app = %s, want nothing proposed", text)
	}
	if lab.hq.changeIn(hq.RecipeRepo, 2) != nil {
		t.Error("a front door main already names opened a change")
	}
}

// TestGroupRecipePass_RPDoorPass_SeveralPublicPartsNoFrontDoorTellsTheAgent: a
// recipe pass whose group tiers open several parts to the internet while the
// front door HQ read is none of their runtimes — none, or one naming a part
// they no longer run — says the call; a front door they run, a storefront
// beside a worker, an app of one part, and a pass while the Mate's own front
// door proposal is open, are told nothing.
// witness: internal/tools/hq_recipe.go | 	steer, err = recipeFrontDoorSteer(ctx, comp) → 	steer, err = "", nil
func TestGroupRecipePass_RPDoorPass_SeveralPublicPartsNoFrontDoorTellsTheAgent(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	call := `frontDoor="<part>"`
	tests := []struct {
		name  string
		app   int
		named string
		steer bool
	}{
		{name: "one part", app: labOnePart},
		{name: "a storefront beside a worker", app: labWithWorker},
		{name: "two public parts, no front door", app: labTwoPublic, steer: true},
		{name: "two public parts, front door named", app: labTwoPublic, named: "app"},
		{name: "two public parts, front door gone", app: labTwoPublic, named: "shop", steer: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lab := newFrontDoorLab(t, tt.app)
			lab.hq.nameFrontDoor(tt.named)
			if line := lab.proposeRecipe(lab.mock).Line; strings.Contains(line, call) != tt.steer {
				t.Errorf("pass line = %q, want the call said: %t", line, tt.steer)
			}
		})
	}
}

// TestGroupRecipePass_RPDoorOpen_NoSteerWhileItsProposalIsOpen: once the
// Mate proposed a front door, its passes say no call until the change
// settles, since the proposal already names one.
// witness: internal/tools/hq_recipe.go | 		return recipeWithNewParts(ctx, comp, outcome) → 		outcome = recipeWithNewParts(ctx, comp, outcome)
func TestGroupRecipePass_RPDoorOpen_NoSteerWhileItsProposalIsOpen(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	lab := newFrontDoorLab(t, labTwoPublic)
	if answer, text := lab.proposeFrontDoor("appstage"); answer == nil || answer.Change != 2 {
		t.Fatalf("front door proposal = %s, want change #2", text)
	}
	if line := lab.proposeRecipe(lab.mock).Line; strings.Contains(line, `frontDoor="<part>"`) {
		t.Errorf("pass line with the front door proposal open = %q, want no call", line)
	}
}

// turnDownFrontDoor is the Mate proposing app as the front door and a person
// turning it down: closing the change unmerged, or, once merged, taking the
// file away so that HQ reads none.
func (l *hqLab) turnDownFrontDoor(how string) {
	l.t.Helper()
	answer, text := l.proposeFrontDoor("appstage")
	if answer == nil || answer.Change == 0 {
		l.t.Fatalf("front door proposal = %s, want a change", text)
	}
	if how == "closed unmerged" {
		l.hq.closeChange(hq.RecipeRepo, answer.Change)
		return
	}
	l.hq.mergeChange(hq.RecipeRepo, answer.Change)
	l.hq.nameFrontDoor("")
}

// TestGroupRecipePass_RPDoorDeclined_NoSteerOnceAPersonTurnedItDown: a
// person who closed the Mate's front door proposal unmerged, or took away
// the front door it merged, is not asked again by the passes after, nor
// once a later recipe change of the Mate adds a part the tiers open to
// nobody.
// witness: internal/tools/hq_recipe_front_door.go | 	if line == "" || recipeFrontDoorDeclined(ctx, comp.scratch, comp.main, comp.state, named, public) { → 	if line == "" {
func TestGroupRecipePass_RPDoorDeclined_NoSteerOnceAPersonTurnedItDown(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	for _, how := range []string{"closed unmerged", "taken off main"} {
		for _, worker := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, a worker landed after: %t", how, worker), func(t *testing.T) {
				t.Parallel()
				lab := newFrontDoorLab(t, labTwoPublic)
				lab.turnDownFrontDoor(how)
				if worker {
					lab.landPart("worker", false)
				}
				if line := lab.proposeRecipe(lab.mock).Line; strings.Contains(line, `frontDoor="<part>"`) {
					t.Errorf("pass line after the front door was %s = %q, want no call", how, line)
				}
			})
		}
	}
}

// TestGroupRecipePass_RPDoorAgain_ANewPublicPartTellsTheAgentAgain: once a person
// turned the front door down, a later recipe change that opens another
// part to the internet asks which part people open again, naming it.
// witness: internal/tools/hq_recipe_front_door.go | 	return !slices.ContainsFunc(public, func(part string) bool { return !slices.Contains(then, part) }) → 	return then != nil
func TestGroupRecipePass_RPDoorAgain_ANewPublicPartTellsTheAgentAgain(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	for _, how := range []string{"closed unmerged", "taken off main"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			lab := newFrontDoorLab(t, labTwoPublic)
			lab.turnDownFrontDoor(how)
			lab.landPart("admin", true)
			if line := lab.proposeRecipe(lab.mock).Line; !strings.Contains(line, `frontDoor="<part>"`) || !strings.Contains(line, "admin") {
				t.Errorf("pass line after a public part landed = %q, want the call over admin among the parts", line)
			}
		})
	}
}

// TestGroupRecipePass_RPDoorNarrowed_APartMadePrivateKeepsTheNo: a person's
// no over three public parts still holds once a later recipe change of the
// Mate opens one of them to nobody, since no part is public that was not.
// witness: internal/tools/hq_recipe_front_door.go | 	return !slices.ContainsFunc(public, func(part string) bool { return !slices.Contains(then, part) }) → 	return len(public) == len(then)
func TestGroupRecipePass_RPDoorNarrowed_APartMadePrivateKeepsTheNo(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	for _, how := range []string{"closed unmerged", "taken off main"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			lab := newFrontDoorLab(t, labTwoPublic)
			lab.landPart("admin", true)
			lab.turnDownFrontDoor(how)
			lab.landTiers("Update admin in the app's environments", func(body string) string {
				return strings.Replace(body, labPart("admin", true), labPart("admin", false), 1)
			})
			if line := lab.proposeRecipe(lab.mock).Line; strings.Contains(line, `frontDoor="<part>"`) {
				t.Errorf("pass line after admin was made private = %q, want no call", line)
			}
		})
	}
}
