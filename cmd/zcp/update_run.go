package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/server"
	"github.com/zeropsio/zcp/internal/update"
	"github.com/zeropsio/zcp/internal/updater"
)

// runUpdateRun is `zcp update run`, zcp-update.service's one ExecStart.
func runUpdateRun() int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	r := updater.Runner{
		Store:   update.MateStore(),
		Checker: update.NewChecker(server.Version),
		Logf:    func(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) },
	}
	if err := r.Run(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "update run: %v\n", err)
		return 1
	}
	return 0
}

// requestUpdate is `zcp update [version]` in a crossed Mate container: a request the updater takes,
// and a start of its unit; the updater alone writes the binary (INV0). wait: the start blocks until the
// updater's run ends (the unit is oneshot, and a start of an active run merges into it), then the answer is
// that run's verdict on this request (waitVerdict), so a caller needs no poll of last-good.
func requestUpdate(what, to string, wait bool) int {
	if err := update.MateStore().AddRequest(what, to, false); err != nil {
		fmt.Fprintf(os.Stderr, "update: %v\n", err)
		return 1
	}
	if wait {
		return waitUpdate(what, to)
	}
	if err := startUpdater(); err != nil {
		fmt.Fprintf(os.Stderr, "update: %v\n", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "Update requested; the updater takes it when the Mate is idle (journalctl -u %s).\n", updater.UnitName)
	return 0
}

// waitBound bounds --wait: the Mate's drain deadline (10 min) and zcp's boot window (2 min), with slack.
const waitBound = 15 * time.Minute

// waitUpdate runs the updater for the request just written and waits for that run's end, the event that
// the request was decided; then it prints the verdict on stdout and exits with its code.
func waitUpdate(what, to string) int {
	ctx, cancel := context.WithTimeout(context.Background(), waitBound)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sudo", "systemctl", "start", updater.UnitName) //nolint:gosec // fixed argv; the unit name is a constant
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		fmt.Printf("timeout: the updater's run did not end within %s (journalctl -u %s)\n", waitBound, updater.UnitName)
		return 3
	}
	if err != nil {
		// A run that failed still leaves its record: the verdict below reads it.
		fmt.Fprintf(os.Stderr, "update: %s: %v\n", updater.UnitName, err)
	}
	store := update.MateStore()
	rec, rerr := store.ReadRecord()
	if rerr != nil {
		fmt.Printf("unread: %v\n", rerr)
		return 1
	}
	lastGood, whole := store.LastGood(), updater.BinIsLastGood(store)
	if what == update.WhatMate {
		lastGood, _ = mate.LastGoodVersion()
		whole = true
	}
	code, line := waitVerdict(what, to, rec, lastGood, whole)
	fmt.Println(line)
	return code
}

// waitVerdict is the answer to a waited request for part what at version to ("" is the newest release),
// read after the updater's run ended: 0 committed (last-good names it and, for zcp, the installed binary is
// last-good's: admission opens in that same run), 1 rolled back (the part's failed mark names it), 3 not
// decided (postponed by the Mate's drain, still in flight, or not taken), each with its reason.
func waitVerdict(what, to string, rec update.Record, lastGood string, whole bool) (int, string) {
	failed := rec.FailedZCP
	if what == update.WhatMate {
		failed = rec.FailedMate
	}
	switch {
	case rec.Phase != update.PhaseIdle:
		return 3, fmt.Sprintf("in flight: %s %s %s (the run ended before the transaction did)", rec.Phase, rec.What, rec.To)
	case to != "" && lastGood == to && whole:
		return 0, fmt.Sprintf("committed %s %s", what, to)
	case to == "" && lastGood != "" && whole && rec.Postponed == "":
		return 0, fmt.Sprintf("committed %s %s", what, lastGood)
	case to != "" && failed == to:
		return 1, fmt.Sprintf("rolled back %s %s: marked failed", what, to)
	case rec.Postponed != "":
		return 3, fmt.Sprintf("postponed %s: %s", rec.PostponedFor, rec.Postponed)
	}
	return 3, fmt.Sprintf("not taken: %s last-good is %s (journalctl -u %s)", what, lastGood, updater.UnitName)
}

// devPinMissing is the refusal of a dev build placed without an active dev pin: without one the
// updater replaces it by the newest release at its next run (docs/spec-mate.md §2.1a).
const devPinMissing = "a dev build stays only under a dev pin: place one first (zcp mate pin --reason <why> [--for <duration>])"

// requestDevZCP is `zcp update <binary>` in a crossed Mate container: under an active dev pin it places
// the dev zcp in the updater's store under the version it reads and requests it; the updater drains,
// reloads, judges and commits it like any candidate (docs/spec-mate.md §2.1a).
func requestDevZCP(path string, wait bool) int {
	if _, pinned := mate.ActiveDevPin(time.Now()); !pinned {
		fmt.Fprintln(os.Stderr, "update: "+devPinMissing)
		return 1
	}
	// An upload (scp, mktemp) carries no exec bit: the version is read from an executable copy, so any file works.
	exe, err := executableCopy(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "update: %v\n", err)
		return 1
	}
	defer os.Remove(exe)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, exe, "version").Output()
	fields := strings.Fields(string(out))
	if err != nil || len(fields) < 2 {
		fmt.Fprintf(os.Stderr, "update: %s answers no version (%q, %v)\n", path, strings.TrimSpace(string(out)), err)
		return 1
	}
	if err := update.MateStore().PlaceDev(fields[1], path); err != nil {
		fmt.Fprintf(os.Stderr, "update: %v\n", err)
		return 1
	}
	return requestUpdate(update.WhatZCP, fields[1], wait)
}

// requestDevMate is `zcp mate update <tarball>`: under an active dev pin it installs the dev Mate into
// its own version directory and requests it, like requestDevZCP.
func requestDevMate(tarball string, wait bool) int {
	if _, pinned := mate.ActiveDevPin(time.Now()); !pinned {
		fmt.Fprintln(os.Stderr, "mate update: "+devPinMissing)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), mate.InstallTimeout)
	defer cancel()
	v, err := mate.PlaceDev(ctx, tarball)
	if err != nil {
		fmt.Fprintf(os.Stderr, "mate update: %v\n", err)
		return 1
	}
	return requestUpdate(update.WhatMate, v, wait)
}

// executableCopy copies path into a private temporary file with the exec bit set and returns its path.
func executableCopy(path string) (string, error) {
	src, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer src.Close()
	dst, err := os.CreateTemp("", "zcp-dev-*")
	if err != nil {
		return "", err
	}
	_, err = io.Copy(dst, src)
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(dst.Name(), 0o700)
	}
	if err != nil {
		os.Remove(dst.Name())
		return "", fmt.Errorf("copy %s: %w", path, err)
	}
	return dst.Name(), nil
}

// isFile says whether path names a regular file: a build to place, not a version.
func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// startUpdater starts zcp-update.service without waiting for its run; a start of an active run merges
// into it, so a request written before is taken by that run or the next round (design INV0).
func startUpdater() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sudo", "systemctl", "start", "--no-block", updater.UnitName) //nolint:gosec // fixed argv; the unit name is a constant
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("start %s: %w", updater.UnitName, err)
	}
	return nil
}
