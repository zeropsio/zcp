package tools

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/platform"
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

// witness: internal/tools/stage_check_status.go | 	waiting = false → 	_ = waiting
// witness: internal/tools/stage_check_status.go | 		release() → 		_ = release
func TestDraftCheck_RBHandOverTold_ALongCheckAnswersEarlyAndEndsUntold(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "status.json")
	status := newCheckStatus(path, "app", "web", 9, "abcdef0123", time.Now())
	proceed, released := make(chan struct{}), make(chan struct{})
	check := func(context.Context) stageCheck {
		status.begin([]string{"webstage"})
		<-proceed
		return stageCheck{built: []string{"webstage"}}
	}
	finish := func(context.Context, stageCheck) *mcp.CallToolResult {
		return jsonResult(changeDescriptionResult{Message: "described"})
	}
	early := func(words string) *mcp.CallToolResult { return jsonResult(changeDescriptionResult{Message: words}) }
	answer, detached := awaitStageCheck(t.Context(), 50*time.Millisecond, status, check, finish, func() { close(released) }, early)
	if !detached || !strings.Contains(resultWords(answer), "You will be told when the check ends") {
		t.Fatalf("early answer %q detached=%v", resultWords(answer), detached)
	}
	close(proceed)
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("the detached check never let the describe hold go")
	}
	if c := readCheck(t, path); c.State != mate.CheckPassed || c.Told || c.Outcome != "described" {
		t.Fatalf("detached check ended as %+v", c)
	}

	quick := newCheckStatus(filepath.Join(t.TempDir(), "status.json"), "app", "web", 9, "abcdef0123", time.Now())
	answer, detached = awaitStageCheck(t.Context(), time.Minute, quick, func(context.Context) stageCheck {
		quick.begin([]string{"webstage"})
		return stageCheck{}
	}, finish, func() { t.Error("a told check released the caller's hold") }, early)
	if detached || resultWords(answer) != "described" {
		t.Fatalf("quick answer %q detached=%v", resultWords(answer), detached)
	}
	if c := readCheck(t, quick.path); !c.Told {
		t.Fatalf("an answered check reads untold: %+v", c)
	}
}
