package main

import (
	"fmt"
	"os"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/runtime"
)

// notCrossedHint is the answer of every update verb in a Mate container that the release loader does not
// run yet: the in-place updater and the crossing to it are gone from this zcp (release loader design,
// D1 and §10a), and only an operator's crossing brings such a container to the loader.
const notCrossedHint = "this Mate container is not crossed to the release loader, and this zcp has no other updater; an operator crosses it: hq operator mate-command -- sudo zcp cross-loader"

// refuseNotCrossed answers verb in a container the loader does not run.
func refuseNotCrossed(verb string) int {
	fmt.Fprintf(os.Stderr, "%s: %s\n", verb, notCrossedHint)
	return 1
}

// runMateFuse is the old keep timer's ExecStart, `zcp mate fuse --<way>`. A crossed container wakes the
// loader; any other Mate container is told the one way on, and the timer's next round asks again.
func runMateFuse(_ []string) int {
	if loaderCrossed() {
		return wakeLoader("mate fuse")
	}
	rt := runtime.DetectFrom(mate.LiveLookup(mate.LiveEnvStorePath))
	if rt.InContainer && rt.MateEnabled {
		fmt.Fprintf(os.Stderr, "mate fuse: %s\n", notCrossedHint)
	}
	return 0
}

// isFile says whether path names a regular file: a build to place, not a version.
func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}
