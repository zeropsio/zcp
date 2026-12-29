package hq

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/hq/client.go | if r.unserved() || r.Status == http.StatusTooManyRequests → if r.Status == http.StatusTooManyRequests
// witness: internal/hq/client.go | r.Status >= http.StatusInternalServerError && r.Reason != ReasonNoCredential → r.Status >= http.StatusInternalServerError
// witness: internal/hq/scratch.go | 	if topology.HQNotNow(e.said) { → 	if false && topology.HQNotNow(e.said) {
// witness: internal/hq/scratch.go | 	if _, stopped := topology.HQPushStopped(e.said); stopped { → 	if _, stopped := topology.HQPushStopped(e.said); stopped && false {
func TestErrorClass_E9_HQNotServingIsUnreachableAndItsNoIsRefused(t *testing.T) {
	t.Parallel()
	cases := []struct {
		err  error
		want platform.ErrorClass
	}{
		{fmt.Errorf("open repo: %w", &RefusedError{Status: http.StatusBadGateway, Code: "bad_gateway"}), platform.ClassUnreachable},
		{fmt.Errorf("open repo: %w", &RefusedError{Status: http.StatusTooManyRequests, Code: "rate_limited"}), platform.ClassUnreachable},
		{fmt.Errorf("open repo: %w", &RefusedError{Status: http.StatusForbidden, Code: "forbidden", Reason: "repo.read"}), platform.ClassRefused},
		{fmt.Errorf("open repo: %w", &UnavailableError{Code: "unavailable"}), platform.ClassUnreachable},
		{fmt.Errorf("observe: %w", &RefusedError{Status: http.StatusServiceUnavailable, Code: "zerops_unavailable", Reason: ReasonNoCredential}), platform.ClassRefused},
		// HQ's words for a repository it cannot serve now come through git alone, with no status beside them.
		{fmt.Errorf("fetch: %w", &gitError{args: "fetch", said: "fatal: remote error: repo_unavailable: Git workspace is full, try again in a minute"}), platform.ClassUnreachable},
		{fmt.Errorf("fetch: %w", &gitError{args: "fetch", said: "fatal: remote error: repo_unavailable: The repository's box did not answer, try again in a minute"}), platform.ClassUnreachable},
		{fmt.Errorf("fetch: %w", &gitError{args: "fetch", said: "fatal: remote error: The repository needs a larger git box"}), platform.ClassFailed},
		{fmt.Errorf("push: %w", &gitError{args: "push", said: "! [remote rejected] feat -> feat (storage_unavailable)"}), platform.ClassUnreachable},
		{fmt.Errorf("push: %w", &gitError{args: "push", said: "! [remote rejected] feat -> feat (storage_limit used_bytes=5261334938 proposed_bytes=5583457484 limit_bytes=5368709120)"}), platform.ClassRefused},
		{fmt.Errorf("push: %w", &gitError{args: "push", said: "! [remote rejected] feat -> feat (object of 120.1 MiB exceeds the 100 MiB limit)"}), platform.ClassRefused},
	}
	for _, c := range cases {
		if got := platform.ClassOf(c.err); got != c.want {
			t.Errorf("ClassOf(%v) = %q, want %q", c.err, got, c.want)
		}
	}
}
