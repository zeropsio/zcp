package tools

import (
	"context"
	"errors"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
)

// manageResponse wraps a Process with NextActions for the MCP response.
type manageResponse struct {
	*platform.Process
	waitCut
	NextActions string `json:"nextActions,omitempty"`
}

// ManageInput is the input type for zerops_manage.
type ManageInput struct {
	Action          string `json:"action"          jsonschema:"Lifecycle action: start, stop, restart, reload."`
	ServiceHostname string `json:"serviceHostname" jsonschema:"Hostname of the service to manage."`
}

// RegisterManage registers the zerops_manage tool. In a Mate it refuses a
// change's preview (refuseKeptService).
func RegisterManage(srv *mcp.Server, client platform.Client, projectID string, rt runtime.Info) {
	addFollowedTool(srv, &mcp.Tool{
		Name:        "zerops_manage",
		Description: "Manage service lifecycle: start, stop, restart, reload. After an env change restart, NOT reload — a runtime keeps its boot env; PHP-FPM keeps its boot config. reload (~4s) is for graceful config/code reloads. A Zerops Box is the opposite: reload applies an API key change, keeping sandboxes running; restart/stop park them.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Manage service lifecycle",
			IdempotentHint:  true,
			DestructiveHint: boolPtr(false),
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest, input ManageInput) (*mcp.CallToolResult, any, error) {
		if input.Action == "" {
			return convertError(platform.NewPlatformError(
				platform.ErrInvalidParameter, "Action is required",
				"Use start, stop, restart, or reload")), nil, nil
		}
		if input.ServiceHostname == "" {
			return convertError(platform.NewPlatformError(
				platform.ErrServiceRequired, "Service hostname is required",
				"Provide serviceHostname parameter")), nil, nil
		}
		if err := refuseKeptService(ctx, client, projectID, "", rt.MateEnabled, input.ServiceHostname, ""); err != nil {
			return convertError(err), nil, nil
		}

		onProgress := buildProgressCallback(ctx, req)

		switch input.Action {
		case actionStart:
			proc, err := ops.Start(ctx, client, projectID, input.ServiceHostname)
			if err != nil {
				return convertError(err), nil, nil
			}
			finalProc, cut := pollManageProcess(ctx, client, proc, onProgress)
			return processResult(manageResponse{Process: finalProc, waitCut: cut, NextActions: nextActionManageStart}, finalProc), nil, nil
		case "stop":
			proc, svc, err := ops.Stop(ctx, client, projectID, input.ServiceHostname)
			if err != nil {
				return convertError(err), nil, nil
			}
			finalProc, cut := pollManageProcess(ctx, client, proc, onProgress)
			next := withBoxLifecycleNotice(svc, ops.BoxActionStop, nextActionManageStop)
			return processResult(manageResponse{Process: finalProc, waitCut: cut, NextActions: next}, finalProc), nil, nil
		case "restart":
			proc, svc, err := ops.Restart(ctx, client, projectID, input.ServiceHostname)
			if err != nil {
				return convertError(err), nil, nil
			}
			finalProc, cut := pollManageProcess(ctx, client, proc, onProgress)
			next := withBoxLifecycleNotice(svc, ops.BoxActionRestart, nextActionManageRestart)
			return processResult(manageResponse{Process: finalProc, waitCut: cut, NextActions: next}, finalProc), nil, nil
		case "reload":
			proc, err := ops.Reload(ctx, client, projectID, input.ServiceHostname)
			if err != nil {
				return convertError(err), nil, nil
			}
			finalProc, cut := pollManageProcess(ctx, client, proc, onProgress)
			return processResult(manageResponse{Process: finalProc, waitCut: cut, NextActions: nextActionManageReload}, finalProc), nil, nil
		default:
			return convertError(platform.NewPlatformError(
				platform.ErrInvalidParameter, "Invalid action '"+input.Action+"'",
				"Use start, stop, restart, or reload")), nil, nil
		}
	})
}

// withBoxLifecycleNotice puts in front of next what a restart or stop did to
// a Zerops Box's running sandboxes (ops.BoxLifecycleNotice), read from svc —
// the service the stop or restart resolved; next alone for any other service.
func withBoxLifecycleNotice(svc *platform.ServiceStack, action, next string) string {
	if svc == nil {
		return next
	}
	notice := ops.BoxLifecycleNotice(svc.Name, svc.ServiceStackTypeInfo.ServiceStackTypeVersionName, action)
	if notice == "" {
		return next
	}
	return notice + " " + next
}

// waitCut is why a wait answered before its process ended: the wait's own time
// or the call ran out (TimedOut), or Zerops refused to read the process, in
// Zerops' words with the process id (Refused). Zero: the process ended.
type waitCut struct {
	TimedOut bool   `json:"timedOut,omitempty"`
	Refused  string `json:"refused,omitempty"`
}

// waitCutBy reads err, a wait's error on what ("process <id>"); again is the
// call that asks for its end later, "" when the caller names it itself.
func waitCutBy(ctx context.Context, err error, what, again string) waitCut {
	var pe *platform.PlatformError
	known := errors.As(err, &pe)
	switch {
	case err == nil:
		return waitCut{}
	case ctx.Err() != nil, known && pe.Code == platform.ErrAPITimeout:
		return waitCut{TimedOut: true}
	}
	words := err.Error()
	if known {
		words = fmt.Sprintf("%s (%s)", pe.Message, pe.Code)
	}
	refused := fmt.Sprintf("Zerops refused to read %s: %s", what, words)
	if again != "" {
		refused += ". Its end is not known; ask again with " + again + "."
	}
	return waitCut{Refused: refused}
}

// pollManageProcess waits for a process to end and returns its final state. A
// wait cut short returns the original process and why it was cut.
func pollManageProcess(
	ctx context.Context,
	client platform.Client,
	proc *platform.Process,
	onProgress ops.ProgressCallback,
) (*platform.Process, waitCut) {
	if proc == nil || proc.ID == "" {
		return proc, waitCut{}
	}
	started := ops.StartedProcess{ProcessID: proc.ID, Action: proc.ActionName, Status: proc.Status}
	if len(proc.ServiceStacks) > 0 {
		started.Service = proc.ServiceStacks[0].Name
	}
	ops.TellStarted(ctx, started)
	finalProc, err := ops.PollProcess(ctx, client, proc.ID, onProgress)
	if err != nil {
		return proc, waitCutBy(ctx, err, "process "+proc.ID, fmt.Sprintf(`zerops_process action="status" processId=%q`, proc.ID))
	}
	return finalProc, waitCut{}
}
