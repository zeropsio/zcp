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
// and a start of its unit; the updater alone writes the binary (INV0).
func requestUpdate(what, to string) int {
	if err := update.MateStore().AddRequest(what, to, false); err != nil {
		fmt.Fprintf(os.Stderr, "update: %v\n", err)
		return 1
	}
	if err := startUpdater(); err != nil {
		fmt.Fprintf(os.Stderr, "update: %v\n", err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "Update requested; the updater takes it when the Mate is idle (journalctl -u %s).\n", updater.UnitName)
	return 0
}

// devPinMissing is the refusal of a dev build placed without an active dev pin: without one the
// updater replaces it by the newest release at its next run (docs/spec-mate.md §2.1a).
const devPinMissing = "a dev build stays only under a dev pin: place one first (zcp mate pin --reason <why> [--for <duration>])"

// requestDevZCP is `zcp update <binary>` in a crossed Mate container: under an active dev pin it places
// the dev zcp in the updater's store under the version it reads and requests it; the updater drains,
// reloads, judges and commits it like any candidate (docs/spec-mate.md §2.1a).
func requestDevZCP(path string) int {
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
	return requestUpdate(update.WhatZCP, fields[1])
}

// requestDevMate is `zcp mate update <tarball>`: under an active dev pin it installs the dev Mate into
// its own version directory and requests it, like requestDevZCP.
func requestDevMate(tarball string) int {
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
	return requestUpdate(update.WhatMate, v)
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
