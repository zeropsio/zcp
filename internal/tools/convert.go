package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
)

// Local aliases of platform process/build/service status values — kept
// so call sites stay readable without sprinkling the platform. prefix
// everywhere. Source: internal/platform/types.go.
const (
	serviceStatusRunning       = platform.ServiceStatusRunning
	serviceStatusActive        = platform.ServiceStatusActive
	serviceStatusNew           = platform.ServiceStatusNew
	serviceStatusReadyToDeploy = platform.ServiceStatusReadyToDeploy
)

const (
	actionStatus                 = "status"
	statusActive                 = platform.ServiceStatusActive
	statusDeployed               = platform.BuildStatusDeployed
	statusBuildFailed            = platform.BuildStatusBuildFailed
	statusPreparingRuntimeFailed = platform.BuildStatusPreparingRuntimeFail
	statusDeployFailed           = platform.BuildStatusDeployFailed
	statusCanceled               = platform.ProcessStatusCanceled
	statusFinished               = platform.ProcessStatusFinished
	statusFailed                 = platform.ProcessStatusFailed
)

// wrapStageErr preserves a typed PlatformError when the underlying err
// already carries one, prefixing the message with stage for UX context;
// otherwise wraps the raw error in a generic ErrAPIError-coded
// PlatformError. Used by lifecycle pipeline sites (ComputeEnvelope,
// LoadAtomCorpus, Synthesize) so a corrupt-work-session error
// surfaces its recovery Suggestion to the LLM instead of being
// flattened to ErrNotImplemented with no suggestion.
func wrapStageErr(stage string, err error) *platform.PlatformError {
	var pe *platform.PlatformError
	if errors.As(err, &pe) {
		out := *pe
		out.Message = fmt.Sprintf("%s: %s", stage, pe.Message)
		return &out
	}
	return platform.NewPlatformError(
		platform.ErrAPIError,
		fmt.Sprintf("%s: %v", stage, err),
		"")
}

// convertError converts an error to a CallToolResult with IsError=true.
// Every error becomes the canonical ErrorWire JSON shape — generic Go
// errors are wrapped as platform.NewPlatformError(ErrUnknown, ...) at
// this boundary so the wire never carries a plain-text error response.
//
// For workflow-aware handlers that should attach a recovery hint or
// multi-check failures, use convertErrorWith(err, opts...) — convertError
// is the bare entry point for handlers without workflow context.
//
// Every optional field (suggestion, apiCode, diagnostic, apiMeta, checks,
// recovery) is emitted only when populated — consumers rely on
// absence-means-empty.
func convertError(err error, opts ...ErrorOption) *mcp.CallToolResult {
	var pe *platform.PlatformError
	var sshFailure *platform.SSHExecError
	switch {
	case errors.As(err, &pe):
	case errors.As(err, &sshFailure):
		// An ssh call no caller coded is an ssh failure, never UNKNOWN.
		pe = platform.NewPlatformError(platform.ErrSSHFailed, err.Error(), "")
	default:
		// Plain Go error → wrap as typed ErrUnknown. Plain-text wire
		// shape eliminated; every error response is typed JSON.
		pe = platform.NewPlatformError(platform.ErrUnknown, err.Error(), "")
	}
	wire := platformErrorToWire(pe)
	// The class and the ssh output come from err itself: a plain error
	// wrapped as ErrUnknown above is not zcp's refusal.
	wire.Class = platform.ClassOf(err)
	var sshErr *platform.SSHExecError
	if wire.Diagnostic == "" && errors.As(err, &sshErr) {
		wire.Diagnostic = sshErr.Output
	}
	wordHQRefusal(&wire, err)
	for _, opt := range opts {
		opt(&wire)
	}
	// Single owner of the user-owned-credential contract: applied last so it
	// rides every credential-class error regardless of which handler built it
	// (B6b — agents fabricated PATs when the actor was left implicit).
	appendCredentialContract(&wire)
	b, marshalErr := json.Marshal(wire)
	if marshalErr != nil {
		// Fallback: emit a typed marshal-error rather than panicking.
		// This branch is unreachable in practice (ErrorWire is plain
		// JSON-marshalable) but guards against future schema mistakes.
		// The literal fallback can't itself fail to marshal — only
		// declared string fields, no funcs/channels.
		fallback, _ := json.Marshal(ErrorWire{ //nolint:errchkjson // simple-string struct can't fail
			Code:  platform.ErrUnknown,
			Error: fmt.Sprintf("marshal error: %v", marshalErr),
		})
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: string(fallback)}},
			IsError: true,
		}
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: string(b)}},
		IsError: true,
	}
}

// causedError is a PlatformError in a caller's own words that keeps the error
// they answer, so convertError reads its class and HQ's refusal from it.
func causedError(cause error, code, message, suggestion string) *platform.PlatformError {
	pe := platform.NewPlatformError(code, message, suggestion)
	pe.Cause = cause
	return pe
}

// wordHQRefusal moves an HQ refusal's log line out of the error: HQ's words
// stand for the whole message where no caller said its own (the line alone, or
// Go wraps in front of it), and for the line inside a caller's words. HQ's
// reason rides apiCode, the line the diagnostic.
func wordHQRefusal(wire *ErrorWire, err error) {
	var refused *hq.RefusedError
	if !errors.As(err, &refused) {
		return
	}
	if wire.APICode == "" {
		wire.APICode = refused.Reason
	}
	if wire.APICode == "" {
		wire.APICode = refused.Code
	}
	raw := refused.Error()
	if strings.HasSuffix(wire.Error, raw) && wire.Error == unwordedMessage(err) {
		raw = wire.Error
		wire.Error = refused.Words()
	} else {
		wire.Error = strings.ReplaceAll(wire.Error, raw, strings.TrimSuffix(refused.Words(), "."))
	}
	switch {
	case wire.Diagnostic == "":
		wire.Diagnostic = raw
	case !strings.Contains(wire.Diagnostic, raw):
		wire.Diagnostic += "\n" + raw
	}
}

// unwordedMessage is the message err has when nobody on its way worded it: a
// plain error's own, or a PlatformError's cause's.
func unwordedMessage(err error) string {
	var pe *platform.PlatformError
	if !errors.As(err, &pe) {
		return err.Error()
	}
	if pe.Cause == nil {
		return ""
	}
	return pe.Cause.Error()
}

// jsonResult marshals v to JSON and returns it as a CallToolResult.
func jsonResult(v any) *mcp.CallToolResult {
	b, err := json.Marshal(v)
	if err != nil {
		return convertError(fmt.Errorf("marshal error: %w", err))
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}
}

// processResult is the tool result of a response whose operation ran as the
// platform process proc (its final state, after pollManageProcess): v as JSON,
// or processEndedError when proc ended FAILED or CANCELED, so a failed change
// never reads as done. A nil proc (the API answered without one) or one still
// in flight (the poll timed out) stays a success. also is what else the call
// met, which a failure's diagnostic keeps.
func processResult(v any, proc *platform.Process, also ...string) *mcp.CallToolResult {
	if !processFailed(proc) {
		return jsonResult(v)
	}
	pe := causedError(processEndedError{proc}, platform.ErrAPIError, processFailedWords(proc),
		"Nothing it was asked to change is confirmed; read the reason in diagnostic before calling again.")
	pe.Diagnostic = strings.Join(append([]string{processLine(proc)}, also...), "\n")
	return convertError(pe)
}

// processFailed reports whether proc is a platform process that ended FAILED
// or CANCELED.
func processFailed(proc *platform.Process) bool {
	return proc != nil &&
		(ops.ProcessOutcomeOf(proc.Status) == ops.ProcessFailed || ops.ProcessOutcomeOf(proc.Status) == ops.ProcessCanceled)
}

// processEndedError is a platform process that ended FAILED or CANCELED.
type processEndedError struct{ proc *platform.Process }

func (e processEndedError) Error() string { return processLine(e.proc) }

// Class is an operation that ran and failed (platform.Classed).
func (e processEndedError) Class() platform.ErrorClass { return platform.ClassFailed }

// processLine is a process as a diagnostic names it: its id, action and
// status, and the platform's reason verbatim.
func processLine(proc *platform.Process) string {
	line := fmt.Sprintf("process %s (%s) %s", proc.ID, proc.ActionName, proc.Status)
	if proc.FailReason != nil && *proc.FailReason != "" {
		line += ": " + *proc.FailReason
	}
	return line
}

// processFailedWords says what Zerops did not do, without the service, which
// the chat's row names. An action word of two parts is its object and what is
// done to it ("env-update").
func processFailedWords(proc *platform.Process) string {
	word, known := ops.ProcessActionWord(proc.ActionName)
	if !known {
		return "Zerops could not finish this."
	}
	if ops.ProcessOutcomeOf(proc.Status) == ops.ProcessCanceled {
		return "Zerops canceled the " + strings.ReplaceAll(word, "-", " ") + "."
	}
	if object, verb, two := strings.Cut(word, "-"); two {
		return fmt.Sprintf("Zerops could not %s its %s.", verb, object)
	}
	return "Zerops could not " + word + " it."
}

// textResult returns a plain text CallToolResult.
func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

// boolPtr returns a pointer to b. Used for optional bool fields in ToolAnnotations.
func boolPtr(b bool) *bool { return &b }

// buildProgressCallback returns an ops.ProgressCallback wired to MCP progress
// notifications if the client provided a progressToken. Returns nil otherwise.
func buildProgressCallback(ctx context.Context, req *mcp.CallToolRequest) ops.ProgressCallback {
	if req == nil || req.Params == nil {
		return nil
	}
	token := req.Params.GetProgressToken()
	if token == nil {
		return nil
	}
	return func(message string, progress, total float64) {
		_ = req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{
			ProgressToken: token,
			Message:       message,
			Progress:      progress,
			Total:         total,
		})
	}
}
