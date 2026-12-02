package main

import (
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
	"github.com/zeropsio/zcp/internal/tools"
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
	return readProjectInventory(ctx, rt, mate.HQIdentity(lookup))
}

func readProjectInventory(ctx context.Context, rt runtime.Info, identity hq.Identity) (ops.Inventory, error) {
	services, err := tools.InventoryServices(rt.StateDir, identity.Origin)
	if err != nil {
		return ops.Inventory{}, fmt.Errorf("inventory: %w", err)
	}
	var state hq.MateState
	if rt.MateEnabled {
		doc, err := identity.ReadMateState()
		if err != nil && !errors.Is(err, hq.ErrMateStateAbsent) {
			return ops.Inventory{}, fmt.Errorf("inventory: %w", err)
		}
		if doc.Mate != nil {
			state = *doc.Mate
		}
	}
	return ops.ReadInventory(ctx, rt.StateDir, identity.Origin, state, services, resolveLiveLeaseDeps)
}
