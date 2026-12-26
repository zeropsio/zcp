package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
)

// recipeUnsetHere is the required step for the Shared secrets the application
// has that this Mate's project lacks, "" for none. The AI Agent tier on main
// names each empty: a person set it in another Mate, or it names a service that
// Mate alone runs, so its value goes to no other project, so the stand-up adds nothing (ops.TierProjectVariablesToAdd)
// and code reading it breaks here once main carries it. The person is asked
// before that, by the card that writes this project's vault, and not again for
// one of declined.
func recipeUnsetHere(ctx context.Context, main recipeMain, own []bundle.ProjectEnvVar, declined []string) (string, error) {
	path := hq.RecipeTierPaths[hq.RecipeTierMate]
	if !slices.Contains(main.paths, path) {
		return "", nil
	}
	body, _, err := main.scratch.File(ctx, main.head, path)
	if err != nil {
		return "", fmt.Errorf("could not read %q of the recipe repository %q (%w)", path, hq.RecipeRepo, err)
	}
	unset, err := ops.TierProjectVariablesToSet(body, func(key string) bool {
		return slices.Contains(declined, key) || holdsValue(own, key)
	})
	if err != nil || len(unset) == 0 {
		return "", err
	}
	return fmt.Sprintf("The application has Shared secrets this project lacks: %s. Each was set by hand in another Mate, or names a service only that Mate runs, and is never copied, so the app's code that reads one breaks here once main carries it. Ask the person for each now with zerops_env action=\"request\" project=true key=\"<KEY>\", and leave out one they declined. If the stage's deploy of main failed without it, zerops_standup builds main there again once it is saved.", strings.Join(unset, ", ")), nil
}
