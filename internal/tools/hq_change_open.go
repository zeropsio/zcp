package tools

import (
	"context"
	"encoding/json"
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
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

// changeOpenResult is open-change's answer.
type changeOpenResult struct {
	Service string `json:"service"`
	// Parts are the parts whose dev pools lease the change's branch when
	// they are several, and so name no one service (changeService).
	Parts          []string           `json:"parts,omitempty"`
	Branch         string             `json:"branch,omitempty"`
	PullRequest    int                `json:"pullRequest"`
	PullRequestURL string             `json:"pullRequestUrl"`
	Task           string             `json:"task,omitempty"`
	Created        bool               `json:"created"`
	Message        string             `json:"message"`
	Holds          []hq.ChangeHolding `json:"holds,omitempty"`
	// Revision is HQ's Draft revision of the change as HQ answered the open.
	Revision *handedRevision `json:"revision,omitempty"`
	// Landed says what became of the ledger's other changes in the
	// repository that the Mate's state names settled since the last pass.
	Landed string `json:"landed,omitempty"`
	// Joined says this open added the repository to the Mate's open change
	// on the branch, which touched other repositories until then; Repos are
	// the repositories the change touches now.
	Joined bool     `json:"joined,omitempty"`
	Repos  []string `json:"repos,omitempty"`
}

// handleOpenChange is zerops_workflow action="open-change": the agent opens
// the change that takes a branch of its own to `main`, in its repository in
// HQ — named by the branch, and by a pair or a lease alias (which names the
// branch too) where the Mate works in several repositories. Push a branch
// started from an Accepted version or a combination before opening so HQ
// sees its commits. The ledger keeps the open change by its branch. One
// change per branch in the application: HQ answers the change already open
// on the branch, an open from a lease of another repository on it joins that
// change, and a change a person handed the Mate on it is answered without
// asking HQ to open one. In a repository whose code is kept on GitHub, the change's pull request is HQ's to
// open there; the person merges it in Mate.
func handleOpenChange(
	ctx context.Context,
	httpClient ops.HTTPDoer,
	deps ops.LeaseDeps,
	rt runtime.Info,
	work serverWork,
	input WorkflowInput,
) (*mcp.CallToolResult, any, error) {
	ssh, stateDir := deps.SSH, deps.StateDir
	hqc, linked := openHQ(httpClient, rt)
	if !linked {
		return convertError(platform.NewPlatformError(
			platform.ErrPrerequisiteMissing,
			"open-change needs an HQ link to open a draft. This Mate is not linked yet.",
			"Say what the work does in your answer instead.",
		), WithRecoveryStatus()), nil, nil
	}
	if strings.TrimSpace(input.Branch) == "" && strings.TrimSpace(input.Service) == "" {
		_, refusal := changeBranchOf(input.Branch)
		return convertError(refusal, WithRecoveryStatus()), nil, nil
	}
	title := strings.TrimSpace(input.Title)
	if title == "" {
		return convertError(platform.NewPlatformError(platform.ErrInvalidParameter,
			`Pass title="…" to open-change.`,
			"Say what the work does in a few words."), WithRecoveryStatus()), nil, nil
	}
	if refusal := describeTitleRefusal(title); refusal != nil {
		return convertError(refusal, WithRecoveryStatus()), nil, nil
	}
	_ = hqChanges(stateDir)
	target, addressedCopy, err := resolveOpenChangeTarget(ctx, ssh, stateDir, changeAsk{Service: input.Service, Branch: input.Branch, Verb: changeVerbOpen})
	var workcopy *descriptionCopy
	if err == nil && strings.TrimSpace(input.Description) != "" {
		workcopy, err = openDescriptionCopy(ctx, deps, target, input, addressedCopy)
	}
	if err != nil {
		// Only an open setup change: HQ would refuse this open on its branch.
		if answer, aimed := setupHandoverOnRefusal(stateDir, input, func() hq.MateRead { return hqc.ReadMate(hq.MatePartChanges) }, openSetupChangeOn); aimed {
			return answer, nil, nil
		}
		return convertError(err, WithRecoveryStatus()), nil, nil
	}
	branch := target.Branch
	place := repoDevHost(stateDir, target.AppID, target.Repo).readingCopy(classicCopyRead(ctx, ops.LeaseDeps{SSH: ssh, StateDir: stateDir}, rt), target.Repo)
	route := changeRoute(stateDir, target, place)
	handTo, route := handoverService(stateDir, target, input.Service, route)
	var result changeOpenResult
	result.Service, result.Parts = changeService(stateDir, target, input.Service, branch)
	opening, unlock, err := holdOpenLease(ctx, stateDir, hqc, target, input.Service, rt.MateEnabled)
	if err != nil {
		return convertError(err, WithRecoveryStatus()), nil, nil
	}
	defer unlock()
	// The agent names the task its Draft does; a lease's task stands without one.
	if task := strings.TrimSpace(input.Task); task != "" {
		if opening.Task != "" && opening.Task != task {
			return convertError(openTaskRefusal("task_differs"), WithRecoveryStatus()), nil, nil
		}
		opening.Task = task
	}

	// The Mate's state says how the repository's code is kept and names the
	// changes handed to it. One on this branch is its change, and HQ is not asked
	// to open another. The state also says what became of the changes the ledger keeps in
	// the repository as it is read (keptBefore — one recorded after the read
	// is not judged by it): an answer forgets each settled one and says it
	// once (learnSettled), so a describe naming no branch never meets a
	// change merged since the last pass.
	keptBefore := slices.DeleteFunc(hqChanges(stateDir), func(c workflow.HQChange) bool {
		return c.AppID != target.AppID || (!c.Touches(target.Repo) && c.Branch != branch)
	})
	read := hqc.ReadMate(hq.MatePartApp, hq.MatePartRepos, hq.MatePartChanges)
	state, inApp, handed, stateErr := target.openingState(read)
	if stateErr != nil {
		return convertError(causedError(stateErr, platform.ErrAPIError,
			fmt.Sprintf("Whether %q already has work open in %q is unknown. Nothing was asked (%v).", branch, target.Repo, stateErr),
			"Call open-change again once the Mate's state can be read."), WithRecoveryStatus()), nil, nil
	}
	if !inApp {
		return convertError(platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			"The branch belongs to a repository outside this Mate's application. Nothing was asked.",
			"Select a copy of a repository in this Mate's application."), WithRecoveryStatus()), nil, nil
	}
	learnSettled := func() {
		result.Landed = learnRepoLandings(ctx, stateDir, target.AppID, target.Repo, keptBefore, state, place)
	}
	if target.Pair != nil {
		recordHQOrigin(stateDir, target.Pair, state)
	}
	for _, h := range handed {
		// A task link needs HQ's opening write, even for a handed change.
		if h.Branch != branch || opening.Task != "" {
			continue
		}
		_ = recordHQChange(stateDir, target.AppID, h.RepoNames(), h.Number, branch, h.Title, workflow.HQChangeFromHanded)
		result.Branch, result.PullRequest = branch, h.Number
		result.Holds = h.Holds
		result.Revision = handedRevisionOf(h.Revision)
		result.PullRequestURL = hqc.ChangeURL(target.AppID, h.Number)
		result.Message = sentenceOf(handedWork(route, target.Repo, h)) + fmt.Sprintf(" It holds the work on %q, so nothing else was opened.", branch)
		if workcopy == nil {
			result.Message += ` Hand it over with ` + workflow.HandoverCall(handTo, branch, "") + ` (markdown) once the requested work is committed and pushed; a describe-change without handover is a working note and moves nothing.`
		}
		result.Message += applicationOpenedWords(state) + mergeGuidanceOf(read).note()
		unlock()
		learnSettled()
		if workcopy != nil {
			pick := changePick{Number: h.Number, Branch: branch, Title: h.Title, Name: mateChangeName(h), InState: true, Handed: true}
			described, _, err := describeChange(ctx, httpClient, deps, rt, work, input, workcopy, &pick)
			return openDescriptionResult(result, described), nil, err
		}
		return jsonResult(result), nil, nil
	}

	opened, lostNote, err := openChangeAtHQ(ctx, hqc, target, title, opening, state)
	var held *setupHoldsBranchError
	if errors.As(err, &held) {
		return setupHandoverAnswer(input.Service, held.change), nil, nil
	}
	if err != nil {
		if reason := openBaseRefusal(err); reason != "" {
			err = releaseRefusedOpen(ctx, deps, opening, unlock, reason)
		}
		waitToOpen(stateDir, workflow.HQWaitingOpen{
			AppID: target.AppID, Repo: target.Repo, Branch: branch, Title: title,
			Service: strings.TrimSpace(input.Service), Task: opening.Task,
		}, err)
		return convertError(err, WithRecoveryStatus()), nil, nil
	}
	// HQ holds the branch's placement in the change now.
	_ = ops.ForgetLeasePlacement(stateDir, target.AppID, target.Repo, branch)
	number := opened.Change.Number
	result.PullRequest, result.Created = number, opened.Created
	result.PullRequestURL = hqc.ChangeURL(target.AppID, number)
	result.Task = opening.Task
	result.Branch = opened.Change.Branch
	result.Holds = opened.Change.Holds
	result.Revision = handedRevisionOf(opened.Change.Revision)
	result.Joined = opened.Joined
	if repos := opened.Change.RepoNames(); len(repos) > 1 {
		result.Repos = repos
	}
	source := workflow.HQChangeFromOpen
	if slices.ContainsFunc(handed, func(c hq.MateChange) bool { return c.Number == number }) {
		source = workflow.HQChangeFromHanded
	}
	if recordErr := recordHQChange(stateDir, target.AppID, append([]string{target.Repo}, opened.Change.RepoNames()...), number, result.Branch, titleIfCreated(opened), source); recordErr != nil {
		return convertError(platform.NewPlatformError(platform.ErrAPIError,
			fmt.Sprintf("HQ answered with %s in %q, but zcp could not record it (%v).", openedChangeName(target, opened, &state), target.Repo, recordErr),
			"Restore access to the local state directory and call open-change again. HQ answers with the existing entry."), WithRecoveryStatus()), nil, nil
	}
	unlock()
	learnSettled()
	result.Message = openChangeWords(target, repoOriginIn(state, target.Repo), route, handTo, handed, opened, lostNote, read, workcopy != nil)
	if workcopy != nil {
		pick := changePick{Number: number, Branch: result.Branch, Title: opened.Change.Title, Name: openedChangeName(target, opened, &state), Created: opened.Created}
		described, _, err := describeChange(ctx, httpClient, deps, rt, work, input, workcopy, &pick)
		return openDescriptionResult(result, described), nil, err
	}
	return jsonResult(result), nil, nil
}

// openDescriptionCopy is the copy an open with a description describes —
// addressed, the one the target's resolution read, else read now — once the
// words pass. Every check runs before HQ is asked to open anything.
func openDescriptionCopy(ctx context.Context, deps ops.LeaseDeps, target changeTarget, input WorkflowInput, addressed *descriptionCopy) (*descriptionCopy, error) {
	if _, refusal := describeText(input); refusal != nil {
		return nil, refusal
	}
	workcopy := addressed
	if workcopy == nil {
		work, err := readDescriptionCopy(ctx, deps, target, input.Service, true)
		if err != nil {
			return nil, err
		}
		workcopy = &work
	}
	return workcopy, nil
}

// holdOpenLease orders the opening with task binding and lease acquisition.
func holdOpenLease(ctx context.Context, stateDir string, hqc hq.Client, target changeTarget, service string, mateEnabled bool) (ops.LeaseOpening, func(), error) {
	if !mateEnabled || target.Repo == hq.RecipeRepo {
		return ops.LeaseOpening{}, func() {}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, hqCallTimeout)
	defer cancel()
	classic := strings.TrimSpace(service) != "" && target.Lease == "" && !target.Pair.DevIsPool()
	remote := ""
	if !classic {
		var err error
		if remote, err = hqc.RepoURL(target.AppID, target.Repo); err != nil {
			return ops.LeaseOpening{}, nil, fmt.Errorf("address the change's repository: %w", err)
		}
	}
	unlock, err := ops.HoldHQLeaseOpening(ctx, stateDir, remote, target.AppID, target.Repo, target.Branch)
	if err != nil {
		return ops.LeaseOpening{}, nil, fmt.Errorf("hold the change's branch: %w", err)
	}
	if classic {
		return ops.LeaseOpening{}, unlock, nil
	}
	opening, err := ops.ReadLeaseOpening(stateDir, target.AppID, target.Repo, target.Branch, target.Lease)
	if err != nil {
		unlock()
		return ops.LeaseOpening{}, nil, fmt.Errorf("read the change's lease: %w", err)
	}
	return opening, unlock, nil
}

// openBaseRefusal is HQ's refusal of the base the opening lease was cut
// from, which releases that lease (releaseRefusedOpen); "" for any other.
func openBaseRefusal(err error) string {
	var refused *hq.RefusedError
	if errors.As(err, &refused) && refused.Status == http.StatusConflict {
		switch refused.Reason {
		case "base_moved", "base_not_held":
			return refused.Reason
		}
	}
	return ""
}

func releaseRefusedOpen(ctx context.Context, deps ops.LeaseDeps, opening ops.LeaseOpening, unlock func(), reason string) error {
	markErr := opening.MarkBaseRefused(deps.StateDir)
	unlock()
	released, releaseErr := opening.ReleaseRefusedBase(context.WithoutCancel(ctx), deps)
	refusal := ops.LeaseStartRefused()
	refusal.APICode = reason
	if err := errors.Join(markErr, leaseBranchReleaseError(releaseErr)); err != nil {
		refusal.Message += " The leases could not all be released: " + err.Error()
	}
	for _, lease := range released.Leases {
		if lease.Error != "" {
			refusal.Message += " " + lease.Alias + " stayed held: " + lease.Error
		}
	}
	return refusal
}

// openDescriptionResult keeps the open's facts before the description's
// answer, including an error answer, in the same model-facing JSON result.
func openDescriptionResult(opened changeOpenResult, described *mcp.CallToolResult) *mcp.CallToolResult {
	var description any = described.Content
	text := ""
	if len(described.Content) == 1 {
		if content, ok := described.Content[0].(*mcp.TextContent); ok {
			text = content.Text
			description = text
			if json.Valid([]byte(text)) {
				description = json.RawMessage(text)
			}
		}
	}
	if !described.IsError {
		return jsonResult(struct {
			changeOpenResult
			Description any `json:"description"`
		}{changeOpenResult: opened, Description: description})
	}
	// The description keeps its own wire; the answer's is what names the
	// failure.
	var failure ErrorWire
	_ = json.Unmarshal([]byte(text), &failure)
	body, err := json.Marshal(struct {
		ErrorWire
		changeOpenResult
		Description any `json:"description"`
	}{ErrorWire{Code: failure.Code, Error: failure.Error, Class: failure.Class, Subcode: failure.Subcode}, opened, description})
	if err != nil {
		return convertError(fmt.Errorf("marshal error: %w", err))
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(body)}}, IsError: true}
}

// stillCombined is the declared combination as the open sends it: only the
// changes the state still reads as this Mate's open ones. A member merged or
// landed meanwhile is on main, and HQ would refuse every open naming it
// (combine_not_own); nil stays undeclared.
func stillCombined(combine []int, state hq.MateState) []int {
	if combine == nil {
		return nil
	}
	kept := make([]int, 0, len(combine))
	for _, n := range combine {
		if c, err := state.Change(n); err == nil && c != nil && hq.ChangeIsOpen(c.State) && !c.OnMain() {
			kept = append(kept, n)
		}
	}
	return kept
}

// openChangeAtHQ sends the write and resolves its answer against the state
// read before the write.
func openChangeAtHQ(ctx context.Context, hqc hq.Client, target changeTarget, title string, opening ops.LeaseOpening, state hq.MateState) (hq.OpenedChange, string, error) {
	branch := target.Branch
	callCtx, cancel := context.WithTimeout(ctx, hqCallTimeout)
	opened, err := hqc.OpenChangeWithLease(callCtx, target.Repo, title, branch, opening.Task, opening.Base, stillCombined(opening.Combine, state))
	cancel()
	if err == nil || openBaseRefusal(err) != "" {
		return opened, "", err
	}
	// HQ refuses a branch as {code, reason}: the reason names which refusal.
	var refused *hq.RefusedError
	if errors.As(err, &refused) {
		if taskRefusal := openTaskRefusal(refused.Reason); taskRefusal != nil {
			return hq.OpenedChange{}, "", taskRefusal
		}
		if setup := setupChangeHolding(refused.Reason, state, branch); setup != nil {
			return hq.OpenedChange{}, "", &setupHoldsBranchError{change: setup}
		}
		switch refused.Reason {
		case reasonBranchTaken, reasonBranchInOtherRepo:
			where := fmt.Sprintf("in %q", target.Repo)
			if refused.Reason == reasonBranchInOtherRepo {
				// A branch names one open change in the whole application;
				// a recipe change takes no code repository.
				where = "in another repository of this application, which this change cannot span: a recipe change takes no code repository"
			}
			return hq.OpenedChange{}, "", platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("Nothing was opened. Other work already holds the branch %q %s.", branch, where),
				"Push this work to a branch of your own under another name and open a draft on it.")
		case reasonBaseOneRepo:
			refusal := platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("Nothing was opened in %q. A change built on another change's Accepted version stays in its one code repository, so the change on %q cannot span %q too.", target.Repo, branch, target.Repo),
				"Push this work to a branch of its own under another name and open a draft on it, or start the branch from main so its change can span several code repositories.")
			refusal.APICode = reasonBaseOneRepo
			return hq.OpenedChange{}, "", refusal
		case reasonCombineNotOwn:
			refusal := platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("Nothing was opened in %q. The branch was cut to combine %s, and HQ answers that one of them is no longer an open change of this Mate.", target.Repo, numberList(opening.Combine)),
				"Tell the person which change merged or closed meanwhile, and acquire a new branch with a new place.")
			refusal.APICode = reasonCombineNotOwn
			return hq.OpenedChange{}, "", refusal
		case "protected_ref":
			return hq.OpenedChange{}, "", branchNotOwn(branch)
		case "branch_protected":
			return hq.OpenedChange{}, "", branchProtected(branch)
		case "invalid_ref":
			return hq.OpenedChange{}, "", notABranchName(branch)
		case reasonTooManyOpen:
			return hq.OpenedChange{}, "", tooManyOpen(target, branch, state, time.Now())
		case reasonMateNeedsUpdate:
			return hq.OpenedChange{}, "", mateNeedsUpdate(platform.ErrAPIError, "Nothing was opened.", "Open the draft again after it.")
		}
	}
	found, refusal := openUnanswered(target, branch, err, state)
	if refusal != nil {
		return hq.OpenedChange{}, "", refusal
	}
	name := openedChangeName(target, found, &state)
	if opening.Task != "" {
		return hq.OpenedChange{}, "", platform.NewPlatformError(platform.ErrAPIError,
			sentenceOf(fmt.Sprintf("%s is open in %q", name, target.Repo))+fmt.Sprintf(" Whether HQ linked the task is unknown (%s).", hqNotServingWords(err)),
			`Call zerops_workflow action="open-change" again to link the task.`)
	}
	lostNote := fmt.Sprintf("HQ's answer to the open never arrived (%s). The Mate's state shows %s open in %q. ",
		hqNotServingWords(err), name, target.Repo)
	return found, lostNote, nil
}

// setupChangeHolding is this Mate's open setup change HQ refused an open for:
// HQ's branch_in_other_repo, on a branch HQ's state names this Mate's open
// change in the setup repository on (openSetupChangeOn). That change takes no
// hand-over, so the open is answered as needing none; nil for any other
// refusal, so HQ's verdict on the branch stands.
func setupChangeHolding(reason string, state hq.MateState, branch string) *hq.MateChange {
	if reason != reasonBranchInOtherRepo {
		return nil
	}
	return openSetupChangeOn(hq.HeardState(state), branch)
}

// openSetupChangeOn is this Mate's open change in the setup repository on
// branch, by HQ's state: the one change binding the branch in the whole
// application, so HQ refuses a code open on it. nil for none, for a merged
// or closed one, which binds nothing, and for an unread state.
func openSetupChangeOn(read hq.MateRead, branch string) *hq.MateChange {
	setup, err := read.ChangeOn(hq.RecipeRepo, branch)
	if err != nil || setup == nil || setup.State != hq.ChangeOpen || !setup.Recipe() {
		return nil
	}
	return setup
}

// setupHoldsBranchError is an open HQ refused because this Mate's open setup
// change holds its branch (setupChangeHolding).
type setupHoldsBranchError struct{ change *hq.MateChange }

func (e *setupHoldsBranchError) Error() string {
	return fmt.Sprintf("setup change #%d holds the branch", e.change.Number)
}

// openedChangeName uses the open receipt first. HQ can answer an existing
// branch with a bare record, so use the matching entry already read from the
// Mate's state for its standing in that case.
// state is nil when it was not read.
func openedChangeName(target changeTarget, opened hq.OpenedChange, state *hq.MateState) string {
	c := opened.Change
	settled := c.AcceptedVersion != nil || c.State == hq.ChangeMerged || c.LandedWith > 0
	if opened.Created || settled || c.Standing.Draft != nil || c.Standing.Change != nil {
		return hqChangeName(c.Number, &c.Standing, c.Repos, settled)
	}
	if heardIn(state, target.AppID) {
		if known, err := state.Change(c.Number); err == nil && known != nil {
			return mateChangeName(*known)
		}
	}
	return changeName(c.Number, nil, false)
}

// repoOriginIn is where state says repo's code is kept, nil for in HQ and for
// a state that names no such repository.
func repoOriginIn(state hq.MateState, repo string) *hq.RepoOrigin {
	if named, err := state.Repo(repo); err == nil && named != nil {
		return named.Origin
	}
	return nil
}

// openChangeWords explains the opened or existing change and where its work
// goes, with merge and production guidance from the read before the open.
// handTo is the service its handover call names (handoverService).
func openChangeWords(target changeTarget, origin *hq.RepoOrigin, route repoRoute, handTo string, handed []hq.MateChange, opened hq.OpenedChange, lostNote string, read hq.MateRead, describing bool) string {
	var state *hq.MateState
	if heard, err := read.State(); err == nil {
		state = &heard
	}
	guide := mergeGuidanceOf(read)
	name := openedChangeName(target, opened, state)
	name = strings.ToUpper(name[:1]) + name[1:]
	branch := opened.Change.Branch
	if opened.Joined {
		words := fmt.Sprintf("%s on %q now spans %s: this open added %q to it, so its one check covers the parts together and its one merge lands them in order.",
			name, branch, reposList(opened.Change.RepoNames()), target.Repo)
		if !describing {
			words += fmt.Sprintf(" Push the work in %q to it (%s), never force-pushing, and hand the change over again with %s so it says what it does in every repository.", target.Repo, route.git("push origin "+branch), workflow.HandoverCall(handTo, branch, ""))
		}
		return lostNote + words + guide.note()
	}
	if !opened.Created {
		words := fmt.Sprintf("%s on %q is already open: it stays.", name, branch)
		if !describing {
			words += fmt.Sprintf(" Push to it (%s), never force-pushing, and hand the new draft work over with %s once the push is ready.", route.git("push origin "+branch), workflow.HandoverCall(handTo, branch, ""))
		}
		return lostNote + words + guide.note()
	}
	handedNote := handedElsewhere(handed, target.Repo)
	// On GitHub too, the work is pushed to origin, HQ, like any other: HQ
	// alone pushes to GitHub.
	mirrored := ""
	switch {
	case origin.Stopped():
		mirrored = " HQ cannot reach the repository on GitHub now, so the branch and its pull request go there only once a person reconnects it in Mate. HQ alone pushes to GitHub: never push there yourself."
	case origin != nil && origin.Mode == hq.OriginOnGitHub:
		mirrored = " HQ alone pushes to GitHub and opens pull requests. Once the draft has an accepted version, HQ puts the branch there and opens its pull request. If GitHub already holds a branch of that name, HQ continues it by fast-forward, so the branch must hold GitHub's tip of it; GitHub's default branch and a protected branch are no change's branch. " +
			sentenceOf(guide.who()+" merges the accepted change in Mate")
	}
	words := fmt.Sprintf("%s is open in %q for the branch %q", name, target.Repo, branch)
	if describing {
		words += "."
	} else {
		words += fmt.Sprintf(": push the work there (%s) — never force-push — and once the requested work is committed and pushed, hand it over with %s (markdown).", route.git("push origin "+branch), workflow.HandoverCall(handTo, branch, ""))
	}
	opens := ""
	if state != nil {
		opens = applicationOpenedWords(*state)
	}
	return lostNote + words + mirrored + handedNote + opens + guide.note()
}

// openUnanswered decides an open HQ did not answer. HQ's own refusal, and a
// try that surely never reached it (hqNotReached), opened nothing. Any other
// failure — the answer timed out or the connection dropped once HQ had the
// request, a balancer's 502 or 504, an HQ 500, an answer that did not parse
// — cannot tell an open HQ made from one it did not. The state already read
// for this call can answer an existing open change, but cannot prove that a
// new one was opened. Without a change there the outcome is unknown; a retry
// is safe because HQ answers the open change on a branch instead of opening
// another one.
func openUnanswered(target changeTarget, branch string, openErr error, before hq.MateState) (hq.OpenedChange, *platform.PlatformError) {
	var refused *hq.RefusedError
	if (errors.As(openErr, &refused) && refused.Status < http.StatusInternalServerError) || hqNotReached(openErr) {
		return hq.OpenedChange{}, causedError(openErr, platform.ErrAPIError,
			fmt.Sprintf("Nothing was opened in %q (%v).", target.Repo, openErr),
			`Call zerops_workflow action="open-change" again; the branch you pushed stays as it is.`)
	}
	again := `Call zerops_workflow action="open-change" again. HQ reuses the entry if work is already open on that branch, so there is never a second one. The branch you pushed stays as it is.`
	change, ok, stateErr := openedIn(before, target, branch)
	if stateErr != nil {
		return hq.OpenedChange{}, causedError(stateErr, platform.ErrAPIError,
			fmt.Sprintf("Whether work was opened in %q is unknown. HQ's answer to the open never arrived (%s), and the Mate's state could not say (%v).",
				target.Repo, hqNotServingWords(openErr), stateErr), again)
	}
	if !ok {
		return hq.OpenedChange{}, platform.NewPlatformError(platform.ErrAPIError,
			fmt.Sprintf("Whether work was opened in %q is unknown. HQ's answer to the open never arrived (%s), and the Mate's state does not yet show work open on %q.",
				target.Repo, hqNotServingWords(openErr), branch), again)
	}
	return hq.OpenedChange{Change: change}, nil
}

// openedIn finds the Mate's open change on the addressed branch. A handed
// change is answered before HQ is asked to open anything. An error when the
// state's application or its changes in the repository were not read.
// openingState is the state an opening in t reads, whether t's application
// is the Mate's, and the changes handed to it in t's repository; or why the
// state cannot say, which refuses the opening.
func (t changeTarget) openingState(read hq.MateRead) (hq.MateState, bool, []hq.MateChange, error) {
	state, err := t.readState(read)
	if err == nil {
		err = mateRepositoryReadError(read)
	}
	if err != nil {
		return state, false, nil, err
	}
	inApp, err := stateInApp(state, t.AppID)
	if err != nil || !inApp {
		return state, false, nil, err
	}
	handed, err := handedChangesIn(state, t.AppID, t.Repo)
	return state, true, handed, err
}

func openedIn(state hq.MateState, target changeTarget, branch string) (hq.Change, bool, error) {
	inApp, err := stateInApp(state, target.AppID)
	if err != nil || !inApp {
		return hq.Change{}, false, err
	}
	c, err := state.ChangeOn(target.Repo, branch)
	if err != nil || c == nil || !hq.ChangeIsOpen(c.State) || c.Handed {
		return hq.Change{}, false, err
	}
	change := hq.Change{AppID: target.AppID, Repos: c.Repos, Number: c.Number, State: c.State, Branch: c.Branch, Title: c.Title, Holds: c.Holds}
	return change, true, nil
}

// learnRepoLandings learns, by state, what became of kept — the ledger's
// changes of appID touching repo — each held with no wait, forgetting each no
// longer open and saying it once (learnChangeLanding); "" when every one is
// open, or state is of another application or its application was not
// read. A change another step holds (a
// describe) is left to it. place is where repo's git runs.
func learnRepoLandings(ctx context.Context, stateDir, appID, repo string, kept []workflow.HQChange, state hq.MateState, place repoRoute) string {
	if inApp, err := stateInApp(state, appID); err != nil || !inApp {
		return ""
	}
	var learned []string
	for _, c := range kept {
		release, err := workflow.HoldHQChange(ctx, stateDir, c.AppID, c.Number, workflow.HQChangeHeldByPass)
		if err != nil {
			continue
		}
		line := learnChangeLanding(stateDir, c, state, repo, place)
		release()
		if line != "" {
			learned = append(learned, sentenceOf(line))
		}
	}
	return strings.Join(learned, " ")
}

// titleIfCreated is the title a change opened with, "" for one HQ answered
// open: an open change keeps its own title.
func titleIfCreated(opened hq.OpenedChange) string {
	if !opened.Created {
		return ""
	}
	return opened.Change.Title
}

// handedElsewhere names the changes handed to the Mate in repo, each on a
// branch of its own, which stay open beside the one just opened; "" for none.
func handedElsewhere(handed []hq.MateChange, repo string) string {
	if len(handed) == 0 {
		return ""
	}
	named := make([]string, 0, len(handed))
	for _, h := range handed {
		named = append(named, fmt.Sprintf("%s on %q", mateChangeName(h), h.Branch))
	}
	return fmt.Sprintf(" Handed to this Mate from a Mate that is gone, %s in %q stays open too, its work on its own branch.", strings.Join(named, " and "), repo)
}

// reasonCombineNotOwn is HQ's refusal of a declared combination naming a
// change that is not an open change of this Mate.
const reasonCombineNotOwn = "combine_not_own"

// numberList names changes as #3 and #5.
func numberList(numbers []int) string {
	named := make([]string, 0, len(numbers))
	for _, n := range numbers {
		named = append(named, fmt.Sprintf("#%d", n))
	}
	return strings.Join(named, " and ")
}

// reasonTooManyOpen is HQ's reason for an open past its limit.
const reasonTooManyOpen = "too_many_open"

// reasonBranchTaken is HQ's reason for an open on a branch another open
// change of the application holds.
const reasonBranchTaken = "branch_taken"

// reasonBranchInOtherRepo is HQ's reason for an open that would make the
// recipe repository and a code repository share a change.
const reasonBranchInOtherRepo = "branch_in_other_repo"

// reasonMateNeedsUpdate is HQ's refusal of every change route to a Mate whose
// server has not reported a version at HQ's floor (docs/spec-mate.md §2.8e
// Which Mate HQ serves).
const reasonMateNeedsUpdate = "mate_needs_update"

// mateNeedsUpdate is the refusal a call answers when HQ refuses it for
// reasonMateNeedsUpdate: nothing says what the call left undone, again how it
// goes on once the Mate is updated.
func mateNeedsUpdate(code, nothing, again string) *platform.PlatformError {
	refusal := platform.NewPlatformError(code,
		nothing+" HQ takes changes only from a Mate at the oldest version it still serves or a newer one, and this Mate has not reported one.",
		"Tell the person the Mate needs an update: a restart of its container installs the current Mate and zcp. "+again)
	refusal.APICode = reasonMateNeedsUpdate
	return refusal
}

// reasonBaseOneRepo is HQ's reason for an open that would make a change
// built on another change's Accepted version span a second code repository.
const reasonBaseOneRepo = "base_one_repo"

// tooManyOpen refuses an open past as many open changes as HQ keeps the Mate
// in its application, naming them from the Mate's state when it was read, in
// target's repository first and any other's with its name — a handed one
// labelled, each with its title and how long ago HQ last changed it at now,
// so the Mate and the person can pick one to free. Each unrelated draft
// stays separate.
func tooManyOpen(target changeTarget, branch string, state hq.MateState, now time.Time) *platform.PlatformError {
	repos := []string{target.Repo}
	// HQ's refusal stands on its own: the changes that decoded are named,
	// and any not read is said to be unknown.
	all, allErr := state.ChangesRead()
	for _, c := range all {
		for _, repo := range c.RepoNames() {
			if hq.ChangeIsOpen(c.State) && !slices.Contains(repos, repo) {
				repos = append(repos, repo)
			}
		}
	}
	named := make([]string, 0, len(all))
	listed := map[int]bool{}
	for _, repo := range repos {
		open := target
		open.Repo, open.Branch = repo, ""
		picks, err := open.openCandidates(&state, nil)
		if err != nil {
			continue
		}
		for _, c := range picks {
			if listed[c.Number] {
				continue
			}
			listed[c.Number] = true
			name := fmt.Sprintf("%s on %q", c.Name, c.Branch)
			var told *workflow.HQChangeTold
			if i := slices.IndexFunc(all, func(s hq.MateChange) bool { return s.Number == c.Number }); i >= 0 {
				told = &workflow.HQChangeTold{UpdatedAt: all[i].UpdatedAt}
				if in := all[i].RepoNames(); len(in) > 1 || (len(in) == 1 && in[0] != target.Repo) {
					name += " in " + reposList(in)
				}
			}
			if labels := openChangeLabels(c.Handed, nil, told, now); len(labels) > 0 {
				name += " (" + strings.Join(labels, " · ") + ")"
			}
			if c.Title != "" {
				name += fmt.Sprintf(" (%q)", c.Title)
			}
			named = append(named, name)
		}
	}
	held := "as many open drafts and changes as HQ allows in its application"
	if len(named) > 0 {
		held += ": " + strings.Join(named, ", ")
	}
	if allErr != nil {
		held += fmt.Sprintf(" (and changes not read: %v)", allErr)
	}
	suggestion := `An open change must merge or an open draft must be discarded before another can be opened. You can close an abandoned draft of this Mate with zerops_workflow action="close-change" branch="<its branch>". Keep unrelated drafts separate. The branch you pushed is kept.`
	refusal := platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		fmt.Sprintf("Nothing was opened for %q in %q: this Mate already holds %s.", branch, target.Repo, held), suggestion)
	refusal.APICode = reasonTooManyOpen
	return refusal
}

// waitToOpen keeps a branch refused past the open limit (refused is
// tooManyOpen's refusal; any other is left alone) as waiting to open, an
// HQWaitingOpen, and says so in the refusal's words: what lists it, and the
// moment zcp opens it by itself. Where it cannot be kept, the words say that
// instead, and the branch is the Mate's to open again.
func waitToOpen(stateDir string, w workflow.HQWaitingOpen, refused error) {
	var full *platform.PlatformError
	if !errors.As(refused, &full) || full.APICode != reasonTooManyOpen {
		return
	}
	if err := workflow.RecordHQWaitingOpen(stateDir, w); err != nil {
		full.Message += fmt.Sprintf(" zcp could not keep %q waiting to open (%v): open it again once a slot is free.", w.Branch, err)
		return
	}
	full.Message += fmt.Sprintf(" zcp keeps %q waiting to open as %q: zerops_workflow action=\"status\" and zcp where list it until it opens.", w.Branch, w.Title)
	full.Suggestion += fmt.Sprintf(` Once this Mate closes a draft in %q with close-change, zcp opens %q by itself in the slot it frees; after a merge frees one, open it with zerops_workflow action="open-change" branch=%q title=%q. To let it go instead, call close-change branch=%q.`,
		w.Repo, w.Branch, w.Branch, w.Title, w.Branch)
}

// changeBranchOf is the branch a change is opened from, as its short name:
// refs/heads/ dropped. It refuses no branch, one git cannot name, and one HQ
// keeps for itself — `main` and the tags.
func changeBranchOf(input string) (string, *platform.PlatformError) {
	name := strings.TrimSpace(input)
	if name == "" {
		return "", platform.NewPlatformError(platform.ErrInvalidParameter,
			`Pass branch="<branch>" to open a draft on your own branch.`,
			"Cut a branch from main, commit, push it, and name it here.")
	}
	if strings.HasPrefix(name, "refs/") && !strings.HasPrefix(name, "refs/heads/") {
		return "", branchNotOwn(name)
	}
	name = strings.TrimPrefix(name, "refs/heads/")
	if !gitBranchName(name) {
		return "", notABranchName(name)
	}
	if name == hqBase {
		return "", branchNotOwn(name)
	}
	return name, nil
}

// branchNotOwn refuses a ref HQ keeps for itself.
func branchNotOwn(ref string) *platform.PlatformError {
	return platform.NewPlatformError(platform.ErrInvalidParameter,
		fmt.Sprintf("Nothing was opened: %q is no change's branch — `main` and GitHub's default branch move only by a merge, and tags and the mate/ branches are HQ's.", ref),
		"Cut a branch of your own from its tip, push it, and open a draft on it; asked to continue in that branch, tell the person why it cannot be a change's branch.")
}

// branchProtected refuses a branch GitHub's rules keep for pull requests:
// HQ moves a change's branch on GitHub itself, so such a branch is no
// change's branch.
func branchProtected(branch string) *platform.PlatformError {
	return platform.NewPlatformError(platform.ErrInvalidParameter,
		fmt.Sprintf("Nothing was opened: GitHub's rules keep %q for pull requests, so HQ cannot move it onto an accepted version and it is no change's branch.", branch),
		"Cut a branch of your own from its tip, push it, and open a draft on it; asked to continue in that branch, tell the person why it cannot be a change's branch.")
}

// notABranchName refuses a name git, or HQ's git, does not take as a branch.
func notABranchName(name string) *platform.PlatformError {
	return platform.NewPlatformError(platform.ErrInvalidParameter,
		fmt.Sprintf("Nothing was opened: %q is not a branch name git takes.", name),
		"Name the branch with letters, digits, - _ . and /, as you pushed it.")
}

// gitBranchName reports whether git takes name as a branch name
// (git-check-ref-format): no control character, space or ~^:?*[\, no "..",
// "@{" or "//", and no part starting or ending in a dot or ending in .lock.
func gitBranchName(name string) bool {
	if name == "" || name == "@" || strings.HasPrefix(name, "-") || strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") ||
		strings.ContainsAny(name, " ~^:?*[\\\x7f") || strings.Contains(name, "..") || strings.Contains(name, "@{") || strings.Contains(name, "//") {
		return false
	}
	for _, r := range name {
		if r < 0x20 {
			return false
		}
	}
	for part := range strings.SplitSeq(name, "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}
