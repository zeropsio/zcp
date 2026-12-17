package tools

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
)

// witness: internal/tools/hq_check_log.go | kept, ok := readCheckOutput(stateDir, build.ID, part.Part) → kept, ok := checkOutput{}, false
func TestCheckLog_KLCheckOutput_AFailedCheckReadsItsKeptOutput(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	build := &hq.PreviewBuild{ID: "build-1", State: hq.PreviewBuildFailed, Parts: []hq.PreviewBuildPart{
		{PreviewPart: hq.PreviewPart{Repo: "code", Part: "apistage", Setup: "api"}, Outcome: reviewOutcomeFailed, Phase: hq.PreviewPhaseCheck, Reason: "FAIL: marker present"},
		{PreviewPart: hq.PreviewPart{Repo: "code", Part: "webstage", Setup: "web"}, Outcome: reviewOutcomeFailed, Phase: reviewPhaseDeploy, Reason: "crashed"},
	}}
	checks := hq.ChecksAnswer{PreviewBuild: build}
	if _, ok := checkRunLog(stateDir, "web", checks); ok {
		t.Errorf("a deploy failure read as a check")
	}
	gone, ok := checkRunLog(stateDir, "api", checks)
	if !ok || !strings.Contains(gone, "no longer kept") || !strings.Contains(gone, "FAIL: marker present") {
		t.Errorf("unkept = %q, want the reason said alone", gone)
	}
	if err := keepCheckOutput(stateDir, "build-1", "apistage", "unit", "ran 3\nFAIL: marker present\n"); err != nil {
		t.Fatal(err)
	}
	text, ok := checkRunLog(stateDir, "api", checks)
	if !ok || !strings.Contains(text, "check unit failed: FAIL: marker present") || !strings.Contains(text, "ran 3") {
		t.Errorf("check log = %q, want unit's reason and output", text)
	}
	if err := keepCheckOutput(stateDir, "build-2", "apistage", "unit", "other"); err != nil {
		t.Fatal(err)
	}
	if text, _ := checkRunLog(stateDir, "api", checks); strings.Contains(text, "other") {
		t.Errorf("build-1's log read build-2's output: %q", text)
	}
}
