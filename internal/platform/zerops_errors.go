package platform

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strings"

	"github.com/zeropsio/zerops-go/apiError"
)

// mapSDKError converts SDK/API errors to ZCP platform errors.
func mapSDKError(err error, entityType string) error {
	if err == nil {
		return nil
	}

	var apiErr apiError.Error
	if errors.As(err, &apiErr) {
		return mapAPIError(apiErr, entityType)
	}

	var netErr *net.OpError
	if errors.As(err, &netErr) {
		return withCause(NewPlatformError(ErrNetworkError, err.Error(), "Check network connectivity"), err)
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return withCause(NewPlatformError(ErrNetworkError, err.Error(), "Check API host DNS"), err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return withCause(NewPlatformError(ErrAPITimeout, "the Zerops API did not answer in time", "Retry the operation"), err)
	}
	if errors.Is(err, context.Canceled) {
		return withCause(NewPlatformError(ErrAPIError, "request canceled", ""), err)
	}

	errStr := err.Error()
	if strings.Contains(errStr, "connection refused") || strings.Contains(errStr, "no such host") {
		return withCause(NewPlatformError(ErrNetworkError, errStr, "Check API host and network"), err)
	}

	pe := withCause(NewPlatformError(ErrAPIError, errStr, ""), err)
	// A non-JSON answer reaches here as the SDK's "<status line>: <body>" —
	// a gateway's 404/502/503/504 page among them (IsTransient).
	if unnamedAnswer(leadingStatus(errStr)) {
		pe.serverSide = true
	}
	return pe
}

// mapWriteError is mapSDKError for a call that changes something in Zerops:
// op says what it does ("start service <id>") and object whose state tells
// whether it was done ("service <id>"). A write whose answer was lost (a
// timeout, a connection that failed once open, a cancel, a 5xx, an answer
// that could not be read) may have been done, so it is uncertain
// (ErrZeropsWriteUncertain): never transient, of no class, and its words send
// the agent to read the object before anything else. A write that never left
// (writeSettled) keeps the mapping mapSDKError gives it.
func mapWriteError(err error, entityType, op, object string) error {
	mapped := mapSDKError(err, entityType)
	var pe *PlatformError
	if mapped == nil || !errors.As(mapped, &pe) || writeSettled(err, pe) {
		return mapped
	}
	return withCause(NewPlatformError(ErrZeropsWriteUncertain,
		fmt.Sprintf("Zerops did not answer %q (%s): it may or may not have been done", op, pe.Message),
		fmt.Sprintf("Do not send it again yet. Read the current state of %s first (zerops_discover, and zerops_events for a process it started), then act on what it shows", object)), err)
}

// ServerAnswer is what Zerops said where it answered a write with an error of
// its own (a 5xx), whose outcome mapWriteError leaves open. It is "" for any
// other error: a refusal, or no answer at all.
func ServerAnswer(err error) string {
	var pe *PlatformError
	if !errors.As(err, &pe) || pe.Code != ErrZeropsWriteUncertain || pe.Cause == nil {
		return ""
	}
	var apiErr apiError.Error
	if errors.As(pe.Cause, &apiErr) {
		if status := apiErr.GetHttpStatusCode(); status >= http.StatusInternalServerError {
			return fmt.Sprintf("%s (%d)", apiErr.GetMessage(), status)
		}
		return ""
	}
	if leadingStatus(pe.Cause.Error()) >= http.StatusInternalServerError {
		return pe.Cause.Error()
	}
	return ""
}

// writeSettled reports a write's failure that settles whether it was done:
// Zerops refused it (a 4xx, 429 among them, JSON or not, but no unnamed 404),
// or the request never left (no connection, no address).
func writeSettled(err error, pe *PlatformError) bool {
	if pe.APICode != "" && !pe.serverSide {
		return true
	}
	if code := leadingStatus(err.Error()); code >= http.StatusBadRequest && code != http.StatusNotFound && code < http.StatusInternalServerError {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var op *net.OpError
	if errors.As(err, &op) {
		return op.Op == "dial"
	}
	return false
}

// unnamedAnswer reports a status that, without the platform's JSON error,
// says nothing of what was asked: a 5xx, or the 404 of a gateway.
func unnamedAnswer(status int) bool {
	return status >= http.StatusInternalServerError || status == http.StatusNotFound
}

// leadingStatus reads the HTTP status the SDK's non-JSON error starts with
// ("502 Bad Gateway: …"); 0 when it starts with none.
func leadingStatus(s string) int {
	if len(s) < 4 || s[3] != ' ' {
		return 0
	}
	code := 0
	for _, c := range s[:3] {
		if c < '0' || c > '9' {
			return 0
		}
		code = code*10 + int(c-'0')
	}
	return code
}

// withCause attaches the underlying error so errors.Is/As keep working
// through the PlatformError wrap (e.g. a user-initiated context.Canceled
// stays distinguishable from a real platform failure by code consumers).
// Set only at the non-API mapping seam — API errors carry their own code.
func withCause(pe *PlatformError, cause error) *PlatformError {
	pe.Cause = cause
	return pe
}

// withAPICode attaches APICode + APIMeta on every apiError-derived branch.
// Centralizing the attachment keeps APIMeta from being silently dropped when
// a new HTTP-status branch is added without copying the meta assignment.
func withAPICode(pe *PlatformError, apiCode string, meta []APIMetaItem) *PlatformError {
	pe.APICode = apiCode
	pe.APIMeta = meta
	return pe
}

// unnamed404Suggestion goes with a 404 whose code names nothing missing: a
// wrong address or a gateway answers one too, so it proves nothing gone.
const unnamed404Suggestion = "Zerops answered 404 without naming what is missing, so whether it exists could not be checked. Try again in a moment"

func mapAPIError(apiErr apiError.Error, entityType string) error {
	code := apiErr.GetHttpStatusCode()
	errCode := apiErr.GetErrorCode()
	msg := apiErr.GetMessage()
	meta := decodeAPIMeta(apiErr.GetMeta())

	switch code {
	case http.StatusUnauthorized:
		return withAPICode(NewPlatformError(ErrAuthTokenExpired, msg, "Check token validity"), errCode, meta)
	case http.StatusForbidden:
		suggestion := "Check token permissions"
		if advice, ok := apiCodeAdvice[errCode]; ok {
			suggestion = advice
		}
		return withAPICode(NewPlatformError(ErrPermissionDenied, msg, suggestion), errCode, meta)
	case http.StatusNotFound:
		if len(meta) == 0 && !strings.HasSuffix(errCode, "NotFound") {
			pe := withAPICode(withSubcode(NewPlatformError(ErrAPIError, msg, unnamed404Suggestion), errCode), errCode, meta)
			pe.serverSide = true
			return pe
		}
		if entityType == "process" {
			return withAPICode(NewPlatformError(ErrProcessNotFound, msg, "Check process ID"), errCode, meta)
		}
		// A 404 that names fields is a refused input, not a missing service:
		// an import of type nodejs@99 answers serviceStackTypeNotFound with
		// the field serviceStackTypeVersion, which the 4xx path below spells out.
		if len(meta) == 0 {
			return withAPICode(NewPlatformError(ErrServiceNotFound, msg, "Check service hostname"), errCode, meta)
		}
	case http.StatusTooManyRequests:
		if msg == "" {
			msg = "the Zerops API refused the call as too many requests (429)"
		}
		return withAPICode(NewPlatformError(ErrAPIRateLimited, msg,
			"Wait a few seconds before one more call; calls sent at once are refused the same way"), errCode, meta)
	}

	if code >= 500 {
		pe := withAPICode(withSubcode(NewPlatformError(ErrAPIError, msg, "Zerops API server error — retry later"), errCode), errCode, meta)
		pe.serverSide = true
		return pe
	}

	// Client error (4xx) — tell LLM to fix input. When the server sent
	// field-level detail in meta, expand it into an actionable suggestion
	// so the agent reads "Field X rejected with reason Y" instead of a
	// pointer at the structured block. apiMeta stays in the response for
	// programmatic consumers; suggestion becomes the human/LLM summary.
	// Pre-2026-05-06 the suggestion was a pointer ("see apiMeta...") and
	// agents needed an out-of-band atom (`develop-api-error-meta`) to
	// learn how to read the structured block. Expanding inline made the
	// atom redundant; the response is now self-evident at the moment of
	// failure.
	suggestion := "Check the request parameters"
	advice, advised := apiCodeAdvice[errCode]
	switch {
	case advised && len(meta) > 0:
		suggestion = advice + ". " + formatAPIMetaActionable(meta)
	case advised:
		suggestion = advice
	case len(meta) > 0:
		suggestion = formatAPIMetaActionable(meta)
	case errCode != "":
		suggestion = fmt.Sprintf("API rejected the request (code: %s) — check the input parameters", errCode)
	}
	return withAPICode(withSubcode(NewPlatformError(ErrAPIError, msg, suggestion), errCode), errCode, meta)
}

// withSubcode carries the platform's own error-code class into
// PlatformError.Subcode for the ErrAPIError branches specifically (spec-telemetry.md
// §4.2 "API_ERROR → carry platform error-code class", telemetry-production-readiness
// plan S4) — errCode is ALREADY the single source of truth for "what kind of
// API error this is" (it also becomes APICode via withAPICode), so this is a
// verbatim carry, never a re-authored classification. A blank errCode (the
// API sent no error code) leaves Subcode empty — optional field, no
// sentinel needed. Deliberately NOT folded into withAPICode: the 401/403/404/429
// branches above already get their own distinct top-level Code and don't need
// a redundant subcode.
func withSubcode(pe *PlatformError, errCode string) *PlatformError {
	if errCode != "" {
		pe.Subcode = errCode
	}
	return pe
}

// formatAPIMetaActionable flattens APIMeta field-level detail into a
// one-line actionable summary. The output names the rejected fields
// and their reasons so the agent has the actionable answer in
// `suggestion` without parsing the apiMeta tree separately.
//
// Falls back to the generic "see apiMeta" pointer in two edge cases:
//   - meta items carry no metadata map (only code+error): no field
//     paths to report, nothing to expand.
//   - more than maxAPIMetaInlineFields rejected fields: summary would
//     be too long to be useful; agent reads apiMeta directly.
//
// Special-case: the `parameter` metadata key (used by
// projectImportMissingParameter) carries the missing field name as
// its value — output flips so the value becomes the field path with
// reason "missing".
//
// Determinism: metadata-key iteration is sorted so identical input
// produces identical output (used in error wire goldens, MCP response
// canonicalization).
func formatAPIMetaActionable(meta []APIMetaItem) string {
	pairs := flattenAPIMetaPairs(meta)
	if len(pairs) == 0 {
		return "The platform flagged specific fields — see apiMeta for each field's failure reason."
	}
	if len(pairs) > maxAPIMetaInlineFields {
		return fmt.Sprintf("The platform flagged %d fields — see apiMeta for each field's failure reason.", len(pairs))
	}
	parts := make([]string, 0, len(pairs))
	for _, p := range pairs {
		reason := strings.Join(p.reasons, "; ")
		if reason == "" {
			parts = append(parts, fmt.Sprintf("'%s'", p.field))
		} else {
			parts = append(parts, fmt.Sprintf("'%s' (%s)", p.field, reason))
		}
	}
	if len(parts) == 1 {
		return fmt.Sprintf("Field %s rejected. Fix in YAML and retry.", parts[0])
	}
	return fmt.Sprintf("Rejected fields: %s. Fix in YAML and retry.", strings.Join(parts, ", "))
}

// maxAPIMetaInlineFields caps how many rejected fields land inline in
// the suggestion text. Above this, the suggestion summarizes the count
// and points at apiMeta — keeps the suggestion readable while preserving
// the full structured detail in the apiMeta field.
const maxAPIMetaInlineFields = 5

// apiMetaPair is one (field-path, reasons) tuple extracted from the
// apiMeta tree. Internal to formatAPIMetaActionable.
type apiMetaPair struct {
	field   string
	reasons []string
}

// flattenAPIMetaPairs walks apiMeta items and emits one pair per
// metadata key with its reasons. Sorted iteration order for
// deterministic output.
func flattenAPIMetaPairs(meta []APIMetaItem) []apiMetaPair {
	var out []apiMetaPair
	for _, item := range meta {
		keys := make([]string, 0, len(item.Metadata))
		for k := range item.Metadata {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			values := item.Metadata[k]
			if k == "parameter" {
				// projectImportMissingParameter shape: the metadata
				// value IS the missing field name, key "parameter" is
				// the meta-property descriptor. Flip so the field path
				// is reported with reason "missing".
				for _, v := range values {
					if v == "" {
						continue
					}
					out = append(out, apiMetaPair{field: v, reasons: []string{"missing"}})
				}
				continue
			}
			out = append(out, apiMetaPair{field: k, reasons: values})
		}
	}
	return out
}

// APIMetaWords renders the platform's field-level reasons in their stable order.
func APIMetaWords(meta []APIMetaItem) string {
	pairs := flattenAPIMetaPairs(meta)
	if len(pairs) > maxAPIMetaInlineFields {
		return fmt.Sprintf("%d fields", len(pairs))
	}
	parts := make([]string, 0, len(pairs))
	for _, pair := range pairs {
		word := pair.field
		if reason := strings.Join(pair.reasons, "; "); reason != "" {
			word += ": " + reason
		}
		parts = append(parts, word)
	}
	return strings.Join(parts, "; ")
}

// WordsOf preserves a wrapped error's words and any fields the platform named.
func WordsOf(err error) string {
	var pe *PlatformError
	if errors.As(err, &pe) {
		if words := APIMetaWords(pe.APIMeta); words != "" {
			return err.Error() + " (" + words + ")"
		}
	}
	return err.Error()
}

// decodeAPIMeta converts the SDK's untyped meta (`any`) into typed
// APIMetaItem slices. The server sends `meta: [{code, error, metadata}, ...]`
// where metadata is `map<string, []string>`. Unexpected shapes return nil —
// never panics, never drops a recognized item because a sibling is malformed.
func decodeAPIMeta(raw any) []APIMetaItem {
	arr, ok := raw.([]any)
	if !ok || len(arr) == 0 {
		return nil
	}
	out := make([]APIMetaItem, 0, len(arr))
	for _, rawItem := range arr {
		m, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
		item := APIMetaItem{
			Code:  asString(m["code"]),
			Error: asString(m["error"]),
		}
		if mdRaw, hasMD := m["metadata"]; hasMD {
			item.Metadata = asStringSliceMap(mdRaw)
		}
		out = append(out, item)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

// asStringSliceMap converts `map<string, []any>` (JSON decode of
// `map<string, []string>`) into its typed form. Keys with non-slice values
// are skipped; an empty map returns nil to keep "no detail" consistent.
func asStringSliceMap(raw any) map[string][]string {
	m, ok := raw.(map[string]any)
	if !ok || len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string][]string, len(m))
	for _, k := range keys {
		v := m[k]
		arr, ok := v.([]any)
		if !ok {
			continue
		}
		strs := make([]string, 0, len(arr))
		for _, a := range arr {
			strs = append(strs, asString(a))
		}
		out[k] = strs
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
