package tools

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/recipe"
	"github.com/zeropsio/zcp/internal/runtime"
)

// TestRecipeToSetSteps_RPToSet_AsksOnlyForWhatTheEnvironmentLacks: the
// person has set production's LOG_LEVEL and api's DATABASE_PASSWORD, so
// Small Production's step asks for SMTP_PASSWORD alone; HQ reads none of
// stage's keys, so Stage's step keeps every value; a tier whose values are
// all held asks for nothing.
// witness: internal/ops/bundle/group_env.go | if !slices.ContainsFunc(held[u.Host], func(key string) bool { return strings.EqualFold(key, u.Key) }) { → if true {
func TestRecipeToSetSteps_RPToSet_AsksOnlyForWhatTheEnvironmentLacks(t *testing.T) {
	// non-parallel: the Mate's identity and profile are the process environment.
	fake, asked := appObserveHQ(t)
	hqtest.Link(t, fake.URL, "P_MATE", "good")
	observeTestProfile(t)
	app := observedApp{doer: fake.Client(), projectID: "P_MATE", rt: runtime.Info{InContainer: true, MateEnabled: true}}

	stage := recipe.Tier{Index: 3, Title: "Stage", ToSet: []recipe.Unset{{Owner: `runtime "api"`, Host: "api", Key: "DATABASE_PASSWORD"}}}
	production := recipe.Tier{Index: 4, Title: "Small Production", ToSet: []recipe.Unset{
		{Key: "LOG_LEVEL"},
		{Owner: `runtime "api"`, Host: "api", Key: "DATABASE_PASSWORD"},
		{Owner: `runtime "api"`, Host: "api", Key: "SMTP_PASSWORD"},
	}}
	steps := recipeToSetSteps(recipe.Layout{Tiers: []recipe.Tier{stage, production}}, "shop - Ana", recipeEnvironmentKeys(context.Background(), app))
	if len(steps) != 2 {
		t.Fatalf("steps = %q, want one for Stage and one for Small Production", steps)
	}
	if !strings.HasPrefix(steps[0], `Stage — Set before this environment can work: DATABASE_PASSWORD in runtime "api".`) {
		t.Errorf("Stage's step = %q, want every value kept while stage's keys are unread", steps[0])
	}
	if !strings.HasPrefix(steps[1], `Small Production — Set before this environment can work: SMTP_PASSWORD in runtime "api".`) {
		t.Errorf("Small Production's step = %q, want only the value production lacks", steps[1])
	}

	held := recipe.Tier{Index: 4, Title: "Small Production", ToSet: production.ToSet[:2]}
	if got := recipeToSetSteps(recipe.Layout{Tiers: []recipe.Tier{held}}, "shop - Ana", recipeEnvironmentKeys(context.Background(), app)); len(got) != 0 {
		t.Errorf("steps = %q, want none once production holds every value", got)
	}
	got := asked()
	for pass := range slices.Chunk(got, 3) {
		slices.Sort(pass) // the two environments' keys are read side by side
	}
	if once := []string{"environments", "variables P_PROD", "variables P_STAGE"}; !slices.Equal(got, slices.Concat(once, once)) {
		t.Errorf("observations = %v, want the environments once and each environment's keys once per pass", got)
	}
}

// witness: internal/ops/bundle/group_env.go | return strings.EqualFold(key, u.Key) → return key == u.Key
func TestRecipeToSetSteps_RPToSetCase_AHeldKeyMatchesCaseAside(t *testing.T) {
	t.Parallel()
	tier := recipe.Tier{Index: 4, Title: "Small Production", ToSet: []recipe.Unset{{Key: "SMTP_PASSWORD"}}}
	if got := bundle.UnsetStep(tier, "shop - Ana", map[string][]string{"": {"smtp_password"}}); got != "" {
		t.Errorf("step = %q, want none: production holds the key, cased its own way", got)
	}
}
