package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/zeropsio/zcp/internal/crossing"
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
		"--property=RuntimeMaxSec="+crossTimeout.String(), self, "cross-loader", verb)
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
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintf(log, "cross-loader: find zcp: %v\n", err)
		return 1
	}
	if resolved, rerr := filepath.EvalSymlinks(self); rerr == nil {
		self = resolved
	}
	old := func() (crossing.Old, error) { return oldUpdater(update.MateStore(), time.Now(), self) }
	if err := crossing.Cross(ctx, h, crossing.Carried(), old, newRequestID); err != nil {
		fmt.Fprintf(log, "cross-loader: %v\n", err)
		return 1
	}
	return 0
}

// oldUpdater reads what today's updater and Mate stores know for import.json: the committed
// (last-good) versions, the rollback marks, the dev pin and the pending requests. It refuses a crossing
// the loader could not carry on from (loader design rev 7 D1): a committed Mate that declares no
// mate.contract (the loader never starts one, so the Mate would stay down after any restart), and a
// last-good zcp that is not self, the zcp crossing (the loader would run an imported zcp it cannot
// judge, without its side work).
func oldUpdater(store update.Store, now time.Time, self string) (crossing.Old, error) {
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
	if o.MateVersion == "" {
		return crossing.Old{}, errors.New("no committed Mate to hand over: cross once today's updater has installed one")
	}
	c, err := mate.DeclaredContract(o.MatePath)
	if err != nil {
		return crossing.Old{}, fmt.Errorf("the committed Mate %s: %w", o.MateVersion, err)
	}
	if c < 1 {
		return crossing.Old{}, fmt.Errorf("the committed Mate %s declares no mate.contract: let today's updater install a Mate that declares one, then cross", o.MateVersion)
	}
	// The loader's import copies the package with its modes; npm left its bin at the pack's 0644.
	for _, pkg := range []string{filepath.Join(o.MatePath, "node_modules", "zerops-mate"), filepath.Join(o.MatePath, "package")} {
		if err := crossing.ExecBins(pkg); err != nil {
			return crossing.Old{}, fmt.Errorf("the committed Mate %s: %w", o.MateVersion, err)
		}
	}
	if v := store.LastGood(); v != "" {
		bin := store.Binary(v)
		sum, err := fileSHA256(bin)
		if err != nil {
			return crossing.Old{}, fmt.Errorf("last-good zcp %s: %w", v, err)
		}
		selfSum, err := fileSHA256(self)
		if err != nil {
			return crossing.Old{}, fmt.Errorf("this zcp %s: %w", self, err)
		}
		if sum != selfSum {
			return crossing.Old{}, fmt.Errorf("last-good zcp %s is not this zcp (%s): let today's updater commit this zcp, then cross", v, self)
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

// newRequestID names an imported request; a failed random read leaves a time-based id, unique enough
// for the few requests one crossing carries.
func newRequestID() string {
	if id, err := loader.NewID(); err == nil {
		return id
	}
	return fmt.Sprintf("imported-%d", time.Now().UnixNano())
}
