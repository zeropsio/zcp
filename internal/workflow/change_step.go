package workflow

import (
	"fmt"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/hq"
)

// The steps a change's standing in HQ asks for, beside EditUnknown,
// EditHandedOver and EditAccepting.
const (
	editRepairConflict      = "repair conflict"
	editConflictWaits       = "conflict waits for its people"
	editRecipeRepairedByZcp = "recipe conflict repaired by zcp"
	editRecipeClashHeld     = "recipe conflict held by a newer draft"
	editRepairPreview       = "repair failed Preview"
	editRepairChecks        = "repair failed GitHub checks"
	editReadReason          = "read HQ’s reason"
	editDescribe            = "describe change"
	editTakePush            = "take a person's push"
	editTakeGitHub          = "take GitHub's commits"
	editBlocked             = "blocked"
	editRuleStopped         = "rule stopped"
	editOtherBranch         = "choose the branch"
)

// EditChange is HQ's open change as answered now, read for one of its
// repositories: its standing and next move are HQ's own words.
type EditChange struct {
	Number       int
	Repo         string
	Branch       string
	Head         string
	AcceptedHead string
	FailedChecks []hq.ChangeRepo
	Standing     hq.ChangeStanding
	Next         *hq.ChangeNext
	// PushedByPerson is a head a person pushed through HQ's Git that Mate has
	// not described (hq.DraftPushedByPerson).
	PushedByPerson bool
	// GitHub is where the change's branch is on GitHub, zero while the Mate's
	// state names none.
	GitHub GitHubBranch
	// GitHubUnread is whether the Mate's state, which names GitHub, was not read.
	GitHubUnread bool
	// Elsewhere is what holds the change in its other repositories only, so
	// a copy of Repo has nothing to do for it.
	Elsewhere ChangeElsewhere
	// RecipeClashOnly is whether the recipe repository alone clashes with
	// main: zcp's pass merges main in there itself and hands the change over
	// again (draftTierRepairTurn), so the code repository asks nothing.
	RecipeClashOnly bool
}

// GitHubBranch is a repository's address on GitHub and a branch's name there.
type GitHubBranch struct{ URL, Branch string }

// ChangeElsewhere marks a failed Preview build, a clash with main and
// commits on GitHub that are in a change's other repositories only.
type ChangeElsewhere struct{ Failed, Clash, Diverged bool }

// Any is whether something holds the change in another repository.
func (e ChangeElsewhere) Any() bool { return e.Failed || e.Clash || e.Diverged }

// ChangeStep decides what the Mate does next on an open change from HQ's
// standing and next move alone. It is the one decider: PlanEdit asks it once
// the copies hold nothing of their own, the passes and status, which read no
// checkout, ask it directly.
func ChangeStep(c EditChange) EditStep {
	draft, side := c.Standing.Draft, c.Standing.Change
	step := func(action string) EditStep {
		subject := fmt.Sprintf("Draft #%d", c.Number)
		if side != nil || c.AcceptedHead != "" {
			subject = fmt.Sprintf("Change #%d", c.Number)
		}
		return EditStep{Action: action, Subject: subject, Repo: c.Repo, Branch: c.Branch, Head: c.Head, Number: c.Number}
	}
	handed := func(action string) EditStep {
		s := step(action)
		s.ReadyToSwitch = true
		return s
	}
	kind := ""
	if draft != nil {
		kind = draft.Kind
	}
	why := ""
	if c.Next.Mates(hq.NextDescribe) {
		why = c.Next.Why
	}
	// HQ names the Mate for commits on GitHub it can bring in; a failed Draft
	// beside them is repaired first.
	diverged := side != nil && side.Kind == hq.StandingSending && side.Reason == hq.StandingDiverged &&
		(why == "" || why == "github_ahead") &&
		!c.Elsewhere.Diverged && c.Next.Mates(hq.NextDescribe) && (draft == nil || kind == hq.DraftWorking)
	switch {
	case c.Head == "":
		return EditStep{Action: EditUnknown, Reason: "HQ names no head for the change"}
	case c.PushedByPerson:
		return step(editTakePush)
	case diverged && c.GitHubUnread:
		return EditStep{Action: EditUnknown, Reason: "HQ did not answer where the change's branch is on GitHub, which holds commits Mate did not put there"}
	case diverged:
		s := step(editTakeGitHub)
		s.GitHub = c.GitHub
		s.ReadyToSwitch = kind != hq.DraftWorking
		return s
	case kind == hq.DraftWorking && (why == "" || why == "unfinished" || why == "pushed_to"):
		return step(editDescribe)
	case c.RecipeClashOnly && (side.ClashTold() || draft.ClashTold()) && !c.Next.HoldsBranch() && !failedPreview(c):
		if draft == nil || draft.ClashTold() {
			return handed(editRecipeRepairedByZcp)
		}
		return handed(editRecipeClashHeld)
	case c.Next.Mates(hq.NextMergeMain) && !c.Elsewhere.Clash:
		s := handed(editRepairConflict)
		s.KeptAccept = draft == nil
		return s
	case draft == nil && side != nil && !c.Elsewhere.Clash && side.Kind == hq.StandingConflict:
		s := handed(editConflictWaits)
		if c.RecipeClashOnly {
			s.Reason = hq.RecipeRepo
		}
		return s
	case failedPreview(c) && !c.Elsewhere.Failed:
		return step(editRepairPreview)
	case kind == hq.DraftAccepting:
		return handed(EditAccepting)
	case kind == hq.DraftBlocked:
		s := step(editBlocked)
		s.Reason = draft.Reason
		return s
	case kind == hq.DraftRuleStopped:
		return step(editRuleStopped)
	case why == hq.WhyChecksFailed:
		s := step(editRepairChecks)
		s.ReadyToSwitch = len(c.FailedChecks) > 0 && !slices.ContainsFunc(c.FailedChecks, func(r hq.ChangeRepo) bool { return r.Repo == c.Repo })
		s.Repo = ""
		if len(c.FailedChecks) == 1 && c.FailedChecks[0].Head != nil {
			s.Repo, s.Head = c.FailedChecks[0].Repo, *c.FailedChecks[0].Head
		}
		return s
	case why != "" && describeWords(why) == "":
		s := step(editReadReason)
		s.Reason = why
		return s
	case kind == hq.DraftReady, kind == hq.DraftFailed, draft == nil && c.AcceptedHead == c.Head:
		return handed(EditHandedOver)
	case c.Next.Mates(hq.NextDescribe):
		return step(editDescribe)
	}
	return EditStep{Action: EditUnknown, Reason: "HQ has not reported this draft ready or accepted"}
}

// failedPreview is whether c's Preview failed and its repair is the Mate's: a
// Draft or an accepted change's failed rebuild that HQ says the Mate moves next.
func failedPreview(c EditChange) bool {
	draft, side := c.Standing.Draft, c.Standing.Change
	return c.Next.Mates(hq.NextDescribe) &&
		(c.Next.Why == "" || c.Next.Why == hq.WhyBuildFailed) &&
		(draft != nil || (side != nil && side.Kind == hq.StandingRebuildFailed))
}

// Asks is whether the step is work HQ waits on the Mate for beyond handing
// its own push over, which a status read repeats while it stands.
func (step EditStep) Asks() bool {
	switch step.Action {
	case editRepairConflict, editRepairPreview, editRepairChecks, editTakePush, editTakeGitHub:
		return true
	}
	return false
}

// Told is whether a pass tells the agent the step when it is new.
func (step EditStep) Told() bool {
	switch step.Action {
	case editDescribe, editReadReason, editConflictWaits, editRecipeRepairedByZcp, editRecipeClashHeld:
		return true
	}
	return step.Asks()
}

// HandedOver is whether the change's work at Head is out of the copy's hands,
// so a checkout on its branch may move.
func (step EditStep) HandedOver() bool {
	return step.Action == EditHandedOver || step.Action == EditAccepting || step.ReadyToSwitch
}

// OfChange is whether the step is HQ's standing of the change, not a copy's.
func (step EditStep) OfChange() bool { return step.Subject != "" }

func (step EditStep) CopyWords() string {
	if step.Action == editRepairChecks {
		if step.ReadyToSwitch {
			return fmt.Sprintf("handed over (change #%d)", step.Number)
		}
		if step.Repo == "" {
			return step.State()
		}
	}
	return step.Words()
}

func (step EditStep) unscopedChecks() bool {
	return step.Action == editRepairChecks && step.Repo == ""
}

func (step EditStep) ReportsReason() bool {
	return step.Action == editRepairChecks || step.Action == editReadReason
}

// State is where the step's change stands, without what to do: a copy's line
// for a conversation that does not hold it.
func (step EditStep) State() string {
	state, _ := step.words()
	return state
}

// Words says the step: where the change stands and what to do, in one
// sentence whoever says it.
func (step EditStep) Words() string {
	state, do := step.words()
	if do == "" {
		return state
	}
	if step.Action == editRepairChecks {
		return state + ". " + do
	}
	return state + ": " + do
}

func (step EditStep) words() (state, do string) {
	at := step.Subject + " at " + ShortEditHead(step.Head)
	const toldToMerge = ", and HQ told this Mate to bring main in"
	switch step.Action {
	case EditUnknown:
		return "unknown: " + step.Reason, ""
	case editReadReason:
		return step.Subject + ", " + unfamiliarDescribe(step.Reason), ""
	case editRepairChecks:
		if step.Repo == "" {
			return step.Subject + " failed GitHub’s checks", "Inspect its pull requests before choosing a copy. Fix the failure and hand the repair over with handoverScope=\"repair\""
		}
		return at + " in " + step.Repo + ". GitHub’s checks failed", "Check the pull request, fix the failure and hand the repair over with handoverScope=\"repair\""
	case EditHandedOver:
		return fmt.Sprintf("handed over at %s (change #%d)", ShortEditHead(step.Head), step.Number), ""
	case EditAccepting:
		return fmt.Sprintf("Mate shows the Preview build and merge outcome for draft #%d at %s. End your turn", step.Number, ShortEditHead(step.Head)), ""
	case editOtherBranch:
		return step.otherBranchWords()
	case editDescribe:
		return step.Subject + " is not handed over",
			"verify its push, then " + HandoverCall(step.Copy, step.Branch, step.Head) +
				`, with handoverScope="repair" if it only fixes a failed check or a clash`
	case editTakePush:
		return at + " holds a push a person made to it through HQ's git, which your checkout lacks and Mate has not described",
			fmt.Sprintf("%s, fetch it and merge it in (%s), a fast-forward where your branch has nothing of its own. %s",
				step.in(), step.git("fetch origin", "merge origin/"+step.Branch), step.finish(HandoverCall(step.Copy, step.Branch, "")))
	case editTakeGitHub:
		if step.GitHub.URL == "" || step.GitHub.Branch == "" {
			return at + " cannot merge, as its branch on GitHub holds commits Mate did not put there",
				"HQ names no GitHub branch to fetch them from. Tell the person it merges once that branch holds only what Mate published, or that they can drop it"
		}
		ref := "refs/remotes/github/" + step.GitHub.Branch
		return fmt.Sprintf("%s cannot merge, as its branch on GitHub (%q) holds commits Mate did not put there", at, step.GitHub.Branch),
			fmt.Sprintf("%s, fetch and merge them in (%s). %s. Never push to GitHub: HQ moves its branch once the person accepts the new revision",
				step.in(), step.git("fetch "+step.GitHub.URL+" +refs/heads/"+step.GitHub.Branch+":"+ref, "merge "+ref), step.finish(HandoverCall(step.Copy, step.Branch, "")))
	case editRepairConflict:
		handover, kept := HandoverCall(step.Copy, step.Branch, ""), ""
		if step.KeptAccept {
			handover, kept = HandoverRepairCall(step.Copy, step.Branch, ""), ". It builds again under the person's kept acceptance"
		}
		return at + " no longer merges cleanly with main" + toldToMerge,
			fmt.Sprintf("%s, merge origin/main in (%s). %s%s", step.in(), step.git("fetch origin", "merge origin/"+mainBranch), step.finish(handover), kept)
	case editConflictWaits:
		where := ""
		if step.Reason != "" {
			where = fmt.Sprintf(" in the recipe repository %q", step.Reason)
		}
		return at + " no longer merges cleanly with main" + where + ", and HQ does not ask this Mate to repair it",
			"change nothing on it for the clash, and tell the person in plain words that it clashes with main and waits for their review in Mate"
	case editRecipeRepairedByZcp:
		return fmt.Sprintf("%s clashes with main only in the recipe repository %q%s", at, hq.RecipeRepo, toldToMerge),
			fmt.Sprintf("zcp merges main in there itself and hands the change over again. Nothing in %q is yours to do for it; never edit %q by hand for it. An entry both sides have their own way stops it: a line of its own then names it, and you take that to the person and run its call. With no such line, tell the person so in plain words, and with nothing else asked of you end your turn", step.Branch, hq.RecipeRepo)
	case editRecipeClashHeld:
		return fmt.Sprintf("%s clashes with main only in the recipe repository %q%s", at, hq.RecipeRepo, toldToMerge),
			fmt.Sprintf("a newer Draft of it waits for the person, and zcp merges main in once they send that Draft back, or accept it. Tell them so in plain words; never edit %q for it", hq.RecipeRepo)
	case editRepairPreview:
		return at + " failed its Preview",
			fmt.Sprintf("read it with zerops_check_log repo=%q change=%d expectedHead=%q. Fix the app %s, verify its original readiness check in that Draft, then commit, push and hand it over: %s. Ask before changing the check. Keep the person's deployment instructions",
				step.Repo, step.Number, step.Head, step.in(), HandoverRepairCall(step.Copy, step.Branch, ""))
	case editBlocked:
		why := ""
		if step.Reason != "" {
			why = " (" + step.Reason + ")"
		}
		return fmt.Sprintf("draft #%d is blocked%s. Mate shows its standing", step.Number, why), ""
	case editRuleStopped:
		return fmt.Sprintf("the rule for draft #%d stopped at its failure or notice limit. Mate shows the Draft's standing", step.Number), ""
	}
	if step.Copy != "" {
		return step.Action + " in " + step.Copy, ""
	}
	return step.Action, ""
}

// otherBranchWords are for a lease whose checkout holds another branch than
// the lease is for: go on with either, or give the copy back, which the
// release refuses while it would lose work.
func (step EditStep) otherBranchWords() (state, do string) {
	do = fmt.Sprintf("to go on with %q, run %s. If you are done with it, give the copy back: `zerops_lease action=release lease=%s`, which refuses while anything would be lost",
		step.Branch, step.git("checkout "+step.Branch), step.Copy)
	if step.Reason != mainBranch {
		do += fmt.Sprintf(". To go on with %q, commit and push it (%s), give this copy back and acquire %q",
			step.Reason, step.git("push -u origin "+step.Reason), step.Reason)
	}
	return fmt.Sprintf("the copy has %q checked out, while its lease is for %q", step.Reason, step.Branch), do
}

// in is the place of the step's work.
func (step EditStep) in() string {
	if step.In != "" {
		return step.In
	}
	return "in " + step.Copy
}

// git is cmds, each a git command's arguments, run one after another in the
// step's place through zcp, which answers HQ with the Mate's credential.
func (step EditStep) git(cmds ...string) string {
	at := step.Copy
	if step.GitAt != "" {
		at = step.GitAt
	}
	lines := make([]string, 0, len(cmds))
	for _, cmd := range cmds {
		lines = append(lines, "zcp git "+at+" "+cmd)
	}
	return "`" + strings.Join(lines, " && ") + "`"
}

// finish is how merged work ends: resolved, checked, pushed and handed over
// with call.
func (step EditStep) finish(call string) string {
	sync := ""
	if step.Lease {
		sync = ", `zerops_lease action=sync lease=" + step.Copy + "`"
	}
	return fmt.Sprintf("Resolve any conflicts so the branch keeps what both sides should, check it works, commit and push (%s%s), never rebase or force-push, then hand it over again: %s",
		step.git("push origin "+step.Branch), sync, call)
}
