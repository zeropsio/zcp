package ops

import (
	"context"
	"fmt"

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
	if err := waitScale(ctx, d.Client, result.Process); err != nil {
		return fmt.Errorf("raise pool %s to minRam %g GB before it makes a container: %w", pool, want, err)
	}
	return nil
}

// writerMinCPU is the least minCpu a pool holds once a crew's writer works in
// it.
const writerMinCPU = 4

// holdWriterCores raises a shared-CPU pool's minCpu to writerMinCPU before a
// crew's writer gets its container, and returns why it could not: the platform
// adds no core to a shared container, so a writer's tests and browsers would
// keep the one it was born with. A higher minCpu, dedicated cores, which the
// platform does add, and every other bound stay as they are, and a maxCpu
// below the floor bounds the raise (docs/spec-workflows.md §8 DP-42).
func (d LeaseDeps) holdWriterCores(ctx context.Context, rp *resolvedPool) error {
	if bundle.MinRAMFloor(rp.svc.ServiceStackTypeInfo.ServiceStackTypeVersionName) == 0 {
		return nil // no container pool
	}
	want := writerMinCPU
	holds := func(scale *platform.CustomAutoscaling) bool {
		return scale != nil && (scale.CPUMode == cpuModeDedicated || int(scale.MinCPU) >= want)
	}
	if holds(rp.svc.CustomAutoscaling) {
		return nil
	}
	pool := rp.svc.Name
	current, err := d.Client.GetService(ctx, rp.svc.ID)
	if err != nil {
		return fmt.Errorf("read pool %s's minCpu for a crew's writer: %w", pool, err)
	}
	scale := effectiveAutoscaling(current)
	if scale != nil && scale.MaxCPU > 0 {
		want = min(want, int(scale.MaxCPU))
	}
	if holds(scale) {
		return nil
	}
	result, err := Scale(ctx, d.Client, d.ProjectID, pool, ScaleParams{MinCPU: &want})
	if err == nil {
		err = waitScale(ctx, d.Client, result.Process)
	}
	if err != nil {
		return fmt.Errorf("raise pool %s to minCpu %d for a crew's writer: %w", pool, want, err)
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
	change := ScaleParams{MinRAM: &want}
	if scale != nil && scale.MaxRAM > 0 && scale.MaxRAM < want {
		change.MaxRAM = &want
	}
	process, err := ScalingReplacement(stage, change).Send(ctx, client.SetAutoscaling)
	if err != nil {
		return fmt.Errorf("raise %s to minRam %g GB: %w", stage.Name, want, err)
	}
	if err := waitScale(ctx, client, process); err != nil {
		return fmt.Errorf("raise %s to minRam %g GB: %w", stage.Name, want, err)
	}
	return nil
}

func waitScale(ctx context.Context, client platform.Client, process *platform.Process) error {
	if process == nil || process.ID == "" {
		return nil
	}
	// A follow that stops before the raise ends is no success: its outcome
	// is unknown, and a migration that reads it so runs again next start.
	proc, err := FollowProcess(ctx, client, process.ID, nil)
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
