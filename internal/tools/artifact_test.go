package tools

import (
	"fmt"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
)

// witness: internal/tools/artifact.go | return "The artifact service did not take it: " + refused.Said + → return "The artifact service did not take it: " +
func TestArtifactRefusalWords_ARWords_EachRefusalSaysWhatToDo(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		refused hq.RefusedError
		want    string
	}{
		{hq.RefusedError{Status: 400, Code: "invalid", Reason: "artifact_refused", Said: `"a.exe" is of a type that can't be published.`}, `"a.exe" is of a type that can't be published.`},
		{hq.RefusedError{Status: 409, Code: "conflict", Reason: "too_many"}, "Withdraw one"},
		{hq.RefusedError{Status: 404, Code: "not_found", Reason: "artifacts_off"}, "do not publish it anywhere else"},
		{hq.RefusedError{Status: 413}, "20 MB or 200 files"},
	} {
		got := artifactRefusalWords(fmt.Errorf("publish an artifact: %w", &tt.refused), "nothing was published")
		if !strings.Contains(got, tt.want) || !strings.Contains(got, "nothing was published") {
			t.Errorf("%s/%s: %q does not say %q and that nothing was published", tt.refused.Code, tt.refused.Reason, got, tt.want)
		}
	}
}
