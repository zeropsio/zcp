package tools

import (
	"fmt"
	"net/http"
	"syscall"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
)

func TestHQNotReached(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name               string
		err                error
		want, notConnected bool
	}{
		{"connection refused", &hq.UnavailableError{Err: fmt.Errorf("hq /x: %w", syscall.ECONNREFUSED)}, true, true},
		{"no connection within the bound", &hq.UnavailableError{Err: &hq.NoAnswerError{Path: "/x", Within: time.Second}}, true, true},
		{"HQ's own 503", &hq.UnavailableError{Code: "unavailable"}, true, false},
		{"a 503 that names nothing", &hq.UnavailableError{}, false, false},
		{"connection reset", &hq.UnavailableError{Err: fmt.Errorf("hq /x: %w", syscall.ECONNRESET)}, false, false},
		{"502", &hq.RefusedError{Status: http.StatusBadGateway}, false, false},
		{"504", &hq.RefusedError{Status: http.StatusGatewayTimeout}, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := hqNotReached(tt.err); got != tt.want {
				t.Errorf("hqNotReached(%v) = %v, want %v", tt.err, got, tt.want)
			}
			if got := hqNotConnected(tt.err); got != tt.notConnected {
				t.Errorf("hqNotConnected(%v) = %v, want %v", tt.err, got, tt.notConnected)
			}
		})
	}
}
