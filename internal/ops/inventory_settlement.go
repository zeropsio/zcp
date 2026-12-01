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

type inventorySettlement struct {
	heads      map[string]string
	open       map[string]bool
	landings   []inventoryLanding
	draftHeads []string
}

type inventoryLanding struct {
	head, merge string
}

func inventorySettlementFor(state hq.MateState, target inventoryTarget) inventorySettlement {
	if state.AppID == nil || *state.AppID != target.app || target.app == "" {
		return inventorySettlement{}
	}
	settlement := inventorySettlement{heads: make(map[string]string), open: make(map[string]bool)}
	for i := range state.Changes {
		change := &state.Changes[i]
		if change.Repo != target.repo || change.Branch == "" || change.Branch == leaseDefaultBranch {
			continue
		}
		head := cmp.Or(change.LandedHead, change.Head)
		knownHead := head != nil && topology.IsCommitID(*head)
		if change.State == hq.ChangeMerged && knownHead && change.MergedSha != nil && topology.IsCommitID(*change.MergedSha) {
			settlement.landings = append(settlement.landings, inventoryLanding{head: *head, merge: *change.MergedSha})
		}
		if hq.LatestChangeOn(state.Changes, change.Repo, change.Branch) != change {
			continue
		}
		settlement.recordBranch(change.Branch, change.State, head)
		if change.State == hq.ChangeOpen && change.Head != nil && topology.IsCommitID(*change.Head) {
			settlement.draftHeads = append(settlement.draftHeads, *change.Head)
		}
	}
	slices.Sort(settlement.draftHeads)
	settlement.draftHeads = slices.Compact(settlement.draftHeads)
	return settlement
}

// inventoryPruneSettlementFor uses the reported answers for cleanup. The inventory read
// keeps observing these refs until cleanup acts on them.
func inventoryPruneSettlementFor(state hq.MateState, target inventoryTarget) inventorySettlement {
	settlement := inventorySettlementFor(state, target)
	if settlement.heads == nil {
		return settlement
	}
	for _, branch := range state.InventoryBranches {
		if branch.Repo == target.repo && branch.Branch != "" && branch.Branch != leaseDefaultBranch {
			settlement.recordBranch(branch.Branch, branch.State, branch.Head)
		}
	}
	return settlement
}

func (s inventorySettlement) recordBranch(branch, state string, head *string) {
	delete(s.heads, branch)
	delete(s.open, branch)
	switch state {
	case hq.ChangeMerged, hq.ChangeClosed:
		if head != nil && topology.IsCommitID(*head) {
			s.heads[branch] = *head
		}
	case hq.InventoryBranchUnknown:
		// This branch has no recorded change. Patch evidence can still prove its work landed.
	default:
		s.open[branch] = true
	}
}

func inventoryPruneHeads(settlement inventorySettlement, read inventoryContentRead) map[string]string {
	heads := maps.Clone(settlement.heads)
	for branch, head := range read.branches {
		if !settlement.open[branch] && read.held[head] == inventoryPatchesHeld {
			heads[branch] = head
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
		settlement := inventoryPruneSettlementFor(state, target)
		if len(settlement.heads) == 0 && len(settlement.landings) == 0 {
			continue
		}
		if err := pruneInventoryHost(ctx, d, target, settlement); err != nil {
			failures = append(failures, fmt.Errorf("remove settled branches on %s: %w", target.host, err))
		}
	}
	return errors.Join(failures...)
}

func pruneInventoryHost(ctx context.Context, d LeaseDeps, target inventoryTarget, settlement inventorySettlement) error {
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
	if len(settlement.landings) != 0 {
		read, readErr = readInventoryContent(ctx, d.SSH, host, target.root, inventorySettlement{landings: settlement.landings}, nil, "", "")
	}
	heads := inventoryPruneHeads(settlement, read)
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
