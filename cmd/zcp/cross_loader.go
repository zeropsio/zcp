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
	"strings"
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

// crossTimeout bounds one crossing: the drain of today's Mate (up to ten minutes, the one bound its drain
// route takes), then mate-boot install and the unit changes.
const crossTimeout = 20 * time.Minute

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
		Log:     func(s string) { fmt.Fprintln(log, "cross-loader: "+s) },
		Drain:   drainToday,
		Undrain: mate.OpenCommitted,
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
	if err := crossing.Cross(ctx, h, crossing.Carried(), old); err != nil {
		fmt.Fprintf(log, "cross-loader: %v\n", err)
		return 1
	}
	return 0
}

// oldUpdater reads what today's updater and Mate stores know for import.json: the committed
// (last-good) versions, the rollback marks, the dev pin and the pending requests (importRequests). It refuses a crossing
// the loader could not carry on from (loader design rev 7 D1): a committed Mate that declares no
// mate.contract (the loader never starts one, so the Mate would stay down after any restart), and a
// last-good zcp that is not self, the zcp crossing (the loader would run an imported zcp it cannot
// judge, without its side work).
//
// While no zcp of today's updater is last-good, today's updater may still run, so its open transaction,
// round or requests refuse the crossing until it ended them. Once self is last-good no updater is left
// (this zcp has none, and every timer runs it), so they are what a run cut short left, never ended by
// anyone: the crossing carries the committed state on, as the loader then owns the updates.
func oldUpdater(store update.Store, now time.Time, self string) (crossing.Old, error) {
	rec, err := store.ReadRecord()
	if err != nil {
		return crossing.Old{}, err
	}
	o := crossing.Old{FailedMate: rec.FailedMate, FailedZCP: rec.FailedZCP, FailedAt: rec.At, Now: now}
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
	} else if err := todayAtWork(store, rec); err != nil {
		return crossing.Old{}, err
	}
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
	if pin, ok := mate.ActiveDevPin(now); ok {
		o.PinReason, o.PinUntil = pin.Reason, pin.Until
	}
	_, reqs := store.Requests()
	if o.Requests, err = importRequests(rec, reqs); err != nil {
		return crossing.Old{}, err
	}
	return o, nil
}

// importRequests moves what today's updater was asked and never did into the loader's update requests,
// so the import carries it on (LCROSS-PENDING): a version a round named (Want, WantMate) and each pending
// request. A request naming a version moves the component it names to it (What "mate" the Mate, else
// zcp); one naming none, or one today's updater could not read, asks the newest of both, as a plain
// Update does. Force does not carry: on the loader force is a drain of a busy Mate (zcp mate force), not a
// request's, so the request goes as a plain update and the loader drains on its policy.
func importRequests(rec update.Record, reqs []update.Request) ([]loader.Request, error) {
	targets := make([]map[string]string, 0, len(reqs)+1)
	round := map[string]string{}
	if rec.Want != "" {
		round[loader.ComponentZCP] = rec.Want
	}
	if rec.WantMate != "" {
		round[loader.ComponentMate] = rec.WantMate
	}
	if len(round) > 0 {
		targets = append(targets, round)
	}
	for _, r := range reqs {
		switch {
		case r.To == "":
			targets = append(targets, map[string]string{loader.ComponentMate: "", loader.ComponentZCP: ""})
		case r.What == update.WhatMate:
			targets = append(targets, map[string]string{loader.ComponentMate: r.To})
		default:
			targets = append(targets, map[string]string{loader.ComponentZCP: r.To})
		}
	}
	out := make([]loader.Request, 0, len(targets))
	for _, t := range targets {
		id, err := loader.NewID()
		if err != nil {
			return nil, err
		}
		req, err := loader.Update(id, t)
		if err != nil {
			return nil, err
		}
		out = append(out, req)
	}
	return out, nil
}

// todayAtWork refuses a crossing while today's updater has a transaction, a person's round or requests
// open, which it ends itself.
func todayAtWork(store update.Store, rec update.Record) error {
	if rec.Phase != "" && rec.Phase != update.PhaseIdle {
		// The crossing waits for today's transaction to end, so it imports a committed state.
		return fmt.Errorf("today's updater is mid-transaction (%s %s %s); crossing at its next run", rec.Phase, rec.What, rec.To)
	}
	// A person's round still open (an attended request postponed by a busy Mate, a named version) or a
	// request today's updater has not taken is finished by today's updater first: the crossing carries
	// only a quiet Mate (lead 12-14), so a person's Update keeps its meaning until decided.
	if rec.Attended || rec.Force || rec.Want != "" || rec.WantMate != "" {
		return fmt.Errorf("busy: a person's update round is open (%s); today's updater finishes it first: run again later", strings.TrimSpace(rec.PostponedFor+" "+rec.Postponed))
	}
	if _, reqs := store.Requests(); len(reqs) > 0 {
		return fmt.Errorf("busy: %d update request(s) wait for today's updater, which takes them first: run again later", len(reqs))
	}
	return nil
}

// drainToday is the crossing's drain of today's server (Host.Drain): attended, as an operator's act, on the
// committed version. Nothing answering is no Mate to drain; a refusal reopens the Mate and names why.
func drainToday(ctx context.Context) error {
	v, _ := mate.LastGoodVersion()
	return drainTodayWith(ctx, todayDrain{
		readiness: mate.ReadUpdateReadiness,
		drain: func(ctx context.Context) (mate.UpdateReadiness, error) {
			return mate.DrainUpdate(ctx, v, false, false)
		},
		reopen: mate.OpenCommitted,
	})
}

// todayDrain is what drainTodayWith asks today's Mate.
type todayDrain struct {
	readiness func(context.Context) (mate.UpdateReadiness, error)
	drain     func(context.Context) (mate.UpdateReadiness, error)
	reopen    func(context.Context) error
}

// drainTodayWith reads today's Mate's readiness first: a Mate at work (a running turn, an open terminal)
// is busy at once, nothing drained or held, since today's drain would wait up to ten minutes for it with
// admission closing (lead 12-14: cross only a quiet Mate, else change nothing and say busy). Only a Mate
// that reads idle, or where nothing answers (no server to drain), is drained: the drain then proves the
// quiet behind its barrier, and a turn begun in between still makes it wait. A readiness read that fails
// otherwise (its 2 s bound passed on a loaded Mate, an answer it cannot read) is busy too: a Mate that
// may be at work is never drained.
func drainTodayWith(ctx context.Context, t todayDrain) error {
	r, err := t.readiness(ctx)
	if err != nil && !errors.Is(err, mate.ErrNotAnswering) {
		return busyToday(mate.UpdateReadiness{}, fmt.Errorf("today's Mate gave no readiness answer: %w", err))
	}
	if err == nil && !r.Ready {
		return busyToday(r, errors.New("today's Mate is not idle"))
	}
	d, err := t.drain(ctx)
	if err == nil || errors.Is(err, mate.ErrNotAnswering) {
		return nil
	}
	if cerr := t.reopen(ctx); cerr != nil {
		fmt.Fprintf(os.Stderr, "cross-loader: reopen today's Mate: %v\n", cerr)
	}
	return busyToday(d, err)
}

// busyToday is the crossing's busy answer, naming what today's Mate waits on.
func busyToday(r mate.UpdateReadiness, err error) error {
	why := r.Why
	if why == "" {
		why = strings.Join(r.Blockers, "; ")
	}
	if why == "" {
		why = err.Error()
	}
	return fmt.Errorf("busy: %s; nothing changed, today's server serves on: run again later", why)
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
