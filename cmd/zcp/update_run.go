package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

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
func requestUpdate(to string, force bool) int {
	if err := update.MateStore().AddRequest(to, force); err != nil {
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
