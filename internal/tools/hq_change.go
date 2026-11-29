package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/workflow"
)

// A Mate's change lands its work on its repository's `main` (SPEC §3.2a).
// `main` moves only by HQ's merge, so the change is not a courtesy — it is
// the ONLY way the Mate's code reaches it. The agent pushes a branch of its
// own with plain git and opens that branch's change (open-change): one change
// per branch, an open change being (application, repository, branch). An HQ
// that keeps an open change per branch says so in the Mate's state
// (openPerBranch); an older one keeps one open change per repository and
// answers it to any opener. zcp keeps each change it knows of in the change
// ledger (workflow.HQChange), never on a pair: pairs share repositories, and
// leases have no pair. What became of a change is read from the Mate's own
// state in HQ.

// hqBase is the branch a change lands on.
const hqBase = "main"

const changeVerbBuild = "build"

// changeTitleRunes bounds a title: HQ keeps at most 120 characters.
const changeTitleRunes = 120

type workBuildResult struct {
	BuildID string                `json:"buildId"`
	State   hq.PreviewBuildState  `json:"state"`
	Head    string                `json:"head"`
	Main    string                `json:"main"`
	Parts   []hq.PreviewBuildPart `json:"parts"`
	Reason  string                `json:"reason,omitempty"`
}

func handleBuildChange(ctx context.Context, d devGitDeps, input WorkflowInput) (*mcp.CallToolResult, any, error) {
	result, err := buildChange(ctx, d, input)
	if err != nil {
		return convertError(workBuildRefusal(err), WithRecoveryStatus()), nil, nil
	}
	return jsonResult(result), nil, nil
}

func buildChange(ctx context.Context, d devGitDeps, input WorkflowInput) (workBuildResult, error) {
	hqc, linked := openHQ(d.httpClient, d.rt)
	if !d.rt.MateEnabled || !linked {
		return workBuildResult{}, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			"A Preview build requires a Mate linked to HQ.", "Build from the Mate that owns the draft.")
	}
	target, err := resolveChangeTarget(d.stateDir, hqc.Address(), changeAsk{Service: input.Service, Branch: input.Branch, Verb: changeVerbBuild})
	if err != nil {
		return workBuildResult{}, fmt.Errorf("select the draft to build: %w", err)
	}
	if !hasPreviewBuilds(target.Repo) {
		return workBuildResult{}, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			"The setup repository has no Preview build.", "Choose a draft in an application repository.")
	}
	workcopy, err := readDescriptionCopy(ctx, d.ssh, d.stateDir, hqc.Address(), target, input.Service)
	if err != nil {
		return workBuildResult{}, fmt.Errorf("select the draft's checkout: %w", err)
	}
	if workcopy.dirty {
		return workBuildResult{}, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			"The draft's checkout has unsaved work.", "Commit and push the work, then call build again.")
	}
	target.Branch = workcopy.branch
	state, err := hqc.ReadMateState()
	if err != nil {
		return workBuildResult{}, fmt.Errorf("read the draft's state before building: %w", err)
	}
	pick, err := target.pick(&state, changesIn(hqChanges(d.stateDir), target.AppID, target.Repo), changeVerbBuild)
	if err != nil {
		return workBuildResult{}, fmt.Errorf("select the open draft: %w", err)
	}
	repo, change, err := workBuildState(target, pick.Number, &state)
	if err != nil {
		return workBuildResult{}, fmt.Errorf("read the draft's Preview build facts: %w", err)
	}
	if change == nil {
		return workBuildResult{}, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			"The Mate's state does not hold an open change on this branch.", "Push the branch and open its change, then call build once the change appears in Mate.")
	}
	if change.Head == nil || *change.Head != workcopy.head {
		return workBuildResult{}, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			"The checkout does not match the draft head in HQ.", "Push your commits and wait for the draft to show that head, then call build again.")
	}
	main := *repo.MainHead
	if build := change.PreviewBuild; workBuildPassed(build, workcopy.head, main) {
		parts := build.Parts
		if parts == nil {
			parts = []hq.PreviewBuildPart{}
		}
		return workBuildResult{BuildID: build.ID, State: build.State, Head: build.Head, Main: build.Main, Parts: parts}, nil
	}
	metas, err := workflow.ListServiceMetas(d.stateDir)
	if err != nil {
		return workBuildResult{}, fmt.Errorf("read the stage records: %w", err)
	}
	trigger := hq.PreviewTriggerAsked
	if !input.Asked {
		trigger, err = readWorkBuildTrigger(ctx, d.ssh, workcopy, target, repo, change, metas)
		if err != nil {
			return workBuildResult{}, fmt.Errorf("check whether the draft needs a Preview build: %w", err)
		}
	}
	if trigger == "" {
		return workBuildResult{}, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			"This draft does not require a Preview build before Accept.", "Describe the draft, or pass asked=true if the person asked for a Preview build.")
	}
	work := previewWork{app: target.AppID, build: hq.PreviewBuild{
		Repo: target.Repo, Number: change.Number, Head: workcopy.head, Main: main,
		Origin: hq.PreviewBuildWork, Trigger: trigger, State: hq.PreviewBuildQueued,
	}}
	bindings, err := preparePreviewBuild(ctx, d, hqc, work, metas)
	if err != nil {
		return workBuildResult{}, fmt.Errorf("prepare the draft's Preview: %w", err)
	}
	finished, err := executePreviewBuild(ctx, d, hqc, &work, bindings)
	if err != nil {
		if work.build.ID != "" {
			return workBuildResult{}, fmt.Errorf("run Preview build %s: %w", work.build.ID, err)
		}
		return workBuildResult{}, fmt.Errorf("run the draft's Preview build: %w", err)
	}
	return workBuildResult{BuildID: work.build.ID, State: finished.Outcome, Head: finished.Head, Main: main, Parts: finished.Parts, Reason: finished.Reason}, nil
}

func workBuildRefusal(err error) error {
	var refused *hq.RefusedError
	if !errors.As(err, &refused) || platform.ClassOf(err) != platform.ClassRefused {
		return fmt.Errorf("build draft: %w", err)
	}
	code := cmp.Or(refused.Reason, refused.Code)
	var suggestion string
	switch code {
	case "revision_moved":
		suggestion = "Sync the draft's checkout to its pushed head and call build again."
	case "build_open", "build_taken":
		suggestion = "Let the open Preview build or Acceptance finish in Mate before asking again."
	case "build_ended":
		suggestion = "Check the draft's Preview build in Mate before asking again."
	case "main_moved":
		suggestion = "Stop the queued build, fetch main and call build again."
	case "recipe_change":
		suggestion = "Choose a draft in an application repository."
	default:
		suggestion = "Choose an open draft of this Mate and check its link to HQ."
	}
	failure := platform.NewPlatformError(platform.ErrPrerequisiteMissing, err.Error(), suggestion)
	failure.APICode = code
	return failure
}

// hqChanges is every change the ledger keeps, the pairs' records an older zcp
// wrote moved into it first (workflow.HQChanges). A ledger that cannot be
// read reads as none: every reader says only what it knows.
func hqChanges(stateDir string) []workflow.HQChange {
	changes, _ := workflow.HQChanges(stateDir)
	return changes
}

// changesIn is changes of appID's repo, by number.
func changesIn(changes []workflow.HQChange, appID, repo string) []workflow.HQChange {
	var out []workflow.HQChange
	for _, c := range changes {
		if c.AppID == appID && c.Repo == repo {
			out = append(out, c)
		}
	}
	return out
}

// recordHQChange keeps change number of appID's repo, on branch, in the ledger.
func recordHQChange(stateDir, appID, repo string, number int, branch, title, source string, rev int64) error {
	if err := workflow.RecordHQChange(stateDir, workflow.HQChange{
		AppID: appID, Repo: repo, Number: number, Branch: branch, Title: title, Source: source, StateRev: rev,
	}); err != nil {
		return fmt.Errorf("record change #%d: %w", number, err)
	}
	return nil
}

func rememberChangeRevision(stateDir string, ref changeRef, rev int64) error {
	if err := workflow.UpsertHQChange(stateDir, ref.AppID, ref.Repo, ref.Number, func(c *workflow.HQChange, _ bool) error {
		c.StateRev = max(c.StateRev, rev)
		return nil
	}); err != nil {
		return fmt.Errorf("record the revision of change #%d: %w", ref.Number, err)
	}
	return nil
}

// hqReleasedBranch is the branch an older zcp kept a wired pair's work on in
// its checkout: the Mate's own, never a change's — HQ bound that zcp's
// changes, opened naming no branch, to `mate/<project id>/<number>` (workflow.ReleasedBranchOf
// moves such a record into the ledger on the change's branch).
func hqReleasedBranch(hqc hq.Client) string { return "mate/" + hqc.ProjectID() }

// takeChangeBranch says how the agent takes branch, the Mate's open change's,
// where route runs the repository's git. A checkout an older zcp kept the
// change's work on holds it as the Mate's own branch (hqReleasedBranch),
// which git cannot keep beside the change's branch beneath it: that one is
// renamed instead — and only where the checkout may move (mayMove), as the
// rename checks the branch out; that branch's work is the Mate's own
// (carrying). A lease checks its branch out afresh, so a dev pool has nothing
// to rename.
func takeChangeBranch(route repoRoute, hqc hq.Client, branch string) string {
	released := hqReleasedBranch(hqc)
	renames := strings.HasPrefix(branch, released+"/") && route.pool == ""
	if renames {
		route = route.carrying(workflow.OwnBranch{Name: released})
	}
	take := fmt.Sprintf("%s take it (%s)", route.where(), route.take(branch))
	if _, free := route.mayMove(branch); !free || !renames {
		return take
	}
	return take + fmt.Sprintf(" — or, where the checkout still has the branch %q an older zcp kept this work on, which git cannot keep beside it, rename that one instead (%s)",
		released, route.git("branch -m "+released+" "+branch, "checkout "+branch))
}

// hqOpenChangeWork says, on an HQ that keeps one open change per repository,
// that while change c is open this Mate's work in its repository goes on its
// branch, and how to take it: work cut from main is no fast-forward of that
// branch, and that HQ opens no second change for it. "" for a change whose
// branch HQ did not name.
func hqOpenChangeWork(route repoRoute, hqc hq.Client, c workflow.HQChange) string {
	if c.Branch == "" {
		return ""
	}
	return fmt.Sprintf("change #%d in %q is open on the branch %q, so this Mate's work there goes on that branch rather than on a branch cut from %q: %s, carry the work on and push it (%s), never force-pushing; cut the next work's branch from %q once #%d is merged or closed",
		c.Number, c.Repo, c.Branch, hqBase, takeChangeBranch(route, hqc, c.Branch), route.git("push origin "+c.Branch), hqBase, c.Number)
}

// handedChangesIn is the open changes state says a person handed the Mate in
// appID's repo, by number; none for a state of another application.
func handedChangesIn(state hq.MateState, appID, repo string) []hq.MateChange {
	if state.AppID == nil || *state.AppID != appID {
		return nil
	}
	var handed []hq.MateChange
	for _, c := range state.Changes {
		if c.Repo == repo && hq.ChangeIsOpen(c.State) && c.Handed {
			handed = append(handed, c)
		}
	}
	slices.SortFunc(handed, func(a, b hq.MateChange) int { return a.Number - b.Number })
	return handed
}

// handedWork says a handed change is the Mate's and where its work goes:
// onto its branch, taken from HQ when its gone Mate pushed to it, cut from
// main when nothing is there yet — where route runs the repository's git. On
// an HQ that keeps one open change per repository (onePerRepo) no other
// change opens there while it is open.
func handedWork(route repoRoute, change hq.MateChange, repo, branch string, onePerRepo bool) string {
	take := fmt.Sprintf("its work so far is on the branch %q: %s take that branch (%s)",
		branch, route.where(), route.take(branch))
	if change.Head == nil {
		take = fmt.Sprintf("nothing is pushed to its branch %q yet: %s cut it from %q (%s)",
			branch, route.where(), hqBase, route.cut(branch))
	}
	words := fmt.Sprintf("change #%d in %q was handed to this Mate from a Mate that is gone and is its change now — %s, carry the change on there and push to it (%s), never force-pushing",
		change.Number, repo, take, route.git("push origin "+branch))
	if onePerRepo {
		words += fmt.Sprintf(", and open no other change in %q while it is open", repo)
	}
	return words
}

// hqTakeHanded keeps every change a person handed this Mate in appID's repo,
// from a Mate that is gone, in the ledger on the branch it was on, and says
// each once: the Mate's own state in HQ is the only word of a hand-over. A
// change the ledger keeps already is said no more. route is where the
// repository's git runs.
func hqTakeHanded(stateDir string, state hq.MateState, appID, repo string, kept []workflow.HQChange, route repoRoute) []string {
	var lines []string
	for _, handed := range handedChangesIn(state, appID, repo) {
		if slices.ContainsFunc(kept, func(c workflow.HQChange) bool { return c.Number == handed.Number }) {
			continue
		}
		branch := handed.Branch
		_ = recordHQChange(stateDir, appID, repo, handed.Number, branch, titleOf(handed), workflow.HQChangeFromHanded, 0)
		lines = append(lines, handedWork(route, handed, repo, branch, !state.OpenPerBranch))
	}
	return lines
}

// titleOf is a change's title as the Mate's state names it, "" for none.
func titleOf(c hq.MateChange) string {
	if c.Title == nil {
		return ""
	}
	return *c.Title
}

// changeOutcome is what the Mate's state says became of a change zcp keeps.
type changeOutcome int

const (
	// changeStillOpen: the state names it open.
	changeStillOpen changeOutcome = iota
	// changeMerged: the state names it merged.
	changeMerged
	// changeLandedWith: the state names it closed by HQ because another
	// change's landing carried all of it to main (hq.MateChange.CarriedBy):
	// its work is on main as a merged one's is, with no squash of its own.
	changeLandedWith
	// changeClosed: the state names it closed without merging, its work not
	// on main — or, from an HQ that keeps one open change per repository,
	// lists it no more while it would still list it.
	changeClosed
	// changeUnlisted: an HQ that lists every open change lists it no more —
	// it settled, and more changes settled since than its state lists, so
	// whether it merged is its review's to say.
	changeUnlisted
	// changeUnknown: an older HQ lists it no more, and lists as many of the
	// Mate's changes in the repository as it lists at all, each newer: an
	// open change older than those falls out of that HQ's window (I7), so
	// it is kept, unknown, never read as closed.
	changeUnknown
)

// outcomeOf is what state says became of c, with the change as state names
// it (nil when it names none).
func outcomeOf(state hq.MateState, c workflow.HQChange) (changeOutcome, *hq.MateChange) {
	if state.Rev < c.StateRev {
		return changeUnknown, nil
	}
	listed, oldest := 0, 0
	for i := range state.Changes {
		s := &state.Changes[i]
		if s.Repo != c.Repo {
			continue
		}
		if s.Number == c.Number {
			switch s.State {
			case hq.ChangeOpen:
				return changeStillOpen, s
			case hq.ChangeMerged:
				return changeMerged, s
			}
			if s.CarriedBy() > 0 {
				return changeLandedWith, s
			}
			return changeClosed, s
		}
		listed++
		if oldest == 0 || s.Number < oldest {
			oldest = s.Number
		}
	}
	switch {
	case state.OpenPerBranch:
		return changeUnlisted, nil
	case listed >= hq.MateChangesPerRepo && c.Number < oldest:
		return changeUnknown, nil
	}
	return changeClosed, nil
}

// learnChangeLanding reads what became of c, a change the ledger keeps, from
// the Mate's own state in HQ, freshly read, and says so once. Nothing pushes
// this fact: a person merges in the app's review, and a design that waited to
// be told would be right for one caller and silently wrong for the rest.
// Passes, describes and the launch refusal ask, so a merge landed since the
// last read is known before the caller acts on the change.
//
// A merged change's note names the leases zcp still holds on its branch —
// which a Mate's HQ pass can release at their accepted head
// (releaseCompletedLeases, DP-34), so the note names no release for the
// agent to run (address is this Mate's HQ, which names the leases'
// repository), then what
// a merge does where the application has a production or a Stage
// (applicationMergedWords). A change
// that landed with another is said as that, never as closed without merging
// — a Mate told nothing of it is on main does the work again — and takes the
// merged change's note, none of which reads a squash of the change's own.
// The change is forgotten as soon as it is no longer open. "" while it is
// open, which is the ordinary state and worth no words — or unknown. route is
// where c's repository's git runs (repoDevHost); a checkout still on c's
// branch at the head HQ landed holds only the Mate's own work, which main
// already has, so the note may move it to main.
func learnChangeLanding(stateDir, address string, c workflow.HQChange, state hq.MateState, route repoRoute) string {
	outcome, s := outcomeOf(state, c)
	if outcome == changeStillOpen || outcome == changeUnknown {
		return ""
	}
	forgot, err := workflow.ForgetHQChangeAtState(stateDir, c.AppID, c.Repo, c.Number, state.Rev)
	if err != nil || !forgot {
		return ""
	}
	if s != nil && s.Head != nil {
		// The change's branch at the head HQ landed holds only work on main.
		route = route.carrying(workflow.OwnBranch{Name: c.Branch, Head: *s.Head})
	}
	switch outcome {
	case changeMerged:
		return fmt.Sprintf("change #%d is merged — this Mate's work is on %q now; %s", c.Number, hqBase, mainTakesTheMerge(route)) +
			mergedLeases(stateDir, address, c) + applicationMergedWords(state)
	case changeLandedWith:
		with := s.CarriedBy()
		return fmt.Sprintf("change #%d was merged as part of #%d — #%d was built on it and merged first, so its merge carried every commit of this one and HQ closed it with nothing lost and nothing to do again: all of its work is on %q now; %s",
			c.Number, with, with, hqBase, mainTakesTheMerge(route)) +
			mergedLeases(stateDir, address, c) + applicationMergedWords(state)
	case changeUnlisted:
		return fmt.Sprintf("change #%d is no longer open — HQ lists it among this Mate's changes no more, so whether it merged is its review's to say (%s)", c.Number, changeBranchWords(c))
	case changeStillOpen, changeClosed, changeUnknown:
	}
	return fmt.Sprintf("change #%d was closed without merging — nothing of it is on %q", c.Number, hqBase)
}

// mainTakesTheMerge says how the repository's main takes a merged change —
// or one another change's merge carried — where route runs its git, and that
// the next work's branch is cut from it:
// main fast-forwarded in a dev service whose checkout may move (moved); in a
// dev pool a lease acquired on a new branch cuts it from main as HQ has it.
func mainTakesTheMerge(route repoRoute) string {
	if route.pool != "" {
		return fmt.Sprintf("cut the next work's branch from it in a lease of the dev pool %s (%s cuts a new branch from %q)",
			route.pool, leaseAcquire(route.pool, "<branch>"), hqBase)
	}
	return fmt.Sprintf("bring it up to date %s (%s), and cut the next work's branch from it",
		route.where(), route.moved(hqBase, "checkout "+hqBase, "fetch origin", "merge --ff-only origin/"+hqBase))
}

// mergedLeases names the leases zcp still holds on the branch of a change
// whose work is on main — merged, or landed with another — "" for none: a
// Mate's HQ pass releases them by itself once nothing unsaved is left in them
// (DP-34), so what keeps one is work to commit and push.
func mergedLeases(stateDir, address string, c workflow.HQChange) string {
	held := leasesOnBranch(stateDir, address, c.AppID, c.Repo, c.Branch)
	if len(held) == 0 {
		return ""
	}
	return fmt.Sprintf("; the leases %s still hold its branch %q: zcp releases a merged or closed change's leases on its own once nothing unsaved is left in them — commit and push what is there, never force — and cut the next work's branch from %q",
		strings.Join(held, ", "), c.Branch, hqBase)
}

// leasesOnBranch is the aliases of the leases zcp holds on branch of appID's
// repo on this Mate's HQ (address), by alias; none for no branch.
func leasesOnBranch(stateDir, address, appID, repo, branch string) []string {
	if branch == "" {
		return nil
	}
	leases, _ := ops.LeaseBranches(stateDir)
	var held []string
	for _, l := range leases {
		if app, name, ok := hq.RepoOfURL(address, l.Repo); ok && app == appID && name == repo && l.Branch == branch {
			held = append(held, l.Alias)
		}
	}
	return held
}

// standingLabel is the standing worth words a change's told standing names:
// conflict, behind main, a draft — "" for none.
func standingLabel(t workflow.HQChangeTold) string {
	switch {
	case t.Mergeability == hq.MergeConflict:
		return "conflict"
	case t.Behind:
		return "behind"
	case t.Ready != nil && !*t.Ready:
		return "draft"
	}
	return ""
}

// standingOf is an open change's standing as the Mate's state names it now
// (s), in the ledger's terms (workflow.HQChangeTold).
func standingOf(s hq.MateChange) workflow.HQChangeTold {
	now := workflow.HQChangeTold{State: s.State, Mergeability: s.Mergeability, UpdatedAt: s.UpdatedAt}
	if s.Revision != nil && s.Head != nil {
		ready := s.Revision.State == hq.RevisionReady
		now.Ready = &ready
	}
	if s.Behind != nil {
		now.Behind = *s.Behind
	}
	if s.CorePushAtHead() {
		now.CoreHead, now.CoreLanded = s.CorePush.Head, s.CorePush.Landed
	}
	return now
}

// corePushWords says HQ brought `main` into change number on branch after
// change landed merged, by a merge commit of its own on the branch
// (hq.CorePush): the agent's branch is where it was, so its next push is
// refused as non-fast-forward until it fetches and fast-forwards — through
// `zcp git <alias>` in each lease on the branch (leases), since a lease's git runs there; with
// none, where the branch is checked out where route runs the repository's
// git: in its dev service through `zcp git <host>`, the checkout or the
// branch's /tmp/wt- worktree there. zcp reads none of those checkouts — each
// is another container — so it cannot tell one already fast-forwarded, and a
// fast-forward there is a no-op. ready: the change is described at HQ's
// merge commit, which costs no new description.
func corePushWords(number, landed int, branch string, route repoRoute, leases []string, ready bool) string {
	ff := []string{"fetch origin", "merge --ff-only origin/" + branch}
	where := route.checkedOut(branch) + ": " + route.git(ff...)
	if len(leases) > 0 {
		calls := make([]string, 0, len(leases))
		for _, alias := range leases {
			calls = append(calls, route.inLease(alias).git(ff...))
		}
		which := "in its lease"
		if len(leases) > 1 {
			which = "in each of its leases"
		}
		where = which + ": " + strings.Join(calls, ", ")
	}
	words := fmt.Sprintf("HQ brought main into #%d after #%d merged: fetch and fast-forward `%s` before your next push, which is refused as non-fast-forward from where it was — %s",
		number, landed, branch, where)
	if ready {
		words += "; it stays ready, with nothing to describe again"
	}
	return words
}

// hqChangeStanding is what the agent is told of c's standing as the Mate's
// state names it now (s) — HQ's own merge commit at its head, to fetch and
// fast-forward before the next push; a draft with a push to describe, behind
// main, no longer merging cleanly — each said only when it differs from what
// the agent was last told (c.Told), the fast-forward first, since every other
// step ends in a push; "" for nothing worth words, and for an HQ that judges
// nothing. leases are the leases on c's branch; limited says the application
// limits who merges (standingWords). It answers the standing to keep as told. Never a rebase, never a force: a branch takes main by a
// merge, checked on its own preview before it is pushed.
func hqChangeStanding(c workflow.HQChange, s hq.MateChange, route repoRoute, leases []string, limited bool) (string, workflow.HQChangeTold) {
	now := standingOf(s)
	told := workflow.HQChangeTold{}
	if c.Told != nil {
		told = *c.Told
	}
	branch := cmp.Or(c.Branch, cmp.Or(s.Branch, "its branch"))
	standing := standingWords(c.Number, branch, now, told, route, leases, limited)
	if now.CoreHead == "" || now.CoreHead == told.CoreHead {
		return standing, now
	}
	core := corePushWords(c.Number, now.CoreLanded, branch, route, leases, standing == "" && now.Ready != nil && *now.Ready)
	if standing == "" {
		return core, now
	}
	return core + "; once it is fast-forwarded: " + standing, now
}

// standingWords is what the agent is told of change number on branch whose
// standing is now — a draft with a push to describe, behind main, no longer
// merging cleanly — when it differs from what it was told; "" otherwise.
// leases are the leases on the branch, whose git runs there through `zcp git <alias>`; with
// none, its git runs where route says. limited, in an application that limits
// who merges, names who merges the change as that, never as the person.
func standingWords(number int, branch string, now, told workflow.HQChangeTold, route repoRoute, leases []string, limited bool) string {
	label := standingLabel(now)
	if label == "" || label == standingLabel(told) {
		return ""
	}
	describe := fmt.Sprintf("describe it again (zerops_workflow action=\"describe-change\" branch=%q description=\"…\")", branch)
	where, sync := route.checkedOut(branch), ""
	if len(leases) > 0 {
		route = route.inLease(leases[0])
		where = fmt.Sprintf("in a lease of it (%s)", strings.Join(leases, ", "))
		sync = fmt.Sprintf(", `zerops_lease action=sync lease=%s`", leases[0])
	}
	merge, push := route.git("fetch origin", "merge origin/"+hqBase), route.git("push origin "+branch)
	switch label {
	case "conflict":
		return fmt.Sprintf("change #%d on %q no longer merges cleanly with main: %s, merge origin/main in (%s), resolve the conflicts, check it works, commit and push it (%s)%s — never rebase, never force-push — and %s",
			number, branch, where, merge, push, sync, describe)
	case "behind":
		clean := "and still merges cleanly"
		if now.Mergeability != hq.MergeClean {
			clean = "(whether it still merges cleanly is not judged yet)"
		}
		return fmt.Sprintf("change #%d on %q is behind main %s — to check it with main: %s, %s, check it works there, push it (%s)%s, and %s; or leave it, and %s merges it on top of what it was not checked with",
			number, branch, clean, where, merge, push, sync, describe, whoMerges(limited))
	}
	return fmt.Sprintf("draft #%d on %q is ready to describe once its latest push is verified (zerops_workflow action=\"describe-change\" branch=%q description=\"…\")",
		number, branch, branch)
}

// changeBranchWords names c's branch, or that HQ named none.
func changeBranchWords(c workflow.HQChange) string {
	if c.Branch == "" {
		return "a branch HQ did not name"
	}
	return fmt.Sprintf("its branch %q", c.Branch)
}

// hqChangesPass is the changes' turn of a repository pass, after its pairs':
// per repository of the application HQ holds the Mate in, what became of each
// change the ledger keeps there (learnChangeLanding), the standing of each
// one still open when it differs from what was told (hqChangeStanding), then
// each change handed to the Mate (hqTakeHanded) — and, at develop's start
// (atStart), the open changes and where new work goes: on an HQ that keeps an
// open change per branch every one its state names there listed, recorded in
// the ledger or not (openChangesOf), new work onto one of them only as
// AGENTS.md's "What one change holds" says, otherwise on a branch of its own;
// on one that keeps one per repository the open one, where the work goes
// (hqOpenChangeWork). A change another step holds (a describe) is left to the
// next pass. Changes of another application than the one HQ holds the Mate
// in stay there, said once. Develop's start ends with how work is cut where
// other Mates work or a production is attached (applicationStartWords). read
// reads a plain pair's checkout, once per repository of the pass, for words
// that would switch its branch (repoRoute.readingCopy).
func hqChangesPass(ctx context.Context, stateDir string, hqc hq.Client, state hq.MateState, atStart bool, read copyReader) []string {
	if state.AppID == nil {
		return nil
	}
	app := *state.AppID
	changes := hqChanges(stateDir)
	var lines []string
	for _, c := range changes {
		if c.AppID != app {
			if forgot, _ := workflow.ForgetHQChangeAtState(stateDir, c.AppID, c.Repo, c.Number, state.Rev); forgot {
				lines = append(lines, fmt.Sprintf("change #%d in %q stays in the application it was opened in: HQ holds this Mate in another now", c.Number, c.Repo))
			}
		}
	}
	for _, repo := range hqChangeRepos(stateDir, hqc.Address(), app, changes) {
		route := repoDevHost(stateDir, app, repo).readingCopy(read, repo)
		var said []string
		for _, c := range changesIn(changes, app, repo) {
			if line := passChange(ctx, stateDir, hqc.Address(), c, state, route); line != "" {
				said = append(said, line)
			}
		}
		kept := changesIn(hqChanges(stateDir), app, repo)
		handed := hqTakeHanded(stateDir, state, app, repo, kept, route)
		said = append(said, handed...)
		switch {
		case !atStart || len(handed) > 0:
		case state.OpenPerBranch:
			if open := openChangesWords(openChangesOf(state, app, repo, kept), route, time.Now(), &state); open != "" {
				said = append(said, open)
			}
		case len(kept) == 1:
			if work := hqOpenChangeWork(route, hqc, kept[0]); work != "" {
				said = append(said, work)
			}
		}
		for _, line := range said {
			lines = append(lines, fmt.Sprintf("repository %q: %s", repo, line))
		}
	}
	if atStart {
		if words := applicationStartWords(state); words != "" {
			lines = append(lines, words)
		}
	}
	return lines
}

// passChange is one change's turn of a pass, holding it with no wait: what
// became of it, or — still open — its standing when it differs from what was
// told, kept as told. "" when there is nothing to say, or another step holds
// it. route is where c's repository's git runs.
func passChange(ctx context.Context, stateDir, address string, c workflow.HQChange, state hq.MateState, route repoRoute) string {
	release, err := workflow.HoldHQChange(ctx, stateDir, c.AppID, c.Repo, c.Number, 0)
	if err != nil {
		return ""
	}
	defer release()
	current, found, err := workflow.ReadHQChange(stateDir, c.AppID, c.Repo, c.Number)
	if err != nil || !found {
		return ""
	}
	c = current
	if line := learnChangeLanding(stateDir, address, c, state, route); line != "" {
		return line
	}
	outcome, s := outcomeOf(state, c)
	if outcome != changeStillOpen {
		return ""
	}
	words, now := hqChangeStanding(c, *s, route, leasesOnBranch(stateDir, address, c.AppID, c.Repo, c.Branch), state.MergeLimited)
	if c.Told == nil || *c.Told != now {
		_ = workflow.UpsertHQChange(stateDir, c.AppID, c.Repo, c.Number, func(kept *workflow.HQChange, existed bool) error {
			if !existed || kept.StateRev > state.Rev {
				return workflow.ErrSkipWrite
			}
			kept.Told = &now
			return nil
		})
	}
	return words
}

// openChangesOf is every open change state names in appID's repo, by number,
// with its standing now — one this zcp never recorded too (opened by another
// zcp, or naming no branch), since each counts toward the open changes HQ
// keeps a Mate there — a handed one marked handed, which new work never goes
// onto. state is of appID's application.
func openChangesOf(state hq.MateState, appID, repo string, kept []workflow.HQChange) []workflow.HQChange {
	var open []workflow.HQChange
	for _, s := range state.Changes {
		if s.Repo != repo || !hq.ChangeIsOpen(s.State) {
			continue
		}
		if slices.ContainsFunc(kept, func(c workflow.HQChange) bool { return c.Number == s.Number && c.StateRev > state.Rev }) {
			continue
		}
		c := workflow.HQChange{AppID: appID, Repo: repo, Number: s.Number, Branch: s.Branch}
		if s.Handed {
			c.Source = workflow.HQChangeFromHanded
		}
		open = append(open, c)
	}
	for _, c := range kept {
		if c.StateRev > state.Rev && (c.Told == nil || c.Told.State != hq.ChangeClosed) {
			open = append(open, c)
		}
	}
	slices.SortFunc(open, func(a, b workflow.HQChange) int { return a.Number - b.Number })
	return open
}

// openChangesWords lists a repository's open changes, by number and branch,
// labelled with HQ’s standing — handed, standing, last update —
// and says where
// work goes: work on a change stays on its own branch; new work goes onto an
// open change only as AGENTS.md's "What one change holds" says, otherwise on
// a branch of its own cut from an up-to-date main, opening its own change —
// each taken where route runs the repository's git. "" for none.
func openChangesWords(kept []workflow.HQChange, route repoRoute, now time.Time, state *hq.MateState) string {
	if len(kept) == 0 {
		return ""
	}
	named := make([]string, 0, len(kept))
	for _, c := range kept {
		name := fmt.Sprintf("#%d on %q", c.Number, c.Branch)
		line, told := changeLineNow(c, state)
		if labels := openChangeLabels(c.Source == workflow.HQChangeFromHanded, line.Labels, told, now); len(labels) > 0 {
			name += " (" + strings.Join(labels, " · ") + ")"
		}
		named = append(named, name)
	}
	return fmt.Sprintf("open changes %s — work on a change stays on its own branch (%s); new work joins an open change of yours only as AGENTS.md's \"What one change holds\" says — pushed to its branch — and otherwise goes on a branch of its own, cut from an up-to-date %q (%s), opening its own change",
		strings.Join(named, ", "), route.take("<branch>"), hqBase, route.fromMain("<branch>"))
}

// hqChangeRepos is every repository of app a pass turns to for its changes:
// each one the ledger keeps a change in, and each a wired pair has or a lease
// zcp holds of on this Mate's HQ (address) — a change may be handed there —
// by name.
func hqChangeRepos(stateDir, address, app string, changes []workflow.HQChange) []string {
	var repos []string
	add := func(repo string) {
		if !slices.Contains(repos, repo) {
			repos = append(repos, repo)
		}
	}
	for _, c := range changes {
		if c.AppID == app {
			add(c.Repo)
		}
	}
	metas, _ := workflow.ListServiceMetas(stateDir)
	for _, m := range metas {
		if hqPairWired(m) && m.HQ.AppID == app {
			add(m.HQ.Repo)
		}
	}
	for _, l := range hqLeaseBranches(stateDir, address) {
		if l.appID == app {
			add(l.repo)
		}
	}
	slices.Sort(repos)
	return repos
}

// trackedSelf is lazySelf with whether a pass read the state at all: the
// changes' turn runs only once a pair's turn asked HQ, so the pairs' backoff
// paces it too.
func trackedSelf(hqc hq.Client) (self func() (hq.MateState, error), read func() bool) {
	lazy := lazySelf(hqc)
	asked := false
	return func() (hq.MateState, error) {
		asked = true
		return lazy()
	}, func() bool { return asked }
}
