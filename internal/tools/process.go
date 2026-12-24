package tools

import (
	"context"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
)

// processWaitAnswer bounds one action="wait" call where no server says that the
// person wrote: a message reaches the agent only between two calls, so a longer
// wait would hold it (HandedCalls.holdWait).
var processWaitAnswer = time.Minute

// ProcessInput is the input type for zerops_process.
type ProcessInput struct {
	ProcessID  string   `json:"processId,omitempty"  jsonschema:"Process ID — for action status (default), cancel, or wait."`
	ProcessIDs []string `json:"processIds,omitempty" jsonschema:"Process IDs to wait on together (action=wait)."`
	Service    string   `json:"service,omitempty"    jsonschema:"Hostname to wait on (action=wait): waits the service's in-flight processes (build, deploy, queued ops). Preferred 'wait until ready' form."`
	Action     string   `json:"action,omitempty"     jsonschema:"status (default) | wait | cancel."`
}

// RegisterProcess registers the zerops_process tool.
func RegisterProcess(srv *mcp.Server, client platform.Client, projectID string) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "zerops_process",
		Description: "Check, wait for, or cancel async work. Mutating tools wait unless follow=false. action=\"wait\": service=<hostname> waits its running processes, or names its last one once all ended, also for a call cut off before its answer; processId/processIds: specific ones. timedOut=true: still running when the wait ended, wait again. action=\"cancel\" stops a pending, uploading, waiting or building process; action=\"status\" (default) reads one.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Wait for, check, or cancel async process",
			IdempotentHint:  true,
			DestructiveHint: boolPtr(false),
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest, input ProcessInput) (*mcp.CallToolResult, any, error) {
		action := input.Action
		if action == "" {
			action = actionStatus
		}

		switch action {
		case actionStatus:
			result, err := ops.GetProcessStatus(ctx, client, input.ProcessID)
			if err != nil {
				return convertError(err), nil, nil
			}
			return jsonResult(result), nil, nil
		case "wait":
			// Progress notifications keep the MCP connection alive across a
			// multi-minute build wait (same mechanism the deploy/import polls use);
			// PollProcess emits them only one interval before any response, so the
			// documented progress/response race never triggers.
			onProgress := buildProgressCallback(ctx, req)
			var (
				result *ops.WaitResult
				err    error
			)
			ids := input.ProcessIDs
			if input.ProcessID != "" {
				ids = append(ids, input.ProcessID)
			}
			on := ids
			if input.Service != "" {
				on = []string{input.Service}
			}
			wctx, end := handedCallsOf(ctx).holdWait(ctx, on)
			defer end()
			if input.Service != "" {
				result, err = ops.WaitServiceSettled(wctx, client, projectID, input.Service, onProgress)
			} else {
				result, err = ops.WaitProcesses(wctx, client, ids, onProgress)
			}
			if err != nil {
				return convertError(err), nil, nil
			}
			return waitWithHanded(wctx, result), nil, nil
		case "cancel":
			result, err := ops.CancelProcess(ctx, client, input.ProcessID)
			if err != nil {
				return convertError(err), nil, nil
			}
			return jsonResult(result), nil, nil
		default:
			return convertError(platform.NewPlatformError(
				platform.ErrInvalidParameter,
				"Invalid action '"+action+"'",
				"Use 'status', 'wait', or 'cancel'",
			)), nil, nil
		}
	})
}
