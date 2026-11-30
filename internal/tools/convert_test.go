// Tests for: convert.go — error conversion and result helper functions.

package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/platform"
)

func TestConvertError_PlatformError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		err       error
		wantCode  string
		wantMsg   string
		wantIsErr bool
	}{
		{
			name:      "service not found",
			err:       platform.NewPlatformError(platform.ErrServiceNotFound, "Service 'api' not found", ""),
			wantCode:  platform.ErrServiceNotFound,
			wantMsg:   "Service 'api' not found",
			wantIsErr: true,
		},
		{
			name:      "auth required",
			err:       platform.NewPlatformError(platform.ErrAuthRequired, "Authentication required", ""),
			wantCode:  platform.ErrAuthRequired,
			wantMsg:   "Authentication required",
			wantIsErr: true,
		},
		{
			name:      "git worktree unsupported",
			err:       platform.NewPlatformError(platform.ErrGitWorktreeUnsupported, "app's .git is a regular file", "Replace .git with a real repository."),
			wantCode:  platform.ErrGitWorktreeUnsupported,
			wantMsg:   "app's .git is a regular file",
			wantIsErr: true,
		},
		{
			name:      "git submodules unsupported",
			err:       platform.NewPlatformError(platform.ErrGitSubmodulesUnsupported, "app has a .gitmodules file", "Vendor the submodule's content directly."),
			wantCode:  platform.ErrGitSubmodulesUnsupported,
			wantMsg:   "app has a .gitmodules file",
			wantIsErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := convertError(tt.err)

			if result.IsError != tt.wantIsErr {
				t.Errorf("IsError = %v, want %v", result.IsError, tt.wantIsErr)
			}

			text := getResultText(t, result)
			var parsed map[string]any
			if err := json.Unmarshal([]byte(text), &parsed); err != nil {
				t.Fatalf("failed to parse result JSON: %v", err)
			}
			if parsed["code"] != tt.wantCode {
				t.Errorf("code = %v, want %q", parsed["code"], tt.wantCode)
			}
			if parsed["error"] != tt.wantMsg {
				t.Errorf("error = %v, want %q", parsed["error"], tt.wantMsg)
			}
		})
	}
}

func TestConvertError_WithSuggestion(t *testing.T) {
	t.Parallel()
	err := platform.NewPlatformError(platform.ErrInvalidScaling, "minCpu must be <= maxCpu", "Swap the values")
	result := convertError(err)

	if !result.IsError {
		t.Error("IsError = false, want true")
	}

	text := getResultText(t, result)
	var parsed map[string]any
	if jsonErr := json.Unmarshal([]byte(text), &parsed); jsonErr != nil {
		t.Fatalf("failed to parse result JSON: %v", jsonErr)
	}
	if parsed["suggestion"] != "Swap the values" {
		t.Errorf("suggestion = %v, want %q", parsed["suggestion"], "Swap the values")
	}
}

func TestConvertError_GenericErrWrappedAsUnknown(t *testing.T) {
	t.Parallel()
	err := errors.New("something went wrong")
	result := convertError(err)

	if !result.IsError {
		t.Error("IsError = false, want true")
	}

	text := getResultText(t, result)
	var parsed map[string]any
	if jsonErr := json.Unmarshal([]byte(text), &parsed); jsonErr != nil {
		t.Fatalf("plain-text wire shape eliminated; expected JSON ErrorWire, got %q: %v", text, jsonErr)
	}
	if parsed["code"] != platform.ErrUnknown {
		t.Errorf("code = %q, want %q", parsed["code"], platform.ErrUnknown)
	}
	if parsed["error"] != "something went wrong" {
		t.Errorf("error = %q, want %q", parsed["error"], "something went wrong")
	}
}

func TestJsonResult(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		input    any
		wantJSON string
		wantErr  bool
	}{
		{
			name:     "map",
			input:    map[string]string{"key": "value"},
			wantJSON: `{"key":"value"}`,
		},
		{
			name:     "struct",
			input:    struct{ Name string }{Name: "test"},
			wantJSON: `{"Name":"test"}`,
		},
		{
			name:    "unmarshalable",
			input:   make(chan int),
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := jsonResult(tt.input)

			if tt.wantErr {
				if !result.IsError {
					t.Error("expected IsError for unmarshalable input")
				}
				return
			}

			if result.IsError {
				t.Error("unexpected IsError")
			}
			text := getResultText(t, result)
			if text != tt.wantJSON {
				t.Errorf("text = %q, want %q", text, tt.wantJSON)
			}
		})
	}
}

func TestTextResult(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		text string
	}{
		{name: "simple", text: "hello"},
		{name: "empty", text: ""},
		{name: "multiline", text: "line1\nline2"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := textResult(tt.text)

			if result.IsError {
				t.Error("unexpected IsError")
			}
			text := getResultText(t, result)
			if text != tt.text {
				t.Errorf("text = %q, want %q", text, tt.text)
			}
		})
	}
}

func TestConvertError_WithAPICode(t *testing.T) {
	t.Parallel()
	pe := platform.NewPlatformError(platform.ErrAPIError, "invalid yaml", "Check input")
	pe.APICode = "projectImportInvalidYaml"
	result := convertError(pe)

	if !result.IsError {
		t.Error("IsError = false, want true")
	}

	text := getResultText(t, result)
	var parsed map[string]any
	if err := json.Unmarshal([]byte(text), &parsed); err != nil {
		t.Fatalf("failed to parse result JSON: %v", err)
	}
	if parsed["apiCode"] != "projectImportInvalidYaml" {
		t.Errorf("apiCode = %v, want %q", parsed["apiCode"], "projectImportInvalidYaml")
	}
	if parsed["code"] != platform.ErrAPIError {
		t.Errorf("code = %v, want %q", parsed["code"], platform.ErrAPIError)
	}
}

func TestConvertError_WithoutAPICode(t *testing.T) {
	t.Parallel()
	pe := platform.NewPlatformError(platform.ErrServiceNotFound, "not found", "Check hostname")
	result := convertError(pe)

	text := getResultText(t, result)
	var parsed map[string]any
	if err := json.Unmarshal([]byte(text), &parsed); err != nil {
		t.Fatalf("failed to parse result JSON: %v", err)
	}
	if _, hasAPICode := parsed["apiCode"]; hasAPICode {
		t.Errorf("apiCode should not be present when empty, got %v", parsed["apiCode"])
	}
	if _, hasAPIMeta := parsed["apiMeta"]; hasAPIMeta {
		t.Errorf("apiMeta should not be present when empty, got %v", parsed["apiMeta"])
	}
}

func TestConvertError_WithAPIMeta(t *testing.T) {
	t.Parallel()
	// When PlatformError.APIMeta carries field-level detail, convertError
	// surfaces it into an "apiMeta" JSON array on the MCP response so the
	// LLM can read failing fields without trial-and-error.
	pe := platform.NewPlatformError(
		platform.ErrAPIError,
		"Invalid parameter provided.",
		"Field 'storage.mode' (mode not supported) rejected. Fix in YAML and retry.",
	)
	pe.APICode = "projectImportInvalidParameter"
	pe.APIMeta = []platform.APIMetaItem{
		{
			Code:  "projectImportInvalidParameter",
			Error: "Invalid parameter provided.",
			Metadata: map[string][]string{
				"storage.mode": {"mode not supported"},
			},
		},
	}

	result := convertError(pe)
	if !result.IsError {
		t.Fatal("IsError = false, want true")
	}

	text := getResultText(t, result)
	var parsed map[string]any
	if err := json.Unmarshal([]byte(text), &parsed); err != nil {
		t.Fatalf("failed to parse result JSON: %v", err)
	}

	metaRaw, ok := parsed["apiMeta"]
	if !ok {
		t.Fatalf("apiMeta absent from JSON %q", text)
	}
	metaArr, ok := metaRaw.([]any)
	if !ok {
		t.Fatalf("apiMeta = %T, want []any", metaRaw)
	}
	if len(metaArr) != 1 {
		t.Fatalf("apiMeta has %d items, want 1", len(metaArr))
	}
	item, ok := metaArr[0].(map[string]any)
	if !ok {
		t.Fatalf("apiMeta[0] = %T, want map[string]any", metaArr[0])
	}
	md, ok := item["metadata"].(map[string]any)
	if !ok {
		t.Fatalf("apiMeta[0].metadata = %T, want map", item["metadata"])
	}
	reasons, ok := md["storage.mode"].([]any)
	if !ok || len(reasons) != 1 || reasons[0] != "mode not supported" {
		t.Errorf("apiMeta[0].metadata[storage.mode] = %v, want [\"mode not supported\"]", md["storage.mode"])
	}
}

func TestConvertError_APIMetaEmptyOmitted(t *testing.T) {
	t.Parallel()
	// APIMeta = nil and APIMeta = [] are both absence — neither produces
	// a JSON key. Regression guard: previously adding APIMeta unconditionally
	// would have emitted "apiMeta":null for every error. That's worse UX
	// than omitting the key (consumers would have to special-case null vs
	// empty-array vs present-and-populated).
	for _, meta := range [][]platform.APIMetaItem{nil, {}} {
		pe := platform.NewPlatformError(platform.ErrAPIError, "boom", "")
		pe.APIMeta = meta
		text := getResultText(t, convertError(pe))
		var parsed map[string]any
		if err := json.Unmarshal([]byte(text), &parsed); err != nil {
			t.Fatalf("json unmarshal: %v", err)
		}
		if _, ok := parsed["apiMeta"]; ok {
			t.Errorf("apiMeta should be omitted when empty (got %v)", parsed["apiMeta"])
		}
	}
}

// getResultText extracts the text content from a CallToolResult.
func getResultText(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	if len(result.Content) == 0 {
		t.Fatal("no content in result")
	}
	tc, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected *mcp.TextContent, got %T", result.Content[0])
	}
	return tc.Text
}

// witness: internal/tools/convert.go | wire.Class = platform.ClassOf(err) → wire.Class = platform.ClassOf(pe)
func TestErrorClass_E8_ToolErrorCarriesClassAndSSHOutput(t *testing.T) {
	t.Parallel()
	out := "ssh: connect to host webstage port 22: Connection refused\n"
	result := convertError(&platform.SSHExecError{Hostname: "webstage", Output: out, Err: platform.ExitStatusError(255)})
	var wire ErrorWire
	if err := json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &wire); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if wire.Class != platform.ClassUnreachable || wire.Diagnostic != out {
		t.Fatalf("class %q, diagnostic %q; want unreachable and ssh's whole output", wire.Class, wire.Diagnostic)
	}
}

// witness: internal/tools/convert.go | if !processFailed(proc) { → if proc == nil || !processFailed(proc) || proc.FailReason == nil {
func TestErrorClass_E14_FailedProcessIsAnErrorInWords(t *testing.T) {
	t.Parallel()
	reason := `initialProcessStatusError: invalid initial status of "requested" process`
	for _, tc := range []struct{ action, status, want string }{
		{"stack.stop", platform.ProcessStatusFailed, "Zerops could not stop it."},
		{"stack.stop", platform.ProcessStatusCanceled, "Zerops canceled the stop."},
		{"stack.start", platform.ProcessStatusFailed, "Zerops could not start it."},
		{"stack.start", platform.ProcessStatusCanceled, "Zerops canceled the start."},
		{"stack.userDataFile", platform.ProcessStatusFailed, "Zerops could not update its env."},
		{"stack.userDataFile", platform.ProcessStatusCanceled, "Zerops canceled the env update."},
		{"stack.unheardOf", platform.ProcessStatusFailed, "Zerops could not finish this."},
		{"stack.unheardOf", platform.ProcessStatusCanceled, "Zerops could not finish this."},
	} {
		for _, failReason := range []*string{nil, &reason} {
			t.Run(fmt.Sprintf("%s %s reason %t", tc.action, tc.status, failReason != nil), func(t *testing.T) {
				t.Parallel()
				proc := &platform.Process{ID: "1rSFJQrASCGBnvqjQgDBFA", ActionName: tc.action, Status: tc.status, FailReason: failReason}
				result := processResult(manageResponse{Process: proc, NextActions: nextActionManageStop}, proc, "its mount stayed")
				var wire ErrorWire
				if err := json.Unmarshal([]byte(getResultText(t, result)), &wire); err != nil || !result.IsError {
					t.Fatalf("isError %t, %v", result.IsError, err)
				}
				if wire.Error != tc.want || wire.Code != platform.ErrAPIError || wire.Class != platform.ClassFailed ||
					!strings.Contains(wire.Suggestion, "read the reason") {
					t.Errorf("wire = %+v, want %q", wire, tc.want)
				}
				kept := []string{proc.ID, tc.action, tc.status, "its mount stayed"}
				if failReason != nil {
					kept = append(kept, reason)
				}
				for _, want := range kept {
					if !strings.Contains(wire.Diagnostic, want) {
						t.Errorf("diagnostic %q misses %q", wire.Diagnostic, want)
					}
				}
			})
		}
	}
	for _, proc := range []*platform.Process{
		nil,
		{ID: "p", ActionName: "stack.stop", Status: platform.ProcessStatusFinished},
		{ID: "p", ActionName: "stack.stop", Status: "RUNNING"},
	} {
		body := manageResponse{Process: proc, NextActions: nextActionManageStop}
		if result := processResult(body, proc); result.IsError || getResultText(t, result) != getResultText(t, jsonResult(body)) {
			t.Errorf("process %+v: isError %t, body %s", proc, result.IsError, getResultText(t, result))
		}
	}
}

// witness: internal/tools/convert.go | wire.Error = refused.Words() → wire.Error = raw
func TestErrorClass_E15_HQRefusalIsWordsAndKeepsItsLine(t *testing.T) {
	t.Parallel()
	moved := &hq.RefusedError{Status: 409, Code: "conflict", Reason: "main_moved"}
	const movedLine = "hq refused: 409 conflict (main_moved)"
	for _, tc := range []struct {
		name                     string
		err                      error
		words, apiCode, diagnose string
	}{
		{"bare", moved, "HQ refused this: main moved.", moved.Reason, movedLine},
		{"wrapped", fmt.Errorf("run Preview build b1: %w", moved), "HQ refused this: main moved.", moved.Reason, "run Preview build b1: " + movedLine},
		{"code only", &hq.RefusedError{Status: 403, Code: "key_refused"}, "HQ refused this: key refused.", "key_refused", "hq refused: 403 key_refused"},
		{"neither", &hq.RefusedError{Status: 502}, "HQ refused this.", "", "hq refused: 502"},
		{"worded", causedError(moved, platform.ErrAPIError, "The base moved under this draft.", ""), "The base moved under this draft.", moved.Reason, movedLine},
		{"worded around the line", causedError(moved, platform.ErrAPIError, fmt.Sprintf(`HQ did not open work in "code" (%v).`, moved), ""), `HQ did not open work in "code" (HQ refused this: main moved).`, moved.Reason, movedLine},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var wire ErrorWire
			if err := json.Unmarshal([]byte(getResultText(t, convertError(tc.err))), &wire); err != nil {
				t.Fatal(err)
			}
			if wire.Error != tc.words || wire.APICode != tc.apiCode || !strings.Contains(wire.Diagnostic, tc.diagnose) {
				t.Errorf("wire = %+v, want %q, apiCode %q, diagnostic %q", wire, tc.words, tc.apiCode, tc.diagnose)
			}
		})
	}
}

// witness: internal/tools/hq_change.go | causedError(err, platform.ErrPrerequisiteMissing, err.Error(), suggestion) → platform.NewPlatformError(platform.ErrPrerequisiteMissing, err.Error(), suggestion)
func TestErrorClass_E16_WorkBuildRefusalIsWordsWithItsSuggestion(t *testing.T) {
	t.Parallel()
	var body struct {
		Code   string `json:"code"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(hqtest.PreviewMainMoved), &body); err != nil {
		t.Fatal(err)
	}
	moved := fmt.Errorf("run Preview build build-1: %w", &hq.RefusedError{Status: 409, Code: body.Code, Reason: body.Reason})
	var wire ErrorWire
	if err := json.Unmarshal([]byte(getResultText(t, convertError(workBuildRefusal(moved), WithRecoveryStatus()))), &wire); err != nil {
		t.Fatal(err)
	}
	if wire.Error != "HQ refused this: main moved." || wire.APICode != body.Reason || wire.Class != platform.ClassRefused ||
		wire.Suggestion != "Stop the queued build, fetch main and call build again." ||
		!strings.Contains(wire.Diagnostic, "hq refused: 409 conflict (main_moved)") {
		t.Errorf("wire = %+v", wire)
	}
}
