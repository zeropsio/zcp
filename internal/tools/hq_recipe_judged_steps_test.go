package tools

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
)

// judgedState is the Mate's state in the application app-1 holding its
// recipe changes.
func judgedState(changes ...hq.MateChange) *hq.MateState {
	app := "app-1"
	state := hq.NewMateState(hq.MateFacts{AppID: &app, Changes: changes})
	return &state
}

// judgedRecipeChange is the Mate's recipe change #7 in state, judged by
// Core as verdict with HQ's next move next.
func judgedRecipeChange(state, verdict string, next *hq.ChangeNext) hq.MateChange {
	title := "Remove press from the app's environments"
	return hq.MateChange{Number: 7, State: state, Title: &title, Repos: []hq.ChangeRepo{{Repo: hq.RecipeRepo}}, Verdict: verdict, Next: next}
}

// witness: internal/tools/hq_recipe_judged.go | case recipeWaitsForPerson(c) && c.Verdict == recipeVerdictChangesEnvironments: → case false:
func TestRecipeJudgedSteps_RPJudged_StatusNamesTheOneOutcomeCoreGave(t *testing.T) {
	t.Parallel()
	person := &hq.ChangeNext{Who: hq.NextWho{People: []string{"u-1"}}, Move: "merge"}
	tests := []struct {
		name    string
		change  hq.MateChange
		want    []string
		wantNot []string
	}{
		{"still judged", judgedRecipeChange(hq.ChangeOpen, "", &hq.ChangeNext{Move: hq.NextWaitCore}),
			[]string{"#7", "HQ is still judging it", "tell the person nothing yet"}, []string{"production rights", "landed"}},
		{"waits for a person", judgedRecipeChange(hq.ChangeOpen, recipeVerdictChangesEnvironments, person),
			[]string{"#7", "a person with production rights", "on the project's page"}, []string{"still judging", "landed"}},
		{"waits for a setup", judgedRecipeChange(hq.ChangeOpen, "recipe_setup_not_on_main", &hq.ChangeNext{Move: hq.NextWaitSetup}),
			[]string{"#7", "waits for a setup", "Core lands it by itself once that setup is on main"}, []string{"production rights", "still judging"}},
		{"the Mate's own repair", judgedRecipeChange(hq.ChangeOpen, "files_past_bound", &hq.ChangeNext{Who: hq.NextWho{Mate: true, Group: "mate"}, Move: hq.NextDescribe}),
			nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			steps := recipeJudgedSteps(t.TempDir(), judgedState(tt.change))
			if tt.want == nil {
				if len(steps) != 0 {
					t.Errorf("steps = %q, want none: the move is the Mate's pass's to word", steps)
				}
				return
			}
			if len(steps) != 1 {
				t.Fatalf("steps = %q, want one", steps)
			}
			for _, want := range tt.want {
				if !strings.Contains(steps[0], want) {
					t.Errorf("step %q does not say %q", steps[0], want)
				}
			}
			for _, not := range tt.wantNot {
				if strings.Contains(steps[0], not) {
					t.Errorf("step %q names another outcome: %q", steps[0], not)
				}
			}
		})
	}
}

func judgedRecipeChangeRef(c hq.MateChange) *hq.MateChange { return &c }

// witness: internal/tools/hq_recipe_judged.go | case i >= 0 && read.changes[i].State == hq.ChangeMerged: → case false:
func TestRecipeJudgedSteps_RPLanded_ALandingIsSaidOnceThenForgotten(t *testing.T) {
	t.Parallel()
	person := &hq.ChangeNext{Who: hq.NextWho{Group: "mergers"}, Move: "merge"}
	tests := []struct {
		name       string
		change     *hq.MateChange
		wantLanded bool
		wantKept   bool
	}{
		{"merged by Core", judgedRecipeChangeRef(judgedRecipeChange(hq.ChangeMerged, "", nil)), true, false},
		{"still judged", judgedRecipeChangeRef(judgedRecipeChange(hq.ChangeOpen, "", &hq.ChangeNext{Move: hq.NextWaitCore})), false, true},
		{"waits for a setup, which Core lands by itself", judgedRecipeChangeRef(judgedRecipeChange(hq.ChangeOpen, "recipe_setup_not_on_main", &hq.ChangeNext{Move: hq.NextWaitSetup})), false, true},
		{"waits for a person", judgedRecipeChangeRef(judgedRecipeChange(hq.ChangeOpen, recipeVerdictChangesEnvironments, person)), false, false},
		{"closed", judgedRecipeChangeRef(judgedRecipeChange(hq.ChangeClosed, "", nil)), false, false},
		{"gone from the state", nil, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			writeRecipePushed(stateDir, "app-1", 7, "tree-7", true)
			writeRecipePushed(stateDir, "app-1", 6, "tree-6", false)
			state := judgedState()
			if tt.change != nil {
				state = judgedState(*tt.change)
			}
			first := strings.Join(recipeJudgedSteps(stateDir, state), "\n")
			if landed := strings.Contains(first, "#7") && strings.Contains(first, "landed on main by itself"); landed != tt.wantLanded {
				t.Errorf("status said the landing: %v, want %v:\n%s", landed, tt.wantLanded, first)
			}
			if strings.Contains(first, "#6") {
				t.Errorf("status names change #6, whose landing nothing awaits:\n%s", first)
			}
			if again := strings.Join(recipeJudgedSteps(stateDir, state), "\n"); strings.Contains(again, "landed on main") {
				t.Errorf("status said the landing again:\n%s", again)
			}
			if kept := len(recipeLandingsUnsaid(stateDir, "app-1")) == 1; kept != tt.wantKept {
				t.Errorf("the landing still to say is kept: %v, want %v", kept, tt.wantKept)
			}
			if tree, ok := readRecipePushed(stateDir, "app-1", 7); !ok || tree != "tree-7" {
				t.Errorf("the pushed tree = %q, %v; want it kept", tree, ok)
			}
		})
	}
}
