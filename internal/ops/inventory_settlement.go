package ops

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/topology"
)

func settledInventoryHeads(state hq.MateState, target inventoryTarget) map[string]string {
	if state.AppID == nil || *state.AppID != target.app || target.app == "" {
		return nil
	}
	heads := make(map[string]string)
	for i := range state.Changes {
		change := &state.Changes[i]
		if change.Repo != target.repo || change.Branch == "" || change.Branch == leaseDefaultBranch ||
			!change.Settled() || hq.LatestChangeOn(state.Changes, change.Repo, change.Branch) != change {
			continue
		}
		head := cmp.Or(change.LandedHead, change.Head)
		if head != nil && topology.IsCommitID(*head) {
			heads[change.Branch] = *head
		}
	}
	return heads
}

// PruneInventoryBranches removes the settled refs from the repositories this
// Mate observes. Leases of the change itself still end through lease release.
func PruneInventoryBranches(ctx context.Context, d LeaseDeps, origin string, state hq.MateState, services []InventoryService) error {
	if d.SSH == nil || state.AppID == nil {
		return nil
	}
	records, err := readLeaseRecords(d.StateDir)
	if err != nil {
		return fmt.Errorf("read leases for branch cleanup: %w", err)
	}
	var failures []error
	targets := inventoryTargets(origin, services, records)
	for _, host := range slices.Sorted(maps.Keys(targets)) {
		target := targets[host]
		heads := settledInventoryHeads(state, target)
		if len(heads) == 0 {
			continue
		}
		if err := pruneInventoryHost(ctx, d, target, heads); err != nil {
			failures = append(failures, fmt.Errorf("remove settled branches on %s: %w", target.host, err))
		}
	}
	return errors.Join(failures...)
}

func pruneInventoryHost(ctx context.Context, d LeaseDeps, target inventoryTarget, heads map[string]string) error {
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
	_, err := d.SSH.ExecSSH(ctx, host, pruneInventoryCommand(target.root, heads))
	if err != nil {
		return fmt.Errorf("update local branch refs: %w", err)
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
