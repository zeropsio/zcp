package ops

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// A branch release refused for unsaved work (docs/spec-workflows.md §8 DP-4,
// DP-23) says so in prose for the agent. A caller that is no agent — the
// Mate's server through `zcp lease release`, or zcp's terminal-change pass
// (DP-34, DP-35) — names each lease's work from the same reads instead,
// through LeaseUnsavedError: the refusal is still the
// PREREQUISITE_MISSING one, unchanged, and carries the work beside it.

// LeaseUnsavedWork is one lease's unsaved work as the refused release read
// it (topology.LeaseUnsaved), with its first leaseGuardFileLimit commits on no
// remote branch ("<short sha> <subject>") and its stashes ("stash@{0}: …").
// Commits may list fewer than CommitCount when git could not list them; the
// count is the guard's.
type LeaseUnsavedWork struct {
	Alias       string
	Files       []string
	FileCount   int
	Ignored     int
	Commits     []string
	CommitCount int
	Stashes     int
}

// Describe names the work as the refusal does, its commits by subject.
func (w LeaseUnsavedWork) Describe() string {
	commits := slices.DeleteFunc(slices.Clone(w.Commits), func(line string) bool { return strings.HasPrefix(line, "stash@{") })
	return describeUnsaved(&topology.LeaseUnsaved{
		Files: w.Files, FileCount: w.FileCount, Ignored: w.Ignored, UnpushedCommits: w.CommitCount, Stashes: w.Stashes,
	}, leaseGuardFileLimit, commits...)
}

// LeaseUnsavedError is a branch release refused because a lease holds work
// a release would lose. Cause is the refusal itself — the
// PREREQUISITE_MISSING one — and Error and Unwrap are its own, so every
// reader of that refusal reads it as before. Leases are the leases holding
// work, by alias; Unread are the leases of the branch the release could not
// check (the refusal's message says why).
type LeaseUnsavedError struct {
	Cause  error
	Leases []LeaseUnsavedWork
	Unread []string
}

func (e *LeaseUnsavedError) Error() string { return e.Cause.Error() }

func (e *LeaseUnsavedError) Unwrap() error { return e.Cause }

// unsavedRefusal is cause — a branch release's refusal — as a
// LeaseUnsavedError when a lease of the branch holds unsaved work, each
// such lease's commits listed for it (one read-only ssh call per lease that
// holds any); cause itself when none does, or when cause is no refusal.
func unsavedRefusal(members []*releaseMember, cause error) error {
	var pe *platform.PlatformError
	if cause == nil || !errors.As(cause, &pe) {
		return cause
	}
	var leases []LeaseUnsavedWork
	var unread []string
	for _, m := range members {
		switch {
		case m.lost != "":
		case m.err != nil:
			unread = append(unread, m.rec.alias())
		case m.work.any():
			leases = append(leases, m.held)
		}
	}
	if len(leases) == 0 {
		return cause
	}
	slices.SortFunc(leases, func(a, b LeaseUnsavedWork) int { return cmp.Compare(a.Alias, b.Alias) })
	slices.Sort(unread)
	return &LeaseUnsavedError{Cause: cause, Leases: leases, Unread: unread}
}

// unsavedWorkOf is w, the guard's read of alias's checkout, as a
// LeaseUnsavedWork, its commits on no remote branch listed when it counted
// any.
func unsavedWorkOf(ctx context.Context, d LeaseDeps, alias string, w unsavedWork) LeaseUnsavedWork {
	u := w.view()
	out := LeaseUnsavedWork{Alias: alias, Files: u.Files, FileCount: u.FileCount, Ignored: u.Ignored, CommitCount: u.UnpushedCommits, Stashes: u.Stashes}
	if w.unpushed > 0 && d.SSH != nil {
		if listed, err := d.SSH.ExecSSH(ctx, alias, leaseUnpushedListCommand()); err == nil {
			out.Commits = parseUnsavedFiles(string(listed))
		}
	}
	out.Commits = append(out.Commits, w.stashes[:min(len(w.stashes), leaseGuardFileLimit)]...)
	return out
}

// leaseUnpushedListCommand lists, read-only, the commits leaseUnpushedCommand
// counts, newest first, the first leaseGuardFileLimit as "<short sha>
// <subject>".
func leaseUnpushedListCommand() string {
	return leaseUnsavedCommits("log --format=" + shellQuote("%h %s") + " -n " + strconv.Itoa(leaseGuardFileLimit))
}

// What a release did with a lease's container (LeaseView.ReleaseOutcome).
const (
	// LeaseOutcomeKeptWarm: reset and kept as its pool's warm container
	// (DP-27).
	LeaseOutcomeKeptWarm = "kept-warm"
	// LeaseOutcomeRemoved: removed with its own lease, or deleted because it
	// could not be reset (DP-15, DP-27).
	LeaseOutcomeRemoved = "removed"
	// LeaseOutcomeReset: reset and left in its pool, not counted warm (a
	// stopped or outdated container whose removal was refused, or a release
	// without the warm policy).
	LeaseOutcomeReset = "reset"
	// An interrupted return leaves no evidence of how the pool took the copy back.
	LeaseOutcomeReturned = "returned"
	// LeaseOutcomeLost: no longer zcp's — gone, free or another holder's —
	// so nothing was released and the record was dropped (DP-2).
	LeaseOutcomeLost = "lost"
)

// ReleaseOutcome is what the release that answered v did with its container:
// LeaseOutcomeKeptWarm, LeaseOutcomeRemoved, LeaseOutcomeReset, LeaseOutcomeReturned or
// LeaseOutcomeLost; "" for a view no release answered — a lease whose
// release failed stays held.
func (v LeaseView) ReleaseOutcome() string {
	switch {
	case v.State == LeaseStateLost:
		return LeaseOutcomeLost
	case v.State != LeaseStateReleased:
		return ""
	case v.containerRemoved || v.containerDeleted:
		return LeaseOutcomeRemoved
	case v.keptWarm:
		return LeaseOutcomeKeptWarm
	case v.resetConfirmed:
		return LeaseOutcomeReset
	}
	return LeaseOutcomeReturned
}

// LeaseBranchGroup is what `zerops_lease action=release branch=<branch>`
// (repo optional) would release — every lease zcp holds, by its records, of
// the branch of one repository (DP-17, DP-23), earliest acquired first — read
// from the records alone, never the orchestrator or a container, and refused
// the way that release refuses it: a branch zcp holds no lease of, one it
// leases for several repositories without repo, a repo that is no clone URL.
func LeaseBranchGroup(stateDir, repo, branch string) ([]LeaseTargetInfo, error) {
	if err := validateLeaseBranch(branch); err != nil {
		return nil, err
	}
	group, err := branchLeaseRecords(stateDir, strings.TrimSpace(repo), branch)
	if err != nil {
		return nil, err
	}
	out := make([]LeaseTargetInfo, 0, len(group))
	for _, r := range group {
		info := r.targetInfo()
		info.Repo, info.Branch = recordRepo(r), recordBranch(r)
		out = append(out, info)
	}
	return out, nil
}
