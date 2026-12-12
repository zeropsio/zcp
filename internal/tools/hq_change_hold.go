package tools

import (
	"context"
	"errors"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/workflow"
)

// describeStateUnknown is describe-change's answer when no change is on
// record and the Mate's own state, the only word on which one is open,
// could not be read: nothing was written, and nothing is kept. where names
// the branch or repository looked at.
func describeStateUnknown(where string, err error) string {
	return fmt.Sprintf("Nothing was asked. Whether work is open %s is unknown (%v). Call describe-change again once the Mate's state can be read.", where, err)
}

// holdChangeToDescribe holds the change a describe writes onto
// (workflow.HoldHQChange), so a describe never interleaves with a pass
// learning what became of it, nor with another describe of it: a pass
// forgetting the change while a describe writes onto it would leave the words
// on a change zcp no longer keeps, or lose them. It answers how to let go, or
// the refusal that says nothing was written. The pair's checkout is not the
// change's: no pair is held.
func holdChangeToDescribe(ctx context.Context, stateDir string, target changeTarget, pick changePick) (func(), *mcp.CallToolResult) {
	return holdChange(ctx, stateDir, target, pick.Number, workflow.HQChangeHeldByDescribe, fmt.Sprintf("Nothing was written onto %s in %q", pick.Name, target.Repo), "describe-change")
}

// holdChange holds target's application's change number for one step of
// kind by. A pass holding it is waited for until it lets go, which is within
// its own short step; another describe or close of the change is answered
// at once. nothing is the words that open the refusal, action the
// zerops_workflow action to call again.
func holdChange(ctx context.Context, stateDir string, target changeTarget, number int, by workflow.HQChangeHolder, nothing, action string) (func(), *mcp.CallToolResult) {
	release, err := workflow.HoldHQChange(ctx, stateDir, target.AppID, number, by)
	if err != nil {
		why := fmt.Sprintf("it could not be held (%v)", err)
		var held *workflow.HQChangeHeldError
		if errors.As(err, &held) {
			why = heldChangeWords(held.By)
		}
		return nil, convertError(platform.NewPlatformError(
			platform.ErrPrerequisiteMissing,
			fmt.Sprintf("%s: %s.", nothing, why),
			fmt.Sprintf(`Call zerops_workflow action=%q again once that call has answered.`, action),
		), WithRecoveryStatus())
	}
	return release, nil
}

// heldChangeWords names the step that holds the change right now.
func heldChangeWords(by workflow.HQChangeHolder) string {
	switch by {
	case workflow.HQChangeHeldByDescribe:
		return "another describe-change call is writing onto it right now"
	case workflow.HQChangeHeldByClose:
		return "a close-change call is closing it right now"
	case workflow.HQChangeHeldByPass:
	}
	return "another step holds it right now"
}
