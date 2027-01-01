package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"html"
	"maps"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/inventory"
	"github.com/zeropsio/zcp/internal/ops/wiring"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// A change's description is what the person reviews a Mate's change by — in
// the app's review, right after the verdict. It is the body of the change in
// HQ, and only the Mate writes it (zerops_workflow action="describe-change"):
// open-change can put the Mate's words on the change as it opens it. The Mate
// keeps working on top of an open change,
// so it rewrites the description as the change grows; a link to try the change
// can go stale, and the description is where what it does and how it was
// checked stays true.
//
// The words are kept with the change in the change ledger first and put on
// the change second, so an HQ that did not answer loses nothing — the
// pictures they show stay kept, and describe-change called again puts them
// on:
//
//   - the change on the branch named — by branch, or by a lease alias — or the
//     repository's only open one takes them at once; several open with none
//     named is a refusal listing each;
//   - with none open there is nothing to describe;
//   - words never reach a change they were not written for: when the change
//     merged or closed before they reached it, the Mate is told and nothing is
//     kept.
//
// describe-change never opens a change: describing is not a change.

// changeDescriptionMaxRunes bounds a description: HQ keeps at most 20000
// characters, and the review shows a page, not a log.
const changeDescriptionMaxRunes = 20000

// changePictureMaxBytes is the largest picture HQ keeps for a description.
const changePictureMaxBytes = 20 << 20

// changeDescriptionResult is describe-change's answer.
type changeDescriptionResult struct {
	Service string `json:"service"`
	// Parts are the parts whose dev pools lease the change's branch when
	// they are several, and so name no one service (changeService).
	Parts          []string `json:"parts,omitempty"`
	PullRequest    int      `json:"pullRequest,omitempty"`
	PullRequestURL string   `json:"pullRequestUrl,omitempty"`
	Described      bool     `json:"described"`
	Kept           bool     `json:"kept,omitempty"`
	// Replaced is what the description before this one said and this one does
	// not, for the agent to put back what still holds.
	Replaced string `json:"replaced,omitempty"`
	// Labels are HQ's standing for the described head at handover.
	Labels []string `json:"labels,omitempty"`
	// Try is the result's pages as HQ keeps them with this description.
	Try []hq.TryItem `json:"try,omitempty"`
	// Pages is the described copy's pages line, what .zcp/links.jsonl
	// states of its services (docs/spec-mate.md §2.8g).
	Pages string `json:"pages,omitempty"`
	// DraftURLs are the running Draft's temporary browser addresses.
	DraftURLs         []string             `json:"draftUrls,omitempty"`
	PreviewBuildState hq.PreviewBuildState `json:"previewBuildState,omitempty"`
	// Revision is HQ's Draft revision of the described head as HQ answered
	// it, which Mate's reply head offers Accept on.
	Revision *handedRevision `json:"revision,omitempty"`
	// Handover is HQ's acknowledgement of this call's handover; absent for
	// a working note.
	Handover *hq.Handover `json:"handover,omitempty"`
	Message  string       `json:"message"`
	// pressed is what HQ pressed in this call's handover (handoverPressOf).
	pressed handoverPress
	// scope is the handover's scope as the Mate said it (hq.ScopeRepair, hq.ScopeAdded), "" for none.
	scope string
	// testedAfterAccept is whether a handed-over repository has a working GitHub connection:
	// HQ opens the pull request that runs the repository's tests on Accept.
	testedAfterAccept bool
	// domains is what the ready answer says of the person's own domains
	// leading to the Draft's copies (copyDomainWords).
	domains string
}

// handoverPress is what HQ's answer to a handover says the handover started
// (zeropsio/mate-hq:spec/changes.md, A failed build keeps the Accept).
type handoverPress int

const (
	// pressedNothing: the handover waits for a person's acceptance, as any.
	pressedNothing handoverPress = iota
	// pressedAccept: HQ accepted the handed-over revision in the handover's
	// write — the acceptance a failed build kept, or an automated Mate's
	// rule — so it builds with no person's press.
	pressedAccept
	// pressedAfterFailure: the Draft reads ready after a failure and no
	// acceptance stands on it, so what was handed over waits for the person's.
	pressedAfterFailure
)

// handoverPressOf reads what the handover started from HQ's standing of the
// change before it (before, nil when the Mate's state named none) and in the
// handover's answer: an Acceptance the Draft did not have before the write
// was opened by it. Added work that ended the acceptance itself (scope) starts
// nothing: acceptEndedWords says it. After a try whose answer was lost a person
// may have accepted since, so only an Accept that was kept counts as pressed.
func handoverPressOf(scope string, before *hq.MateChange, answer hq.Change, lost bool) handoverPress {
	draftKind := func(s hq.ChangeStanding) string {
		if s.Draft == nil {
			return ""
		}
		return s.Draft.Kind
	}
	switch {
	case scope == hq.ScopeAdded && before != nil && before.ProtectsAcceptance():
		return pressedNothing
	case draftKind(answer.Standing) == hq.DraftReady && answer.Standing.Draft.Note == hq.DraftNoteAfterFailure:
		return pressedAfterFailure
	case lost && (before == nil || !before.AcceptKept):
		return pressedNothing
	case draftKind(answer.Standing) == hq.DraftAccepting && (before == nil || draftKind(before.Standing) != hq.DraftAccepting):
		return pressedAccept
	}
	return pressedNothing
}

// scopeWork names what a handover of the scope handed over, as the Mate said it.
func scopeWork(scope string) string {
	switch scope {
	case hq.ScopeRepair:
		return "this repair"
	case hq.ScopeAdded:
		return "this added work"
	}
	return "this version"
}

// handedRevision is HQ's Draft revision as a handover passes it to Mate:
// its heads and its opaque description text, the expectedHeads and
// expectedText of a revision-guarded action. Ready is in the labels.
type handedRevision struct {
	Heads map[string]string `json:"heads"`
	Text  string            `json:"text"`
}

// handedRevisionOf is rev as a handover passes it; nil without one.
func handedRevisionOf(rev *hq.ChangeRevision) *handedRevision {
	if rev == nil {
		return nil
	}
	return &handedRevision{Heads: rev.Heads, Text: rev.Text}
}

// descriptionCopy identifies the checkout whose words are being written.
// checkout is the branch a classic dev half holds instead of the described
// one, whose head is then the branch's pushed head (readDescriptionCopy); ""
// when the checkout holds the described branch. atPushed is such a checkout
// whose working tree is that pushed head with no uncommitted work, as a
// crew's finished run leaves its dev service after pushing it to a branch
// of its own.
type descriptionCopy struct {
	name, root, branch, head string
	lease                    bool
	pool, acquiredAt         string
	dirty                    bool
	checkout                 string
	atPushed                 bool
}

// pages is the copy's pages line when it serves the Draft, read from the
// checkout observed now and only while that is still the described commit: a
// working note on a branch the service no longer runs, or a copy switched
// meanwhile, names none, the checkout serving another Draft.
func (c descriptionCopy) pages(ctx context.Context, ssh ops.SSHDeployer, stateDir string, rt runtime.Info) string {
	if !rt.MateEnabled || c.name == "" || !c.servesDraft() {
		return ""
	}
	checkout := ObserveMateCheckout(ctx, ssh, stateDir, c.name)
	if checkout == nil || checkout.Commit != c.head {
		return ""
	}
	return copyPagesLine(stateDir, c.name, checkout)
}

// servesDraft is whether the copy's dev servers run the described head: it
// holds the described branch, or its working tree is that branch's pushed
// head whatever branch it is on.
func (c descriptionCopy) servesDraft() bool {
	return c.checkout == "" || c.atPushed
}

// descriptionCandidates are the copies that can hold target's work, by zcp's
// own records: the lease or dev service the call named, else the branch's
// leases, else the repository's dev services.
func descriptionCandidates(stateDir string, target changeTarget, named string) ([]descriptionCopy, error) {
	var candidates []descriptionCopy
	switch {
	case target.Lease != "":
		candidates = append(candidates, descriptionCopy{
			name: target.Lease, root: ops.LeaseWorkDir, lease: true,
			branch: target.Branch, pool: target.leasePool, acquiredAt: target.leaseAcquiredAt,
		})
	case named != "" && target.Pair != nil && !target.Pair.DevIsPool():
		candidates = append(candidates, descriptionCopy{name: target.Pair.Hostname})
	default:
		leases, err := ops.LeaseBranches(stateDir)
		if err != nil {
			return nil, fmt.Errorf("read the branch's leases: %w", err)
		}
		for _, lease := range leases {
			ref, placed := copyRepo(nil, &lease)
			if !placed || ref.AppID != target.AppID || ref.Repo != target.Repo || (target.Branch != "" && lease.Branch != target.Branch) ||
				(named != "" && target.Pair != nil && lease.Pool != target.Pair.Hostname) {
				continue
			}
			candidates = append(candidates, descriptionCopy{name: lease.Alias, root: ops.LeaseWorkDir, branch: lease.Branch, lease: true, pool: lease.Pool, acquiredAt: lease.AcquiredAt})
		}
		if len(candidates) == 0 && named == "" {
			metas, err := workflow.ListServiceMetas(stateDir)
			if err != nil {
				return nil, fmt.Errorf("read the repository's dev services: %w", err)
			}
			for _, meta := range metas {
				if hqPairWired(meta) && meta.HQ.AppID == target.AppID && meta.HQ.Repo == target.Repo && !meta.DevIsPool() {
					candidates = append(candidates, descriptionCopy{name: meta.Hostname})
				}
			}
		}
	}
	return candidates, nil
}

// handoverService is the copy a told handover call names for target's work,
// where the open named the service named. Several copies stand as a
// placeholder listing them, since zcp cannot tell which one the agent works
// in; "" where no copy is known. route comes back in the copy where that is
// one lease.
func handoverService(stateDir string, target changeTarget, named string, route repoRoute) (string, repoRoute) {
	copies, err := descriptionCandidates(stateDir, target, named)
	switch {
	case err != nil || len(copies) == 0:
		return "", route
	case len(copies) == 1 && copies[0].lease:
		return copies[0].name, route.inLease(copies[0].name)
	case len(copies) == 1:
		return copies[0].name, route
	}
	names := make([]string, 0, len(copies))
	for _, c := range copies {
		names = append(names, c.name)
	}
	return "<" + strings.Join(names, " or ") + ", the copy with the work>", route
}

// readDescriptionCopy reads Git before a change operation reaches HQ. A
// classic dev half holding another branch is no copy of the named branch;
// with fromPushed (a describe: words need no working tree) the branch's
// pushed head stands in for it, as one dev service moves between the Mate's
// drafts and an older draft is described where it is no longer checked out.
func readDescriptionCopy(ctx context.Context, deps ops.LeaseDeps, target changeTarget, named string, fromPushed bool) (descriptionCopy, error) {
	ssh, stateDir := deps.SSH, deps.StateDir
	candidates, err := descriptionCandidates(stateDir, target, named)
	if err != nil {
		return descriptionCopy{}, err
	}
	workcopy, err := uniqueDescriptionCopy(candidates)
	if err != nil {
		return descriptionCopy{}, err
	}
	if !workcopy.lease && workcopy.name != "" {
		workcopy.root = supervisorRoot(stateDir, workcopy.name)
		if workcopy.root == "" {
			workcopy.root = ops.DevRepoRoot
		}
	}
	if workcopy.name == "" {
		return descriptionCopy{}, missingDescriptionCopy(target, nil)
	}
	if ssh == nil {
		return descriptionCopy{}, errors.New("the addressed checkout was not read: name its lease or dev service and ensure SSH is available")
	}
	head, branch, dirty, err := ops.ReadEditHead(ctx, ssh, workcopy.name, workcopy.root)
	if err != nil {
		return descriptionCopy{}, fmt.Errorf("read the addressed checkout %s: %w", workcopy.name, err)
	}
	if !workcopy.lease && target.Branch != "" && branch != target.Branch {
		if fromPushed {
			pushed, err := ops.ReadPushedHead(ctx, deps.GitRelay, workcopy.name, target.Branch)
			if err != nil {
				return descriptionCopy{}, fmt.Errorf("read the pushed head of %q from %s: %w", target.Branch, workcopy.name, err)
			}
			if pushed != "" {
				// A detached checkout names HEAD as its branch (§2.8d).
				workcopy.head, workcopy.branch, workcopy.checkout = pushed, target.Branch, cmp.Or(branch, "HEAD")
				workcopy.atPushed = head == pushed && !dirty
				return workcopy, nil
			}
		}
		classic := workflow.WhereCopy{Name: workcopy.name, Branch: branch, Dirty: dirty, HasHQ: true}
		if branch == hqBase {
			read := whereEvent{host: workcopy.name, root: workcopy.root, value: branch, head: head, dirty: dirty}
			refs := map[string]whereEvent{}
			if !dirty && head != "" {
				refs[workcopy.name] = whereEvent{baseUnpushed: readBaseUnpushed(ctx, ssh, read)}
			}
			facts := workflow.WhereFacts{Copies: []workflow.WhereCopy{classic}}
			planWhereEdits(&facts, nil, map[string]whereEvent{workcopy.name: read}, refs, nil, nil)
			classic = facts.Copies[0]
		}
		return descriptionCopy{}, missingDescriptionCopy(target, &classic)
	}
	if workcopy.lease && target.Branch != "" && branch != target.Branch {
		acquireBranch, refusal := changeBranchOf(branch)
		if refusal != nil {
			acquireBranch = "<branch>"
		}
		message := fmt.Sprintf("The checkout in lease %s has moved off its acquired branch %q (current branch %q).", workcopy.name, target.Branch, branch)
		return descriptionCopy{}, missingLeaseDescriptionCopy(message, acquireBranch, workcopy.pool)
	}
	if head == "" || branch == "" || branch == hqBase {
		return descriptionCopy{}, fmt.Errorf("the addressed checkout %s has branch %q and head %q; it must hold the named branch and a commit", workcopy.name, branch, head)
	}
	workcopy.head, workcopy.branch, workcopy.dirty = head, branch, dirty
	return workcopy, nil
}

func missingDescriptionCopy(target changeTarget, classic *workflow.WhereCopy) error {
	branch := target.Branch
	message := "No working copy was selected."
	switch {
	case branch == "":
		branch = "<branch>"
	case classic != nil:
		message = fmt.Sprintf("The addressed working copy %s does not hold branch %q.", classic.Name, branch)
	default:
		message = fmt.Sprintf("No working copy was found for branch %q.", branch)
	}
	if classic == nil && target.Pair != nil && !target.Pair.DevIsPool() {
		classic = &workflow.WhereCopy{Name: target.Pair.Hostname, WorkUnread: "checkout was not read"}
	}
	if classic == nil {
		pool := ""
		if target.Pair != nil {
			pool = target.Pair.Hostname
		}
		return missingLeaseDescriptionCopy(message, branch, pool)
	}
	step := workflow.MissingEditCopyStep(branch, classic)
	suggestion := step.Words()
	if step.Action == workflow.EditUnknown {
		// The planner's reason names its unread input, which tells the
		// agent nothing it can act on.
		suggestion = fmt.Sprintf("zcp could not tell whether %s may switch to %q: run zcp where, which names the next step", classic.Name, branch)
	}
	return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		message, suggestion+"; then describe the change.")
}

func missingLeaseDescriptionCopy(message, branch, pool string) error {
	suggestion := fmt.Sprintf("zerops_lease action=acquire branch=%q", branch)
	if pool != "" {
		suggestion += fmt.Sprintf(" pool=%q", pool)
	}
	return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		message, suggestion+"; then use the returned lease alias for the change.")
}

func uniqueDescriptionCopy(candidates []descriptionCopy) (descriptionCopy, error) {
	if len(candidates) > 1 {
		names := make([]string, 0, len(candidates))
		for _, c := range candidates {
			name := c.name + " (dev service)"
			if c.lease {
				name = fmt.Sprintf("%s (pool %s, branch %q)", c.name, c.pool, c.branch)
			}
			names = append(names, name)
		}
		return descriptionCopy{}, platform.NewPlatformError(platform.ErrInvalidParameter,
			"Several copies can hold these words: "+reposList(names)+". Nothing was written.",
			fmt.Sprintf("Call again with service set to the copy you worked in, such as service=%q.", candidates[0].name))
	}
	if len(candidates) == 0 {
		return descriptionCopy{}, nil
	}
	return candidates[0], nil
}

// readHandoverStep reads each copy and HQ through the same owners as where,
// then lets the shared planner decide what remains for the branch group.
// branchLeases is every lease of the addressed lease's branch in the
// target's repository other than it, the copies beside it that run the
// branch's work, and the addressed lease's own acquisition time; none for a
// copy that is no lease.
func branchLeases(stateDir, appID, repo string, addressed descriptionCopy) ([]descriptionCopy, string, error) {
	if !addressed.lease {
		return nil, addressed.acquiredAt, nil
	}
	leases, err := ops.LeaseBranches(stateDir)
	if err != nil {
		return nil, "", err
	}
	var others []descriptionCopy
	acquiredAt := addressed.acquiredAt
	for _, lease := range leases {
		ref, placed := copyRepo(nil, &lease)
		if !placed || ref.AppID != appID || ref.Repo != repo || lease.Branch != addressed.branch {
			continue
		}
		if lease.Alias == addressed.name {
			acquiredAt = lease.AcquiredAt
			continue
		}
		others = append(others, descriptionCopy{name: lease.Alias, root: ops.LeaseWorkDir, branch: lease.Branch, lease: true, pool: lease.Pool, acquiredAt: lease.AcquiredAt})
	}
	return others, acquiredAt, nil
}

func readHandoverStep(ctx context.Context, deps ops.LeaseDeps, hqc hq.Client, target changeTarget, addressed descriptionCopy, mate mateStateOf) (workflow.EditStep, *hq.Change, []descriptionCopy) {
	ssh := deps.SSH
	others, acquiredAt, err := branchLeases(deps.StateDir, target.AppID, target.Repo, addressed)
	if err != nil {
		return workflow.EditStep{Action: workflow.EditUnknown, Reason: "branch leases were not read"}, nil, nil
	}
	group := make([]descriptionCopy, 0, 1+len(others))
	group = append(group, addressed)
	group[0].acquiredAt = acquiredAt
	group = append(group, others...)
	copies := make([]workflow.EditCopy, 0, len(group))
	for _, copy := range group {
		item := workflow.EditCopy{Name: copy.name, Lease: copy.lease}
		if copy.checkout != "" {
			// The branch as pushed is the whole copy: the checkout holds
			// another branch, at most at this one's pushed head.
			item.Ref = &topology.BranchRef{Head: copy.head, Published: true}
		} else if ssh == nil {
			item.Unread = "checkout was not read"
		} else if head, branch, dirty, err := ops.ReadEditHead(ctx, ssh, copy.name, copy.root); err != nil || head == "" || branch != addressed.branch {
			item.Unread = "checkout head, branch or work was not read"
		} else if ref, err := ops.ReadBranchRef(ctx, ssh, deps.GitRelay, copy.name, copy.root, branch, head); err != nil {
			item.Unread = "branch remote ref or checkout history was not read"
		} else {
			item.Dirty, item.Ref = dirty, &ref
		}
		copies = append(copies, item)
	}
	current, err := hqc.OpenChangeOnBranch(ctx, target.Repo, addressed.branch)
	var change *workflow.EditChange
	if err == nil && current != nil {
		change = editChange(current, target.Repo, mate)
	}
	step := workflow.PlanEdit(copies, change, err == nil)
	if addressed.checkout != "" && step.OfChange() && step.Copy == addressed.name {
		step.In = repoRoute{host: addressed.name}.checkedOut(addressed.branch)
	}
	return step, current, group
}

// buildFailedIn reports whether a failed build's failure is in repo: repo
// holds a failed part, or no repository the build covers does (it failed
// before or after its parts, or in a caller's). HQ's failure notice names
// the same repositories.
func buildFailedIn(build hq.PreviewBuild, repo string) bool {
	failedIn := func(r string) bool {
		return slices.ContainsFunc(build.Parts, func(p hq.PreviewBuildPart) bool { return p.Repo == r && p.Outcome == reviewOutcomeFailed })
	}
	return failedIn(repo) || !slices.ContainsFunc(build.Repos, func(r hq.BuildRepo) bool { return failedIn(r.Repo) })
}

func handoverBirth(stateDir string, number int, state hq.MateState, remotes func(app string) ([]hq.AppRepo, error)) *workflow.BirthDraft {
	pair := workflow.PairBornOnDraft(stateDir, number)
	if pair == nil {
		return nil
	}
	born := pair.BornOnDraft
	if repo, err := state.Repo(hqRepoNameOf(pair)); err == nil && repo != nil {
		origin := githubOrigin(repo)
		born.OnGitHub = origin != nil
		born.GitHubStopped = gitHubStopped(remotes, pair.HQ.AppID, repo.Name, origin)
	}
	return born
}

// handover says where the described head, repo's, stands: merged, ready,
// accepting or still to hand over. born is the birth of the parts that ride on
// the change, whose first message says where the person's code is; nil for any
// other change.
func (r *changeDescriptionResult) handover(repo, head string, step workflow.EditStep, current *hq.Change, heard *hq.MateChange, born *workflow.BirthDraft, readServers func() []topology.DevServerState) {
	number := r.PullRequest
	at := workflow.ShortEditHead(head)
	if heard != nil && heard.OnMain() {
		in, _ := heard.In(repo)
		if landed := cmp.Or(in.LandedHead, in.Head); landed != nil && *landed == head {
			r.Labels = mateChangeLabels(*heard)
			if carried := heard.CarriedBy(); carried > 0 {
				r.Message = fmt.Sprintf("Change #%d at %s merged as part of #%d. End your turn.", number, at, carried)
			} else {
				r.Message = fmt.Sprintf("Change #%d at %s merged into main. End your turn.", number, at)
			}
			return
		}
	}
	name := changeName(number, nil, false)
	if current != nil && current.Number == number && current.Heads()[repo] == head {
		name = hqChangeName(number, &current.Standing, current.Repos, current.AcceptedVersion != nil)
		r.Labels = changeLabels(*current)
		r.Revision = handedRevisionOf(current.Revision)
		if build, fromState := handoverBuild(repo, head, current.PreviewBuild, heard); build != nil {
			r.PreviewBuildState = build.State
			if fromState {
				r.Labels = mateChangeLabels(*heard)
			}
		}
	} else {
		current = nil
	}
	prefix := fmt.Sprintf("Description saved for %s at %s", name, at)
	handedOver := step.HandedOver() && step.Head == head && step.Number == number
	switch {
	case current != nil && unrelatedIn(current, repo):
		r.Message = prefix + ". " + unrelatedHistoryWords(number, repo)
	case current != nil && step.ReportsReason() && step.Number == number && (step.Head == head || step.ReadyToSwitch && current.Heads()[step.Repo] == step.Head):
		if step.ReadyToSwitch {
			prefix += " and handed over"
		}
		r.Message = prefix + ". " + step.Words()
	case r.pressed == pressedAccept && r.Handover != nil:
		r.Message = fmt.Sprintf("%s and handed over at %s. HQ accepted it again in this handover, so it builds with no person's press: Mate shows its outcome. End your turn.", prefix, at)
	case r.pressed == pressedAfterFailure && r.Handover != nil:
		r.Message = fmt.Sprintf("%s and handed over at %s. No acceptance stands on it since its failed build, so %s waits for the person's: tell the author about #%d as your instructions' \"Words for the person\" say, and leave the Draft's actions to the Mate app. End your turn.", prefix, at, scopeWork(r.scope), number)
	case handedOver && current != nil && step.Told():
		r.Message = fmt.Sprintf("%s and handed over at %s. %s.", prefix, at, step.Words())
	case handedOver && current != nil &&
		current.Standing.Draft != nil && current.Standing.Draft.Kind == hq.DraftReady:
		r.DraftURLs = runningDraftURLs(readServers())
		r.Message = fmt.Sprintf("Draft #%d is ready at %s. %s its card in Mate links to it, so write its address only when the person asks for it, as work in progress%s.", number, workflow.ShortEditHead(head), r.readyWords(born), r.openToWords())
		if current.Next == nil || current.Next.Accepts() || current.Next.Waits(hq.NextWaitCore) {
			r.Message += " Its Preview builds only when the person accepts it in Mate."
		} else {
			r.Message += fmt.Sprintf(" Nobody is asked to accept it yet (%s): say so instead of asking for it.", workflow.NextWords(current.Next, current.AuthorUserID))
		}
		if r.testedAfterAccept {
			r.Message += " The repository's own tests run on GitHub only after that too: tell the person they have not run yet, and call nothing tested that you did not run here."
		}
		r.Message += r.domains
		r.Message += " Leave the Draft's actions to the Mate app. End your turn."
	case handedOver && current != nil && current.Standing.Draft == nil:
		r.Message = prefix + ". This version is already accepted. End your turn."
	case step.Action == workflow.EditAccepting && current != nil:
		r.Message = prefix + ". Mate shows the current Preview build and merge outcome. End your turn."
		switch r.PreviewBuildState {
		case hq.PreviewBuildQueued, hq.PreviewBuildBuilding:
			r.Message = fmt.Sprintf("%s. Its Preview build was %s at this read. Mate shows its outcome. End your turn.", prefix, r.PreviewBuildState)
		case hq.PreviewBuildPassed, hq.PreviewBuildFailed, hq.PreviewBuildStopped, hq.PreviewBuildUnavailable, hq.PreviewBuildVoid:
			r.Message = fmt.Sprintf("%s. Its Preview build result is %s. Mate shows the change's standing. End your turn.", prefix, r.PreviewBuildState)
		}
	case r.Handover != nil, handedOver && current != nil:
		// HQ acknowledged the handover of the pushed head: whatever the
		// read after it shows, it is handed over; a copy's uncommitted
		// work is outside it.
		r.Message = fmt.Sprintf("%s and handed over at %s. Mate shows its standing.", prefix, workflow.ShortEditHead(head))
	case step.Action == "commit" && step.Copy != "":
		r.Message = fmt.Sprintf("%s, but %s holds uncommitted work: not handed over.", prefix, step.Copy)
	case current == nil:
		r.Message = prefix + ". Check the revision's current standing in Mate before reporting its outcome."
	default:
		r.Message = prefix + ", but not handed over: " + step.Words() + "."
	}
}

// readyWords say what to tell the author of a ready Draft: the instructions'
// words, and for the Draft their code was brought in on the first message
// about it. A server that did not read as running (its read runs out of time
// or meets its restart) leaves the words standing: the agent sees the app
// first, because a missing read must not cost the person where their code is.
func (r *changeDescriptionResult) readyWords(born *workflow.BirthDraft) string {
	number := r.PullRequest
	if born == nil {
		return fmt.Sprintf("Tell the author about #%d as your instructions' \"Words for the person\" say;", number)
	}
	seen := ""
	if len(r.DraftURLs) == 0 && !born.Pageless {
		seen = "Its server did not read as running just now: say this once you saw the app in the Draft, and bring its server up first when you did not. "
	}
	return fmt.Sprintf("Their code runs here for the first time, so when you have not told the author about #%d yet, this is your whole message, in place of the three parts your instructions name, in natural words of their language, with \"Draft\" and %q kept as they are, and with no list, heading, setting or build in it:\n\n%s\n\n%s"+
		"Add at most one sentence of your own: what you changed in their code to make it run, or what they need to try it. A later message about #%d says what changed since, as your instructions' \"Words for the person\" say;", number, born.TrunkName(), workflow.Quoted(born.FirstWords()), seen, number)
}

// openToWords says who can open the ready Draft's address: a zerops.app
// address asks nobody to sign in, and a Draft with none opens on its card.
func (r *changeDescriptionResult) openToWords() string {
	if len(r.DraftURLs) == 0 {
		return ": no copy of it runs with an address now, so until one does give its card, which only people with access to the project open"
	}
	return " that anyone with the link can open, until its Preview passes"
}

// unrelatedIn reports whether HQ judges change's head in repo a history
// that shares no commit with main, which it never merges.
func unrelatedIn(change *hq.Change, repo string) bool {
	in, ok := change.In(repo)
	return ok && in.Mergeability == hq.MergeUnrelated
}

// unrelatedHistoryWords tell the agent that change number's branch in repo
// carries a history of its own in place of main's (code brought in by a
// reset onto another repository's branch after main already held files): HQ
// never merges it and its Preview fails. No join of the agent's own is given:
// HQ lands a change by squash onto a main that held files, so a joined history
// would not reach main; the way on is topology.ExistingHistoryWay's.
func unrelatedHistoryWords(number int, repo string) string {
	return fmt.Sprintf("But HQ can never merge #%d as it is: its branch in %s shares no commit with main, which already holds files, so its Preview fails on it too. "+
		"Never reset or force-push main and never copy the branch's files onto main. "+topology.ExistingHistoryWay+" "+
		"Tell the person in one sentence that #%d cannot merge as it is because its history is not main's, and which way it comes in. End your turn.", number, repo, number)
}

// handoverBuild uses a terminal event only for the same Accept, including
// when it is in HQ's state answer after the branch read: a build of head in
// repo.
func handoverBuild(repo, head string, build *hq.PreviewBuild, heard *hq.MateChange) (*hq.PreviewBuild, bool) {
	if build == nil || build.Heads()[repo] != head || build.Origin != hq.PreviewBuildAccept {
		return nil, false
	}
	if (build.State == hq.PreviewBuildQueued || build.State == hq.PreviewBuildBuilding) && heard != nil {
		if next := heard.PreviewBuild; next != nil && next.ID == build.ID && next.Heads()[repo] == head && next.Origin == build.Origin {
			switch next.State {
			case hq.PreviewBuildPassed, hq.PreviewBuildFailed, hq.PreviewBuildStopped, hq.PreviewBuildUnavailable, hq.PreviewBuildVoid:
				return next, true
			case hq.PreviewBuildQueued, hq.PreviewBuildBuilding:
			}
		}
	}
	return build, false
}

// anyOnGitHub is whether GitHub gets a repository of heads, in the application
// appID, and its connection works.
func anyOnGitHub(state hq.MateState, heads map[string]string, appID string, remotes func(app string) ([]hq.AppRepo, error)) bool {
	for name := range heads {
		repo, _ := state.Repo(name)
		if origin := githubOrigin(repo); origin != nil && !gitHubStopped(remotes, appID, name, origin) {
			return true
		}
	}
	return false
}

func descriptionOutcome(hqc hq.Client, ref changeRef) *hq.MateChange {
	read := hqc.ReadMate(hq.MatePartChanges)
	app, err := read.App()
	if err != nil || app == nil || *app != ref.AppID {
		return nil
	}
	state, err := read.State()
	if err != nil {
		return nil
	}
	_, change := outcomeOf(state, workflow.HQChange{AppID: ref.AppID, Repos: []string{ref.Repo}, Number: ref.Number})
	return change
}

// draftServersReadBudget is each copy's own budget for its address read: a
// slow supervisor or platform read cannot hold open a description that HQ has
// already saved, nor spend another copy's read (HC-SHOOT-EACH).
var draftServersReadBudget = 3 * time.Second

// readDraftServers reads the dev servers of every copy that serves the Draft,
// side by side, each within its own draftServersReadBudget, and answers them
// in the copies' order, so the addressed copy's come first. One shared budget
// spent in turn let a slow first copy, a worker's lease whose supervisor did
// not answer, leave the web lease beside it unread.
func readDraftServers(ctx context.Context, deps ops.LeaseDeps, copies []descriptionCopy) []topology.DevServerState {
	if deps.Client == nil {
		return nil
	}
	read := make([][]topology.DevServerState, len(copies))
	var wg sync.WaitGroup
	for i, one := range copies {
		if !one.servesDraft() {
			continue // its servers run another branch's work
		}
		wg.Go(func() {
			cctx, cancel := context.WithTimeout(ctx, draftServersReadBudget)
			defer cancel()
			read[i] = readCopyServers(cctx, deps, one)
		})
	}
	wg.Wait()
	var servers []topology.DevServerState
	for _, each := range read {
		servers = append(servers, each...)
	}
	return servers
}

// readCopyServers is one copy's dev servers; a lease that is no longer the
// one described (parked, taken again, or on another branch) has none.
func readCopyServers(ctx context.Context, deps ops.LeaseDeps, one descriptionCopy) []topology.DevServerState {
	_, servers := readCopyDevServers(ctx, deps, one)
	return servers
}

// readCopyDevServers is one copy's supervisor read and its dev servers; nil
// for a lease that is no longer the one described (parked, taken again, or
// on another branch) and for a supervisor that could not be read.
func readCopyDevServers(ctx context.Context, deps ops.LeaseDeps, one descriptionCopy) (*ops.DevServers, []topology.DevServerState) {
	pool := ""
	if one.lease {
		lease, ok, err := ops.LeaseTargetChecked(ctx, deps, one.name, "read for the Draft's address")
		if err != nil || !ok || lease.Parked || lease.AcquiredAt != one.acquiredAt || lease.Branch != one.branch {
			return nil, nil
		}
		pool = lease.Pool
	}
	ds, err := ops.ReadDevServers(ctx, deps.SSH, one.name, one.root)
	if err != nil || ds == nil {
		return nil, nil
	}
	ds.Service = pool
	return ds, ops.DevServerStates(ctx, deps.Client, deps.ProjectID, &ops.DevServerResult{Hostname: one.name, Pool: pool, Read: ds})
}

// stillAt is whether the copy's checkout is still the one described: at the
// described head, on its branch or at that branch's pushed head, with no
// uncommitted work it did not already hold.
func (c descriptionCopy) stillAt(ctx context.Context, ssh ops.SSHDeployer) bool {
	at, on, dirty, err := ops.ReadEditHead(ctx, ssh, c.name, c.root)
	return err == nil && at == c.head && (on == c.branch || c.atPushed) && (!dirty || c.dirty)
}

func runningDraftURLs(servers []topology.DevServerState) []string {
	var urls []string
	for _, server := range servers {
		if server.Status == string(devsup.StatusRunning) && server.URL != "" && !slices.Contains(urls, server.URL) {
			urls = append(urls, server.URL)
		}
	}
	return urls
}

// errCannotAttach is a picture HQ will never keep for a change — larger than
// it takes, or refused for what it is (pictureRefused): nothing is written
// then, never a description with a broken picture, and words that show it are
// dropped, since they could never go on. HQ refusing the Mate's key, its
// project or the change says nothing of the picture, and is not one.
var errCannotAttach = errors.New("a picture could not be attached")

// errPictureUnserved is a picture HQ did not answer for: nothing is written
// then, and the words stay kept.
var errPictureUnserved = errors.New("HQ did not answer for a picture")

// A refusal of a retry says nothing about an earlier edit whose answer was lost.
var errEditLost = errors.New("an earlier answer to this edit was lost")

// picturesGoneError is pictures a description shows that are no longer kept
// for the change it goes onto — pruned since the words were checked, or kept
// only as the address of another change's attachment. Such words can never
// go on: they are refused, never kept.
type picturesGoneError struct{ ids []string }

func (e *picturesGoneError) Error() string {
	verb := "is"
	if len(e.ids) > 1 {
		verb = "are"
	}
	return fmt.Sprintf("%s %s no longer kept, so it cannot be shown on this change", strings.Join(e.ids, ", "), verb)
}

// handleDescribeChange is zerops_workflow action="describe-change": the
// Mate's description of its change, set as the description of the open change
// the call names in HQ.
func handleDescribeChange(
	ctx context.Context,
	httpClient ops.HTTPDoer,
	deps ops.LeaseDeps,
	rt runtime.Info,
	work serverWork,
	input WorkflowInput,
) (*mcp.CallToolResult, any, error) {
	return describeChange(ctx, httpClient, deps, rt, work, input, nil, nil)
}

// describeChange accepts the copy and change already selected by open-change.
// The open reads that copy's head before writing to HQ.
func describeChange(ctx context.Context, httpClient ops.HTTPDoer, deps ops.LeaseDeps, rt runtime.Info, work serverWork, input WorkflowInput, openedCopy *descriptionCopy, openedPick *changePick) (*mcp.CallToolResult, any, error) {
	ssh, stateDir := deps.SSH, deps.StateDir
	hqc, linked := openHQ(httpClient, rt)
	if !linked {
		return convertError(platform.NewPlatformError(
			platform.ErrPrerequisiteMissing,
			"describe-change needs an HQ link to save the description. This Mate is not linked yet.",
			"Say what the work does in your answer instead.",
		), WithRecoveryStatus()), nil, nil
	}
	text, title, inputRefusal := describeInput(input)
	if inputRefusal != nil {
		return convertError(inputRefusal, WithRecoveryStatus()), nil, nil
	}
	target, err := resolveChangeTarget(stateDir, changeAsk{Service: input.Service, Branch: input.Branch, Verb: changeVerbDescribe})
	workcopy, refused := describedTarget(ctx, deps, hqc, target, err, input, openedCopy)
	if refused != nil {
		return refused, nil, nil
	}
	target.Branch = workcopy.branch
	over := wordsOver{text: text}
	if openedPick == nil || !openedPick.Created {
		over, err = wordsOverHeld(ctx, hqc, stateDir, target, workcopy.head, text, len(input.Shoot) > 0)
		if err != nil {
			return convertError(err, WithRecoveryStatus()), nil, nil
		}
	}
	service, parts := changeService(stateDir, target, input.Service, target.Branch)
	kept := changesIn(hqChanges(stateDir), target.AppID, target.Repo)
	// The change the ledger names, when it names one, is checked before HQ
	// is asked anything: a picture this Mate keeps for no change is refused
	// at once. The pages the caller names are pictured then too: a page that
	// does not answer writes nothing.
	known, _ := target.pick(nil, kept, changeVerbDescribe)
	text, shotWords, err := describeKnownPictures(ctx, deps, target, workcopy, input.Shoot, over.text, workflow.PictureTarget(target.AppID, known.Number))
	if err != nil {
		return convertError(err, WithRecoveryStatus()), nil, nil
	}

	// The ledger is only as fresh as the last read of the Mate's state, and
	// words are never put on a change that merged or closed in between:
	// they were written for it, and the next change is another.
	read := hqc.ReadMate(hq.MatePartChanges, hq.MatePartRepos)
	state, stateErr := target.readState(read)
	if stateErr != nil {
		return jsonResult(changeDescriptionResult{Service: service, Parts: parts, Message: describeStateUnknown(describedWhere(target), stateErr)}), nil, nil
	}
	if openedPick == nil {
		place := repoDevHost(stateDir, target.AppID, target.Repo).readingCopy(classicCopyRead(ctx, ops.LeaseDeps{SSH: ssh, StateDir: stateDir}, rt), target.Repo)
		if learned := learnDescribedLandings(stateDir, target, kept, state, place); learned != "" {
			return jsonResult(changeDescriptionResult{
				Service: service, Parts: parts,
				Message: learned + " The description was not written because its work is no longer open. If these words describe new work, describe its draft once it is open." +
					stillOpenWords(target, state),
			}), nil, nil
		}
	}
	kept = changesIn(hqChanges(stateDir), target.AppID, target.Repo)
	fresh := &state
	pick, err := describedPick(target, fresh, kept, openedPick)
	if err != nil {
		return convertError(err, WithRecoveryStatus()), nil, nil
	}
	if pick.Branch != "" && pick.Branch != target.Branch {
		// The change picked names the branch the call did not: its part is
		// the one leasing that branch.
		service, parts = changeService(stateDir, target, input.Service, pick.Branch)
	}
	number := pick.Number
	if number == 0 {
		// Words describe the work a change carries: nothing is kept for a
		// change that is not open.
		return jsonResult(changeDescriptionResult{
			Service: service, Parts: parts,
			Message: fmt.Sprintf("This Mate has no work open %s in HQ. Describe its draft once it holds the work.", describedWhere(target)),
		}), nil, nil
	}
	ask, checked, err := pinnedAsk(ctx, hqc, deps, state, number, target, workcopy, input, over)
	if err != nil {
		return convertError(err, WithRecoveryStatus()), nil, nil
	}
	text = checked.described(text)
	if input.Combine != nil && ask != nil {
		combine := slices.Clone(input.Combine)
		ask.Combine = &combine
	}
	release, refusal := holdChangeToDescribe(ctx, stateDir, target, pick)
	if refusal != nil {
		return refusal, nil, nil
	}
	defer release()
	if gone := describedChangeGone(stateDir, target, pick, kept); gone != "" {
		return jsonResult(changeDescriptionResult{Service: service, Parts: parts, Message: gone}), nil, nil
	}
	// Checked before HQ was asked for another change than this one: its
	// pictures are checked for this one now.
	if number != known.Number {
		if refusal := describePicturesRefusal(stateDir, text, workflow.PictureTarget(target.AppID, number)); refusal != nil {
			return convertError(refusal, WithRecoveryStatus()), nil, nil
		}
	}
	callerLines := handoverCallers(ctx, httpClient, deps, rt, work, target, ask)
	// The callers and copies it changed stand, so the copies are read and
	// HQ hears the description even when the call was cancelled meanwhile:
	// both run to their own bound.
	ctx, cancelWrite := context.WithTimeout(context.WithoutCancel(ctx), describeWriteBound)
	defer cancelWrite()
	reportHandoverCopies(ctx, deps, rt, target, ask)
	carry, err := handoverTiers(ctx, hqc, deps, httpClient, rt, work, target, state, number, workcopy.branch, ask, callerLines)
	if err != nil {
		return convertError(err, WithRecoveryStatus()), nil, nil
	}
	text = carry.described(text)
	ref := changeRef{AppID: target.AppID, Repo: target.Repo, Number: number}
	try := over.tryItems(openableTry(ctx, ssh, workcopy, input.Try, ref.Repo), ref.Repo)
	words := workflow.ChangeDescription{Text: text, Title: cmp.Or(title, over.title), Change: number, Heads: ask.Heads, Try: &try}
	keepErr := keepChangeDescription(stateDir, ref, pick, words)

	url := hqc.ChangeURL(target.AppID, number)
	answer, lost, err := putChangeDescription(ctx, hqc, stateDir, ref, words, ask)
	if err != nil {
		result := changeDescriptionResult{Service: service, Parts: parts, PullRequest: number, PullRequestURL: url, Kept: true}
		readStep := func() workflow.EditStep {
			step, _, _ := readHandoverStep(ctx, deps, hqc, target, workcopy, func() *hq.MateState { return &state })
			return step
		}
		return descriptionWriteFailure(stateDir, ref, result, pick.Name, words, workcopy.head, hqc.Address(), err, keepErr, readStep, ask != nil && ask.Handover, len(try) > 0, append(callerLines, carry.line)), nil, nil
	}
	result := changeDescriptionResult{
		Service:        service,
		Parts:          parts,
		PullRequest:    number,
		PullRequestURL: url,
		Described:      true,
		Replaced:       over.replaced,
		Pages:          workcopy.pages(ctx, ssh, stateDir, rt),
	}
	result.Try, shotWords = tryAnswer(answer, shotWords)
	if !ask.Handover {
		result.Message = shotWords + workingNoteWords(pick.Name, workcopy, answer.Standing)
		return jsonResult(result), nil, nil
	}
	result.Handover = answer.Handover
	before, _ := state.Change(number)
	result.pressed = handoverPressOf(ask.Scope, before, answer, lost)
	result.scope = ask.Scope
	remotes := appRepoLists(ctx, hqc)
	result.testedAfterAccept = anyOnGitHub(state, ask.Heads, target.AppID, remotes)
	step, current, copies := readHandoverStep(ctx, deps, hqc, target, workcopy, func() *hq.MateState { return &state })
	var heard *hq.MateChange
	if rt.MateEnabled && (current == nil || current.Number != number || current.Heads()[target.Repo] != workcopy.head || step.Action == workflow.EditAccepting) {
		heard = descriptionOutcome(hqc, ref)
	}
	born := handoverBirth(stateDir, number, state, remotes)
	result.handover(target.Repo, workcopy.head, step, current, heard, born, func() []topology.DevServerState {
		servers := readDraftServers(ctx, deps, copies)
		result.domains = copyDomainWords(ctx, deps, copies, servers)
		return servers
	})
	// callerLines after one space each, none when there are none.
	result.Message = shotWords + workcopy.describedWords() + result.Message + strings.Join(append([]string{""}, callerLines...), " ")
	result.Message += checked.reply + carry.line + recipeBranchHanded(hqc, target.AppID, workcopy.branch, ask.Heads)
	result.Message = acceptEndedWords(ask.Scope, before, number) + result.Message
	return jsonResult(result), nil, nil
}

// pinnedAsk is what the call asks of HQ, a working note's or a handover's, at
// the revision state shows. It refuses over's words when the change moved
// between the read of them and that of state.
func pinnedAsk(ctx context.Context, hqc hq.Client, deps ops.LeaseDeps, state hq.MateState, number int, target changeTarget, workcopy descriptionCopy, input WorkflowInput, over wordsOver) (*handoverAsk, handoverSaid, error) {
	// A working note pins the revision too: words written for one revision
	// never land on a newer one handed over meanwhile (head_moved).
	ask, err := noteAsk(state, number, target.Repo, workcopy.head)
	if err != nil {
		return nil, handoverSaid{}, err
	}
	ask, checked, err := handedOverAsk(ctx, hqc, deps, state, number, target, workcopy, input, ask)
	if err != nil {
		return nil, handoverSaid{}, err
	}
	return ask, checked, over.refusedAt(target.Branch, ask.Heads)
}

// handedOverAsk is ask, or the handover's when input hands the change over,
// with what its zerops.yaml checks say (HC-ZEROPSCHECK).
func handedOverAsk(ctx context.Context, hqc hq.Client, deps ops.LeaseDeps, state hq.MateState, number int, target changeTarget, workcopy descriptionCopy, input WorkflowInput, ask *handoverAsk) (*handoverAsk, handoverSaid, error) {
	if !input.Handover.Bool() {
		return ask, handoverSaid{}, nil
	}
	copies := map[string]descriptionCopy{target.Repo: workcopy}
	heads, err := handoverHeads(ctx, deps, state, number, target, copies)
	if err != nil {
		return nil, handoverSaid{}, err
	}
	ask, err = handoverAskOf(deps.StateDir, target.AppID, state, number, heads, input)
	if err != nil {
		return nil, handoverSaid{}, err
	}
	ask.Branch = workcopy.branch
	recipe := hq.BuildRepo{Repo: hq.RecipeRepo, Head: heads[hq.RecipeRepo]}
	if row, err := state.Repo(hq.RecipeRepo); err == nil && row != nil && row.MainHead != nil {
		recipe.Main = *row.MainHead
	}
	checked, err := handoverCopiesRefusal(ctx, deps, target, number, copies,
		ops.Affecting{Touched: slices.Sorted(maps.Keys(heads)), Stated: ask.Parts},
		func(ctx context.Context, repo, stage string) (bornStage, error) {
			return readBornStage(ctx, hqc, target.AppID, state, number, recipe, repo, stage)
		})
	if err != nil {
		return ask, checked, err
	}
	checked.reply += sharedFilesWords(ctx, hqc, deps, state, number, copies)
	return ask, checked, nil
}

// handoverCopiesRefusal runs handoverConfigRefusal on the copy of each
// repository the hand-over names, by repository; what it says of a copy other
// than the addressed one, target's, names that copy first.
func handoverCopiesRefusal(ctx context.Context, deps ops.LeaseDeps, target changeTarget, number int, copies map[string]descriptionCopy, asked ops.Affecting, born bornReader) (said handoverSaid, refusal error) {
	for _, repo := range slices.Sorted(maps.Keys(copies)) {
		checked, err := handoverConfigRefusal(ctx, deps, target.AppID, repo, number, copies[repo], asked, born)
		where := ""
		if repo != target.Repo {
			where = fmt.Sprintf("In %s, the copy of %s: ", copies[repo].name, repo)
		}
		var refused *platform.PlatformError
		if errors.As(err, &refused) && where != "" {
			named := *refused
			named.Message = where + named.Message
			return handoverSaid{}, &named
		}
		if err != nil {
			return handoverSaid{}, err
		}
		if checked.reply != "" {
			said.reply += " " + where + strings.TrimSpace(checked.reply)
		}
		said.lines = append(said.lines, checked.lines...)
		said.compared = said.compared || checked.compared
	}
	return said, nil
}

// reasonBuildOpen is HQ's refusal of added work while a build runs.
const reasonBuildOpen = "build_open"

// acceptEndedWords is what a handover of added work says first when a person's
// Accept rode on the Draft: HQ ended that Accept (HC-SCOPE); "" otherwise.
func acceptEndedWords(scope string, before *hq.MateChange, number int) string {
	if scope != hq.ScopeAdded || before == nil || !before.ProtectsAcceptance() {
		return ""
	}
	return fmt.Sprintf("This added work ended the acceptance #%d had: it waits for the person to judge it again, so say so in one sentence. ", number)
}

// describedWords is what a description's answer says first of the copy it
// was written from: where the copy holds another branch than the Draft's,
// that the words describe the Draft's pushed head; "" where it serves it.
func (c descriptionCopy) describedWords() string {
	if c.servesDraft() {
		return ""
	}
	return fmt.Sprintf("%s holds %q, so these words describe %q at its pushed head %s. ",
		c.name, c.checkout, c.branch, workflow.ShortEditHead(c.head))
}

// handoverRemoval is, for a hand-over (ask) of change number on branch, the
// removal of the parts it takes out from the tiers (carryDroppedParts), its
// head pinned in ask and its line ready to append; none for a working note.
func handoverRemoval(ctx context.Context, hqc hq.Client, stateDir string, target changeTarget, state hq.MateState, number int, branch string, ask *handoverAsk) (draftRemoval, error) {
	if !ask.Handover {
		return draftRemoval{}, nil
	}
	under, err := openBase(state, number)
	if err != nil {
		return draftRemoval{}, err
	}
	removal, err := carryDroppedParts(ctx, hqc, stateDir, target.AppID, number, titleIn(state, number), branch, under, ask.Heads)
	if err != nil {
		return draftRemoval{}, err
	}
	if removal.head != "" {
		ask.Heads[hq.RecipeRepo] = removal.head
	}
	if removal.line != "" {
		removal.line = " " + removal.line
	}
	return removal, nil
}

// titleIn is the title state gives change number, "" for none.
func titleIn(state hq.MateState, number int) string {
	if c, err := state.Change(number); err == nil && c != nil {
		return c.Title
	}
	return ""
}

// handoverTiers is what a hand-over (ask) of change number on branch writes to
// the tiers: the entries of the changes it includes (handoverIncludes), the
// parts it takes out (handoverRemoval), then the variables it brings
// (handoverValues), with their lines in order. A refusal ends with what the
// hand-over wrote before it: callerLines, then those lines.
func handoverTiers(ctx context.Context, hqc hq.Client, deps ops.LeaseDeps, httpClient ops.HTTPDoer, rt runtime.Info, work serverWork, target changeTarget, state hq.MateState, number int, branch string, ask *handoverAsk, callerLines []string) (draftCarry, error) {
	included, err := handoverIncludes(ctx, hqc, target, state, number, branch, ask)
	if err != nil {
		return draftCarry{}, refusedAfter(err, callerLines)
	}
	removal, err := handoverRemoval(ctx, hqc, deps.StateDir, target, state, number, branch, ask)
	if err != nil {
		return draftCarry{}, refusedAfter(err, append(callerLines, included.line))
	}
	carry, err := handoverValues(ctx, deps, httpClient, rt, work, target, state, number, branch, ask)
	if err != nil {
		return draftCarry{}, refusedAfter(err, append(callerLines, included.line, removal.line))
	}
	carry.line = included.line + removal.line + carry.line
	return carry, nil
}

// refusedAfter is err with what was written before it, for what is written
// stands.
func refusedAfter(err error, written []string) error {
	said := afterWords(written)
	var refused *platform.PlatformError
	if !errors.As(err, &refused) {
		return fmt.Errorf("%w%s", err, said)
	}
	after := *refused
	after.Message += said
	return &after
}

// afterWords is each of lines after one space, "" for none.
func afterWords(lines []string) string {
	var said strings.Builder
	for _, line := range lines {
		said.WriteString(spaced(strings.TrimSpace(line)))
	}
	return said.String()
}

// handoverValues is, for a hand-over (ask) of change number on branch, the
// variables it brings to the tiers (draftValues.carry), its head pinned in ask
// and its line ready to append; none for a working note.
func handoverValues(ctx context.Context, deps ops.LeaseDeps, httpClient ops.HTTPDoer, rt runtime.Info, work serverWork, target changeTarget, state hq.MateState, number int, branch string, ask *handoverAsk) (draftCarry, error) {
	if !ask.Handover {
		return draftCarry{}, nil
	}
	under, err := openBase(state, number)
	if err != nil {
		return draftCarry{}, err
	}
	draft := draftValues{number: number, title: titleIn(state, number), branch: branch, heads: ask.Heads, under: under}
	carry, err := draft.carry(ctx, deps, httpClient, rt, work, target.AppID)
	if err != nil {
		return draftCarry{}, err
	}
	if carry.head != "" {
		ask.Heads[hq.RecipeRepo] = carry.head
	}
	carry.line = spaced(carry.line)
	return carry, nil
}

// recipeBranchHanded says a handover pinned branch of the recipe repository
// at its head in heads as HQ holds it, and how the agent reads it; "" for a
// handover without the recipe repository.
func recipeBranchHanded(hqc hq.Client, appID, branch string, heads map[string]string) string {
	head, ok := heads[hq.RecipeRepo]
	if !ok {
		return ""
	}
	url, _ := hqc.RepoURL(appID, hq.RecipeRepo)
	return fmt.Sprintf(" The recipe repository %q went with it at %s, as HQ holds %q there, so it needs no copy or lease: zcp writes and keeps the tier entries of the parts the change adds or takes out and the values their callers reach them by, and the variables its code reads, and any other tier edit there is the one you pushed. To read it: %s.",
		hq.RecipeRepo, shortCommit(head), branch, hq.RecipeBranchRead(url, branch))
}

// handoverConfigRefusal refuses handing over the branch the copy holds while
// its zerops.yaml declares a key as a reference to itself (HC-SELFSHADOW) or
// fails the checks a deploy of a main's preview of repo runs
// (HC-ZEROPSCHECK) or those the Accept's build of change number makes
// (HC-PREVIEWCHECK), or loses a setup's containers note
// (handoverContainers); said is what those checks say without refusing. A copy
// holding another branch, or a file not read, refuses nothing: the Accept
// build reads the file.
func handoverConfigRefusal(ctx context.Context, deps ops.LeaseDeps, appID, repo string, number int, held descriptionCopy, asked ops.Affecting, born bornReader) (said handoverSaid, refusal error) {
	if deps.SSH == nil || held.checkout != "" {
		return handoverSaid{}, nil
	}
	file, body, err := ops.ReadRepoConfigFile(ctx, deps.SSH, held.name, held.root)
	if err != nil || file == "" {
		return handoverSaid{}, nil //nolint:nilerr // a file not read refuses nothing; the Accept build reads it
	}
	if refusal := handoverShadowRefusal(file, body); refusal != nil {
		return handoverSaid{}, refusal
	}
	said, refusal = handoverContainers(ctx, deps, appID, repo, held, asked, file, body)
	if refusal != nil {
		return handoverSaid{}, refusal
	}
	deploys, refusal := handoverDeployChecks(ctx, deps, appID, repo, file, body, readHandoverCopy(ctx, deps, repo, number, held, asked, born))
	said.reply += deploys
	return said, refusal
}

// stageGivenValues are the values a main's preview (serviceID) reads beside its
// setup's.
func stageGivenValues(ctx context.Context, deps ops.LeaseDeps, serviceID string) (stageGiven, error) {
	own, err := ops.FetchServiceUserEnvs(ctx, deps.Client, serviceID)
	if err != nil {
		return stageGiven{}, err
	}
	return givenBeside(ctx, deps, own)
}

// readBornStage is what brings stage, which the project does not run yet, to
// the merge of change number beside that change's own files.
func readBornStage(ctx context.Context, hqc hq.Client, appID string, state hq.MateState, number int, recipe hq.BuildRepo, repo, stage string) (bornStage, error) {
	own, entry, err := bornVariables(ctx, hqc, appID, recipe, stage)
	if err != nil {
		return bornStage{}, err
	}
	born := bornStage{own: own, entry: entry && recipe.Main != ""}
	change, err := state.Change(number)
	if err != nil || change == nil || change.Base == nil {
		return born, err
	}
	base, err := openBase(state, number)
	if err != nil {
		return born, err
	}
	scratch, err := hqc.OpenScratch(ctx, appID, repo)
	if err != nil {
		return born, err
	}
	defer scratch.Close()
	fetch := func() (string, bool, error) { return scratch.FetchVersion(ctx, base) }
	if base.Number == 0 {
		fetch = func() (string, bool, error) { return scratch.FetchTip(ctx, hqBase) } // what a settled base brought
	}
	tip, found, err := fetch()
	if err != nil || !found {
		return born, err
	}
	under, err := recipeSetupAt(ctx, scratch, tip)
	if err != nil {
		return born, err
	}
	born.base, born.under = change.Base.Number, under.ZeropsYAML
	return born, nil
}

// bornStageValues are the values a main's preview the project does not run yet
// reads beside its setup's once it is created: its tier entry's, and the calls
// zcp gives it by its dev pool's setup (dev), as the change that brings the
// stage declares them (stageCalls). This change brings it, by body, unless the
// Draft it starts on or main (before) declares that setup already; an entry on
// the recipe's main takes this change's calls too, since its hand-over writes
// them there.
func bornStageValues(ctx context.Context, deps ops.LeaseDeps, repo, before, body, dev string, at topology.StageRef, names wiring.Names, born bornReader) (stageGiven, error) {
	var read bornStage
	if born != nil {
		var err error
		if read, err = born(ctx, repo, at.Hostname); err != nil {
			return stageGiven{}, err
		}
	}
	given, err := givenBeside(ctx, deps, read.own)
	given.unborn = true
	// The pool's setup tells who brings the part, as it does for the Draft's tier (draftParts).
	setup := cmp.Or(dev, at.SetupName)
	switch {
	case !read.entry && declaresSetup(read.under, setup):
		body, given.comesWith = read.under, fmt.Sprintf("Draft #%d, which this one starts on,", read.base)
	case !read.entry && declaresSetup(before, setup):
		body, given.comesWith = before, defaultTrackedRef
	}
	maps.Copy(given.own, stageCalls(body, dev, at, names, given.own))
	return given, err
}

// declaresSetup reports whether body, a zerops.yaml, declares setup.
func declaresSetup(body, setup string) bool {
	doc, err := ops.ParseZeropsYmlContent([]byte(body), "")
	return err == nil && doc.FindEntry(setup) != nil
}

// givenBeside is own, a stage's variables, with the project's.
func givenBeside(ctx context.Context, deps ops.LeaseDeps, own []platform.ServiceEnvVar) (stageGiven, error) {
	given := stageGiven{own: map[string]string{}, shared: map[string]string{}}
	shared, err := inventory.FetchProjectEnvs(ctx, deps.Client, deps.ProjectID)
	if err != nil {
		return given, fmt.Errorf("read the project's variables: %w", err)
	}
	for _, row := range own {
		given.own[row.Key] = row.Content
	}
	for _, row := range shared {
		given.shared[row.Key] = row.Content
	}
	return given, nil
}

// handoverDeployChecks runs on body, the zerops.yaml kept as file, the checks
// a deploy runs (ops.ValidateZeropsYmlContent, then Zerops's own validation)
// for each main's preview of repo whose setup its pair records: what Zerops
// refuses, or the local check fails, refuses the hand-over in their words; the
// local check's warnings and a Zerops that does not answer are said. A part
// the change adds has no main's preview yet and an unrecorded setup is no
// hostname-shaped guess: the Accept build checks both. What the Accept build
// itself would refuse of held refuses here too (previewRefusal), for an added
// part as for any other. A call only this Mate's project answers refuses
// (stageNamesRefusal), and so does one its dev pool makes and its stage has no
// address of, or has one its build misses (callerRefusal), where what the merge
// gives an added part's stage counts as its own (bornStageValues), and an
// address of this project in the code (codeAddressRefusal).
func handoverDeployChecks(ctx context.Context, deps ops.LeaseDeps, appID, repo, file, body string, held handoverCopy) (string, error) {
	if deps.Client == nil {
		return "", nil
	}
	metas, err := workflow.ListServiceMetas(deps.StateDir)
	if err != nil {
		return "", nil //nolint:nilerr // no pair read checks nothing; the Accept build checks the file
	}
	var stages []topology.StageRef
	for _, stage := range reviewStages(metas, appID, repo) {
		if stage.SetupName != "" {
			stages = append(stages, stage)
		}
	}
	// A setup the branch no longer declares is a part the Draft takes out
	// (handoverRemoval removes its services), so no deploy checks it.
	if doc, err := ops.ParseZeropsYmlContent([]byte(body), ""); err == nil {
		stages = slices.DeleteFunc(stages, func(stage topology.StageRef) bool { return doc.FindEntry(stage.SetupName) == nil })
	}
	if len(stages) == 0 {
		return "", nil
	}
	unchecked := func(what string, err error) string {
		return fmt.Sprintf(" Zerops did not answer %s (%s), so %s was handed over without Zerops's check; the build that takes it in meets it.",
			what, maskReviewLogCredentials(platform.WordsOf(err)), file)
	}
	var names wiring.Names
	for _, meta := range metas {
		if meta.HQ != nil && meta.HQ.AppID == appID {
			names.Parts = append(names.Parts, meta.StageHostnames()...)
		}
	}
	services, err := ops.ListProjectServicesDirect(ctx, deps.Client, deps.ProjectID)
	if err != nil {
		return unchecked("which services the project runs", err), nil
	}
	if project, err := deps.Client.GetProject(ctx, deps.ProjectID); err == nil && project != nil {
		names.SubdomainHost = ops.ProjectSubdomainHost(ctx, deps.Client, project.SubdomainHost, services)
	}
	served := map[string][]string{}
	for _, meta := range metas {
		if meta.HQ != nil && meta.HQ.AppID == appID && meta.DevIsPool() {
			served[meta.Hostname] = meta.StageHostnames()
		}
	}
	if err := held.codeAddressRefusal(ctx, body, stages, names, served, services); err != nil {
		return "", err
	}
	var said []string
	answering := true // after one unanswered Zerops check, the later setups get zcp's own check only
	for _, stage := range stages {
		target, err := ops.FindService(services, stage.Hostname)
		pool := reviewPoolForStage(metas, appID, repo, stage.Hostname)
		if held.unread != nil && held.changes(stage.Hostname, target) {
			return "", platform.NewPlatformError(platform.ErrSSHFailed,
				fmt.Sprintf("Not handed over: %s of this copy did not read, so whether the Preview of %s would start is unknown (%v).", devsup.DeclarationPath, stage.Hostname, held.unread),
				"Hand over again.")
		}
		if refused := held.previewRefusal(ctx, body, stage, pool, target); refused != "" {
			return "", platform.NewPlatformError(platform.ErrInvalidZeropsYml,
				fmt.Sprintf("Not handed over: the Preview of %s would fail or show no app when the person accepts it: %s", stage.Hostname, refused),
				"Fix it in this copy, then commit, push and hand over again in this turn.")
		}
		if err != nil {
			added := held
			added.asked.Added = append(slices.Clone(held.asked.Added), hq.PartRef{Repo: repo, Part: stage.Hostname})
			given := func(ctx context.Context, before string) (stageGiven, error) {
				return bornStageValues(ctx, deps, repo, before, body, poolSetupOf(metas, pool), stage, names, held.born)
			}
			if err := added.stageNamesRefusal(ctx, file, body, poolSetupOf(metas, pool), true, stage, names); err != nil {
				return "", err
			}
			if err := added.callerRefusal(ctx, file, body, poolSetupOf(metas, pool), stage, names, given); err != nil {
				return "", err
			}
			continue
		}
		if err := held.stageNamesRefusal(ctx, file, body, poolSetupOf(metas, pool), false, stage, names); err != nil {
			return "", err
		}
		given := func(ctx context.Context, _ string) (stageGiven, error) {
			return stageGivenValues(ctx, deps, target.ID)
		}
		if err := held.callerRefusal(ctx, file, body, poolSetupOf(metas, pool), stage, names, given); err != nil {
			return "", err
		}
		warnings, err := ops.ValidateZeropsYmlContent([]byte(body), file, stage.SetupName, target.ServiceStackTypeInfo.ServiceStackTypeVersionName, ops.DeployClassCross)
		if err == nil && answering {
			err = ops.ValidatePreDeployContent(ctx, deps.Client, target, stage.SetupName, body)
		}
		var pe *platform.PlatformError
		if errors.As(err, &pe) && slices.Contains([]string{platform.ErrAuthRequired, platform.ErrAuthTokenExpired, platform.ErrPermissionDenied}, pe.Code) {
			// Zerops refused zcp, not the file: the hand-over goes on unchecked.
			said = append(said, fmt.Sprintf(" Zerops refused zcp's check of setup %s with %s (%s), so %s was handed over without Zerops's check; the build that takes it in meets it.",
				stage.SetupName, pe.Code, maskReviewLogCredentials(platform.WordsOf(err)), file))
			answering = false
			continue
		}
		refused := platform.ClassOf(err) == platform.ClassRefused || errors.As(err, &pe) && pe.Code == platform.ErrInvalidZeropsYml
		if err != nil && !refused {
			said = append(said, unchecked("its check of setup "+stage.SetupName, err))
			answering = false
			continue
		}
		if err != nil {
			return "", platform.NewPlatformError(platform.ErrInvalidZeropsYml,
				fmt.Sprintf("Not handed over: %s on this branch fails the check a deploy of %s (setup %s) runs: %s", file, stage.Hostname, stage.SetupName, platform.WordsOf(err)),
				"Fix "+file+" as the check says, then commit, push and hand over again.")
		}
		if len(warnings) > 0 {
			said = append(said, fmt.Sprintf(" %s, setup %s: %s.", file, stage.SetupName, strings.Join(warnings, "; ")))
		}
	}
	return strings.Join(said, ""), nil
}

// handoverShadowRefusal is the refusal of a hand-over whose zerops.yaml, body
// kept as file, declares a key of a setup as a reference to itself: stage and
// production read the literal `${KEY}` there, while a Draft's dev servers
// read the value the container inherits, so trying the Draft shows nothing
// wrong. nil when body declares none or does not parse.
func handoverShadowRefusal(file, body string) error {
	doc, err := ops.ParseZeropsYmlContent([]byte(body), file)
	var shadows map[string][]string
	if err == nil {
		shadows = ops.SetupSelfShadows(doc)
	}
	if len(shadows) == 0 {
		return nil
	}
	named := make([]string, 0, len(shadows))
	for _, key := range slices.Sorted(maps.Keys(shadows)) {
		named = append(named, fmt.Sprintf("%s (setup %s)", key, strings.Join(shadows[key], ", ")))
	}
	return platform.NewPlatformError(platform.ErrInvalidZeropsYml,
		fmt.Sprintf("Not handed over: %s on this branch declares %s as a reference to itself. Stage and production read the literal text there, while this Draft's dev servers read the value the container inherits, so trying the Draft does not show it.",
			cmp.Or(doc.File, file), strings.Join(named, ", ")),
		selfShadowWords(strings.Join(slices.Sorted(maps.Keys(shadows)), ", "))+" Then commit, push and hand over again.")
}

// describeWriteBound bounds what describe-change does past a cancelled call:
// the Draft's values (draftValuesBound), HQ's write until HQ answers it
// (hqAnswerWait) for its pictures and for its words, and what is read around
// them.
const describeWriteBound = draftValuesBound + 2*hqAnswerWait + 2*time.Minute

// handoverCallers readies a handover's Draft before HQ hears it, past every
// refusal zcp makes itself: the handover's parts decide the Draft's set
// (DP-44), and its changed parts the agent holds no copy of and its callers
// are leased within a budget (reportHandoverCopies
// then reads the copies). It returns the callers pass's lines; none for a
// working note.
func handoverCallers(ctx context.Context, httpClient ops.HTTPDoer, deps ops.LeaseDeps, rt runtime.Info, work serverWork, target changeTarget, ask *handoverAsk) []string {
	if ask == nil || !ask.Handover {
		return nil
	}
	callers := draftCallersFor(deps, httpClient, rt)
	if callers != nil {
		callers.work = work
	}
	return callers.passWithin(ctx, handoverCallersBudget, target.AppID, target.Branch, ask)
}

// reportHandoverCopies reads each copy of a handover's branch once its
// servers settle, so the Draft HQ shows from then on runs every caller at
// its address; nothing for a working note or outside a Mate.
func reportHandoverCopies(ctx context.Context, deps ops.LeaseDeps, rt runtime.Info, target changeTarget, ask *handoverAsk) {
	if ask != nil && ask.Handover && rt.MateEnabled {
		reportDraftCopies(ctx, deps, mate.StatusFilePath(), target.AppID, target.Branch)
	}
}

// workingNoteWords is describe-change's answer to a working note on the
// Draft name: saved, and nothing offered until the handover; a note that
// changed nothing leaves a handed-over Draft offered (standing).
func workingNoteWords(name string, workcopy descriptionCopy, standing hq.ChangeStanding) string {
	words := fmt.Sprintf("Working note saved on %s at %s. The Draft stays working: the person sees your running copy, and nothing is offered to take until the handover.", name, workflow.ShortEditHead(workcopy.head))
	if draft := standing.Draft; draft != nil && draft.Kind == hq.DraftReady {
		words = fmt.Sprintf("Working note saved on %s at %s. It changed nothing, so the handover stands and the person can still take the Draft.", name, workflow.ShortEditHead(workcopy.head))
	}
	if workcopy.dirty {
		words += fmt.Sprintf(" %s holds uncommitted work.", workcopy.name)
	}
	return words + ` When the requested work is done, commit and push it, then hand over with ` + workflow.HandoverCall(workcopy.name, workcopy.branch, "") + `.`
}

// describedPick is the change a describe writes on: the one open-change
// opened, by the name the state gives it, else the one target picks.
func describedPick(target changeTarget, fresh *hq.MateState, kept []workflow.HQChange, openedPick *changePick) (changePick, error) {
	pick, err := target.pick(fresh, kept, changeVerbDescribe)
	if openedPick == nil {
		return pick, err
	}
	name := openedPick.Name
	if pick.Number == openedPick.Number && pick.InState {
		name = pick.Name
	}
	opened := *openedPick
	opened.Name = name
	return opened, nil
}

// describedCopy is the copy a describe reads, as opened or read now, at the
// head the caller expects.
// describedTarget is the copy of the change a describe addresses (target,
// resolved unless err), else the answer refusing it: a Try no card opens,
// checked in the target's repository before HQ is asked anything, or no copy
// to describe.
func describedTarget(ctx context.Context, deps ops.LeaseDeps, hqc hq.Client, target changeTarget, err error, input WorkflowInput, openedCopy *descriptionCopy) (descriptionCopy, *mcp.CallToolResult) {
	var workcopy descriptionCopy
	if err == nil {
		if refusal := tryRefusal(input.Try, target.Repo); refusal != nil {
			return workcopy, convertError(refusal, WithRecoveryStatus())
		}
		workcopy, err = describedCopy(ctx, deps, target, input, openedCopy)
	}
	if err == nil {
		if refusal := trySetupRefusal(input.Try, target.Repo, knownSetups(ctx, deps.SSH, workcopy, input.Try)); refusal != nil {
			return workcopy, convertError(refusal, WithRecoveryStatus())
		}
	}
	if err != nil {
		// No copy of zcp's holds the setup repository's own edit, pushed
		// from the agent's shell: a describe of it is no Draft refusal.
		if answer, aimed := setupHandoverOnRefusal(deps.StateDir, input, func() hq.MateRead { return hqc.ReadMate(hq.MatePartChanges) }, describedSetupChange); aimed {
			return workcopy, answer
		}
		return workcopy, convertError(err, WithRecoveryStatus())
	}
	return workcopy, nil
}

func describedCopy(ctx context.Context, deps ops.LeaseDeps, target changeTarget, input WorkflowInput, openedCopy *descriptionCopy) (descriptionCopy, error) {
	workcopy := descriptionCopy{}
	if openedCopy != nil {
		workcopy = *openedCopy
	} else {
		read, err := readDescriptionCopy(ctx, deps, target, input.Service, true)
		if err != nil {
			return descriptionCopy{}, err
		}
		workcopy = read
	}
	if input.ExpectedHead != "" && !topology.NamesCommit(workcopy.head, input.ExpectedHead) {
		return descriptionCopy{}, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("The addressed copy moved from %s to %s before it could be described.", input.ExpectedHead, workcopy.head),
			"Run zcp where to find the requested revision. Describe it only on its own pushed branch.")
	}
	return workcopy, nil
}

// setupHandoverOnRefusal is a hand-over's answer — describe-change's, and
// open-change's before it asks HQ — where resolving its target or reading its
// copy refused, when it is aimed at a setup change: the agent pushes its own
// tier edit from its shell (group-recipe branch=), so no copy of zcp's ever
// holds it. It is aimed when setupOn finds the setup change on the branch
// named in HQ's state (describedSetupChange for a describe,
// openSetupChangeOn for an open); or, with no branch named and service
// naming the setup repository itself and no pair of that name, at the setup
// repository, whose open change it names when one is. aimed is false while
// the state is unread.
func setupHandoverOnRefusal(stateDir string, input WorkflowInput, read func() hq.MateRead, setupOn func(hq.MateRead, string) *hq.MateChange) (*mcp.CallToolResult, bool) {
	state := read()
	named := strings.TrimSpace(input.Branch)
	if branch, refusal := changeBranchOf(named); refusal == nil {
		if setup := setupOn(state, branch); setup != nil {
			return setupHandoverAnswer(input.Service, setup), true
		}
	}
	// A named branch is decided by the branch rule alone: work on it is
	// none of the setup repository's.
	if named != "" || !namesSetupRepository(stateDir, input.Service) {
		return nil, false
	}
	changes, err := state.Changes(hq.RecipeRepo)
	if err != nil {
		return nil, false
	}
	for i := range changes {
		if changes[i].State == hq.ChangeOpen && changes[i].Recipe() {
			return setupHandoverAnswer(input.Service, &changes[i]), true
		}
	}
	return setupHandoverAnswer(input.Service, nil), true
}

// describedSetupChange is the setup change a describe of branch means: this
// Mate's newest change on it in HQ's state, when that is its change in the
// setup repository, open or merged — HQ may merge it on the push, before the
// describe. A closed one, or newer work of a code repository on the branch,
// is none; so is an unread state.
func describedSetupChange(read hq.MateRead, branch string) *hq.MateChange {
	newest, err := read.ChangeOn("", branch)
	if err != nil || newest == nil || !newest.Recipe() || (newest.State != hq.ChangeOpen && newest.State != hq.ChangeMerged) {
		return nil
	}
	return newest
}

// namesSetupRepository is whether service names the setup repository itself:
// its name, while no pair of this Mate carries that name (lease aliases are
// <pool>-<n>, and wiring gives no pair so named a repository).
func namesSetupRepository(stateDir, service string) bool {
	if strings.TrimSpace(service) != hq.RecipeRepo {
		return false
	}
	meta, err := workflow.FindServiceMeta(stateDir, hq.RecipeRepo)
	return err == nil && meta == nil
}

// setupHandoverAnswer is the answer for a hand-over aimed at setup (nil: no
// setup change open): nothing to hand over, nothing opened or written, and no
// change named, so no reader takes it for a Draft handed over. A setup change
// takes no hand-over: HQ judges it on each push to its branch and counts it
// ready without a description (docs/spec-mate.md, "A tier edit of the Mate's
// own").
func setupHandoverAnswer(service string, setup *hq.MateChange) *mcp.CallToolResult {
	message := fmt.Sprintf("No setup change of this Mate is open in the setup repository %q, and its changes take no hand-over: HQ judges each on every push to its branch. Nothing was opened or written.", hq.RecipeRepo)
	if setup != nil {
		message = fmt.Sprintf("Setup change #%d needs no hand-over: HQ judges it on each push to its branch %q, without a description. Nothing was opened or written; zerops_workflow action=\"status\" shows where it stands. If %q holds code work, push it under another name and open its Draft there.", setup.Number, setup.Branch, setup.Branch)
	}
	return jsonResult(setupHandoverResult{Service: strings.TrimSpace(service), Message: message})
}

// setupHandoverResult is a setup hand-over's answer.
type setupHandoverResult struct {
	Service string `json:"service,omitempty"`
	Message string `json:"message"`
}

// describeInput reads a describe's words and title and checks its expected
// head's form.
func describeInput(input WorkflowInput) (text, title string, refusal *platform.PlatformError) {
	text, refusal = describeText(input)
	if refusal != nil {
		return "", "", refusal
	}
	title = strings.TrimSpace(input.Title)
	if refusal := describeTitleRefusal(title); refusal != nil {
		return "", "", refusal
	}
	if refusal := describeScopeRefusal(input); refusal != nil {
		return "", "", refusal
	}
	if strings.TrimSpace(input.Parts) != "" && !input.Handover.Bool() {
		return "", "", platform.NewPlatformError(platform.ErrInvalidParameter,
			"parts is said with a handover: a working note states no parts.", `Pass parts="<part>,…" with handover=true once the work is done.`)
	}
	if input.ExpectedHead != "" && !topology.IsCommitRef(input.ExpectedHead) {
		return "", "", platform.NewPlatformError(platform.ErrInvalidParameter,
			"expectedHead must be a Git commit ID, whole or abbreviated to at least 7 hex digits.", "Pass the commit you pushed for this draft.")
	}
	return text, title, nil
}

// descriptionWriteFailure preserves only words that can still be put on this change.
func descriptionWriteFailure(stateDir string, ref changeRef, result changeDescriptionResult, name string, words workflow.ChangeDescription, head, address string, err, keepErr error, readStep func() workflow.EditStep, handover, tried bool, callerLines []string) *mcp.CallToolResult {
	// What was written before HQ was asked stands: every answer ends with it.
	callers := afterWords(callerLines)
	standingFirst := fmt.Sprintf("Read the change's standing with zerops_workflow action=status first. "+
		"If %s stands handed over, merged or closed, it is done. "+
		"Otherwise check the running copies again, then hand over what they hold now.", name)
	var refused *hq.RefusedError
	if handover && errors.Is(err, errEditLost) {
		reason := "HQ did not acknowledge the retry"
		if errors.As(err, &refused) {
			reason = fmt.Sprintf("HQ refused the retry (%s)", hqRefusalWords(refused))
		}
		result.Kept = keepErr == nil
		result.Message = fmt.Sprintf("The first answer to the handover of %s was lost. %s, so whether it was taken is not known. ", name, reason) + standingFirst + callers
		return jsonResult(result)
	}
	if errors.As(err, &refused) && refused.Reason == "head_moved" && keepErr == nil {
		result.Message = fmt.Sprintf("HQ refused the description of %s because its head moved. The words remain kept for commit %s. Next step is %s.", name, head, readStep().Words()) + callers
		return jsonResult(result)
	}
	// HQ takes no added work while a build of the change is queued or
	// running, and takes nothing of the hand-over (HC-SCOPE).
	if errors.As(err, &refused) && refused.Status == http.StatusConflict && refused.Reason == reasonBuildOpen {
		return convertError(causedError(err, platform.ErrPrerequisiteMissing,
			fmt.Sprintf("HQ took nothing of the hand-over of %s while its build %s is queued or running.", name, cmp.Or(refused.BuildID, "(unnamed)"))+callers,
			"Wait for that build's end, then call describe-change again with the same input."), WithRecoveryStatus())
	}
	var gone *picturesGoneError
	if errors.As(err, &gone) {
		forgetChangeDescription(stateDir, ref, words)
		return convertError(causedError(err,
			platform.ErrInvalidParameter,
			fmt.Sprintf("Nothing was written onto %s (%v). %s", name, err, keptPicturesSentence(stateDir, ref.pictureTarget()))+callers,
			pictureRetakeSuggestion,
		), WithRecoveryStatus())
	}
	if errors.Is(err, errCannotAttach) {
		forgetChangeDescription(stateDir, ref, words)
		return convertError(causedError(err,
			platform.ErrPrerequisiteMissing,
			fmt.Sprintf("Nothing was written onto %s (%v). HQ refused the picture and the description was dropped.", name, err)+callers,
			"Describe the work again without that picture. "+pictureRetakeSuggestion,
		), WithRecoveryStatus())
	}
	if errors.Is(err, hq.ErrHandoverUnacknowledged) {
		return convertError(causedError(err, platform.ErrAPIError,
			fmt.Sprintf("%s was not handed over: %v.", name, err)+callers,
			"Tell the person HQ did not take the handover; the Draft stays as it is."), WithRecoveryStatus())
	}
	// An edit HQ judges invalid is refused again as it stands: HQ owns what a
	// Try admits, so its reason is the agent's to act on (HC-TRY-REFUSED).
	if errors.As(err, &refused) && refused.Status == http.StatusBadRequest {
		reason, said := strings.ReplaceAll(cmp.Or(refused.Reason, refused.Code), "_", " "), ""
		if tried {
			said = " HQ judges the Try: change the item it names (its path, setup or caption), or give the description again without try."
		}
		if words := tryRefusedWords(refused); words != "" {
			reason, said = words, " HQ judges the Try: change that, or give the description again without try."
		}
		return convertError(causedError(err, platform.ErrInvalidParameter,
			fmt.Sprintf("HQ refused the description of %s as it stands (%s), so nothing was written onto it; the same input is refused again.%s", name, reason, said)+callers,
			"Change what HQ names, then call describe-change again."), WithRecoveryStatus())
	}
	if keepErr != nil {
		return convertError(fmt.Errorf("HQ did not take the description of %s (%w), and it could not be kept either: %w%s", name, err, keepErr, callers), WithRecoveryStatus())
	}
	refusal := accessRefusal(err)
	switch {
	case refusal != "":
		result.Message = fmt.Sprintf("The description of %s was kept because HQ refused this Mate's access (%s). "+
			"Call describe-change again with the same input once access is back. If HQ still refuses access, tell the person.", name, refusal)
	case errors.Is(err, errPictureUnserved):
		result.Message = fmt.Sprintf("Nothing was written onto %s and nothing was handed over: HQ did not answer for a picture of it for two minutes (%s). The words are kept. "+
			"Call describe-change again with the same input once HQ answers. If it still does not, tell the person HQ is not answering.", name, hqNotServingWords(err))
	case handover && !hqAnswered(err):
		// A handover's answer that never came may have been taken: the same
		// input again reads the copies afresh and could offer heads the
		// person never saw offered, so standing is read first.
		result.Message = fmt.Sprintf("HQ did not confirm the handover of %s for two minutes (%s), so whether it was taken is not known. ", name, hqNotServingWords(err)) + standingFirst
	case !hqAnswered(err):
		result.Message = fmt.Sprintf("HQ at %s did not confirm the description of %s for two minutes (%s). The words are kept for this commit. "+
			"Call describe-change again with the same input once HQ answers. If it still does not, tell the person HQ is not answering.",
			address, name, hqNotServingWords(err))
	case errors.As(err, &refused):
		result.Message = fmt.Sprintf("HQ refused the description of %s (%s). The words are kept. Read the change's standing with zerops_workflow action=status before trying again.", name, hqRefusalWords(refused))
	default:
		result.Message = fmt.Sprintf("HQ did not take the description of %s (%v). The words are kept. Call describe-change again with the same input.", name, err)
	}
	result.Message += callers
	return jsonResult(result)
}

// changeRef is one change of the Mate's in HQ: appID's change number, and
// the repository the step reaching it works in.
type changeRef struct {
	AppID, Repo string
	Number      int
}

// pictureTarget is how the picture store names the change.
func (r changeRef) pictureTarget() string { return workflow.PictureTarget(r.AppID, r.Number) }

// describedWhere names where a describe looked for its change: the branch
// named, or the repository.
func describedWhere(target changeTarget) string {
	if target.Branch != "" {
		return fmt.Sprintf("on the branch %q in %q", target.Branch, target.Repo)
	}
	return fmt.Sprintf("on %q", target.Repo)
}

// learnDescribedLandings learns what became of the ledger's changes the
// describe could mean — the one on its branch, or, no branch named, any of
// the repository's — and says it of those no longer open (learnChangeLanding);
// "" when every one is open. Words are never put on another change then:
// with no branch named, which one they were for is the Mate's to say. place
// is where the repository's git runs.
func learnDescribedLandings(stateDir string, target changeTarget, kept []workflow.HQChange, state hq.MateState, place repoRoute) string {
	var learned []string
	for _, c := range kept {
		if target.Branch != "" && c.Branch != target.Branch {
			continue
		}
		if line := learnChangeLanding(stateDir, c, state, target.Repo, place); line != "" {
			learned = append(learned, sentenceOf(line))
		}
	}
	return strings.Join(learned, " ")
}

// stillOpenWords names, for a describe that named no branch, the changes
// still open in the repository and the call that describes each; "" when a
// branch was named or none is open.
func stillOpenWords(target changeTarget, state hq.MateState) string {
	if target.Branch != "" {
		return ""
	}
	open, err := target.openCandidates(&state, nil)
	if err != nil || len(open) == 0 {
		return ""
	}
	named := make([]string, 0, len(open))
	for _, c := range open {
		named = append(named, fmt.Sprintf("%s with zerops_workflow action=\"describe-change\" branch=%q description=\"…\"", c.Name, c.Branch))
	}
	return " If they are for work still open, you can describe " + strings.Join(named, ", or ") + "."
}

// describedChangeGone is what a describe says when the change it is about to
// write was forgotten while it waited for the change: a pass learned it
// merged or closed meanwhile. "" when it is still kept, or was not kept
// before the wait.
func describedChangeGone(stateDir string, target changeTarget, pick changePick, keptBefore []workflow.HQChange) string {
	if !slices.ContainsFunc(keptBefore, func(c workflow.HQChange) bool { return c.Number == pick.Number }) {
		return ""
	}
	if _, found, err := workflow.ReadHQChange(stateDir, target.AppID, pick.Number); err != nil || found {
		return ""
	}
	return fmt.Sprintf("The description of %s in %q was not written because it is no longer open. If these words describe new work, describe its draft once it is open.",
		pick.Name, target.Repo)
}

// describeText prepares the words carried by the addressed revision, "" for
// the ones the change holds.
func describeText(input WorkflowInput) (string, *platform.PlatformError) {
	text := strings.TrimSpace(input.Description)
	if strings.ContainsRune(text, 0) {
		return "", platform.NewPlatformError(
			platform.ErrInvalidParameter,
			"The description holds a NUL character, which no description keeps.",
			"Pass the words without it.",
		)
	}
	if refusal := describeLengthRefusal(text); refusal != nil {
		return "", refusal
	}
	if refusal := draftShotsRefusal(input.Shoot); refusal != nil {
		return "", refusal
	}
	return text, nil
}

// replacedMaxRunes bounds what an answer repeats of a replaced description.
const replacedMaxRunes = 1500

// wordsOver is a description a describe writes: its text, the title and the
// Try kept with the change's own words, and the held lines it takes away.
type wordsOver struct {
	text, title, replaced string
	try                   []hq.TryItem
	// held: the words are the change's own, written for the commits heads,
	// by repository; nil heads where nothing says which commits.
	held  bool
	heads map[string]string
}

// refusedAt refuses the change's own words, quoted, at any commits but the
// ones they were written for: nobody has read them against that work.
func (w wordsOver) refusedAt(branch string, heads map[string]string) error {
	if !w.held || maps.Equal(w.heads, heads) {
		return nil
	}
	since := "was pushed to or got a working note since its description was written"
	if len(w.heads) > 0 {
		since = fmt.Sprintf("is at %s, and its description was written for %s", headsWords(heads), headsWords(w.heads))
	}
	return platform.NewPlatformError(
		platform.ErrInvalidParameter,
		fmt.Sprintf("The change on %q %s: nothing was written. It says:\n\n%s", branch, since, w.text),
		"Pass it as description, each line made true of the work as it is now.",
	)
}

// tryItems is the Try the call gives, else the one kept with the words.
func (w wordsOver) tryItems(given []TryPage, repo string) []hq.TryItem {
	if len(given) == 0 && len(w.try) > 0 {
		return w.try
	}
	return tryItems(given, repo)
}

// wordsOverHeld is what a describe writes on this Mate's open change of
// target: text, or the change's own words, title and Try when the call gives
// none (heldWords). The change's own are written only at the commits they were
// written for, target.Repo's at head: elsewhere they are quoted. They lose the
// pictures at their end when the call takes new ones (shoots). A failed read
// refuses only the call that gave no text.
func wordsOverHeld(ctx context.Context, hqc hq.Client, stateDir string, target changeTarget, head, text string, shoots bool) (wordsOver, error) {
	change, err := hqc.Bounded(hqConnectBound, hqCallTimeout).OpenChangeOnBranch(ctx, target.Repo, target.Branch)
	var held wordsOver
	var pins map[string]string
	if err == nil && change != nil {
		pins = notePins(change.Heads(), target.Repo, head)
		held = heldWords(*change, changesIn(hqChanges(stateDir), target.AppID, target.Repo))
	}
	if shoots {
		held.text = withoutEndPictures(held.text)
	}
	switch {
	case text != "":
		return wordsOver{text: text, replaced: linesWithout(held.text, text)}, nil
	case err != nil:
		return wordsOver{}, fmt.Errorf("the call gives no description, and the one the change holds was not read: %w", err)
	case held.text == "":
		return wordsOver{}, platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf(`HQ shows no description for the change on %q: none was written, or it was pushed to or got a working note since. Pass description="…" in markdown.`, target.Branch),
			"Say what the change does and why, and how you checked it.",
		)
	}
	return held, held.refusedAt(target.Branch, pins)
}

// heldWords is the newest description of change: the one the ledger (kept)
// holds because HQ did not confirm it, else HQ's own, else the one HQ hides
// since a push or a working note, whose commits it does not name. Where no
// Draft stands its Try is the accepted version's.
func heldWords(change hq.Change, kept []workflow.HQChange) wordsOver {
	words := wordsOver{held: true, text: strings.TrimSpace(change.Body), heads: change.Heads(), try: descriptionTry(change)}
	if change.Revision != nil && words.text == "" {
		words.text, words.heads = strings.TrimSpace(change.Revision.HeldBody), nil
	}
	for _, c := range kept {
		if c.Number == change.Number && c.Description != nil {
			words.text, words.title, words.heads = c.Description.Text, c.Description.Title, c.Description.Heads
			if c.Description.Try != nil {
				words.try = *c.Description.Try
			}
		}
	}
	return words
}

// headsWords names each repository of heads with its commit, by repository.
func headsWords(heads map[string]string) string {
	words := make([]string, 0, len(heads))
	for _, repo := range slices.Sorted(maps.Keys(heads)) {
		words = append(words, repo+" "+shortCommit(heads[repo]))
	}
	return strings.Join(words, ", ")
}

// withoutEndPictures is text without the picture lines it ends with.
func withoutEndPictures(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for len(lines) > 0 && (strings.TrimSpace(lines[len(lines)-1]) == "" || isPictureLine(lines[len(lines)-1])) {
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines, "\n")
}

// pictureLine is a line of pictures alone, as HQ holds one or as the agent
// writes it.
var pictureLine = regexp.MustCompile(`^(?:(?:<img (?:[^>"]|"[^"]*")*>|!\[.*?\]\([^)]*\))\s*)+$`)

// isPictureLine: line holds pictures and no words beside them.
func isPictureLine(line string) bool { return pictureLine.MatchString(strings.TrimSpace(line)) }

// linesWithout is held's lines that text does not carry, cut at
// replacedMaxRunes. A picture's line and one a hand-over wrote are left out:
// the next replaces them.
func linesWithout(held, text string) string {
	var gone []string
	for line := range strings.Lines(held) {
		line = strings.TrimSpace(line)
		if line != "" && !isPictureLine(line) && !oneContainerLine.MatchString(line) && !draftValuesLine.MatchString(line) && !draftMatesLine.MatchString(line) && !strings.Contains(text, line) {
			gone = append(gone, line)
		}
	}
	lines := []rune(strings.Join(gone, "\n"))
	if len(lines) > replacedMaxRunes {
		return string(lines[:replacedMaxRunes]) + "…"
	}
	return string(lines)
}

// describeLengthRefusal refuses words longer than a change's description
// holds, the pictures shoot adds included.
func describeLengthRefusal(text string) *platform.PlatformError {
	if n := utf8.RuneCountInString(text); n > changeDescriptionMaxRunes {
		return platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("The description is %d characters long; a change's description holds at most %d.", n, changeDescriptionMaxRunes),
			"Keep it to what the change does and why, and how you checked it — logs and long output belong in the conversation, not in the review.",
		)
	}
	return nil
}

// describeKnownPictures checks the pictures text shows for the change
// target, then pictures the pages shots names (withDraftShots).
func describeKnownPictures(ctx context.Context, deps ops.LeaseDeps, change changeTarget, workcopy descriptionCopy, shots []DraftShot, text, target string) (string, string, error) {
	if refusal := describePicturesRefusal(deps.StateDir, text, target); refusal != nil {
		return "", "", refusal
	}
	return withDraftShots(ctx, deps, change, workcopy, shots, text, target)
}

// describePicturesRefusal refuses words that show a picture the change target
// (workflow.PictureTarget) cannot show — none kept, or one kept only as the
// address of another change's attachment — or, as itself, a store that cannot
// be read. Nil when every picture can go on.
func describePicturesRefusal(stateDir, text, target string) error {
	missing, err := missingPictures(stateDir, text, target)
	if err != nil {
		return fmt.Errorf("read this Mate's pictures: %w", err)
	}
	if len(missing) == 0 {
		return nil
	}
	return platform.NewPlatformError(
		platform.ErrInvalidParameter,
		fmt.Sprintf("The description shows %s, and this Mate keeps no such picture. %s",
			strings.Join(missing, ", "), keptPicturesSentence(stateDir, target)),
		pictureRetakeSuggestion,
	)
}

// describeTitleRefusal refuses a title no change can carry: more than one
// line, a NUL, or longer than HQ keeps. Nil for "" — no title given — and for
// one that can go on.
func describeTitleRefusal(title string) *platform.PlatformError {
	switch {
	case strings.ContainsRune(title, 0):
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			"The title holds a NUL character, which no title keeps.", "Pass the title without it.")
	case strings.ContainsAny(title, "\r\n"):
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			"The title is more than one line; a change's title is one line.",
			"Say what this repository's change does in a few words; the rest belongs in the description.")
	case utf8.RuneCountInString(title) > changeTitleRunes:
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("The title is %d characters long; a change's title holds at most %d.", utf8.RuneCountInString(title), changeTitleRunes),
			"Say what this repository's change does in a few words; the rest belongs in the description.")
	}
	return nil
}

// noRepositoryYet is what to do for a pair with no repository in HQ yet.
const noRepositoryYet = `A pair gets its repository once this Mate is in an application in HQ. Then push a branch of your own and open a draft with zerops_workflow action="open-change".`

// keepChangeDescription keeps words with the change they were written for in
// the ledger, recording the change on its branch when the ledger did not keep
// it yet.
func keepChangeDescription(stateDir string, ref changeRef, pick changePick, words workflow.ChangeDescription) error {
	if err := workflow.UpsertHQChange(stateDir, ref.AppID, ref.Number, func(c *workflow.HQChange, existed bool) error {
		if !existed {
			c.Repos, c.Branch, c.Title, c.Source = []string{ref.Repo}, pick.Branch, pick.Title, workflow.HQChangeFromState
		}
		c.Description = &words
		return nil
	}); err != nil {
		return fmt.Errorf("keep the description of #%d: %w", ref.Number, err)
	}
	return nil
}

// putChangeDescription sets words as the change's description — its pictures
// attached to the change first (changeBody) — with its Try, and its title when
// it has one: a working note, or with ask the handover of the revision at
// ask's heads, which HQ answers with its acknowledgement. Once HQ takes it,
// the words the ledger kept are forgotten, unless newer ones were kept
// meanwhile, which stay for the next put. Nothing is written when a picture
// could not be attached: never a description with a broken picture. The edit
// is made until HQ answers it; lost is writeToHQ's.
func putChangeDescription(ctx context.Context, hqc hq.Client, stateDir string, ref changeRef, words workflow.ChangeDescription, ask *handoverAsk) (answer hq.Change, lost bool, err error) {
	hqc = hqc.Once().Bounded(hqConnectBound, hqCallTimeout)
	body, err := changeBody(ctx, hqc, stateDir, ref, words.Text)
	if err != nil {
		return hq.Change{}, false, err
	}
	edit := descriptionEdit(body, words.Title, ask)
	edit.Try = words.Try
	branch := ""
	if ask != nil {
		branch = ask.Branch
	}
	answer, lost, err = editAtHQ(ctx, hqc, ref, branch, edit)
	if lost && err != nil && hqAnswered(err) {
		return hq.Change{}, lost, fmt.Errorf("%w: %w", errEditLost, err)
	}
	if err != nil {
		return hq.Change{}, lost, err
	}
	forgetChangeDescription(stateDir, ref, words)
	return answer, lost, nil
}

// editAtHQ writes edit onto ref, the change on branch, until HQ answers it;
// lost is writeToHQ's. A handover said twice ends the Accept a failed build
// kept, so after a try without an answer the change is read before the next:
// one HQ holds as handed over is the answer. The heads stay the first try's.
func editAtHQ(ctx context.Context, hqc hq.Client, ref changeRef, branch string, edit hq.ChangeEdit) (answer hq.Change, lost bool, err error) {
	hqc = hqc.Once().Bounded(hqConnectBound, hqCallTimeout)
	unheard := false
	lost, err = writeToHQ(ctx, func(ctx context.Context) error {
		if unheard && edit.Handover {
			held, err := hqc.OpenChangeOnBranch(ctx, ref.Repo, branch)
			if err != nil {
				return err
			}
			if held != nil && held.Number == ref.Number && handoverTaken(*held, edit) {
				answer = *held
				answer.Handover = &hq.Handover{Heads: edit.ExpectedHeads, At: held.UpdatedAt}
				return nil
			}
		}
		var err error
		answer, err = hqc.EditChange(ctx, ref.Number, edit)
		unheard = unheard || err != nil && !hqNotConnected(err)
		return err
	})
	return answer, lost, err
}

// handoverTaken reports whether HQ holds change as edit hands it over: its
// heads described, or accepted since, with edit's words. HQ answers no parts,
// so parts alone tell nothing.
func handoverTaken(change hq.Change, edit hq.ChangeEdit) bool {
	var try []hq.TryItem
	switch {
	case !maps.Equal(change.Heads(), edit.ExpectedHeads):
		return false
	case change.Revision != nil:
		if change.Revision.State != hq.RevisionReady {
			return false
		}
		try = change.Revision.Try
	case change.AcceptedVersion == nil || slices.ContainsFunc(change.Repos, func(r hq.ChangeRepo) bool {
		return r.Head != nil && (r.AcceptedHead == nil || *r.AcceptedHead != *r.Head)
	}):
		return false
	default:
		try = change.AcceptedVersion.Try
	}
	return sameWords(*edit.Body, change.Body) &&
		(edit.Title == nil || *edit.Title == change.Title) &&
		(edit.Try == nil || slices.Equal(*edit.Try, try)) &&
		(edit.Combine == nil || slices.Equal(slices.Sorted(slices.Values(*edit.Combine)), change.Combines))
}

// sameWords reports whether HQ, holding held, took sent: HQ drops a leading
// "What it does" heading from a description.
func sameWords(sent, held string) bool {
	sent, held = strings.TrimSpace(sent), strings.TrimSpace(held)
	first, rest, _ := strings.Cut(sent, "\n")
	return sent == held || strings.HasPrefix(first, "#") &&
		strings.EqualFold(strings.Trim(first, "#: \t\r"), "what it does") && strings.TrimSpace(rest) == held
}

// handoverAsk is a handover's own members: the complete set of the change's
// heads as the Mate's copies stand, and the parts the work changes as the
// agent states them.
type handoverAsk struct {
	Heads map[string]string
	// Branch is the change's branch.
	Branch string
	Parts  []hq.PartRef
	// Handover hands the revision over; without it the words are a
	// working note pinned to Heads.
	Handover bool
	// Scope and Combine are the handover's scope and the change's declared
	// combination (hq.ChangeEdit); nil Combine leaves HQ's as it is.
	Scope   string
	Combine *[]int
}

// apart is a as it stands now, its heads its own: the handover goes on writing
// them beside a pass that reads them. Nil for none.
func (a *handoverAsk) apart() *handoverAsk {
	if a == nil {
		return nil
	}
	own := *a
	own.Heads = maps.Clone(a.Heads)
	return &own
}

// noteAsk pins a working note on change number to the revision as HQ holds
// it, repo's at head, the commit of the copy the words describe.
func noteAsk(state hq.MateState, number int, repo, head string) (*handoverAsk, error) {
	c, err := state.Change(number)
	if err != nil {
		return nil, hqUnread("which heads the change has", err)
	}
	var held map[string]string
	if c != nil {
		held = c.Heads()
	}
	return &handoverAsk{Heads: notePins(held, repo, head)}, nil
}

// notePins are the heads a working note pins: held, HQ's own of the change,
// with repo's at head.
func notePins(held map[string]string, repo, head string) map[string]string {
	pins, _ := revisionPins(held, repo, head, func(other string) (string, bool) { return held[other], true })
	return pins
}

// revisionPins are the heads a description of a change pins: each
// repository HQ holds a head of the change in (held), at the Mate's copy of
// it, target's at head. HQ's revision leaves out a repository whose branch
// stands at its main, so a pin does too; with none held, target's alone.
// missing names a held repository with no copy.
func revisionPins(held map[string]string, target, head string, copyHead func(repo string) (string, bool)) (map[string]string, []string) {
	if len(held) == 0 {
		return map[string]string{target: head}, nil
	}
	pins := make(map[string]string, len(held))
	var missing []string
	for repo := range held {
		if repo == target {
			pins[repo] = head
			continue
		}
		copied, ok := copyHead(repo)
		if !ok {
			missing = append(missing, repo)
			continue
		}
		pins[repo] = copied
	}
	slices.Sort(missing)
	return pins, missing
}

// handoverHeads are the heads a handover of change number names, copies, which
// holds the addressed copy, gaining the others it reads by repository: each
// repository the change touches, at the head of the Mate's own copy of the
// branch there — the addressed copy for target's repository. A repository
// the Mate holds no copy of is refused by name, never filled from HQ's read:
// the handover states what the Mate's copies hold. The recipe repository is
// the one exception: a Draft's tier entries there are zcp's own write
// (pooledBirth) or the agent's push from its own shell (group-recipe
// branch=), which no copy holds, so its branch is pinned as HQ holds it.
func handoverHeads(ctx context.Context, deps ops.LeaseDeps, state hq.MateState, number int, target changeTarget, copies map[string]descriptionCopy) (heads map[string]string, err error) {
	addressed := copies[target.Repo]
	if refusal := handoverCopyRefusal(addressed); refusal != nil {
		return nil, refusal
	}
	c, err := state.Change(number)
	if err != nil {
		return nil, hqUnread("which repositories the change touches", err)
	}
	var held map[string]string
	if c != nil {
		held = c.Heads()
	}
	var dirty []string
	// The addressed commit is in every handover, also where HQ holds no head
	// of that repository yet: HQ then refuses it, never offers without it.
	if held != nil {
		held[target.Repo] = cmp.Or(held[target.Repo], addressed.head)
	}
	heads, missing := revisionPins(held, target.Repo, addressed.head, func(repo string) (string, bool) {
		if repo == hq.RecipeRepo {
			return held[repo], true
		}
		other, found := copyIn(ctx, deps, target.AppID, repo, addressed.branch)
		if !found {
			return "", false
		}
		if other.dirty {
			dirty = append(dirty, repo)
		}
		copies[repo] = other
		return other.head, true
	})
	if len(dirty) > 0 {
		slices.Sort(dirty)
		return nil, uncommittedHandover(fmt.Sprintf("the copy of %q in %s holds uncommitted work", addressed.branch, strings.Join(dirty, ", ")))
	}
	if len(missing) > 0 {
		return nil, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("Nothing was handed over: this Mate holds no readable copy of %q in %s, which the change touches.", addressed.branch, strings.Join(missing, ", ")),
			fmt.Sprintf("zerops_lease action=acquire branch=%q in that repository's pool, check that the work there is committed and pushed, then hand over again.", addressed.branch))
	}
	return heads, nil
}

// statedParts resolves preview hostnames and aliases within the change's repositories.
// Omission selects all parts. The string [] selects none.
func statedParts(stateDir, appID string, state hq.MateState, number int, heads map[string]string, stated string) ([]hq.PartRef, error) {
	if strings.TrimSpace(stated) == "[]" {
		return []hq.PartRef{}, nil
	}
	var names []string
	for name := range strings.SplitSeq(stated, ",") {
		if name = strings.TrimSpace(name); name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil, nil
	}
	repos := slices.Collect(maps.Keys(heads))
	if c, err := state.Change(number); err == nil && c != nil {
		for _, r := range c.Repos {
			if !slices.Contains(repos, r.Repo) {
				repos = append(repos, r.Repo)
			}
		}
	}
	slices.Sort(repos)
	metas, err := workflow.ListServiceMetas(stateDir)
	if err != nil {
		return nil, fmt.Errorf("read the pairs that record the change's parts: %w", err)
	}
	var known []hq.PartRef
	for _, repo := range repos {
		for _, stage := range reviewStages(metas, appID, repo) {
			known = append(known, hq.PartRef{Repo: repo, Part: stage.Hostname})
		}
	}
	parts := make([]hq.PartRef, 0, len(names))
	var unknown []string
	for _, name := range names {
		named := partsNamed(metas, appID, known, name)
		if len(named) != 1 {
			unknown = append(unknown, name)
			continue
		}
		if !slices.Contains(parts, named[0]) {
			parts = append(parts, named[0])
		}
	}
	if len(unknown) == 0 {
		return parts, nil
	}
	may := make([]string, 0, len(known))
	for _, p := range known {
		may = append(may, p.Part)
	}
	suggestion := "Leave parts out: the handover then names every part of the repositories the change touches."
	if len(may) > 0 {
		suggestion = fmt.Sprintf("State only parts of the change's repositories, by their main's preview: %s.", strings.Join(may, ", "))
	}
	return nil, platform.NewPlatformError(platform.ErrInvalidParameter,
		fmt.Sprintf("Nothing was handed over: the change's repositories have no part named %s.", strings.Join(unknown, ", ")), suggestion)
}

// partsNamed are the parts of known that name means: the part whose main's
// preview has that hostname, else every part whose dev half, setup or
// repository has that name.
func partsNamed(metas []*workflow.ServiceMeta, appID string, known []hq.PartRef, name string) []hq.PartRef {
	var named []hq.PartRef
	for _, part := range known {
		if part.Part == name {
			return []hq.PartRef{part}
		}
		if part.Repo == name || slices.ContainsFunc(metas, func(meta *workflow.ServiceMeta) bool {
			return !reviewPairOutside(meta, appID, part.Repo) && slices.ContainsFunc(meta.Stages, func(stage topology.StageRef) bool {
				return stage.Hostname == part.Part && (name == meta.Hostname || name == stage.SetupName || name == meta.PrimarySetupName)
			})
		}) {
			named = append(named, part)
		}
	}
	return named
}

// handoverCopyRefusal refuses a handover from a copy that does not run the
// commit it would offer: a classic copy holding another branch at another
// commit, or one with uncommitted work. A handover offers only what the
// agent stands on, so nothing is sent to HQ; a working note offers nothing
// and is not refused.
func handoverCopyRefusal(addressed descriptionCopy) error {
	if !addressed.servesDraft() {
		return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("Nothing was handed over: %s holds %q, not %q, so its running copy is not the work this handover would offer.", addressed.name, addressed.checkout, addressed.branch),
			fmt.Sprintf("Check out %q in %s (or acquire its lease), check the running copy, then hand over again.", addressed.branch, addressed.name))
	}
	if addressed.dirty {
		return uncommittedHandover(fmt.Sprintf("%s holds uncommitted work", addressed.name))
	}
	return nil
}

// uncommittedHandover is the refusal of a handover from a copy with
// uncommitted work: the person would see work the handover does not offer.
func uncommittedHandover(what string) error {
	return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		fmt.Sprintf("Nothing was handed over: %s, which the handed-over commit would not hold.", what),
		"Commit and push the work that belongs to the change (discard what does not), then hand over that commit.")
}

// copyIn is the Mate's own copy of branch in repo as Git reads it, a lease of
// it, else a classic dev service holding it; found is false where no copy
// holds the branch.
func copyIn(ctx context.Context, deps ops.LeaseDeps, appID, repo, branch string) (held descriptionCopy, found bool) {
	if deps.SSH == nil {
		return descriptionCopy{}, false
	}
	var copies []descriptionCopy
	if leases, err := ops.LeaseBranches(deps.StateDir); err == nil {
		for _, lease := range leases {
			if ref, placed := copyRepo(nil, &lease); placed && ref.AppID == appID && ref.Repo == repo && lease.Branch == branch {
				copies = append(copies, descriptionCopy{name: lease.Alias, root: ops.LeaseWorkDir, lease: true, pool: lease.Pool, acquiredAt: lease.AcquiredAt})
			}
		}
	}
	if metas, err := workflow.ListServiceMetas(deps.StateDir); err == nil {
		for _, meta := range metas {
			if hqPairWired(meta) && meta.HQ.AppID == appID && meta.HQ.Repo == repo && !meta.DevIsPool() {
				copies = append(copies, descriptionCopy{name: meta.Hostname, root: cmp.Or(supervisorRoot(deps.StateDir, meta.Hostname), ops.DevRepoRoot)})
			}
		}
	}
	for _, copy := range copies {
		head, at, dirty, err := ops.ReadEditHead(ctx, deps.SSH, copy.name, copy.root)
		if err == nil && head != "" && at == branch {
			copy.head, copy.branch, copy.dirty = head, at, dirty
			return copy, true
		}
	}
	return descriptionCopy{}, false
}

// handoverAskOf is a handover's ask: its heads, the parts it states and its
// scope, refused when a Draft that holds a person's Accept hears no scope.
func handoverAskOf(stateDir, appID string, state hq.MateState, number int, heads map[string]string, input WorkflowInput) (*handoverAsk, error) {
	stated, err := statedParts(stateDir, appID, state, number, heads, input.Parts)
	if err != nil {
		return nil, err
	}
	if refusal := unsaidScopeRefusal(input.HandoverScope, state, number); refusal != nil {
		return nil, refusal
	}
	return &handoverAsk{Heads: heads, Parts: stated, Handover: true, Scope: input.HandoverScope}, nil
}

// unsaidScopeRefusal refuses a handover that says no scope on a Draft that
// holds a person's Accept, before HQ is asked: HQ reads an unsaid scope as added work and ends the
// Accept, so a repair would silently cost the person their press.
func unsaidScopeRefusal(scope string, state hq.MateState, number int) *platform.PlatformError {
	before, _ := state.Change(number)
	if scope != "" || before == nil || !before.ProtectsAcceptance() {
		return nil
	}
	return platform.NewPlatformError(platform.ErrInvalidParameter,
		fmt.Sprintf("#%d holds a person's acceptance, so its handover says what it brings: a repair keeps that acceptance, added work ends it. Nothing was handed over.", number),
		fmt.Sprintf(`Call describe-change again with handoverScope="repair" when the work only fixes #%d's failed check or clash with main, handoverScope="added" for anything new; tell the person in one sentence that added work waits for them to judge #%d again.`, number, number))
}

// describeScopeRefusal refuses a scope HQ does not take, or one said
// without a handover.
func describeScopeRefusal(input WorkflowInput) *platform.PlatformError {
	switch {
	case input.HandoverScope != "" && input.HandoverScope != hq.ScopeAdded && input.HandoverScope != hq.ScopeRepair:
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			"handoverScope is added or repair.", `Pass handoverScope="added" for work the person never accepted, handoverScope="repair" for a repair.`)
	case input.HandoverScope != "" && !input.Handover.Bool():
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			"handoverScope is said with a handover.", `Pass handoverScope with handover=true once the work is done.`)
	}
	return nil
}

// descriptionEdit is the words as HQ takes them: a working note, or with ask
// the handover bound to its heads.
func descriptionEdit(body, title string, ask *handoverAsk) hq.ChangeEdit {
	edit := hq.ChangeEdit{Body: &body}
	if ask != nil {
		edit.ExpectedHeads = ask.Heads
		if ask.Handover {
			edit.Handover, edit.Parts = true, ask.Parts
			edit.Scope = ask.Scope
		}
		edit.Combine = ask.Combine
	}
	if title != "" {
		edit.Title = &title
	}
	return edit
}

// changeBody is text as it is published on change number: every picture it
// shows attached to the change — once per change, the address HQ serves it at
// remembered with the picture — and written as an <img> with its size
// (pictureTag).
func changeBody(ctx context.Context, hqc hq.Client, stateDir string, ref changeRef, text string) (string, error) {
	ids := workflow.PictureRefs(text)
	if len(ids) == 0 {
		return text, nil
	}
	target := ref.pictureTarget()
	// Every picture is read before any is attached: the words go on whole
	// or not at all. One already on this change needs only its address.
	pics := make(map[string]workflow.Picture, len(ids))
	pngs := make(map[string][]byte, len(ids))
	var gone []string
	for _, id := range ids {
		pic, png, err := workflow.KeptPicture(stateDir, id)
		if err != nil && !errors.Is(err, workflow.ErrPictureNotKept) {
			return "", fmt.Errorf("read picture %s: %w", id, err)
		}
		if err != nil || (png == nil && pic.Uploads[target] == "") {
			gone = append(gone, id)
			continue
		}
		pics[id], pngs[id] = pic, png
	}
	if len(gone) > 0 {
		return "", &picturesGoneError{ids: gone}
	}
	tags := make(map[string]func(alt string) string, len(ids))
	for _, id := range ids {
		pic, png := pics[id], pngs[id]
		url := pic.Uploads[target]
		if url == "" {
			if len(png) > changePictureMaxBytes {
				return "", fmt.Errorf("%w: %s is larger than the 20 MiB a picture of a change may be", errCannotAttach, id)
			}
			var kept hq.Attachment
			_, err := writeToHQ(ctx, func(ctx context.Context) (err error) {
				kept, err = hqc.Attach(ctx, ref.Number, png)
				return err
			})
			var refused *hq.RefusedError
			if errors.As(err, &refused) && pictureRefused(refused) {
				return "", fmt.Errorf("%w: HQ refused %s (%s)", errCannotAttach, id, hqRefusalWords(refused))
			}
			if !hqAnswered(err) {
				return "", fmt.Errorf("%w: %w", errPictureUnserved, err)
			}
			if err != nil {
				return "", err
			}
			url = hqc.AttachmentURL(kept.Path)
			_ = workflow.RecordPictureUpload(stateDir, id, target, url)
		}
		width, height := pic.Width, pic.Height
		tags[id] = func(alt string) string { return pictureTag(alt, url, width, height) }
	}
	return workflow.ReplacePictureRefs(text, func(alt, id string) string { return tags[id](alt) }), nil
}

// pictureDisplayWidth is the widest a picture is drawn in a description:
// about the width of the review's column. Sized to the column, it is drawn
// true, and the review reserves the same shape.
const pictureDisplayWidth = 720

// pictureTag is a picture as a published description carries it: an <img>
// whose width and height give its shape at the width it is drawn, so whoever
// reads the description reserves its box before the bytes arrive. The
// picture itself keeps every pixel.
func pictureTag(alt, url string, width, height int) string {
	if width <= 0 || height <= 0 {
		return fmt.Sprintf(`<img alt="%s" src="%s">`, html.EscapeString(alt), html.EscapeString(url))
	}
	if width > pictureDisplayWidth {
		height = int(math.Round(float64(height) * pictureDisplayWidth / float64(width)))
		width = pictureDisplayWidth
	}
	return fmt.Sprintf(`<img alt="%s" width="%d" height="%d" src="%s">`, html.EscapeString(alt), width, height, html.EscapeString(url))
}

// pictureRetakeSuggestion is what to do about a picture this Mate does not
// keep.
const pictureRetakeSuggestion = "Use a kept picture or retake it with zerops_browser screenshot=true and use the new picture ID, or leave the picture out."

// pictureRefused reports HQ refusing an attachment for the picture itself:
// larger than it takes (413 too_large) or no raster picture (400 invalid,
// not_raster). Only these say the words showing it can never go on; a refusal
// of the Mate's key, its project or the change keeps them.
func pictureRefused(refused *hq.RefusedError) bool {
	switch {
	case refused.Status == http.StatusRequestEntityTooLarge && refused.Code == "too_large":
		return true
	case refused.Status == http.StatusBadRequest && refused.Code == "invalid" && refused.Reason == "not_raster":
		return true
	}
	return false
}

// accessRefusal names HQ refusing this Mate's access — HQ's word on its key
// (key_refused, key_without_project, key_too_wide, key_not_sensitive, not_a_mate), Zerops refusing
// it, or its project gone — for the words a describe keeps; "" for any other
// answer.
func accessRefusal(err error) string {
	var refused *hq.RefusedError
	if !errors.As(err, &refused) {
		return ""
	}
	if project := changeProjectRefusal(refused); project != "" {
		return project
	}
	switch refused.Code {
	case "key_refused", "key_without_project", "key_too_wide", "key_not_sensitive", "not_a_mate":
		return fmt.Sprintf("HQ refused this Mate's key (%d %s)", refused.Status, hqRefusalWords(refused))
	}
	return ""
}

// keptPicturesSentence says which pictures this Mate keeps for the change
// target, and for how long.
func keptPicturesSentence(stateDir, target string) string {
	rule := fmt.Sprintf("each for %s after it is taken (past %d MiB of pictures the oldest go first), every one a kept description shows, and one already on a change for that change",
		pictureKeepWords(), workflow.PictureStoreBytes>>20)
	ids, err := workflow.KeptPictures(stateDir, target)
	if err != nil || len(ids) == 0 {
		return "It keeps no picture now; it keeps a screenshot " + rule + "."
	}
	return "It keeps " + keptPicturesWords(ids) + ", " + rule + "."
}

// missingPictures is the pictures text shows that the change target cannot
// show: none kept, or one whose file is gone and whose address is another
// change's. Any other failure to read the store is an error, never a
// picture gone.
func missingPictures(stateDir, text, target string) ([]string, error) {
	var missing []string
	for _, id := range workflow.PictureRefs(text) {
		pic, png, err := workflow.KeptPicture(stateDir, id)
		if err != nil && !errors.Is(err, workflow.ErrPictureNotKept) {
			return nil, err
		}
		if err != nil || (png == nil && pic.Uploads[target] == "") {
			missing = append(missing, id)
		}
	}
	return missing, nil
}

// forgetChangeDescription drops the words the ledger keeps for the change
// only while they are still words, written for the same commits: a describe
// that kept newer ones after these were read keeps them.
func forgetChangeDescription(stateDir string, ref changeRef, words workflow.ChangeDescription) {
	_ = workflow.UpsertHQChange(stateDir, ref.AppID, ref.Number, func(c *workflow.HQChange, existed bool) error {
		if !existed || c.Description == nil || c.Description.Text != words.Text || !maps.Equal(c.Description.Heads, words.Heads) {
			return workflow.ErrSkipWrite
		}
		c.Description = nil
		return nil
	})
}

// sentenceOf makes one of the outcome lines a sentence of its own.
func sentenceOf(line string) string {
	if line == "" {
		return ""
	}
	return strings.ToUpper(line[:1]) + line[1:] + "."
}

// keptPicturesShown is how many runs of kept pictures a refusal names: the
// newest, so the list stays a line however many are kept.
const keptPicturesShown = 8

// keptPicturesWords names the kept pictures ids lists (oldest first) as runs
// — "shot-4, shot-50 to shot-52" — the newest keptPicturesShown of them, with
// how many older ones there are besides.
func keptPicturesWords(ids []string) string {
	type run struct{ first, last, count int }
	var runs []run
	for _, id := range ids {
		n, err := strconv.Atoi(strings.TrimPrefix(id, "shot-"))
		if err != nil {
			continue
		}
		if len(runs) > 0 && runs[len(runs)-1].last == n-1 {
			runs[len(runs)-1].last = n
			runs[len(runs)-1].count++
			continue
		}
		runs = append(runs, run{first: n, last: n, count: 1})
	}
	var words []string
	if len(runs) > keptPicturesShown {
		older := 0
		for _, r := range runs[:len(runs)-keptPicturesShown] {
			older += r.count
		}
		noun := "pictures"
		if older == 1 {
			noun = "picture"
		}
		words = append(words, fmt.Sprintf("%d older %s", older, noun))
		runs = runs[len(runs)-keptPicturesShown:]
	}
	for _, r := range runs {
		switch r.count {
		case 1:
			words = append(words, fmt.Sprintf("shot-%d", r.first))
		case 2:
			words = append(words, fmt.Sprintf("shot-%d, shot-%d", r.first, r.last))
		default:
			words = append(words, fmt.Sprintf("shot-%d to shot-%d", r.first, r.last))
		}
	}
	return strings.Join(words, ", ")
}

// pictureKeepWords is how long a picture is kept at most, in days: the byte
// bound can prune it sooner.
func pictureKeepWords() string {
	return fmt.Sprintf("up to %d days", int(workflow.PictureKeepFor/(24*time.Hour)))
}

// tryRefusedField is what each of HQ's Try reasons names in the refused item
// (mate-hq recordings/answers/refusals.json).
var tryRefusedField = map[string]string{
	"try_item":    "the item itself",
	"try_repo":    "its repo",
	"try_setup":   "its setup",
	"try_page":    "its page",
	"try_path":    "its path",
	"try_port":    "its port",
	"try_caption": "its caption",
}

// tryRefusedWords names the Try item HQ refused and what in it, or "" for a
// refusal that names no Try (HC-TRY-REFUSED).
func tryRefusedWords(refused *hq.RefusedError) string {
	if refused.Reason == "try" {
		return "the try list as a whole"
	}
	field, ok := tryRefusedField[refused.Reason]
	if !ok {
		return ""
	}
	if refused.Item == nil {
		return "a try item: " + field
	}
	return fmt.Sprintf("try[%d]: %s", *refused.Item, field)
}
