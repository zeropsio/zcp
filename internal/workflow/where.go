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

// EditRecipeWaits is a step whose recipe change HQ could not judge at the
// published head for a reason none of its findings gives the Mate: nothing
// waits on the agent, and the change is not handed over yet.
const EditRecipeWaits = "recipe change waits for HQ"

// EditRecipeJudging is a step whose recipe change Core has still to judge at
// the published head (HQ's next move wait-core): nothing waits on the agent,
// and the change is not handed over yet — HQ tells the Mate if it refuses it
// for something the Mate repairs, or asks a person.
const EditRecipeJudging = "recipe change being judged"

// EditRecipeWaitsSetup is a step whose recipe change Core holds until a setup
// its tiers build reaches its repository's main (HQ's next move wait-setup):
// handed over to Core, which lands it by itself then, and nothing in it waits
// on the agent.
const EditRecipeWaitsSetup = "recipe change waits for a setup"

const editRepairConflict = "repair conflict"
const editRecipeRepairedByZcp = "recipe conflict repaired by zcp"
const editRepairPreview = "repair failed Preview"
const editDescribe = "describe change"
const editRepairRecipeConflict = "repair recipe conflict"
const editFixRecipe = "fix recipe change"
const editRefreshRecipe = "refresh recipe change"

// recipeFindingsShown bounds the findings a step names; status lists all.
const recipeFindingsShown = 3

// WhereFacts holds the facts read for a turn, including reasons for missed reads.
type WhereFacts struct {
	ReadAt       time.Time
	LeaseAliases []string
	EditSteps    bool
	Copies       []WhereCopy
	Stages       []WhereStage
	Changes      []WhereChange // open changes without a working copy
	Waiting      []HQWaitingLine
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
	Pool, Path         string
	Task               string
	Lease              bool
	State              string
	Unverified         bool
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
	BaseUnpushed       *int
}

// EditCopy is the checkout and branch ref as read for this call.
type EditCopy struct {
	Name   string
	Dirty  bool
	Unread string
	Ref    *topology.BranchRef
}

// EditChange is HQ's open change, as answered for this branch now.
type EditChange struct {
	Number      int
	Repo        string
	Branch      string
	Head        string
	DraftKind   string
	DraftReason string
	// FailedElsewhere marks a failed Draft whose Preview build failed in
	// the change's other repositories, not in Repo.
	FailedElsewhere bool
	Conflicts       bool
	// Told is whether HQ told the Mate to bring main into the accepted
	// change: its side carries the conflict notice HQ keeps when it finds the
	// clash. A clash HQ did not tell is shown, never repaired by the agent.
	Told bool
	// RecipeClashOnly is whether the recipe repository alone clashes with
	// main: zcp's pass merges main in there itself and hands the change over
	// again (draftTierRepairTurn), so the code repository asks nothing.
	RecipeClashOnly bool
	AcceptedHead    string
	Behind          bool
	// Findings are HQ's problems with a recipe change's Head, as given, and
	// Validation HQ's published-schema state of that head ("" before HQ
	// judged it). Verdict is Core's refusal to land the change by itself,
	// "" while Core refused nothing; Next is HQ's next move on it, the one
	// answer to who acts.
	Findings   []hq.Problem
	Validation string
	Verdict    string
	Next       *hq.ChangeNext
	// Unbuilt and SetupCarrier are, on a recipe change waiting for a setup,
	// the builds HQ names whose setup main lacks and the open change HQ
	// names as carrying it (0 for none): none where the read holds none.
	Unbuilt      []hq.RecipeBuild
	SetupCarrier int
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
}

// PlanEdit decides the next step from the copies' own reads and HQ's answer.
func PlanEdit(copies []EditCopy, change *EditChange, fresh, beforeEdit bool) EditStep {
	if len(copies) == 0 {
		return MissingEditCopyStep("", nil)
	}
	if workcopy := copies[0]; workcopy.Unread != "" {
		return EditStep{Action: EditUnknown, Copy: workcopy.Name, Reason: workcopy.Unread}
	} else if workcopy.Ref == nil {
		return EditStep{Action: EditUnknown, Copy: workcopy.Name, Reason: "branch ref was not read"}
	}
	if !fresh {
		return EditStep{Action: EditUnknown, Reason: "HQ was not read"}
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
	if change.DraftKind == hq.DraftFailed && !change.FailedElsewhere {
		return EditStep{Action: editRepairPreview, Copy: copies[0].Name, Repo: change.Repo, Head: change.Head, Number: change.Number}
	}
	// A recipe change has no Draft or Accepted version
	// (zeropsio/mate-hq:spec/changes.md, Draft visibility): HQ answers no
	// Draft side for it, and its published head is the handover.
	if change.Repo == hq.RecipeRepo && change.DraftKind == "" {
		return planRecipeEdit(copies[0].Name, change, beforeEdit)
	}
	// A Draft failed only in other repositories holds nothing to repair here.
	handedOver := change.DraftKind == hq.DraftReady || change.DraftKind == hq.DraftAccepting || change.DraftKind == hq.DraftFailed ||
		(change.DraftKind == "" && change.AcceptedHead == change.Head)
	if change.Conflicts && change.Told && change.DraftKind == "" && change.AcceptedHead == change.Head {
		if change.RecipeClashOnly {
			return EditStep{Action: editRecipeRepairedByZcp, Copy: copies[0].Name, Branch: change.Branch, Head: change.Head, Number: change.Number, ReadyToSwitch: true}
		}
		return EditStep{Action: editRepairConflict, Copy: copies[0].Name, Branch: change.Branch, Head: change.Head, Number: change.Number, ReadyToSwitch: true}
	}
	if change.DraftKind == hq.DraftWorking && change.AcceptedHead != "" && change.AcceptedHead != change.Head {
		return EditStep{Action: editDescribe, Copy: copies[0].Name, Branch: change.Branch, Head: change.Head, Number: change.Number}
	}
	if change.DraftKind == hq.DraftWorking {
		return EditStep{Action: editDescribe, Head: change.Head, Number: change.Number}
	}
	if change.DraftKind == hq.DraftAccepting {
		return EditStep{Action: EditAccepting, Head: change.Head, Number: change.Number}
	}
	if change.DraftKind == hq.DraftBlocked {
		why := ""
		if change.DraftReason != "" {
			why = " (" + change.DraftReason + ")"
		}
		return EditStep{Action: fmt.Sprintf("draft #%d is blocked%s. Mate shows its standing", change.Number, why)}
	}
	if change.DraftKind == hq.DraftRuleStopped {
		return EditStep{Action: fmt.Sprintf("the rule for draft #%d stopped at its failure or notice limit. Mate shows the Draft's standing", change.Number)}
	}
	if !handedOver {
		return EditStep{Action: EditUnknown, Reason: "HQ has not reported this draft ready or accepted"}
	}
	return EditStep{Action: EditHandedOver, Head: change.Head, Number: change.Number}
}

// planRecipeEdit is the next step of a recipe change at the published head,
// by HQ's next move on it (zeropsio/mate-hq:spec/changes.md, Change
// standing): the Mate's merge-main or a conflict the checkout sees is the
// Mate's to repair now, the Mate's describe is a refusal to fix on the
// branch, wait-core is Core still judging the head; a head HQ could not
// validate waits for HQ, with no move or while Core reads it again (wait-core), and wait-setup is Core holding it until
// the setup it builds is on main. Any other is handed over, its words chosen
// from HQ's next move. Reason carries the findings, the refusal or the setup
// wait the step names.
func planRecipeEdit(copyName string, change *EditChange, beforeEdit bool) EditStep {
	step := EditStep{Copy: copyName, Branch: change.Branch, Head: change.Head, Number: change.Number}
	refused := ""
	if change.Verdict != "" {
		refused = "Core refused to land it: " + change.Verdict
	}
	switch {
	case change.Conflicts || change.Next.Mates(hq.NextMergeMain):
		step.Action = editRepairRecipeConflict
		return step
	case change.Next.Mates(hq.NextDescribe):
		step.Action, step.Reason = editFixRecipe, cmp.Or(recipeFindingWords(change.Findings), refused, "HQ holds no pushed head of it")
		return step
	case change.Next == nil && (change.Validation == hq.RecipeValidationUnavailable || change.Validation == hq.RecipeValidationInvalid),
		change.Next.Waits(hq.NextWaitCore) && change.Validation == hq.RecipeValidationUnavailable:
		step.Action, step.Reason = EditRecipeWaits, cmp.Or(recipeFindingWords(change.Findings), refused, "HQ could not validate its head against the published schema")
		return step
	case change.Behind && beforeEdit:
		step.Action, step.ReadyToSwitch = editRefreshRecipe, true
		return step
	case change.Next.Waits(hq.NextWaitCore):
		step.Action = EditRecipeJudging
		return step
	case change.Next.Waits(hq.NextWaitSetup):
		step.Action, step.Reason = EditRecipeWaitsSetup, RecipeSetupWait(change.Unbuilt, change.SetupCarrier)
		return step
	}
	return EditStep{Action: EditHandedOver, Head: change.Head, Number: change.Number, Reason: change.Verdict}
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

// recipeFindingWords names HQ's findings as HQ gives them: where, what, and
// the next action HQ names, at most recipeFindingsShown.
func recipeFindingWords(findings []hq.Problem) string {
	words := make([]string, 0, min(len(findings), recipeFindingsShown))
	for _, p := range findings[:min(len(findings), recipeFindingsShown)] {
		line := whereClip(p.What, 200)
		if where := cmp.Or(p.Where.File, p.Where.Tier); where != "" {
			line = where + ": " + line
		}
		if p.Next.Action != "" {
			line += " " + whereClip(p.Next.Action, 200)
		}
		words = append(words, line)
	}
	text := strings.Join(words, "; ")
	if more := len(findings) - recipeFindingsShown; more > 0 {
		text += fmt.Sprintf("; and %d more, which zerops_workflow action=status lists", more)
	}
	return text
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
	case classic.Step.Action != EditHandedOver && classic.Step.Action != EditAccepting && classic.Step.Action != EditRecipeWaits && classic.Step.Action != EditRecipeJudging && classic.Step.Action != EditRecipeWaitsSetup && !classic.Step.ReadyToSwitch:
		return occupied, false
	}
	return EditStep{}, true
}

// Words names the action and, when relevant, the copy or change it concerns.
func (step EditStep) Words() string {
	if step.Action == EditUnknown {
		return "unknown: " + step.Reason
	}
	if step.Action == EditHandedOver {
		return fmt.Sprintf("handed over at %s (change #%d)", ShortEditHead(step.Head), step.Number)
	}
	if step.Action == EditAccepting {
		return fmt.Sprintf("Mate shows the Preview build and merge outcome for draft #%d at %s. End your turn", step.Number, ShortEditHead(step.Head))
	}
	if step.Action == editRepairConflict {
		return fmt.Sprintf("Change #%d at %s no longer merges cleanly with main, and HQ told this Mate to bring main in: fetch origin and merge origin/main into %q in %s, never rebase. Resolve, verify and push, then hand it over again: %s. It builds again under the person's kept acceptance", step.Number, ShortEditHead(step.Head), step.Branch, step.Copy, HandoverRepairCall("", step.Branch, ""))
	}
	if step.Action == editRecipeRepairedByZcp {
		return fmt.Sprintf("Change #%d at %s clashes with main only in the recipe repository %q, and HQ told this Mate to bring main in: zcp merges main in there itself and hands the change over again. Nothing in %q or in %s is yours to do for it; never edit %q. End your turn", step.Number, ShortEditHead(step.Head), hq.RecipeRepo, step.Branch, step.Copy, hq.RecipeRepo)
	}
	if step.Action == editRepairRecipeConflict {
		return fmt.Sprintf("Change #%d at %s does not merge into main. In %s, fetch origin and merge origin/main into %q, resolve, verify and push, then hand it over again: %s", step.Number, ShortEditHead(step.Head), step.Copy, step.Branch, HandoverRepairCall("", step.Branch, ""))
	}
	if step.Action == editFixRecipe {
		return fmt.Sprintf("HQ will not land change #%d at %s: %s. Fix it in %s, commit and push, then hand it over again: %s", step.Number, ShortEditHead(step.Head), step.Reason, step.Copy, HandoverRepairCall("", step.Branch, ""))
	}
	if step.Action == EditRecipeWaits {
		return fmt.Sprintf("HQ has not judged change #%d at %s: %s. Nothing in it is yours to fix; Mate shows when HQ lands it or a person is asked to. End your turn", step.Number, ShortEditHead(step.Head), step.Reason)
	}
	if step.Action == EditRecipeJudging {
		return fmt.Sprintf("Core has still to judge change #%d at %s. It lands it on main by itself, or HQ tells you here what to repair, or asks a person to merge it. Nothing in it is yours to do now. End your turn", step.Number, ShortEditHead(step.Head))
	}
	if step.Action == EditRecipeWaitsSetup {
		return fmt.Sprintf("Core has not landed change #%d at %s: %s. Nothing in it is yours to do now; Mate shows when it lands. End your turn", step.Number, ShortEditHead(step.Head), step.Reason)
	}
	if step.Action == editRefreshRecipe {
		return fmt.Sprintf("before editing change #%d, fetch origin and merge origin/main into its branch in %s", step.Number, step.Copy)
	}
	if step.Action == editRepairPreview {
		return fmt.Sprintf("Read the failed Preview with zerops_check_log repo=%q change=%d expectedHead=%q. Fix the app in %s, verify its original readiness check in that Draft, then commit, push and hand it over: %s. Ask before changing the check. Keep the person's deployment instructions", step.Repo, step.Number, step.Head, step.Copy, HandoverRepairCall("", step.Branch, ""))
	}
	if step.Action == editDescribe && step.Branch != "" {
		return fmt.Sprintf("Hand the pushed revision of change #%d over with %s", step.Number, HandoverCall(step.Copy, step.Branch, step.Head))
	}
	if step.Copy != "" {
		return step.Action + " in " + step.Copy
	}
	return step.Action
}

// ShortEditHead is the commit identifier shown in edit handover replies.
// HandoverCall is the describe-change call that hands branch over at head
// (the commit pushed, when head is empty), in the copy service when it is
// named: only a handover offers a revision; a call without it is a working
// note that starts nothing.
func HandoverCall(service, branch, head string) string {
	call := `zerops_workflow action="describe-change" handover=true`
	if service != "" {
		call += fmt.Sprintf(" service=%q", service)
	}
	if branch != "" {
		call += fmt.Sprintf(" branch=%q", branch)
	}
	if head != "" {
		return call + fmt.Sprintf(" expectedHead=%q description=\"…\"", head)
	}
	return call + ` expectedHead=<the commit you pushed> description="…"`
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
	case "failed":
		words := "; main's newest build failed"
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
	"and its part and dev copy come from zerops_workflow workflow=\"bootstrap\"."

// WhereStandingUp is where's line while the Mate's pooled stand-up runs: the
// app's parts and dev pools are still being made, so a turn's work on the app
// waits for it in zerops_lease, never beside it.
func WhereStandingUp(since string) string {
	return "The Mate's stand-up has run since " + since + " and still makes the app's parts and dev pools: " +
		"work on the app waits for it, and zerops_lease action=\"acquire\" waits until it ends."
}

// WhereNoCopy is where's line for dev pools this conversation holds no copy
// of: the turn's own folder is zcp's, outside the app, so a change to the app
// starts by acquiring its copy.
func WhereNoCopy(pools []WherePool) string {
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
	if !facts.Chief && facts.StandupSince == "" && len(facts.Copies)+len(facts.Stages)+len(facts.Changes)+len(facts.Waiting) == 0 {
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
		lines = append(lines, whereCopyLine(worktree, owned, 0))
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
	if facts.EditSteps && len(facts.Uncopied) > 0 {
		lines = append(lines, WhereNoCopy(facts.Uncopied))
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
		if facts.EditSteps {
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
	for minimum > budget {
		minimum -= 1 + headings[len(named)-1]
		named = named[:len(named)-1]
	}
	extra := budget - minimum
	for i, copy := range named {
		limit := headings[i] + extra/(len(named)-i)
		line := whereCopyLine(copy, true, limit)
		lines[i+1] = line
		extra -= len(line) - headings[i]
	}
	lines = lines[:len(named)+1]
	if dropped := original - len(lines); dropped > 0 {
		lines = append(lines, whereMoreLines(dropped))
	}
	return strings.Join(lines, "\n")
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

func whereCopyLine(worktree WhereCopy, named bool, limit int) string {
	name := whereCopyName(worktree, named)
	if limit > 0 && limit < len(name)+len(": …") {
		return name
	}
	work := "clean"
	switch {
	case worktree.Lease && worktree.State != "held":
		work = worktree.State
	case worktree.WorkUnread != "":
		work = "working copy not read (" + worktree.WorkUnread + ")"
	case worktree.Lease && worktree.Unsaved == nil:
		work = "working copy not read (no answer)"
	case worktree.Lease:
		var unsaved []string
		if worktree.Unsaved.FileCount > 0 {
			unsaved = append(unsaved, fmt.Sprintf("%d %s uncommitted", worktree.Unsaved.FileCount, whereCountWord(worktree.Unsaved.FileCount, "file")))
		}
		unpushed := worktree.Unsaved.UnpushedCommits
		if worktree.Step != nil {
			unpushed = 0
			if worktree.BranchRef != nil {
				unpushed = worktree.BranchRef.Ahead
			}
		}
		if unpushed > 0 {
			unsaved = append(unsaved, fmt.Sprintf("%d %s unpushed", unpushed, whereCountWord(unpushed, "commit")))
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
	if worktree.Unverified {
		work += " (unverified)"
	}
	base := fmt.Sprintf("%s: ", name)
	if worktree.Step != nil {
		base += "step: " + worktree.Step.Words() + "; "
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
