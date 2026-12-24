// Tests for: ops/lease_warm_go.go (docs/spec-workflows.md §8 DP-48), which
// container gets the compile and which release is named.
package ops

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// LP-WARM-GO: the compile goes to a free container, and a checkout takes the
// core back before it does anything else.
// witness: internal/ops/lease_warm_clone.go | w.compileGo(ctx, d, rp, ids, repo != "") → _ = ids
// witness: internal/ops/lease_checkout.go | leaseWarmGoStop, lockWarm → lockWarm
func TestLeaseWarmGo_LPWarmGo_GoesToTheFreeContainerOnly(t *testing.T) {
	t.Parallel()
	orch := newWarmOrch(4)
	orch.add(3, "", true, false, 1)
	wf, ssh := newWarmCloneFixture(t, orch)

	wf.acquire(t, "feat-a")

	ssh.mu.Lock()
	defer ssh.mu.Unlock()
	var compiled, stopped []string
	for _, c := range ssh.calls {
		if strings.Contains(c.command, "go.log") {
			compiled = append(compiled, c.hostname)
		}
		if strings.Contains(c.command, leaseWarmGoStop) {
			stopped = append(stopped, c.hostname)
		}
	}
	if !slices.Equal(compiled, []string{nodeHostname(4)}) {
		t.Errorf("compiled in %v, want the created free container only", compiled)
	}
	if len(stopped) == 0 || slices.Contains(stopped, nodeHostname(4)) {
		t.Errorf("stopped in %v, want the taken container only", stopped)
	}
}

type goReleaseServer struct{ *httptest.Server }

func (s goReleaseServer) Do(req *http.Request) (*http.Response, error) {
	to, err := http.NewRequestWithContext(req.Context(), req.Method, s.URL, nil)
	if err != nil {
		return nil, err
	}
	return s.Client().Do(to)
}

// LP-WARM-GORELEASE: a release is named only when go.dev names one.
// witness: internal/ops/lease_warm_go.go | goReleaseLine.MatchString(first) { → first != "" {
func TestLeaseWarmGo_LPWarmGoRelease_ReadsOnlyARelease(t *testing.T) {
	t.Parallel()
	for body, tc := range map[string]struct {
		status int
		want   string
	}{
		"go1.27.5\ntime 2026-12-02T00:00:00Z\n": {http.StatusOK, "go1.27.5"},
		"go1.28rc1\n":                           {http.StatusOK, ""},
		"<html>\n":                              {http.StatusOK, ""},
		"go1.27.5":                              {http.StatusBadGateway, ""},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, body)
		}))
		if got := readGoRelease(context.Background(), goReleaseServer{srv}); got != tc.want {
			t.Errorf("%q with status %d read %q, want %q", body, tc.status, got, tc.want)
		}
		srv.Close()
		if got := readGoRelease(context.Background(), goReleaseServer{srv}); got != "" {
			t.Errorf("an address that does not answer read %q", got)
		}
	}
	for typ, want := range map[string]bool{"ubuntu/go@1.22": true, "golang@latest": true, "go@1": true, "nodejs@22": false, "mongo@7": false} {
		if IsGoType(typ) != want {
			t.Errorf("IsGoType(%q) = %t", typ, !want)
		}
	}
}
