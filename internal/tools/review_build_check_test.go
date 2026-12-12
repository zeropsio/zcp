package tools

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/tools/review_build_check.go | build.Number == number && (build.State == hq.PreviewBuildQueued || build.State == hq.PreviewBuildBuilding) → false
func TestDraftCheck_RBHandOverBusy_RefusedWhileAPreviewBuildOfTheChangeRuns(t *testing.T) {
	t.Parallel()
	build := previewTestState(t, hqtest.Change(t, "state.previewBuild.building")).Mate.PreviewBuilds[0]
	var state struct {
		Mate json.RawMessage `json:"mate"`
	}
	if err := json.Unmarshal([]byte(hqtest.PreviewState(hqtest.Change(t, "state.previewBuild.building"))), &state); err != nil {
		t.Fatal(err)
	}
	id := hq.Identity{Origin: "https://hq.example", ProjectID: "project", Key: "test-key"}
	id.State = hq.NewHQMateStateSource(hqtest.StateHQ(string(state.Mate), nil), id, filepath.Join(t.TempDir(), "state.json"))
	hqc, err := hq.Open(checkLogDoer(func(req *http.Request) (*http.Response, error) {
		t.Errorf("the busy check called HQ: %s", req.URL)
		return nil, http.ErrNotSupported
	}), id)
	if err != nil {
		t.Fatal(err)
	}
	check := checkDraftStages(t.Context(), previewTestDeps(t), hqc, "app", build.Repos[0].Repo, build.Number, hqtest.PreviewHead)
	if check.refusal == nil || !strings.Contains(check.refusal.Message, "a Preview build of it is running") || len(check.built) != 0 {
		t.Fatalf("check during a running build = %+v %v", check, check.refusal)
	}
}

// witness: internal/tools/review_build_check.go | failed = append(failed, fmt.Sprintf("%s failed in %s: %s", part.Part, part.Phase, part.Reason)) → failed = append(failed, part.Part)
// witness: internal/tools/review_build_check.go | case hq.PreviewBuildPassed: → case "never":
func TestDraftCheck_RBHandOver_RefusalIsTheRunsOwnReason(t *testing.T) {
	t.Parallel()
	failed := hq.PreviewBuildFinish{Outcome: hq.PreviewBuildFailed, Parts: []hq.PreviewBuildPart{
		{PreviewPart: hq.PreviewPart{Part: "apistage"}, Outcome: reviewOutcomeFailed, Phase: "health", Reason: "GET / answered HTTP 404"},
		{PreviewPart: hq.PreviewPart{Part: "webstage"}, Outcome: "ok"},
	}}
	refusal := stageCheckRefusal(7, failed)
	if refusal == nil || refusal.Code != platform.ErrDeployFailed ||
		!strings.Contains(refusal.Message, "apistage failed in health: GET / answered HTTP 404") || strings.Contains(refusal.Message, "webstage") {
		t.Fatalf("failed run refused as %+v", refusal)
	}
	if refusal := stageCheckRefusal(7, hq.PreviewBuildFinish{Outcome: hq.PreviewBuildPassed}); refusal != nil {
		t.Fatalf("passed run refused: %+v", refusal)
	}
	unavailable := hq.PreviewBuildFinish{Outcome: hq.PreviewBuildUnavailable, Parts: []hq.PreviewBuildPart{
		{PreviewPart: hq.PreviewPart{Part: "apistage"}, Outcome: reviewUnavailable, Reason: "the project has no room"}}}
	if refusal := stageCheckRefusal(7, unavailable); refusal == nil || !strings.Contains(refusal.Message, "apistage: the project has no room") {
		t.Fatalf("unavailable run refused as %+v", refusal)
	}
	if words := (stageCheck{built: []string{"apistage"}}).words(); !strings.Contains(words, "apistage") {
		t.Fatalf("passing check words %q", words)
	}
}
