package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/zeropsio/zcp/internal/crossing"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/loader"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/update"
)

// crossRunVerb and crossReinstallVerb are the verbs the transient unit runs: `zcp cross-loader run`
// and `zcp cross-loader reinstall`.
const (
	crossRunVerb       = "run"
	crossReinstallVerb = "reinstall"
)

// crossTimeout bounds one crossing: mate-boot install and the unit changes.
const crossTimeout = 10 * time.Minute

// runCrossLoader is `zcp cross-loader`: it hands the crossing to a transient unit, outside every unit
// the crossing retires (section 20.1 rule 2), and waits for it. `zcp cross-loader run` is that unit's
// ExecStart. `zcp cross-loader --reinstall` re-runs mate-boot install from the carried files on a
// crossed container (section 10a), in the same transient unit.
func runCrossLoader(args []string) int {
	if len(args) == 1 && args[0] == crossRunVerb {
		return runCrossing(os.Stderr, false)
	}
	if len(args) == 1 && args[0] == crossReinstallVerb {
		return runCrossing(os.Stderr, true)
	}
	set, code, done := commandFlags("usage: zcp cross-loader [--reinstall]", args, "--reinstall")
	if done {
		return code
	}
	verb := crossRunVerb
	if set["--reinstall"] {
		if !loader.Container().Crossed() {
			fmt.Fprintf(os.Stderr, "cross-loader: %v\n", crossing.ErrNotCrossed)
			return 1
		}
		verb = crossReinstallVerb
	}
	if err := handOffCrossing(verb); err != nil {
		fmt.Fprintf(os.Stderr, "cross-loader: %v\n", err)
		return 1
	}
	return 0
}

// handOffCrossing starts the crossing in its transient unit and waits for its end. The caller may be
// in a unit the crossing stops (today's updater): then this process ends with that unit, and the
// crossing goes on.
func handOffCrossing(verb string) error {
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find zcp: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(self); err == nil {
		self = resolved
	}
	ctx, cancel := context.WithTimeout(context.Background(), crossTimeout)
	defer cancel()
	//nolint:gosec // fixed argv: this zcp's own path and constant verbs
	cmd := exec.CommandContext(ctx, "sudo", "systemd-run", "--unit="+crossing.Unit, "--collect", "--wait", "--quiet",
		"--property=TimeoutStartSec="+crossTimeout.String(), self, "cross-loader", verb)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("the crossing unit %s: %w (journalctl -u %s)", crossing.Unit, err, crossing.Unit)
	}
	return nil
}

// runCrossing is the crossing (or the reinstall) itself, run as root in its transient unit.
func runCrossing(log io.Writer, reinstall bool) int {
	stage, err := os.MkdirTemp("", "mate-cross-")
	if err != nil {
		fmt.Fprintf(log, "cross-loader: %v\n", err)
		return 1
	}
	defer os.RemoveAll(stage)
	ctx, cancel := context.WithTimeout(context.Background(), crossTimeout)
	defer cancel()
	h := crossing.Host{
		Store: loader.Container(), UnitDir: "/etc/systemd/system", StageDir: stage,
		Home: update.MateHome, ZCPLink: "/usr/local/bin/zcp",
		Run: func(ctx context.Context, name string, args ...string) error {
			cmd := exec.CommandContext(ctx, name, args...)
			cmd.Stdout, cmd.Stderr = log, log
			return cmd.Run()
		},
		Log: func(s string) { fmt.Fprintln(log, "cross-loader: "+s) },
	}
	if reinstall {
		if err := crossing.Reinstall(ctx, h, crossing.Carried()); err != nil {
			fmt.Fprintf(log, "cross-loader: %v\n", err)
			return 1
		}
		return 0
	}
	old := func() (crossing.Old, error) { return oldUpdater(update.MateStore(), time.Now()) }
	if err := crossing.Cross(ctx, h, crossing.Carried(), old, newRequestID); err != nil {
		fmt.Fprintf(log, "cross-loader: %v\n", err)
		return 1
	}
	return 0
}

// oldUpdater reads what today's updater and Mate stores know for import.json: the committed
// (last-good) versions, the rollback marks, the dev pin and the pending requests.
func oldUpdater(store update.Store, now time.Time) (crossing.Old, error) {
	rec, err := store.ReadRecord()
	if err != nil {
		return crossing.Old{}, err
	}
	if rec.Phase != "" && rec.Phase != update.PhaseIdle {
		// The crossing waits for today's transaction to end, so it imports a committed state.
		return crossing.Old{}, fmt.Errorf("today's updater is mid-transaction (%s %s %s); crossing at its next run", rec.Phase, rec.What, rec.To)
	}
	o := crossing.Old{FailedMate: rec.FailedMate, FailedZCP: rec.FailedZCP, FailedAt: rec.At, Now: now}
	if v, err := mate.LastGoodVersion(); err == nil {
		o.MateVersion, o.MatePath = v, mate.VersionDir(v)
	} else if v, err := mate.InstalledVersion(); err == nil {
		o.MateVersion, o.MatePath = v, mate.VersionDir(v)
	}
	if v := store.LastGood(); v != "" {
		bin := store.Binary(v)
		sum, err := fileSHA256(bin)
		if err != nil {
			return crossing.Old{}, fmt.Errorf("last-good zcp %s: %w", v, err)
		}
		o.ZCPVersion, o.ZCPPath, o.ZCPSHA256 = v, bin, sum
	}
	if pin, ok := mate.ActiveDevPin(now); ok {
		o.PinReason, o.PinUntil = pin.Reason, pin.Until
	}
	_, reqs := store.Requests()
	for _, r := range reqs {
		c := loader.ComponentZCP
		if r.What == update.WhatMate {
			c = loader.ComponentMate
		}
		o.Requests = append(o.Requests, crossing.OldRequest{Component: c, To: r.To})
	}
	return o, nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// crossDeps are what a caller of the crossing needs: the carried files, HQ's switch, the hand-off and
// today's way.
type crossDeps struct {
	assets   func() crossing.Assets
	verify   func(crossing.Assets) error
	mayCross func() (bool, error)
	handoff  func() error
	today    func() int // today's updater path, when this zcp cannot cross
	log      io.Writer
}

// crossOrToday crosses to the loader when this zcp carries one; a zcp without one, or a crossing
// that fails before it retires today's units, keeps today's way, so the container is never left
// without an updater.
func crossOrToday(what string, d crossDeps) int {
	a := d.assets()
	if !a.Present() {
		return d.today()
	}
	if err := d.verify(a); err != nil {
		fmt.Fprintf(d.log, "%s: the carried loader does not verify: %v; keeping today's updater\n", what, err)
		return d.today()
	}
	// HQ opens the crossing per organisation (section 10a); off, no answer or an error keeps today's
	// updater, which asks again at its next run. Off is the default, so it says nothing.
	if ok, err := d.mayCross(); err != nil {
		fmt.Fprintf(d.log, "%s: HQ's crossing switch: %v; keeping today's updater\n", what, err)
		return d.today()
	} else if !ok {
		return d.today()
	}
	if err := d.handoff(); err != nil {
		fmt.Fprintf(d.log, "%s: crossing to the release loader: %v; keeping today's updater\n", what, err)
		return d.today()
	}
	return 0
}

func liveCrossDeps(today func() int) crossDeps {
	return crossDeps{
		assets: crossing.Carried, verify: crossing.Assets.Verify, mayCross: liveMayCross,
		handoff: func() error { return handOffCrossing(crossRunVerb) }, today: today, log: os.Stderr,
	}
}

// crossSwitchTimeout bounds the ask of HQ's crossing switch.
const crossSwitchTimeout = 15 * time.Second

// liveMayCross asks this Mate's HQ, with its project key, whether its organisation may cross.
func liveMayCross() (bool, error) {
	c, err := hq.Open(&http.Client{Timeout: crossSwitchTimeout}, mate.HQIdentity(mate.LiveLookup(mate.LiveEnvStorePath)))
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), crossSwitchTimeout)
	defer cancel()
	return c.Bounded(5*time.Second, 10*time.Second).MayCross(ctx)
}

// newRequestID names an imported request; a failed random read leaves a time-based id, unique enough
// for the few requests one crossing carries.
func newRequestID() string {
	if id, err := loader.NewID(); err == nil {
		return id
	}
	return fmt.Sprintf("imported-%d", time.Now().UnixNano())
}
