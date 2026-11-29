package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

const inventoryVerb = "inventory"

func runInventoryCmd(args []string) int {
	const usage = "usage: zcp inventory --json"
	flags, code, done := commandFlags(usage, args, "--json")
	if done {
		return code
	}
	if !flags["--json"] {
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
	return writeInventory(os.Stdout, time.Now(), readLiveInventory)
}

type inventoryAnswer struct {
	ReadAt time.Time `json:"readAt"`
	ops.Inventory
}

func writeInventory(stdout io.Writer, started time.Time, read func(context.Context) (ops.Inventory, error)) int {
	ctx, cancel := context.WithDeadline(context.Background(), started.Add(whereBudget))
	defer cancel()
	result, err := read(ctx)
	var answer any = inventoryAnswer{ReadAt: started.UTC(), Inventory: result}
	code := 0
	if err != nil {
		answer = struct {
			Error string `json:"error"`
		}{err.Error()}
		code = 1
	}
	if err := json.NewEncoder(stdout).Encode(answer); err != nil {
		fmt.Fprintf(os.Stderr, "inventory: write answer: %v\n", err)
		return 1
	}
	return code
}

func readLiveInventory(ctx context.Context) (ops.Inventory, error) {
	lookup := mate.LiveLookup(mate.LiveEnvStorePath)
	rt := runtime.DetectFrom(lookup)
	if !rt.InContainer || rt.ProjectID == "" {
		return ops.Inventory{}, errors.New("inventory runs inside the project's zcp container")
	}
	metas, err := workflow.ListServiceMetas(rt.StateDir)
	if err != nil {
		return ops.Inventory{}, fmt.Errorf("inventory: list repositories: %w", err)
	}
	origin := mate.HQIdentity(lookup).Origin
	var services []ops.InventoryService
	for _, meta := range metas {
		_, repo, _ := hq.RepoOfURL(origin, meta.RemoteURL)
		if meta.HQ != nil {
			repo = cmp.Or(meta.HQ.Repo, repo)
		}
		if repo == "" {
			continue
		}
		service := ops.InventoryService{Host: meta.Hostname, Repo: repo, RemoteURL: meta.RemoteURL}
		switch {
		case meta.DevIsPool():
			services = append(services, service)
		case meta.IsOneContainerDev(meta.Hostname):
			// A pair's code volume has one Git directory. Its designated dev
			// service owns the checkout even when other runtimes mount it.
			service.Root = cmp.Or(meta.WorkingDirFor(meta.Hostname), ops.DevRepoRoot)
			services = append(services, service)
		}
	}
	return ops.ReadInventory(ctx, rt.StateDir, origin, services, resolveLiveLeaseDeps)
}
