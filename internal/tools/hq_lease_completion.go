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
	"github.com/zeropsio/zcp/internal/schema"
)

// leaseBranchRelease releases the captured leases through the shared guard,
// using the head HQ still names as accepted for their branch.
type leaseBranchRelease func(ctx context.Context, repo, branch string, accepted func([]ops.LeaseTargetInfo) string) (ops.LeaseChange, error)

// LeaseDepsFor is what zerops_lease runs its operations on in the container
// rt describes, and so what every release beside the tool runs on — the HQ
// pass's (DP-34) and `zcp lease release`'s (DP-35): the lease operations over
// client and swarm, a lease's ssh alias and mount through mounter (nil: no
// host side), git in its container through ssh, each pool's warm container
// (DP-27), the HQ a repository is recognised on, and — inside a Mate — git
// against that HQ relayed (DP-16), a warm clone of a repository there held by
// a zcp process of its own (DP-32).
func LeaseDepsFor(client platform.Client, projectID, stateDir string, swarm ops.SwarmFactory, mounter ops.Mounter, ssh ops.SSHDeployer, rt runtime.Info) ops.LeaseDeps {
	deps := leaseDeps(client, projectID, stateDir, swarm, mounter, ssh)
	deps.HoldWarmClone = startHeldWarmClone
	return leaseDepsIn(deps, rt)
}

// leaseDepsIn is deps in the container rt describes: the HQ a repository is
// recognised on and, inside a Mate, zcp's git against it in a leased
// container run relayed (DP-12, DP-16).
func leaseDepsIn(deps ops.LeaseDeps, rt runtime.Info) ops.LeaseDeps {
	if rt.InContainer {
		deps.SupervisorRelease = ops.NewLeaseSupervisorRelease(rt.ZCPVersion)
	}
	// The HQ a repository is recognised on is the one the container rt
	// presents itself to, read at each acquire, as the wiring reads it for a
	// dev service.
	deps.HQAddress = func() string { return hqAddress(rt) }
	if rt.MateEnabled {
		if deps.StartSource.State == nil {
			deps.StartSource = ops.LeaseStartSource{
				State: func() (hq.MateStateDocument, error) { return hqIdentity(rt).ReadMateState() },
				Ref: func(ctx context.Context, remote, ref string) (string, error) {
					return ops.ReadLeaseStartRef(ctx, hqIdentity(rt), remote, ref)
				},
			}
		}
		// Inside a Mate zcp answers a lease's git against HQ with the Mate's
		// project key over the session, as it answers a wired dev service's;
		// the pool stores no HQ credential. An ssh that runs no relayed
		// session leaves that git unanswered, and its checkout says so.
		if relayed, err := hqRelayed(deps.SSH, &http.Client{Timeout: hqCallTimeout}, rt); err == nil {
			deps.HQGit = relayed
		}
	}
	return deps
}

// ReleaseLeaseBranch is the tool's release of a branch, unforced: every lease
// zcp holds of branch of repo (repo empty: the one repository zcp leases the
// branch for), all or none, refused while any holds work a release would lose
// (ops.LeaseUnsavedError) — the path the tool and `zcp lease release` share;
// the HQ pass uses the same guard and release on its captured group.
func ReleaseLeaseBranch(ctx context.Context, deps ops.LeaseDeps, repo, branch string) (ops.LeaseChange, error) {
	return releaseLeaseBranch(ctx, deps, repo, branch, false)
}

// releaseLeaseBranch is zerops_lease action=release branch=<branch>: the
// group's release (ops.LeaseReleaseGroupChange), git's stderr from an ssh
// failure put into the refusal (withLeaseSSHStderr), a refusal for unsaved
// work kept as it is so its typed reader still finds it.
func releaseLeaseBranch(ctx context.Context, deps ops.LeaseDeps, repo, branch string, force bool) (ops.LeaseChange, error) {
	change, err := ops.LeaseReleaseGroupChange(ctx, deps, repo, branch, force)
	return change, leaseBranchReleaseError(err)
}

func leaseBranchReleaseError(err error) error {
	var unsaved *ops.LeaseUnsavedError
	if err != nil && !errors.As(err, &unsaved) {
		return withLeaseSSHStderr(err)
	}
	return err
}

// leaseBranchReleaseFor is the HQ pass's release in the container rt
// describes, over the deps zerops_lease runs on: it confirms the captured
// group before the shared guard and release reach the pools' orchestrators.
func leaseBranchReleaseFor(client platform.Client, projectID, stateDir string, mounter ops.Mounter, ssh ops.SSHDeployer, rt runtime.Info) leaseBranchRelease {
	if client == nil || stateDir == "" || !rt.InContainer || !rt.MateEnabled {
		return nil
	}
	deps := LeaseDepsFor(client, projectID, stateDir, ops.NewSwarmFactory(&http.Client{Timeout: ops.LeaseCallTimeout}), mounter, ssh, rt)
	return func(ctx context.Context, repo, branch string, accepted func([]ops.LeaseTargetInfo) string) (ops.LeaseChange, error) {
		change, err := ops.LeaseReleaseGroupAccepted(ctx, deps, repo, branch, accepted)
		return change, leaseBranchReleaseError(err)
	}
}

// hqPassOption configures a repository pass (reconcileHQRepositories).
type hqPassOption func(*hqPassConfig)

// hqPassConfig is what a pass's options set.
type hqPassConfig struct {
	schemas *schema.Cache
	// release releases an accepted change's leases (DP-34); nil releases
	// none.
	release leaseBranchRelease
	// recipeFollows: the recipe reconcile runs right after the pass
	// (reconcileMateRepositories), so the pass leaves a conflicting
	// import-files change to it (recipeChangeTurn).
	recipeFollows bool
}

// withRecipeFollowing says the recipe reconcile runs right after the pass.
func withRecipeFollowing() hqPassOption {
	return func(c *hqPassConfig) { c.recipeFollows = true }
}

// withLeaseCompletion lets a Mate's pass release the leases of every branch
// whose current head HQ accepted through release (DP-34).
func withLeaseCompletion(release leaseBranchRelease) hqPassOption {
	return func(c *hqPassConfig) { c.release = release }
}

// hqPassConfigOf is the config opts set.
func hqPassConfigOf(opts []hqPassOption) hqPassConfig {
	var cfg hqPassConfig
	for _, opt := range opts {
		opt(&cfg)
	}
	return cfg
}

// leaseGroupOnHQ is one group of leases zcp holds (DP-17) of a repository of
// the application HQ holds the Mate in: the repository's name there, its
// clone URL as the records keep it, the branch and the leases.
type leaseGroupOnHQ struct {
	repo, repoURL, branch string
	leases                []ops.LeaseTargetInfo
}

// releaseCompletedLeases selects branches with accepted heads then confirms
// each against the current link, after the branch's leases are captured.
func releaseCompletedLeases(ctx context.Context, stateDir, address string, appID *string, changes []hq.MateChange, readState func(context.Context) (hq.MateState, error), release leaseBranchRelease) []string {
	if release == nil || readState == nil || appID == nil {
		return nil
	}
	var lines []string
	for _, group := range leaseGroupsOnHQ(stateDir, address, *appID) {
		if acceptedChangeOn(changes, group.repo, group.branch) == nil {
			continue
		}
		var change *hq.MateChange
		checked := false
		confirmed := ""
		released, err := release(ctx, group.repoURL, group.branch, func(leases []ops.LeaseTargetInfo) string {
			checked = true
			group.leases = leases
			state, err := readState(ctx)
			if err != nil || state.AppID == nil || *state.AppID != *appID {
				return ""
			}
			for _, kept := range changesIn(hqChanges(stateDir), *appID, group.repo) {
				if kept.Branch == group.branch && state.Rev < kept.StateRev {
					return ""
				}
			}
			change = acceptedChangeOn(state.Changes, group.repo, group.branch)
			if change == nil || settlementUnprovenFor(leases, change.UpdatedAt) {
				return ""
			}
			confirmed = *change.AcceptedHead
			return confirmed
		})
		if confirmed == "" {
			if !checked && err != nil && !errors.Is(err, ops.ErrNoLeaseOfBranch) {
				lines = append(lines, fmt.Sprintf("repository %q: could not inspect leases on %q (%s); the next pass tries again", group.repo, group.branch, err))
			}
			continue
		}
		if err != nil || len(released.Leases) > 0 {
			lines = append(lines, fmt.Sprintf("repository %q: %s", group.repo, completionWords(*change, group, released, err)))
		}
	}
	return lines
}

// leaseGroupsOnHQ is every group of leases zcp holds of a repository of appID
// on this Mate's HQ (address), by repository and branch.
func leaseGroupsOnHQ(stateDir, address, appID string) []leaseGroupOnHQ {
	leases, _ := ops.LeaseBranches(stateDir)
	var groups []leaseGroupOnHQ
	for _, l := range leases {
		if l.MateHeld {
			continue
		}
		app, repo, ok := hq.RepoOfURL(address, l.Repo)
		if !ok || app != appID {
			continue
		}
		i := slices.IndexFunc(groups, func(g leaseGroupOnHQ) bool { return g.repo == repo && g.branch == l.Branch })
		if i < 0 {
			groups = append(groups, leaseGroupOnHQ{repo: repo, repoURL: l.Repo, branch: l.Branch})
			i = len(groups) - 1
		}
		groups[i].leases = append(groups[i].leases, l)
	}
	slices.SortFunc(groups, func(a, b leaseGroupOnHQ) int {
		return cmp.Or(cmp.Compare(a.repo, b.repo), cmp.Compare(a.branch, b.branch))
	})
	return groups
}

// Use the newest entry for the branch. A visible draft head newer than the
// accepted head keeps the copy even if that copy has yet to fetch the draft.
func acceptedChangeOn(changes []hq.MateChange, repo, branch string) *hq.MateChange {
	var newest *hq.MateChange
	for i := range changes {
		c := &changes[i]
		if c.Repo == repo && c.Branch == branch && (newest == nil || c.Number > newest.Number) {
			newest = c
		}
	}
	if newest == nil || newest.Head == nil || newest.AcceptedHead == nil || *newest.AcceptedHead == "" || *newest.Head != *newest.AcceptedHead {
		return nil
	}
	return newest
}

// settlementUnprovenFor reports whether the change's time fails to establish
// that every lease was acquired first. Acquisition records have whole-second
// precision, so settlement within that second cannot establish the order.
func settlementUnprovenFor(leases []ops.LeaseTargetInfo, settled string) bool {
	at, err := time.Parse(time.RFC3339, settled)
	if err != nil {
		return true
	}
	return slices.ContainsFunc(leases, func(l ops.LeaseTargetInfo) bool {
		acquired, err := time.Parse(time.RFC3339, l.AcquiredAt)
		return err != nil || at.Before(acquired.Add(time.Second))
	})
}

// completionWords describes what became of the branch's accepted copy.
func completionWords(change hq.MateChange, group leaseGroupOnHQ, released ops.LeaseChange, err error) string {
	head := fmt.Sprintf("HQ accepted change #%d on %q", change.Number, group.branch)
	aliases := make([]string, 0, len(group.leases))
	for _, l := range group.leases {
		aliases = append(aliases, l.Alias)
	}
	held := strings.Join(aliases, ", ")
	var refusal *ops.LeaseUnsavedError
	var words string
	switch {
	case errors.As(err, &refusal):
		words = fmt.Sprintf("%s, but its leases %s were not released: %s — commit it on a branch of your own and push it from the lease, and the next pass releases them; nothing unsaved is discarded unasked",
			head, held, unsavedWorkWords(refusal))
	case err != nil:
		words = fmt.Sprintf("%s, but its leases %s were not released (%s); the next pass tries again", head, held, err.Error())
	default:
		var went, stayed []string
		for _, v := range released.Leases {
			if v.Error != "" {
				stayed = append(stayed, fmt.Sprintf("%s (%s)", v.Alias, v.Error))
				continue
			}
			went = append(went, v.Alias+releaseOutcomeWords(v.ReleaseOutcome()))
		}
		words = fmt.Sprintf("%s, so zcp released its leases: %s", head, strings.Join(went, ", "))
		if len(stayed) > 0 {
			words += fmt.Sprintf("; the orchestrator would not release %s, which stays held — the next pass tries again", strings.Join(stayed, ", "))
		}
	}
	return joinNext(words, leaseRewireNext(released.Rewired))
}

// unsavedWorkWords names what each lease a refused release read holds: its
// files (the first ones, all counted) and its commits on no remote branch.
func unsavedWorkWords(refusal *ops.LeaseUnsavedError) string {
	parts := make([]string, 0, len(refusal.Leases)+1)
	for _, l := range refusal.Leases {
		var holds []string
		if l.FileCount > 0 {
			holds = append(holds, fmt.Sprintf("%d uncommitted or untracked file(s) (%s)", l.FileCount, strings.Join(l.Files, ", ")))
		}
		if l.CommitCount > 0 {
			commits := fmt.Sprintf("%d commit(s) on no remote branch", l.CommitCount)
			if len(l.Commits) > 0 {
				commits += " (" + strings.Join(l.Commits, "; ") + ")"
			}
			holds = append(holds, commits)
		}
		parts = append(parts, l.Alias+" holds "+strings.Join(holds, " and "))
	}
	if len(refusal.Unread) > 0 {
		parts = append(parts, strings.Join(refusal.Unread, ", ")+" could not be checked")
	}
	return strings.Join(parts, "; ")
}

// releaseOutcomeWords says what a release did with a lease's container, as a
// suffix of its alias.
func releaseOutcomeWords(outcome string) string {
	switch outcome {
	case ops.LeaseOutcomeKeptWarm:
		return " (kept as its pool's warm container)"
	case ops.LeaseOutcomeRemoved:
		return " (its container removed)"
	case ops.LeaseOutcomeLost:
		return " (no longer zcp's, so nothing was released)"
	case ops.LeaseOutcomeReset:
		return " (reset)"
	}
	return ""
}

// followLeaseCompletion is the Mate service's look for accepted changes
// (DP-34), run when the Mate's server put a new `state` frame's changes in
// place (keepMateDevGit): only while zcp holds a lease of a repository on
// this Mate's HQ, it reads the changes the link's last `state` frame brought
// (the Mate's state file) and releases what releaseCompletedLeases confirms
// against the latest file and local write revisions. No file, or one that cannot be
// read, holds no accepted head.
func followLeaseCompletion(ctx context.Context, d devGitDeps) []string {
	if d.release == nil {
		return nil
	}
	hqc, err := hq.Open(nil, hqIdentity(d.rt))
	if err != nil || len(hqLeaseBranches(d.stateDir, hqc.Address())) == 0 {
		return nil
	}
	frame, err := hqc.ReadMateState()
	if err != nil {
		return nil
	}
	return releaseCompletedLeases(ctx, d.stateDir, hqc.Address(), frame.AppID, frame.Changes, func(context.Context) (hq.MateState, error) { return hqc.ReadMateState() }, d.release)
}

// withRecipeSchemas shares the server schema cache with recipe conflict passes.
func withRecipeSchemas(schemas *schema.Cache) hqPassOption {
	return func(c *hqPassConfig) { c.schemas = schemas }
}
