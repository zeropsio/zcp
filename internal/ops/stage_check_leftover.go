package ops

import (
	"context"
	"fmt"
	"strings"

	"github.com/zeropsio/zcp/internal/platform"
)

// StageCheckMarkKey is the variable a service of the agent's former stage
// check carries: the lease alias that ran it. zcp creates no such service
// any more (a repository's checks run in an Accept's build); the mark only
// finds the ones an earlier zcp left (docs/spec-mate.md §2.8e).
const StageCheckMarkKey = "ZCP_STAGE_CHECK"

// stageCheckSuffix ended every stage check hostname: a service without it
// is never read for the mark.
const stageCheckSuffix = "chk"

// stageCheckMarked reports whether svc carries the stage check mark.
func stageCheckMarked(ctx context.Context, client platform.Client, svc platform.ServiceStack) (bool, error) {
	if !strings.HasSuffix(svc.Name, stageCheckSuffix) || svc.IsSystem() {
		return false, nil
	}
	envs, err := client.GetServiceEnv(ctx, svc.ID)
	if err != nil {
		return false, fmt.Errorf("read the mark of %s: %w", svc.Name, err)
	}
	for _, env := range envs {
		if env.Key == StageCheckMarkKey && env.Content != "" {
			return true, nil
		}
	}
	return false, nil
}

// DeleteStageCheckLeftovers starts deleting every service among services
// that carries the stage check mark, and waits for none: a pass never waits
// on Zerops, and the next pass sees whether it is gone. A service already
// being deleted is passed by. Each one it could not read or start deleting
// is a line.
func DeleteStageCheckLeftovers(ctx context.Context, client platform.Client, services []platform.ServiceStack) []string {
	var lines []string
	for _, svc := range services {
		if platform.ServiceDeleting(svc.Status) {
			continue
		}
		marked, err := stageCheckMarked(ctx, client, svc)
		if err != nil {
			lines = append(lines, err.Error())
			continue
		}
		if !marked {
			continue
		}
		if _, err := client.DeleteService(context.WithoutCancel(ctx), svc.ID); err != nil {
			lines = append(lines, fmt.Sprintf("start deleting the stage check %s: %v", svc.Name, err))
		}
	}
	return lines
}
