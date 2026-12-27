package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/workflow"
)

// zeropsFailingStage fails its first fail builds with Zerops' own error, as
// process aAbq9MQ7RCWU40euiB3nPw ended on 2026-12-26: the build never started.
type zeropsFailingStage struct {
	*previewPublicStage
	fail, asked int
	at          []time.Time
}

func (s *zeropsFailingStage) BuildAndDeployAppVersion(ctx context.Context, id, setup, yaml string) (*platform.Process, error) {
	s.asked++
	s.at = append(s.at, time.Now())
	if s.asked > s.fail {
		return s.previewPublicStage.BuildAndDeployAppVersion(ctx, id, setup, yaml)
	}
	process := reviewTestProcess(previewTestVersion, platform.ProcessStatusFailed)
	process.ID, process.ErrorCode, process.AppVersion.ID = fmt.Sprintf("proc-%d", s.asked), "500", id
	versions := []platform.AppVersionEvent{{ID: id, Name: previewTestVersion, ServiceStackID: s.service.ID, Status: platform.BuildStatusWaitingToBuild.Status()}}
	s.WithProcess(&process).WithProjectProcesses([]platform.Process{process}).
		WithServiceAppVersions(s.service.ID, versions).WithAppVersionEvents(versions)
	return &process, nil
}

// witness: internal/tools/review_build.go | (seen == seenAbsent || seen == seenUnbuilt) → seen == seenAbsent
// witness: internal/tools/review_build.go | if id := ops.ZeropsFailedVersion(processes, v.ID); id != "" → if id := ops.ZeropsFailedVersion(nil, v.ID); id != ""
// witness: internal/tools/review_build_run.go | case found.seen == seenUnbuilt: → case false:
// witness: internal/tools/review_build_run.go | lead := zeropsFailedBuild → lead := ""
func TestPreviewBuild_RBZeropsFailed_IsBuiltAgainAndNeverPutOnTheChange(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		fail    int
		outcome hq.PreviewBuildState
		builds  int
	}{
		{"once", 1, hq.PreviewBuildPassed, 2},
		{"every time", 100, hq.PreviewBuildUnavailable, 1 + len(previewRetryWaits)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				d := previewTestDeps(t)
				service := previewTestPreview()
				service.Ports = nil
				stage := &zeropsFailingStage{previewPublicStage: &previewPublicStage{Mock: d.client.(*platform.Mock), service: service}, fail: tc.fail}
				previewTestServices(stage.Mock, service)
				d.client = stage
				var finish hq.PreviewBuildFinish
				hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
					if strings.HasSuffix(req.URL.Path, "/progress") {
						_, reply := previewAnswerProgress(t, req)
						return reply, nil
					}
					if err := json.NewDecoder(req.Body).Decode(&finish); err != nil {
						return nil, fmt.Errorf("decode Preview finish: %w", err)
					}
					if finish.Outcome == hq.PreviewBuildUnavailable {
						return previewTestAnswer(recordedReceipt(t, "finish.unavailable")), nil
					}
					return previewTestAnswer(recordedReceipt(t, "finish.passed")), nil
				})
				report := previewReport{hq: hqc, buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"},
					waits: &previewWaits{retryAt: func(context.Context, time.Time) (<-chan struct{}, error) { return rung(), nil }}}
				run := previewTestRun(t, d, &report, reviewTestSource{yaml: "zerops: [{setup: api}]"})
				binding := previewTestBinding()
				result := hq.PreviewBuildFinish{TakeID: "take-1", Repos: []hq.FinishRepo{{Repo: "code", Head: hqtest.PreviewHead}},
					Parts: []hq.PreviewBuildPart{{PreviewPart: binding.part, Outcome: previewNotRun}}}
				runErr := run.run(t.Context(), []previewBinding{binding}, &result)
				if _, err := report.complete(t.Context(), result, runErr); err != nil {
					t.Fatal(err)
				}
				if finish.Outcome != tc.outcome || stage.asked != tc.builds {
					t.Fatalf("%d builds ended %q (%s), want %d ending %q", stage.asked, finish.Outcome, finish.Reason, tc.builds, tc.outcome)
				}
				if want := fmt.Sprintf("Zerops itself failed the build, not the change: apistage (Zerops process proc-%d)", tc.builds); tc.outcome == hq.PreviewBuildUnavailable && finish.Reason != want {
					t.Errorf("the build ended with %q, want %q", finish.Reason, want)
				}
			})
		})
	}
}

// witness: internal/tools/standup_pooled.go | if try == len(zeropsFailedWaits) || !rows.failedByZerops(s.host) { → if true {
// witness: internal/tools/standup_pooled.go | zeropsFailed = err == nil && process != nil && ops.ZeropsFailed(*process) → zeropsFailed = err == nil && process != nil
func TestStandupBuild_ZFRetry_IsMadeAgainThreeTimes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		code  string
		waits []time.Duration
		cause string
	}{
		{"Zerops' own error", "500", []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute}, "Zerops itself failed the build, not the code."},
		{"the code's error", "commandExec", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				commit := strings.Repeat("c", 40)
				stage := runsTestService("apistage", 3000, "v-old")
				stage.ProjectID = "project"
				client := &standupFailingBuilds{Mock: platform.NewMock().WithProject(&platform.Project{ID: "project"}).
					WithServices([]platform.ServiceStack{stage}).WithService(&stage), service: stage.ID, code: tc.code}
				stateDir := t.TempDir()
				if err := workflow.WriteServiceMeta(stateDir, runsTestPair("api", "apipool", "apistage")); err != nil {
					t.Fatal(err)
				}
				d := standupDeps{batch: batchDeployer{client: client, projectID: "project", stateDir: stateDir},
					source: reviewTestSource{yaml: "zerops: [{setup: api}]", repository: "app/api"}}
				pair := &standupPair{repository: "app/api", pair: workflow.MateTierPair{RepoName: "api", Dev: workflow.MateTierRuntime{Hostname: "apipool"}}}
				service := pooledService{pair: pair, host: "apistage", kind: mate.RowStage, setup: "api"}
				rows := newStandupVerdictRows(newStandupStatus(filepath.Join(t.TempDir(), "status.json")), []pooledService{service})
				d.commitDeployOne(t.Context(), pair, service, &stage, commit, rows, newStandupProgress(nil))
				var waits []time.Duration
				for i := 1; i < len(client.at); i++ {
					waits = append(waits, client.at[i].Sub(client.at[i-1]).Round(10*time.Second))
				}
				if len(client.at) == 0 || !slices.Equal(waits, tc.waits) {
					t.Fatalf("%d builds asked with waits %v, want waits %v", len(client.at), waits, tc.waits)
				}
				row := ops.StandupRowOf(rows.inputs["apistage"])
				if row.State != mate.RowFailed || row.ProcessID != fmt.Sprintf("proc-%d", len(client.at)) || (tc.cause != "" && row.Cause != tc.cause) {
					t.Errorf("the row ended %+v, want failed with %q", row, tc.cause)
				}
			})
		})
	}
}

// standupFailingBuilds fails every build of service with code.
type standupFailingBuilds struct {
	*platform.Mock
	service, code string
	at            []time.Time
}

func (s *standupFailingBuilds) BuildAndDeployAppVersion(_ context.Context, id, _, _ string) (*platform.Process, error) {
	s.at = append(s.at, time.Now())
	process := &platform.Process{ID: fmt.Sprintf("proc-%d", len(s.at)), ActionName: "stack.build", Status: platform.ProcessStatusFailed, ErrorCode: s.code,
		ServiceStacks: []platform.ServiceStackRef{{ID: s.service}}, AppVersion: &platform.ProcessAppVersion{ID: id}}
	s.WithProcess(process).WithServiceAppVersions(s.service, []platform.AppVersionEvent{{ID: id, ServiceStackID: s.service, Status: platform.BuildStatusBuildFailed.Status()}})
	return process, nil
}

// witness: internal/tools/preview_pass.go | errors.Is(err, ops.ErrZeropsFailed) → false
// witness: internal/tools/preview_pass.go | ops.ZeropsFailed(*ended) → false
func TestPreviewPass_ZFMain_MainsBuildIsAskedAgain(t *testing.T) {
	t.Parallel()
	for code, again := range map[string]bool{"500": true, "commandExec": false} {
		mock := platform.NewMock().WithProcess(&platform.Process{ID: "build", ActionName: "stack.build", Status: platform.ProcessStatusFailed, ErrorCode: code})
		err := mainStage{svc: &platform.ServiceStack{ID: "s", Name: "apistage"}}.follow(t.Context(), devGitDeps{client: mock}, "build")
		if err == nil || unanswered(err) != again {
			t.Errorf("a build of main ended with %q: asked again %t, want %t (%v)", code, unanswered(err), again, err)
		}
	}
}

// witness: internal/tools/preview_pass.go | case found.seen == seenUnbuilt, found.outrun: → case found.outrun:
func TestPreviewPass_ZFMainwaits_MainStillWaitsToBeDeployed(t *testing.T) {
	t.Parallel()
	main := strings.Repeat("c", 40)
	svc := runsTestService("apistage", 3000, "v-old")
	svc.ProjectID = "project"
	versions := []platform.AppVersionEvent{
		{ID: "v-main", ServiceStackID: svc.ID, Status: platform.BuildStatusWaitingToBuild.Status(), Name: ops.AppVersionName(main)},
		{ID: "v-old", ServiceStackID: svc.ID, Status: platform.AppVersionStatusActive.Status(), Name: ops.AppVersionName(strings.Repeat("b", 40))},
	}
	mock := platform.NewMock().WithServices([]platform.ServiceStack{svc}).WithService(&svc).WithServiceAppVersions(svc.ID, versions).WithAppVersionEvents(versions).
		WithProjectProcesses([]platform.Process{{ID: "build", ActionName: "stack.build", Status: platform.ProcessStatusFailed, ErrorCode: "500",
			ServiceStacks: []platform.ServiceStackRef{{ID: svc.ID}}, AppVersion: &platform.ProcessAppVersion{ID: "v-main", Name: ops.AppVersionName(main)}}})
	stage := mainStage{svc: &svc, setup: "api", repo: "api", main: main}
	at, err := stage.look(t.Context(), devGitDeps{client: mock})
	if err != nil || at.seen != mainOther {
		t.Fatalf("main's version Zerops failed reads %v, %v; want it still to be deployed", at.seen, err)
	}
}
