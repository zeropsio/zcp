package main

import (
	"context"
	"fmt"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/tools"
)

// leaseBranchEnvBudget bounds the read of the variables a lease's branch sets.
const leaseBranchEnvBudget = 15 * time.Second

// leaseBranchEnv is the variables host, a lease's alias, gets from the
// zerops.yaml checked out in it beside its container's own
// (docs/spec-workflows.md §8 DP-46): none for any other host. What zcp cannot
// give is a line on stderr, and the command runs without it.
func leaseBranchEnv(ctx context.Context, host string, d gitCmdDeps) map[string]string {
	if d.leaseEnv == nil || d.leaseDeps == nil || platform.ValidateLeaseAlias(host) != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, leaseBranchEnvBudget)
	defer cancel()
	deps, err := d.leaseDeps(ctx)
	if err == nil && deps.Client == nil {
		return nil
	}
	var env map[string]string
	var left []string
	if err == nil {
		deps = tools.LeaseDepsFor(deps.Client, deps.ProjectID, d.stateDir, deps.Swarm, platform.NewSystemMounter(), platform.NewSystemSSHDeployer(), d.rt)
		env, left, err = d.leaseEnv(ctx, deps, host)
	}
	if err != nil {
		fmt.Fprintf(d.stderr, "zcp run: could not read the variables the zerops.yaml checked out in %s sets (%v), so the command runs with the container's own\n", host, err)
		return nil
	}
	for _, line := range left {
		fmt.Fprintf(d.stderr, "zcp run: %s\n", line)
	}
	return env
}
