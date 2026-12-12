package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/tools/review_build_check.go | (build.State == hq.PreviewBuildQueued || build.State == hq.PreviewBuildBuilding) → (false)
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
	check := checkDraftStages(t.Context(), previewTestDeps(t), hqc, "app", build.Repos[0].Repo, build.Number, hqtest.PreviewHead, nil)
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
	refusal := stageCheckRefusal(7, failed, nil)
	if refusal == nil || refusal.Code != platform.ErrDeployFailed ||
		!strings.Contains(refusal.Message, "apistage failed in health: GET / answered HTTP 404") || strings.Contains(refusal.Message, "webstage") {
		t.Fatalf("failed run refused as %+v", refusal)
	}
	if refusal := stageCheckRefusal(7, hq.PreviewBuildFinish{Outcome: hq.PreviewBuildPassed}, nil); refusal != nil {
		t.Fatalf("passed run refused: %+v", refusal)
	}
	unavailable := hq.PreviewBuildFinish{Outcome: hq.PreviewBuildUnavailable, Parts: []hq.PreviewBuildPart{
		{PreviewPart: hq.PreviewPart{Part: "apistage"}, Outcome: reviewUnavailable, Reason: "the project has no room"}}}
	if refusal := stageCheckRefusal(7, unavailable, nil); refusal == nil || !strings.Contains(refusal.Message, "apistage: the project has no room") {
		t.Fatalf("unavailable run refused as %+v", refusal)
	}
	if words := (stageCheck{built: []string{"apistage"}}).words(); !strings.Contains(words, "apistage") {
		t.Fatalf("passing check words %q", words)
	}
}

// witness: internal/tools/deploy_poll.go | event.Build.PipelineStart, → event.Build.PipelineFailed,
// witness: internal/tools/review_build_run.go | r.evidence[name] = fmt.Sprintf("The last lines of its %s log:\n%s", log, block) → r.evidence[name] = ""
func TestDraftCheck_RBHandOverEvidence_RefusalCarriesTheFailedContainersLastLines(t *testing.T) {
	t.Parallel()
	const (
		setup  = "zerops: [{setup: api, deploy: {readinessCheck: {httpGet: {path: /healthz, port: 8000}}}}]"
		start  = "2026-12-12T14:53:00Z"
		ran    = "2026-12-12T14:54:00Z"
		failed = "2026-12-12T14:55:40Z"
	)
	line := func(message string) platform.LogEntry {
		return platform.LogEntry{Timestamp: ran, Facility: "local0", Tag: "zerops@zerops", ContainerID: "new", Message: message}
	}
	pipelineStart, pipelineFailed := start, failed
	d := previewTestDeps(t)
	preview := previewTestPreview()
	preview.Ports = []platform.Port{{Port: 8000, Scheme: "http"}}
	previewTestServices(d.client.(*platform.Mock), preview).
		// A deploy that failed has no container creation time; its pipeline
		// ended after its container ran.
		WithServiceAppVersions("preview", []platform.AppVersionEvent{{ID: "version", Status: platform.BuildStatusDeployFailed,
			Build: &platform.BuildInfo{PipelineStart: &pipelineStart, PipelineFailed: &pipelineFailed}}}).
		WithError("SearchAppVersions", errors.New("search unavailable")).
		WithProjectProcesses([]platform.Process{reviewTestProcess(previewTestVersion, "FAILED")}).
		WithLogAccess(&platform.LogAccess{URL: "https://logs.example"}).
		WithServiceEnv("preview", previewTestMark(7, "apistage")).
		WithProjectEnv(nil)
	d.logFetcher = platform.NewMockLogFetcher().WithEntries([]platform.LogEntry{
		line("ModuleNotFoundError: No module named 'django'"),
		line("starting with token=abcd1234"),
		line("i: line 1: exec: gunicorn: not found"),
		line("Readiness check: container check failed - attempt 12/12"),
	})
	binding := previewTestBinding()
	binding.http, binding.stage.Ports = true, preview.Ports
	hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
		_, reply := previewAnswerProgress(t, req)
		return reply, nil
	})
	report := &previewReport{hq: hqc, buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
	run := previewTestRun(t, d, report, reviewTestSource{yaml: setup})
	run.handover, run.evidence = true, map[string]string{}
	part, _, err := previewTestPass(t, &run, binding, partUnread)
	if err != nil || part.Reason != "i: line 1: exec: gunicorn: not found" {
		t.Fatalf("failed deploy reported %+v, %v", part, err)
	}
	refusal := stageCheckRefusal(7, hq.PreviewBuildFinish{Outcome: hq.PreviewBuildFailed, Parts: []hq.PreviewBuildPart{part}}, run.evidence)
	for _, want := range []string{"failed in deploy: i: line 1: exec: gunicorn: not found", "The last lines of its runtime log:\nModuleNotFoundError: No module named 'django'\nstarting with token=[redacted]\n"} {
		if refusal == nil || !strings.Contains(refusal.Message, want) {
			t.Fatalf("refusal %v lacks %q", refusal, want)
		}
	}
	if strings.Contains(refusal.Message, "abcd1234") {
		t.Fatalf("refusal carries a credential: %s", refusal.Message)
	}
}

// witness: internal/tools/review_build_run.go | return max(time.Until(deadline)-previewCheckReadMargin, time.Minute) → return max(time.Until(deadline)+previewCheckReadMargin, time.Minute)
// witness: internal/tools/review_build_run.go | return "", &previewWaitBoundError{waited: time.Since(started)} → _ = started; return "", fmt.Errorf("wait for candidate: %w", wait.Err())
func TestDraftCheck_RBHandOverWait_SlowBuildIsWaitedForAsLongAsTheCheck(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), previewCheckWithin)
	defer cancel()
	if got := (&previewRun{handover: true}).processWait(ctx); got.Round(time.Minute) != previewCheckWithin-previewCheckReadMargin {
		t.Fatalf("hand-over check waits %s", got)
	}
	if got := (&previewRun{}).processWait(ctx); got != standupBuildWait {
		t.Fatalf("Preview build waits %s", got)
	}
	mock := platform.NewMock().WithProcess(&platform.Process{ID: "process", Status: platform.ProcessStatusRunning})
	_, err := waitPreviewProcess(ctx, mock, "process", 50*time.Millisecond, nil)
	var bound *previewWaitBoundError
	if !errors.As(err, &bound) || bound.waited < 50*time.Millisecond {
		t.Fatalf("a build past the bound ended the wait with %v", err)
	}
}

// witness: internal/tools/review_build_check.go | 		waits: handOverWaits()} → 		waits: previewWaits{}}
func TestDraftCheck_RBHandOverRetry_APreviewNotShownYetIsReadAgain(t *testing.T) {
	t.Parallel()
	work := previewWork{waits: handOverWaits()}
	if work.waits.retryAt == nil {
		t.Fatal("a hand-over check has no retry clock: a preview it just imported ends the check as unavailable")
	}
	if err := work.waits.until(t.Context(), time.Now()); err != nil {
		t.Fatalf("a due retry did not come: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := work.waits.until(ctx, time.Now().Add(time.Hour)); err == nil {
		t.Fatal("a stopped check went on waiting")
	}
}
