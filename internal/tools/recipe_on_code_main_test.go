package tools

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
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

// TestKeepRecipeOnCodeMain_RCCodeMain_AMoveOfACodeMainProposesTheRecipeItsPartAwaits
// (spec-mate §2.8b B-10): a code repository's main that moves — a merged
// Draft that brought a part, a push on GitHub — runs the recipe pass, which
// is told whether the recipe repository has a main; the first read runs it
// too, a read that moved nothing does not, nor one that failed, and while
// the recipe repository has no main each wake tries again, with no read at
// all. It broke when nothing ran the pass on a merge: the project ran no
// main until an agent session happened to start.
// witness: internal/tools/recipe_on_code_main.go | if was == nil || codeMainsMoved(was, code) { → if was == nil {
// witness: internal/tools/recipe_on_code_main.go | if mains != nil && recipeMain == "" { → if false {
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
		keepRecipeOnCodeMain(ctx, reads, wake, func(recipeHasMain bool) { passes = append(passes, recipeHasMain) })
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

// TestGroupRecipeStages_RCStageOpen_AStageNotRunYetOpensAsItsPartsRecordedAccess
// (spec-mate §2.8b B-10): a stage the project does not run yet is composed
// opened to the internet unless the part's recorded access says none, as a
// Draft's recipe opens it, so the stand-up imports it with its address. It
// broke when only a running stage's subdomain was read: a part composed
// before its stage ran had no address in any tier.
// witness: internal/tools/hq_recipe_inputs.go | part.SubdomainEnabled = m.PublicAccessFor(stage.Hostname).Intent != topology.PublicAccessNone → part.SubdomainEnabled = false
func TestGroupRecipeStages_RCStageOpen_AStageNotRunYetOpensAsItsPartsRecordedAccess(t *testing.T) {
	t.Parallel()
	m := &workflow.ServiceMeta{Hostname: "apppool", Stages: []topology.StageRef{{Hostname: "appstage", SetupName: "app"}, {Hostname: "adminstage", SetupName: "admin"}}}
	m.SetPublicAccess("adminstage", topology.PublicAccessRecord{Intent: topology.PublicAccessNone})
	stages, err := groupRecipeStages(t.Context(), nil, m, nil)
	if err != nil {
		t.Fatalf("groupRecipeStages: %v", err)
	}
	if len(stages) != 2 || !stages[0].SubdomainEnabled || stages[1].SubdomainEnabled {
		t.Errorf("stages = %+v, want appstage opened and adminstage closed", stages)
	}
}
