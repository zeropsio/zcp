package main

import (
	"fmt"
	"os"

	zcpinit "github.com/zeropsio/zcp/internal/init"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/runtime"
)

// runMateReconcile is `zcp mate reconcile`: the container-owned init steps, run by the in-place
// updater from the new last-good right after it commits a zcp (design §2.1, C9). The runtime comes
// from the live env store, since the updater's unit does not carry the container's env; each step
// writes a file only when its content differs, so a reconcile with nothing new changes nothing.
func runMateReconcile(args []string) int {
	if _, code, done := commandFlags("usage: zcp mate reconcile", args); done {
		return code
	}
	rt := runtime.DetectFrom(mate.LiveLookup(mate.LiveEnvStorePath))
	if !rt.InContainer || !rt.MateEnabled {
		fmt.Fprintln(os.Stderr, "zcp mate reconcile only runs inside a Mate container")
		return 1
	}
	// Today's updater runs this right after it commits this zcp: the crossing starts here, and the
	// crossing stops today's updater with this process in it.
	if !loaderCrossed() {
		crossOrToday("mate reconcile", liveCrossDeps(func() int { return 0 }))
	}
	if err := zcpinit.Run(mate.WorkspaceDir, rt, initOptions()...); err != nil {
		fmt.Fprintf(os.Stderr, "mate reconcile: %v\n", err)
		return 1
	}
	return 0
}
