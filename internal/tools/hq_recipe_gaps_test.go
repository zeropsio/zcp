package tools

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/recipe"
	"github.com/zeropsio/zcp/internal/runtime"
)

// mailGap is a read of a mail catcher tier's runtime makes and the tier lacks.
func mailGap(tier, runtime string) recipe.Gap {
	return recipe.Gap{Path: hq.RecipeTierPaths[tier], Title: tierTitle(hq.RecipeTierPaths[tier]), Runtime: runtime, Service: "mailpit",
		Read: "runtime \"" + runtime + "\" builds setup \"prod\", whose run.envVariables.MAIL_URL names \"mailpit\"", TestMail: true}
}

// witness: internal/tools/pooled_draft.go | recipeGapWords(t.gaps, t.main)) → recipeGapWords(nil, t.main))
// witness: internal/tools/hq_recipe_gaps.go | if bundle.TierListsService(standing[gap.Path], gap.Service) { → if false {
// witness: internal/tools/hq_recipe_parts.go | if why := t.lacks(file.Path, edited, added); why != "" { → if why := t.lacks(file.Path, edited, added); false && why != "" {
func TestPlanNewPart_NPGaps_AnotherPartsReadStopsNoPlanAndIsNamed(t *testing.T) {
	t.Parallel()
	lab := newNewPartLab(t, true)
	lab.leaseBranch("add-site")
	gaps := []recipe.Gap{mailGap(hq.RecipeTierProduction, "apistage")}
	lab.birth.composeDraft = func(ctx context.Context, draft []bundle.GroupRuntime) (draftComposition, error) {
		composed, err := composeNewPartTiers(ctx, draft)
		stage := mailGap(hq.RecipeTierStage, "apistage")
		stage.Service = "db"
		// Main's Stage lists db, so that read is none there.
		composed.gaps = []recipe.Gap{gaps[0], stage}
		return composed, err
	}
	if err := lab.plan(); err != nil {
		t.Fatalf("plan: %v", err)
	}
	production := lab.fileAt(hq.RecipeRepo, "refs/heads/add-site", hq.RecipeTierPaths[hq.RecipeTierProduction])
	if !strings.Contains(production, "sitestage") {
		t.Errorf("another part's read keeps the new part out of production:\n%s", production)
	}
	said := lab.birth.draft.words()
	if !strings.Contains(said, gaps[0].Read) || !strings.Contains(said, bundle.TestMailWords) || strings.Contains(said, "Stage, runtime") {
		t.Errorf("the plan's answer = %q, want production's read alone and what belongs in the mail catcher's place", said)
	}

	own := newNewPartLab(t, true)
	own.leaseBranch("add-site")
	gaps[0] = mailGap(hq.RecipeTierProduction, "sitestage")
	own.birth.composeDraft = lab.birth.composeDraft
	if err := own.plan(); err != nil {
		t.Fatalf("plan: %v", err)
	}
	if production := own.fileAt(hq.RecipeRepo, "refs/heads/add-site", hq.RecipeTierPaths[hq.RecipeTierProduction]); strings.Contains(production, "sitestage") {
		t.Errorf("a new part reading what production lacks went into it:\n%s", production)
	}
	if said := own.birth.draft.words(); !strings.Contains(said, "sitestage reads \"mailpit\", which it does not run") {
		t.Errorf("the plan's answer = %q, want the part left out of production named with why", said)
	}
}

// witness: internal/tools/hq_recipe.go | inputs.NameGaps = handOver != nil || draft != nil → inputs.NameGaps = draft != nil
// witness: internal/tools/hq_recipe.go | inputs.NameGaps = handOver != nil || draft != nil → inputs.NameGaps = handOver != nil
// witness: internal/tools/hq_recipe_gaps.go | = cmp.Or(files[repo], r.ZeropsYAMLBody) → = cmp.Or(files[repo][:0], r.ZeropsYAMLBody)
func TestDraftValues_DVGaps_TheChangeThatAddsTheReadNamesIt(t *testing.T) {
	t.Parallel()
	requireGitForLab(t)
	for name, tt := range map[string]struct {
		main, draft string
		named       bool
	}{
		"the change adds the read":      {closureFixed, closureReadsMail, true},
		"the change takes the read out": {closureReadsMail, closureFixed, false},
		"main reads it already":         {closureReadsMail, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lab := newClosureLab(t)
			lab.hq.seed(hq.RecipeRepo)
			lab.hq.landOnMain("appdev", map[string]string{"zerops.yaml": closureFixed})
			if outcome := lab.proposeRecipe(lab.mock); outcome.Change != 1 {
				t.Fatalf("the first recipe was not proposed: %+v", outcome)
			}
			lab.hq.mergeChange(hq.RecipeRepo, 1)
			lab.hq.landOnMain("appdev", map[string]string{"zerops.yaml": tt.main, "seen.txt": name})
			if out, err := lab.devGit().ExecSSH(t.Context(), "appdev", "cd /var/www && git pull -q --ff-only origin main"); err != nil {
				t.Fatalf("follow main: %v\n%s", err, out)
			}
			files := map[string]string{"words.js": "words()\n"}
			if tt.draft != "" {
				files["zerops.yaml"] = tt.draft
			}
			lab.pushBranch("words", files)
			if _, text, isError := lab.openChangeFrom("words", "Send the words"); isError {
				t.Fatal(text)
			}
			said := lab.handOverWith(lab.mock).Message
			if got := strings.Contains(said, "in Small Production, runtime \"app\" builds setup \"prod\", whose run.envVariables.MAIL_URL names \"mailpit\"") && strings.Contains(said, bundle.TestMailWords); got != tt.named {
				t.Errorf("the hand-over names the read: %v, want %v:\n%s", got, tt.named, said)
			}
			if strings.Contains(said, "could not read or write") {
				t.Errorf("the read stops the hand-over's values:\n%s", said)
			}

			// A plan's composition beside main as it is composes too.
			if comp, outcome, ok := composeGroupRecipePass(t.Context(), lab.mock, lab.hq.client(), lab.rt, lab.stateDir, lab.schemas, false, nil, []bundle.GroupRuntime{}); !ok {
				t.Errorf("a plan's composition is refused: %+v", outcome)
			} else {
				comp.close()
			}
		})
	}
}

// witness: internal/tools/app_propose.go | result.Note += gaps + → result.Note += gaps[:0] +
// witness: internal/tools/hq_recipe_gaps.go | kept.Suggestion += note → _ = note
// witness: internal/tools/hq_recipe_gaps.go | return !strings.HasPrefix(step, recipeHeldBackStep) && !strings.Contains(step, bundle.ClosureRefusal) → return false
func TestAppPropose_RPGapsAtRelease_ReleaseAndPutLiveNameWhatProductionLacks(t *testing.T) {
	// non-parallel: the Mate's identity is the process environment.
	refusal := &bundle.TierClosureError{Recipe: "shop", Reads: []string{mailGap(hq.RecipeTierProduction, "app").Read}, TestMail: true}
	const other = "a step of something else"
	for name, tt := range map[string]struct {
		facts, offer string
		refused      bool
	}{
		"a release waits":   {offer: `{"releaseOffer":{"head":"4444444444444444444444444444444444444444","suggestion":"v1.4.0"}}`},
		"no production yet": {facts: `,"mates":1,"production":null`, offer: "{}", refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			stateDir := t.TempDir()
			writeRecipeRecord(stateDir, recipeRequiredRecord{Required: []string{other, recipeClosureStep(refusal, nil)}})
			fake := httptest.NewServer(hqtest.StateRoute(`{"rev":1,"projectId":"P_MATE","appId":"a1","appName":"Tea Shop"`+tt.facts+`,"repos":[],"changes":[],"chief":null}`, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/mate/recipe/production" {
					_, _ = w.Write([]byte(`{"state":"absent"}`))
					return
				}
				_, _ = w.Write([]byte(tt.offer))
			})))
			defer fake.Close()
			t.Setenv("HOME", t.TempDir())
			hqtest.Link(t, fake.URL, "P_MATE", "good")
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
			RegisterAppPropose(srv, fake.Client(), "P_MATE", runtime.Info{InContainer: true, MateEnabled: true}, stateDir)
			result := callTool(t, srv, "zerops_propose_release", map[string]any{"reason": "The changes are merged"})
			said := result.Content[0].(*mcp.TextContent).Text
			if result.IsError != tt.refused || tt.refused && !strings.Contains(said, ops.FirstRelease) {
				t.Fatalf("error=%v: %s", result.IsError, said)
			}
			if !strings.Contains(said, "MAIL_URL") || !strings.Contains(said, bundle.TestMailWords) || strings.Contains(said, other) {
				t.Errorf("the answer = %s, want the read production lacks named, what belongs there, and no other step", said)
			}
		})
	}
}
