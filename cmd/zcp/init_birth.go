package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/zeropsio/zcp/internal/crossing"
	"github.com/zeropsio/zcp/internal/loader"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/update"
)

// birthTimeout bounds mate-boot install at a container's start.
const birthTimeout = 3 * time.Minute

// todayPaths are what today's updater leaves on a container: its last-good link, its timer and today's
// server unit. Any of them there means the container holds a Mate already. The Mate versions today's
// updater installed are not one of them: turning the Mate off removes the updater, its store and the
// unit but keeps those versions (removeUpdater), so a re-enable is a birth, not a Mate to cross.
func todayPaths() []string {
	return []string{
		update.MateStore().LastGoodLink(),
		"/etc/systemd/system/zcp-update.timer",
		mate.UnitFilePath,
	}
}

// birthLoader installs the release loader this zcp carries into a container with no Mate yet
// (loader design section 8): `zcp init` in HQ's birth recipe, after install.sh. It answers false
// with no error when the container holds a Mate (the loader's or today's) or this zcp carries no
// files that verify, so init goes on as before; an error means the install itself failed, and the
// next container start tries again (the container is still unborn: no state.json).
func birthLoader() (bool, error) {
	assets := crossing.Carried()
	if !assets.Present() || assets.Verify() != nil {
		return false, nil
	}
	today := todayPaths()
	store := loader.Container()
	if !crossing.Unborn(store, today...) {
		return false, nil
	}
	stage, err := os.MkdirTemp("", "mate-birth-")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(stage)
	ctx, cancel := context.WithTimeout(context.Background(), birthTimeout)
	defer cancel()
	h := crossing.Host{
		Store: store, StageDir: filepath.Join(stage, "carried"),
		Run: func(ctx context.Context, name string, args ...string) error {
			//nolint:gosec // the staged mate-boot this zcp carries, verified, with constant verbs
			cmd := exec.CommandContext(ctx, "sudo", append([]string{name}, args...)...)
			cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
			return cmd.Run()
		},
		Log: func(s string) { fmt.Fprintln(os.Stderr, "  → release loader: "+s) },
	}
	if err := crossing.Birth(ctx, h, assets, today...); err != nil {
		if errors.Is(err, crossing.ErrNotUnborn) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
