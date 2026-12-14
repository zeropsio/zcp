package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	"github.com/zeropsio/zcp/internal/crossing"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/update"
)

// notCrossedHint is the answer in a Mate container the release loader does not run yet and this zcp
// cannot cross itself (it carries no loader files that verify, or today's updater committed no zcp
// there): the in-place updater is gone from this zcp (release loader design, D1 and §10a).
const notCrossedHint = "this Mate container is not crossed to the release loader and this zcp cannot cross it; an operator crosses it: hq operator mate-command -- sudo zcp cross-loader"

// TODO(2027-01-14): remove this legacy self-crossing (selfCross, its callers in init, update, mate fuse,
// mate update and mate pin, and its tests) about a month after the cut, once
// `hq operator crossing --show not-crossed` lists no Mate; the operator's `zcp cross-loader` stays.

// selfCrossDeps are what selfCross reads and starts.
type selfCrossDeps struct {
	mateContainer func() bool  // a container with the Mate enabled
	crossed       func() bool  // the release loader runs this container
	today         func() bool  // today's updater committed a zcp here (its last-good)
	carried       func() error // this zcp's loader files verify
	start         func() error // the crossing's transient unit is started, not awaited
}

func liveSelfCrossDeps() selfCrossDeps {
	return selfCrossDeps{
		mateContainer: func() bool {
			rt := runtime.DetectFrom(mate.LiveLookup(mate.LiveEnvStorePath))
			return rt.InContainer && rt.MateEnabled
		},
		crossed: func() bool { return loaderCrossed() },
		today:   func() bool { return update.MateStore().Crossed() },
		carried: func() error { return crossing.Carried().Verify() },
		start:   startCrossing,
	}
}

// selfCross crosses an uncrossed Mate container from the first verb this zcp runs there (Karel 12-14):
// this zcp has no in-place updater, so the old timers' `zcp update run` (the first one after the run that
// committed this zcp) and `zcp mate fuse`, `zcp init` at a container start and a person's update verb each start the
// operator's crossing (`zcp cross-loader run`) in its transient unit and return without waiting for it.
// A crossing refused before install leaves today's server serving and its timers running, so the next of
// these verbs starts it again; while one runs, systemd refuses a second unit of its name. It answers
// whether a crossing started.
func selfCross(verb string, d selfCrossDeps, stderr io.Writer) bool {
	if !d.mateContainer() || d.crossed() {
		return false
	}
	if !d.today() {
		fmt.Fprintf(stderr, "%s: %s (today's updater committed no zcp here)\n", verb, notCrossedHint)
		return false
	}
	if err := d.carried(); err != nil {
		fmt.Fprintf(stderr, "%s: %s (%v)\n", verb, notCrossedHint, err)
		return false
	}
	if err := d.start(); err != nil {
		fmt.Fprintf(stderr, "%s: crossing to the release loader did not start: %v; the next start or update tries again\n", verb, err)
		return false
	}
	fmt.Fprintf(stderr, "%s: crossing this Mate container to the release loader (journalctl -u %s)\n", verb, crossing.Unit)
	return true
}

// startCrossing starts `zcp cross-loader run` of this zcp in the crossing's transient unit, outside every
// unit the crossing retires, and does not wait for it.
func startCrossing() error {
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find zcp: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(self); err == nil {
		self = resolved
	}
	//nolint:gosec // fixed argv: this zcp's own path and constant verbs
	cmd := exec.CommandContext(context.Background(), "sudo", "systemd-run", "--unit="+crossing.Unit, "--collect", "--quiet",
		"--property=RuntimeMaxSec="+crossTimeout.String(), self, "cross-loader", crossRunVerb)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	return cmd.Run()
}

// crossOrRefuse answers a person's update verb in a container the loader does not run: it starts the
// crossing (selfCross) and says to repeat the verb once it ends; exit 1 either way, since the verb did
// not run.
func crossOrRefuse(verb string) int {
	if selfCross(verb, liveSelfCrossDeps(), os.Stderr) {
		fmt.Fprintf(os.Stderr, "%s: run it again once the crossing ends (zcp mate status)\n", verb)
	}
	return 1
}

// runMateFuse is the old keep timer's ExecStart, `zcp mate fuse --<way>`. A crossed container wakes the
// loader; any other Mate container starts its crossing.
func runMateFuse(_ []string) int {
	if loaderCrossed() {
		return wakeLoader("mate fuse")
	}
	selfCross("mate fuse", liveSelfCrossDeps(), os.Stderr)
	return 0
}

// legacyUpdateUsage is `zcp update`'s command line in a Mate container, crossed or not.
const legacyUpdateUsage = "usage: zcp update [--wait] [--request <id>] [vX.Y.Z | <dev zcp binary>]"

// checkLegacyUpdateArgs reads `zcp update`'s command line in an uncrossed Mate container before the
// crossing it starts, which is not undone: a help request prints the usage, a line the loader would refuse
// (an unknown flag, two positionals, a positional that is neither a release nor a file) fails; done tells
// the caller to return code.
func checkLegacyUpdateArgs(args []string) (code int, done bool) {
	if slices.ContainsFunc(args, isHelpArg) {
		fmt.Fprintln(os.Stdout, legacyUpdateUsage)
		return 0, true
	}
	a, err := splitArgs(args, []string{"--wait"}, []string{"--request"})
	switch {
	case err != nil:
	case len(a.positional) > 1:
		err = errors.New("one version or dev binary at most")
	case len(a.positional) == 1 && !update.IsRelease(a.positional[0]) && !isFile(a.positional[0]):
		err = fmt.Errorf("%s is neither a release version (vX.Y.Z) nor a file", a.positional[0])
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "update: %v\n%s\n", err, legacyUpdateUsage)
		return 2, true
	}
	return 0, false
}

// crossingRuns says whether the crossing's transient unit runs now (a second verb then starts none).
func crossingRuns() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	//nolint:gosec // constant argv: the unit name is a package constant
	return exec.CommandContext(ctx, "systemctl", "is-active", "--quiet", crossing.Unit+".service").Run() == nil
}

// isFile says whether path names a regular file: a build to place, not a version.
func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}
