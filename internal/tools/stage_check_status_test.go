package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
)

func readCheck(t *testing.T, path string) mate.Check {
	t.Helper()
	status, err := mate.ReadStatus(path)
	if err != nil || len(status.Checks) != 1 {
		t.Fatalf("checks = %+v, %v", status.Checks, err)
	}
	return status.Checks[0]
}

// witness: internal/tools/stage_check_status.go | p.Phase, p.State, p.At, changed = phase, state, at, true → p.Phase, p.At, changed = phase, at, true
// witness: internal/tools/stage_check_status.go | c.Parts[i].State, c.Parts[i].Reason = mate.CheckPartFailed, oneStatusLine(reason) → c.Parts[i].State, c.Parts[i].Reason = mate.CheckPartFailed, oneStatusLine(reason[:0])
func TestDraftCheck_RBHandOverStatus_TheCheckShowsItsStepAndItsEnd(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "status.json")
	status := newCheckStatus(path, "app", "web", 9, "abcdef0123", time.Now())
	status.end(stageCheck{}, "nothing built", true)
	if s, err := mate.ReadStatus(path); err == nil && len(s.Checks) != 0 {
		t.Fatalf("a check that built nothing wrote %+v", s.Checks)
	}
	status.begin([]string{"webstage"})
	if c := readCheck(t, path); c.State != mate.CheckRunning || c.Parts[0].Phase != reviewPhaseBuild || c.Parts[0].State != mate.CheckPartPending ||
		c.Process.PID == 0 || c.CallStartedAt == "" {
		t.Fatalf("begun check = %+v", c)
	}
	if _, running := runningCheck(path, "app", "web", 9); !running {
		t.Fatal("a check this live process runs reads not running")
	}
	status.steps([]hq.PreviewBuildStep{{Part: "webstage", Phase: reviewPhaseDeploy, State: previewStarted}})
	if c := readCheck(t, path); c.Parts[0].Phase != reviewPhaseDeploy || c.Parts[0].State != mate.CheckPartRunning {
		t.Fatalf("deploying check = %+v", c.Parts)
	}
	failed := stageCheck{built: []string{"webstage"}, failed: map[string]string{"webstage": "readiness GET /healthz on 8000 failed"},
		refusal: platform.NewPlatformError(platform.ErrDeployFailed, "Draft #9 failed its check", "Fix it")}
	status.end(failed, "Draft #9 failed its check Fix it", false)
	c := readCheck(t, path)
	if c.State != mate.CheckFailed || c.Told || c.EndedAt == "" || c.Outcome != "Draft #9 failed its check Fix it" ||
		c.Parts[0].State != mate.CheckPartFailed || c.Parts[0].Reason != "readiness GET /healthz on 8000 failed" {
		t.Fatalf("failed check = %+v", c)
	}
	if !strings.Contains(checkRunningWords(mate.Check{Number: 9, Head: "abcdef0123", Parts: c.Parts}), "You will be told when the check ends") {
		t.Fatal("running words promise no telling")
	}
}

// witness: internal/tools/stage_check_owner.go | 				if !answer.Told { → 				if answer.Told {
// witness: internal/tools/stage_check_owner.go | 	o.once.Do(func() { o.told = time.Now().Before(o.started.Add(describeCheckWait)) }) → 	o.once.Do(func() { o.told = true })
func TestDraftCheck_RBHandOverTold_TheCallAnswersOnlyWhatItsOwnerToldWithinTheWait(t *testing.T) {
	t.Parallel()
	statusPath := filepath.Join(t.TempDir(), "status.json")
	call := checkStamp(time.Now())
	req := StageCheckRequest{App: "app", Repo: "web", Number: 9, Head: "abcdef0123", CallStartedAt: call}
	answerPath := checkFile(statusPath, "app", "web", 9, "abcdef0123", ".answer.json")
	soon := func() time.Time { return time.Now().Add(1500 * time.Millisecond) }

	if _, ok := awaitCheckAnswer(t.Context(), answerPath, call, soon()); ok {
		t.Fatal("an answer read before the owner wrote one")
	}
	if err := writeCheckAnswer(statusPath, StageCheckRequest{App: "app", Repo: "web", Number: 9, Head: "abcdef0123", CallStartedAt: "earlier"},
		true, jsonResult(changeDescriptionResult{Message: "older"})); err != nil {
		t.Fatal(err)
	}
	if _, ok := awaitCheckAnswer(t.Context(), answerPath, call, soon()); ok {
		t.Fatal("another call's answer was read as this call's")
	}
	if err := writeCheckAnswer(statusPath, req, false, jsonResult(changeDescriptionResult{Message: "late"})); err != nil {
		t.Fatal(err)
	}
	if _, ok := awaitCheckAnswer(t.Context(), answerPath, call, soon()); ok {
		t.Fatal("an answer given after the wait was answered by the call, and the Mate is woken with it too")
	}
	if err := writeCheckAnswer(statusPath, req, true, jsonResult(changeDescriptionResult{Message: "described"})); err != nil {
		t.Fatal(err)
	}
	answer, ok := awaitCheckAnswer(t.Context(), answerPath, call, soon())
	if !ok || resultWords(answer) != "described" {
		t.Fatalf("told answer = %v %q", ok, resultWords(answer))
	}

	if !(&stageCheckOwnerCall{started: time.Now()}).tell() {
		t.Fatal("a check ended within the wait reads untold")
	}
	if (&stageCheckOwnerCall{started: time.Now().Add(-describeCheckWait - time.Second)}).tell() {
		t.Fatal("a check ended after the wait reads told, so nobody wakes the Mate")
	}
}

// witness: internal/tools/stage_check_owner.go | 		if entry.State != mate.CheckRunning { → 		if entry.State == "never" {
// witness: internal/tools/stage_check_owner.go | 		c.Told = true → 		c.Told = false
func TestDraftCheck_RBHandOverJoin_ASecondDescribeWaitsForTheRunningCheck(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "status.json")
	status := newCheckStatus(path, "app", "web", 9, "abcdef0123", time.Now())
	status.begin([]string{"webstage"})
	if _, joined := joinCheck(t.Context(), path, "app", "web", 9, "fedcba9876", time.Now().Add(time.Second)); joined {
		t.Fatal("a describe of another revision joined the running check")
	}
	go func() {
		time.Sleep(200 * time.Millisecond)
		status.end(stageCheck{built: []string{"webstage"}}, "described", false)
	}()
	ended, joined := joinCheck(t.Context(), path, "app", "web", 9, "abcdef0123", time.Now().Add(5*time.Second))
	if !joined || ended.Outcome != "described" {
		t.Fatalf("joined = %v, %+v", joined, ended)
	}
	if c := readCheck(t, path); !c.Told {
		t.Fatalf("an end the joining call answered reads untold: %+v", c)
	}
}

// witness: internal/tools/stage_check_owner.go | 		rt.OrgID = req.OrgID → 		rt.OrgID = ""
func TestDraftCheck_RBHandOverOrg_TheOwnerReadsTheRepositoryAsItsServerWould(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "req.json")
	sent := StageCheckRequest{App: "app", Repo: "repo", Number: 8, Head: "d1ac2fc", CallStartedAt: "2026-12-12T17:28:43Z", OrgID: "org-1", ProjectName: "app - Lux"}
	data, err := json.Marshal(sent)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadStageCheckRequest(path)
	if err != nil {
		t.Fatal(err)
	}
	rt := got.runtimeFor(runtime.Info{InContainer: true})
	if rt.OrgID != "org-1" || rt.ProjectName != "app - Lux" {
		t.Fatalf("the owner's runtime is %q %q: its read of the change's zerops.yaml has no organisation", rt.OrgID, rt.ProjectName)
	}
}
