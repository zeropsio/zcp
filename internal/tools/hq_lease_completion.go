package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/httpc"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
)

// leaseBranchRelease guards and releases the confirmed group at head, the
// release nobody pressed (DP-34): at a change's Merge or Drop the group's
// checkouts must stand at head; head "" is the release once HQ answered the
// take of the change's Accept build, which matches no head.
type leaseBranchRelease func(ctx context.Context, repo, branch, head string, confirm func([]ops.LeaseTargetInfo) bool) (ops.LeaseChange, error)

// leaseBranchReleaseFor is the terminal-change release over the same lease
// dependencies as zerops_lease. It forgets session records for every lease
// the release ended.
func leaseBranchReleaseFor(client platform.Client, projectID, stateDir string, mounter ops.Mounter, ssh ops.SSHDeployer, rt runtime.Info) leaseBranchRelease {
	if client == nil || stateDir == "" || !rt.InContainer || !rt.MateEnabled {
		return nil
	}
	deps := LeaseDepsFor(client, projectID, stateDir, ops.NewSwarmFactory(httpc.Within(ops.LeaseCallTimeout)), mounter, ssh, rt)
	return settledRelease(deps)
}

// settledRelease is the release nobody pressed over deps (leaseBranchRelease).
func settledRelease(deps ops.LeaseDeps) leaseBranchRelease {
	stateDir := deps.StateDir
	return func(ctx context.Context, repo, branch, head string, confirm func([]ops.LeaseTargetInfo) bool) (ops.LeaseChange, error) {
		release := ops.LeaseReleaseGroupAtHead
		if head == "" {
			release = func(ctx context.Context, deps ops.LeaseDeps, repo, branch, _ string, confirm func([]ops.LeaseTargetInfo) bool) (ops.LeaseChange, error) {
				return ops.LeaseReleaseGroupAccepted(ctx, deps, repo, branch, confirm)
			}
		}
		change, err := release(ctx, deps, repo, branch, head, confirm)
		forgetLeaseSessions(stateDir, change.Leases)
		return change, leaseBranchReleaseError(err)
	}
}

// mergedMainWait bounds how long a merged change's copies stay for main's
// preview of their repository: a stage the stand-up imports and builds runs
// within minutes, and one that never runs (its build failed, or no stage
// runs the repository) frees its copies once it passed.
const mergedMainWait = 30 * time.Minute

// mergedMainWaits is whether what a merged change ran on keeps answering
// (DP-34): its copies' and previews' addresses answer the merged code until
// main's preview runs it, so after a merge the person always has an address
// to open. It waits while HQ's state names change merged less than
// mergedMainWait ago (its updatedAt) and, for any repository of the change
// whose stage HQ names a commit, the runs value names no main's preview of
// it or one not running or asleep at that commit: the change's previews and
// copies go together, so a web preview built against its API preview never
// outlives it. Each wait asks for a wake at its bound (ops.WakeRunsReadersAt). A fact
// unread, or a change not merged, waits for nothing: what ran it goes as at
// any settlement.
func mergedMainWaits(read hq.MateRead, change *hq.MateChange, now time.Time) (until time.Time, wait bool) {
	if change == nil || change.State != hq.ChangeMerged {
		return time.Time{}, false
	}
	merged, err := time.Parse(time.RFC3339, change.UpdatedAt)
	if err != nil {
		return time.Time{}, false
	}
	until = merged.Add(mergedMainWait)
	if !now.Before(until) {
		return time.Time{}, false
	}
	status, err := mate.ReadStatus(mate.StatusFilePath())
	if err != nil || status.Runs == nil {
		return time.Time{}, false
	}
	for _, repoOf := range change.Repos {
		repo, err := read.Repo(repoOf.Repo)
		if err != nil || repo == nil {
			return time.Time{}, false
		}
		stage := repo.Stage()
		if stage == "" {
			continue
		}
		mains := 0
		for _, run := range *status.Runs {
			if run.Slot != mate.RunMain || run.Repo != repoOf.Repo {
				continue
			}
			mains++
			serving := run.State == mate.RunRunning || run.State == mate.RunAsleep
			if !serving || run.Commit == nil || !sameCommitPrefix(*run.Commit, stage) {
				ops.WakeRunsReadersAt(until)
				return until, true
			}
		}
		if mains == 0 {
			ops.WakeRunsReadersAt(until)
			return until, true
		}
	}
	return time.Time{}, false
}

// mergedCopiesWait is mergedMainWaits for the copies of repo on branch, a
// change HQ answered settled in state.
func mergedCopiesWait(frame hq.MateRead, repo, branch, state string, now time.Time) (time.Time, bool) {
	if state != hq.ChangeMerged {
		return time.Time{}, false
	}
	changes, err := frame.Changes(repo)
	if err != nil {
		return time.Time{}, false
	}
	i := slices.IndexFunc(changes, func(c hq.MateChange) bool { return c.Branch == branch && c.State == hq.ChangeMerged })
	if i < 0 {
		return time.Time{}, false
	}
	return mergedMainWaits(frame, &changes[i], now)
}

// sameCommitPrefix is whether two commit ids, either abbreviated, name the
// same commit.
func sameCommitPrefix(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

// leaseGroupOnHQ is one group of agent-held leases of a repository in the
// application HQ holds this Mate in.
type leaseGroupOnHQ struct {
	repo, repoURL, branch string
	leases                []ops.LeaseTargetInfo
}

// releaseSettledLeases releases copies at the branch's head HQ answers as
// merged or closed, subject to the branch's unforced release guard. A copy the
// agent took after its change settled is in use, so its group stays.
func releaseSettledLeases(
	ctx context.Context,
	stateDir string,
	frame hq.MateRead,
	readState func() hq.MateRead,
	release leaseBranchRelease,
	mergedWait bool,
) []string {
	if release == nil || readState == nil {
		return nil
	}
	// An unread application or inventory answer releases nothing; the pass
	// says an unread state once.
	appID, err := frame.App()
	if err != nil || appID == nil {
		return nil
	}
	if _, err := frame.InventoryBranches(); err != nil {
		return []string{fmt.Sprintf("leases on settled branches stay: %v", err)}
	}
	var lines []string
	for _, group := range leaseGroupsOnHQ(stateDir, *appID) {
		answer, err := settledAnswer(frame, group.repo, group.branch)
		if err != nil {
			continue
		}
		head, settled := answer.SettledHead()
		if !settled {
			continue
		}
		if until, wait := mergedCopiesWait(frame, group.repo, group.branch, answer.State, time.Now()); mergedWait && wait {
			lines = append(lines, fmt.Sprintf("repository %q: branch %q was merged at %.12s; its copies keep the Draft's address answering until main's preview runs the merge, at the latest until %s",
				group.repo, group.branch, head, until.UTC().Format("15:04 UTC")))
			continue
		}
		change, err := frame.ChangeOn(group.repo, group.branch)
		if err != nil {
			continue
		}
		checked := false
		confirmed := false
		released, err := release(ctx, group.repoURL, group.branch, head, func(leases []ops.LeaseTargetInfo) bool {
			checked = true
			group.leases = leases
			read := readState()
			currentApp, err := read.App()
			if err != nil || currentApp == nil || *currentApp != *appID {
				return false
			}
			latest, err := settledAnswer(read, group.repo, group.branch)
			if err != nil {
				return false
			}
			if currentHead, settled := latest.SettledHead(); !settled || currentHead != head {
				return false
			}
			for _, lease := range leases {
				if lease.HQ == nil || lease.HQ.AppID != *appID || lease.HQ.Repo != group.repo {
					return false
				}
				if !lease.Caller && maybeTakenAfter(change, lease) {
					return false
				}
			}
			answer = latest
			confirmed = true
			return true
		})
		ops.NameLeaseEnd(stateDir, released.Leases, fmt.Sprintf("HQ said that %s was %s", group.branch, answer.State))
		if !confirmed {
			if pool, asleep := ops.PoolAsleep(err); asleep {
				lines = append(lines, fmt.Sprintf("repository %q: branch %q was %s at %.12s; its copies stay while pool %s sleeps, and the next acquire from it releases them",
					group.repo, group.branch, answer.State, head, pool))
				continue
			}
			if !checked && err != nil && !errors.Is(err, ops.ErrNoLeaseOfBranch) {
				lines = append(lines, fmt.Sprintf("repository %q: could not inspect copies on %q (%s); the next pass tries again", group.repo, group.branch, err))
			}
			continue
		}
		if err != nil || len(released.Leases) > 0 {
			lines = append(lines, fmt.Sprintf("repository %q: %s", group.repo, settlementWords(*answer, head, group, released, err)))
		}
	}
	return append(lines, releaseOrphanCallers(ctx, stateDir, *appID, release)...)
}

// branchAnswers is what HQ's answer says of a branch: a hq.MateRead or its
// hq.MateState.
type branchAnswers interface {
	InventoryBranch(repo, branch string) (*hq.InventoryBranch, error)
	ChangeOn(repo, branch string) (*hq.MateChange, error)
}

// settledAnswer is what HQ says of the Mate's branch in repo: its inventory
// answer, or, for a branch the Mate never reported, its newest change there
// once merged or closed. A parked or slow copy keeps its branch out of the
// report, and HQ answers only what was reported.
func settledAnswer(read branchAnswers, repo, branch string) (*hq.InventoryBranch, error) {
	answer, err := read.InventoryBranch(repo, branch)
	if err != nil || answer != nil {
		return answer, err
	}
	change, err := read.ChangeOn(repo, branch)
	if err != nil || change == nil || (change.State != hq.ChangeMerged && change.State != hq.ChangeClosed) {
		return nil, err
	}
	return &hq.InventoryBranch{Repo: repo, Branch: branch, State: change.State, Head: settledHeadIn(*change, repo)}, nil
}

// settledHeadIn is the head the settled change ended at in repo.
func settledHeadIn(change hq.MateChange, repo string) *string {
	at, _ := change.In(repo)
	if at.LandedHead != nil {
		return at.LandedHead
	}
	return at.Head
}

// maybeTakenAfter reports whether the agent may have taken the copy when the
// branch's settled change had ended already. A change past HQ's list (nil)
// has no time, so only a copy that cut the branch is sure to be older.
func maybeTakenAfter(change *hq.MateChange, lease ops.LeaseTargetInfo) bool {
	if change == nil || change.UpdatedAt == "" {
		return !lease.CutBranch
	}
	return lease.AcquiredAfter(change.UpdatedAt)
}

// releaseOrphanCallers releases the copies zcp holds for the callers of a
// Draft whose branch holds no copy of the agent's any more (DP-44): the
// Draft's own copies went at its Accept, Merge or Drop, or the agent let
// them go, so a caller's copy serves nothing, and one in a repository the
// change never touched has no settled branch of its own to end it. The
// release is the one nobody pressed, through the unforced guard.
func releaseOrphanCallers(ctx context.Context, stateDir, app string, release leaseBranchRelease) []string {
	leases, err := ops.LeaseBranches(stateDir)
	if err != nil {
		return nil
	}
	drafts := map[string]bool{} // branch → the agent holds a copy of it
	for _, lease := range leases {
		if !lease.MateHeld && !lease.Caller && lease.HQ != nil && lease.HQ.AppID == app {
			drafts[lease.Branch] = true
		}
	}
	var lines []string
	for _, group := range leaseGroupsOnHQ(stateDir, app) {
		if drafts[group.branch] {
			continue
		}
		released, err := release(ctx, group.repoURL, group.branch, "", func(held []ops.LeaseTargetInfo) bool {
			group.leases = held
			copies, err := readDraftCopies(stateDir, app, group.branch)
			return err == nil && len(copies.agent) == 0 && !slices.ContainsFunc(held, func(lease ops.LeaseTargetInfo) bool {
				return !lease.Caller || lease.HQ == nil || lease.HQ.AppID != app
			})
		})
		ops.NameLeaseEnd(stateDir, released.Leases, "the Draft it was called from held no copy any more")
		if errors.Is(err, ops.ErrNoLeaseOfBranch) || err == nil && len(released.Leases) == 0 {
			continue
		}
		lines = append(lines, fmt.Sprintf("repository %q: %s", group.repo, orphanCallerWords(group, released, err)))
	}
	return lines
}

// orphanCallerWords says what became of the callers' copies of a branch the
// agent holds no copy of.
func orphanCallerWords(group leaseGroupOnHQ, released ops.LeaseChange, err error) string {
	aliases := make([]string, 0, len(group.leases))
	for _, lease := range group.leases {
		aliases = append(aliases, lease.Alias)
	}
	held := strings.Join(aliases, ", ")
	if pool, asleep := ops.PoolAsleep(err); asleep {
		return fmt.Sprintf("the copies %s zcp holds for the callers of branch %q serve no copy of the agent's any more, but stay while pool %s sleeps, and the next acquire from it releases them", held, group.branch, pool)
	}
	if err != nil {
		return fmt.Sprintf("the copies %s zcp holds for the callers of branch %q serve no copy of the agent's any more, but were not released (%v); the next pass tries again", held, group.branch, err)
	}
	went := make([]string, 0, len(released.Leases))
	for _, lease := range released.Leases {
		if lease.Error == "" {
			went = append(went, lease.Alias)
		}
	}
	return fmt.Sprintf("branch %q holds no copy of the agent's any more, so zcp released %s, the copies it held for the branch's callers", group.branch, strings.Join(went, ", "))
}

// acceptRelease is the release an Accept build owes its change's dev copies
// (docs/spec-workflows.md §8 DP-34), recorded when HQ answered its take and
// run when the build settles: takenAt is when the take was answered.
type acceptRelease struct {
	build   string
	number  int
	takenAt string
}

// takeAcceptRelease records the release an Accept build's answered take owes,
// once per build (ops.AcceptReleaseDue): a take resumed after it ran, or one
// whose earlier run never recorded it, owes none. Nil when nothing is owed;
// the line says a record that could not be read.
func takeAcceptRelease(ctx context.Context, stateDir string, build hq.PreviewBuild, resumed bool) (*acceptRelease, []string) {
	takenAt, due, err := ops.AcceptReleaseDue(ctx, stateDir, build.ID, resumed, time.Now())
	if err != nil {
		return nil, []string{fmt.Sprintf("change #%d's dev copies stay until it merges or is dropped: %v", build.Number, err)}
	}
	if !due {
		return nil, nil
	}
	return &acceptRelease{build: build.ID, number: build.Number, takenAt: takenAt}, nil
}

// releaseAcceptedCopies settles what an Accept build owes once HQ recorded
// its outcome. A passed build's previews answer (each part's probe passed,
// its subdomain enabled), so the change's dev copies end then and never
// sooner: until that moment the person keeps the Draft's address to open.
// It releases every agent-held lease group of the change's branch in app, in
// every repository, through the unforced branch guard; a group holding a
// copy the agent acquired after the take was answered is newer work, left to
// the agent. A group the guard keeps (work a release would lose, a pool
// asleep, a copy that does not answer) stays until the change's Merge or
// Drop, and the lines name it. A build that did not pass releases nothing:
// the Mate repairs the change in its copies, which end at the next Accept
// that passes, or at Merge or Drop.
func releaseAcceptedCopies(ctx context.Context, stateDir, app string, owed *acceptRelease, outcome hq.PreviewBuildState, read hq.MateRead, release leaseBranchRelease) []string {
	if owed == nil || release == nil {
		return nil
	}
	number := owed.number
	var lines []string
	if outcome == hq.PreviewBuildPassed {
		var branchRead bool
		lines, branchRead = releaseAcceptedGroups(ctx, stateDir, app, number, owed.takenAt, read, release)
		if !branchRead {
			// Nothing was released and the record stays: a take resumed
			// before HQ recorded the outcome runs the release again, else the
			// copies end at the change's Merge or Drop.
			return lines
		}
		// A caller leased while the release ran is released once the
		// Draft's own copies are gone.
		lines = append(lines, releaseOrphanCallers(ctx, stateDir, app, release)...)
	} else {
		lines = []string{fmt.Sprintf("the build accepting change #%d ended %s, so its dev copies stay: a later accepting build that passes, or the change's merge or drop, ends them", number, outcome)}
	}
	if err := ops.FinishAcceptRelease(ctx, stateDir, owed.build); err != nil {
		lines = append(lines, fmt.Sprintf("the release of change #%d's dev copies was not recorded (%v): a resumed take runs it again for the copies acquired before it was taken", number, err))
	}
	return lines
}

// releaseAcceptedGroups releases the groups of change number's branch whose
// every copy of the agent's was acquired by takenAt; false when the change's
// branch was not read, and nothing was released.
func releaseAcceptedGroups(ctx context.Context, stateDir, app string, number int, takenAt string, read hq.MateRead, release leaseBranchRelease) ([]string, bool) {
	state, err := read.State()
	if err != nil {
		return []string{fmt.Sprintf("change #%d's dev copies stay until it merges or is dropped: its branch was not read (%v)", number, err)}, false
	}
	change, err := state.Change(number)
	if err != nil {
		return []string{fmt.Sprintf("change #%d's dev copies stay until it merges or is dropped: its branch was not read (%v)", number, err)}, false
	}
	if change == nil || change.Branch == "" {
		return []string{fmt.Sprintf("change #%d's dev copies stay until it merges or is dropped: HQ's state names no branch of it", number)}, true
	}
	if change.Previews == hq.PreviewsStop {
		// A push after the pass voided the Accept: the copies run the newer
		// Draft, whose next Accept ends them.
		return []string{fmt.Sprintf("change #%d is a Draft again (newer work stopped its previews), so its dev copies stay with that work", number)}, true
	}
	var lines []string
	for _, group := range leaseGroupsOnHQ(stateDir, app) {
		if group.branch != change.Branch {
			continue
		}
		released, err := release(ctx, group.repoURL, group.branch, "", func(leases []ops.LeaseTargetInfo) bool {
			group.leases = leases
			return !slices.ContainsFunc(leases, func(lease ops.LeaseTargetInfo) bool {
				// A copy zcp leased for a caller is the Draft's, never the
				// agent's newer work, whenever the callers pass took it.
				return lease.HQ == nil || lease.HQ.AppID != app || lease.HQ.Repo != group.repo || !lease.Caller && lease.AcquiredAfter(takenAt)
			})
		})
		ops.NameLeaseEnd(stateDir, released.Leases, fmt.Sprintf("the person accepted #%d and its build passed", number))
		if errors.Is(err, ops.ErrNoLeaseOfBranch) || err == nil && len(released.Leases) == 0 {
			continue
		}
		lines = append(lines, fmt.Sprintf("repository %q: %s", group.repo, acceptedReleaseWords(number, group, released, err)))
	}
	return lines, true
}

// acceptedReleaseWords says what an Accept's take did to a group's copies.
func acceptedReleaseWords(number int, group leaseGroupOnHQ, released ops.LeaseChange, err error) string {
	aliases := make([]string, 0, len(group.leases))
	for _, lease := range group.leases {
		aliases = append(aliases, lease.Alias)
	}
	held := strings.Join(aliases, ", ")
	accepted := fmt.Sprintf("the build accepting change #%d passed and its previews answer", number)
	var refusal *ops.LeaseUnsavedError
	if pool, asleep := ops.PoolAsleep(err); asleep {
		return fmt.Sprintf("%s, but the copies of %q stay while pool %s sleeps, until the change merges or is dropped", accepted, group.branch, pool)
	}
	switch {
	case errors.As(err, &refusal):
		return fmt.Sprintf("%s, but its copies %s of %q stay while they hold what stands nowhere else, also once the change merges or is dropped: %s", accepted, held, group.branch, unsavedWorkWords(refusal))
	case err != nil:
		return fmt.Sprintf("%s, but its copies %s of %q stay until the change merges or is dropped (%s)", accepted, held, group.branch, err)
	}
	words := accepted + releasedCopiesWords(released.Leases, fmt.Sprintf("the copies of %q", group.branch), "stay until the change merges or is dropped")
	return joinNext(words, leaseRewireNext(released.Rewired))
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
		already := slices.ContainsFunc(groups, func(group leaseGroupOnHQ) bool {
			return group.repo == ref.Repo && group.branch == lease.Branch && topology.SameRepoURL(group.repoURL, lease.Repo)
		})
		if !already {
			groups = append(groups, leaseGroupOnHQ{repo: ref.Repo, repoURL: lease.Repo, branch: lease.Branch})
		}
	}
	slices.SortFunc(groups, func(a, b leaseGroupOnHQ) int {
		return cmp.Or(cmp.Compare(a.repo, b.repo), cmp.Compare(a.branch, b.branch), cmp.Compare(a.repoURL, b.repoURL))
	})
	return groups
}

func settlementWords(answer hq.InventoryBranch, head string, group leaseGroupOnHQ, released ops.LeaseChange, err error) string {
	standing := fmt.Sprintf("branch %q was %s at %.12s", group.branch, answer.State, head)
	aliases := make([]string, 0, len(group.leases))
	for _, lease := range group.leases {
		aliases = append(aliases, lease.Alias)
	}
	held := strings.Join(aliases, ", ")
	var refusal *ops.LeaseUnsavedError
	var words string
	switch {
	case errors.As(err, &refusal):
		words = fmt.Sprintf("%s, but its copies %s were not released: %s; the next pass tries again", standing, held, unsavedWorkWords(refusal))
	case err != nil:
		words = fmt.Sprintf("%s, but its copies %s were not released (%s); the next pass tries again", standing, held, err)
	default:
		words = standing + releasedCopiesWords(released.Leases, "its copies", "stay held and the next pass tries again")
	}
	return joinNext(words, leaseRewireNext(released.Rewired))
}

// releasedCopiesWords says which of leases, the copies what names, a release
// freed, and that the ones still held stay as stays says. A lease whose
// container went counts as freed though its record stays: its error says so.
func releasedCopiesWords(leases []ops.LeaseView, what, stays string) string {
	var went, held []string
	for _, lease := range leases {
		withError := fmt.Sprintf("%s (%s)", lease.Alias, lease.Error)
		switch {
		case lease.DropCall() != "":
			went = append(went, withError)
		case lease.Error != "":
			held = append(held, withError)
		default:
			went = append(went, lease.Alias+releaseOutcomeWords(lease.ReleaseOutcome()))
		}
	}
	still := strings.Join(held, ", ") + " " + stays
	switch {
	case len(went) == 0:
		return ", but " + still
	case len(held) == 0:
		return fmt.Sprintf(", so zcp released %s: %s", what, strings.Join(went, ", "))
	default:
		return fmt.Sprintf(", so zcp released %s: %s; %s", what, strings.Join(went, ", "), still)
	}
}

func unsavedWorkWords(refusal *ops.LeaseUnsavedError) string {
	parts := make([]string, 0, len(refusal.Leases)+1)
	for _, lease := range refusal.Leases {
		parts = append(parts, lease.Alias+" holds "+lease.Describe())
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

// followLeaseSettlement is the Mate service's look, at each wake, at the
// branches HQ answers settled in the wake's read of the Mate's state, self.
func followLeaseSettlement(ctx context.Context, d devGitDeps, self func() hq.MateRead) []string {
	if d.release == nil {
		return nil
	}
	hqc, err := hq.Open(nil, hqIdentity(d.rt))
	if err != nil {
		return nil
	}
	read := self()
	if read.Err() != nil {
		return []string{read.Standing()}
	}
	lines := releaseSettledLeases(ctx, d.stateDir, read, func() hq.MateRead {
		return hqc.ReadMate(hq.MatePartChanges, hq.MatePartInventoryBranches)
	}, d.release, true)
	if d.client != nil && d.ssh != nil {
		if err := pruneSettledBranches(ctx, d, hqc.Address(), read); err != nil {
			lines = append(lines, fmt.Sprintf("settled Git branches: %v", err))
		}
	}
	return lines
}

func pruneSettledBranches(ctx context.Context, d devGitDeps, address string, read hq.MateRead) error {
	services, err := InventoryServices(d.stateDir, address)
	if err != nil {
		return fmt.Errorf("find dev checkouts: %w", err)
	}
	deps := LeaseDepsFor(d.client, d.rt.ProjectID, d.stateDir, d.swarm, nil, d.ssh, d.rt)
	if err := ops.PruneInventoryBranches(ctx, deps, read, services); err != nil {
		return fmt.Errorf("prune local refs: %w", err)
	}
	return nil
}

// acquireSettlement is an acquire's settlement before it reserves (DP-34):
// the same judgement the Mate service makes at a change's end, over a fresh
// read of the Mate's state, every group but the acquired branch's own, which
// the acquire reuses. It does not wait on main for a merged change: new work
// takes a container before a merged Draft's address does.
func acquireSettlement(deps ops.LeaseDeps, rt runtime.Info) func(ctx context.Context, repo, branch string) {
	release := settledRelease(deps)
	read := func(parts ...hq.MatePart) hq.MateRead { return hqIdentity(rt).ReadMate(parts...) }
	return func(ctx context.Context, repo, branch string) {
		releaseSettledLeases(ctx, deps.StateDir, read(hq.MatePartRepos, hq.MatePartChanges, hq.MatePartInventoryBranches), func() hq.MateRead {
			return read(hq.MatePartChanges, hq.MatePartInventoryBranches)
		}, releaseOthers(release, repo, branch), false)
	}
}

// releaseOthers is release refusing repo's branch as one it holds no lease of,
// so the settlement passes it by in silence.
func releaseOthers(release leaseBranchRelease, repo, branch string) leaseBranchRelease {
	return func(ctx context.Context, groupRepo, groupBranch, head string, confirm func([]ops.LeaseTargetInfo) bool) (ops.LeaseChange, error) {
		if groupBranch == branch && topology.SameRepoURL(groupRepo, repo) {
			return ops.LeaseChange{}, ops.ErrNoLeaseOfBranch
		}
		return release(ctx, groupRepo, groupBranch, head, confirm)
	}
}
