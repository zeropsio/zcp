package ops

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
)

type inventoryPrunePlan struct {
	heads    map[string]string
	unknown  map[string]bool
	landings []inventoryLanding
}

// inventoryPrunePlanFor plans the settled heads to remove and, for branches
// HQ calls unknown, the landings that settle them; changes it cannot read
// leave the unknown branches as they are, with the reason.
func inventoryPrunePlanFor(read hq.MateRead, branches []hq.InventoryBranch, app string, target inventoryTarget) (inventoryPrunePlan, error) {
	if app != target.app || app == "" {
		return inventoryPrunePlan{}, nil
	}
	plan := inventoryPrunePlan{heads: make(map[string]string), unknown: make(map[string]bool)}
	for _, branch := range branches {
		if branch.Repo != target.repo || branch.Branch == "" || branch.Branch == leaseDefaultBranch {
			continue
		}
		if head, settled := branch.SettledHead(); settled {
			plan.heads[branch.Branch] = head
		}
		if branch.State == hq.InventoryBranchUnknown {
			plan.unknown[branch.Branch] = true
		}
	}
	if len(plan.unknown) == 0 {
		return plan, nil
	}
	changes, err := read.Changes(target.repo)
	if err != nil {
		plan.unknown = map[string]bool{}
		return plan, fmt.Errorf("keep branches HQ does not know in %s: %w", target.repo, err)
	}
	plan.landings = inventoryLandings(changes, target.repo)
	return plan, nil
}

func inventoryPruneHeads(plan inventoryPrunePlan, read inventoryContentRead) map[string]string {
	heads := maps.Clone(plan.heads)
	for branch, head := range read.branches {
		if plan.unknown[branch] && read.held[head] == inventoryPatchesHeld {
			heads[branch] = head
		}
	}
	return heads
}

// PruneInventoryBranches removes the refs HQ's read answers settled from the
// repositories this Mate observes; a read HQ did not answer removes none. Leases of the change itself still end through lease release.
func PruneInventoryBranches(ctx context.Context, d LeaseDeps, read hq.MateRead, services []InventoryService) error {
	if d.SSH == nil {
		return nil
	}
	app, appErr := read.App()
	if appErr != nil {
		return appErr
	}
	branches, err := read.InventoryBranches()
	if err != nil {
		return err
	}
	if app == nil || len(branches) == 0 {
		return nil
	}
	records, err := readLeaseRecords(d.StateDir)
	if err != nil {
		return fmt.Errorf("read leases for branch cleanup: %w", err)
	}
	var failures []error
	targets := inventoryTargets(services, records)
	for _, host := range slices.Sorted(maps.Keys(targets)) {
		target := targets[host]
		plan, err := inventoryPrunePlanFor(read, branches, *app, target)
		if err != nil {
			failures = append(failures, err)
		}
		if len(plan.heads) == 0 && len(plan.landings) == 0 {
			continue
		}
		if err := pruneInventoryHost(ctx, d, target, plan); err != nil {
			failures = append(failures, fmt.Errorf("remove settled branches on %s: %w", target.host, err))
		}
	}
	return errors.Join(failures...)
}

func pruneInventoryHost(ctx context.Context, d LeaseDeps, target inventoryTarget, plan inventoryPrunePlan) error {
	host := target.host
	if rec := target.lease; rec != nil {
		if rec.HolderID != "" || recordRepo(*rec) == "" {
			return nil
		}
		unlock, err := lockRecordGroup(ctx, d.StateDir, *rec)
		if err != nil {
			return fmt.Errorf("lock the lease: %w", err)
		}
		defer unlock()
		current, found, err := leaseTargetRecord(d.StateDir, target.host)
		if err != nil {
			return fmt.Errorf("read the lease again: %w", err)
		}
		if !found || current.ContainerID != rec.ContainerID || current.Lease != rec.Lease {
			return nil
		}
		verdict := readLeaseOwnership(ctx, d, current)
		if verdict.own != leaseOurs || parkedContainer(verdict.container) {
			return nil
		}
		host = current.ContainerHostname
	}
	var read inventoryContentRead
	var readErr error
	if len(plan.landings) != 0 {
		read, readErr = readInventoryContent(ctx, d.SSH, host, target.root, inventoryContentSources{landings: plan.landings}, nil, "", "")
	}
	heads := inventoryPruneHeads(plan, read)
	if len(heads) != 0 {
		if _, err := d.SSH.ExecSSH(ctx, host, pruneInventoryCommand(target.root, heads)); err != nil {
			return errors.Join(readErr, fmt.Errorf("update local branch refs: %w", err))
		}
	}
	if readErr != nil {
		return fmt.Errorf("find branches with landed patches: %w", readErr)
	}
	return nil
}

const pruneInventoryScript = `
export LC_ALL=C GIT_OPTIONAL_LOCKS=0 GIT_NO_LAZY_FETCH=1 GIT_ALLOW_PROTOCOL=''
tree=$1
shift
[ -e "$tree/.git" ] || [ -L "$tree/.git" ] || exit 0
failed=0
while [ "$#" -gt 0 ]; do
	ref=$1 expected=$2
	shift 2
	found=$(git -C "$tree" for-each-ref --format='%(objectname) %(worktreepath)' "$ref") || exit 1
	[ "$found" = "$expected " ] || continue
	git -C "$tree" update-ref --no-deref -d "$ref" "$expected" || failed=1
done
exit "$failed"
`

func pruneInventoryCommand(root string, heads map[string]string) string {
	var cmd strings.Builder
	cmd.WriteString("/bin/sh -c " + shellQuote(pruneInventoryScript) + " sh " + shellQuote(root))
	for _, branch := range slices.Sorted(maps.Keys(heads)) {
		cmd.WriteString(" " + shellQuote("refs/heads/"+branch) + " " + shellQuote(heads[branch]))
	}
	return cmd.String()
}
