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
	if result.Process == nil || result.Process.ID == "" {
		return nil
	}
	proc, err := PollProcess(ctx, d.Client, result.Process.ID, nil)
	if err != nil {
		return fmt.Errorf("raise pool %s to minRam %g GB before it makes a container: %w", pool, want, err)
	}
	if proc.Status != platform.ProcessStatusFinished {
		return fmt.Errorf("raise pool %s to minRam %g GB before it makes a container: scaling process %s ended %s", pool, want, proc.ID, proc.Status)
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
