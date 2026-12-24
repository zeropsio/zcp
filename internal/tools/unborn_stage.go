package tools

import (
	"cmp"
	"errors"
	"fmt"
	"slices"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// unbornStageError is err, a variable's write on host, said for a main's
// preview a change adds, which the project does not run yet: where a value it
// needs goes instead, in every state of the application's recipe.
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
		at := slices.IndexFunc(meta.Stages, func(stage topology.StageRef) bool { return stage.Hostname == host })
		if meta.HQ == nil || !meta.DevIsPool() || at < 0 {
			continue
		}
		return platform.NewPlatformError(platform.ErrServiceNotFound,
			fmt.Sprintf("%s does not run in this project yet, so it holds no variable: the change that adds it creates it when it merges.", host),
			fmt.Sprintf("The address of another part needs no variable set by hand: declare it in run.envVariables of setup %s in zerops.yaml, as http://<stage>:<port>, and zcp gives it to %s, its Preview, Stage and Production, each with its own address. Any other value that is no secret goes in run.envVariables of setup %s, and a secret is a Shared variable: zerops_env action=\"set\" project=true, never for the address of a part. If the change has merged already, the stage is being made: set the variable again once it runs.",
				cmp.Or(meta.PrimarySetupName, meta.Hostname), host, cmp.Or(meta.Stages[at].SetupName, host)))
	}
	return err
}
