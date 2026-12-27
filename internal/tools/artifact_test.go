package tools

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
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

// witness: internal/hq/artifacts.go | case link.MateProjectID == c.ProjectID(): → case link.MateProjectID != "":
func TestPublishArtifact_ARMaker_OnlyTheOriginalMateGetsActionsByID(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	page, err := ops.PublishPage(filepath.Join(cwd, ".zcp", "state"), cwd, ops.PageInput{Title: "Plan", HTML: "<h1>Plan</h1>"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		maker string
		own   bool
		want  string
	}{
		{`"mateProjectId":null,"createdBy":"user-1"`, false, "cannot update or withdraw"},
		{`"mateProjectId":"mate-1","createdBy":null`, true, `id="a1"`},
		{`"mateProjectId":"mate-2","createdBy":null`, false, "cannot update or withdraw"},
		{`"version":"v1"`, false, "did not say"},
	} {
		h := boardHQ{status: 200, body: `{"artifact":{"id":"a1","url":"https://a.example/a/a1","title":"Plan","expiresAt":"2027-03-23T10:00:00Z","source":"page:mate-1:Plan",` + tt.maker + `}}`}
		srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		RegisterArtifact(srv, h.doer(), boardRuntime(t, true), cwd)
		result := callTool(t, srv, "zerops_artifact", map[string]any{"action": "publish", "title": "Plan", "path": page.File})
		raw := getResultText(t, result)
		var got publishedArtifact
		if result.IsError || json.Unmarshal([]byte(raw), &got) != nil || got.Artifact.URL == "" || strings.Contains(raw, "mateProjectId") || strings.Contains(raw, "createdBy") {
			t.Fatalf("publish returned %s", raw)
		}
		if !strings.Contains(got.Message, tt.want) || strings.Contains(got.Message, `action="update"`) != tt.own || strings.Contains(got.Message, `action="withdraw"`) != tt.own {
			t.Errorf("%s: %s", tt.maker, got.Message)
		}
	}
}

// witness: internal/tools/artifact.go | case "not_found/artifact_not_found": → case "not_found/artifact":
func TestArtifactRefusalWords_ARMissing_NoMakerInferredFromNotFound(t *testing.T) {
	t.Parallel()
	err := &hq.RefusedError{Status: 404, Code: "not_found", Reason: "artifact_not_found"}
	got := artifactRefusalWords(err, "the link may still open")
	if !strings.Contains(got, "ID") || !strings.Contains(got, "may still open") || strings.Contains(got, "colleague") {
		t.Error(got)
	}
}
