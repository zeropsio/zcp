package tools

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/workflow"
)

// A Mate's change lands its work on its repository's `main` (SPEC §3.2a).
// `main` moves only by HQ's merge, so the change is not a courtesy — it is
// the ONLY way the Mate's code reaches it. The agent pushes a branch of its
// own with plain git and opens that branch's change (open-change): one change
// per branch in the application, touching each repository it was opened
// from. The change ledger (workflow.HQChange) keeps the change by application
// and number. The Mate's state in HQ says what became of it.

// hqBase is the branch a change lands on.
const hqBase = "main"

// changeTitleRunes bounds a title: HQ keeps at most 120 characters.
const changeTitleRunes = 120

// hqChanges is every change the ledger keeps, the pairs' records an older zcp
// wrote moved into it first (workflow.HQChanges). A ledger that cannot be
// read reads as none: every reader says only what it knows.
func hqChanges(stateDir string) []workflow.HQChange {
	changes, _ := workflow.HQChanges(stateDir)
	return changes
}

// changesIn is the changes of appID that touch repo, by number.
func changesIn(changes []workflow.HQChange, appID, repo string) []workflow.HQChange {
	var out []workflow.HQChange
	for _, c := range changes {
		if c.AppID == appID && c.Touches(repo) {
			out = append(out, c)
		}
	}
	return out
}

// changeName names a numbered entry from HQ's standing: a change when it can
// never be a Draft (isChange) or HQ stands its change side, a draft while HQ
// stands only its Draft side. A nil standing leaves just the number when the
// entry's standing is unknown.
func changeName(number int, standing *hq.ChangeStanding, isChange bool) string {
	switch {
	case isChange || (standing != nil && standing.Change != nil):
		return fmt.Sprintf("change #%d", number)
	case standing != nil:
		return fmt.Sprintf("draft #%d", number)
	default:
		return fmt.Sprintf("#%d", number)
	}
}

// hqChangeName names a change HQ answered, touching repos, as changeName
// does: settled is whether it has an Accepted version or landed. A change in
// the recipe repository alone, which has no Draft side, is always a change; a
// Draft the recipe repository joined stays a draft.
func hqChangeName(number int, standing *hq.ChangeStanding, repos []hq.ChangeRepo, settled bool) string {
	return changeName(number, standing, settled || hq.RecipeChange(repos))
}

// mateChangeName names c from the Mate's state (hqChangeName).
func mateChangeName(c hq.MateChange) string {
	return hqChangeName(c.Number, &c.Standing, c.Repos, c.AcceptedVersion > 0 || c.State == hq.ChangeMerged || c.CarriedBy() > 0)
}

// recordHQChange keeps appID's change number, on branch and touching repos,
// in the ledger. A change on the branch ends its wait to open
// (HQWaitingOpen) in each of them, whoever's slot it took.
func recordHQChange(stateDir, appID string, repos []string, number int, branch, title, source string) error {
	if err := workflow.RecordHQChange(stateDir, workflow.HQChange{
		AppID: appID, Repos: repos, Number: number, Branch: branch, Title: title, Source: source,
	}); err != nil {
		return fmt.Errorf("record HQ entry #%d: %w", number, err)
	}
	for _, repo := range repos {
		if branch != "" {
			_, _ = workflow.ForgetHQWaitingOpen(stateDir, appID, repo, branch)
		}
	}
	return nil
}

// stateInApp reports whether state holds the Mate in appID, or why that is
// unknown.
func stateInApp(state hq.MateState, appID string) (bool, error) {
	app, err := state.App()
	if err != nil {
		return false, err
	}
	return app != nil && *app == appID, nil
}

// heardIn reports a state heard (non-nil) that holds the Mate in appID as
// read; false for nil, another application or one not read.
func heardIn(state *hq.MateState, appID string) bool {
	if state == nil {
		return false
	}
	in, err := stateInApp(*state, appID)
	return err == nil && in
}

// handedChangesIn is the open changes state says a person handed the Mate
// that touch appID's repo, by number; none for a state of another
// application, an error when its application or those changes were not read.
func handedChangesIn(state hq.MateState, appID, repo string) ([]hq.MateChange, error) {
	in, err := stateInApp(state, appID)
	if err != nil || !in {
		return nil, err
	}
	changes, err := state.Changes(repo)
	if err != nil {
		return nil, err
	}
	var handed []hq.MateChange
	for _, c := range changes {
		if hq.ChangeIsOpen(c.State) && c.Handed {
			handed = append(handed, c)
		}
	}
	slices.SortFunc(handed, func(a, b hq.MateChange) int { return a.Number - b.Number })
	return handed, nil
}

// handedWork says a handed change is the Mate's and where its work in repo
// goes: onto its branch, taken from HQ when its gone Mate pushed to it, cut
// from main when nothing is there yet — where route runs repo's git.
func handedWork(route repoRoute, repo string, change hq.MateChange) string {
	branch := change.Branch
	take := fmt.Sprintf("its work so far is on the branch %q: %s take that branch (%s)",
		branch, route.where(), route.take(branch))
	if in, _ := change.In(repo); in.Head == nil {
		take = fmt.Sprintf("nothing is pushed to its branch %q yet: %s cut it from %q (%s)",
			branch, route.where(), hqBase, route.cut(branch))
	}
	return fmt.Sprintf("%s in %q was handed to this Mate from a Mate that is gone — %s, carry the work on there and push to it (%s), never force-pushing",
		mateChangeName(change), repo, take, route.git("push origin "+branch))
}

// hqTakeHanded keeps every change a person handed this Mate in appID's repo,
// from a Mate that is gone, in the ledger on the branch it was on, and says
// each once: the Mate's own state in HQ is the only word of a hand-over. A
// change the ledger keeps already is said no more. route is where the
// repository's git runs.
func hqTakeHanded(stateDir string, state hq.MateState, appID, repo string, kept []workflow.HQChange, route repoRoute) []string {
	handedIn, err := handedChangesIn(state, appID, repo)
	if err != nil {
		// Unread, nothing is handed over now: the pass names what was not
		// read, and the next one reads again.
		return nil
	}
	var lines []string
	for _, handed := range handedIn {
		if slices.ContainsFunc(kept, func(c workflow.HQChange) bool { return c.Number == handed.Number }) {
			continue
		}
		branch := handed.Branch
		_ = recordHQChange(stateDir, appID, handed.RepoNames(), handed.Number, branch, titleOf(handed), workflow.HQChangeFromHanded)
		lines = append(lines, handedWork(route, repo, handed))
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
	// changeClosed: the state names it closed without merging, or after
	// only some of its repositories landed.
	changeClosed
	// changeUnlisted: the change settled beyond the state's list. Its review
	// holds the outcome.
	changeUnlisted
	// changeUnknown: the state's changes were not read.
	changeUnknown
)

// outcomeOf is what state says became of c, with the change as state names
// it (nil when it names none).
func outcomeOf(state hq.MateState, c workflow.HQChange) (changeOutcome, *hq.MateChange) {
	s, err := state.Change(c.Number)
	switch {
	case err != nil:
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
// where repo's git runs (repoDevHost), repo one of c's; a checkout still on
// c's branch at the head HQ landed there holds only the Mate's own work,
// which main already has, so the note may move it to main.
func learnChangeLanding(stateDir string, c workflow.HQChange, state hq.MateState, repo string, route repoRoute) string {
	outcome, s := outcomeOf(state, c)
	if outcome == changeStillOpen || outcome == changeUnknown {
		return ""
	}
	forgot, err := workflow.ForgetHQChange(stateDir, c.AppID, c.Number)
	if err != nil || !forgot {
		return ""
	}
	if s != nil {
		// The change's branch at the head HQ landed holds only work on main;
		// a closed change's later head there holds work main lacks.
		in, _ := s.In(repo)
		head := in.LandedHead
		if head == nil && outcome != changeClosed {
			head = in.Head
		}
		if head != nil {
			route = route.carrying(workflow.OwnBranch{Name: c.Branch, Head: *head})
		}
	}
	merged := []string{repo}
	if s != nil && len(s.Repos) > 0 {
		merged = s.RepoNames()
	}
	switch outcome {
	case changeMerged:
		return fmt.Sprintf("change #%d is merged — this Mate's work is on %q now; %s", c.Number, hqBase, mainTakesTheMergeIn(stateDir, c.AppID, merged, repo, route)) +
			heldChangeLeases(stateDir, c) + applicationMergedWords(state)
	case changeLandedWith:
		with := s.CarriedBy()
		return fmt.Sprintf("change #%d was merged as part of #%d — #%d was built on it and merged first, so its merge carried every commit of this one and HQ closed it with nothing lost and nothing to do again: all of its work is on %q now; %s",
			c.Number, with, with, hqBase, mainTakesTheMergeIn(stateDir, c.AppID, merged, repo, route)) +
			heldChangeLeases(stateDir, c) + applicationMergedWords(state)
	case changeUnlisted:
		return fmt.Sprintf("#%d is no longer open — HQ no longer lists it for this Mate, so whether it merged is its review's to say (%s)", c.Number, changeBranchWords(c))
	case changeClosed:
		words := closedWords(mateChangeName(*s), "", s.Repos)
		if landed := hq.LandedRepos(s.Repos); len(landed) > 0 {
			words += "; " + mainTakesTheMergeIn(stateDir, c.AppID, landed, repo, route)
		}
		return words + heldChangeLeases(stateDir, c)
	case changeStillOpen, changeUnknown:
	}
	return ""
}

// closedWords says that the change named name was closed (by whom, by
// "" when not said) and what of it is on main, read from
// each of its repositories' landing (repos[].mergedSha): a Merge that landed
// one repository and stopped on the next, or an outside merge of one, leaves
// that repository's work on main though the change closed.
func closedWords(name, by string, repos []hq.ChangeRepo) string {
	landed := hq.LandedRepos(repos)
	if len(landed) == 0 {
		return fmt.Sprintf("%s was closed%s without merging — none of its work is on %q", name, by, hqBase)
	}
	var out []string
	for _, r := range repos {
		if !slices.Contains(landed, r.Repo) {
			out = append(out, r.Repo)
		}
	}
	if len(out) == 0 {
		return fmt.Sprintf("%s was closed%s after all of its work reached %q", name, by, hqBase) + laterThanLanded(repos)
	}
	return fmt.Sprintf("%s was closed%s after its work in %s reached %q — none of its work in %s is on %q",
		name, by, strings.Join(landed, ", "), hqBase, strings.Join(out, ", "), hqBase) + laterThanLanded(repos)
}

// laterThanLanded names the landed repositories whose branch moved on after
// the head that landed there (repos[].head against landedHead): those later
// commits are not on main, though the repository's work reached it.
func laterThanLanded(repos []hq.ChangeRepo) string {
	var later []string
	for _, r := range repos {
		if r.MergedSha != nil && r.Head != nil && r.LandedHead != nil && *r.Head != *r.LandedHead {
			later = append(later, r.Repo)
		}
	}
	if len(later) == 0 {
		return ""
	}
	return fmt.Sprintf(" (its branch in %s holds commits after the one that landed, which are not on %q)", strings.Join(later, ", "), hqBase)
}

// mainTakesTheMergeIn says how main takes a settled change in each of repos
// (its merged or landed repositories): repo's where route runs its git, each
// other's where repoDevHost finds it. The first pass that learns the change
// forgets it, so it asks every repository's refresh, not only its caller's.
func mainTakesTheMergeIn(stateDir, appID string, repos []string, repo string, route repoRoute) string {
	if len(repos) == 1 && repos[0] == repo {
		return mainTakesTheMerge(route)
	}
	parts := make([]string, 0, len(repos))
	for _, r := range repos {
		at := route
		if r != repo {
			at = repoDevHost(stateDir, appID, r)
		}
		parts = append(parts, fmt.Sprintf("for %s, %s", r, mainTakesTheMerge(at)))
	}
	return strings.Join(parts, "; ")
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

// heldChangeLeases names copies zcp still holds on a settled branch in any
// of its change's repositories (DP-34).
func heldChangeLeases(stateDir string, c workflow.HQChange) string {
	held := leasesOnBranch(stateDir, c.AppID, c.Repos, c.Branch)
	if len(held) == 0 {
		return ""
	}
	return fmt.Sprintf("; the leases %s still hold its branch %q", strings.Join(held, ", "), c.Branch)
}

// leasesOnBranch lists held leases on branch whose recorded HQ application
// is appID and whose repository is one of repos, in alias order.
func leasesOnBranch(stateDir, appID string, repos []string, branch string) []string {
	if branch == "" {
		return nil
	}
	leases, _ := ops.LeaseBranches(stateDir)
	var held []string
	for _, l := range leases {
		if ref, placed := copyRepo(nil, &l); placed && ref.AppID == appID && slices.Contains(repos, ref.Repo) && l.Branch == branch {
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
	case t.Draft == hq.DraftPushedByPerson:
		return labelPushed
	case t.Ready != nil && !*t.Ready:
		return "draft"
	}
	return ""
}

// changeStandingLabel is what HQ's standing of the accepted change asks of
// the agent: "conflict" for a conflict with main, also once an automatic
// Merge stopped on one, that HQ did not tell the Mate, shown and never
// repaired; "conflict-asked" for one HQ told the Mate to bring main into (the
// side carries the conflict notice HQ keeps when it finds the clash); "diverged" for one whose branch on GitHub holds work Mate did not put
// there (HQ's sending, reason diverged); ""
// for none, a draft with no accepted side included. HQ owns the verdict;
// zcp never works it out from mergeability (docs/spec-mate.md §10.10).
func changeStandingLabel(side *hq.StandingSide) string {
	switch {
	case side == nil:
		return ""
	case side.ClashTold():
		return labelTold
	case side.Kind == hq.StandingConflict || (side.Kind == hq.StandingNotMerged && side.Reason == hq.StandingConflict):
		return labelConflict
	case side.Kind == hq.StandingSending && side.Reason == hq.StandingDiverged:
		return labelDiverged
	}
	return ""
}

// labelConflict is the told label of an accepted change that clashes with
// main and that HQ did not tell the Mate to repair, its people's to review;
// labelTold of one HQ told the Mate to repair (changeStandingLabel). Their
// values are kept in zcp's state, so they keep their spelling.
const (
	labelConflict = "conflict"
	labelTold     = "conflict-asked"
)

// labelDiverged is the told label of a change whose branch on GitHub holds
// work Mate did not put there (changeStandingLabel).
const labelDiverged = "diverged"

// labelPushed is the told label of a change whose branch holds a person's own
// push through HQ's Git that Mate has not described (hq.DraftPushedByPerson).
const labelPushed = "pushed"

// standingOf is an open change's standing as the Mate's state names it now
// (s), in the ledger's terms (workflow.HQChangeTold): HQ's own merge commit
// is the one at its head in the first of its repositories, in merge order,
// whose head it is.
func standingOf(s hq.MateChange) workflow.HQChangeTold {
	now := workflow.HQChangeTold{State: s.State, Change: changeStandingLabel(s.Standing.Change), UpdatedAt: s.UpdatedAt}
	if s.DraftReason == hq.DraftPushedByPerson {
		now.Draft = s.DraftReason
	}
	if s.Revision != nil && s.HasHead() {
		ready := s.Revision.State == hq.RevisionReady
		now.Ready = &ready
	}
	for _, in := range s.Repos {
		if in.CorePushAtHead() {
			now.CoreHead, now.CoreLanded = in.CorePush.Head, in.CorePush.Landed
			break
		}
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
// fast-forward before the next push; a draft with a push to describe, no
// longer merging cleanly — each said only when it differs from what the agent
// was last told (c.Told), the fast-forward first, since every other step ends
// in a push; "" for nothing worth words, and for an HQ that judges nothing.
// leases are the leases on c's branch; gh is c's branch on GitHub. It answers the standing to keep as told. Never a rebase, never a force: a branch takes main by a
// merge, checked on its own preview before it is pushed.
func hqChangeStanding(c workflow.HQChange, s hq.MateChange, route repoRoute, leases []string, gh gitHubBranch) (string, workflow.HQChangeTold) {
	now := standingOf(s)
	told := workflow.HQChangeTold{}
	if c.Told != nil {
		told = *c.Told
	}
	branch := cmp.Or(c.Branch, cmp.Or(s.Branch, "its branch"))
	standing := standingWords(mateChangeName(s), branch, now, told, route, leases, gh, recipeClashOf(s))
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
// standing is now — a draft with a push to describe, no longer merging
// cleanly, its GitHub branch (gh) holding work Mate did not put there — when
// it differs from what it was told; "" otherwise. Behind main alone (HQ's
// main-moved) asks nothing of the agent: a person updates an accepted change,
// and work merged in would undo their Accept (docs/spec-mate.md §10.10). A
// conflict is repaired only while HQ's conflict notice tells this Mate to,
// which HQ keeps when it finds the clash, nobody pressing anything; without
// it the conflict is only shown (MB-42). A clash in the recipe repository
// alone (recipe) is zcp's to repair once told, as
// the agent has no write path there, and its words say what zcp does
// (draftTierRepairTurn), read from the same verdict.
// leases are the leases on the branch, whose git runs there through `zcp git <alias>`; with
// none, its git runs where route says.
func standingWords(name, branch string, now, told workflow.HQChangeTold, route repoRoute, leases []string, gh gitHubBranch, recipe recipeClash) string {
	label := standingLabel(now)
	if label == "" || label == standingLabel(told) {
		return ""
	}
	describe := "hand it over again (" + workflow.HandoverCall("", branch, "") + ")"
	where, sync := route.checkedOut(branch), ""
	if len(leases) > 0 {
		route = route.inLease(leases[0])
		where = fmt.Sprintf("in a lease of it (%s)", strings.Join(leases, ", "))
		sync = fmt.Sprintf(", `zerops_lease action=sync lease=%s`", leases[0])
	}
	merge, push := route.git("fetch origin", "merge origin/"+hqBase), route.git("push origin "+branch)
	switch label {
	case labelConflict:
		where := "with main"
		if recipe != clashNotRecipe {
			where = fmt.Sprintf("with main in the recipe repository %q", hq.RecipeRepo)
		}
		return fmt.Sprintf("%s on %q no longer merges cleanly %s, and HQ has not told this Mate to repair it: change nothing on it for the clash, and tell the person in plain words that it clashes with main and waits for their review in Mate",
			name, branch, where)
	case labelTold:
		switch recipe {
		case recipeClashRepaired:
			return fmt.Sprintf("%s on %q clashes with main in the recipe repository %q, and HQ told this Mate to bring main in: zcp merges main into that branch itself and hands the change over again; tell the person so in plain words, and never edit %q by hand for it. An entry both sides have their own way stops it: a line of its own then names it with the call that carries out the person's choice",
				name, branch, hq.RecipeRepo, hq.RecipeRepo)
		case recipeClashHeld:
			return fmt.Sprintf("%s on %q clashes with main in the recipe repository %q, and HQ told this Mate to bring main in, but a newer Draft of it waits for the person: zcp merges main in once they send that Draft back, or accept it. Tell them so in plain words; never edit %q for it",
				name, branch, hq.RecipeRepo, hq.RecipeRepo)
		case clashNotRecipe:
		}
		// Only an accepted change has a side that clashes: its dev copies
		// ended once its Accept passed (DP-34), so a dev pool's repair takes a new one,
		// and its handover builds again under the kept Accept.
		if len(leases) == 0 && route.pool != "" {
			where = "in a new dev copy of it (" + route.take(branch) + ")"
		}
		return fmt.Sprintf("%s on %q no longer merges cleanly with main, and HQ told this Mate to bring main in: %s, merge origin/main in (%s), resolve the conflicts, check it works, commit and push it (%s)%s — never rebase, never force-push — and hand it over again (%s): it builds again under the person's kept acceptance",
			name, branch, where, merge, push, sync, workflow.HandoverRepairCall("", branch, ""))
	case labelPushed:
		return fmt.Sprintf("%s on %q holds a push a person made to it through HQ's git, which your checkout lacks and Mate has not described: %s, fetch it and merge it in (%s) — a fast-forward where your branch has nothing of its own — resolve any conflicts so the branch keeps what both sides should, check it works, commit and push it (%s)%s — never rebase, never force-push — and %s",
			name, branch, where, route.git("fetch origin", "merge origin/"+branch), push, sync, describe)
	case labelDiverged:
		if gh.url == "" || gh.branch == "" {
			return fmt.Sprintf("%s on %q cannot merge: its branch on GitHub holds commits Mate did not put there, and HQ names no GitHub branch to fetch them from — tell the person it merges once that branch holds only what Mate published, or that they can drop it",
				name, branch)
		}
		ref := "refs/remotes/github/" + gh.branch
		return fmt.Sprintf("%s on %q cannot merge: its branch on GitHub (%q) holds commits Mate did not put there. Bring them into a new revision %s: fetch that branch by GitHub's address, which zcp answers with a read token, and merge it in (%s), resolve any conflicts so the branch keeps what both sides should, check it works, commit and push it (%s)%s — never rebase, never force-push, and never push to GitHub: once the person accepts the new revision HQ moves GitHub's branch onto it — and %s",
			name, branch, gh.branch, where, route.git("fetch "+gh.url+" +refs/heads/"+gh.branch+":"+ref, "merge "+ref), push, sync, describe)
	}
	return fmt.Sprintf("%s on %q is ready to hand over once its latest push is verified (%s)",
		name, branch, workflow.HandoverCall("", branch, ""))
}

// gitHubBranch is where a change's branch is on GitHub: the repository of
// the change it is in, that repository's GitHub address and the branch's name
// there, url and branch "" while the Mate's state names none.
type gitHubBranch struct{ repo, url, branch string }

// gitHubBranchOf is change s's branch on GitHub as state names it, in the
// repository whose GitHub branch diverged, else in repo: the GitHub
// repository HQ mirrors it to and the branch HQ published s on there.
func gitHubBranchOf(state hq.MateState, s hq.MateChange, repo string) gitHubBranch {
	gh := gitHubBranch{repo: repo}
	for _, in := range s.Repos {
		if in.MirrorDivergedSince != "" {
			gh.repo = in.Repo
			break
		}
	}
	if r, err := state.Repo(gh.repo); err == nil && r != nil && r.Origin != nil && r.Origin.Mode == hq.OriginOnGitHub {
		gh.url = r.Origin.URL
	}
	if in, ok := s.In(gh.repo); ok {
		gh.branch = in.GitHubBranch
	}
	return gh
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
// that would switch its branch (repoRoute.readingCopy). changes is the ledger
// as listed before state was read (readAfterLedger).
func hqChangesPass(ctx context.Context, stateDir string, state hq.MateState, changes []workflow.HQChange, atStart bool, read copyReader) []string {
	appID, err := state.App()
	if err != nil || appID == nil {
		return nil
	}
	app := *appID
	var lines []string
	for _, c := range changes {
		if c.AppID != app {
			if forgot, _ := workflow.ForgetHQChange(stateDir, c.AppID, c.Number); forgot {
				lines = append(lines, fmt.Sprintf("#%d stays in the application it was opened in: HQ holds this Mate in another now", c.Number))
			}
		}
	}
	// A change touching several repositories takes its turn once, in the
	// first of them the pass reaches.
	passed := map[int]bool{}
	for _, repo := range hqChangeRepos(stateDir, app, changes) {
		route := repoDevHost(stateDir, app, repo).readingCopy(read, repo)
		var said []string
		for _, c := range changesIn(changes, app, repo) {
			if passed[c.Number] {
				continue
			}
			passed[c.Number] = true
			if line := passChange(ctx, stateDir, c, state, repo, route); line != "" {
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
			// Unread, the pass names what was not read instead.
			if open, err := openChangesOf(state, app, repo); err == nil {
				if words := openChangesWords(open, route, time.Now(), &state); words != "" {
					said = append(said, words)
				}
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
// it. route is where repo's git runs, repo one of c's.
func passChange(ctx context.Context, stateDir string, c workflow.HQChange, state hq.MateState, repo string, route repoRoute) string {
	release, err := workflow.HoldHQChange(ctx, stateDir, c.AppID, c.Number, workflow.HQChangeHeldByPass)
	if err != nil {
		return ""
	}
	defer release()
	current, found, err := workflow.ReadHQChange(stateDir, c.AppID, c.Number)
	if err != nil || !found {
		return ""
	}
	c = current
	if line := learnChangeLanding(stateDir, c, state, repo, route); line != "" {
		return line
	}
	outcome, s := outcomeOf(state, c)
	if outcome != changeStillOpen {
		return ""
	}
	gh := gitHubBranchOf(state, *s, repo)
	if gh.repo != repo && changeStandingLabel(s.Standing.Change) == labelDiverged {
		route = repoDevHost(stateDir, c.AppID, gh.repo)
	}
	words, now := hqChangeStanding(c, *s, route, leasesOnBranch(stateDir, c.AppID, s.RepoNames(), c.Branch), gh)
	if c.Told == nil || *c.Told != now {
		_ = workflow.UpsertHQChange(stateDir, c.AppID, c.Number, func(kept *workflow.HQChange, existed bool) error {
			if !existed {
				return workflow.ErrSkipWrite
			}
			kept.Told = &now
			return nil
		})
	}
	return words
}

// openChangesOf is every open change state names touching appID's repo, by number,
// with its standing now — one this zcp never recorded too (opened by another
// zcp, or naming no branch), since each counts toward the open changes HQ
// keeps a Mate there — a handed one marked handed, which new work never goes
// onto. state is of appID's application; an error when its changes touching
// repo were not read.
func openChangesOf(state hq.MateState, appID, repo string) ([]workflow.HQChange, error) {
	changes, err := state.Changes(repo)
	if err != nil {
		return nil, err
	}
	var open []workflow.HQChange
	for _, s := range changes {
		if !hq.ChangeIsOpen(s.State) {
			continue
		}
		c := workflow.HQChange{AppID: appID, Repos: s.RepoNames(), Number: s.Number, Branch: s.Branch}
		if s.Handed {
			c.Source = workflow.HQChangeFromHanded
		}
		open = append(open, c)
	}
	slices.SortFunc(open, func(a, b workflow.HQChange) int { return a.Number - b.Number })
	return open, nil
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
	return fmt.Sprintf("HQ has %s open. Keep ongoing work on its own branch (%s). Follow your instructions' \"What one change holds\" when adding work to an open branch. For separate work, open a draft on a branch of its own, %s",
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
			for _, repo := range c.Repos {
				add(repo)
			}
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
// paces it too. ledger is the ledger as listed before the read
// (readAfterLedger).
func trackedSelf(hqc hq.Client, stateDir string) (self func() hq.MateRead, read func() bool, ledger func() []workflow.HQChange) {
	lazy, ledger := readAfterLedger(stateDir, func() hq.MateRead {
		return hqc.ReadMate(hq.MatePartApp, hq.MatePartRepos, hq.MatePartChanges, hq.MatePartProblems)
	})
	asked := false
	return func() hq.MateRead {
		asked = true
		return lazy()
	}, func() bool { return asked }, ledger
}

// readAfterLedger reads the Mate's state once, on its first ask, and lists
// the ledger just before HQ is asked (ledger, which asks the read if nothing
// did yet). What the read says became of a change is judged only for the
// changes ledger lists: one recorded after HQ answered (an open another call
// made meanwhile) is newer than the read, which would call it no longer open.
func readAfterLedger(stateDir string, ask func() hq.MateRead) (self func() hq.MateRead, ledger func() []workflow.HQChange) {
	var listed []workflow.HQChange
	self = lazySelf(func() hq.MateRead {
		listed = hqChanges(stateDir)
		return ask()
	})
	return self, func() []workflow.HQChange {
		self()
		return listed
	}
}
