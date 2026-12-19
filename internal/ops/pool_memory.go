package ops

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
)

// holdPoolMemory raises the pool's minRam to its type's floor
// (bundle.MinRAMFloor) when it is lower and waits for the change, so a
// container the pool makes after it is born with the floor; a higher minRam and
// every other bound stay as they are, and a maxRam below the floor bounds the
// raise. It runs before every orchestrator call that can make a container
// (docs/spec-workflows.md §8 DP-42). The pool as it was listed answers for a
// minRam already there; the direct read decides a raise, since the listing
// lags.
func (d LeaseDeps) holdPoolMemory(ctx context.Context, rp *resolvedPool) error {
	want := bundle.MinRAMFloor(rp.svc.ServiceStackTypeInfo.ServiceStackTypeVersionName)
	if listed := rp.svc.CustomAutoscaling; want == 0 || (listed != nil && listed.MinRAM >= want) {
		return nil
	}
	pool := rp.svc.Name
	current, err := d.Client.GetService(ctx, rp.svc.ID)
	if err != nil {
		return fmt.Errorf("read pool %s's minRam before it makes a container: %w", pool, err)
	}
	if scale := effectiveAutoscaling(current); scale != nil {
		if scale.MaxRAM > 0 {
			want = min(want, scale.MaxRAM)
		}
		if scale.MinRAM >= want {
			return nil
		}
	}
	result, err := Scale(ctx, d.Client, d.ProjectID, pool, ScaleParams{MinRAM: &want})
	if err != nil {
		return fmt.Errorf("raise pool %s (status %s) to minRam %g GB before it makes a container: %w", pool, current.Status, want, err)
	}
	if err := waitMemoryScale(ctx, d.Client, result.Process); err != nil {
		return fmt.Errorf("raise pool %s to minRam %g GB before it makes a container: %w", pool, want, err)
	}
	return nil
}

// holdStageMemory sets the stage's RAM floor before a new deploy. The stage
// lock orders this write with other stand-up and Preview deploys.
func holdStageMemory(ctx context.Context, client platform.Client, stage *platform.ServiceStack) error {
	want := bundle.RuntimeMinRAMFloor(stage.ServiceStackTypeInfo.ServiceStackTypeVersionName)
	scale := effectiveAutoscaling(stage)
	if want == 0 || (scale != nil && scale.MinRAM >= want) {
		return nil
	}
	params := platform.AutoscalingParams{ServiceMode: stage.Mode, VerticalMinRAM: &want}
	if scale != nil && scale.MaxRAM > 0 && scale.MaxRAM < want {
		params.VerticalMaxRAM = &want
	}
	fillOmittedAutoscaling(&params, stage.CustomAutoscaling, false, false)
	process, err := client.SetAutoscaling(ctx, stage.ID, params)
	if err != nil {
		return fmt.Errorf("raise %s to minRam %g GB: %w", stage.Name, want, err)
	}
	if err := waitMemoryScale(ctx, client, process); err != nil {
		return fmt.Errorf("raise %s to minRam %g GB: %w", stage.Name, want, err)
	}
	return nil
}

func waitMemoryScale(ctx context.Context, client platform.Client, process *platform.Process) error {
	if process == nil || process.ID == "" {
		return nil
	}
	proc, err := FollowProcess(ctx, client, process.ID, nil)
	var running *StillRunningError
	if errors.As(err, &running) {
		// Zerops accepted the raise and its process applies it: no failure.
		fmt.Fprintf(os.Stderr, "[zcp] memory scale: %v\n", running)
		return nil
	}
	if err != nil {
		return fmt.Errorf("wait for scaling: %w", err)
	}
	if ProcessOutcomeOf(proc.Status) != ProcessFinished {
		return fmt.Errorf("scaling process ended %s", proc.Status)
	}
	return nil
}

// holdPoolMemoryToAcquire is holdPoolMemory before an acquire: a pool that is
// not running may refuse the raise, and its orchestrator still answers for
// itself — a free container it can hand out, or why it cannot (DP-9, DP-10).
func (d LeaseDeps) holdPoolMemoryToAcquire(ctx context.Context, rp *resolvedPool) error {
	if err := d.holdPoolMemory(ctx, rp); err != nil && rp.svc.IsLive() {
		return err
	}
	return nil
}
