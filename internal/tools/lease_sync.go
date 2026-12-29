package tools

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/workflow"
)

// leaseSyncToolResult is what zerops_lease action=sync returns
// (docs/spec-workflows.md §8 DP-24). It never carries the lease string.
type leaseSyncToolResult struct {
	Action      string                  `json:"action"`
	Sync        ops.LeaseSyncView       `json:"sync"`
	NextActions string                  `json:"nextActions,omitempty"`
	Envelope    *workflow.StateEnvelope `json:"envelope,omitempty"`
	// Pages is, inside a Mate, the lease part's pages line (leasePages).
	Pages []string `json:"pages,omitempty"`
}

// syncedAliases are the copies whose checkout a sync moved: its source and
// each member it fast-forwarded.
func syncedAliases(source string, view ops.LeaseSyncView) []string {
	aliases := []string{source}
	for _, m := range view.Members {
		if m.Outcome == ops.LeaseSyncFastForwarded && m.Alias != source {
			aliases = append(aliases, m.Alias)
		}
	}
	return aliases
}

// leaseSyncInputRefusal refuses a sync call that is not one lease alone: the
// branch and its other leases are the lease's own, so pool, branch and repo
// have no part in it, and a sync never forces. nil when the call is one.
func leaseSyncInputRefusal(input LeaseInput) error {
	switch {
	case input.Lease == "":
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			"sync needs lease", "Pass the alias (<pool>-<number>) of the lease you committed in as lease; zerops_lease action=status lists them")
	case input.Pool != "" || input.Branch != "" || input.Repo != "":
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			"sync takes lease only: its branch and the branch's other leases are the lease's own", "Pass only the alias of the lease you committed in as lease")
	}
	if f := input.Force.Ptr(); input.Discard != "" || f != nil && *f {
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			"sync never forces: it pushes plainly and only fast-forwards", "Omit force and discard. If sync skips a lease, the result explains why and what to do")
	}
	return nil
}

// corePushSyncRefusal identifies HQ's own push in a non-fast-forward lease
// sync refusal. It reads the Mate's state once to look up the open change
// for the lease's branch and recorded HQ repository. When the change's head
// is HQ's merge commit (hq.CorePush), the refusal tells the agent to bring it
// into the checkout through zcp git and sync again.
func corePushSyncRefusal(err error, stateDir, alias string, read func() hq.MateRead) error {
	var pe *platform.PlatformError
	if read == nil || !errors.As(err, &pe) || pe.Code != platform.ErrGitPushNonFastForward {
		return err
	}
	leases := hqLeaseBranches(stateDir)
	i := slices.IndexFunc(leases, func(l hqLeaseBranch) bool { return l.alias == alias })
	if i < 0 || leases[i].branch == hqBase {
		return err
	}
	l := leases[i]
	state := read()
	app, appErr := state.App()
	if appErr != nil || app == nil || *app != l.appID {
		return err
	}
	c, changeErr := state.ChangeOn(l.repo, l.branch)
	if changeErr != nil || c == nil {
		return err
	}
	in, _ := c.In(l.repo)
	if hq.ChangeIsOpen(c.State) && in.CorePushAtHead() {
		named := *pe
		named.Suggestion = fmt.Sprintf("HQ brought main into #%d after #%d merged: origin's %s is HQ's merge commit on what this lease had, and %s lacks it. Bring it in through zcp, which holds HQ's credential — `zcp git %s fetch origin`, then `zcp git %s merge --no-edit origin/%s`, a fast-forward when the lease has no commits of its own since, a merge otherwise; never rebase, never force-push, never a plain ssh git, which has no credential for HQ and none of the old file contents the checkout leaves on HQ — then sync again: %s",
			c.Number, in.CorePush.Landed, l.branch, alias, alias, alias, l.branch, ops.LeaseSyncCall(alias))
		return &named
	}
	return err
}

// leaseSyncSourcePools is the pool of the lease alias a sync pushed from, as
// zcp's record names it, for a Mate's credential contract (mate:
// runtime.Info.MateEnabled); none outside a Mate, where the record is not
// read, or without a record.
func leaseSyncSourcePools(mate bool, stateDir, alias string) []string {
	if !mate {
		return nil
	}
	info, ok, err := ops.LeaseTarget(stateDir, alias)
	if err != nil || !ok {
		return nil
	}
	return []string{info.Pool}
}

// leaseSyncNext is what a sync's result tells the agent to do next: restart
// each server nothing reloads (a runtime entry) on a lease that moved, and look at
// each lease the sync left as it was (its note says why); a credential a
// lease lacks is the user's to give — inside a Mate (mate) on the pool of
// each lease that lacks it (matePoolCredentialContract).
func leaseSyncNext(v ops.LeaseSyncView, mate bool) string {
	restarts := make([]string, 0, len(v.Members))
	var left, credentialPools []string
	credential := false
	for _, m := range v.Members {
		for _, name := range m.UnwatchedServers {
			restarts = append(restarts, fmt.Sprintf("zerops_dev_server action=restart hostname=%q name=%q", m.Alias, name))
		}
		switch m.Outcome {
		case ops.LeaseSyncFastForwarded, ops.LeaseSyncUpToDate:
		default:
			left = append(left, m.Alias+" ("+m.Outcome+")")
		}
		if credentialErrorCodes[m.Code] {
			credential = true
			credentialPools = append(credentialPools, m.Pool)
		}
	}
	var next []string
	if len(restarts) > 0 {
		next = append(next, "These dev servers are runtime entries no declared watch covers, so they keep the old code until restarted: "+strings.Join(restarts, "; ")+".")
	}
	if len(left) > 0 {
		next = append(next, "Not fast-forwarded, left as they were (each lease's note says why and what to do): "+strings.Join(left, ", ")+".")
	}
	if credential {
		next = append(next, cmp.Or(matePoolCredentialContract(mate, credentialPools), credentialUserOwnedContract))
	}
	if len(v.Members) == 0 {
		next = append(next, "No other lease holds branch "+v.Branch+"; origin has it at "+shortCommit(v.Commit)+".")
	}
	return strings.Join(next, " ")
}

// shortCommit is a commit id's first 12 characters.
func shortCommit(c string) string {
	if len(c) > 12 {
		return c[:12]
	}
	return c
}
