// Tests for: tools/hq_recipe_judged.go — a Mate's HQ pass answers what Core
// judged of the Mate's own import-files change, by HQ's next move on it: in
// conflict with main, it is composed again from main; a refusal HQ names the
// Mate's is named for the agent; one Core still judges is worth no words;
// refused for anything else, a person takes it, and the pass says so
// (docs/spec-mate.md §10.10, the group's recipe).
package tools

import (
	"strconv"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
)

// judgedRecipeLab is the recipe lab with the Mate's import-files change open
// as change #1 in the recipe repository, and main then moved by a sibling's
// tier landing first.
func judgedRecipeLab(t *testing.T) *hqLab {
	t.Helper()
	lab := newRecipeLab(t)
	lab.hq.seed(hq.RecipeRepo)
	if outcome := lab.proposeRecipe(lab.mock); !outcome.Created || outcome.Change != 1 {
		t.Fatalf("outcome = %+v", outcome)
	}
	lab.hq.landOnMain(hq.RecipeRepo, map[string]string{"3 — Stage/import.yaml": "project:\n  name: sibling stage\nservices:\n  - hostname: app\n    zeropsSetup: prod\n"})
	return lab
}

// judge is Core's verdict on the recipe repository's change number: how it
// merges with main now, its refusal to land it ("" for none), and HQ's next
// move on it (nil for none).
func (f *fakeHQ) judge(number int, mergeability, verdict string, next *hq.ChangeNext) {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	change := f.find(f.appID, hq.RecipeRepo, number, hq.ChangeOpen)
	if change == nil {
		f.t.Fatalf("no open change #%d in the recipe repository", number)
	}
	change.Mergeability = mergeability
	f.verdicts[hq.RecipeRepo+"#"+strconv.Itoa(number)] = verdict
	f.nexts[hq.RecipeRepo+"#"+strconv.Itoa(number)] = next
}

// TestHQPass_RecipeChangeJudged: the pass reads HQ's next move on the Mate's
// own import-files change. In conflict with main — a sibling's tier landed
// first (next: the Mate's merge-main) — the recipe reconcile runs again: the
// branch takes main in, so Core lands it or closes it as empty. A refusal HQ
// names the Mate's to repair (next: the Mate's describe) is named for the agent, never pushed. One Core
// still judges (wait-core) is worth no words and no push, except refused
// validation unavailable, which Core reads again: it waits for HQ, never
// named a person's. Refused with no next move, nobody may merge it, and the
// pass says so. Refused for anything else (recipe_changes_environments) it is a
// person's: never pushed again, named in the pass's report. Clean and
// unrefused, the change is left as it is.
// witness: internal/tools/hq_recipe_judged.go | case open.Next.Mates(hq.NextDescribe): → case false:
// witness: internal/tools/hq_recipe_judged.go | case open.Next.Waits(hq.NextReview): → case false:
// witness: internal/tools/hq_recipe_judged.go | case recipe.Mergeability == hq.MergeConflict || open.Next.Mates(hq.NextMergeMain): → case recipe.Mergeability == hq.MergeConflict:
func TestHQPass_RecipeChangeJudged(t *testing.T) {
	requireGitForLab(t)
	t.Parallel()
	waitCore := &hq.ChangeNext{Move: hq.NextWaitCore}
	tests := []struct {
		name         string
		mergeability string
		verdict      string
		next         *hq.ChangeNext
		wantPushes   int
		wantMain     bool
		wantLine     []string
		wantAgain    []string
		wantNot      []string
	}{
		{name: "conflict", mergeability: hq.MergeConflict, next: &hq.ChangeNext{Who: hq.NextWho{Mate: true, Group: "mate"}, Move: hq.NextMergeMain}, wantPushes: 1, wantMain: true,
			wantLine: []string{"change #1", "conflict", "main"}},
		{name: "only Core read the clash", mergeability: hq.MergeClean, verdict: "conflict", next: &hq.ChangeNext{Who: hq.NextWho{Mate: true, Group: "mate"}, Move: hq.NextMergeMain}, wantPushes: 1, wantMain: true,
			wantLine: []string{"change #1", "conflict", "main"}},
		{name: "recipe_setup_not_on_main", mergeability: hq.MergeClean, verdict: "recipe_setup_not_on_main", next: &hq.ChangeNext{Move: hq.NextWaitSetup},
			wantLine: []string{"setup change #1", "lands it by itself", "a person closes this change"}, wantAgain: []string{"setup change #1"}},
		{name: "clean", mergeability: hq.MergeClean, next: waitCore},
		{name: "files_past_bound", mergeability: hq.MergeClean, verdict: "files_past_bound", next: &hq.ChangeNext{Who: hq.NextWho{Mate: true, Group: "mate"}, Move: hq.NextDescribe},
			wantLine: []string{"change #1", "files_past_bound", "HQ asks this Mate to repair it on its branch", "push the repair there: HQ judges it on that push and takes no hand-over"}, wantAgain: []string{"files_past_bound"},
			wantNot: []string{"a person", "describe"}},
		{name: "recipe_validation_unavailable", mergeability: hq.MergeClean, verdict: "recipe_validation_unavailable", next: waitCore,
			wantLine: []string{"HQ has not judged the setup change #1", "recipe_validation_unavailable", "it waits for HQ"}, wantAgain: []string{"it waits for HQ"},
			wantNot: []string{"a person"}},
		{name: "nobody may merge it", mergeability: hq.MergeClean, verdict: "recipe_changes_environments", next: &hq.ChangeNext{Move: hq.NextReview},
			wantLine: []string{"setup change #1", "recipe_changes_environments", "HQ names nobody who may merge it"}, wantAgain: []string{"nobody who may merge it"},
			wantNot: []string{"waits for HQ"}},
		{name: "recipe_changes_environments", mergeability: hq.MergeClean, verdict: "recipe_changes_environments", next: &hq.ChangeNext{Who: hq.NextWho{People: []string{"alice"}}, Move: "merge"},
			wantLine:  []string{"change #1", "recipe_changes_environments", "how Stage or Production is built", "a person with production rights", "on the project's page", "under its title"},
			wantAgain: []string{"recipe_changes_environments", "on the project's page"},
			wantNot:   []string{"in Review", "press Merge", "in HQ"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lab := judgedRecipeLab(t)
			lab.hq.judge(1, tt.mergeability, tt.verdict, tt.next)
			before := lab.hq.recipeHead(recipeBranch(1))

			report := lab.passReport()
			after := lab.hq.recipeHead(recipeBranch(1))
			again := lab.passReport()
			last := lab.hq.recipeHead(recipeBranch(1))

			pushes := 0
			if after != before {
				pushes++
			}
			if last != after {
				pushes++
			}
			if pushes != tt.wantPushes {
				t.Errorf("pushes = %d, want %d:\n%s\n---\n%s", pushes, tt.wantPushes, report, again)
			}
			if tt.wantMain && !lab.hq.recipeHolds(lab.hq.recipeHead("main"), recipeBranch(1)) {
				t.Errorf("the branch did not take main in:\n%s", report)
			}
			for _, want := range tt.wantLine {
				if !strings.Contains(report, want) {
					t.Errorf("the pass lacks %q:\n%s", want, report)
				}
			}
			for _, want := range tt.wantAgain {
				if !strings.Contains(again, want) {
					t.Errorf("the next pass lacks %q:\n%s", want, again)
				}
			}
			for _, not := range tt.wantNot {
				if strings.Contains(report+again, not) {
					t.Errorf("the pass names %q, a place or step the person cannot follow:\n%s", not, report)
				}
			}
			if tt.wantLine == nil && strings.Contains(report, "change #1") {
				t.Errorf("a change Core still judges is worth no words:\n%s", report)
			}
		})
	}
}

// A change Core holds back for a setup main lacks is said as HQ names it:
// each service, its repository and the setup, the change carrying it when HQ
// names one, and its only ways out — the setup reaching main, or a person
// closing it — never taking the service out of the tier.
// witness: internal/hq/changes.go | if side := s.Change; side != nil && side.Kind == StandingMergeWaits && side.Reason == "setup" && side.With != nil { → if side := s.Change; side != nil && false {
func TestRecipeSetupWaitLine_RPWaitLine_NamesWhatItWaitsForAndWhatIfItNeverLands(t *testing.T) {
	t.Parallel()
	eight := 8
	held := &hq.MateChange{Number: 7, Unbuilt: []hq.RecipeBuild{{Host: "api", Repo: "shop", Setup: "api"}},
		Standing: hq.ChangeStanding{Change: &hq.StandingSide{Kind: hq.StandingMergeWaits, Reason: "setup", With: &eight}}}
	line := recipeSetupWaitLine(held, "https://hq.example/changes/app/7")
	for _, want := range []string{"setup change #7", `"api" builds setup "api", which main of "shop" does not declare yet`, "lands it by itself",
		"change #8 carries it", "the setup reaches main", "a person closes this change"} {
		if !strings.Contains(line, want) {
			t.Errorf("line lacks %q:\n%s", want, line)
		}
	}
	if strings.Contains(line, "out of the tier") || strings.Contains(line, "waits for good") {
		t.Errorf("line names a way out that is none:\n%s", line)
	}
}

// TestHQPass_RPWaitAll_EveryOwnRecipeChangeSaysItsSetupWait: the open recipe
// change is a Draft's new part proposed into the environments, which Core
// holds back until the part's setup is on main: the pass says the wait as it
// does for the setup proposal. Titled by the agent, the same change gets no
// line: it is the agent's own.
// witness: internal/tools/hq_recipe_judged.go | if open.Next.Waits(hq.NextWaitSetup) && recipeOwnTitle.MatchString(open.Title) { → if false {
func TestHQPass_RPWaitAll_EveryOwnRecipeChangeSaysItsSetupWait(t *testing.T) {
	requireGitForLab(t)
	t.Parallel()
	for _, tc := range []struct {
		title string
		said  bool
	}{
		{"Add worker to the app's environments", true},
		{"Lean production at its own domain", false},
	} {
		t.Run(tc.title, func(t *testing.T) {
			t.Parallel()
			lab := judgedRecipeLab(t)
			lab.hq.judge(1, hq.MergeClean, "recipe_setup_not_on_main", &hq.ChangeNext{Move: hq.NextWaitSetup})
			lab.hq.mu.Lock()
			lab.hq.find(lab.hq.appID, hq.RecipeRepo, 1, hq.ChangeOpen).Title = tc.title
			lab.hq.mu.Unlock()

			report := lab.passReport()
			said := strings.Contains(report, "setup change #1") && strings.Contains(report, "a person closes this change")
			if said != tc.said {
				t.Errorf("%q: the wait said = %v, want %v:\n%s", tc.title, said, tc.said, report)
			}
		})
	}
}

// witness: internal/tools/hq_recipe.go | changes := slices.DeleteFunc(slices.Clone(touching), func(c hq.MateChange) bool { return !c.Recipe() }) → changes := touching
func TestRecipeState_RPJoinedDraft_ADraftTheRecipeJoinedIsNoRecipeChange(t *testing.T) {
	t.Parallel()
	read, err := recipeStateOf(joinedDraftState())
	if err != nil {
		t.Fatal(err)
	}
	if open := openRecipeChange(read); open != nil {
		t.Errorf("the recipe pass takes Draft #%d as the Mate's open recipe change", open.Number)
	}
}
