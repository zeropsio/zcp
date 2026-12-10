package ops

import (
	"context"
	"fmt"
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

// A prior writer's bounded wait may have ended while its deploy continued.
func waitStageVersions(ctx context.Context, client platform.Client, projectID, serviceID string) error {
	waitCtx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	processes, err := client.GetProjectProcessesDirect(waitCtx, projectID)
	if err != nil {
		return fmt.Errorf("read stage builds: %w", err)
	}
	ids, err := stageVersionProcessIDs(processes, serviceID)
	if err != nil {
		return fmt.Errorf("wait for stage versions: %w", err)
	}
	if len(ids) == 0 {
		return nil
	}
	for {
		result, err := WaitProcesses(waitCtx, client, ids, nil)
		if err != nil {
			return fmt.Errorf("wait for stage builds: %w", err)
		}
		if err := waitCtx.Err(); err != nil {
			return fmt.Errorf("wait for stage builds: %w", err)
		}
		if !result.TimedOut {
			return nil
		}
	}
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

// IsServiceStartProcess reports a live start of the service: Zerops is
// starting it after a stop.
func IsServiceStartProcess(process platform.Process, serviceID string) bool {
	return IsProcessLive(process.Status) && process.ActionName == actionStackStart && touches(process, serviceID)
}

// actionStackStart is the process action of a service's start.
const actionStackStart = "stack.start"

// IsStageVersionProcess reports a live process that can change which app version
// a service runs.
func IsStageVersionProcess(process platform.Process, serviceID string) bool {
	versionOperation := process.ActionName == actionStackBuild || process.ActionName == "stack.deploy" || process.ActionName == "stack.deploy.backup"
	return IsProcessLive(process.Status) && versionOperation && touches(process, serviceID)
}
