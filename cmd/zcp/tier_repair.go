package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/zeropsio/zcp/internal/httpc"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/server"
	"github.com/zeropsio/zcp/internal/tools"
)

// tierRepairVerb is the CLI verb of the repair HQ's conflict notice tells
// this Mate of in the recipe repository (tools.RunTierRepair).
const tierRepairVerb = "tier-repair"

// tierRepairTimeout bounds one `zcp tier-repair` run end to end: a merge of
// main into each told branch, its push and its hand-over.
const tierRepairTimeout = 3 * time.Minute

// tierRepairLog is the file beside zcp's state each started repair appends
// its lines to.
const tierRepairLog = "tier-repair.log"

// startTierRepair starts `zcp tier-repair` beside the turn, in a session of
// its own, so the where that saw a person's ask answers within its budget
// and the repair outlives it.
func startTierRepair(stateDir string) {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	out, err := os.OpenFile(filepath.Join(stateDir, tierRepairLog), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer out.Close()
	// Background: the child outlives this where on purpose.
	cmd := exec.CommandContext(context.Background(), exe, tierRepairVerb)
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = detachedSysProcAttr()
	if cmd.Start() == nil {
		_ = cmd.Process.Release()
	}
}

// runTierRepairCmd implements `zcp tier-repair`: the told repair of the
// recipe repository's branches, one timed line per line of the pass.
func runTierRepairCmd(_ []string) int {
	ctx, cancel := context.WithTimeout(context.Background(), tierRepairTimeout)
	defer cancel()
	lookup := mate.LiveLookup(mate.LiveEnvStorePath)
	rt := runtime.DetectFrom(lookup)
	rt.ZCPVersion = server.Version
	if !rt.InContainer {
		fmt.Fprintln(os.Stderr, "tier-repair runs inside the project's zcp container")
		return 1
	}
	started := time.Now().UTC().Format(time.RFC3339)
	lines := tools.RunTierRepair(ctx, httpc.Within(hqCallTimeout), rt, runtime.ContainerStateDir, lookup)
	for _, line := range lines {
		fmt.Fprintln(os.Stdout, started+" "+line)
	}
	return 0
}
