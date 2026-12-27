package tools

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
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
