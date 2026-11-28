package tools

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/workflow"
)

// describeStateUnknown is describe-change's answer when no change is on
// record and the Mate's own state, the only word on which one is open,
// could not be read: nothing was written, and nothing is kept. where names
// the branch or repository looked at.
func describeStateUnknown(address, where string, err error) string {
	return fmt.Sprintf("Nothing was written: whether a change is open %s is unknown — HQ at %s did not tell (the last answer: %s). "+
		`Call describe-change again once HQ answers; if it still does not, tell the person HQ is not answering.`,
		where, address, hqNotServingWords(err))
}

// hqChangeHoldWait bounds how long a describe waits for its change while
// another step holds it; a var so tests shorten it.
var hqChangeHoldWait = 2 * time.Minute

// holdChangeToDescribe holds the change a describe writes onto
// (workflow.HoldHQChange), so a describe never interleaves with a pass
// learning what became of it, nor with another describe of it: a pass
// forgetting the change while a describe writes onto it would leave the words
// on a change zcp no longer keeps, or lose them. It answers how to let go,
// or — the change held past the wait — the refusal that says nothing was
// written. The pair's checkout is not the change's: no pair is held.
func holdChangeToDescribe(ctx context.Context, stateDir string, target changeTarget, number int) (func(), *mcp.CallToolResult) {
	return holdChange(ctx, stateDir, target, number, fmt.Sprintf("Nothing was written onto change #%d in %q", number, target.Repo), "describe-change")
}

// holdChange holds change number of target's repository for one step, waiting
// up to hqChangeHoldWait; nothing is the words that open the refusal of a
// change held past the wait, action the zerops_workflow action to call again.
func holdChange(ctx context.Context, stateDir string, target changeTarget, number int, nothing, action string) (func(), *mcp.CallToolResult) {
	release, err := workflow.HoldHQChange(ctx, stateDir, target.AppID, target.Repo, number, hqChangeHoldWait)
	if err != nil {
		why := fmt.Sprintf("it could not be held (%v)", err)
		if errors.Is(err, workflow.ErrHQChangeBusy) {
			why = fmt.Sprintf("another step held it for %s (a describe or close of it, or a pass learning what became of it)", hqChangeHoldWait)
		}
		return nil, convertError(platform.NewPlatformError(
			platform.ErrPrerequisiteMissing,
			fmt.Sprintf("%s: %s.", nothing, why),
			fmt.Sprintf(`Call zerops_workflow action=%q again once that is done.`, action),
		), WithRecoveryStatus())
	}
	return release, nil
}
