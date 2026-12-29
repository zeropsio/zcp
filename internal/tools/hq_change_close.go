package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

// changeCloseResult is close-change's answer.
type changeCloseResult struct {
	Service        string `json:"service,omitempty"`
	Branch         string `json:"branch,omitempty"`
	PullRequest    int    `json:"pullRequest,omitempty"`
	PullRequestURL string `json:"pullRequestUrl,omitempty"`
	Closed         bool   `json:"closed"`
	Message        string `json:"message"`
	// Opened is open-change's answer for the branch that waited to open in
	// the repository, opened in the slot this close freed.
	Opened json.RawMessage `json:"opened,omitempty"`
}

// handleCloseChange is zerops_workflow action="close-change": the Mate closes
// its own open change without merging it — abandoned work, a subagent's
// change nobody will review — named by its branch, or by a lease of it; never
// inferred, not even as the only open one. Its branch stays, and so do the
// leases on it. If HQ refuses permission to close it, the answer points the
// person to its review. Nothing closes on idleness. A close frees a slot of
// HQ's open limit: the repository's branch that waited longest to open is
// opened in it (openWaiting). A branch that only waits to open, with no
// change on it, stops waiting.
func handleCloseChange(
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
			"close-change needs an HQ link to close work. This Mate is not linked yet.",
			"Link this Mate to HQ before calling close-change.",
		), WithRecoveryStatus()), nil, nil
	}
	target, err := resolveChangeTarget(stateDir, changeAsk{Service: input.Service, Branch: input.Branch, Verb: changeVerbClose})
	if err != nil {
		return convertError(err, WithRecoveryStatus()), nil, nil
	}
	if target.Branch == "" {
		return convertError(platform.NewPlatformError(platform.ErrInvalidParameter,
			`Pass branch="<branch>" to close the work on that branch, or service="<lease alias>" for the branch a lease holds.`,
			`zerops_workflow action="status" lists each repository's open drafts and changes by number and branch.`), WithRecoveryStatus()), nil, nil
	}
	result := changeCloseResult{Service: strings.TrimSpace(input.Service), Branch: target.Branch}

	read := hqc.ReadMate(hq.MatePartChanges)
	state, err := target.readState(read)
	if why := accessRefusal(err); why != "" {
		result.Message = closeAccessRefusedWords(why)
		return jsonResult(result), nil, nil
	}
	if err != nil {
		return convertError(platform.NewPlatformError(platform.ErrAPIError,
			fmt.Sprintf("Nothing was asked. Whether this Mate has work open on %q in %q is unknown (%v).", target.Branch, target.Repo, err),
			`Call zerops_workflow action="close-change" again once HQ answers.`), WithRecoveryStatus()), nil, nil
	}
	kept := changesIn(hqChanges(stateDir), target.AppID, target.Repo)
	place := repoDevHost(stateDir, target.AppID, target.Repo).readingCopy(classicCopyRead(ctx, ops.LeaseDeps{SSH: ssh, StateDir: stateDir}, rt), target.Repo)
	if learned := learnDescribedLandings(stateDir, target, kept, state, place); learned != "" {
		result.Message = learned + " Nothing else was closed."
		return jsonResult(result), nil, nil
	}
	pick, err := target.pick(&state, kept, changeVerbClose)
	if err != nil {
		return convertError(err, WithRecoveryStatus()), nil, nil
	}
	if pick.Number == 0 {
		result.Message = fmt.Sprintf("This Mate has no work open on the branch %q in %q, so nothing was closed. A Mate closes only its own work.", target.Branch, target.Repo)
		if forgot, _ := workflow.ForgetHQWaitingOpen(stateDir, target.AppID, target.Repo, target.Branch); forgot {
			result.Message = fmt.Sprintf("%q no longer waits to open in %q, and nothing was opened or closed. Its branch stays in HQ.", target.Branch, target.Repo)
		}
		return jsonResult(result), nil, nil
	}
	result.PullRequest = pick.Number
	result.PullRequestURL = hqc.ChangeURL(target.AppID, pick.Number)
	release, refusal := holdChange(ctx, stateDir, target, pick.Number, workflow.HQChangeHeldByClose, fmt.Sprintf("Nothing was closed for %s in %q", pick.Name, target.Repo), "close-change")
	if refusal != nil {
		return refusal, nil, nil
	}
	defer release()
	var closed hq.Change
	lost, err := writeToHQ(ctx, func(ctx context.Context) (err error) {
		closed, err = hqc.Once().Bounded(hqConnectBound, hqCallTimeout).CloseChange(ctx, pick.Number)
		return err
	})
	var refused *hq.RefusedError
	by := " by this Mate"
	// The try HQ never answered may be the one that closed it.
	if lost && errors.As(err, &refused) && refused.Reason == reasonChangeNotOpen {
		change, merged := settledChange(hqc, stateDir, target, pick, place)
		if merged != "" {
			result.Message = merged
			return jsonResult(result), nil, nil
		}
		if change != nil {
			closed, by, err = hq.Change{Repos: change.Repos}, "", nil
		}
	}
	switch {
	case errors.As(err, &refused) && refused.Reason == reasonChangeNotOpen:
		result.Message = fmt.Sprintf("#%d on %q is no longer open. The next pass will report its outcome.", pick.Number, target.Branch)
		return jsonResult(result), nil, nil
	case errors.As(err, &refused) && refused.Status == http.StatusConflict && refused.Reason == "change_held":
		result.Message = heldByChangeWords(pick.Name, target.Branch, refused.HeldBy, refused.HeldByAccepted)
		return jsonResult(result), nil, nil
	case errors.As(err, &refused) && refused.Status == http.StatusConflict && refused.Reason == "change_on_task":
		result.Message = personClosesWords(pick.Name, target.Branch, result.PullRequestURL, "It belongs to a task, which a person decides with the task")
		return jsonResult(result), nil, nil
	case lost && err != nil && hqAnswered(err):
		return convertError(refusedHQRetry(err, fmt.Sprintf("%s in %q was closed", pick.Name, target.Repo)), WithRecoveryStatus()), nil, nil
	case accessRefusal(err) != "":
		result.Message = closeAccessRefusedWords(accessRefusal(err))
		return jsonResult(result), nil, nil
	case errors.As(err, &refused) && refused.Status == http.StatusForbidden:
		result.Message = personClosesWords(pick.Name, target.Branch, result.PullRequestURL, fmt.Sprintf("HQ refused this Mate the close (%s)", hqRefusalWords(refused)))
		return jsonResult(result), nil, nil
	case lost && !hqAnswered(err):
		return convertError(causedError(err, platform.ErrAPIError,
			fmt.Sprintf("Whether %s in %q was closed is unknown. HQ did not answer for two minutes (%s).", pick.Name, target.Repo, hqNotServingWords(err)),
			`Call zerops_workflow action="close-change" again. The branch is kept.`), WithRecoveryStatus()), nil, nil
	case err != nil:
		return convertError(causedError(err, platform.ErrAPIError,
			fmt.Sprintf("HQ did not close %s in %q (%v).", pick.Name, target.Repo, err),
			`Call zerops_workflow action="close-change" again. The branch is kept.`), WithRecoveryStatus()), nil, nil
	}
	if err := workflow.UpsertHQChange(stateDir, target.AppID, pick.Number, func(c *workflow.HQChange, existed bool) error {
		if !existed {
			c.Repos, c.Branch, c.Title, c.Source = []string{target.Repo}, pick.Branch, pick.Title, workflow.HQChangeFromState
		}
		c.Told = &workflow.HQChangeTold{State: hq.ChangeClosed}
		return nil
	}); err != nil {
		return convertError(platform.NewPlatformError(platform.ErrAPIError,
			fmt.Sprintf("HQ closed %s in %q, but zcp could not record it (%v).", pick.Name, target.Repo, err),
			"Restore access to the local state directory. HQ holds the close: the next read of the Mate's state reports it."), WithRecoveryStatus()), nil, nil
	}
	result.Closed = true
	result.Message = sentenceOf(closedWords(fmt.Sprintf("%s on %q", pick.Name, target.Branch), by, closed.Repos)) +
		landedMainWords(stateDir, target, closed.Repos) +
		" The person sees it closed in the conversation. The branch stays in HQ. Opening a draft on it again opens a new number."
	if held := leasesOnBranch(stateDir, target.AppID, closedRepos(closed, target.Repo), target.Branch); len(held) > 0 {
		result.Message += fmt.Sprintf(" The leases %s still hold the branch: release them when you are done with it (%s).",
			strings.Join(aliasesOf(held), ", "), releaseCalls(held))
	}
	result.Message, result.Opened = openWaiting(ctx, httpClient, deps, rt, work, target, result.Message)
	return jsonResult(result), nil, nil
}

// reasonChangeNotOpen is HQ's refusal of a change that merged or closed.
const reasonChangeNotOpen = "change_not_open"

// Change numbers are local to the application. Only its decision can settle a lost close.
func settledChange(hqc hq.Client, stateDir string, target changeTarget, pick changePick, place repoRoute) (closed *hq.MateChange, merged string) {
	state, err := target.readState(hqc.ReadMate(hq.MatePartChanges))
	if err != nil || !heardIn(&state, target.AppID) {
		return nil, ""
	}
	change, err := state.Change(pick.Number)
	if err != nil || change == nil || !change.Settled() {
		return nil, ""
	}
	if !change.OnMain() {
		return change, ""
	}
	ref := workflow.HQChange{AppID: target.AppID, Repos: change.RepoNames(), Number: pick.Number, Branch: pick.Branch}
	words := cmp.Or(learnChangeLanding(stateDir, ref, state, target.Repo, place), fmt.Sprintf("change #%d is merged", pick.Number))
	return nil, sentenceOf(words) + " Nothing was closed."
}

// landedMainWords asks main's refresh in each repository a close leaves some
// of the change's work on (repos[].mergedSha): the close records the change
// as told, so no later pass asks it.
func landedMainWords(stateDir string, target changeTarget, repos []hq.ChangeRepo) string {
	landed := hq.LandedRepos(repos)
	if len(landed) == 0 {
		return ""
	}
	return " " + sentenceOf(mainTakesTheMergeIn(stateDir, target.AppID, landed, target.Repo, repoDevHost(stateDir, target.AppID, target.Repo)))
}

// openWaiting opens, in the slot a close freed, the branch of target's
// repository that waited longest to open, as open-change opens it — under the
// task its refused open carried — and says so after words; nothing when none
// waits. Its answer, a refusal included, is open-change's own: a branch HQ
// still refuses keeps waiting.
func openWaiting(ctx context.Context, httpClient ops.HTTPDoer, deps ops.LeaseDeps, rt runtime.Info, work serverWork, target changeTarget, words string) (string, json.RawMessage) {
	waiting := workflow.ListHQWaitingOpens(deps.StateDir)
	i := slices.IndexFunc(waiting, func(w workflow.HQWaitingOpen) bool {
		return w.AppID == target.AppID && w.Repo == target.Repo
	})
	if i < 0 {
		return words, nil
	}
	w := waiting[i]
	answer, _, _ := handleOpenChange(ctx, httpClient, deps, rt, work, WorkflowInput{Action: "open-change", Branch: w.Branch, Title: w.Title, Service: w.Service, Task: w.Task})
	text := ""
	if len(answer.Content) == 1 {
		if content, ok := answer.Content[0].(*mcp.TextContent); ok {
			text = content.Text
		}
	}
	if !json.Valid([]byte(text)) {
		text = strconv.Quote(text)
	}
	said := fmt.Sprintf(" In the slot this freed, zcp opened %q, which waited to open (%q): `opened` is its answer — push and describe it as any open draft.", w.Branch, w.Title)
	if answer.IsError {
		said = fmt.Sprintf(" zcp tried to open %q, which waited to open, in the slot this freed: `opened` is the refusal.", w.Branch)
	}
	return words + said, json.RawMessage(text)
}

// changeProjectRefusal names an upstream refusal or a project confirmed gone;
// neither says that a close or an attachment is unsupported.
func changeProjectRefusal(refused *hq.RefusedError) string {
	switch {
	case refused.Status == http.StatusForbidden && refused.Code == "zerops_refused":
		return fmt.Sprintf("Zerops refused access (%s)", hqRefusalWords(refused))
	case refused.Status == http.StatusNotFound && refused.Code == "project_not_found" && refused.Reason == "project_gone":
		return "HQ reports this Mate's project is gone from its organisation"
	default:
		return ""
	}
}

// closeAccessRefusedWords is close-change's answer where HQ refused this
// Mate's access (accessRefusal): a known answer, so nothing was closed and
// asking again cannot close anything until the access is back.
func closeAccessRefusedWords(refusal string) string {
	return fmt.Sprintf("Nothing was closed. %s. Calling close-change again will not help until access is back. Tell the person their Mate's access to HQ was refused.", refusal)
}

// personClosesWords is close-change's answer where HQ closes no change for a
// Mate: a person closes it in its review, by its link; nothing changed here.
func personClosesWords(name, branch, url, why string) string {
	return fmt.Sprintf("Nothing was closed. %s. Ask the person to close %s on %q in its review (%s), and say why. Its branch is kept.",
		why, name, branch, url)
}

// heldByChangeWords answer a close HQ refused because another open change
// holds the change (zeropsio/mate-hq:spec/changes.md, change_held): final,
// as the holder carries the work and HQ closes the held change as carried
// when the holder is merged. holder is that change's number. A person's drop is offered only while
// HQ says the holder is not accepted: after that it blocks the holder's merge.
func heldByChangeWords(name, branch string, holder int, accepted bool) string {
	drop := fmt.Sprintf(" If it must leave the list now, the person can drop it in its card and its work stays in #%d, but only until #%d is accepted.", holder, holder)
	if accepted {
		drop = fmt.Sprintf(" Do not ask the person to drop it: that would block the Merge of #%d.", holder)
	}
	return fmt.Sprintf("Nothing was closed. #%d carries the work of %s on %q, and HQ closes it as carried when #%d is merged: leave it open, as asking again closes nothing.%s",
		holder, name, branch, holder, drop)
}

// closedRepos are the repositories HQ's answer to a close names the change
// touching, repo — the one the close was asked from — where it names none.
func closedRepos(closed hq.Change, repo string) []string {
	if repos := closed.RepoNames(); len(repos) > 0 {
		return repos
	}
	return []string{repo}
}
