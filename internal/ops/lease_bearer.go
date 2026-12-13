package ops

import (
	"context"
	"fmt"

	"github.com/zeropsio/zcp/internal/platform"
)

// serviceStatusCreating is a service the platform is still creating.
const serviceStatusCreating = "CREATING"

// poolUndeployed reports a pool status before any successful deploy: a
// reference to the pool's token resolves only during its first successful
// deploy (live, 2026-11-16).
func poolUndeployed(status string) bool {
	switch status {
	case platform.ServiceStatusReadyToDeploy, platform.ServiceStatusNew, serviceStatusCreating:
		return true
	}
	return false
}

// PoolBearerReference is the reference a Mate's zcp service carries for pool's
// bearer: its key <pool>_LEASE_TOKEN and its text ${<pool>_API_TOKEN}. A
// different name from the variable it refers to resolves under every
// isolation; the platform resolves it by the end of its write's process on a
// deployed pool, and during the first successful deploy of an undeployed one.
func PoolBearerReference(pool string) (key, reference string) {
	return pool + "_" + leaseTokenAliasKey, "${" + pool + "_" + leaseTokenKey + "}"
}

// WritePoolBearerReference is the one writer of pool's bearer reference
// (PoolBearerReference) on zcp's own service selfID in a Mate (DP-3): the step
// that creates a pool (Import) and zcp's start, for each pool of the project,
// call it. A service that carries the reference already is left as it is, so
// it is written once. A key holding other text, or a variable named like the
// reference it holds (which keeps every reference to that name literal), is
// refused naming what to delete; nothing is written then.
func WritePoolBearerReference(ctx context.Context, client platform.Client, selfID, pool string) (written bool, err error) {
	key, reference := PoolBearerReference(pool)
	apiKey := pool + "_" + leaseTokenKey
	own, err := FetchServiceEnv(ctx, client, selfID)
	if err != nil {
		return false, fmt.Errorf("read this zcp service's env: %w", err)
	}
	present := false
	for _, e := range own {
		switch e.Key {
		case key:
			if !e.Masked && e.Content != reference {
				return false, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
					fmt.Sprintf("This zcp service's %s holds something other than %s, so it is no bearer of pool '%s'", key, reference, pool),
					fmt.Sprintf("Delete %s on this zcp service; zcp writes it as %s at its next start", key, reference))
			}
			present = true
		case apiKey:
			if !e.Masked && e.Content == reference {
				return false, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
					fmt.Sprintf("This zcp service has a variable %s=%s: a variable named like the reference it holds stays the literal text, and while it exists %s stays literal too", apiKey, reference, key),
					fmt.Sprintf("Delete %s on this zcp service; %s=%s resolves once it is gone", apiKey, key, reference))
			}
		}
	}
	if present {
		return false, nil
	}
	if err := writeBearerReference(ctx, client, selfID, key, reference); err != nil {
		return false, err
	}
	return true, nil
}

// writeBearerReference writes key=reference on zcp's service selfID and waits
// for the platform's process: by its end the live env carries the reference
// resolved on a deployed pool (live, 2026-12-12). The value is the reference
// text, not a secret. A duplicate key is one zcp's own zerops.yaml bakes in.
func writeBearerReference(ctx context.Context, client platform.Client, selfID, key, reference string) error {
	proc, err := client.CreateServiceEnvVar(ctx, selfID, key, reference, false)
	if err != nil {
		if hasAPICode(err, apiCodeUserDataDuplicateKey) {
			return yamlOwnedKeyError(key, "this zcp service")
		}
		return fmt.Errorf("write %s on this zcp service: %w", key, err)
	}
	if proc == nil || proc.ID == "" {
		return nil
	}
	done, err := PollProcess(ctx, client, proc.ID, nil)
	if err != nil {
		return fmt.Errorf("write %s on this zcp service: %w", key, err)
	}
	if ProcessOutcomeOf(done.Status) != ProcessFinished {
		why := done.Status
		if done.FailReason != nil && *done.FailReason != "" {
			why += ": " + *done.FailReason
		}
		return platform.NewPlatformError(platform.ErrAPIError,
			fmt.Sprintf("Writing %s on this zcp service ended %s", key, why),
			"The platform's process did not finish; the reference is not in place")
	}
	return nil
}

// PoolBearer is pool's bearer as this container's live env carries it
// (liveBearer), "" while it carries none usable: in a Mate the live env is the
// one source of a pool's bearer (DP-3).
func PoolBearer(d LeaseDeps, pool string) (string, error) {
	token, _, err := liveBearer(d, pool)
	return token, err
}
