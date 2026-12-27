package tools

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
)

// witness: internal/hq/artifacts.go | status == http.StatusOK || status == http.StatusCreated → status == http.StatusOK
// witness: internal/hq/artifacts.go | dial.Op == "dial" → dial.Op == ""
func TestArtifact_ARUpload_OnlyARefusalRulesOutPublication(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	if err := os.WriteFile(filepath.Join(cwd, "report.txt"), []byte("Report"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		action string
		status int
		body   io.Reader
		lost   error
		want   string
	}{
		{"publish", 201, iotest.ErrReader(io.ErrUnexpectedEOF), nil, "took effect"},
		{"update", 200, strings.NewReader(`{"artifact":`), nil, "took effect"},
		{"publish", 0, nil, io.EOF, "may have taken effect"},
		{"publish", 0, nil, &net.OpError{Op: "dial", Err: io.EOF}, "nothing was published. Try again"},
		{"update", 503, strings.NewReader(`{"code":"unavailable"}`), nil, "may have taken effect"},
		{"publish", 500, strings.NewReader(""), nil, "may have taken effect"},
		{"publish", 409, strings.NewReader(`{"code":"conflict","reason":"too_many"}`), nil, "nothing was published"},
		{"publish", 413, iotest.ErrReader(io.ErrUnexpectedEOF), nil, "nothing was published"},
	} {
		doer := checkLogDoer(func(*http.Request) (*http.Response, error) {
			if tt.lost != nil {
				return nil, tt.lost
			}
			return &http.Response{StatusCode: tt.status, Body: io.NopCloser(tt.body)}, nil
		})
		srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		RegisterArtifact(srv, doer, boardRuntime(t, true), cwd)
		args := map[string]any{"action": tt.action, "title": "Report", "path": "report.txt"}
		if tt.action == "update" {
			args["id"] = "a1"
		}
		result := callTool(t, srv, "zerops_artifact", args)
		raw := getResultText(t, result)
		var got ErrorWire
		if !result.IsError || json.Unmarshal([]byte(raw), &got) != nil || !strings.Contains(got.Error, tt.want) {
			t.Errorf("%s %d: %s", tt.action, tt.status, raw)
			continue
		}
		if strings.HasSuffix(tt.want, "Try again") {
			continue
		}
		if got.Class.WaitedOn() || strings.Contains(raw, "Try again") {
			t.Errorf("%s %d: advised another upload: %s", tt.action, tt.status, raw)
		}
		if tt.want == "nothing was published" {
			continue
		}
		if !strings.Contains(got.Error, "Public links") || !strings.Contains(got.Error, "Do not repeat") || strings.Contains(raw, "nothing was published") {
			t.Errorf("%s %d: expected a check before another upload, got %s", tt.action, tt.status, raw)
		}
	}
}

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

// witness: internal/tools/page.go | page.File, page.Title) → page.File, "")
func TestPublishPageResult_ARNext_ALinkGoesThroughOurOwnTool(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	const title = `Plan "A"`
	page, err := ops.PublishPage(filepath.Join(cwd, ".zcp", "state"), cwd, ops.PageInput{Title: title, HTML: "<h1>Plan</h1>"})
	if err != nil {
		t.Fatal(err)
	}
	link := publishPageResult(page, false, true).Link
	_, args, found := strings.Cut(link, "zerops_artifact ")
	if !found || !strings.Contains(link, "no other host") {
		t.Fatalf("with the tool: %q", link)
	}
	var got ArtifactInput
	_, err = fmt.Sscanf(args, `action=%q with path=%q title=%q`, &got.Action, &got.Path, &got.Title)
	want := ArtifactInput{Action: "publish", Title: title, Path: page.File}
	if err != nil || got != want {
		t.Errorf("suggested call = %+v (%v), want %+v", got, err, want)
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
