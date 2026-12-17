package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/zeropsio/zcp/internal/crossing"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/update"
)

// notCrossedHint is the answer in a Mate container the release loader does not run yet and this zcp
// cannot cross itself (it carries no loader files that verify, or today's updater committed no zcp
// there): the in-place updater is gone from this zcp (release loader design, D1 and §10a).
const notCrossedHint = "this Mate container is not crossed to the release loader and this zcp cannot cross it; an operator crosses it: hq operator mate-command -- sudo zcp cross-loader"

// TODO(2027-01-14): remove this legacy self-crossing (selfCross in `zcp update run`, nudgeTick in init,
// update, mate fuse, mate update and mate pin, and their tests) about a month after the cut, once
// `hq operator crossing --show not-crossed` lists no Mate; the operator's `zcp cross-loader` stays.

// selfCrossDeps are what selfCross reads and starts.
type selfCrossDeps struct {
	mateContainer func() bool  // a container with the Mate enabled
	crossed       func() bool  // the release loader runs this container
	today         func() bool  // today's updater committed a zcp here (its last-good)
	carried       func() error // this zcp's loader files verify
	start         func() error // the crossing's transient unit is started, not awaited
	tick          func() error // today's updater's tick (zcp-update.service) is started, not awaited
	mateContract  func() error // the committed Mate declares the loader's contract
}

func liveSelfCrossDeps() selfCrossDeps {
	return selfCrossDeps{
		mateContainer: func() bool {
			rt := runtime.DetectFrom(mate.LiveLookup(mate.LiveEnvStorePath))
			return rt.InContainer && rt.MateEnabled
		},
		crossed:      func() bool { return loaderCrossed() },
		today:        func() bool { return update.MateStore().Crossed() },
		carried:      func() error { return crossing.Carried().Verify() },
		start:        startCrossing,
		tick:         startTick,
		mateContract: committedMateContract,
	}
}

// committedMateContract refuses a committed Mate that declares no mate.contract, which the crossing
// refuses too; no committed Mate is no refusal here (the crossing names it).
func committedMateContract() error {
	v, err := mate.LastGoodVersion()
	if err != nil {
		return nil //nolint:nilerr // no committed Mate: the crossing itself names it
	}
	c, err := mate.DeclaredContract(mate.VersionDir(v))
	if err != nil {
		return fmt.Errorf("the committed Mate %s: %w", v, err)
	}
	if c < 1 {
		return fmt.Errorf("the committed Mate %s declares no mate.contract", v)
	}
	return nil
}

// crossBlocker names what keeps this uncrossed Mate container, where today's updater committed a zcp, from
// crossing for good: this zcp carries no loader that verifies, or the committed Mate declares no contract.
// `zcp mate status --local` fails on it, and that is today's updater's judge of a zcp it committed
// (healthy: a smoke of that verb), so today's updater rolls such a zcp back and stays the container's
// update owner instead of handing it to a zcp that can neither update nor cross (review 12-14).
func crossBlocker(d selfCrossDeps) error {
	if !d.mateContainer() || d.crossed() || !d.today() {
		return nil
	}
	if carriedErr := d.carried(); carriedErr != nil {
		return fmt.Errorf("this zcp carries no release loader that verifies: %w", carriedErr)
	}
	return d.mateContract()
}

// uncrossedHere answers whether this zcp may cross this container itself: a Mate container the loader does
// not run, where today's updater committed a zcp and this zcp carries loader files that verify. A container
// it cannot cross is named with the operator's crossing; a crossed or Mate-less one is left alone, quietly.
func uncrossedHere(verb string, d selfCrossDeps, stderr io.Writer) bool {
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
	return true
}

// selfCross crosses an uncrossed Mate container from today's updater's own tick, `zcp update run` in
// zcp-update.service, the one verb that starts a crossing (maintainer 12-14, lead 12-14): this zcp has no
// in-place updater, and a tick runs beside no run of today's updater, since systemd runs one of that
// service at a time. It starts the operator's crossing (`zcp cross-loader run`) in its transient unit and
// does not wait for it. A crossing refused before install leaves today's server serving and its timer
// running, so the next tick starts it again; while one runs, systemd refuses a second unit of its name.
// It answers whether a crossing started.
func selfCross(d selfCrossDeps, stderr io.Writer) bool {
	const verb = "update run"
	if !uncrossedHere(verb, d, stderr) {
		return false
	}
	if err := d.start(); err != nil {
		fmt.Fprintf(stderr, "%s: crossing to the release loader did not start: %v; the next tick tries again\n", verb, err)
		return false
	}
	fmt.Fprintf(stderr, "%s: crossing this Mate container to the release loader (journalctl -u %s)\n", verb, crossing.Unit)
	return true
}

// nudgeTick answers every other verb that would cross (init at a container start, a person's update verbs,
// the old fuse timer): it starts no crossing, only today's updater's tick sooner than its timer would, and
// says the container crosses on that tick. A verb's command line is never read for it: the tick crosses
// within a minute whatever the line said. It answers whether it nudged.
func nudgeTick(verb string, d selfCrossDeps, stderr io.Writer) bool {
	if !uncrossedHere(verb, d, stderr) {
		return false
	}
	if err := d.tick(); err != nil {
		fmt.Fprintf(stderr, "%s: today's updater's tick did not start now (%v); its timer runs it within a minute\n", verb, err)
	}
	fmt.Fprintf(stderr, "%s: this Mate container crosses to the release loader on today's updater's next tick (<=60 s; journalctl -u zcp-update -u %s)\n", verb, crossing.Unit)
	return true
}

// startTick starts today's updater's service now and does not wait; a run under way makes it a no-op.
func startTick() error {
	return exec.CommandContext(context.Background(), "sudo", "systemctl", "start", "--no-block", "zcp-update.service").Run()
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

// crossOrRefuse answers a person's update verb in a container the loader does not run: it nudges the tick
// that crosses it (nudgeTick) and says to repeat the verb once it crossed; exit 1 either way, since the verb
// did not run.
func crossOrRefuse(verb string) int {
	if nudgeTick(verb, liveSelfCrossDeps(), os.Stderr) {
		fmt.Fprintf(os.Stderr, "%s: run it again once the crossing ends (zcp mate status)\n", verb)
	}
	return 1
}

// runMateFuse is the old keep timer's ExecStart, `zcp mate fuse --<way>`. A crossed container wakes the
// loader; any other Mate container nudges the tick that crosses it.
func runMateFuse(_ []string) int {
	if loaderCrossed() {
		return wakeLoader("mate fuse")
	}
	nudgeTick("mate fuse", liveSelfCrossDeps(), os.Stderr)
	return 0
}

// isFile says whether path names a regular file: a build to place, not a version.
func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}
