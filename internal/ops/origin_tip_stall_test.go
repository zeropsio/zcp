package ops

import (
	"slices"
	"testing"
	"time"
)

// TestOpenOriginScratch_OTStall_EveryGitCallCarriesTheStallBound: the
// scratch every origin git call runs on carries the read's stall bound as
// git's low-speed limit, so a stalling origin ends at it.
// witness: internal/ops/origin_tip.go | "http.lowSpeedTime="+strconv.Itoa(max(1, bounds.stallSeconds)) → "http.lowSpeedTime="+strconv.Itoa(30)
func TestOpenOriginScratch_OTStall_EveryGitCallCarriesTheStallBound(t *testing.T) {
	t.Parallel()
	s, err := openOriginScratch(t.Context(), originBounds{call: 30 * time.Second, stallSeconds: 7}, "https://example.invalid/app.git", "")
	if err != nil {
		t.Fatalf("openOriginScratch: %v", err)
	}
	t.Cleanup(s.close)
	if !slices.Contains(s.args, "http.lowSpeedLimit=1") || !slices.Contains(s.args, "http.lowSpeedTime=7") {
		t.Errorf("args %q do not carry the stall bound of 7 s", s.args)
	}
}
