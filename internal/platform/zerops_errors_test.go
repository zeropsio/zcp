// Tests for: plans/audit/04-error-translation-lossy.md § Fix 1
package platform

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/testhttp"

	"github.com/zeropsio/zerops-go/apiError"
)

// TestMapAPIError is intentionally large — it pins the full
// HTTP-status × meta-shape truth table. Splitting it into per-branch
// functions loses the "one fixture set, one decoder" invariant the
// test enforces. Lint exception for maintainability index is
// warranted.
//
// witness: internal/platform/zerops_errors.go | if len(meta) == 0 { → if true {
//
//nolint:maintidx // broad-coverage table is the point
func TestMapAPIError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		apiErr           apiError.Error
		entityType       string
		wantCode         string
		wantAPICode      string
		wantSuggContains string
		wantAPIMeta      []APIMetaItem
	}{
		{
			name:        "401_Unauthorized",
			apiErr:      apiError.Error{HttpStatusCode: http.StatusUnauthorized, ErrorCode: "tokenExpired", Message: "token expired"},
			entityType:  "",
			wantCode:    ErrAuthTokenExpired,
			wantAPICode: "tokenExpired",
		},
		{
			name:        "403_Forbidden",
			apiErr:      apiError.Error{HttpStatusCode: http.StatusForbidden, ErrorCode: "noAccess", Message: "no access"},
			entityType:  "",
			wantCode:    ErrPermissionDenied,
			wantAPICode: "noAccess",
		},
		{
			name:        "404_Process",
			apiErr:      apiError.Error{HttpStatusCode: http.StatusNotFound, ErrorCode: "processNotFound", Message: "process not found"},
			entityType:  "process",
			wantCode:    ErrProcessNotFound,
			wantAPICode: "processNotFound",
		},
		{
			name:        "404_Service",
			apiErr:      apiError.Error{HttpStatusCode: http.StatusNotFound, ErrorCode: "serviceNotFound", Message: "not found"},
			entityType:  "service",
			wantCode:    ErrServiceNotFound,
			wantAPICode: "serviceNotFound",
		},
		{
			// Live on env-4: an import of type nodejs@99 answers 404
			// serviceStackTypeNotFound naming the field (E13).
			name: "404_NamesFields_IsARefusedInput",
			apiErr: apiError.Error{HttpStatusCode: http.StatusNotFound, ErrorCode: "serviceStackTypeNotFound", Message: "Service stack type not found.",
				Meta: []any{map[string]any{"code": "serviceStackTypeNotFound", "error": "Service stack type not found.", "metadata": map[string]any{"serviceStackTypeVersion": []any{"nodejs@99"}}}}},
			entityType:       "service",
			wantCode:         ErrAPIError,
			wantAPICode:      "serviceStackTypeNotFound",
			wantSuggContains: "serviceStackTypeVersion",
			wantAPIMeta:      []APIMetaItem{{Code: "serviceStackTypeNotFound", Error: "Service stack type not found.", Metadata: map[string][]string{"serviceStackTypeVersion": {"nodejs@99"}}}},
		},
		{
			name:        "429_RateLimited",
			apiErr:      apiError.Error{HttpStatusCode: http.StatusTooManyRequests, ErrorCode: "rateLimited", Message: "too many requests"},
			entityType:  "",
			wantCode:    ErrAPIRateLimited,
			wantAPICode: "rateLimited",
		},
		{
			name:             "5xx_ServerError",
			apiErr:           apiError.Error{HttpStatusCode: 502, ErrorCode: "badGateway", Message: "bad gateway"},
			entityType:       "",
			wantCode:         ErrAPIError,
			wantAPICode:      "badGateway",
			wantSuggContains: "retry later",
		},
		{
			name:             "4xx_WithErrCode",
			apiErr:           apiError.Error{HttpStatusCode: 422, ErrorCode: "projectImportInvalidYaml", Message: "invalid yaml"},
			entityType:       "",
			wantCode:         ErrAPIError,
			wantAPICode:      "projectImportInvalidYaml",
			wantSuggContains: "projectImportInvalidYaml",
		},
		{
			name:             "4xx_WithoutErrCode",
			apiErr:           apiError.Error{HttpStatusCode: 400, ErrorCode: "", Message: "bad request"},
			entityType:       "",
			wantCode:         ErrAPIError,
			wantAPICode:      "",
			wantSuggContains: "Check the request parameters",
		},
		// --- APIMeta plumbing: field-level detail from API reaches PlatformError ---
		// Live API shape captured in plans/api-validation-plumbing.md §1.2/§1.3.
		{
			name: "APIMeta_projectImportInvalidParameter_single_field",
			apiErr: apiError.Error{
				HttpStatusCode: 400,
				ErrorCode:      "projectImportInvalidParameter",
				Message:        "Invalid parameter provided.",
				Meta: []any{
					map[string]any{
						"code":  "projectImportInvalidParameter",
						"error": "Invalid parameter provided.",
						"metadata": map[string]any{
							"storage.mode": []any{"mode not supported"},
						},
					},
				},
			},
			wantCode:         ErrAPIError,
			wantAPICode:      "projectImportInvalidParameter",
			wantSuggContains: "'storage.mode' (mode not supported)",
			wantAPIMeta: []APIMetaItem{
				{
					Code:  "projectImportInvalidParameter",
					Error: "Invalid parameter provided.",
					Metadata: map[string][]string{
						"storage.mode": {"mode not supported"},
					},
				},
			},
		},
		{
			name: "APIMeta_projectImportMissingParameter",
			apiErr: apiError.Error{
				HttpStatusCode: 400,
				ErrorCode:      "projectImportMissingParameter",
				Message:        "Mandatory parameter is missing.",
				Meta: []any{
					map[string]any{
						"code":  "projectImportMissingParameter",
						"error": "Mandatory parameter is missing.",
						"metadata": map[string]any{
							"parameter": []any{"db.mode"},
						},
					},
				},
			},
			wantCode:         ErrAPIError,
			wantAPICode:      "projectImportMissingParameter",
			wantSuggContains: "'db.mode' (missing)",
			wantAPIMeta: []APIMetaItem{
				{
					Code:  "projectImportMissingParameter",
					Error: "Mandatory parameter is missing.",
					Metadata: map[string][]string{
						"parameter": {"db.mode"},
					},
				},
			},
		},
		{
			name: "APIMeta_errorList_multi_item",
			apiErr: apiError.Error{
				HttpStatusCode: 400,
				ErrorCode:      "errorList",
				Message:        "See metadata",
				Meta: []any{
					map[string]any{
						"code":  "zeropsYamlInvalidParameter",
						"error": "Invalid parameter provided.",
						"metadata": map[string]any{
							"build.base": []any{"unknown base nodejs@99"},
							"build.os":   []any{"unknown os "},
						},
					},
					map[string]any{
						"code":  "zeropsYamlInvalidParameter",
						"error": "Invalid parameter provided.",
						"metadata": map[string]any{
							"run.base": []any{"nodejs@99"},
							"run.os":   []any{""},
						},
					},
				},
			},
			wantCode:         ErrAPIError,
			wantAPICode:      "errorList",
			wantSuggContains: "'build.base' (unknown base nodejs@99)",
			wantAPIMeta: []APIMetaItem{
				{
					Code:  "zeropsYamlInvalidParameter",
					Error: "Invalid parameter provided.",
					Metadata: map[string][]string{
						"build.base": {"unknown base nodejs@99"},
						"build.os":   {"unknown os "},
					},
				},
				{
					Code:  "zeropsYamlInvalidParameter",
					Error: "Invalid parameter provided.",
					Metadata: map[string][]string{
						"run.base": {"nodejs@99"},
						"run.os":   {""},
					},
				},
			},
		},
		{
			name: "APIMeta_serviceStackTypeNotFound",
			apiErr: apiError.Error{
				HttpStatusCode: 400,
				ErrorCode:      "serviceStackTypeNotFound",
				Message:        "Service stack Type not found.",
				Meta: []any{
					map[string]any{
						"code":  "serviceStackTypeNotFound",
						"error": "Service stack Type not found.",
						"metadata": map[string]any{
							"serviceStackTypeVersion": []any{"nodejs@99"},
						},
					},
				},
			},
			wantCode:    ErrAPIError,
			wantAPICode: "serviceStackTypeNotFound",
			wantAPIMeta: []APIMetaItem{
				{
					Code:  "serviceStackTypeNotFound",
					Error: "Service stack Type not found.",
					Metadata: map[string][]string{
						"serviceStackTypeVersion": {"nodejs@99"},
					},
				},
			},
		},
		{
			name: "APIMeta_nil_meta_preserved_as_nil",
			apiErr: apiError.Error{
				HttpStatusCode: 400,
				ErrorCode:      "projectImportInvalidParameter",
				Message:        "Invalid parameter provided.",
				Meta:           nil,
			},
			wantCode:    ErrAPIError,
			wantAPICode: "projectImportInvalidParameter",
			wantAPIMeta: nil,
		},
		{
			name: "APIMeta_item_without_metadata_map",
			apiErr: apiError.Error{
				HttpStatusCode: 400,
				ErrorCode:      "serviceStackNameInvalid",
				Message:        "Service stack name is invalid.",
				Meta: []any{
					map[string]any{
						"code":     "serviceStackNameInvalid",
						"error":    "Service stack name is invalid.",
						"metadata": nil,
					},
				},
			},
			wantCode:    ErrAPIError,
			wantAPICode: "serviceStackNameInvalid",
			wantAPIMeta: []APIMetaItem{
				{
					Code:  "serviceStackNameInvalid",
					Error: "Service stack name is invalid.",
				},
			},
		},
		{
			name: "APIMeta_malformed_shape_returns_nil_not_panic",
			apiErr: apiError.Error{
				HttpStatusCode: 400,
				ErrorCode:      "projectImportInvalidParameter",
				Message:        "Invalid parameter provided.",
				Meta:           "unexpected string instead of array", // garbage
			},
			wantCode:    ErrAPIError,
			wantAPICode: "projectImportInvalidParameter",
			wantAPIMeta: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := mapAPIError(tt.apiErr, tt.entityType)
			pe, ok := err.(*PlatformError)
			if !ok {
				t.Fatalf("expected *PlatformError, got %T: %v", err, err)
			}
			if pe.Code != tt.wantCode {
				t.Errorf("Code = %q, want %q", pe.Code, tt.wantCode)
			}
			if pe.APICode != tt.wantAPICode {
				t.Errorf("APICode = %q, want %q", pe.APICode, tt.wantAPICode)
			}
			if tt.wantSuggContains != "" && !strings.Contains(pe.Suggestion, tt.wantSuggContains) {
				t.Errorf("Suggestion = %q, want it to contain %q", pe.Suggestion, tt.wantSuggContains)
			}
			if !reflect.DeepEqual(pe.APIMeta, tt.wantAPIMeta) {
				t.Errorf("APIMeta = %+v, want %+v", pe.APIMeta, tt.wantAPIMeta)
			}
		})
	}
}

// TestMapAPIError_ErrAPIError_CarriesSubcode pins spec-telemetry.md §4.2
// "API_ERROR → carry platform error-code class" (telemetry-production-readiness
// plan S4): every ErrAPIError-coded PlatformError (both the 5xx branch and the
// generic 4xx fallback) carries the platform's own errCode verbatim into
// Subcode — a literal carry of already-known data, never a re-authored
// classification. The 401/403/404/429 branches get their own distinct
// top-level Code and must NOT also get a subcode (would be redundant).
func TestMapAPIError_ErrAPIError_CarriesSubcode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		apiErr      apiError.Error
		wantSubcode string
	}{
		{
			name:        "5xx_carries_errCode_as_subcode",
			apiErr:      apiError.Error{HttpStatusCode: 502, ErrorCode: "badGateway", Message: "bad gateway"},
			wantSubcode: "badGateway",
		},
		{
			name:        "4xx_generic_carries_errCode_as_subcode",
			apiErr:      apiError.Error{HttpStatusCode: 422, ErrorCode: "projectImportInvalidYaml", Message: "invalid yaml"},
			wantSubcode: "projectImportInvalidYaml",
		},
		{
			name:        "4xx_without_errCode_leaves_subcode_empty",
			apiErr:      apiError.Error{HttpStatusCode: 400, ErrorCode: "", Message: "bad request"},
			wantSubcode: "",
		},
		{
			name:        "401_does_not_carry_subcode",
			apiErr:      apiError.Error{HttpStatusCode: http.StatusUnauthorized, ErrorCode: "tokenExpired", Message: "token expired"},
			wantSubcode: "",
		},
		{
			name:        "404_does_not_carry_subcode",
			apiErr:      apiError.Error{HttpStatusCode: http.StatusNotFound, ErrorCode: "serviceNotFound", Message: "not found"},
			wantSubcode: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := mapAPIError(tt.apiErr, "")
			pe, ok := err.(*PlatformError)
			if !ok {
				t.Fatalf("expected *PlatformError, got %T: %v", err, err)
			}
			if pe.Subcode != tt.wantSubcode {
				t.Errorf("Subcode = %q, want %q", pe.Subcode, tt.wantSubcode)
			}
		})
	}
}

// TestFormatAPIMetaActionable pins the contract that 4xx suggestion
// text expands apiMeta inline rather than pointing at the structured
// block. Pre-2026-05-06 the suggestion was "see apiMeta..." and an
// out-of-band atom (`develop-api-error-meta`) taught the apiMeta
// shape; the atom was deleted in the same change that introduced
// this expansion. Wire shape (apiMeta JSON array) is preserved for
// programmatic consumers; suggestion is now the actionable summary.
func TestFormatAPIMetaActionable(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		meta []APIMetaItem
		want string
	}{
		{
			name: "single_field_single_reason",
			meta: []APIMetaItem{
				{Code: "x", Metadata: map[string][]string{"storage.mode": {"mode not supported"}}},
			},
			want: "Field 'storage.mode' (mode not supported) rejected. Fix in YAML and retry.",
		},
		{
			name: "parameter_special_case_flips_to_field_with_missing_reason",
			meta: []APIMetaItem{
				{Code: "x", Metadata: map[string][]string{"parameter": {"db.mode"}}},
			},
			want: "Field 'db.mode' (missing) rejected. Fix in YAML and retry.",
		},
		{
			name: "multi_field_sorted_deterministic",
			meta: []APIMetaItem{
				{Code: "x", Metadata: map[string][]string{
					"build.base": {"unknown base nodejs@99"},
					"build.os":   {"unknown os "},
				}},
			},
			want: "Rejected fields: 'build.base' (unknown base nodejs@99), 'build.os' (unknown os ). Fix in YAML and retry.",
		},
		{
			name: "empty_reason_omits_parens",
			meta: []APIMetaItem{
				{Code: "x", Metadata: map[string][]string{"run.os": {""}}},
			},
			want: "Field 'run.os' rejected. Fix in YAML and retry.",
		},
		{
			name: "multi_reason_joined_semicolon",
			meta: []APIMetaItem{
				{Code: "x", Metadata: map[string][]string{"port": {"required", "must be > 0"}}},
			},
			want: "Field 'port' (required; must be > 0) rejected. Fix in YAML and retry.",
		},
		{
			name: "no_metadata_falls_back_to_pointer",
			meta: []APIMetaItem{{Code: "x", Error: "y"}},
			want: "The platform flagged specific fields — see apiMeta for each field's failure reason.",
		},
		{
			name: "over_cap_falls_back_with_count",
			meta: []APIMetaItem{
				{Metadata: map[string][]string{
					"a": {"r"}, "b": {"r"}, "c": {"r"},
					"d": {"r"}, "e": {"r"}, "f": {"r"},
				}},
			},
			want: "The platform flagged 6 fields — see apiMeta for each field's failure reason.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := formatAPIMetaActionable(tt.meta)
			if got != tt.want {
				t.Errorf("formatAPIMetaActionable\n got:  %q\n want: %q", got, tt.want)
			}
		})
	}
}

func TestMapSDKError_NonAPI(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		err         error
		wantCode    string
		wantAPICode string
	}{
		{
			name:        "ContextCanceled",
			err:         context.Canceled,
			wantCode:    ErrAPIError,
			wantAPICode: "",
		},
		{
			name:        "DeadlineExceeded",
			err:         context.DeadlineExceeded,
			wantCode:    ErrAPITimeout,
			wantAPICode: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := mapSDKError(tt.err, "")
			pe, ok := err.(*PlatformError)
			if !ok {
				t.Fatalf("expected *PlatformError, got %T: %v", err, err)
			}
			if pe.Code != tt.wantCode {
				t.Errorf("Code = %q, want %q", pe.Code, tt.wantCode)
			}
			if pe.APICode != tt.wantAPICode {
				t.Errorf("APICode = %q, want %q (non-API errors should not have APICode)", pe.APICode, tt.wantAPICode)
			}
		})
	}
}

// TestMapSDKError_PreservesCause pins C10: non-API errors must remain
// distinguishable through the PlatformError wrap via errors.Is. Without
// Unwrap()/Cause a user-initiated context.Canceled mid-poll was
// indistinguishable by code from a real platform failure (both ErrAPIError).
func TestMapSDKError_PreservesCause(t *testing.T) {
	t.Parallel()

	if mapped := mapSDKError(context.Canceled, ""); !errors.Is(mapped, context.Canceled) {
		t.Errorf("errors.Is(mapped, context.Canceled) = false; want true (Unwrap/Cause lost)")
	}
	if mapped := mapSDKError(context.DeadlineExceeded, ""); !errors.Is(mapped, context.DeadlineExceeded) {
		t.Errorf("errors.Is(mapped, context.DeadlineExceeded) = false; want true")
	}
}

// TestIsTransient tells a call worth sending again — the network, a timeout,
// the rate limit, the platform's own 5xx — from one the platform refused for
// what it carried, which a retry only repeats.
func TestIsTransient(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"5xx", mapSDKError(apiError.Error{HttpStatusCode: 502, ErrorCode: "badGateway", Message: "bad gateway"}, ""), true},
		{"429", mapSDKError(apiError.Error{HttpStatusCode: http.StatusTooManyRequests, ErrorCode: "rateLimited"}, ""), true},
		{"422", mapSDKError(apiError.Error{HttpStatusCode: 422, ErrorCode: "projectImportInvalidYaml", Message: "invalid yaml"}, ""), false},
		{"403", mapSDKError(apiError.Error{HttpStatusCode: http.StatusForbidden, ErrorCode: "forbidden"}, ""), false},
		{"network", NewPlatformError(ErrNetworkError, "connection reset", ""), true},
		{"timeout", NewPlatformError(ErrAPITimeout, "timed out", ""), true},
		{"wrapped 5xx", fmt.Errorf("import: %w", mapSDKError(apiError.Error{HttpStatusCode: 503, ErrorCode: "unavailable"}, "")), true},
		{"not a platform error", errors.New("boom"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := IsTransient(tt.err); got != tt.want {
				t.Errorf("IsTransient(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// TestIsTransient_GatewayAnswers: a gateway in front of the API answers 5xx or
// 404 with an HTML page, not the platform's JSON error. A read that got one is
// worth sending again; a JSON 4xx that names its reason is not. A write that got a
// 5xx is uncertain, not transient (E16).
func TestIsTransient_GatewayAnswers(t *testing.T) {
	t.Parallel()
	answers := []struct {
		name   string
		status int
		ctype  string
		body   string
		want   bool
	}{
		{"502 HTML", http.StatusBadGateway, "text/html", "<html><body>Bad Gateway</body></html>", true},
		{"503 HTML", http.StatusServiceUnavailable, "text/html", "<html>Service Unavailable</html>", true},
		{"504 empty", http.StatusGatewayTimeout, "text/plain", "", true},
		{"404 HTML", http.StatusNotFound, "text/html", "<html>404</html>", true},
		{"404 empty", http.StatusNotFound, "text/plain", "", true},
		{"404 JSON", http.StatusNotFound, "application/json", `{"error":{"code":"projectNotFound","message":"not found"}}`, false},
		{"500 JSON", http.StatusInternalServerError, "application/json", `{"error":{"code":"internalServerError","message":"boom"}}`, true},
		{"422 JSON", http.StatusUnprocessableEntity, "application/json", `{"error":{"code":"projectImportInvalidYaml","message":"invalid yaml"}}`, false},
	}
	calls := []struct {
		name string
		do   func(*ZeropsClient) error
	}{
		{"GetProcess", func(z *ZeropsClient) error { _, err := z.GetProcess(context.Background(), "proc-1"); return err }},
		{"GetProjectProcessesDirect", func(z *ZeropsClient) error {
			_, err := z.GetProjectProcessesDirect(context.Background(), "proj-1")
			return err
		}},
		{"ListServicesDirect", func(z *ZeropsClient) error {
			_, err := z.ListServicesDirect(context.Background(), "proj-1")
			return err
		}},
	}
	for _, a := range answers {
		for _, c := range calls {
			t.Run(a.name+"/"+c.name, func(t *testing.T) {
				t.Parallel()
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", a.ctype)
					w.WriteHeader(a.status)
					_, _ = w.Write([]byte(a.body))
				}))
				t.Cleanup(srv.Close)
				z := NewZeropsClientOn("fake-token", srv.URL, testhttp.Client(srv))
				err := c.do(z)
				if err == nil {
					t.Fatal("no error")
				}
				if got := IsTransient(err); got != a.want {
					t.Errorf("IsTransient(%v) = %v, want %v", err, got, a.want)
				}
			})
		}
	}
}

// witness: internal/platform/zerops_appversion.go | case "appVersionNotFound": → case "serviceNotFound":
// witness: internal/platform/zerops_appversion.go | case "appVersionIsNotBeingUploaded": → case "appVersionIsBeingUploaded":
func TestAppVersion_AVAsk_OnlyNamedRefusalsSettleTheRequest(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status int
		code   string
		want   AppVersionAnswer
	}{
		{400, "appVersionIsNotBeingUploaded", VersionAlreadyAsked},
		{400, "appVersionIsBeingBuilt", VersionBeingBuilt},
		{404, "appVersionNotFound", VersionMissing},
		{404, "", VersionUnsettled},
		{404, "serviceNotFound", VersionUnsettled},
		{503, "appVersionNotFound", VersionUnsettled},
	} {
		err := mapWriteError(apiError.Error{HttpStatusCode: tc.status, ErrorCode: tc.code}, "appVersion", "build", "version")
		if got := AppVersionRefusal(err); got != tc.want {
			t.Errorf("%d %s gave %v, want %v", tc.status, tc.code, got, tc.want)
		}
	}
}
