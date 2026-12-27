package matestart

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
)

// mateFreeRAMMarker names the file in zcp's state dir that says this Mate's
// own service was brought to ops.MateMinFreeRAMGB once; a later hand choice of
// another reserve then stays.
const mateFreeRAMMarker = "mate-free-ram-1gb.done"

// mateFreeRAMRetries are the waits before each repeat of a failed attempt,
// and mateFreeRAMAttempt bounds one attempt (a read, a write and its process).
func mateFreeRAMRetries() []time.Duration {
	return []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute}
}

const mateFreeRAMAttempt = 3 * time.Minute

// holdMateFreeRAMOnce brings zcp's own service selfID to the Mate's minimum
// free RAM once per Mate (MS-FREERAM): with the marker in stateDir it does
// nothing; else it tries ops.HoldMateFreeRAM, repeating a failure after each
// of waits, and sets the marker on a write or on a service already there. A
// failure on every attempt is said to log and leaves the marker unset, so the
// next start tries again.
func holdMateFreeRAMOnce(ctx context.Context, client platform.Client, selfID, stateDir string, waits []time.Duration, log func(string)) {
	marker := filepath.Join(stateDir, mateFreeRAMMarker)
	if _, err := os.Stat(marker); err == nil || !errors.Is(err, os.ErrNotExist) {
		return
	}
	var err error
	for attempt := 0; ; attempt++ {
		var written bool
		written, err = holdMateFreeRAMAttempt(ctx, client, selfID)
		if err == nil {
			if written {
				log(fmt.Sprintf("set zcp's own minimum free RAM to %g GB / %g %%", ops.MateMinFreeRAMGB, ops.MateMinFreeRAMPercent))
			}
			break
		}
		if attempt == len(waits) {
			log(fmt.Sprintf("zcp's own minimum free RAM, tried %d times, is left for the next start: %s", attempt+1, platform.WordsOf(err)))
			return
		}
		select {
		case <-ctx.Done():
			log(fmt.Sprintf("zcp's own minimum free RAM is left for the next start: %s", platform.WordsOf(err)))
			return
		case <-time.After(waits[attempt]):
		}
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		log(fmt.Sprintf("zcp's own minimum free RAM is set, its marker is not: %v", err))
		return
	}
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		log(fmt.Sprintf("zcp's own minimum free RAM is set, its marker is not: %v", err))
	}
}

func holdMateFreeRAMAttempt(ctx context.Context, client platform.Client, selfID string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, mateFreeRAMAttempt)
	defer cancel()
	written, err := ops.HoldMateFreeRAM(ctx, client, selfID)
	if err != nil {
		return false, fmt.Errorf("hold mate free RAM: %w", err)
	}
	return written, nil
}
