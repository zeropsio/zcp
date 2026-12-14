package main

import (
	"fmt"
	"os"

	zcpinit "github.com/zeropsio/zcp/internal/init"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/update"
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
	// After a Mate turned off and on again no updater is left to run this (removeUpdater took its
	// store): `zcp init` births the container, and a unit registered here first would make it look
	// held (todayPaths) and strand it (review 12-14).
	if !loaderCrossed() && !update.MateStore().Crossed() {
		fmt.Fprintln(os.Stderr, "mate reconcile: no updater committed a zcp here; run zcp init, which installs the release loader")
		return 1
	}
	// No crossing starts here: today's updater runs this in the middle of its run, which goes on to its
	// offers and the round's end; its timer's next `zcp update run` (this zcp) crosses once it ended.
	if err := zcpinit.Run(mate.WorkspaceDir, rt, initOptions()...); err != nil {
		fmt.Fprintf(os.Stderr, "mate reconcile: %v\n", err)
		return 1
	}
	return 0
}
