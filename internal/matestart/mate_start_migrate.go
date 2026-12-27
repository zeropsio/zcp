package matestart

import (
	"context"
	"fmt"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
)

// MigrateAtMateStart is the release's move of what an older zcp left, run by
// zcp's Mate service at each start (internal/service mateLaunchSetup) and a
// no-op once done (DP-3, DP-3a): each lease record kept with its Git address
// alone on this Mate's HQ gets its HQ repository (ops.MigrateLeasePlacement),
// and each pool of the project gets its bearer reference on zcp's service
// (ops.WritePoolBearerReference), so a pool made before this release, or
// another way than zcp's import, has one; zcp's own service gets the Mate's
// minimum free RAM once (holdMateFreeRAMOnce). env is the container's live env
// store; each failure is a line said to log.
func MigrateAtMateStart(ctx context.Context, env func() func(string) string, stateDir string, log func(string)) {
	lookup := env()
	rt := runtime.DetectFrom(lookup)
	if !rt.InContainer || !rt.MateEnabled {
		return
	}
	if err := ops.MigrateLeasePlacement(ctx, stateDir, mate.HQIdentity(lookup).Origin); err != nil {
		log(fmt.Sprintf("the HQ placement of older leases: %v", err))
	}
	key := lookup(hq.EnvKey)
	if key == "" || rt.ServiceID == "" {
		log(fmt.Sprintf("the pools' bearer references were not checked: zcp's environment has no %s or service id", hq.EnvKey))
		return
	}
	client, err := platform.NewProjectClient(ctx, key, mate.ResolveAPIHost(lookup("ZCP_API_HOST")), rt.ProjectID)
	if err != nil {
		log(fmt.Sprintf("the pools' bearer references were not checked: the platform client: %v", err))
		return
	}
	writePoolBearers(ctx, client, rt.ProjectID, rt.ServiceID, log)
	holdMateFreeRAMOnce(ctx, client, rt.ServiceID, stateDir, mateFreeRAMRetries(), log)
}

// writePoolBearers writes the bearer reference of each pool of the project on
// zcp's service selfID where it lacks one, saying each one written and each
// failure to log.
func writePoolBearers(ctx context.Context, client platform.Client, projectID, selfID string, log func(string)) {
	services, err := ops.ListProjectServicesDirect(ctx, client, projectID)
	if err != nil {
		log(fmt.Sprintf("the pools' bearer references were not checked: %v", err))
		return
	}
	for _, s := range services {
		if !topology.IsPoolType(s.ServiceStackTypeInfo.ServiceStackTypeVersionName) {
			continue
		}
		key, _ := ops.PoolBearerReference(s.Name)
		written, err := ops.WritePoolBearerReference(ctx, client, selfID, s.Name)
		switch {
		case err != nil:
			log(fmt.Sprintf("the bearer reference %s of pool %s: %s", key, s.Name, platform.WordsOf(err)))
		case written:
			log(fmt.Sprintf("wrote the bearer reference %s of pool %s", key, s.Name))
		}
	}
}
