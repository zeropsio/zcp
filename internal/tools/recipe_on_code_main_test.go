package tools

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/schema"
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
		keepRecipeOnCodeMain(ctx, reads, wake, func(bool) bool { passes++; return answer })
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
		keepRecipeOnCodeMain(ctx, reads, wake, func(recipeHasMain bool) bool { passes = append(passes, recipeHasMain); return true })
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
	stages, err := groupRecipeStages(t.Context(), nil, m, nil, "")
	if err != nil {
		t.Fatalf("groupRecipeStages: %v", err)
	}
	if len(stages) != 2 || !stages[0].SubdomainEnabled || stages[1].SubdomainEnabled {
		t.Errorf("stages = %+v, want appstage opened and adminstage closed", stages)
	}
}

// TestGroupRecipeStages_RCStagePlaceholder_AStageOnTheTemplatesPageIsComposedOpened
// (spec-mate §2.8a): a new app's recipe is composed while its stages still
// run the template's page, which has no port, so no subdomain is on yet. It
// broke when that closed subdomain was composed: the Stage made from the tier
// had no address.
// witness: internal/tools/hq_recipe_inputs.go | if slices.Contains(placeholders, stage.SetupName) { → if false && slices.Contains(placeholders, stage.SetupName) {
func TestGroupRecipeStages_RCStagePlaceholder_AStageOnTheTemplatesPageIsComposedOpened(t *testing.T) {
	t.Parallel()
	seed, err := ops.SeedFiles([]ops.PoolPart{{Part: "app", Pool: "apppool", Stage: "appstage", DevType: "nodejs@24", StageType: "nodejs@24"}}, schema.Embedded())
	if err != nil {
		t.Fatalf("the seed: %v", err)
	}
	const built = "zerops:\n  - setup: app\n    build:\n      base: nodejs@24\n      deployFiles: [dist]\n    run:\n      base: nodejs@24\n"
	for _, tc := range []struct {
		name, main string
		intent     topology.PublicAccessIntent
		want       bool
	}{
		{"main builds the page", seed["zerops.yaml"], topology.PublicAccessAuto, true},
		{"main builds the page of a part internal by intent", seed["zerops.yaml"], topology.PublicAccessNone, false},
		{"main builds the part, its subdomain off", built, topology.PublicAccessAuto, false},
	} {
		m := &workflow.ServiceMeta{Hostname: "apppool", Stages: []topology.StageRef{{Hostname: "appstage", SetupName: "app"}}}
		m.SetPublicAccess("appstage", topology.PublicAccessRecord{Intent: tc.intent})
		client := platform.NewMock().WithServices([]platform.ServiceStack{liveRuntime("svc-appstage", "appstage", "nodejs@24")})
		live := map[string]ops.ServiceInfo{"appstage": {Hostname: "appstage", ServiceID: "svc-appstage", Type: "nodejs@24"}}
		stages, err := groupRecipeStages(t.Context(), client, m, live, "")
		if err != nil {
			t.Fatalf("%s: groupRecipeStages: %v", tc.name, err)
		}
		openPlaceholderStages(stages, m, tc.main)
		if len(stages) != 1 || stages[0].SubdomainEnabled != tc.want {
			t.Errorf("%s: stages = %+v, want opened %v", tc.name, stages, tc.want)
		}
	}
}
