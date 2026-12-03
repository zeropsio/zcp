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
// per branch in a repository. The change ledger (workflow.HQChange) keeps the
// change by application, repository and number. The Mate's state in HQ says
// what became of it.

// hqBase is the branch a change lands on.
const hqBase = "main"

const changeVerbBuild = "build"

// changeTitleRunes bounds a title: HQ keeps at most 120 characters.
const changeTitleRunes = 120

type workBuildResult struct {
	BuildID     string                `json:"buildId"`
	State       hq.PreviewBuildState  `json:"state"`
	Head        string                `json:"head"`
	Main        string                `json:"main"`
	Parts       []hq.PreviewBuildPart `json:"parts"`
	Reason      string                `json:"reason,omitempty"`
	NextActions string                `json:"nextActions,omitempty"`
}

const stoppedWorkBuildNext = "Wait for the person to request another Preview build before starting one."

func workBuildAnswer(build *hq.PreviewBuild) workBuildResult {
	parts := build.Parts
	if parts == nil {
		parts = []hq.PreviewBuildPart{}
	}
	result := workBuildResult{BuildID: build.ID, State: build.State, Head: build.Head, Main: build.Main, Parts: parts, Reason: build.Reason}
	if build.State == hq.PreviewBuildStopped {
		result.NextActions = stoppedWorkBuildNext
	}
	return result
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
	target, err := resolveChangeTarget(d.stateDir, changeAsk{Service: input.Service, Branch: input.Branch, Verb: changeVerbBuild})
	if err != nil {
		return workBuildResult{}, fmt.Errorf("select the draft to build: %w", err)
	}
	if !hasPreviewBuilds(target.Repo) {
		return workBuildResult{}, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			"The setup repository has no Preview build.", "Choose a draft in an application repository.")
	}
	workcopy, err := readDescriptionCopy(ctx, ops.LeaseDeps{SSH: d.ssh, StateDir: d.stateDir}, target, input.Service, false)
	if err != nil {
		return workBuildResult{}, fmt.Errorf("select the draft's checkout: %w", err)
	}
	if workcopy.dirty {
		return workBuildResult{}, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			"The draft's checkout has unsaved work.", "Commit the work before building the draft.")
	}
	target.Branch = workcopy.branch
	read := hqc.ReadMate()
	state, err := target.readState(read)
	if err != nil {
		return workBuildResult{}, fmt.Errorf("the draft's state is unknown, nothing was asked: %w", err)
	}
	if _, known := read.Repo(target.Repo); !known {
		return workBuildResult{}, fmt.Errorf("the draft's repository is unknown, nothing was asked: %w", read.FactError("repos"))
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
			"The Mate's state shows no work open on this branch.", "Push the branch and open a draft on it, then call build once the draft appears in Mate.")
	}
	main := *repo.MainHead
	head, build := change.Head, change.PreviewBuild
	if head == nil || *head != workcopy.head {
		current, err := readWorkBuildDraft(ctx, hqc, target, change.Number)
		if err != nil {
			return workBuildResult{}, fmt.Errorf("check the open draft before publishing: %w", err)
		}
		head, build = current.Head, current.PreviewBuild
	}
	published := head != nil && *head == workcopy.head
	if published && (workBuildPassed(build, workcopy.head, main) || !input.Asked && workBuildStopped(build, workcopy.head)) {
		return workBuildAnswer(build), nil
	}
	metas, err := workflow.ListServiceMetas(d.stateDir)
	if err != nil {
		return workBuildResult{}, fmt.Errorf("read the stage records: %w", err)
	}
	trigger := hq.PreviewTriggerAsked
	if !input.Asked {
		trigger, err = readWorkBuildTrigger(ctx, draftGit(d.ssh, d.httpClient, d.rt), hqc, workcopy, target, repo, change, metas)
		if err != nil {
			return workBuildResult{}, fmt.Errorf("check whether the draft needs a Preview build: %w", err)
		}
	}
	if trigger == "" {
		return workBuildResult{}, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			"This draft does not require a Preview build.", "Describe the draft, or pass asked=true if the person asked for a Preview build.")
	}
	work := previewWork{app: target.AppID, build: hq.PreviewBuild{
		Repo: target.Repo, Number: change.Number, Head: workcopy.head, Main: main,
		Origin: hq.PreviewBuildWork, Trigger: trigger, State: hq.PreviewBuildQueued,
	}}
	bindings, err := preparePreviewBindings(ctx, d, hqc, work, metas)
	if err != nil {
		return workBuildResult{}, fmt.Errorf("prepare the draft's Preview: %w", err)
	}
	if !published {
		if err := publishWorkBuildHead(ctx, d, hqc, target, change.Number, workcopy); err != nil {
			return workBuildResult{}, fmt.Errorf("publish the head for the draft's Preview: %w", err)
		}
	}
	finished, err := runPreviewBuild(ctx, d, hqc, &work, bindings)
	if err != nil {
		var refused *hq.RefusedError
		if work.build.ID != "" && errors.As(err, &refused) && refused.Status == http.StatusConflict && refused.Reason == previewBuildEndedReason {
			if build := recordedWorkBuildEnd(hqc, work); build != nil {
				return workBuildAnswer(build), nil
			}
		}
		if work.build.ID != "" {
			return workBuildResult{}, fmt.Errorf("run Preview build %s: %w", work.build.ID, err)
		}
		return workBuildResult{}, fmt.Errorf("run the draft's Preview build: %w", err)
	}
	return workBuildResult{BuildID: work.build.ID, State: finished.Outcome, Head: finished.Head, Main: main, Parts: finished.Parts, Reason: finished.Reason}, nil
}

func workBuildStopped(build *hq.PreviewBuild, head string) bool {
	return build != nil && build.Origin == hq.PreviewBuildWork && build.State == hq.PreviewBuildStopped && build.Head == head
}

func recordedWorkBuildEnd(hqc hq.Client, work previewWork) *hq.PreviewBuild {
	read := hqc.ReadMate()
	app, known := read.App()
	if !known || app == nil || *app != work.app {
		return nil
	}
	changes, _ := read.Changes(work.build.Repo)
	for _, change := range changes {
		build := change.PreviewBuild
		if change.Repo != work.build.Repo || change.Number != work.build.Number || build == nil ||
			build.ID != work.build.ID || build.Origin != hq.PreviewBuildWork || build.Head != work.build.Head {
			continue
		}
		switch build.State {
		case hq.PreviewBuildQueued, hq.PreviewBuildBuilding:
			continue
		case hq.PreviewBuildPassed, hq.PreviewBuildFailed, hq.PreviewBuildStopped, hq.PreviewBuildUnavailable, hq.PreviewBuildVoid:
			return build
		}
	}
	return nil
}

func workBuildRefusal(err error) error {
	var refused *hq.RefusedError
	if !errors.As(err, &refused) || platform.ClassOf(err) != platform.ClassRefused {
		return fmt.Errorf("build draft: %w", err)
	}
	code := cmp.Or(refused.Reason, refused.Code)
	message := err.Error()
	var suggestion string
	switch code {
	case "revision_moved":
		message = "The draft's head moved in HQ during this Preview request."
		suggestion = "Review the draft's current head in Mate."
	case "build_open", "build_taken":
		suggestion = "Let the open Preview build or Acceptance finish in Mate before asking again."
	case previewBuildEndedReason:
		message = "HQ ended this Preview build. The Draft's current standing is in Mate."
		suggestion = stoppedWorkBuildNext
	case "main_moved":
		suggestion = "Stop the queued build, fetch main and call build again."
	case "recipe_change":
		suggestion = "Choose a draft in an application repository."
	default:
		suggestion = "Choose an open draft of this Mate and check its link to HQ."
	}
	failure := causedError(err, platform.ErrPrerequisiteMissing, message, suggestion)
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

// changeName names a numbered entry from HQ's standing and acceptance evidence.
// A nil standing leaves just the number when the entry's standing is unknown.
func changeName(number int, standing *hq.ChangeStanding, accepted bool) string {
	switch {
	case accepted || (standing != nil && standing.Change != nil):
		return fmt.Sprintf("change #%d", number)
	case standing != nil:
		return fmt.Sprintf("draft #%d", number)
	default:
		return fmt.Sprintf("#%d", number)
	}
}

func mateChangeName(c hq.MateChange) string {
	return changeName(c.Number, &c.Standing, c.AcceptedVersion > 0 || c.State == hq.ChangeMerged || c.CarriedBy() > 0)
}

// recordHQChange keeps change number of appID's repo, on branch, in the
// ledger. A change on the branch ends its wait to open (HQWaitingOpen),
// whoever's slot it took.
func recordHQChange(stateDir, appID, repo string, number int, branch, title, source string, rev int64) error {
	if err := workflow.RecordHQChange(stateDir, workflow.HQChange{
		AppID: appID, Repo: repo, Number: number, Branch: branch, Title: title, Source: source, StateRev: rev,
	}); err != nil {
		return fmt.Errorf("record HQ entry #%d: %w", number, err)
	}
	if branch != "" {
		_, _ = workflow.ForgetHQWaitingOpen(stateDir, appID, repo, branch)
	}
	return nil
}

func rememberChangeRevision(stateDir string, ref changeRef, rev int64) error {
	if err := workflow.UpsertHQChange(stateDir, ref.AppID, ref.Repo, ref.Number, func(c *workflow.HQChange, _ bool) error {
		c.StateRev = max(c.StateRev, rev)
		return nil
	}); err != nil {
		return fmt.Errorf("record the revision of HQ entry #%d: %w", ref.Number, err)
	}
	return nil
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
// main when nothing is there yet — where route runs the repository's git.
func handedWork(route repoRoute, change hq.MateChange) string {
	branch := change.Branch
	take := fmt.Sprintf("its work so far is on the branch %q: %s take that branch (%s)",
		branch, route.where(), route.take(branch))
	if change.Head == nil {
		take = fmt.Sprintf("nothing is pushed to its branch %q yet: %s cut it from %q (%s)",
			branch, route.where(), hqBase, route.cut(branch))
	}
	return fmt.Sprintf("%s in %q was handed to this Mate from a Mate that is gone — %s, carry the work on there and push to it (%s), never force-pushing",
		mateChangeName(change), change.Repo, take, route.git("push origin "+branch))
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
		lines = append(lines, handedWork(route, handed))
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
	// changeClosed: the state names it closed without merging.
	changeClosed
	// changeUnlisted: the change settled beyond the state's list. Its review
	// holds the outcome.
	changeUnlisted
	// changeUnknown: the state has not reached the recorded write's revision.
	changeUnknown
)

// outcomeOf is what state says became of c, with the change as state names
// it (nil when it names none).
func outcomeOf(state hq.MateState, c workflow.HQChange) (changeOutcome, *hq.MateChange) {
	if state.Rev < c.StateRev {
		return changeUnknown, nil
	}
	s, known := state.Change(c.Repo, c.Number)
	switch {
	case !known:
		return changeUnknown, nil
	case s == nil:
		return changeUnlisted, nil
	case s.State == hq.ChangeOpen:
		return changeStillOpen, s
	case s.State == hq.ChangeMerged:
		return changeMerged, s
	case s.CarriedBy() > 0:
		return changeLandedWith, s
	default:
		return changeClosed, s
	}
}

// learnChangeLanding reads what became of c, a change the ledger keeps, from
// the Mate's own state in HQ, freshly read, and says so once. Nothing pushes
// this fact: a person merges in the app's review, and a design that waited to
// be told would be right for one caller and silently wrong for the rest.
// Passes, describes and the launch refusal ask, so a merge landed since the
// last read is known before the caller acts on the change.
//
// A settled change's note names the leases zcp still holds on its branch
// (DP-34). For a merge it also says what follows where the application
// has a production or a Stage (applicationMergedWords). A change
// that landed with another is said as that, never as closed without merging
// — a Mate told nothing of it is on main does the work again — and takes the
// merged change's note, none of which reads a squash of the change's own.
// The change is forgotten as soon as it is no longer open. "" while it is
// open, which is the ordinary state and worth no words — or unknown. route is
// where c's repository's git runs (repoDevHost); a checkout still on c's
// branch at the head HQ landed holds only the Mate's own work, which main
// already has, so the note may move it to main.
func learnChangeLanding(stateDir string, c workflow.HQChange, state hq.MateState, route repoRoute) string {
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
			heldChangeLeases(stateDir, c) + applicationMergedWords(state)
	case changeLandedWith:
		with := s.CarriedBy()
		return fmt.Sprintf("change #%d was merged as part of #%d — #%d was built on it and merged first, so its merge carried every commit of this one and HQ closed it with nothing lost and nothing to do again: all of its work is on %q now; %s",
			c.Number, with, with, hqBase, mainTakesTheMerge(route)) +
			heldChangeLeases(stateDir, c) + applicationMergedWords(state)
	case changeUnlisted:
		return fmt.Sprintf("#%d is no longer open — HQ no longer lists it for this Mate, so whether it merged is its review's to say (%s)", c.Number, changeBranchWords(c))
	case changeClosed:
		return fmt.Sprintf("%s was closed without merging — none of its work is on %q", mateChangeName(*s), hqBase) +
			heldChangeLeases(stateDir, c)
	case changeStillOpen, changeUnknown:
	}
	return ""
}

// mainTakesTheMerge says how the repository's main takes a merged change —
// or one another change's merge carried — where route runs its git, and that
// the next work's branch is cut from it:
// main fast-forwarded in a dev service whose checkout may move (moved). A
// dev pool's acquire handles where each new branch starts.
func mainTakesTheMerge(route repoRoute) string {
	if route.pool != "" {
		return fmt.Sprintf("acquire a lease of dev pool %s for the next work (%s uses HQ's starting choices)",
			route.pool, leaseAcquire(route.pool, "<branch>"))
	}
	return fmt.Sprintf("bring it up to date %s (%s), and cut the next work's branch from it",
		route.where(), route.moved(hqBase, "checkout "+hqBase, "fetch origin", "merge --ff-only origin/"+hqBase))
}

// heldChangeLeases names copies a terminal-change release still waits to
// hand back, including one a live turn uses (DP-34).
func heldChangeLeases(stateDir string, c workflow.HQChange) string {
	held := leasesOnBranch(stateDir, c.AppID, c.Repo, c.Branch)
	if len(held) == 0 {
		return ""
	}
	return fmt.Sprintf("; the leases %s still hold its branch %q while a turn uses them; zcp releases them when that turn ends",
		strings.Join(held, ", "), c.Branch)
}

// leasesOnBranch lists held leases on branch whose recorded HQ application
// and repository match appID and repo, in alias order.
func leasesOnBranch(stateDir, appID, repo, branch string) []string {
	if branch == "" {
		return nil
	}
	leases, _ := ops.LeaseBranches(stateDir)
	var held []string
	for _, l := range leases {
		if ref, placed := copyRepo(nil, &l); placed && ref.AppID == appID && ref.Repo == repo && l.Branch == branch {
			held = append(held, l.Alias)
		}
	}
	return held
}

// standingLabel is the standing worth words a change's told standing names:
// HQ's conflict or moved main on the accepted change, a draft — "" for none.
func standingLabel(t workflow.HQChangeTold) string {
	switch {
	case t.Change != "":
		return t.Change
	case t.Ready != nil && !*t.Ready:
		return "draft"
	}
	return ""
}

// changeStandingLabel is what HQ's standing of the accepted change asks of
// the agent: "conflict" for a conflict with main, also once an automatic
// Merge stopped on one; "behind" for a mergeable change whose main moved; ""
// for none, a draft with no accepted side included. HQ owns the verdict;
// zcp never works it out from mergeability (docs/spec-mate.md §10.10).
func changeStandingLabel(side *hq.StandingSide) string {
	switch {
	case side == nil:
		return ""
	case side.Kind == hq.StandingConflict || (side.Kind == hq.StandingNotMerged && side.Reason == hq.StandingConflict):
		return "conflict"
	case side.Kind == hq.StandingMergeable && (side.Reason == hq.NoteMainMoved || slices.Contains(side.Notes, hq.NoteMainMoved)):
		return "behind"
	}
	return ""
}

// standingOf is an open change's standing as the Mate's state names it now
// (s), in the ledger's terms (workflow.HQChangeTold).
func standingOf(s hq.MateChange) workflow.HQChangeTold {
	now := workflow.HQChangeTold{State: s.State, Change: changeStandingLabel(s.Standing.Change), UpdatedAt: s.UpdatedAt}
	if s.Revision != nil && s.Head != nil {
		ready := s.Revision.State == hq.RevisionReady
		now.Ready = &ready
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
func hqChangeStanding(c workflow.HQChange, s hq.MateChange, route repoRoute, leases []string, guide mergeGuidance) (string, workflow.HQChangeTold) {
	now := standingOf(s)
	told := workflow.HQChangeTold{}
	if c.Told != nil {
		told = *c.Told
	}
	branch := cmp.Or(c.Branch, cmp.Or(s.Branch, "its branch"))
	standing := standingWords(mateChangeName(s), branch, now, told, route, leases, guide)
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
func standingWords(name, branch string, now, told workflow.HQChangeTold, route repoRoute, leases []string, guide mergeGuidance) string {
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
		return fmt.Sprintf("%s on %q no longer merges cleanly with main: %s, merge origin/main in (%s), resolve the conflicts, check it works, commit and push it (%s)%s — never rebase, never force-push — and %s",
			name, branch, where, merge, push, sync, describe)
	case "behind":
		return fmt.Sprintf("%s on %q is behind main and still merges cleanly — to check it with main: %s, %s, check it works there, push it (%s)%s, and %s, a new draft the author accepts again; or leave it, and %s merges it on top of what it was not checked with",
			name, branch, where, merge, push, sync, describe, guide.who()) + guide.note()
	}
	return fmt.Sprintf("%s on %q is ready to describe once its latest push is verified (zerops_workflow action=\"describe-change\" branch=%q description=\"…\")",
		name, branch, branch)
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
// (atStart), the open changes and where new work goes. The list includes every
// open change its state names (openChangesOf). AGENTS.md's "What one change
// holds" says when to continue one of them. A change another step holds
// (a describe) is left to the next pass. Changes of another application than the one HQ holds the Mate
// in stay there, said once. Develop's start ends with how work is cut where
// other Mates work or a production is attached (applicationStartWords). read
// reads a plain pair's checkout, once per repository of the pass, for words
// that would switch its branch (repoRoute.readingCopy).
func hqChangesPass(ctx context.Context, stateDir string, state hq.MateState, atStart bool, read copyReader) []string {
	if state.AppID == nil {
		return nil
	}
	app := *state.AppID
	changes := hqChanges(stateDir)
	var lines []string
	for _, c := range changes {
		if c.AppID != app {
			if forgot, _ := workflow.ForgetHQChangeAtState(stateDir, c.AppID, c.Repo, c.Number, state.Rev); forgot {
				lines = append(lines, fmt.Sprintf("#%d in %q stays in the application it was opened in: HQ holds this Mate in another now", c.Number, c.Repo))
			}
		}
	}
	for _, repo := range hqChangeRepos(stateDir, app, changes) {
		route := repoDevHost(stateDir, app, repo).readingCopy(read, repo)
		var said []string
		for _, c := range changesIn(changes, app, repo) {
			if line := passChange(ctx, stateDir, c, state, route); line != "" {
				said = append(said, line)
			}
		}
		kept := changesIn(hqChanges(stateDir), app, repo)
		if len(kept) < len(changesIn(changes, app, repo)) {
			said = append(said, slotFreedWords(stateDir, app, repo)...)
		}
		handed := hqTakeHanded(stateDir, state, app, repo, kept, route)
		said = append(said, handed...)
		if atStart && len(handed) == 0 {
			if open := openChangesWords(openChangesOf(state, app, repo, kept), route, time.Now(), &state); open != "" {
				said = append(said, open)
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

// slotFreedWords names, once a pass learned that a change of appID's repo
// is no longer open, each branch there waiting to open and the call that
// opens it in the slot that freed: a merge reaches zcp only as such a
// learning, with no step of the Mate's to open it in.
func slotFreedWords(stateDir, appID, repo string) []string {
	var lines []string
	for _, w := range workflow.ListHQWaitingOpens(stateDir) {
		if w.AppID == appID && w.Repo == repo {
			lines = append(lines, fmt.Sprintf("%q waits to open (%q) and a slot is free now: open it with zerops_workflow action=\"open-change\" branch=%q title=%q",
				w.Branch, w.Title, w.Branch, w.Title))
		}
	}
	return lines
}

// passChange is one change's turn of a pass, holding it with no wait: what
// became of it, or — still open — its standing when it differs from what was
// told, kept as told. "" when there is nothing to say, or another step holds
// it. route is where c's repository's git runs.
func passChange(ctx context.Context, stateDir string, c workflow.HQChange, state hq.MateState, route repoRoute) string {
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
	if line := learnChangeLanding(stateDir, c, state, route); line != "" {
		return line
	}
	outcome, s := outcomeOf(state, c)
	if outcome != changeStillOpen {
		return ""
	}
	words, now := hqChangeStanding(c, *s, route, leasesOnBranch(stateDir, c.AppID, c.Repo, c.Branch), mergeGuidanceOf(hq.HeardMateRead(state, hq.MateLinkLinked)))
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
// a branch of its own, opening its own change —
// each taken where route runs the repository's git. "" for none.
func openChangesWords(kept []workflow.HQChange, route repoRoute, now time.Time, state *hq.MateState) string {
	if len(kept) == 0 {
		return ""
	}
	named := make([]string, 0, len(kept))
	for _, c := range kept {
		line, told, name := changeLineNow(c, state)
		name = fmt.Sprintf("%s on %q", name, c.Branch)
		if labels := openChangeLabels(c.Source == workflow.HQChangeFromHanded, line.Labels, told, now); len(labels) > 0 {
			name += " (" + strings.Join(labels, " · ") + ")"
		}
		named = append(named, name)
	}
	var start string
	if route.pool != "" {
		start = "started with " + leaseAcquire(route.pool, "<branch>") + " using HQ's starting choices"
	} else {
		start = fmt.Sprintf("cut from an up-to-date %q (%s)", hqBase, route.fromMain("<branch>"))
	}
	return fmt.Sprintf("HQ has %s open. Keep ongoing work on its own branch (%s). Follow AGENTS.md's \"What one change holds\" when adding work to an open branch. For separate work, open a draft on a branch of its own, %s",
		strings.Join(named, ", "), route.take("<branch>"), start)
}

// hqChangeRepos lists app's repositories with a change in the ledger, a wired
// pair or a held lease that records the repository. The pass looks for handed
// changes there too. Repositories are ordered by name.
func hqChangeRepos(stateDir, app string, changes []workflow.HQChange) []string {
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
	for _, l := range hqLeaseBranches(stateDir) {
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
func trackedSelf(hqc hq.Client) (self func() hq.MateRead, read func() bool) {
	lazy := lazySelf(hqc)
	asked := false
	return func() hq.MateRead {
		asked = true
		return lazy()
	}, func() bool { return asked }
}
