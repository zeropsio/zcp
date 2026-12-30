package ops

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
)

// PrepareDeploy waits for other version writers of target and enforces the
// stage's memory minimum before the caller submits a new deploy.
func PrepareDeploy(ctx context.Context, client platform.Client, projectID string, target *platform.ServiceStack, stage bool) error {
	if err := waitStageVersions(ctx, client, projectID, target.ID); err != nil {
		return fmt.Errorf("wait for earlier deploys: %w", err)
	}
	if !stage || bundle.RuntimeMinRAMFloor(target.ServiceStackTypeInfo.ServiceStackTypeVersionName) == 0 {
		return nil
	}
	current, err := client.GetService(ctx, target.ID)
	if err != nil {
		return fmt.Errorf("read the stage's current scale: %w", err)
	}
	if err := holdStageMemory(ctx, client, current); err != nil {
		return fmt.Errorf("prepare the stage for deploy: %w", err)
	}
	return nil
}

// stageVersionsWait is how long a deploy waits for the earlier ones of its service.
const stageVersionsWait = 20 * time.Minute

// waitStageVersions waits until no other process changes which version the
// service runs. An earlier deploy can outlive the zcp that followed it.
func waitStageVersions(ctx context.Context, client platform.Client, projectID, serviceID string) error {
	read := func(ctx context.Context) ([]string, bool, error) {
		processes, err := client.GetProjectProcessesDirect(ctx, projectID)
		if err != nil {
			return nil, false, fmt.Errorf("read the service's deploys: %w", err)
		}
		ids, err := stageVersionProcessIDs(processes, serviceID)
		return ids, len(ids) == 0, err
	}
	ids, err := wait[[]string]{timeout: stageVersionsWait, pushes: client.Pushes, read: read}.await(ctx)
	if !errors.Is(err, errWaitUp) {
		return err
	}
	running := ""
	if len(ids) > 0 {
		running = " (process " + strings.Join(ids, ", ") + ")"
	}
	return platform.NewPlatformError(platform.ErrAPITimeout,
		fmt.Sprintf("zcp waited %s for the earlier deploys of this service%s to end%s", stageVersionsWait, running, silentClause(err)),
		"Read them with zerops_process, then deploy again.")
}

func stageVersionProcessIDs(processes []platform.Process, serviceID string) ([]string, error) {
	var ids []string
	for _, process := range processes {
		if !IsStageVersionProcess(process, serviceID) {
			continue
		}
		if process.ID == "" {
			return nil, fmt.Errorf("read stage builds: a live build has no process id")
		}
		ids = append(ids, process.ID)
	}
	return ids, nil
}

// ServiceWork is the live process that starts, restarts or stops the service.
// Zerops runs a service's processes one after another, so a start beside a
// stop is the one that comes last.
func ServiceWork(processes []platform.Process, serviceID string) platform.ServiceWork {
	for _, act := range []struct {
		name string
		work platform.ServiceWork
	}{{actionStackStart, platform.WorkStart}, {"stack.restart", platform.WorkRestart}, {"stack.stop", platform.WorkStop}} {
		if slices.ContainsFunc(processes, func(p platform.Process) bool {
			return p.ActionName == act.name && IsProcessLive(p.Status) && touches(p, serviceID)
		}) {
			return act.work
		}
	}
	return platform.WorkNone
}

// actionStackStart is the process action of a service's start.
const actionStackStart = "stack.start"

// IsStageVersionProcess reports a live process that can change which app version
// a service runs.
func IsStageVersionProcess(process platform.Process, serviceID string) bool {
	versionOperation := process.ActionName == actionStackBuild || putsVersionUp(process.ActionName)
	return IsProcessLive(process.Status) && versionOperation && touches(process, serviceID)
}

// putsVersionUp reports an action that puts a built version up again.
func putsVersionUp(action string) bool {
	return action == "stack.deploy" || action == "stack.deploy.backup"
}
