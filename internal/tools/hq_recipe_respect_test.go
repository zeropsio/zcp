// Tests for: tools/hq_recipe.go — zcp follows the project on its own recipe
// change and leaves other edits alone (docs/spec-mate.md §10.10).
package tools

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
)

// theMatesWords is the Mate's agent's own edit of a tier, as the kiosk's
// was: stage and production without the owner's cloud agent.
func theMatesWords(body string) string {
	return strings.Replace(body, "project:\n", "# Without the owner's cloud agent.\nproject:\n", 1)
}

// editRecipeChange is the Mate's agent's own commit on its recipe change
// number: path edited over the change's head and pushed as plain git does,
// under the robot identity zcp's own commits carry too. It answers the
// commit.
func (f *fakeHQ) editRecipeChange(number int, path string, edit func(string) string, subject string) string {
	f.t.Helper()
	branch := recipeBranch(number)
	body := f.recipeFiles(branch)[path]
	f.mu.Lock()
	defer f.mu.Unlock()
	dir := f.repoDir(f.appID, hq.RecipeRepo)
	head := f.git(f.t.Context(), dir, "rev-parse", "refs/heads/"+branch)
	tree := f.recipeTreeWith(head, path, edit(body))
	commit := f.git(f.t.Context(), dir, "-c", "user.name="+ops.DeployGitIdentity.Name, "-c", "user.email="+ops.DeployGitIdentity.Email,
		"commit-tree", tree, "-p", head, "-m", subject)
	f.git(f.t.Context(), dir, "update-ref", "refs/heads/"+branch, commit)
	f.writeRefs()
	return commit
}

// TestGroupRecipe_AChangeSomeoneElseEdited_IsNeverPushedOver is the kiosk's
// change #2 (2026-10-28): zcp proposed its own tiers anew, the Mate's agent
// pushed its own edit onto the change's branch, and every pass after pushed
// zcp's composition over it again. A recipe change whose branch holds a
// commit zcp did not write is the Mate's or a person's: a pass pushes nothing
// onto it — the project unchanged or changed since, the additive proposal or
// a tier proposed anew, a change zcp pushed before it kept any record — and
// says so, naming the change.
func TestGroupRecipe_AChangeSomeoneElseEdited_IsNeverPushedOver(t *testing.T) {
	t.Parallel()
	cache := platform.ServiceStack{ID: "svc-cache", Name: "cache", Status: platform.ReadServiceStatus("ACTIVE"),
		ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "valkey:single@7", ServiceStackTypeCategoryName: "USER"}}
	tests := []struct {
		name string
		// propose leaves the change zcp proposed open, and answers its
		// number, the tier the Mate edits and the project of the next pass.
		propose func(*hqLab) (int, string, platform.Client)
	}{
		{
			name: "the additive proposal, the project unchanged",
			propose: func(lab *hqLab) (int, string, platform.Client) {
				return lab.mustPropose(lab.mock), recipeStageTier, lab.mock
			},
		},
		{
			name: "the additive proposal, the project changed since",
			propose: func(lab *hqLab) (int, string, platform.Client) {
				return lab.mustPropose(lab.mock), recipeStageTier, recipeReconcileClient(cache)
			},
		},
		{
			name: "its own tier proposed anew",
			propose: func(lab *hqLab) (int, string, platform.Client) {
				lab.hq.landRecipeAsSquash(labMate, hq.RecipeProposalTitle, 1, recipeBeforePools(lab.t, lab, labMate))
				lab.moveLabPairOntoPool()
				return lab.mustPropose(lab.mock), recipeAgentTier, lab.mock
			},
		},
		{
			name: "a change zcp pushed before it kept a record",
			propose: func(lab *hqLab) (int, string, platform.Client) {
				lab.hq.unbornRecipe()
				lab.mustPropose(lab.mock)
				tree := lab.hq.git(lab.t.Context(), lab.hq.repoDir(labApp, hq.RecipeRepo), "rev-parse", recipeBranch(1)+"^{tree}")
				lab.hq.mergeChange(hq.RecipeRepo, 1)
				lab.hq.racedRecipeDuplicate(2, tree)
				return 2, recipeStageTier, lab.mock
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lab := newRecipeLab(t)
			number, tier, next := tt.propose(lab)
			edited := lab.hq.editRecipeChange(number, tier, theMatesWords, "recipe: stage and production without the owner's cloud agent")
			words := lab.hq.recipeFiles(recipeBranch(number))[tier]

			for pass := 1; pass <= 2; pass++ {
				outcome := lab.proposeRecipe(next)

				if head := lab.hq.recipeHead(recipeBranch(number)); head != edited {
					t.Fatalf("pass %d moved change #%d off the Mate's commit %s to %s: %+v", pass, number, edited, head, outcome)
				}
				if outcome.Committed || outcome.Created || outcome.Change != number {
					t.Errorf("pass %d: %+v, want nothing pushed and change #%d named", pass, outcome, number)
				}
				for _, want := range []string{"change #" + strconv.Itoa(number), "did not write", "pushes nothing"} {
					if !strings.Contains(outcome.Line, want) {
						t.Errorf("pass %d says %q, want it to say %q", pass, outcome.Line, want)
					}
				}
			}
			if got := lab.hq.recipeFiles(recipeBranch(number))[tier]; got != words {
				t.Errorf("the Mate's edit of %s did not stand:\n%s", tier, got)
			}
		})
	}
}

// TestGroupRecipeScaling_AChangeSomeoneElseEdited_IsNeverPushedOver: the
// agent's own scaling proposal is the Mate's change too; once its branch
// holds a commit zcp did not write, asking again pushes nothing over it and
// says why.
func TestGroupRecipeScaling_AChangeSomeoneElseEdited_IsNeverPushedOver(t *testing.T) {
	t.Parallel()
	lab := newScalingLab(t)
	if answer, text := lab.proposeScaling(scalingRecipeClient(4, 1), "search"); answer == nil || answer.Change != 2 {
		t.Fatalf("scaling proposal = %s", text)
	}
	edited := lab.hq.editRecipeChange(2, recipeProdTier, theMatesWords, "recipe: production in our own words")

	answer, text := lab.proposeScaling(scalingRecipeClient(8, 1), "search")

	if answer != nil {
		t.Errorf("asking again over the Mate's edit answered %s, want it refused", text)
	}
	if head := lab.hq.recipeHead(recipeBranch(2)); head != edited {
		t.Errorf("asking again moved change #2 off the Mate's commit %s to %s", edited, head)
	}
	for _, want := range []string{"change #2", "did not write"} {
		if !strings.Contains(text, want) {
			t.Errorf("the answer %s does not say %q", text, want)
		}
	}
}

// mustPropose is one pass of the recipe reconcile that opens the Mate's
// recipe change; it answers its number.
func (l *hqLab) mustPropose(client platform.Client) int {
	l.t.Helper()
	outcome := l.proposeRecipe(client)
	if !outcome.Created || outcome.Change == 0 {
		l.t.Fatalf("the proposal: %+v", outcome)
	}
	return outcome.Change
}

// TestGroupRecipe_PushesOnlyWhenItsCompositionChanged: a pass pushes when
// what zcp composes differs from what zcp itself last proposed on the change,
// never because the branch differs from the composition. The kiosk's
// change took zcp's composition three times over a night; an agent that puts
// its edit back each time it finds it gone would fight zcp for ever. Over
// passes the Mate's edit is never pushed over, the project unchanged or not,
// while zcp's own proposal still follows the project once it changes.
func TestGroupRecipe_PushesOnlyWhenItsCompositionChanged(t *testing.T) {
	t.Parallel()
	cache := recipeReconcileClient(platform.ServiceStack{ID: "svc-cache", Name: "cache", Status: platform.ReadServiceStatus("ACTIVE"),
		ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "valkey:single@7", ServiceStackTypeCategoryName: "USER"}})
	tests := []struct {
		name string
		// edits: the Mate puts its edit back before a pass whenever the
		// branch no longer holds it.
		edits      bool
		changed    bool // the project gains a service after the first pass
		wantPushes int
	}{
		{name: "the Mate's edit, put back whenever it is gone", edits: true},
		{name: "the Mate's edit, the project changed since", edits: true, changed: true},
		{name: "zcp's own proposal, the project unchanged"},
		{name: "zcp's own proposal, the project changed once", changed: true, wantPushes: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lab := newRecipeLab(t)
			number := lab.mustPropose(lab.mock)
			pushes := 0
			for pass := 1; pass <= 3; pass++ {
				if tt.edits && !strings.Contains(lab.hq.recipeFiles(recipeBranch(number))[recipeStageTier], "# Without the owner's cloud agent.") {
					lab.hq.editRecipeChange(number, recipeStageTier, theMatesWords, "recipe: stage without the owner's cloud agent")
				}
				var client platform.Client = lab.mock
				if tt.changed && pass > 1 {
					client = cache
				}
				before := lab.hq.recipeHead(recipeBranch(number))
				lab.proposeRecipe(client)
				if lab.hq.recipeHead(recipeBranch(number)) != before {
					pushes++
				}
			}
			if pushes != tt.wantPushes {
				t.Errorf("zcp pushed %d times over three passes, want %d", pushes, tt.wantPushes)
			}
		})
	}
}

type recipePushGit struct {
	checkLogDoer
	said string
}

func (g recipePushGit) RunGit(ctx context.Context, dir string, env []string, in io.Reader, args []string) ([]byte, []byte, error) {
	if args[0] == "push" {
		return nil, []byte(g.said), checkLogGitExitError(1)
	}
	return g.checkLogDoer.RunGit(ctx, dir, env, in, args)
}

// witness: internal/tools/hq_recipe.go | topology.HQPushStopped(err.Error()) → topology.HQPushStopped("")
func TestGroupRecipe_RPPushStop_ARefusedPushSaysWhyAndWhatToChange(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		said, why, way string
	}{
		{"fatal: the requested URL returned error: 413", "HTTP 413", "push the older commits"},
		{"fatal: the remote end hung up unexpectedly", "git push: fatal: the remote end hung up unexpectedly", ""},
	} {
		client, err := hq.Open(recipePushGit{said: tt.said}, hq.Identity{Origin: "https://hq.example", OrgID: "org", ProjectID: "p1", Key: "unit-key"})
		if err != nil {
			t.Fatal(err)
		}
		scratch, err := client.OpenScratch(t.Context(), "app", hq.RecipeRepo)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(scratch.Close)
		open := &hq.MateChange{Number: 7, Branch: "draft", Title: "tiers"}
		_, err = writeRecipeChange(t.Context(), groupRecipeComposition{scratch: scratch}, open, open.Title, "tiers", recipeTierBodies(nil))
		if !errors.Is(err, checkLogGitExitError(1)) || !strings.Contains(err.Error(), "change #7") || !strings.Contains(err.Error(), tt.why) {
			t.Fatalf("push with %q returned %v", tt.said, err)
		}
		if tt.way != "" && (!strings.Contains(err.Error(), tt.way) || strings.Contains(err.Error(), tt.said) || platform.ClassOf(err) != platform.ClassRefused) {
			t.Errorf("want the remedy for a refused push, got %v", err)
		}
	}
}

// witness: internal/tools/hq_recipe_respect.go | return held == pushed || held == tree, nil → return held == pushed, nil
func TestGroupRecipe_RPLostPush_TheOpenChangeStillFollowsTheProject(t *testing.T) {
	t.Parallel()
	lab := newRecipeLab(t)
	number := lab.mustPropose(lab.mock)
	branch := recipeBranch(number)
	old, ok := readRecipePushed(lab.stateDir, labApp, number)
	if !ok {
		t.Fatalf("no record of the first push to change #%d", number)
	}

	client := recipeReconcileClient(cacheService)
	if update := lab.proposeRecipe(client); !update.Committed || update.Change != number {
		t.Fatalf("adding the cache did not update change #%d: %+v", number, update)
	}
	head := lab.hq.recipeHead(branch)
	tree := lab.hq.recipeHead(head + "^{tree}")
	// HQ accepted the push, but zcp lost the answer before recording it.
	writeRecipePushed(lab.stateDir, labApp, number, old, true)
	if got, ok := readRecipePushed(lab.stateDir, labApp, number); !ok || got != old || got == tree {
		t.Fatalf("change #%d has record %q, want the earlier tree %q", number, got, old)
	}

	again := lab.proposeRecipe(client)
	if again.Committed || again.Change != number || strings.Contains(again.Line, "did not write") {
		t.Errorf("the next pass should recognise change #%d without pushing again: %+v", number, again)
	}
	if got := lab.hq.recipeHead(branch); got != head {
		t.Errorf("the next pass moved change #%d from %s to %s", number, head, got)
	}
	if record, ok := readRecipePushedRecord(lab.stateDir, labApp, number); !ok || record.Tree != tree || !record.Landing {
		t.Errorf("change #%d has record %+v, want tree %s with its landing pending", number, record, tree)
	}

	next := lab.proposeRecipe(recipeReconcileClient(cacheService, searchService))
	if !next.Committed || next.Change != number || lab.hq.recipeHead(branch) == head {
		t.Errorf("adding search did not update change #%d: %+v", number, next)
	}
}
