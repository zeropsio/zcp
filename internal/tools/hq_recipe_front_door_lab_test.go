// Tests for: tools/hq_recipe_front_door.go, end to end over real git (skipped
// under -short): the application's front door,
// the part people open, named at the agent's word as front-door.yaml on
// main of the recipe repository, against a fake HQ that serves real git
// (hq_lab_test.go).
package tools

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
)

// apiRuntime is a second part of the app as a person adds it to a group
// tier: a runtime built from its own repository in HQ with a setup.
const apiRuntime = "  - hostname: api\n    type: nodejs@22\n    buildFromGit: https://hq.example.invalid/git/org-1/app-1/api.git\n    zeropsSetup: prod\n"

// newFrontDoorLab is the recipe lab whose group's first recipe landed on
// main — its Stage and Small Production run the pair's part as `app` — and,
// with parts, whose group tiers run a second part, `api`, beside it.
func newFrontDoorLab(t *testing.T, parts bool) *hqLab {
	t.Helper()
	requireGitForLab(t)
	lab := newRecipeLab(t)
	lab.hq.seed(hq.RecipeRepo)
	if outcome := lab.proposeRecipe(lab.mock); outcome.Change != 1 {
		t.Fatalf("the first recipe was not proposed: %+v", outcome)
	}
	lab.hq.mergeChange(hq.RecipeRepo, 1)
	if parts {
		main := lab.hq.recipeFiles("main")
		edits := map[string]string{}
		for _, path := range recipeGroupTierPaths() {
			body := strings.TrimRight(main[path], "\n") + "\n" + apiRuntime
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
// and nothing else.
// witness: internal/tools/hq_recipe_front_door.go | return map[string]string{hq.RecipeFrontDoorPath: hq.RecipeFrontDoor(name)}, nil → return map[string]string{hq.RecipeFrontDoorPath: hq.RecipeFrontDoor(host)}, nil
func TestGroupRecipeFrontDoor_RPDoorPropose_ProposesTheFileOverMain(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	lab := newFrontDoorLab(t, true)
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
	lab := newFrontDoorLab(t, true)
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
	lab := newFrontDoorLab(t, true)
	lab.hq.landOnMain(hq.RecipeRepo, map[string]string{hq.RecipeFrontDoorPath: "# a person's own words\nhostname: app\nnote: kept\n"})
	answer, text := lab.proposeFrontDoor("app")
	if answer == nil || answer.Change != 0 || !strings.Contains(answer.Message, "already the application's front door") {
		t.Fatalf("frontDoor=app over main naming app = %s, want nothing proposed", text)
	}
	if lab.hq.changeIn(hq.RecipeRepo, 2) != nil {
		t.Error("a front door main already names opened a change")
	}
}

// TestGroupRecipePass_RPDoorPass_SeveralRuntimesNoFrontDoorSaysTheCall: a
// recipe pass whose group tiers run several parts while main names none of
// them as the front door — no file, or one naming a part they no longer
// run — says so with the call; a front door they run, and an app of one
// part, are told nothing.
// witness: internal/tools/hq_recipe.go | 	steer, err = recipeFrontDoorSteer(ctx, comp) → 	steer, err = "", nil
func TestGroupRecipePass_RPDoorPass_SeveralRuntimesNoFrontDoorSaysTheCall(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	call := `frontDoor="<hostname>"`
	tests := []struct {
		name  string
		parts bool
		file  string
		want  []string
	}{
		{name: "one part", parts: false},
		{name: "several parts, no front door", parts: true, want: []string{"names no front door", "(app, api)", "ask the person", call}},
		{name: "several parts, front door named", parts: true, file: "hostname: app\n"},
		{name: "several parts, front door gone", parts: true, file: "hostname: shop\n", want: []string{"shop, is no part", "(app, api)", call}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lab := newFrontDoorLab(t, tt.parts)
			if tt.file != "" {
				lab.hq.landOnMain(hq.RecipeRepo, map[string]string{hq.RecipeFrontDoorPath: tt.file})
			}
			line := lab.proposeRecipe(lab.mock).Line
			if len(tt.want) == 0 && strings.Contains(line, "front door") {
				t.Errorf("pass line = %q, want nothing of a front door", line)
			}
			for _, w := range tt.want {
				if !strings.Contains(line, w) {
					t.Errorf("pass line = %q, want it to carry %q", line, w)
				}
			}
		})
	}
}
