package tools

import (
	"fmt"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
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

// witness: internal/tools/page.go | if canLink { → if !canLink {
func TestPublishPageResult_ARNext_ALinkGoesThroughOurOwnTool(t *testing.T) {
	t.Parallel()
	page := &ops.Page{File: "/var/www/.zcp/state/pages/page-1.html"}
	if got := publishPageResult(page, false, true).Link; !strings.Contains(got, "zerops_artifact") || !strings.Contains(got, page.File) || !strings.Contains(got, "no other host") {
		t.Errorf("with the tool: %q", got)
	}
	if got := publishPageResult(page, false, false).Link; got != "" {
		t.Errorf("without the tool: %q", got)
	}
}
