package tools

import (
	"context"
	"fmt"
	"slices"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

// KeepMatePools wakes every stopped dev pool of the Mate's parts when a turn
// starts in the Mate (docs/spec-mate.md §2.8f), read from the state file the
// Mate's server replaces each time whether a turn runs changes: the agent
// works in its leases over ssh, so its pools wake before it needs them. It
// asks HQ nothing.
func KeepMatePools(ctx context.Context, env func() func(string) string, log func(string)) {
	rt := runtime.DetectFrom(env())
	if !rt.InContainer || !rt.MateEnabled {
		return
	}
	state := hqIdentity(rt).State
	changed := watchMateState(ctx, state.Watch, func(err error) {
		log(fmt.Sprintf("a turn starting wakes no dev pool: the Mate's state file is not watched (%v)", err))
	})
	deps := liveDevGitDeps(env, log)
	keepMatePools(ctx, changed, state.Named, func(ctx context.Context) {
		if d, ok := deps(ctx); ok {
			for _, line := range wakeMatePools(ctx, d) {
				log("dev pools: " + line)
			}
		}
	})
}

// keepMatePools wakes (wake) at its start and on each wake from changed
// whose file says a turn started (turnStarted), until ctx ends or changed
// closes.
func keepMatePools(ctx context.Context, changed <-chan struct{}, named func() hq.MateStateNamed, wake func(context.Context)) {
	var previous *hq.MateTurn
	look := func() {
		turn, ok := named().Turn()
		if !ok {
			previous = nil
			return
		}
		started := turnStarted(previous, turn)
		previous = &turn
		if started {
			wake(ctx)
		}
	}
	look()
	for {
		select {
		case <-ctx.Done():
			return
		case _, open := <-changed:
			if !open {
				return
			}
			look()
		}
	}
}

// turnStarted is whether the state file's turn says a turn started since the
// one before (previous, nil before one): it runs, and the one before did
// not, or ran from another moment (a stop and start between two reads).
func turnStarted(previous *hq.MateTurn, turn hq.MateTurn) bool {
	return turn.Running && (previous == nil || !previous.Running || !previous.At.Equal(turn.At))
}

// wakeMatePools wakes each pool of the Mate's parts (ops.WakePools: on one
// that runs, its leases are mounted back) and then writes what runs.
func wakeMatePools(ctx context.Context, d devGitDeps) []string {
	metas, err := workflow.ListServiceMetas(d.stateDir)
	if err != nil {
		return []string{fmt.Sprintf("could not read the pairs: %v", err)}
	}
	var pools []string
	for _, part := range mateRunParts(metas) {
		if part.pool != "" && !slices.Contains(pools, part.pool) {
			pools = append(pools, part.pool)
		}
	}
	if len(pools) == 0 {
		return nil
	}
	var lines []string
	for _, woken := range ops.WakePools(ctx, d.leaseDeps(), pools) {
		if line := woken.Line(); line != "" {
			lines = append(lines, line)
		}
	}
	publishMateRuns(ctx, d.client, d.rt.ProjectID, d.stateDir, d.rt)
	return lines
}
