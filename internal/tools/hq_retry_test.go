package tools

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
)

// TestHQNotServingWords: the last answer of a call HQ could not serve is said
// as HQ not serving — a 5xx as "HQ answered 502 (not serving)" — and never as
// HQ refusing.
func TestHQNotServingWords(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"the balancer's 502", &hq.RefusedError{Status: 502}, "HQ answered 502 (not serving)"},
		{"a 504 wrapped", fmt.Errorf("open: %w", &hq.RefusedError{Status: 504, Code: "timeout"}), "HQ answered 504 (not serving)"},
		{"a standby's 503", &hq.UnavailableError{Code: "not_active"}, "HQ answered 503 (not serving)"},
		{"not reached", &hq.UnavailableError{Err: errors.New("hq /api/mate/changes: dial tcp: connection refused")}, "no answer (hq /api/mate/changes: dial tcp: connection refused)"},
		{"no connection within the bound", &hq.UnavailableError{Err: &hq.NoAnswerError{Path: "/api/mate/changes", Within: 5 * time.Second}}, "no connection within 5s"},
		{"no answer within the bound", &hq.UnavailableError{Err: &hq.NoAnswerError{Path: "/api/mate/changes", Connected: true, Within: 10 * time.Second}}, "no answer within 10s"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := hqNotServingWords(tt.err)
			if got != tt.want {
				t.Errorf("words = %q, want %q", got, tt.want)
			}
			if strings.Contains(got, "hq refused") {
				t.Errorf("an HQ that does not serve never reads as refusing: %q", got)
			}
		})
	}
}
