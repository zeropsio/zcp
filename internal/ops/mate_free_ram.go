package ops

import (
	"context"
	"fmt"

	"github.com/zeropsio/zcp/internal/platform"
)

// A Mate's own zcp service keeps 1 GB / 10 % of its granted RAM free (Zerops
// minFreeResource), so its cgroup's memory.high sits 1 GiB below its grant;
// zcp@1's 2 GB left a Mate at its 2 GB floor with 0.5 GiB to use. Its minRam
// is held at 2 GB or more, since a lower floor lets the grant fall to usage
// plus the reserve and memory.high with it (MF-BLOCK; once per Mate: tools'
// MS-FREERAM).
const (
	MateMinFreeRAMGB      = 1.0
	MateMinFreeRAMPercent = 10.0
	mateMinRAMFloorGB     = 2.0
)

// HoldMateFreeRAM reads zcp's own service serviceID and, when its own
// minFreeResource is not MateMinFreeRAMGB / MateMinFreeRAMPercent, writes the
// whole autoscaling block back with those two values (and minRam raised to
// the floor when lower) and waits for the platform's process. It answers
// whether it wrote. The write is the same block on every call, so a repeat
// after a failure is safe.
func HoldMateFreeRAM(ctx context.Context, client platform.Client, serviceID string) (bool, error) {
	svc, err := client.GetService(ctx, serviceID)
	if err != nil {
		return false, fmt.Errorf("read zcp's own autoscaling: %w", err)
	}
	request, write := mateFreeRAMParams(svc)
	if !write {
		return false, nil
	}
	process, err := request.Send(ctx, client.SetAutoscaling)
	if err != nil {
		return false, fmt.Errorf("set zcp's own minimum free RAM to %g GB / %g %%: %w", MateMinFreeRAMGB, MateMinFreeRAMPercent, err)
	}
	if err := waitMemoryScale(ctx, client, process); err != nil {
		return false, fmt.Errorf("set zcp's own minimum free RAM to %g GB / %g %%: %w", MateMinFreeRAMGB, MateMinFreeRAMPercent, err)
	}
	return true, nil
}

func mateFreeRAMParams(svc *platform.ServiceStack) (ScalingRequest, bool) {
	cur := svc.CustomAutoscaling
	if cur != nil && cur.MinFreeRAMGB == MateMinFreeRAMGB && cur.MinFreeRAMPercent == MateMinFreeRAMPercent {
		return ScalingRequest{}, false
	}
	gb, pct := MateMinFreeRAMGB, MateMinFreeRAMPercent
	change := ScaleParams{MinFreeRAMGB: &gb, MinFreeRAMPercent: &pct}
	if cur == nil || (cur.MinRAM < mateMinRAMFloorGB && (cur.MaxRAM == 0 || cur.MaxRAM >= mateMinRAMFloorGB)) {
		floor := mateMinRAMFloorGB
		change.MinRAM = &floor
	}
	return ScalingReplacement(svc, change), true
}
