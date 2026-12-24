package tools

import (
	"errors"
	"fmt"
	"slices"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/workflow"
)

// unbornStageWay is how a main's preview that comes with the merge of the
// change adding it gets variables (named in set): from its entry in the app's
// environments, which its Preview reads too, on branch of the recipe
// repository, "" for the change's own.
func unbornStageWay(stage, branch, set string) string {
	on := "on the change's own branch"
	if branch != "" {
		on = fmt.Sprintf("on branch %q", branch)
	}
	return fmt.Sprintf("%s is created when the change that adds it merges, with the variables of its entry in the app's environments, and the change's Preview has them too. So write %s there, %s of the recipe repository %q: under `vault:` of service %s in %q, and under `vault:` of service %s in %q and %q, where each address names the part it calls by its hostname in that file, as %s is %s there.",
		stage, set, on, hq.RecipeRepo, stage, hq.RecipeTierPaths[hq.RecipeTierMate],
		bundle.GroupPromotedHostname(stage), hq.RecipeTierPaths[hq.RecipeTierStage], hq.RecipeTierPaths[hq.RecipeTierProduction],
		stage, bundle.GroupPromotedHostname(stage))
}

// unbornStageError is err, a variable's write on host, said for a main's
// preview a change adds, which the project does not run yet: where its
// variables go instead.
func unbornStageError(err error, stateDir, host string) error {
	var pe *platform.PlatformError
	if stateDir == "" || !errors.As(err, &pe) || pe.Code != platform.ErrServiceNotFound {
		return err
	}
	metas, readErr := workflow.ListServiceMetas(stateDir)
	if readErr != nil {
		return err
	}
	for _, meta := range metas {
		if meta.HQ != nil && meta.DevIsPool() && slices.Contains(meta.StageHostnames(), host) {
			return platform.NewPlatformError(platform.ErrServiceNotFound,
				fmt.Sprintf("%s does not run in this project yet, so it holds no variable.", host), unbornStageWay(host, "", "the variable")+" Commit and push that branch, and hand the change over again. If it has merged already, the stage is being made: set the variable again once it runs.")
		}
	}
	return err
}
