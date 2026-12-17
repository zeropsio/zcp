package tools

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
)

// retryBuildResult is retry-build's answer.
type retryBuildResult struct {
	PullRequest    int                  `json:"pullRequest,omitempty"`
	PullRequestURL string               `json:"pullRequestUrl,omitempty"`
	BuildID        string               `json:"buildId,omitempty"`
	State          hq.PreviewBuildState `json:"state,omitempty"`
	Message        string               `json:"message"`
}

// handleRetryBuild is zerops_workflow action="retry-build" on the change the
// call names by branch or service, or the repository's only open one.
func handleRetryBuild(ctx context.Context, httpClient ops.HTTPDoer, deps ops.LeaseDeps, rt runtime.Info, input WorkflowInput) (*mcp.CallToolResult, any, error) {
	stateDir := deps.StateDir
	hqc, linked := openHQ(httpClient, rt)
	if !linked {
		return convertError(platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			"retry-build needs an HQ link. This Mate is not linked yet.",
			"Link this Mate to HQ before calling retry-build."), WithRecoveryStatus()), nil, nil
	}
	target, err := resolveChangeTarget(stateDir, changeAsk{Service: input.Service, Branch: input.Branch, Verb: changeVerbRetry})
	if err != nil {
		return convertError(err, WithRecoveryStatus()), nil, nil
	}
	state, err := target.readState(hqc.ReadMate(hq.MatePartChanges))
	if err != nil {
		return convertError(causedError(err, platform.ErrAPIError,
			fmt.Sprintf("Nothing was asked. Which work this Mate has open in %q is unknown (%v).", target.Repo, err),
			`Call zerops_workflow action="retry-build" again once HQ answers.`), WithRecoveryStatus()), nil, nil
	}
	pick, err := target.pick(&state, changesIn(hqChanges(stateDir), target.AppID, target.Repo), changeVerbRetry)
	if err != nil {
		return convertError(err, WithRecoveryStatus()), nil, nil
	}
	if pick.Number == 0 {
		return jsonResult(retryBuildResult{Message: fmt.Sprintf("This Mate has no work open %s in HQ, so there is no build to retry.", describedWhere(target))}), nil, nil
	}
	result := retryBuildResult{PullRequest: pick.Number, PullRequestURL: hqc.ChangeURL(target.AppID, pick.Number)}
	callCtx, cancel := context.WithTimeout(ctx, hqCallTimeout)
	receipt, err := hqc.RetryBuild(callCtx, pick.Number)
	cancel()
	result.Message = retryBuildWords(pick.Name, receipt, err)
	if err != nil && result.Message == "" {
		return convertError(causedError(err, platform.ErrAPIError,
			fmt.Sprintf("HQ did not answer the retry of %s's build (%v).", pick.Name, err),
			`Call zerops_workflow action="retry-build" again: HQ never queues a second build while one is open.`), WithRecoveryStatus()), nil, nil
	}
	result.BuildID, result.State = receipt.BuildID, receipt.State
	return jsonResult(result), nil, nil
}

// retryBuildWords is HQ's answer to a retry of name's build said to the
// agent; "" for an error that is no answer of HQ's.
func retryBuildWords(name string, receipt hq.PreviewBuildReceipt, err error) string {
	var refused *hq.RefusedError
	switch {
	case err == nil:
		return fmt.Sprintf("A new build of %s's handed-over revision is %s. Mate shows its progress, and you are called only if it fails. End your turn.", name, receipt.State)
	case errors.As(err, &refused) && refused.Status == http.StatusConflict && refused.Reason == "build_open":
		return fmt.Sprintf("A build of %s is already running, so nothing was queued. Mate shows its outcome. End your turn.", name)
	case errors.As(err, &refused) && refused.Status == http.StatusConflict && refused.Reason == "revision_not_ready":
		return fmt.Sprintf("%s has no failed handover build to retry at its handed-over revision: its last build there did not fail, was the build of the person's acceptance (which the person runs again, or a new commit and handover does), or the Draft moved since its handover. After a new commit, hand over again instead.", name)
	case errors.As(err, &refused):
		return fmt.Sprintf("HQ refused the retry of %s's build (%s).", name, hqRefusalWords(refused))
	}
	return ""
}
