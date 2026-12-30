package tools

import (
	"cmp"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

// What HQ's answers say of an open change, given to the one planner of its
// next step (workflow.ChangeStep), and the place the agent does it in.

// mateStateOf reads the Mate's state in HQ when first asked, nil unread.
type mateStateOf func() *hq.MateState

// mateStateAsked is the state read answers, asked for once.
func mateStateAsked(rt runtime.Info) mateStateOf {
	read := mateWhereRead(rt)
	return func() *hq.MateState {
		state, err := read().State()
		if err != nil {
			return nil
		}
		return &state
	}
}

// editChange is current as the planner reads it in repo, the repository of
// the copies it plans for. A person's push and the branch on GitHub are in
// the Mate's state alone, asked for only where the step turns on them.
func editChange(current *hq.Change, repo string, mate mateStateOf) *workflow.EditChange {
	accepted := ""
	if current.AcceptedVersion != nil {
		for _, in := range current.AcceptedVersion.Repos {
			if in.Repo == repo {
				accepted = in.Head
			}
		}
	}
	change := editChangeIn(current.Number, current.Branch, current.Repos, current.Standing, current.Next, current.PreviewBuild, repo, accepted)
	draft, side := current.Standing.Draft, current.Standing.Change
	undescribed := draft != nil && draft.Kind == hq.DraftWorking || draft == nil && change.AcceptedHead != change.Head
	if mate == nil || !undescribed && !divergedSide(side) {
		return change
	}
	state := mate()
	if state == nil {
		change.GitHubUnread = true
		return change
	}
	if s, err := state.Change(current.Number); err == nil && s != nil {
		withMateState(change, *state, *s)
	}
	return change
}

// mateEditChange is s, one of state's changes, as the planner reads it in
// repo.
func mateEditChange(state hq.MateState, s hq.MateChange, repo string) *workflow.EditChange {
	in, _ := s.In(repo)
	accepted := ""
	if in.AcceptedHead != nil {
		accepted = *in.AcceptedHead
	}
	change := editChangeIn(s.Number, s.Branch, s.Repos, s.Standing, s.Next, s.PreviewBuild, repo, accepted)
	withMateState(change, state, s)
	return change
}

func editChangeIn(number int, branch string, repos []hq.ChangeRepo, standing hq.ChangeStanding, next *hq.ChangeNext, build *hq.PreviewBuild, repo, accepted string) *workflow.EditChange {
	clashes := func(r hq.ChangeRepo) bool { return r.Repo != hq.RecipeRepo && r.Mergeability == hq.MergeConflict }
	change := &workflow.EditChange{
		Number: number, Repo: repo, Branch: strings.TrimPrefix(branch, "refs/heads/"), AcceptedHead: accepted,
		Standing: standing, Next: next, RecipeClashOnly: recipeReposClashOnly(repos),
		Elsewhere: workflow.ChangeElsewhere{
			Failed: build != nil && !buildFailedIn(*build, repo),
			Clash:  elsewhere(repos, repo, clashes),
		},
	}
	for _, in := range repos {
		if in.Repo == repo && in.Head != nil {
			change.Head = *in.Head
		}
	}
	change.FailedChecksRepo = failedChecksRepo(repos)
	return change
}

func failedChecksRepo(repos []hq.ChangeRepo) string {
	failed := ""
	for _, in := range repos {
		if in.Checks == hq.ChecksFailing || in.PullRequest != nil && in.PullRequest.Checks == hq.ChecksFailing {
			if failed != "" {
				return ""
			}
			failed = in.Repo
		}
	}
	return failed
}

// withMateState adds to change what the Mate's state alone names of it (s): a
// person's push at this very head, and its branch on GitHub.
func withMateState(change *workflow.EditChange, state hq.MateState, s hq.MateChange) {
	in, _ := s.In(change.Repo)
	change.PushedByPerson = s.DraftReason == hq.DraftPushedByPerson && in.Head != nil && *in.Head == change.Head
	change.Elsewhere.Diverged = elsewhere(s.Repos, change.Repo, func(r hq.ChangeRepo) bool { return r.MirrorDivergedSince != "" })
	change.GitHub = gitHubBranchOf(state, in)
}

// elsewhere is whether is holds in repos, and not in repo.
func elsewhere(repos []hq.ChangeRepo, repo string, is func(hq.ChangeRepo) bool) bool {
	return slices.ContainsFunc(repos, is) &&
		!slices.ContainsFunc(repos, func(r hq.ChangeRepo) bool { return r.Repo == repo && is(r) })
}

// divergedSide is whether side waits on commits its branch on GitHub holds
// that Mate did not put there.
func divergedSide(side *hq.StandingSide) bool {
	return side != nil && side.Kind == hq.StandingSending && side.Reason == hq.StandingDiverged
}

// gitHubBranchOf is a change's branch on GitHub in one of its repositories
// (in), as state names it: the GitHub repository HQ mirrors it to and the
// branch HQ published there, "" each while the state names none.
func gitHubBranchOf(state hq.MateState, in hq.ChangeRepo) workflow.GitHubBranch {
	gh := workflow.GitHubBranch{Branch: in.GitHubBranch}
	if r, err := state.Repo(in.Repo); err == nil && r != nil && r.Origin != nil && r.Origin.Mode == hq.OriginOnGitHub {
		gh.URL = r.Origin.URL
	}
	return gh
}

// openChangeStep is the step of open change s for a caller that reads no copy
// (a pass, a status): in a repository the Mate has work in, repo before the
// others, and in none where the change stands in repo. A repository the change
// was opened in and no push reached holds none of it while another does, and
// the recipe repository's own work is zcp's, so neither is ever the place.
func openChangeStep(state hq.MateState, s hq.MateChange, repo, branch string) workflow.EditStep {
	if s.Recipe() {
		// Core lands it by itself: the recipe turn words it (recipeChangeTurn).
		return workflow.EditStep{Action: workflow.EditUnknown}
	}
	pushed := slices.ContainsFunc(s.Repos, func(r hq.ChangeRepo) bool { return r.Repo != hq.RecipeRepo && r.Head != nil })
	var first *workflow.EditStep
	for _, in := range append([]string{repo}, s.RepoNames()...) {
		if in == hq.RecipeRepo {
			continue
		}
		if at, _ := s.In(in); at.Head == nil && pushed {
			continue // Its work is in the others.
		}
		change := mateEditChange(state, s, in)
		change.Branch = cmp.Or(branch, change.Branch, "its branch")
		step := workflow.ChangeStep(*change)
		if step.Told() {
			return step
		}
		if first == nil {
			first = &step
		}
	}
	if first == nil {
		return workflow.EditStep{Action: workflow.EditUnknown}
	}
	return *first
}

// placedOpenStep is step at the place the Mate works on its branch. routeOf is
// where a repository's git runs, with its dev service's checkout when the
// caller reads one; copies are the copies the caller did read.
func placedOpenStep(stateDir, appID string, step workflow.EditStep, copies []workflow.WhereCopy, routeOf func(repo string) repoRoute) workflow.EditStep {
	if step.Repo == "" {
		return step
	}
	route := routeOf(step.Repo)
	return placedStep(step, route, aliasesOf(leasesOnBranch(stateDir, appID, []string{step.Repo}, step.Branch)), func() bool {
		if route.copy != nil {
			return route.copy.plan().Branch == step.Branch
		}
		return slices.ContainsFunc(copies, func(c workflow.WhereCopy) bool {
			return !c.Lease && c.Name == route.host && c.Branch == step.Branch
		})
	})
}

// placedStep is step where the Mate works on its branch: its first lease, a
// new dev copy of a dev pool, or the dev service, whose checkout is on the
// branch when checkedOut says so.
func placedStep(step workflow.EditStep, route repoRoute, leases []string, checkedOut func() bool) workflow.EditStep {
	switch {
	case len(leases) > 0:
		step.Copy, step.Lease = leases[0], true
	case route.pool != "":
		// An accepted change's dev copies ended once its Accept passed (DP-34).
		step.In, step.GitAt = "in a new dev copy of it ("+route.take(step.Branch)+")", "<alias>"
	case route.host == "":
		step.In, step.GitAt = route.where(), "<host>"
	default:
		step.Copy = route.host
		if !checkedOut() {
			step.In = route.checkedOut(step.Branch)
		}
	}
	return step
}
