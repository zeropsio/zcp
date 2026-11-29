package ops

import (
	"context"
	"errors"
	"fmt"

	"github.com/zeropsio/zcp/internal/topology"
)

// errVersionRunLauncherGone is the failure of a run whose launching process
// died while the run was starting.
var errVersionRunLauncherGone = errors.New("the launch ended before the version started (zcp or its container restarted). Run this version again")

// FailOrphanedVersionRuns ends as failed every starting run whose launch lock
// is free — its launcher died: a restart, a kill, a container restart — and
// hands back its places, so no such run stays starting in runs[] and in
// replay with its places held. A run whose launcher still runs is left to it.
func FailOrphanedVersionRuns(ctx context.Context, d VersionRunDeps) error {
	records, err := readVersionRuns(d.StateDir)
	if err != nil {
		return fmt.Errorf("read version runs: %w", err)
	}
	// A cancelled context makes the lock a single try.
	try, cancel := context.WithCancel(ctx)
	cancel()
	var failures []error
	for _, rec := range records {
		if rec.Run.State != topology.VersionRunStarting {
			continue
		}
		unlock, err := lockVersionRunLaunch(try, d.StateDir, rec.Run.ID)
		if errors.Is(err, context.Canceled) {
			continue
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if _, err := finishVersionRunFailure(ctx, d, rec.Run.ID, errVersionRunLauncherGone); err != nil {
			failures = append(failures, fmt.Errorf("end orphaned run %s: %w", rec.Run.ID, err))
		}
		unlock()
	}
	return errors.Join(failures...)
}
