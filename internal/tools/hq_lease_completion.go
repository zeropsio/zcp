package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

// leaseBranchRelease releases the branch records captured under the group's
// locks only when confirm still proves that this terminal change owns them.
type leaseBranchRelease func(ctx context.Context, repo, branch string, confirm func([]ops.LeaseTargetInfo) bool) (ops.LeaseChange, error)

// leaseBranchReleaseFor is the terminal-change release over the same lease
// dependencies as zerops_lease. It forgets session records for every lease
// the release ended.
func leaseBranchReleaseFor(client platform.Client, projectID, stateDir string, mounter ops.Mounter, ssh ops.SSHDeployer, rt runtime.Info) leaseBranchRelease {
	if client == nil || stateDir == "" || !rt.InContainer || !rt.MateEnabled {
		return nil
	}
	deps := LeaseDepsFor(client, projectID, stateDir, ops.NewSwarmFactory(&http.Client{Timeout: ops.LeaseCallTimeout}), mounter, ssh, rt)
	return func(ctx context.Context, repo, branch string, confirm func([]ops.LeaseTargetInfo) bool) (ops.LeaseChange, error) {
		change, err := ops.LeaseReleaseGroupConfirmed(ctx, deps, repo, branch, confirm)
		forgetLeaseSessions(stateDir, releasedAliases(change.Leases))
		return change, leaseBranchReleaseError(err)
	}
}

// leaseGroupOnHQ is one group of agent-held leases of a repository in the
// application HQ holds this Mate in.
type leaseGroupOnHQ struct {
	repo, repoURL, branch string
	leases                []ops.LeaseTargetInfo
}

// releaseSettledLeases releases copies whose newest change on the branch is
// freshly confirmed merged or dropped. waiting is true only when a live zcp
// session prevented a terminal release, so the Mate service knows to retry
// after the turn can have ended.
func releaseSettledLeases(
	ctx context.Context,
	stateDir string,
	appID *string,
	changes []hq.MateChange,
	readState func(context.Context) (hq.MateState, error),
	release leaseBranchRelease,
	alive func(int, string) bool,
) (lines []string, waiting bool) {
	if release == nil || readState == nil || alive == nil || appID == nil {
		return nil, false
	}
	for _, group := range leaseGroupsOnHQ(stateDir, *appID) {
		if terminalChangeOn(changes, group.repo, group.branch) == nil {
			continue
		}
		var change *hq.MateChange
		checked := false
		confirmed := false
		groupWaiting := false
		released, err := release(ctx, group.repoURL, group.branch, func(leases []ops.LeaseTargetInfo) bool {
			checked = true
			group.leases = leases
			state, err := readState(ctx)
			if err != nil || state.AppID == nil || *state.AppID != *appID {
				return false
			}
			for _, kept := range changesIn(hqChanges(stateDir), *appID, group.repo) {
				if kept.Branch == group.branch && state.Rev < kept.StateRev {
					return false
				}
			}
			change = terminalChangeOn(state.Changes, group.repo, group.branch)
			if change == nil || settlementUnprovenFor(leases, change.UpdatedAt) {
				return false
			}
			for _, lease := range leases {
				if leaseSessionsInUse(stateDir, lease, alive) > 0 {
					groupWaiting = true
					return false
				}
			}
			confirmed = true
			return true
		})
		waiting = waiting || groupWaiting
		if !confirmed {
			if !checked && err != nil && !errors.Is(err, ops.ErrNoLeaseOfBranch) {
				lines = append(lines, fmt.Sprintf("repository %q: could not inspect copies on %q (%s); the next pass tries again", group.repo, group.branch, err))
			}
			continue
		}
		if err != nil || len(released.Leases) > 0 {
			lines = append(lines, fmt.Sprintf("repository %q: %s", group.repo, settlementWords(*change, group, released, err)))
		}
	}
	return lines, waiting
}

// leaseGroupsOnHQ is every agent-held lease group of appID on this HQ,
// ordered by repository and branch. Crew writers are released by holder ID.
func leaseGroupsOnHQ(stateDir, appID string) []leaseGroupOnHQ {
	leases, _ := ops.LeaseBranches(stateDir)
	var groups []leaseGroupOnHQ
	for _, lease := range leases {
		if lease.MateHeld {
			continue
		}
		ref, placed := copyRepo(nil, &lease)
		if !placed || ref.AppID != appID {
			continue
		}
		i := slices.IndexFunc(groups, func(group leaseGroupOnHQ) bool {
			return group.repo == ref.Repo && group.branch == lease.Branch
		})
		if i < 0 {
			groups = append(groups, leaseGroupOnHQ{repo: ref.Repo, repoURL: lease.Repo, branch: lease.Branch})
			i = len(groups) - 1
		}
		groups[i].leases = append(groups[i].leases, lease)
	}
	slices.SortFunc(groups, func(a, b leaseGroupOnHQ) int {
		return cmp.Or(cmp.Compare(a.repo, b.repo), cmp.Compare(a.branch, b.branch))
	})
	return groups
}

// terminalChangeOn is the newest change on branch only when it is merged or
// dropped. An accepted open change deliberately remains non-terminal.
func terminalChangeOn(changes []hq.MateChange, repo, branch string) *hq.MateChange {
	newest, known := (hq.MateState{Changes: changes}).ChangeOn(repo, branch)
	if !known || newest == nil || !newest.Settled() {
		return nil
	}
	return newest
}

// settlementUnprovenFor keeps a copy unless its whole-second acquisition is
// proven to precede the terminal event. A copy acquired afterwards belongs to
// later work even when it reuses the same branch name.
func settlementUnprovenFor(leases []ops.LeaseTargetInfo, settled string) bool {
	at, err := time.Parse(time.RFC3339, settled)
	if err != nil {
		return true
	}
	return slices.ContainsFunc(leases, func(lease ops.LeaseTargetInfo) bool {
		acquired, err := time.Parse(time.RFC3339, lease.AcquiredAt)
		return err != nil || at.Before(acquired.Add(time.Second))
	})
}

func settlementWords(change hq.MateChange, group leaseGroupOnHQ, released ops.LeaseChange, err error) string {
	action := "dropped"
	if change.State == hq.ChangeMerged || change.CarriedBy() > 0 {
		action = "merged"
	}
	head := fmt.Sprintf("change #%d on %q was %s", change.Number, group.branch, action)
	aliases := make([]string, 0, len(group.leases))
	for _, lease := range group.leases {
		aliases = append(aliases, lease.Alias)
	}
	held := strings.Join(aliases, ", ")
	var refusal *ops.LeaseUnsavedError
	var words string
	switch {
	case errors.As(err, &refusal):
		words = fmt.Sprintf("%s, but its copies %s were not released: %s; the next pass tries again", head, held, unsavedWorkWords(refusal))
	case err != nil:
		words = fmt.Sprintf("%s, but its copies %s were not released (%s); the next pass tries again", head, held, err)
	default:
		var went, stayed []string
		for _, lease := range released.Leases {
			if lease.Error != "" {
				stayed = append(stayed, fmt.Sprintf("%s (%s)", lease.Alias, lease.Error))
				continue
			}
			went = append(went, lease.Alias+releaseOutcomeWords(lease.ReleaseOutcome()))
		}
		words = fmt.Sprintf("%s, so zcp released its copies: %s", head, strings.Join(went, ", "))
		if len(stayed) > 0 {
			words += fmt.Sprintf("; %s stay held and the next pass tries again", strings.Join(stayed, ", "))
		}
	}
	return joinNext(words, leaseRewireNext(released.Rewired))
}

func unsavedWorkWords(refusal *ops.LeaseUnsavedError) string {
	parts := make([]string, 0, len(refusal.Leases)+1)
	for _, lease := range refusal.Leases {
		var holds []string
		if lease.FileCount > 0 {
			holds = append(holds, fmt.Sprintf("%d uncommitted or untracked file(s) (%s)", lease.FileCount, strings.Join(lease.Files, ", ")))
		}
		if lease.CommitCount > 0 {
			commits := fmt.Sprintf("%d commit(s) on no remote branch", lease.CommitCount)
			if len(lease.Commits) > 0 {
				commits += " (" + strings.Join(lease.Commits, "; ") + ")"
			}
			holds = append(holds, commits)
		}
		parts = append(parts, lease.Alias+" holds "+strings.Join(holds, " and "))
	}
	if len(refusal.Unread) > 0 {
		parts = append(parts, strings.Join(refusal.Unread, ", ")+" could not be checked")
	}
	return strings.Join(parts, "; ")
}

func releaseOutcomeWords(outcome string) string {
	switch outcome {
	case ops.LeaseOutcomeKeptWarm:
		return " (kept as its pool's warm container)"
	case ops.LeaseOutcomeRemoved:
		return " (its container removed)"
	case ops.LeaseOutcomeLost:
		return " (no longer zcp's)"
	case ops.LeaseOutcomeReset:
		return " (reset)"
	default:
		return ""
	}
}

// followLeaseSettlement is the Mate service's look at the latest state file.
// waiting keeps its retry clock armed only while a terminal copy is in use.
func followLeaseSettlement(ctx context.Context, d devGitDeps) ([]string, bool) {
	if d.release == nil {
		return nil, false
	}
	hqc, err := hq.Open(nil, hqIdentity(d.rt))
	if err != nil {
		return nil, false
	}
	read := hqc.ReadMate()
	if !read.Current() {
		return []string{read.Standing()}, false
	}
	frame, _ := read.Heard()
	alive := d.alive
	if alive == nil {
		alive = workflow.ProcessAlive
	}
	lines, waiting := releaseSettledLeases(ctx, d.stateDir, frame.AppID, frame.Changes,
		func(context.Context) (hq.MateState, error) { return currentMateState(hqc.ReadMate()) }, d.release, alive)
	if d.client != nil && d.ssh != nil {
		if err := pruneSettledBranches(ctx, d, hqc); err != nil {
			lines = append(lines, fmt.Sprintf("settled Git branches: %v", err))
		}
	}
	return lines, waiting
}

func pruneSettledBranches(ctx context.Context, d devGitDeps, hqc hq.Client) error {
	read := hqIdentity(d.rt).ReadMate()
	state, err := currentMateState(read)
	if err != nil {
		return fmt.Errorf("read HQ state before branch cleanup: %w", err)
	}
	services, err := InventoryServices(d.stateDir, hqc.Address())
	if err != nil {
		return fmt.Errorf("find dev checkouts: %w", err)
	}
	deps := LeaseDepsFor(d.client, d.rt.ProjectID, d.stateDir, ops.NewSwarmFactory(&http.Client{Timeout: ops.LeaseCallTimeout}), nil, d.ssh, d.rt)
	if err := ops.PruneInventoryBranches(ctx, deps, state, services); err != nil {
		return fmt.Errorf("prune local refs: %w", err)
	}
	return nil
}

func currentMateState(read hq.MateRead) (hq.MateState, error) {
	if !read.Current() {
		return hq.MateState{}, fmt.Errorf("%s", read.Standing())
	}
	state, _ := read.Heard()
	return state, nil
}
