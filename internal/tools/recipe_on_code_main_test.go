package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
)

// codeMainRead is the Mate's state naming the recipe repository's main
// ("" for none) and the code repository app's.
func codeMainRead(recipeMain, appMain string) hq.MateRead {
	repos := []hq.MateRepo{{Name: hq.RecipeRepo}, {Name: "app"}}
	if recipeMain != "" {
		repos[0].MainHead = &recipeMain
	}
	if appMain != "" {
		repos[1].MainHead = &appMain
	}
	return hq.HeardMateRead(hq.MateFacts{Repos: repos})
}

// TestKeepRecipeOnCodeMain_RCDeclined_ADeclinedProposalIsNotAskedAgainOnEachWake
// (spec-mate §2.8b B-10): a pass that found the person closed the recipe's
// proposal unmerged ends the ten-minute wakes, so a no is not asked again
// every ten minutes; a code main that moves runs the pass again, and a pass
// that tries again brings the wakes back. It broke when the wake ran the pass
// for as long as the recipe repository had no main, after a decline too.
// witness: internal/tools/recipe_on_code_main.go | if mains != nil && recipeMain == "" && again { → if mains != nil && recipeMain == "" && (again || true) {
func TestKeepRecipeOnCodeMain_RCDeclined_ADeclinedProposalIsNotAskedAgainOnEachWake(t *testing.T) {
	t.Parallel()
	steps := []struct {
		name    string
		read    hq.MateRead
		wake    bool
		answers bool // what the step's pass answers
		want    int  // passes the step runs
	}{
		{"the first read, the proposal declined", codeMainRead("", "aaa"), false, false, 1},
		{"a wake after the decline", hq.MateRead{}, true, true, 0},
		{"another wake", hq.MateRead{}, true, true, 0},
		{"main moved", codeMainRead("", "bbb"), false, true, 1},
		{"a wake once a pass tries again", hq.MateRead{}, true, true, 1},
	}
	reads := make(chan hq.MateRead)
	wake := make(chan time.Time)
	var passes int
	answer := true
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		defer close(done)
		keepRecipeOnCodeMain(ctx, reads, wake, func(bool, hq.MateRead) bool { passes++; return answer })
	}()
	for _, step := range steps {
		passes, answer = 0, step.answers
		if step.wake {
			wake <- time.Time{}
		} else {
			reads <- step.read
		}
		reads <- codeMainRead("", "") // handed over only once the step's pass returned
		if passes != step.want {
			t.Errorf("%s: passes = %d, want %d", step.name, passes, step.want)
		}
	}
	close(reads)
	<-done
}

// TestKeepRecipeOnCodeMain_RCCodeMain_AMoveOfACodeMainProposesTheRecipeItsPartAwaits
// (spec-mate §2.8b B-10): a code repository's main that moves — a merged
// Draft that brought a part, a push on GitHub — runs the recipe pass, which
// is told whether the recipe repository has a main; the first read runs it
// too, a read that moved nothing does not, nor one that failed, and while
// the recipe repository has no main each wake tries again, with no read at
// all. It broke when nothing ran the pass on a merge: the project ran no
// main until an agent session happened to start.
// witness: internal/tools/recipe_on_code_main.go | if was == nil || codeMainsMoved(was, code) { → if was == nil {
// witness: internal/tools/recipe_on_code_main.go | if mains != nil && recipeMain == "" && again { → if false && again {
func TestKeepRecipeOnCodeMain_RCCodeMain_AMoveOfACodeMainProposesTheRecipeItsPartAwaits(t *testing.T) {
	t.Parallel()
	steps := []struct {
		name string
		read hq.MateRead
		wake bool // a wake in place of the read
		want []bool
	}{
		{"a wake before any read", hq.MateRead{}, true, nil},
		{"the first read, the recipe with no main", codeMainRead("", "aaa"), false, []bool{false}},
		{"nothing moved", codeMainRead("", "aaa"), false, nil},
		{"a read that failed", hq.MateRead{Cause: errors.New("hq down")}, false, nil},
		{"main moved", codeMainRead("", "bbb"), false, []bool{false}},
		{"a wake, the recipe still with no main", hq.MateRead{}, true, []bool{false}},
		{"the recipe landed, nothing moved", codeMainRead("ggg", "bbb"), false, nil},
		{"a wake once the recipe has main", hq.MateRead{}, true, nil},
		{"main moved after the recipe", codeMainRead("ggg", "ccc"), false, []bool{true}},
	}
	reads := make(chan hq.MateRead)
	wake := make(chan time.Time)
	var passes []bool
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		defer close(done)
		keepRecipeOnCodeMain(ctx, reads, wake, func(recipeHasMain bool, _ hq.MateRead) bool { passes = append(passes, recipeHasMain); return true })
	}()
	for _, step := range steps {
		passes = nil
		if step.wake {
			wake <- time.Time{}
		} else {
			reads <- step.read
		}
		reads <- codeMainRead("", "") // handed over only once the step's pass returned
		if !equalBools(passes, step.want) {
			t.Errorf("%s: passes = %v, want %v", step.name, passes, step.want)
		}
	}
	close(reads)
	<-done
}

func equalBools(a, b []bool) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// A record an older zcp left names no application; its waiting part still
// gets its pass.
// witness: internal/tools/recipe_on_code_main.go | record := storedRecipeRecord(stateDir) → record := readRecipeRecord(stateDir)
func TestKeepRecipeOnCodeMain_RPOldWait_ARecordOfAnOlderZCPRunsThePass(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, hqStateDir, recipeRequiredFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"waiting":[{"host":"appstage","repo":"appdev"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	app := labApp
	if !recipeSetupWaiting(dir, hq.HeardMateRead(hq.MateFacts{AppID: &app})) {
		t.Error("a part an older zcp left waiting runs no pass")
	}
	if steps := recipeStatusSteps(dir, nil); len(steps) != 0 {
		t.Errorf("status shows a verdict of no known application: %q", steps)
	}
}

// witness: internal/tools/recipe_on_code_main.go | record = record.forApp(app) → _ = record.forApp(app)
func TestKeepRecipeOnCodeMain_RPMovedWait_OnlyItsOwnSetupRunsThePass(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeRecipeRecord(dir, recipeRequiredRecord{AppID: labApp, Waiting: []recipeWaitingPart{{Host: "appstage", Repo: "appdev"}}})
	head := "aaa"
	for _, app := range []string{labApp, "app-2"} {
		reads := make(chan hq.MateRead, 1)
		reads <- hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "appdev", MainHead: &head}, {Name: hq.RecipeRepo, MainHead: &head}}})
		close(reads)
		waiting := false
		keepRecipeOnCodeMain(t.Context(), reads, nil, func(hasMain bool, read hq.MateRead) bool {
			waiting = hasMain && recipeSetupWaiting(dir, read)
			return true
		})
		if waiting != (app == labApp) {
			t.Errorf("waiting setup runs a pass in %s = %v", app, waiting)
		}
	}
}
