package tools

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// Status and lease guidance combine HQ's standing with the Mate's local
// change and lease records.

// changeOldAfter is how long a change no lease holds may go untouched in HQ
// before status labels it old. A label only: nothing closes or releases on
// idleness without a person.
const changeOldAfter = 72 * time.Hour

// changeLabels uses the current branch read or write answer.
func changeLabels(change hq.Change) []string {
	var version int
	if change.AcceptedVersion != nil {
		version = change.AcceptedVersion.Number
	}
	verdicts := make([]string, 0, len(change.Repos))
	for _, in := range change.Repos {
		if in.PullRequest != nil {
			verdicts = append(verdicts, in.PullRequest.Checks)
		}
	}
	return workflow.ChangeStandingLabels(change.Standing, version, hq.ChecksVerdict(verdicts...), change.Next, change.AuthorUserID)
}

// mateChangeLabels are the labels of change as the Mate's state holds it.
func mateChangeLabels(change hq.MateChange) []string {
	return workflow.ChangeStandingLabels(change.Standing, change.AcceptedVersion, mateChangeChecks(change), change.Next, change.AuthorUserID)
}

// gitHubSentLabels name the pull request of each done send of change
// (docs/spec-mate.md §5.12) and the commit it sent.
func gitHubSentLabels(change hq.MateChange) []string {
	var labels []string
	for _, sent := range change.GitHubSends {
		if sent.State == hq.GitHubSendDone && sent.PullRequest != nil {
			labels = append(labels, fmt.Sprintf("%s sent to GitHub once: %s", shortCommit(sent.Head), sent.PullRequest.URL))
		}
	}
	return labels
}

// mateChangeChecks is the checks verdict of a change in the Mate's state
// across the repositories it touches (hq.ChecksVerdict).
func mateChangeChecks(c hq.MateChange) string {
	verdicts := make([]string, 0, len(c.Repos))
	for _, in := range c.Repos {
		verdicts = append(verdicts, in.Checks)
	}
	return hq.ChecksVerdict(verdicts...)
}

// changeReposWords names the repositories a change touches where it touches
// several, as status names them (workflow.HQChangeLine.Across).
func changeReposWords(repos []string) string {
	return workflow.HQChangeLine{Repos: repos}.Across()
}

// reposList names repositories in a sentence: "app", "app and api", "app,
// api and worker".
func reposList(repos []string) string {
	if len(repos) < 2 {
		return strings.Join(repos, "")
	}
	return strings.Join(repos[:len(repos)-1], ", ") + " and " + repos[len(repos)-1]
}

// hqLeaseBranch is a lease of an HQ repository: its alias, and the
// repository and branch it holds.
type hqLeaseBranch struct {
	alias, appID, repo, branch string
	// named is the repository a release of the branch names, set only while
	// zcp holds the branch in several.
	named string
	// backing: the branch only backs a crew's own, so HQ is not told of it.
	backing bool
}

// releaseCall is the call that releases the lease's branch in its repository.
func (l hqLeaseBranch) releaseCall() string {
	return ops.LeaseReleaseBranchCall(l.branch, l.named)
}

// hqLeaseBranches lists held leases with a recorded HQ repository, by alias.
func hqLeaseBranches(stateDir string) []hqLeaseBranch {
	leases, _ := ops.LeaseBranches(stateDir)
	var out []hqLeaseBranch
	for _, l := range leases {
		ref, placed := copyRepo(nil, &l)
		if !placed {
			continue
		}
		held := hqLeaseBranch{alias: l.Alias, appID: ref.AppID, repo: ref.Repo, branch: l.Branch,
			backing: l.Crew != ""}
		if slices.ContainsFunc(leases, func(other ops.LeaseTargetInfo) bool {
			return !other.MateHeld && other.Branch == l.Branch && !topology.SameRepoURL(other.Repo, l.Repo)
		}) {
			held.named = l.Repo
		}
		out = append(out, held)
	}
	return out
}

// releaseCalls is the calls that release held, one for each repository.
func releaseCalls(held []hqLeaseBranch) string {
	var calls []string
	for _, l := range held {
		if call := l.releaseCall(); !slices.Contains(calls, call) {
			calls = append(calls, call)
		}
	}
	return "`" + strings.Join(calls, "` and `") + "`"
}

// mateChangesRead is one call's read of the Mate's changes in HQ, asked at
// most once however many of the call's readers ask (lazySelf).
func mateChangesRead(rt runtime.Info) func() hq.MateRead {
	return mateStatusRead(rt, false)
}

// mateWhereRead is a turn's where read of the Mate's state: the changes and
// repositories, HQ's answer for each branch the Mate reported, and the app part, which names the Stage the Mate's project is
// when it lives in one.
func mateWhereRead(rt runtime.Info) func() hq.MateRead {
	return lazySelf(func() hq.MateRead {
		return hqIdentity(rt).ReadMate(hq.MatePartChanges, hq.MatePartRepos, hq.MatePartApp, hq.MatePartInventoryBranches)
	})
}

// mateStatusRead is one call's read of what statusHQChanges reports: the
// repositories and changes, HQ's answer for each branch the Mate reported and,
// with includeProblems, the problems; asked at most once (lazySelf).
func mateStatusRead(rt runtime.Info, includeProblems bool) func() hq.MateRead {
	// The repositories name each one's GitHub origin, which the words of a
	// change whose branch there diverged need (askedWords).
	parts := []hq.MatePart{hq.MatePartChanges, hq.MatePartRepos, hq.MatePartInventoryBranches}
	if includeProblems {
		parts = append(parts, hq.MatePartProblems)
	}
	return lazySelf(func() hq.MateRead { return hqIdentity(rt).ReadMate(parts...) })
}

// statusHQChanges reads changes and findings from one state, read asks for it
// (mateStatusRead with the same includeProblems). Unread entries leave the
// ledger intact and are named alongside the entries that decoded.
func statusHQChanges(rt runtime.Info, stateDir string, now time.Time, ask func() hq.MateRead, includeProblems bool) (changes []workflow.HQRepoChanges, asLastRead bool, problems []workflow.HQProblem, standing string, state *hq.MateState) {
	local, leases, waiting := hqChanges(stateDir), hqLeaseBranches(stateDir), workflow.ListHQWaitingOpens(stateDir)
	if !rt.MateEnabled {
		kept := hqChangesStatus(local, leases, waiting, now, nil)
		return kept, len(kept) > 0, nil, "", nil
	}
	read := ask()
	heard, err := read.State()
	standing = read.Standing()
	if err != nil {
		return hqChangesStatus(local, leases, waiting, now, nil), true, nil, standing, nil
	}
	if _, err := read.App(); err != nil {
		standing = joinNext(standing, err.Error()+".")
	}
	if err := read.ChangeReadError(""); err != nil {
		standing = joinNext(standing, err.Error())
	}
	if includeProblems {
		var err error
		if problems, err = hqStateProblems(read); err != nil {
			standing = joinNext(standing, err.Error()+".")
		}
	}
	changes = hqChangesStatus(local, leases, waiting, now, &heard)
	return changes, false, problems, standing, &heard
}

// A branch read can already show a different move at the same head.
func observedChangeStep(state hq.MateState, change hq.MateChange, repo, branch string, copies []workflow.WhereCopy) workflow.EditStep {
	step := openChangeStep(state, change, repo, branch)
	for _, copy := range copies {
		if copy.Step == nil || !copy.Step.OfChange() || copy.Step.Number != change.Number || copy.Step.Branch != branch {
			continue
		}
		if copy.Step.ReportsReason() || step.ReportsReason() {
			return *copy.Step
		}
	}
	return step
}

// askedWords is the step of each open change in changes HQ waits on the agent
// for (workflow.EditStep.Asks), on every read while it stands, not only once
// as the pass says it (hqChangeStanding): the pass runs at develop's start,
// and the person asks for that work turns later, in a turn that starts with a
// lease, not develop. facts are the working copies the answer read, and
// answer its words so far: a step a copy's line says already is not repeated,
// and one of a copy another conversation holds is that conversation's.
func askedWords(stateDir string, state *hq.MateState, changes []workflow.HQRepoChanges, facts workflow.WhereFacts, answer string) []string {
	if state == nil {
		return nil
	}
	appID, err := state.App()
	if err != nil || appID == nil {
		return nil
	}
	said := map[int]bool{}
	var words []string
	for _, repo := range changes {
		for _, line := range repo.Changes {
			if !line.Open || said[line.Number] {
				continue
			}
			s, err := state.ChangeOn(repo.Repo, line.Branch)
			if err != nil || s == nil || s.Number != line.Number {
				continue
			}
			said[line.Number] = true
			step := observedChangeStep(*state, *s, repo.Repo, line.Branch, facts.Copies)
			if !step.Asks() || facts.HeldByOthers(step) {
				continue
			}
			step = placedOpenStep(stateDir, *appID, step, facts.Copies, func(in string) repoRoute { return repoDevHost(stateDir, *appID, in) })
			if w := step.Words(); !strings.Contains(answer, w) {
				words = append(words, w)
			}
		}
	}
	return words
}

// withAsks is standing with askedWords' lines after it.
func withAsks(standing string, asks []string) string {
	return strings.TrimPrefix(strings.Join(append([]string{standing}, asks...), "\n"), "\n")
}

// hqStateProblems forwards every HQ finding from the Mate's state HQ answered.
// The same finding can occur at app, change and validation level; render an
// identical finding once, without choosing a verdict or dropping distinct ones.
// Findings that wait for this Mate come first, each group in HQ's order.
// The error is HQ's findings unread; a change unread adds none of its
// own, and its read error is the caller's to say (MateRead.ChangeReadError).
func hqStateProblems(read hq.MateRead) ([]workflow.HQProblem, error) {
	var changes []hq.MateChange
	if state, err := read.State(); err == nil {
		changes, _ = state.ChangesRead()
	}
	var mine, others []workflow.HQProblem
	add := func(findings []hq.Problem) {
		for _, finding := range findings {
			known := func(p workflow.HQProblem) bool { return reflect.DeepEqual(p.Problem, finding) }
			switch {
			case slices.ContainsFunc(mine, known) || slices.ContainsFunc(others, known):
			case waitsForMate(finding, changes):
				mine = append(mine, workflow.HQProblem{Problem: finding, MatesTurn: true})
			default:
				others = append(others, workflow.HQProblem{Problem: finding})
			}
		}
	}
	findings, err := read.Problems()
	if err == nil {
		add(findings)
	}
	for _, change := range changes {
		add(change.Problems)
		if change.RecipeValidation != nil {
			add(change.RecipeValidation.Problems)
		}
	}
	return append(mine, others...), err
}

// HQ sends application findings to every Mate but lists only this Mate's changes.
// An unnumbered author finding outside deployments concerns main, which any Mate can correct.
func waitsForMate(finding hq.Problem, changes []hq.MateChange) bool {
	switch finding.Next.Actor {
	case "application-mate":
		return true
	case "author":
		deploy := strings.HasPrefix(finding.Where.OperationID, "deploy:")
		if finding.Where.Change <= 0 {
			return !deploy && finding.Where.Change == 0
		}
		return slices.ContainsFunc(changes, func(c hq.MateChange) bool {
			return c.Number == finding.Where.Change && (hq.ChangeIsOpen(c.State) || deploy && c.State == hq.ChangeMerged)
		})
	default:
		return false
	}
}

// withStateChanges adds to the ledger's changes the open ones state names,
// with every repository each touches; the ledger's as they are while state
// is nil, or its application or list of changes was not read. An entry that
// was not read is named by status beside them (statusHQChanges).
func withStateChanges(changes []workflow.HQChange, state *hq.MateState) []workflow.HQChange {
	if state == nil {
		return changes
	}
	appID, err := state.App()
	if err != nil || appID == nil {
		return changes
	}
	all, err := state.ChangesRead()
	if all == nil && err != nil {
		return changes
	}
	changes = slices.Clone(changes)
	app := *appID
	for _, c := range all {
		if !hq.ChangeIsOpen(c.State) {
			continue
		}
		i := slices.IndexFunc(changes, func(kept workflow.HQChange) bool { return kept.AppID == app && kept.Number == c.Number })
		if i < 0 {
			changes = append(changes, workflow.HQChange{AppID: app, Repos: c.RepoNames(), Number: c.Number, Branch: c.Branch})
			continue
		}
		// The state names every repository the change touches; the
		// ledger only those this zcp learned.
		for _, repo := range c.RepoNames() {
			if !changes[i].Touches(repo) {
				changes[i].Repos = append(slices.Clone(changes[i].Repos), repo)
			}
		}
	}
	return changes
}

// hqChangesStatus joins the open changes in HQ's answer to the Mate's state
// and the ledger with local
// leases and the branches waiting to open. A waiting branch that has a change
// listed already is that change's.
func hqChangesStatus(changes []workflow.HQChange, leases []hqLeaseBranch, waiting []workflow.HQWaitingOpen, now time.Time, state *hq.MateState) []workflow.HQRepoChanges {
	changes = slices.DeleteFunc(slices.Clone(withStateChanges(changes, state)), func(c workflow.HQChange) bool {
		return settledOffMain(state, c, slices.ContainsFunc(leases, func(l hqLeaseBranch) bool {
			return l.appID == c.AppID && l.branch == c.Branch && c.Touches(l.repo)
		}))
	})
	type repoKey struct{ appID, repo string }
	var keys []repoKey
	add := func(k repoKey) {
		if !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	for _, c := range changes {
		for _, repo := range c.Repos {
			add(repoKey{c.AppID, repo})
		}
	}
	for _, l := range leases {
		if l.branch != hqBase {
			add(repoKey{l.appID, l.repo})
		}
	}
	for _, w := range waiting {
		add(repoKey{w.AppID, w.Repo})
	}
	slices.SortFunc(keys, func(a, b repoKey) int { return cmp.Or(cmp.Compare(a.repo, b.repo), cmp.Compare(a.appID, b.appID)) })
	held := func(k repoKey, branch string) []string {
		var aliases []string
		for _, l := range leases {
			if l.appID == k.appID && l.repo == k.repo && l.branch == branch {
				aliases = append(aliases, l.alias)
			}
		}
		return aliases
	}
	out := make([]workflow.HQRepoChanges, 0, len(keys))
	for _, k := range keys {
		repo := workflow.HQRepoChanges{Repo: k.repo}
		var branches []string
		for _, c := range changesIn(changes, k.appID, k.repo) {
			line, told, _ := changeLineNow(c, state)
			line.Leases = held(k, c.Branch)
			if len(c.Repos) > 1 {
				line.Repos = c.Repos
			}
			if updated := changeUpdatedWords(told, now); updated != "" {
				line.Ages = append(line.Ages, updated)
			}
			if age := changeAge(told, now); told != nil && len(line.Leases) == 0 && age >= changeOldAfter {
				line.Ages = append(line.Ages, fmt.Sprintf("no lease holds it, untouched in HQ for %d days", int(age/(24*time.Hour))))
			}
			line.Labels = append(line.Labels, line.Ages...)
			repo.Changes = append(repo.Changes, line)
			branches = append(branches, c.Branch)
		}
		for _, w := range waiting {
			if w.AppID == k.appID && w.Repo == k.repo && !slices.Contains(branches, w.Branch) {
				repo.Waiting = append(repo.Waiting, workflow.HQWaitingLine{Branch: w.Branch, Title: w.Title})
				branches = append(branches, w.Branch)
			}
		}
		for _, l := range leases {
			if l.appID != k.appID || l.repo != k.repo || l.branch == hqBase || slices.Contains(branches, l.branch) {
				continue
			}
			branches = append(branches, l.branch)
			if landed := landedOn(state, k.appID, k.repo, l.branch); landed != nil {
				landed.Leases = held(k, l.branch)
				repo.Changes = append(repo.Changes, *landed)
				continue
			}
			if joins := joinableOn(state, k.appID, k.repo, l.branch); joins != nil {
				joins.Leases = held(k, l.branch)
				repo.Changes = append(repo.Changes, *joins)
				continue
			}
			repo.Branches = append(repo.Branches, workflow.HQBranchLine{Branch: l.branch, Leases: held(k, l.branch), Standing: settledBranchWords(state, l, true)})
		}
		out = append(out, repo)
	}
	return out
}

// changeLineNow reports the current HQ standing when HQ's answer has it and
// keeps the local identity when that standing is unknown.
func changeLineNow(c workflow.HQChange, state *hq.MateState) (workflow.HQChangeLine, *workflow.HQChangeTold, string) {
	line := workflow.HQChangeLine{Number: c.Number, Branch: c.Branch}
	name := changeName(c.Number, nil, false)
	if !heardIn(state, c.AppID) {
		return line, nil, name
	}
	outcome, change := outcomeOf(*state, c)
	if change == nil {
		return line, nil, name
	}
	line.Labels = append(mateChangeLabels(*change), gitHubSentLabels(*change)...)
	line.Open = hq.ChangeIsOpen(change.State)
	if line.Open {
		told := standingOf(*change)
		return line, &told, mateChangeName(*change)
	}
	line.Merged = outcome == changeMerged
	line.LandedWith = change.CarriedBy()
	return line, nil, mateChangeName(*change)
}

// settledOffMain says that c, a change the ledger keeps, is told by its
// branch (settledBranchWords) and not by a line of its own: state (nil:
// unread), which lists every open change, no longer lists it, or names it
// closed while a lease holds its branch (leased).
func settledOffMain(state *hq.MateState, c workflow.HQChange, leased bool) bool {
	if !heardIn(state, c.AppID) {
		return false
	}
	outcome, _ := outcomeOf(*state, c)
	return outcome == changeUnlisted || outcome == changeClosed && leased
}

// settledBranchWords says what became of the last change on branch l, which has
// no open one, and what to do: release its leases where any are held. It is ""
// while state is not heard. Past the settled changes the list keeps, HQ's
// answer for the branch decides; its "closed" is also a change another one's
// landing carried.
func settledBranchWords(state *hq.MateState, l hqLeaseBranch, held bool) string {
	if !heardIn(state, l.appID) {
		return ""
	}
	change, err := state.ChangeOn(l.repo, l.branch)
	if err != nil {
		return "change not read"
	}
	name, last, release := "its change", "", ""
	if change != nil {
		name, last = fmt.Sprintf("change #%d", change.Number), change.State
	} else if answer, err := state.InventoryBranch(l.repo, l.branch); err != nil {
		return "no open change, and whether an earlier one merged was not read from HQ"
	} else if answer != nil {
		last = answer.State
	}
	if held {
		release = fmt.Sprintf("release its leases (`%s`), or ", l.releaseCall())
	}
	if last == "" && l.backing {
		last = hq.InventoryBranchUnknown
	}
	switch last {
	case hq.InventoryBranchUnknown:
		return "no change yet"
	case hq.ChangeMerged:
		return fmt.Sprintf("%s merged — %sstart new work from %s", name, release, hqBase)
	case hq.ChangeClosed:
		return fmt.Sprintf("%s closed — %sopen-change opens a new one with the work %s lacks", name, release, hqBase)
	case "":
		return "no open change, and HQ has not said yet whether an earlier one merged"
	default:
		return name + " " + last
	}
}

// landedOn is the change on branch of appID's repo whose work is on main, as
// state (nil: unread) names it — the newest of the Mate's changes on that
// branch, when merged or landed with another change (hq.MateChange.OnMain);
// nil for none, or a newer one whose work is not there. A lease on that
// branch holds work main has: that is said, never "no change yet", which
// invites a new change on it.
func landedOn(state *hq.MateState, appID, repo, branch string) *workflow.HQChangeLine {
	if !heardIn(state, appID) {
		return nil
	}
	c, err := state.ChangeOn(repo, branch)
	if err != nil || c == nil || !c.OnMain() {
		return nil
	}
	return landedLine(*c, branch)
}

// landedLine is change, whose work is on main, as its line on branch says it.
func landedLine(change hq.MateChange, branch string) *workflow.HQChangeLine {
	return &workflow.HQChangeLine{Number: change.Number, Branch: branch, Merged: change.State == hq.ChangeMerged, LandedWith: change.CarriedBy(),
		Labels: mateChangeLabels(change)}
}

// joinableOn is the open change on branch that does not touch appID's repo
// yet, as state (nil: unread) names it: a branch names one open change in
// the application, so an open from repo's lease on it joins that change.
// Nil for none.
func joinableOn(state *hq.MateState, appID, repo, branch string) *workflow.HQChangeLine {
	if !heardIn(state, appID) {
		return nil
	}
	c, err := state.ChangeOn("", branch)
	if err != nil || c == nil || !hq.ChangeIsOpen(c.State) || c.Touches(repo) {
		return nil
	}
	return &workflow.HQChangeLine{Number: c.Number, Branch: branch, Open: true,
		Labels: []string{fmt.Sprintf("in %s, not yet in %s: open-change from its lease joins it", reposList(c.RepoNames()), repo)}}
}

// changeAge is how long ago HQ last changed a change as last told, 0 when
// unknown.
func changeAge(t *workflow.HQChangeTold, now time.Time) time.Duration {
	if t == nil || t.UpdatedAt == "" {
		return 0
	}
	at, err := time.Parse(time.RFC3339, t.UpdatedAt)
	if err != nil {
		return 0
	}
	return now.Sub(at)
}

// handedToYou labels an open change a person handed this Mate from a Mate
// that is gone: AGENTS.md's "What one change holds" never adds work to it.
const handedToYou = "handed to you"

// openChangeLabels is how develop's start and the refusal past five open
// changes label an open change: handed to this Mate, its standing as told
// (nil: none known), and when HQ last changed it.
func openChangeLabels(handed bool, labels []string, told *workflow.HQChangeTold, now time.Time) []string {
	if handed {
		labels = append(labels, handedToYou)
	}
	if updated := changeUpdatedWords(told, now); updated != "" {
		labels = append(labels, updated)
	}
	return labels
}

// changeUpdatedWords says how long ago HQ last changed a change as told — in
// minutes under an hour, hours under two days, days after; "" when HQ sent no
// time.
func changeUpdatedWords(told *workflow.HQChangeTold, now time.Time) string {
	if told == nil || told.UpdatedAt == "" {
		return ""
	}
	at, err := time.Parse(time.RFC3339, told.UpdatedAt)
	if err != nil {
		return ""
	}
	age := now.Sub(at)
	switch {
	case age < time.Hour:
		return fmt.Sprintf("updated %d min ago", max(int(age/time.Minute), 1))
	case age < 48*time.Hour:
		return fmt.Sprintf("updated %d h ago", int(age/time.Hour))
	}
	return fmt.Sprintf("updated %d d ago", int(age/(24*time.Hour)))
}

// leaseGroupChanges is what zerops_lease status says of each lease group's
// change among views: per repository and branch, once however many leases
// the group has, the change the ledger keeps on it with its standing, a change
// merged on it or landed with another — release its leases, or start new work
// from main — or that
// the branch has none yet; "" when no lease of an HQ repository is among
// them. read (nil: none) reads the Mate's state once, only when there is a
// group to name; its standing now is said then, the ledger's as last read
// when it answers nil.
func leaseGroupChanges(stateDir string, views []ops.LeaseView, read func() hq.MateRead) string {
	leases := hqLeaseBranches(stateDir)
	var groups []hqLeaseBranch
	for _, v := range views {
		i := slices.IndexFunc(leases, func(l hqLeaseBranch) bool { return l.alias == v.Alias })
		if i < 0 || leases[i].branch == hqBase {
			continue
		}
		l := leases[i]
		if !slices.ContainsFunc(groups, func(g hqLeaseBranch) bool { return g.appID == l.appID && g.repo == l.repo && g.branch == l.branch }) {
			groups = append(groups, l)
		}
	}
	if len(groups) == 0 {
		return ""
	}
	var state *hq.MateState
	var standing string
	if read != nil {
		got := read()
		standing = got.Standing()
		if heard, err := got.State(); err == nil {
			state = &heard
			for _, group := range groups {
				if _, err := got.ChangeOn(group.repo, group.branch); err != nil {
					standing = joinNext(standing, err.Error())
					break
				}
			}
		}
	}
	changes := hqChanges(stateDir)
	named := make([]string, 0, len(groups))
	for _, g := range groups {
		named = append(named, "group "+g.repo+"@"+g.branch+": "+groupChangeWords(changes, leases, state, g))
	}
	prefix := "Work in HQ by branch: "
	if state == nil {
		prefix = "Work in HQ by branch, as last read: "
	}
	return joinNext(prefix+strings.Join(named, "; ")+".", standing)
}

// groupChangeWords is what lease status says of the change on group g's
// branch: the ledger's, with its standing as state (nil: unread) names it or
// as told — HQ's own merge commit at its head said as the pass says it, with
// the fast-forward in each of the group's leases; one whose work is on main
// there, merged or landed with another change, by the ledger or by state; or
// none yet. leases are every HQ lease zcp holds.
func groupChangeWords(changes []workflow.HQChange, leases []hqLeaseBranch, state *hq.MateState, g hqLeaseBranch) string {
	words, landed, open := groupChange(changes, state, g, true)
	if landed == nil {
		if open != nil && open.Told != nil {
			for _, push := range open.Told.CorePushes {
				if push.Repo == g.repo {
					words += " — " + corePushWords(open.Number, []workflow.HQCorePush{push}, g.branch, func(string) corePlace {
						return corePlace{route: repoRoute{}.inLease(g.alias), leases: groupAliases(leases, g)}
					}, false)
				}
			}
		}
		return words
	}
	which := "this lease"
	if len(groupAliases(leases, g)) > 1 {
		which = "these leases"
	}
	return fmt.Sprintf("change #%d %s — release %s (`%s`), or start new work from %s", landed.Number, landedSaid(*landed), which, g.releaseCall(), hqBase)
}

// landedSaid is what a sentence says became of a change whose work is on
// main, after its number: "merged", or "was merged as part of #N" for one
// another change's landing carried.
func landedSaid(line workflow.HQChangeLine) string {
	if line.LandedWith > 0 {
		return "was " + line.Landing()
	}
	return line.Landing()
}

// groupChange is the change on group g's branch, whose leases are held or
// just released: words for the ledger's open one, with its standing as state
// (nil: unread) names it or as told, or settledBranchWords; landed is the one whose work is on main there, merged or
// landed with another change, by the ledger or by state (nil: none), which
// words then do not name. open is the ledger's open change words name, its
// Told the standing they name it with; nil for none.
func groupChange(changes []workflow.HQChange, state *hq.MateState, g hqLeaseBranch, held bool) (words string, landed *workflow.HQChangeLine, open *workflow.HQChange) {
	words, landed = "change not read", landedOn(state, g.appID, g.repo, g.branch)
	if heardIn(state, g.appID) {
		if change, err := state.ChangeOn(g.repo, g.branch); err == nil {
			switch {
			case change == nil:
				words = settledBranchWords(state, g, held)
				// A branch names one open change in the application: one
				// opened from another repository's lease is the group's,
				// and an open from this lease joins it.
				if other, err := state.ChangeOn("", g.branch); err == nil && other != nil && hq.ChangeIsOpen(other.State) {
					words = fmt.Sprintf("%s in %s, not yet in %s: open-change from this lease joins it", mateChangeName(*other), reposList(other.RepoNames()), g.repo)
				}
			case hq.ChangeIsOpen(change.State):
				words = mateChangeName(*change) + changeReposWords(change.RepoNames())
			default:
				words = settledBranchWords(state, g, held)
			}
		}
	}
	for _, c := range changesIn(changes, g.appID, g.repo) {
		if c.Branch != g.branch || settledOffMain(state, c, true) {
			continue
		}
		line, told, name := changeLineNow(c, state)
		if line.Landing() != "" {
			landed, open = &line, nil
			continue
		}
		landed, words = nil, name+changeReposWords(c.Repos)
		if len(line.Labels) > 0 {
			words += " (" + strings.Join(line.Labels, " · ") + ")"
		}
		named := c
		named.Told = told
		open = &named
	}
	return words, landed, open
}

// groupAliases are the aliases of group g's leases among leases.
func groupAliases(leases []hqLeaseBranch, g hqLeaseBranch) []string {
	var out []string
	for _, l := range leases {
		if l.appID == g.appID && l.repo == g.repo && l.branch == g.branch {
			out = append(out, l.alias)
		}
	}
	return out
}

// leaseReleaseChanges is what a lease release's result says of the change on
// each released lease's branch (released: the release's views, whose records
// are gone), as lease status says it (leaseGroupChanges): once per repository
// and branch, read through read (nil: none) once, only when a lease of an HQ
// repository off main is among them — the ledger's as last read when it
// answers nil. A change merged or landed with another names the branch's
// leases still held, with the branch release; "" when no released lease is
// of an HQ repository.
func leaseReleaseChanges(stateDir string, released []ops.LeaseView, read func() hq.MateRead) string {
	var groups []hqLeaseBranch
	for _, v := range released {
		branch := cmp.Or(v.Branch, hqBase)
		if v.HQ == nil || branch == hqBase {
			continue
		}
		g := hqLeaseBranch{appID: v.HQ.AppID, repo: v.HQ.Repo, branch: branch}
		if !slices.Contains(groups, g) {
			groups = append(groups, g)
		}
	}
	if len(groups) == 0 {
		return ""
	}
	var state *hq.MateState
	var standing string
	if read != nil {
		got := read()
		standing = got.Standing()
		if heard, err := got.State(); err == nil {
			state = &heard
			for _, group := range groups {
				if _, err := got.ChangeOn(group.repo, group.branch); err != nil {
					standing = joinNext(standing, err.Error())
					break
				}
			}
		}
	}
	changes, leases := hqChanges(stateDir), hqLeaseBranches(stateDir)
	named := make([]string, 0, len(groups))
	for _, g := range groups {
		if i := slices.IndexFunc(leases, func(l hqLeaseBranch) bool { return l.appID == g.appID && l.repo == g.repo && l.branch == g.branch }); i >= 0 {
			g = leases[i]
		}
		words, landed, _ := groupChange(changes, state, g, len(groupAliases(leases, g)) > 0)
		if landed != nil {
			words = fmt.Sprintf("change #%d %s", landed.Number, landedSaid(*landed))
			if held := groupAliases(leases, g); len(held) > 0 {
				// Merged work either way: its own squash, or the other change's.
				words += fmt.Sprintf(" — the branch's leases still held (%s) hold merged work: release them (`%s`), or start new work from %s",
					strings.Join(held, ", "), g.releaseCall(), hqBase)
			}
		}
		named = append(named, "group "+g.repo+"@"+g.branch+": "+words)
	}
	prefix := "Work in HQ for the released branch: "
	if len(groups) > 1 {
		prefix = "Work in HQ by released branch: "
	}
	if state == nil {
		prefix = strings.TrimSuffix(prefix, ": ") + ", as last read: "
	}
	return joinNext(prefix+strings.Join(named, "; ")+".", standing)
}

// releaseOpenChangesWords is what the release handoff says of the open
// changes the ledger keeps, per repository: a release takes main as it is,
// so none of them is in it; "" for none. Inside a Mate, with a change to
// name, the Mate's state is read once, bounded, and a change it names merged,
// closed or no longer listed is left out — a merge since the last pass is
// never named as left out. The read writes nothing: the pass still says the
// merge once, with what to do. Unread — outside a Mate, or no state heard —
// the ledger's are named as last read. Where the state read says the
// application limits who merges, who merges them is named as that.
func releaseOpenChangesWords(rt runtime.Info, stateDir string) string {
	kept := hqChanges(stateDir)
	if len(kept) == 0 {
		return ""
	}
	var state *hq.MateState
	var standing string
	if rt.MateEnabled {
		read := hqIdentity(rt).ReadMate(hq.MatePartApp, hq.MatePartChanges)
		standing = read.Standing()
		if heard, err := read.State(); err == nil {
			state = &heard
			if err := read.ChangeReadError(""); err != nil {
				standing = joinNext(standing, err.Error())
			}
		}
	}
	slices.SortStableFunc(kept, func(a, b workflow.HQChange) int { return cmp.Compare(a.Number, b.Number) })
	byRepo := map[string][]string{}
	var repos []string
	for _, c := range kept {
		name := changeName(c.Number, nil, false)
		if heardIn(state, c.AppID) {
			outcome, current := outcomeOf(*state, c)
			if outcome != changeStillOpen && outcome != changeUnknown {
				continue
			}
			if current != nil {
				name = mateChangeName(*current)
			}
		}
		for _, repo := range c.Repos {
			if _, ok := byRepo[repo]; !ok {
				repos = append(repos, repo)
			}
			byRepo[repo] = append(byRepo[repo], name)
		}
	}
	if len(repos) == 0 {
		return ""
	}
	slices.Sort(repos)
	named := make([]string, 0, len(repos))
	for _, repo := range repos {
		named = append(named, repo+" "+changeNamesWords(byRepo[repo]))
	}
	asLastRead := ""
	if state == nil {
		asLastRead = " (as last read)"
	}
	return joinNext("A release takes main as it is and leaves out work still open in "+strings.Join(named, ", and ")+asLastRead+".", standing)
}
