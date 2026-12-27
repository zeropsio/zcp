package tools

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"syscall"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

// witness: internal/tools/pooled_part.go | if errors.As(err, &refused) && !hq.IsUnavailable(err) { → if errors.As(err, &refused) {
// witness: internal/tools/hq_wiring.go | case errors.As(err, &refused) && !hq.IsUnavailable(err): → case errors.As(err, &refused):
func TestHQAnswer_E21_NoRefusalToMendIsNamedWhenHQFails(t *testing.T) {
	t.Parallel()
	hqc := previewTestHQ(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusBadGateway, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	wired := wireHQPair(t.Context(), nil, nil, runtime.Info{}, t.TempDir(), hqc, nil, &workflow.ServiceMeta{Hostname: "web"}, "web")
	if !strings.HasPrefix(wired.line, "could not reach HQ for a repository") {
		t.Errorf("wiring says %q", wired.line)
	}
	birth := convertError(pooledHQError("Could not ensure the repository", &hq.RefusedError{Status: http.StatusBadGateway}))
	if said := getResultText(t, birth); strings.Contains(said, "refus") || !strings.Contains(said, "again once it answers") {
		t.Errorf("birth says %s", said)
	}
}

// witness: internal/tools/mate_messages.go | if hqNotReached(err) { → if true {
func TestSendRefusal_MMUnsure_OnlyAnUnsentMessageIsSentAgain(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		err   error
		again bool
	}{
		{"HQ never reached", &hq.UnavailableError{Err: syscall.ECONNREFUSED}, true},
		{"HQ on standby", &hq.UnavailableError{Code: "not_active"}, true},
		{"a gateway's 502", &hq.RefusedError{Status: http.StatusBadGateway}, false},
		{"the connection lost", &hq.UnavailableError{Err: syscall.ECONNRESET}, false},
	} {
		said := sendRefusal(tc.err)
		if strings.Contains(said, "Try once more") != tc.again || strings.Contains(said, "Do not send it again") == tc.again {
			t.Errorf("%s: %q, want sent again %v", tc.name, said, tc.again)
		}
	}
}

// witness: internal/tools/launch_prod_ops.go | if platform.IsTransient(err) || platform.IsUncertain(err) { → if false {
func TestProdOps_E22_AnUnreadProjectIsNoMissingRole(t *testing.T) {
	t.Parallel()
	state := &launchState{TargetProjectID: "prod-1"}
	unread := &platform.PlatformError{Code: platform.ErrAPITimeout, Message: "not found"}
	uncertain := &platform.PlatformError{Code: platform.ErrZeropsWriteUncertain, Message: "Zerops did not answer (not found)"}
	for _, err := range []error{unread, uncertain} {
		if got := prodOpsTranslateErr(err, state); !errors.Is(got, err) {
			t.Errorf("%v became %v", err, got)
		}
	}
	named := platform.NewPlatformError(platform.ErrServiceNotFound, "project not found", "")
	if got := prodOpsTranslateErr(named, state); !strings.Contains(got.Error(), "ADMIN role") {
		t.Errorf("a named not-found = %v, want the missing role named", got)
	}
}
