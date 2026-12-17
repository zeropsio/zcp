package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
)

// checksRig is one passing part (apistage of pool apidev) of an Accept
// whose repository declares checks, with the runner each test answers.
type checksRig struct {
	run    previewRun
	report *previewReport
	result hq.PreviewBuildFinish
	mu     sync.Mutex
	ran    []string
	source []ops.CheckSource
	steps  []hq.PreviewBuildStep
	// seen is called with each progress report, under mu.
	seen func(hq.PreviewBuildProgress)
}

func newChecksRig(t *testing.T, checks string, answer func(ops.Check) (ops.CheckRun, error)) *checksRig {
	t.Helper()
	rig := &checksRig{}
	d := previewTestDeps(t)
	api := previewTestPreview()
	api.Ports = nil
	api.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: "version"}
	mock := previewTestServices(d.client.(*platform.Mock), api).
		WithServiceAppVersions("preview", []platform.AppVersionEvent{{ID: "version", Status: platform.AppVersionStatusActive}}).
		WithProjectProcesses([]platform.Process{reviewTestProcess(previewTestVersion, platform.ProcessStatusFinished)})
	d.client = &previewProject{Mock: mock}
	d.checks = func(_ context.Context, pool string, source ops.CheckSource, check ops.Check) (ops.CheckRun, error) {
		rig.mu.Lock()
		rig.ran, rig.source = append(rig.ran, pool+"/"+check.Name), append(rig.source, source)
		rig.mu.Unlock()
		return answer(check)
	}
	rig.report = &previewReport{hq: previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
		progress, reply := previewAnswerProgress(t, req)
		rig.mu.Lock()
		defer rig.mu.Unlock()
		rig.steps = progress.Steps
		if rig.seen != nil {
			rig.seen(progress)
		}
		if last := progress.Steps[len(progress.Steps)-1]; last.Phase == hq.PreviewPhaseCheck {
			return previewTestAnswer(recordedProgress(t, "progress.check", progress.Sequence)), nil
		}
		return reply, nil
	}), buildID: "build-1", waits: &previewWaits{}, last: hq.PreviewBuildProgress{TakeID: "take-1"}}
	rig.run = previewTestRun(t, d, rig.report, reviewTestSource{yaml: "zerops: [{setup: api}]", checks: checks})
	rig.run.work.build.Origin = hq.PreviewBuildAccept
	rig.run.pools = map[string]string{"apidev": "apistage"}
	return rig
}

// recordedProgress is HQ's recorded progress receipt name for build-1 at
// sequence.
func recordedProgress(t *testing.T, name string, sequence int) string {
	t.Helper()
	var receipt map[string]any
	if err := json.Unmarshal([]byte(hqtest.Change(t, name)), &receipt); err != nil {
		t.Fatal(err)
	}
	receipt["buildId"], receipt["sequence"] = "build-1", sequence
	data, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func (r *checksRig) build(t *testing.T) hq.PreviewBuildFinish {
	t.Helper()
	binding := previewTestBinding()
	r.result = hq.PreviewBuildFinish{TakeID: "take-1", Repos: []hq.FinishRepo{{Repo: "code", Head: hqtest.PreviewHead}}, Parts: []hq.PreviewBuildPart{{PreviewPart: binding.part, Outcome: previewNotRun}}}
	if err := r.run.run(t.Context(), []previewBinding{binding}, &r.result); err != nil {
		t.Fatal(err)
	}
	return r.result
}

func (r *checksRig) checkSteps() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, s := range r.steps {
		if s.Phase == hq.PreviewPhaseCheck {
			out = append(out, s.Part+"/"+s.Name+"/"+s.State)
		}
	}
	return out
}

const twoChecks = `{"checks":[{"name":"unit","part":"apidev","command":"make test"},{"name":"marker","part":"apidev","command":"test ! -e FAIL"}]}`

// witness: internal/tools/review_build_run.go | if r.work.build.Origin == hq.PreviewBuildAccept { → if false {
func TestPreviewBuild_RBChecks_AnAcceptRunsEachDeclaredCheckAsAStep(t *testing.T) {
	t.Parallel()
	rig := newChecksRig(t, twoChecks, func(ops.Check) (ops.CheckRun, error) { return ops.CheckRun{Passed: true}, nil })
	result := rig.build(t)
	steps := rig.checkSteps()
	want := []string{"apistage/unit/passed", "apistage/marker/passed"}
	if result.Outcome != hq.PreviewBuildPassed || strings.Join(rig.ran, ",") != "apidev/unit,apidev/marker" || strings.Join(steps, ",") != strings.Join(want, ",") {
		t.Fatalf("outcome %s, ran %v, check steps %v; want passed, both in apidev, %v", result.Outcome, rig.ran, steps, want)
	}
	building := previewTestState(t, hqtest.Change(t, "state.previewBuild.building")).Mate.PreviewBuilds[0].Repos[0]
	if rig.source[0] != (ops.CheckSource{Head: building.Head, Main: building.Main}) {
		t.Errorf("check source = %+v, want the take's head %s on main %s", rig.source[0], building.Head, building.Main)
	}
	if result.Repos[0].BuiltTree == "" {
		t.Errorf("a passed Accept with passed checks names no built tree")
	}
}

// witness: internal/tools/review_build_checks.go | return r.failCheck(ctx, parts, at, check.Name, got.Reason, got.Output) → continue
// witness: internal/tools/review_build_checks.go | part.result.Outcome, part.result.Phase, part.result.Reason = reviewOutcomeFailed, hq.PreviewPhaseCheck, v.reason → part.result.Outcome = reviewOutcomeFailed
func TestPreviewBuild_RBCheckFails_AFailedCheckFailsTheBuildWithItsLastLine(t *testing.T) {
	t.Parallel()
	rig := newChecksRig(t, twoChecks, func(c ops.Check) (ops.CheckRun, error) {
		if c.Name == "unit" {
			return ops.CheckRun{Reason: "FAIL: marker present", Output: "ran 3\nFAIL: marker present\n"}, nil
		}
		return ops.CheckRun{Passed: true}, nil
	})
	result := rig.build(t)
	part := result.Parts[0]
	if result.Outcome != hq.PreviewBuildFailed || part.Outcome != reviewOutcomeFailed || part.Phase != hq.PreviewPhaseCheck || part.Reason != "FAIL: marker present" {
		t.Fatalf("outcome %s, part %+v; want failed at phase check with the last line", result.Outcome, part)
	}
	if strings.Join(rig.ran, ",") != "apidev/unit" || strings.Join(rig.checkSteps(), ",") != "apistage/unit/failed" {
		t.Errorf("ran %v, steps %v; want the build to stop at the failed check", rig.ran, rig.checkSteps())
	}
	if result.Repos[0].BuiltTree != "" {
		t.Errorf("a failed check left built tree %q", result.Repos[0].BuiltTree)
	}
	kept, ok := readCheckOutput(rig.run.d.stateDir, rig.run.work.build.ID, "apistage")
	if !ok || kept.Name != "unit" || !strings.Contains(kept.Output, "ran 3") {
		t.Errorf("kept output = %+v, %v; want unit's whole output", kept, ok)
	}
}

// witness: internal/tools/review_build_checks.go | return r.failCheck(ctx, parts, changed, checksDeclarationStep, err.Error(), "") → return previewChecks{}
// witness: internal/tools/review_build_checks.go | no dev pool of this repository: checks need a dev pool" → no dev pool of this repository"
func TestPreviewBuild_RBCheckDeclaration_ABrokenDeclarationFailsTheFirstCheckStep(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, checks, step, reason string
	}{
		{name: "invalid", checks: `{"checks":[{"name":"unit"}]}`, step: "apistage/.zcp/checks.json/failed", reason: ".zcp/checks.json: "},
		{name: "no dev pool", checks: `{"checks":[{"name":"unit","part":"webdev","command":"true"}]}`, step: "apistage/unit/failed", reason: "checks need a dev pool"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rig := newChecksRig(t, tc.checks, func(ops.Check) (ops.CheckRun, error) { return ops.CheckRun{Passed: true}, nil })
			result := rig.build(t)
			if result.Outcome != hq.PreviewBuildFailed || !strings.Contains(result.Parts[0].Reason, tc.reason) || len(rig.ran) != 0 ||
				strings.Join(rig.checkSteps(), ",") != tc.step {
				t.Errorf("outcome %s, part %+v, ran %v, steps %v; want failed %q at step %s", result.Outcome, result.Parts[0], rig.ran, rig.checkSteps(), tc.reason, tc.step)
			}
		})
	}
}

// witness: internal/tools/review_build_checks.go | if r.report.checkDone(part, check.Name) { → if false {
// witness: internal/tools/review_build_checks.go | return previewChecks{unavailable: fmt.Sprintf("check %q found no container of %s to run in: %v", check.Name, check.Part, err)} → return previewChecks{}
func TestPreviewBuild_RBCheckRuns_OnlyAnAcceptRunsChecksOnceEachAndWaitsForAContainer(t *testing.T) {
	t.Parallel()
	t.Run("rebuild runs none", func(t *testing.T) {
		t.Parallel()
		rig := newChecksRig(t, twoChecks, func(ops.Check) (ops.CheckRun, error) { return ops.CheckRun{}, errors.New("must not run") })
		rig.run.work.build.Origin = hq.PreviewBuildRebuild
		if result := rig.build(t); result.Outcome != hq.PreviewBuildPassed || len(rig.ran) != 0 {
			t.Errorf("rebuild outcome %s ran %v, want passed with no check", result.Outcome, rig.ran)
		}
	})
	t.Run("resumed skips an ended check", func(t *testing.T) {
		t.Parallel()
		rig := newChecksRig(t, twoChecks, func(ops.Check) (ops.CheckRun, error) { return ops.CheckRun{Passed: true}, nil })
		rig.report.last.Steps = []hq.PreviewBuildStep{{Part: "apistage", Phase: hq.PreviewPhaseCheck, Name: "unit", State: previewPassed},
			{Part: "apistage", Phase: hq.PreviewPhaseCheck, Name: "marker", State: previewStarted}}
		if result := rig.build(t); result.Outcome != hq.PreviewBuildPassed || strings.Join(rig.ran, ",") != "apidev/marker" {
			t.Errorf("resumed outcome %s ran %v, want only the unreported marker again", result.Outcome, rig.ran)
		}
	})
	t.Run("no container", func(t *testing.T) {
		t.Parallel()
		rig := newChecksRig(t, twoChecks, func(ops.Check) (ops.CheckRun, error) {
			return ops.CheckRun{}, fmt.Errorf("apidev: %w", ops.ErrNoCheckContainer)
		})
		result := rig.build(t)
		if result.Outcome != hq.PreviewBuildUnavailable || !strings.Contains(result.Reason, "no container") || result.Repos[0].BuiltTree != "" {
			t.Errorf("outcome %s reason %q tree %q, want unavailable with no built tree", result.Outcome, result.Reason, result.Repos[0].BuiltTree)
		}
	})
}

// witness: internal/tools/review_build_checks.go | go func() { done <- r.runChecks(ctx, ids) }() → done <- r.runChecks(ctx, ids)
func TestPreviewBuild_RBChecksBeside_ACheckRunsWhileThePartsBuild(t *testing.T) {
	t.Parallel()
	partPassed := make(chan struct{})
	var once sync.Once
	var checkStarted, partEnded int
	rig := newChecksRig(t, `{"checks":[{"name":"unit","part":"apidev","command":"make test"}]}`, func(ops.Check) (ops.CheckRun, error) {
		select {
		case <-partPassed:
			return ops.CheckRun{Passed: true}, nil
		case <-time.After(10 * time.Second):
			return ops.CheckRun{Reason: "the part never passed while the check ran"}, nil
		}
	})
	rig.seen = func(p hq.PreviewBuildProgress) {
		for _, s := range p.Steps {
			switch {
			case s.Phase == hq.PreviewPhaseCheck && s.State == previewStarted && checkStarted == 0:
				checkStarted = p.Sequence
			case s.Phase != hq.PreviewPhaseCheck && s.State == previewPassed && partEnded == 0:
				partEnded = p.Sequence
				once.Do(func() { close(partPassed) })
			}
		}
	}
	result := rig.build(t)
	rig.mu.Lock()
	defer rig.mu.Unlock()
	if result.Outcome != hq.PreviewBuildPassed || checkStarted == 0 || partEnded == 0 || checkStarted > partEnded {
		t.Errorf("outcome %s (%s), check started at report %d, part passed at %d; want passed, the check started before the part passed", result.Outcome, result.Parts[0].Reason, checkStarted, partEnded)
	}
}

// witness: internal/tools/review_build.go | if steps[i].Part == part && steps[i].Phase != hq.PreviewPhaseCheck { → if steps[i].Part == part {
func TestPreviewReport_RBCheckStep_ACheckStepStartsOnceAndEndsOnce(t *testing.T) {
	t.Parallel()
	health := hq.PreviewBuildStep{Part: "apistage", Phase: previewPhaseHealth, State: previewPassed}
	started := hq.PreviewBuildStep{Part: "apistage", Phase: hq.PreviewPhaseCheck, Name: "unit", State: previewStarted}
	passed := started
	passed.State = previewPassed
	last := hq.PreviewBuildProgress{TakeID: "take-1", Sequence: 3, Steps: []hq.PreviewBuildStep{health}}
	next, _ := previewNextReport(last, previewObservation{step: started})
	if next == nil || len(next.Steps) != 2 || next.Steps[1] != started || next.Sequence != 4 {
		t.Fatalf("start = %+v, want the check appended", next)
	}
	if again, _ := previewNextReport(*next, previewObservation{step: started}); again != nil {
		t.Errorf("a second start = %+v, want none", again)
	}
	if unnamed, _ := previewNextReport(last, previewObservation{step: hq.PreviewBuildStep{Part: "apistage", Phase: hq.PreviewPhaseCheck, State: previewStarted}}); unnamed != nil {
		t.Errorf("an unnamed check step = %+v, want none", unnamed)
	}
	ended, _ := previewNextReport(*next, previewObservation{step: passed})
	if ended == nil || ended.Steps[1] != passed {
		t.Fatalf("end = %+v, want the check passed in place", ended)
	}
	if previewLastStep(ended.Steps, "apistage") != 0 {
		t.Errorf("the part's last phase step = %d, want its health, never a check", previewLastStep(ended.Steps, "apistage"))
	}
}
