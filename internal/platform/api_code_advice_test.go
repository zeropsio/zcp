package platform

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/zeropsio/zerops-go/apiError"
)

// witness: internal/platform/zerops_errors.go | advice, advised := apiCodeAdvice[errCode] → advice, advised := "", false
// witness: internal/platform/zerops_errors.go | if advice, ok := apiCodeAdvice[errCode]; ok { → if advice, ok := "", false; ok {
func TestErrorClass_E18_ACodeThatSaysWhatToDoCarriesTheNextStep(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status int
		code   string
		meta   any
		want   []string
	}{
		{"paused", http.StatusBadRequest, "createProcessPaused", nil, []string{"paused", "a retry is refused the same way", "account owner"}},
		{"not verified", http.StatusForbidden, "createProcessClientNotVerified", nil, []string{"not verified", "a retry is refused the same way"}},
		{"service limit top up", http.StatusBadRequest, "clientServiceStackCountLimitExceededTopUp", nil, []string{"tops up credit"}},
		{"project limit", http.StatusBadRequest, "clientProjectCountLimitExceeded", nil, []string{"limit of projects", "Delete a project"}},
		{"mount", http.StatusBadRequest, "yamlMountDeprecated", nil, []string{"Drop mount:", "run.volume"}},
		{"type version", http.StatusBadRequest, "serviceStackTypeVersionIsNotActive", nil, []string{"no longer supports", "active version"}},
		{"lowercase", http.StatusBadRequest, "publicHttpRoutingDomainNameNotLowercase", nil, []string{"lowercase"}},
		{"reserved port", http.StatusBadRequest, "publicPortRoutingReservedPort", nil, []string{"another public port"}},
		{"cancel", http.StatusBadRequest, "processCannotBeCanceled", nil, []string{"can no longer be canceled", "zerops_events"}},
		{"advice keeps fields", http.StatusBadRequest, "yamlMountDeprecated",
			[]any{map[string]any{"code": "x", "error": "y", "metadata": map[string]any{"services.0.mount": []any{"deprecated"}}}},
			[]string{"Drop mount:", "services.0.mount"}},
		{"unknown code stays generic", http.StatusBadRequest, "somethingElse", nil, []string{"code: somethingElse"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := mapAPIError(apiError.Error{HttpStatusCode: tc.status, ErrorCode: tc.code, Message: "refused", Meta: tc.meta}, "service")
			var pe *PlatformError
			if !errors.As(err, &pe) {
				t.Fatalf("mapAPIError = %T, want *PlatformError", err)
			}
			for _, w := range tc.want {
				if !strings.Contains(pe.Suggestion, w) {
					t.Errorf("suggestion %q lacks %q", pe.Suggestion, w)
				}
			}
			if pe.APICode != tc.code {
				t.Errorf("APICode = %q, want %q", pe.APICode, tc.code)
			}
		})
	}
}
