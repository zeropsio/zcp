package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

// BindLeaseTask handles the Mate server's tell. After persisting a new task,
// it asks HQ to link any change already known open on the lease's branch.
func BindLeaseTask(ctx context.Context, stateDir string, rt runtime.Info, httpClient ops.HTTPDoer, id, task string) (ops.LeaseTaskResult, error) {
	return ops.BindLeaseTask(ctx, stateDir, id, task, func(ctx context.Context, lease ops.LeaseTargetInfo) (ops.LeaseTaskChange, error) {
		return openBoundTask(ctx, hqIdentity(rt), httpClient, stateDir, lease)
	})
}

func openBoundTask(ctx context.Context, identity hq.Identity, httpClient ops.HTTPDoer, stateDir string, lease ops.LeaseTargetInfo) (ops.LeaseTaskChange, error) {
	ref, placed := copyRepo(nil, &lease)
	if !placed || ref.Repo == hq.RecipeRepo {
		return ops.LeaseTaskChange{}, nil
	}
	appID, repo := ref.AppID, ref.Repo
	target := changeTarget{AppID: appID, Repo: repo, Branch: lease.Branch}
	state, stateErr := target.readState(identity.ReadMate(hq.MatePartChanges))
	if stateErr != nil {
		return ops.LeaseTaskChange{}, fmt.Errorf("the task's open change is unknown, nothing was asked: %w", stateErr)
	}
	inApp, err := stateInApp(state, appID)
	if err != nil {
		return ops.LeaseTaskChange{}, fmt.Errorf("the task's open change is unknown, nothing was asked: %w", err)
	}
	if !inApp {
		return ops.LeaseTaskChange{}, errors.New("the task's open change is unknown, nothing was asked: the lease's repository is outside this Mate's application")
	}
	open, err := openChangesOf(state, appID, repo)
	if err != nil {
		return ops.LeaseTaskChange{}, fmt.Errorf("the task's open change is unknown, nothing was asked: %w", err)
	}
	i := slices.IndexFunc(open, func(c workflow.HQChange) bool { return c.Branch == lease.Branch })
	if i < 0 {
		return ops.LeaseTaskChange{}, nil
	}
	if httpClient == nil {
		return ops.LeaseTaskChange{}, errors.New("the task's change could not be linked: no HQ HTTP client")
	}
	hqc, err := hq.Open(httpClient, identity)
	if err != nil {
		return ops.LeaseTaskChange{}, fmt.Errorf("the task's change could not be linked: %w", err)
	}
	change := open[i]
	title := cmp.Or(change.Title, fmt.Sprintf("Work on #%d", change.Number))
	var opened hq.OpenedChange
	if _, err := writeToHQ(ctx, func(ctx context.Context) (err error) {
		opened, err = hqc.Once().Bounded(hqConnectBound, hqCallTimeout).OpenChangeWithTask(ctx, repo, title, lease.Branch, lease.Task)
		return err
	}); err != nil {
		var refused *hq.RefusedError
		if errors.As(err, &refused) {
			if taskRefusal := openTaskRefusal(refused.Reason); taskRefusal != nil {
				err = taskRefusal
			}
		}
		return ops.LeaseTaskChange{}, fmt.Errorf("link the task to #%d: %w", change.Number, err)
	}
	if opened.Created || opened.Change.Number != change.Number || opened.Change.Branch != lease.Branch {
		return ops.LeaseTaskChange{}, fmt.Errorf("expected HQ to reuse #%d on %q, got #%d on %q", change.Number, lease.Branch, opened.Change.Number, opened.Change.Branch)
	}
	if err := recordHQChange(stateDir, appID, []string{repo}, change.Number, lease.Branch, "", change.Source); err != nil {
		return ops.LeaseTaskChange{}, fmt.Errorf("keep the reopened change: %w", err)
	}
	return ops.LeaseTaskChange{Repo: repo, Number: change.Number}, nil
}

func openTaskRefusal(reason string) *platform.PlatformError {
	var pe *platform.PlatformError
	switch reason {
	case "not_taken_here":
		pe = platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			"Nothing was opened: the task is no longer this Mate's.", "Continue the task from the Mate that holds it.")
	case "task_differs":
		pe = platform.NewPlatformError(platform.ErrInvalidParameter,
			"Nothing was opened. The branch already carries another task's work.", "Use a branch for this task's work.")
	default:
		return nil
	}
	pe.APICode = reason
	return pe
}
