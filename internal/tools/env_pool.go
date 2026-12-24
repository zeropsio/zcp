package tools

import (
	"fmt"
	"strings"

	"github.com/zeropsio/zcp/internal/ops"
)

// poolEnvHint is the next action for a pool's own keys. The change is in the
// containers' ssh sessions and in a new lease at once, and in a running dev
// server from its next start (docs/spec-workflows.md §8 DP-47).
// heldLeases is heldLeaseWords of pool.
func poolEnvHint(keys []string, pool string, deleting bool, heldLeases string) string {
	if len(keys) == 0 {
		return ""
	}
	names := strings.Join(keys, ", ")
	change := fmt.Sprintf("%s is %s's own variable: a new lease and every lease's ssh sessions have it at once.", names, pool)
	if deleting {
		change = fmt.Sprintf("%s is no longer %s's own variable: a new lease and every lease's ssh sessions are without it at once.", names, pool)
	}
	next := "zcp restarts no pool, since that stops containers others hold. " +
		"A dev server that runs keeps the value it started with until zerops_dev_server action=restart hostname=<lease>."
	if deleting {
		next += " If main's pool setup sets a deleted key, a lease has that value from the zerops.yaml of its own branch: a branch without the line merges origin/main first."
	}
	return joinSentences(change, next, heldLeases)
}

// heldLeaseWords name the leases of pool that zcp holds, each with its branch.
func heldLeaseWords(stateDir, pool string) string {
	const unknown = "zerops_lease action=status names the held leases."
	if stateDir == "" {
		return unknown
	}
	leases, err := ops.LeaseBranches(stateDir)
	if err != nil {
		return unknown
	}
	var held []string
	for _, l := range leases {
		if l.Pool == pool {
			held = append(held, fmt.Sprintf("%s (%s)", l.Alias, l.Branch))
		}
	}
	if len(held) == 0 {
		return "No lease of it is held now."
	}
	return "Held now: " + strings.Join(held, ", ") + "."
}
