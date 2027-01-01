package workflow

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/topology"
)

// WhereBudgetBytes bounds the text placed in front of a turn's message.
const WhereBudgetBytes = 1024

// mainBranch is the repository's main, the base every change is cut from
// and lands on.
const mainBranch = "main"

// EditUnknown is a step whose inputs were not read.
const EditUnknown = "unknown"

// EditHandedOver is a step whose change is ready at the published head.
const EditHandedOver = "handed over"

// EditAccepting is a step whose draft the author accepted at the published
// head: HQ builds it on the Preview, and nothing of it waits on the agent.
const EditAccepting = "accepting"

// WhereFacts holds the facts read for a turn, including reasons for missed reads.
type WhereFacts struct {
	ReadAt time.Time
	// ProjectUnread is why the project's services were not read, "" when they
	// were. Copies then holds only what zcp's own records name.
	ProjectUnread string
	LeaseAliases  []string
	EditSteps     bool
	Copies        []WhereCopy
	Stages        []WhereStage
	Changes       []WhereChange // open changes without a working copy
	Waiting       []HQWaitingLine
	// Uncopied are the dev pools of which this conversation holds no copy.
	Uncopied []WherePool
	// StandupSince is when the Mate's pooled stand-up that still runs
	// started, "" while none runs.
	StandupSince string
	// OwnStage is the application's Stage this Mate's project is, nil for a
	// Mate in a project of its own or while HQ did not say.
	OwnStage *WhereOwnStage
	// Repos are the application's repositories whose main holds a commit,
	// as HQ named them; nil while HQ did not say.
	Repos []WhereRepo
	// Chief is a Chief's project, which holds no part of the application:
	// its own instructions say what it is, so no bootstrap line is said.
	Chief bool
}

// WhereRepo is an application's repository and the commit its main is at.
type WhereRepo struct {
	Name, Main string
}

// WhereRepoCode is where's line, before any part exists, for repositories
// whose main already holds code: zcp reads it from HQ itself, so the agent
// plans the parts from the code, never by guessing its stack.
func WhereRepoCode(repos []WhereRepo) string {
	named := make([]string, 0, len(repos))
	for _, repo := range repos {
		named = append(named, fmt.Sprintf("%s (main at %s)", repo.Name, ShortEditHead(repo.Main)))
	}
	first := repos[0].Name
	return "The application's repository " + strings.Join(named, ", ") + " already holds code, read from HQ without any dev copy: " +
		"before you plan a part, read it with `zcp repo " + first + "` (its files) and `zcp repo " + first + " <path>…` (a file or a folder), " +
		"and plan the parts from what it holds, never by guessing its stack or asking the person what it is written in."
}

// WhereOwnStage is the Stage a Mate lives in, as HQ names it: its name, the
// branch it deploys and its After merge rule (every-push, manual, or a value
// a later HQ adds, said as read).
type WhereOwnStage struct {
	Name, Source, AfterMerge string
}

// Words say what the Mate's own project is, so it never takes itself for a
// Mate whose application has no Stage. Production is not said here: its
// words are hq_application_has.go's, by what HQ says production is.
func (s WhereOwnStage) Words() string {
	source := cmp.Or(s.Source, mainBranch)
	what := mainBranch
	if source != mainBranch {
		// HQ deploys main of a repository without the branch (mate-hq
		// internal/deploys sourceHeads).
		what = "branch " + source + " (main where a repository has no " + source + ")"
	}
	var rule string
	switch s.AfterMerge {
	case hq.AfterMergeEveryPush:
		rule = "each time it moves"
		if source == mainBranch {
			rule = "after each merge"
		}
	case hq.AfterMergeManual:
		rule = "only when a person updates the Stage"
	default:
		rule = "by its After merge rule " + strconv.Quote(s.AfterMerge)
	}
	return "This project is the application's Stage " + strconv.Quote(s.Name) + ", this Mate in it: HQ deploys " + what + " onto it " + rule +
		". Answer what you are and deploy from this."
}

// WherePool is a part's dev pool.
type WherePool struct {
	Pool, Part string
}

// WhereChange names the step to get a copy of an open change's branch.
type WhereChange struct {
	HQChangeLine
	Step   EditStep
	Unread string
}

// WhereCopy is one lease or non-pool dev half and what its readers found.
type WhereCopy struct {
	Name, Part, Branch string
	Repo               string
	Pool, Path         string
	Task               string
	Lease              bool
	State              string
	Unverified         bool
	PoolDown           string
	Unsaved            *topology.LeaseUnsaved
	Dirty              bool
	WorkUnread         string
	DevServers         []topology.DevServerState
	ServersUnread      string
	HasHQ              bool
	Change             *HQChangeLine
	Step               *EditStep
	BranchRef          *topology.BranchRef
	NothingToHandOver  bool
	// Settled is whether HQ took the copy's work: its change is accepted at
	// the copy's head with no newer Draft, or landed there. zcp then lets the
	// copy go unless it alone holds something.
	Settled      bool
	BaseUnpushed *int
}

// EditCopy is the checkout and branch ref as read for this call.
type EditCopy struct {
	Name   string
	Lease  bool
	Dirty  bool
	Unread string
	Ref    *topology.BranchRef
	// Leased is the lease's branch where Elsewhere, another one, is checked
	// out; both "" where the checkout holds its lease's branch.
	Leased, Elsewhere string
}

// EditStep is the next action and the copy that needs it.
type EditStep struct {
	Action        string
	Copy          string
	Branch        string
	Repo          string
	Reason        string
	Head          string
	Number        int
	ReadyToSwitch bool
	// Subject names the change a step of its standing concerns ("Draft #7"),
	// "" for a step of the copy itself.
	Subject string
	// KeptAccept is a clash of an accepted version, whose repair builds under
	// the person's kept Accept.
	KeptAccept bool
	// Lease is whether Copy is a lease, whose servers sync after a push. In
	// and GitAt name the place and its git where no copy is known.
	Lease     bool
	In, GitAt string
	GitHub    GitHubBranch
}

// HQUnread is why a step stands unknown without HQ's answer.
const HQUnread = "HQ was not read"

// PlanEdit decides the next step from the copies' own reads and HQ's answer.
func PlanEdit(copies []EditCopy, change *EditChange, fresh bool) EditStep {
	if len(copies) == 0 {
		return MissingEditCopyStep("", nil)
	}
	if on := copies[0]; on.Elsewhere != "" {
		return EditStep{Action: editOtherBranch, Copy: on.Name, Branch: on.Leased, Reason: on.Elsewhere}
	}
	if workcopy := copies[0]; workcopy.Unread != "" {
		return EditStep{Action: EditUnknown, Copy: workcopy.Name, Reason: workcopy.Unread}
	} else if workcopy.Ref == nil {
		return EditStep{Action: EditUnknown, Copy: workcopy.Name, Reason: "branch ref was not read"}
	}
	if !fresh {
		return EditStep{Action: EditUnknown, Reason: HQUnread}
	}
	for _, workcopy := range copies {
		if workcopy.Unread == "" && workcopy.Ref != nil && workcopy.Dirty {
			return EditStep{Action: "commit", Copy: workcopy.Name}
		}
	}
	for _, workcopy := range copies {
		if workcopy.Unread != "" || workcopy.Ref == nil {
			continue
		}
		if change != nil && change.PushedByPerson && (workcopy.Ref.HistoryUnknown || workcopy.Ref.Behind > 0) {
			return ChangeStep(*change).inCopy(workcopy)
		}
		if workcopy.Ref.HistoryUnknown {
			return EditStep{Action: "pull then push if needed", Copy: workcopy.Name}
		}
		if workcopy.Ref.Behind > 0 && workcopy.Ref.Ahead > 0 {
			return EditStep{Action: "pull then push", Copy: workcopy.Name}
		}
		if workcopy.Ref.Behind > 0 {
			return EditStep{Action: "pull", Copy: workcopy.Name}
		}
	}
	for _, workcopy := range copies {
		if workcopy.Unread != "" || workcopy.Ref == nil {
			continue
		}
		if !workcopy.Ref.Published || workcopy.Ref.Ahead > 0 {
			return EditStep{Action: "push", Copy: workcopy.Name}
		}
	}
	for _, workcopy := range copies[1:] {
		if workcopy.Unread != "" || workcopy.Ref == nil {
			return EditStep{Action: "read", Copy: workcopy.Name}
		}
	}
	if change == nil {
		return EditStep{Action: "open change with a description", Head: copies[0].Ref.Head}
	}
	if change.Head == "" || change.Head != copies[0].Ref.Head {
		return EditStep{Action: EditUnknown, Reason: "HQ's change head differs from the checkout"}
	}
	// The copy holds a person's push already: what is left is its handover.
	at := *change
	at.PushedByPerson = false
	return ChangeStep(at).inCopy(copies[0])
}

// inCopy is step, done in workcopy.
func (step EditStep) inCopy(workcopy EditCopy) EditStep {
	if step.OfChange() && !step.ReportsReason() {
		step.Copy, step.Lease = workcopy.Name, workcopy.Lease
	}
	return step
}

// RecipeSetupWait is what a recipe change Core holds for a setup waits for,
// as HQ names it: each build whose setup main of its repository lacks (the
// wait in general where HQ names none), that Core lands it by itself once the
// setup is on main, and the open change carrying it where HQ names one.
func RecipeSetupWait(unbuilt []hq.RecipeBuild, carrier int) string {
	waits := "a service its tiers build uses a setup main of its repository does not declare yet"
	if len(unbuilt) > 0 {
		builds := make([]string, 0, len(unbuilt))
		for _, b := range unbuilt {
			builds = append(builds, fmt.Sprintf("%q builds setup %q, which main of %q does not declare yet", b.Host, b.Setup, b.Repo))
		}
		waits = strings.Join(builds, "; ")
	}
	words := waits + ". Core lands it by itself once that setup is on main"
	if carrier > 0 {
		words += fmt.Sprintf(": change #%d carries it, and this one lands once #%d is merged", carrier, carrier)
	}
	return words
}

// OwnBranch is a branch whose work words that move a checkout off it carry
// as the Mate's own rather than another conversation's: the work they bring
// onto the branch they move to, an older zcp's branch they rename onto it,
// or — at Head — a change's branch HQ landed on main at that head. Head ""
// is the branch at any head.
type OwnBranch struct{ Name, Head string }

// MissingEditCopyStep names how to get a copy without moving someone else's
// work: another conversation's uncommitted or unhanded work. A clean
// checkout on another branch than main holds none, and may move, when it is
// on branch itself, on one of own (OwnBranch), or at a head origin's main
// already holds (BaseUnpushed 0); otherwise its handover decides
// (handoverStep).
func MissingEditCopyStep(branch string, classic *WhereCopy, own ...OwnBranch) EditStep {
	if classic == nil {
		return EditStep{Action: "acquire"}
	}
	if classic.WorkUnread != "" {
		return EditStep{Action: EditUnknown, Reason: "checkout " + classic.Name + " branch was not read"}
	}
	branchName := classic.Branch
	if branchName == "" {
		branchName = "(detached)"
	}
	occupied := EditStep{Action: "occupied by " + branchName + ": ask the person"}
	if classic.Dirty {
		return occupied
	}
	if !holdsOnlyOwnWork(classic, branch, own) {
		if step, moves := handoverStep(classic, occupied); !moves {
			return step
		}
	}
	return EditStep{Action: "checkout " + branch, Copy: classic.Name}
}

// holdsOnlyOwnWork is whether classic, clean, is on another branch than main
// that is branch or one of own (at its head when that names one), or at a
// head origin's main holds.
func holdsOnlyOwnWork(classic *WhereCopy, branch string, own []OwnBranch) bool {
	if classic.Branch == "" || classic.Branch == mainBranch {
		return false
	}
	if classic.Branch == branch || (classic.BaseUnpushed != nil && *classic.BaseUnpushed == 0) {
		return true
	}
	for _, o := range own {
		if o.Name == classic.Branch && (o.Head == "" || (classic.BranchRef != nil && classic.BranchRef.Head == o.Head)) {
			return true
		}
	}
	return false
}

// handoverStep is whether classic, a clean checkout whose work may be
// another conversation's, may move: its work handed over, or main with
// nothing beyond origin's main — else the step that keeps it.
func handoverStep(classic *WhereCopy, occupied EditStep) (EditStep, bool) {
	if classic.Step != nil && classic.Step.Action == EditUnknown {
		return *classic.Step, false
	}
	if classic.Branch == "" {
		return EditStep{Action: EditUnknown, Reason: "checkout " + classic.Name + " is not on a branch"}, false
	}
	switch {
	case classic.NothingToHandOver:
		if classic.BaseUnpushed == nil {
			return EditStep{Action: EditUnknown, Reason: "checkout " + classic.Name + " unpushed commits were not read"}, false
		}
		if *classic.BaseUnpushed > 0 {
			return occupied, false
		}
	case classic.Step == nil:
		return EditStep{Action: EditUnknown, Reason: "checkout " + classic.Name + " handover has not been checked"}, false
	case !classic.Step.HandedOver():
		return occupied, false
	}
	return EditStep{}, true
}

// ShortEditHead is the commit identifier shown in edit handover replies.
// HandoverCall is the describe-change call that hands branch over at head
// (the commit pushed, when head is empty), in the copy service when it is
// named: only a handover offers a revision; a call without it is a working
// note that starts nothing. It names the fields of try, because an agent
// fills in what the call it is given names.
func HandoverCall(service, branch, head string) string {
	call := `zerops_workflow action="describe-change" handover=true`
	if service != "" {
		call += fmt.Sprintf(" service=%q", service)
	}
	if branch != "" {
		call += fmt.Sprintf(" branch=%q", branch)
	}
	if head != "" {
		return call + fmt.Sprintf(" expectedHead=%q "+handoverTry+" description=\"…\"", head)
	}
	return call + ` expectedHead=<the commit you pushed> ` + handoverTry + ` description="…"`
}

// handoverTry is how a handover call names the pages the person opens.
const handoverTry = `try=[{setup, path, caption} of each page to open]`

// HandoverAddedCall is HandoverCall for work the person never accepted, added
// to a Draft that is already open.
func HandoverAddedCall(service, branch, head string) string {
	return HandoverCall(service, branch, head) + ` handoverScope="added"`
}

// HandoverRepairCall is HandoverCall for a repair of the change's own work
// (a failed check, a clash with main): the scope that keeps a kept merge
// wish.
func HandoverRepairCall(service, branch, head string) string {
	return HandoverCall(service, branch, head) + ` handoverScope="repair"`
}

func ShortEditHead(head string) string {
	if len(head) > 7 {
		head = head[:7]
	}
	return head
}

// WhereStage is a stage's active version, or the reason it was not read.
type WhereStage struct {
	Hostname, Part, Version, Unread string
	// MainRun is the state the runs value holds for the stage's main run
	// (mate.Run.State), "" when it holds none; MainFailed is a failed main
	// run's newest version's commit; MainAddress is the address main serves
	// at, "" when the runs value holds none.
	MainRun, MainFailed, MainAddress string
}

// whereNoAddress says, once for every main that serves without an address,
// that no person has to switch one on.
const whereNoAddress = "A main without an address gets one from zcp once a merge gives it an HTTP port, unless the part is kept private."

// mainRunWords is a stage line's words for its main run: what serves and
// where, never a bare "running", which an agent read as a build still
// running and told the person main had no address yet.
func mainRunWords(stage WhereStage) string {
	at := ""
	if stage.MainAddress != "" {
		at = " at " + stage.MainAddress
	}
	switch stage.MainRun {
	case "running":
		if at == "" {
			return "; main is built and serves: its address, when it has one, is its stage service's subdomainUrl in zerops_discover"
		}
		return "; main is built and serves" + at + ": that is its address"
	case "asleep":
		return "; main is built and asleep" + at + ": opening it wakes it"
	case "waking":
		return "; main is built and waking" + at
	case "building":
		return "; main's new version is building" + at
	case "unknown":
		return "; whether main runs now is not known" + at + ": zerops_discover reads its stage service's status"
	case "failed":
		words := "; main's newest build failed or was cancelled"
		if stage.MainFailed != "" {
			words += " at " + stage.MainFailed[:min(7, len(stage.MainFailed))]
		}
		return words
	}
	return "; main run " + stage.MainRun + at
}

// WhereNoPart is where's line for a project with no part yet, the turn on
// which an agent decides where the person's first app is built.
const WhereNoPart = "No part of the app exists in this project yet, so there is no dev copy: what the person asks for is built on Zerops, " +
	"and its part and dev copy come from one call, zerops_workflow action=\"start\" workflow=\"bootstrap\" route=\"classic\" with its plan."

// whereProjectUnread is where's line when Zerops did not name the project's
// services: what is missing below is not known, never absent.
func whereProjectUnread(reason string) string {
	return "The project's services were not read (" + whereClip(reason, 160) + "), so its parts, stages and dev copies may be missing below: " +
		"zerops_workflow action=\"status\" reads them."
}

// WhereStandingUp is where's line while the Mate's pooled stand-up runs: the
// app's parts and dev pools are still being made, so a turn's work on the app
// waits for it in zerops_lease, never beside it.
func WhereStandingUp(since string) string {
	return "The Mate's stand-up has run since " + since + " and still makes the app's parts and dev pools: " +
		"work on the app waits for it, and zerops_lease action=\"acquire\" waits until it ends."
}

// WhereNoCopy is where's line for dev pools this conversation holds no copy
// of: the turn's own folder is zcp's, outside the app, so a change to the app
// starts by acquiring its copy. A conversation that holds another part's copy
// is told only the call that adds these parts to its change.
func WhereNoCopy(pools []WherePool, holdsAnother bool) string {
	if holdsAnother {
		calls := make([]string, 0, len(pools))
		for _, pool := range pools {
			calls = append(calls, fmt.Sprintf("part %s: zerops_lease action=\"acquire\" pool=%q", pool.Part, pool.Pool))
		}
		return "This conversation holds no dev copy of these parts, and work in one takes it (" + strings.Join(calls, "; ") +
			"), with branch=\"<the change's branch>\", or a new branch for separate work."
	}
	calls := make([]string, 0, len(pools))
	for _, pool := range pools {
		calls = append(calls, fmt.Sprintf("zerops_lease action=\"acquire\" pool=%q branch=\"<a new branch>\" for part %s", pool.Pool, pool.Part))
	}
	return "This conversation holds no dev copy yet. /var/www is zcp's own folder, outside the app: write no file the person asks for there, however small. " +
		"Every change they ask for, a new file included, is made in a dev copy (" + strings.Join(calls, ", or ") + ") and handed over as a Draft: that is the change itself, not extra work."
}

// RenderWhere is the one wording of the facts sent to an agent starting work.
func RenderWhere(facts WhereFacts) string {
	copies := slices.Clone(facts.Copies)
	slices.SortStableFunc(copies, func(a, b WhereCopy) int {
		aNamed, bNamed := whereIsNamed(a, facts.LeaseAliases), whereIsNamed(b, facts.LeaseAliases)
		if aNamed != bNamed {
			if aNamed {
				return -1
			}
			return 1
		}
		if a.Lease != b.Lease {
			if a.Lease {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.Name, b.Name)
	})
	stages := slices.Clone(facts.Stages)
	slices.SortStableFunc(stages, func(a, b WhereStage) int { return cmp.Compare(a.Hostname, b.Hostname) })
	changes := slices.Clone(facts.Changes)
	slices.SortStableFunc(changes, func(a, b WhereChange) int {
		return cmp.Or(cmp.Compare(a.Branch, b.Branch), cmp.Compare(a.Number, b.Number))
	})

	header := "Where the work stands, read by zcp at " + facts.ReadAt.UTC().Format(time.RFC3339) + ". A tool result you received after that is newer."
	if facts.OwnStage != nil {
		// Part of the header, so no budget cut drops it.
		header += "\n" + facts.OwnStage.Words()
	}
	lines := []string{header}
	if facts.ProjectUnread != "" {
		lines[0] += "\n" + whereProjectUnread(facts.ProjectUnread)
	} else if !facts.Chief && facts.StandupSince == "" && len(facts.Copies)+len(facts.Stages)+len(facts.Changes)+len(facts.Waiting) == 0 {
		lines = append(lines, WhereNoPart)
		if len(facts.Repos) > 0 {
			lines = append(lines, WhereRepoCode(facts.Repos))
		}
	}
	named := 0
	for _, worktree := range copies {
		owned := whereIsNamed(worktree, facts.LeaseAliases)
		if owned {
			named++
		}
		lines = append(lines, whereCopyLine(worktree, owned, facts.othersCopy(worktree), 0))
	}
	for _, stage := range stages {
		version := "runs " + stage.Version
		if stage.Unread != "" {
			version = "version not read (" + stage.Unread + ")"
		} else if stage.Version == "" {
			version = "runs no deployed version"
		}
		if stage.MainRun != "" {
			version += mainRunWords(stage)
		}
		lines = append(lines, fmt.Sprintf("stage %s (part %s) %s", stage.Hostname, stage.Part, version))
	}
	if slices.ContainsFunc(stages, func(s WhereStage) bool { return s.MainRun == "running" && s.MainAddress == "" }) {
		lines = append(lines, whereNoAddress)
	}
	if facts.EditSteps && len(facts.Uncopied) > 0 {
		lines = append(lines, WhereNoCopy(facts.Uncopied, named > 0))
	}
	if facts.StandupSince != "" {
		lines = append(lines, WhereStandingUp(facts.StandupSince))
	}
	for _, change := range changes {
		copyState := "no working copy"
		if change.Unread != "" {
			copyState = "working copy not read (" + change.Unread + ")"
		}
		line := fmt.Sprintf("change #%d %s%s%s: %s", change.Number, change.Branch, change.Across(), whereLabels(change.Labels), copyState)
		if facts.EditSteps && (!change.Step.unscopedChecks() || !facts.HeldByOthers(change.Step)) {
			line += "; step: " + change.Step.Words()
		}
		lines = append(lines, line)
	}
	for _, waiting := range facts.Waiting {
		lines = append(lines, waiting.Words())
	}
	return fitWhereLines(lines, copies[:named])
}

func fitWhereLines(lines []string, named []WhereCopy) string {
	full := strings.Join(lines, "\n")
	if len(full) <= WhereBudgetBytes {
		return full
	}

	original := len(lines)
	size := len(full)
	for len(lines) > len(named)+1 {
		size -= 1 + len(lines[len(lines)-1])
		lines = lines[:len(lines)-1]
		footer := whereMoreLines(original - len(lines))
		if size+1+len(footer) <= WhereBudgetBytes {
			return strings.Join(append(lines, footer), "\n")
		}
	}

	// Reserve each named copy's heading before sharing the remaining bytes
	// among their details, even when one copy has a long list of servers.
	budget := WhereBudgetBytes - len(lines[0])
	headings := make([]int, len(named))
	minimum := 0
	for i, copy := range named {
		headings[i] = len(whereCopyName(copy, true))
		minimum += 1 + headings[i]
	}
	if original > len(lines) || minimum > budget {
		budget -= 1 + len(whereMoreLines(original-1))
	}
	for minimum > budget && len(named) > 0 {
		minimum -= 1 + headings[len(named)-1]
		named = named[:len(named)-1]
	}
	extra := budget - minimum
	for i, copy := range named {
		limit := headings[i] + extra/(len(named)-i)
		line := whereCopyLine(copy, true, false, limit)
		lines[i+1] = line
		extra -= len(line) - headings[i]
	}
	lines = lines[:len(named)+1]
	if dropped := original - len(lines); dropped > 0 {
		lines = append(lines, whereMoreLines(dropped))
	}
	return strings.Join(lines, "\n")
}

// othersCopy is whether another conversation holds worktree, known only to a
// conversation that holds leases itself.
func (facts WhereFacts) othersCopy(worktree WhereCopy) bool {
	return worktree.Lease && len(facts.LeaseAliases) > 0 && !whereIsNamed(worktree, facts.LeaseAliases)
}

// HeldByOthers is whether other conversations alone hold the copies of the step's
// repository, or the change's other copies where nobody holds that one.
func (facts WhereFacts) HeldByOthers(step EditStep) bool {
	var all, near []WhereCopy
	for _, c := range facts.Copies {
		if c.Change == nil || c.Change.Number != step.Number {
			continue
		}
		all = append(all, c)
		if step.Repo == "" || c.Repo == "" || c.Repo == step.Repo {
			near = append(near, c)
		}
	}
	if len(near) == 0 {
		near = all
	}
	return len(near) > 0 && !slices.ContainsFunc(near, func(c WhereCopy) bool { return !facts.othersCopy(c) })
}

func whereIsNamed(worktree WhereCopy, aliases []string) bool {
	return worktree.Lease && slices.Contains(aliases, worktree.Name)
}

func whereMoreLines(n int) string {
	return fmt.Sprintf("%d more lines: zerops_workflow action=\"status\" lists them.", n)
}

func whereCountWord(count int, word string) string {
	if count == 1 {
		return word
	}
	return word + "s"
}

func whereCopyName(worktree WhereCopy, named bool) string {
	name := worktree.Name
	if named {
		name += " (this conversation's)"
		if worktree.Task != "" {
			name += " [task " + worktree.Task + "]"
		}
	}
	return name
}

// PoolDownWords says why a copy whose pool does not run was not read, and
// what reads it again; "" for a pool that runs.
func (c WhereCopy) PoolDownWords() string {
	switch c.PoolDown {
	case "":
		return ""
	case "asleep":
		return "its pool " + c.Pool + " sleeps and wakes with the next call to the copy"
	}
	return "its pool " + c.Pool + " is starting, and a call to the copy waits for it"
}

// whereIgnoredShown is how many of a copy's ignored files its line names.
const whereIgnoredShown = 3

// whereIgnored names the n files git ignores that only the copy holds.
func whereIgnored(worktree WhereCopy, n, limit int) string {
	names := worktree.Unsaved.IgnoredNames(whereIgnoredShown)
	if limit > 0 {
		for i := range names {
			names[i] = whereClip(names[i], 80)
		}
	}
	only := fmt.Sprintf("%d %s only here that git ignores: %s", n, whereCountWord(n, "file"), strings.Join(names, ", "))
	if worktree.Settled {
		only += " (" + topology.KeptBounds + "; what does not fit keeps this copy: " + topology.IgnoredWaysOut + ", and copy a person's file to " + topology.KeptDir + " first)"
	}
	return only
}

// whereCopyLine is one copy's line. named is whether the conversation holds it,
// others whether another one does, which its step then only stands for.
func whereCopyLine(worktree WhereCopy, named, others bool, limit int) string {
	name := whereCopyName(worktree, named)
	if limit > 0 && limit < len(name)+len(": …") {
		return name
	}
	work := "clean"
	switch {
	case worktree.PoolDown != "":
		work = worktree.PoolDown
	case worktree.Lease && worktree.State != "held":
		work = worktree.State
	case worktree.WorkUnread != "":
		work = "working copy not read (" + worktree.WorkUnread + ")"
	case worktree.Lease && worktree.Unsaved == nil:
		work = "working copy not read (no answer)"
	case worktree.Lease:
		var unsaved []string
		if n := worktree.Unsaved.ChangedFiles(); n > 0 {
			unsaved = append(unsaved, fmt.Sprintf("%d %s uncommitted", n, whereCountWord(n, "file")))
		}
		unpushed := worktree.Unsaved.Commits()
		if worktree.Step != nil {
			unpushed = 0
			if worktree.BranchRef != nil {
				unpushed = worktree.BranchRef.Ahead
			}
		}
		if unpushed > 0 {
			unsaved = append(unsaved, fmt.Sprintf("%d %s unpushed", unpushed, whereCountWord(unpushed, "commit")))
		}
		if n := worktree.Unsaved.Stashes; n > 0 {
			unsaved = append(unsaved, fmt.Sprintf("%d stashed %s", n, whereCountWord(n, "change")))
		}
		if n := worktree.Unsaved.Ignored; n > 0 {
			unsaved = append(unsaved, whereIgnored(worktree, n, limit))
		}
		if len(unsaved) > 0 {
			work = strings.Join(unsaved, ", ")
		}
	case worktree.Dirty:
		work = "uncommitted changes"
	}
	if !worktree.Lease && worktree.NothingToHandOver && worktree.WorkUnread == "" {
		unpushed := ""
		if worktree.BaseUnpushed == nil {
			unpushed = "unpushed commits not read"
		} else if count := *worktree.BaseUnpushed; count > 0 {
			unpushed = fmt.Sprintf("%d %s unpushed", count, whereCountWord(count, "commit"))
		}
		if unpushed != "" {
			if work == "clean" {
				work = unpushed
			} else {
				work += ", " + unpushed
			}
		}
	}
	if worktree.Unverified && worktree.PoolDown == "" {
		work += " (unverified)"
	}
	base := fmt.Sprintf("%s: ", name)
	if worktree.Step != nil {
		words := worktree.Step.CopyWords()
		if others {
			words = worktree.Step.State()
		}
		base += "step: " + words + "; "
	}
	change := ""
	if worktree.Branch != mainBranch && worktree.HasHQ {
		switch {
		case worktree.Change == nil:
			change = "no change yet"
		case worktree.Change.Landing() != "":
			change = fmt.Sprintf("change #%d %s", worktree.Change.Number, worktree.Change.Landing())
		default:
			labels := worktree.Change.Labels
			if limit > 0 {
				labels = slices.Clone(labels)
				for i := range labels {
					labels[i] = whereClip(labels[i], 160)
				}
			}
			change = fmt.Sprintf("change #%d%s%s", worktree.Change.Number, worktree.Change.Across(), whereLabels(labels))
		}
	}
	if worktree.Step != nil && change != "" {
		base += change + "; "
	}
	branch := worktree.Branch
	if branch == "" {
		branch = "(detached)"
	}
	base += fmt.Sprintf("part %s, branch %s, %s", worktree.Part, branch, work)
	if worktree.Step == nil && change != "" {
		base += ", " + change
	}
	servers := make([]string, 0, len(worktree.DevServers)+1)
	switch {
	case worktree.ServersUnread != "":
		servers = append(servers, "dev servers not read ("+worktree.ServersUnread+")")
	case worktree.DevServers == nil:
		servers = append(servers, "dev servers not read (no answer)")
	case len(worktree.DevServers) == 0:
		servers = append(servers, "no dev server")
	default:
		for _, server := range worktree.DevServers {
			item := "dev server " + server.Name + " " + server.Status
			if server.URL != "" {
				item += " at " + server.URL
			}
			servers = append(servers, item)
		}
	}
	line := base + "; " + strings.Join(servers, ", ")
	if limit <= 0 || len(line) <= limit {
		return line
	}
	if len(worktree.DevServers) == 0 || worktree.ServersUnread != "" {
		return whereClip(line, limit)
	}
	for n := len(servers) - 1; n >= 0; n-- {
		suffix := fmt.Sprintf("+%d more (zcp status)", len(servers)-n)
		items := append(slices.Clone(servers[:n]), suffix)
		line = base + "; " + strings.Join(items, ", ")
		if len(line) <= limit {
			return line
		}
	}
	suffix := fmt.Sprintf("; +%d more (zcp status)", len(servers))
	if limit-len(suffix) < len(name)+len(": …") {
		return whereClip(line, limit)
	}
	return whereClip(base, limit-len(suffix)) + suffix
}

func whereLabels(labels []string) string {
	if len(labels) == 0 {
		return ""
	}
	return " (" + strings.Join(labels, " · ") + ")"
}

func whereClip(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	const ellipsis = "…"
	if limit < len(ellipsis) {
		return ""
	}
	cut := limit - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + ellipsis
}
