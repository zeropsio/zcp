package main

import (
	"fmt"
	"os"
	"path/filepath"

	zcpinit "github.com/zeropsio/zcp/internal/init"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/server"
)

// crossToUpdater runs the crossing with this binary as the store's seed.
func crossToUpdater() error {
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find zcp: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(self); err == nil {
		self = resolved
	}
	return zcpinit.Cross(self, server.Version)
}

// runMateFuse is the old keep timer's ExecStart, `zcp mate fuse --<way>`: in this zcp only the
// crossing, retried every 60-90 s while that timer is left (design Part 5).
func runMateFuse(_ []string) int {
	if loaderCrossed() {
		return wakeLoader("mate fuse")
	}
	rt := runtime.DetectFrom(mate.LiveLookup(mate.LiveEnvStorePath))
	if !rt.InContainer || !rt.MateEnabled {
		return 0
	}
	return crossOrToday("mate fuse", liveCrossDeps(func() int {
		if err := crossToUpdater(); err != nil {
			fmt.Fprintf(os.Stderr, "crossing to the in-place updater: %v\n", err)
			return 1
		}
		return 0
	}))
}
