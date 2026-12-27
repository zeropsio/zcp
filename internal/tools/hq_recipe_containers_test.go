package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
)

// stageContainersClient is the recipe lab's project with the pair's stage
// running in 1 to most containers.
func stageContainersClient(most int32, stageRAM float64) *platform.Mock {
	client := pairScalingClient(stageRAM)
	listed, _ := client.ListServicesDirect(context.Background(), labMate)
	services := make([]platform.ServiceStack, 0, len(listed))
	for _, svc := range listed {
		if svc.Name == "appstage" {
			scale := *svc.CustomAutoscaling
			scale.HorizontalMinCount, scale.HorizontalMaxCount = 1, most
			svc.CustomAutoscaling = &scale
		}
		services = append(services, svc)
	}
	return client.WithServices(services)
}

// tierCounts is the container counts of host's entry in a tier file of ref.
func (l *hqLab) tierCounts(ref, path, host string) string {
	l.t.Helper()
	lines := strings.Split(l.hq.recipeFiles(ref)[path], "\n")
	start, end := hostEntryLines(lines, host)
	if start < 0 {
		l.t.Fatalf("%s at %s names no %s", path, ref, host)
	}
	var counts []string
	for _, line := range lines[start:end] {
		if key, value, ok := strings.Cut(strings.TrimSpace(line), ": "); ok && strings.HasSuffix(key, "Containers") {
			counts = append(counts, strings.TrimSuffix(key, "Containers")+" "+value)
		}
	}
	return strings.Join(counts, ", ")
}

// witness: internal/tools/hq_recipe_scaling.go | bundle.LiveMaxContainers(inputs, host) > 1 → bundle.LiveMaxContainers(inputs, host) > 0
// witness: internal/tools/hq_recipe_scaling.go | if maxContainers && tier.refused == "" { → if maxContainers && tier.refused != "" {
func TestGroupRecipeScaling_RPScaleMax_TheMaximumCarriesButNeverOne(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		most       int32
		production string
		stage      string
		said       bool
	}{
		{4, "min 2, max 4", "min 1, max 4", false},
		{1, "min 2, max 10", "min 1, max 10", true},
	} {
		lab := newRecipeLab(t)
		lab.hq.seed(hq.RecipeRepo)
		if outcome := lab.proposeRecipe(stageContainersClient(10, 0.5)); outcome.Change != 1 {
			t.Fatalf("the first recipe was not proposed: %+v", outcome)
		}
		lab.hq.mergeChange(hq.RecipeRepo, 1)
		lab.snapshotMate(t.Context())
		answer, text := lab.proposeScaling(stageContainersClient(tc.most, 2), "appstage")
		if answer == nil || answer.Change != 2 {
			t.Fatalf("max %d: scaling proposal = %s", tc.most, text)
		}
		if got := lab.tierCounts(recipeBranch(2), recipeProdTier, "app"); got != tc.production {
			t.Errorf("max %d: production runs %q, want %q", tc.most, got, tc.production)
		}
		if got := lab.tierCounts(recipeBranch(2), recipeStageTier, "app"); got != tc.stage {
			t.Errorf("max %d: Stage runs %q, want %q", tc.most, got, tc.stage)
		}
		if got := strings.Contains(answer.Message, "maximum of one container is not carried"); got != tc.said {
			t.Errorf("max %d: the answer says it was left out = %v, want %v: %s", tc.most, got, tc.said, answer.Message)
		}
	}
}

// witness: internal/tools/hq_recipe_scaling.go | tier.body, tier.changes, tier.refused = mainBody, nil, err.Error() → tier.body, tier.changes = mainBody, nil
func TestGroupRecipeScaling_RPScaleUnread_AMaximumTheEditCannotReadIsSaid(t *testing.T) {
	t.Parallel()
	lab := newRecipeLab(t)
	lab.hq.seed(hq.RecipeRepo)
	if outcome := lab.proposeRecipe(stageContainersClient(10, 0.5)); outcome.Change != 1 {
		t.Fatalf("the first recipe was not proposed: %+v", outcome)
	}
	lab.hq.mergeChange(hq.RecipeRepo, 1)
	quoted := strings.ReplaceAll(lab.hq.recipeFiles("main")[recipeProdTier], "    maxContainers: 10", "    \"maxContainers\": 10")
	lab.hq.landOnMain(hq.RecipeRepo, map[string]string{recipeProdTier: quoted})
	lab.snapshotMate(t.Context())
	answer, text := lab.proposeScaling(stageContainersClient(4, 2), "appstage")
	if answer == nil || answer.Change != 2 {
		t.Fatalf("scaling proposal = %s", text)
	}
	if got := lab.hq.recipeFiles(recipeBranch(2))[recipeProdTier]; got != quoted {
		t.Errorf("production was rewritten:\n%s", got)
	}
	if !strings.Contains(answer.Message, "Left as main has it: "+tierTitle(recipeProdTier)) {
		t.Errorf("answer = %s, want it to say production was left", answer.Message)
	}
}
