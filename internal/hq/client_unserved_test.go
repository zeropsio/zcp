package hq

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/hq/client.go | errors.As(err, &refused) && refused.unserved() → errors.As(err, &refused) && false
// witness: internal/hq/client.go | r.Status >= http.StatusInternalServerError && r.Reason != ReasonNoCredential → r.Status >= http.StatusBadRequest && r.Reason != ReasonNoCredential
func TestHQAnswer_E19_AServerFailureIsNoRefusal(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		unserved   bool
		line, says string
	}{
		{"HQ's own failure", http.StatusInternalServerError, "", true, "hq unavailable: 500", "HQ could not answer this (500)."},
		{"a gateway's page", http.StatusBadGateway, "<html>", true, "hq unavailable: 502", "HQ could not answer this (502)."},
		{"Zerops answered HQ oddly", http.StatusBadGateway, `{"code":"zerops_unexpected_answer"}`, true, "hq unavailable: 502 zerops_unexpected_answer", "HQ could not answer this (502 zerops unexpected answer)."},
		{"a named no", http.StatusForbidden, `{"code":"forbidden","reason":"not_in_app"}`, false, "hq refused: 403 forbidden (not_in_app)", "HQ refused this: not in app."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			asked := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				asked++
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			err := hqClient{http: server.Client(), address: server.URL}.json(t.Context(), http.MethodPost, "/x", "", nil, nil)
			refused, ok := err.(*RefusedError)
			if !ok {
				t.Fatalf("err = %T %v, want HQ's status kept", err, err)
			}
			if IsUnavailable(err) != tc.unserved || (platform.ClassOf(err) == platform.ClassUnreachable) != tc.unserved {
				t.Errorf("IsUnavailable = %v, class %q, want unserved %v", IsUnavailable(err), platform.ClassOf(err), tc.unserved)
			}
			if strings.TrimSpace(err.Error()) != tc.line || refused.Words() != tc.says {
				t.Errorf("line %q, words %q, want %q, %q", err.Error(), refused.Words(), tc.line, tc.says)
			}
			if asked != 1 {
				t.Errorf("a write HQ may have done was sent %d times", asked)
			}
		})
	}
}
