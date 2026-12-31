package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/devsup"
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

func (s *zeropsFailingStage) CreateAppVersion(ctx context.Context, service, name string) (string, error) {
	id, err := s.Mock.CreateAppVersion(ctx, service, name)
	return fmt.Sprintf("%s-%d", id, s.asked), err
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

// witness: internal/tools/review_build.go | state == partUnread && seen == seenUnbuilt: → state == partBuilding && seen == seenUnbuilt:
// witness: internal/ops/preview_version.go | if id := ZeropsFailedVersion(matching, v.ID); id != "" → if id := ZeropsFailedVersion(nil, v.ID); id != ""
// witness: internal/tools/review_build_run.go | case found.seen == seenUnbuilt: → case false:
// witness: internal/tools/review_build_run.go | r.replacements++ → r.replacements = 1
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
		{"last replacement passes", 8, hq.PreviewBuildPassed, 9},
		{"every time", 10, hq.PreviewBuildUnavailable, 9},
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
				kept := previewMarks{}
				hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
					if strings.HasSuffix(req.URL.Path, "/progress") {
						_, reply := kept.answer(t, req)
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
					waits: &previewWaits{retryAt: ringAt}}
				run := previewTestRun(t, d, &report, reviewTestSource{yaml: "zerops: [{setup: api}]"})
				binding := previewTestBinding()
				result := hq.PreviewBuildFinish{TakeID: "take-1", Repos: []hq.FinishRepo{{Repo: "code", Head: hqtest.PreviewHead}},
					Parts: []hq.PreviewBuildPart{{PreviewPart: binding.part, Outcome: previewNotRun}}}
				runErr := run.run(t.Context(), []previewBinding{binding}, &result)
				if _, err := report.complete(t.Context(), result, runErr); err != nil {
					t.Fatal(err)
				}
				for i := 1; i < len(stage.at); i++ {
					if i > 8 || stage.at[i].Sub(stage.at[i-1]) != previewRetryWaits[i-1] {
						t.Fatalf("replacement times %v", stage.at)
					}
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

//nolint:maintidx // one run through every try and its waits
func TestStandupBuild_ZFRetry_IsMadeAgainThreeTimes(t *testing.T) {
	t.Parallel()
	const cause = "Zerops itself failed the build, not the code."
	run := func(t *testing.T, client *standupFailingBuilds, want []time.Duration) mate.StandupRow {
		t.Helper()
		var row mate.StandupRow
		synctest.Test(t, func(t *testing.T) {
			commit := strings.Repeat("c", 40)
			stage := runsTestService("apistage", 3000, "v-old")
			stage.ProjectID = "project"
			client.service = stage.ID
			client.Mock = platform.NewMock().WithProject(&platform.Project{ID: "project"}).
				WithServices([]platform.ServiceStack{stage}).WithService(&stage).WithPushes(make(chan struct{}))
			if client.before != nil {
				client.before(client.Mock)
			}
			if client.duringWait != nil {
				time.AfterFunc(5*time.Second, func() { client.duringWait(client.Mock) })
			}
			stateDir := t.TempDir()
			if err := workflow.WriteServiceMeta(stateDir, runsTestPair("api", "apipool", "apistage")); err != nil {
				t.Fatal(err)
			}
			d := standupDeps{batch: batchDeployer{client: client, projectID: "project", stateDir: stateDir},
				source: reviewTestSource{yaml: "zerops: [{setup: api}]", repository: "app/api"}}
			pair := &standupPair{repository: "app/api", pair: workflow.MateTierPair{RepoName: "api", Dev: workflow.MateTierRuntime{Hostname: "apipool"}}}
			service := pooledService{pair: pair, host: "apistage", kind: mate.RowStage, setup: "api"}
			rows := newStandupVerdictRows(newStandupStatus(filepath.Join(t.TempDir(), "status.json")), []pooledService{service})
			end := d.commitDeployOne(t.Context(), pair, service, &stage, commit, nil, rows, newStandupProgress(nil))
			var waits []time.Duration
			for i := 1; i < len(client.at); i++ {
				waits = append(waits, client.at[i].Sub(client.at[i-1]).Round(10*time.Second))
			}
			if !slices.Equal(waits, want) {
				t.Fatalf("%d builds asked with waits %v, want waits %v", len(client.at), waits, want)
			}
			row = ops.StandupRowOf(rows.inputs["apistage"])
			if len(client.at) > 0 && row.State == mate.RowFailed && end.outcome != buildAsked {
				t.Errorf("the report lost the request for %s", row.ProcessID)
			}
		})
		return row
	}

	newer := strings.Repeat("d", 40)
	other := func(mock *platform.Mock, status string) {
		build := platform.Process{ID: "other", ActionName: "stack.build", Status: status, ServiceStacks: []platform.ServiceStackRef{{ID: "apistage-id"}},
			AppVersion: &platform.ProcessAppVersion{ID: "v-new", Name: ops.AppVersionName(newer)}}
		mock.WithProcess(&build).WithProjectProcesses([]platform.Process{build})
	}
	goLive := func(mock *platform.Mock) {
		stage := runsTestService("apistage", 3000, "v-new")
		stage.ProjectID = "project"
		name := ops.AppVersionName(newer)
		stage.ActiveAppVersion.Name = &name
		mock.WithService(&stage).WithServices([]platform.ServiceStack{stage})
	}
	keepsNewer := func(t *testing.T, client *standupFailingBuilds, builds int) {
		t.Helper()
		row := run(t, client, nil)
		if len(client.at) != builds {
			t.Errorf("%d builds asked, want %d", len(client.at), builds)
		}
		if row.State != mate.RowDone || row.AppVersionID != "v-new" || row.Commit != newer || row.ProcessID != "" {
			t.Errorf("the row ended %+v, want the newer version without the failed process", row)
		}
	}

	// witness: internal/ops/process.go | ZeropsFailed: ZeropsFailed(*p), → ZeropsFailed: false,
	t.Run("Zerops' own error", func(t *testing.T) {
		t.Parallel()
		row := run(t, &standupFailingBuilds{code: "500", loseSecondRead: true}, []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute})
		if row.State != mate.RowFailed || row.ProcessID != "proc-4" || row.Cause != cause {
			t.Errorf("the row ended %+v, want Zerops' failure on the fourth build", row)
		}
	})

	// witness: internal/tools/standup_pooled.go | res.ProcessID != "" && process.ZeropsFailed → res.ProcessID != "" && ops.ProcessOutcomeOf(process.Status) == ops.ProcessFailed
	t.Run("the code's error", func(t *testing.T) {
		t.Parallel()
		row := run(t, &standupFailingBuilds{code: "commandExec"}, nil)
		if row.State != mate.RowFailed || row.ProcessID != "proc-1" || row.Cause == cause {
			t.Errorf("the row ended %+v, want the code's failure on the first build", row)
		}
	})

	// witness: internal/ops/commit_deploy.go | if now == "" || now == *req.Over { → if now != "" || now == *req.Over {
	t.Run("a newer version goes live during the wait", func(t *testing.T) {
		t.Parallel()
		keepsNewer(t, &standupFailingBuilds{code: "500", duringWait: goLive}, 1)
	})

	// witness: internal/ops/commit_deploy.go | if now == "" || now == *req.Over { → if now != "" || now == *req.Over {
	t.Run("a newer version is still building when the wait ends", func(t *testing.T) {
		t.Parallel()
		keepsNewer(t, &standupFailingBuilds{code: "500", duringWait: func(mock *platform.Mock) {
			other(mock, platform.ProcessStatusRunning)
			time.AfterFunc(30*time.Second, func() {
				goLive(mock)
				other(mock, platform.ProcessStatusFinished)
			})
		}}, 1)
	})

	// witness: internal/tools/standup_pooled.go | req.Over = &over → _ = over
	t.Run("a newer version goes live while the first build waits for it", func(t *testing.T) {
		t.Parallel()
		keepsNewer(t, &standupFailingBuilds{code: "500", before: func(mock *platform.Mock) { other(mock, platform.ProcessStatusRunning) }, duringWait: func(mock *platform.Mock) {
			goLive(mock)
			other(mock, platform.ProcessStatusFinished)
		}}, 0)
	})

	// witness: internal/ops/commit_deploy.go | if err := r.uploaded(ctx, req, name, settled); err != nil { → if err := ctx.Err(); err != nil {
	t.Run("a newer version goes live during the upload", func(t *testing.T) {
		t.Parallel()
		client := &standupFailingBuilds{code: "500", duringUpload: goLive}
		keepsNewer(t, client, 0)
		if got := client.CallCounts["DeleteAppVersion"]; got != 1 {
			t.Errorf("%d uploaded versions deleted, want the one never built", got)
		}
	})

	// witness: internal/ops/commit_deploy.go | decision != flightNone { → decision == flightJoin {
	t.Run("a newer version starts building during the upload", func(t *testing.T) {
		t.Parallel()
		keepsNewer(t, &standupFailingBuilds{code: "500", duringUpload: func(mock *platform.Mock) {
			other(mock, platform.ProcessStatusRunning)
			time.AfterFunc(30*time.Second, func() {
				goLive(mock)
				other(mock, platform.ProcessStatusFinished)
			})
		}}, 0)
	})

	// witness: internal/tools/standup_pooled.go | case end.unasked: → case false:
	t.Run("the service cannot be read for a while", func(t *testing.T) {
		t.Parallel()
		row := run(t, &standupFailingBuilds{code: "500", duringWait: func(mock *platform.Mock) {
			mock.WithError("GetService", context.DeadlineExceeded)
			time.AfterFunc(30*time.Second, func() { mock.WithError("GetService", nil) })
		}}, []time.Duration{40 * time.Second, time.Minute, 5 * time.Minute})
		if row.State != mate.RowFailed || row.ProcessID != "proc-4" || row.Cause != cause {
			t.Errorf("the row ended %+v, want Zerops' failure on the fourth build", row)
		}
	})

	// witness: internal/tools/standup_pooled.go | next, unasked = unasked, unasked+1 → next, unasked = repeated, unasked+1
	t.Run("the service cannot be read for four minutes", func(t *testing.T) {
		t.Parallel()
		row := run(t, &standupFailingBuilds{code: "500", duringWait: func(mock *platform.Mock) {
			mock.WithError("GetService", context.DeadlineExceeded)
			time.AfterFunc(4*time.Minute, func() { mock.WithError("GetService", nil) })
		}}, []time.Duration{440 * time.Second, time.Minute, 5 * time.Minute})
		if row.State != mate.RowFailed || row.ProcessID != "proc-4" || row.Cause != cause {
			t.Errorf("the row ended %+v, want Zerops' failure on the fourth build", row)
		}
	})

	// witness: internal/tools/standup_pooled.go | end = previous → end.started = previous.started
	// witness: internal/tools/standup_pooled.go | !res.BuildRequested && platform.ClassOf(err) == platform.ClassUnreachable: → false:
	t.Run("the service cannot be read after the wait", func(t *testing.T) {
		t.Parallel()
		row := run(t, &standupFailingBuilds{code: "500", duringWait: func(mock *platform.Mock) {
			mock.WithError("GetService", context.DeadlineExceeded)
		}}, nil)
		if row.State != mate.RowFailed || row.ProcessID != "proc-1" || row.Cause != cause {
			t.Errorf("the row ended %+v, want Zerops' failure on the first build", row)
		}
	})
}

// waitedBuild is another build that is live when the stand-up asks and has
// ended, its version running, once it is waited for.
type waitedBuild struct {
	*standupFailingBuilds
	live platform.ServiceStack
}

func (w *waitedBuild) GetProcess(ctx context.Context, id string) (*platform.Process, error) {
	if id == "other" {
		w.WithService(&w.live).WithServices([]platform.ServiceStack{w.live})
	}
	return w.standupFailingBuilds.GetProcess(ctx, id)
}

// The first fetch of history loses its connection. The lab's HTTP requests
// run on its own clock outside the stand-up's simulated wait.
type cutHistory struct {
	hq.Doer
	run  chan func(context.Context)
	done chan struct{}
	cut  bool
}

func (c *cutHistory) RunGit(_ context.Context, dir string, env []string, stdin io.Reader, args []string) (stdout, stderr []byte, err error) {
	if !c.cut && args[0] == "fetch" && !slices.Contains(args, "--depth=1") {
		c.cut = true
		return nil, []byte("fatal: RPC failed"), checkLogGitExitError(128)
	}
	c.run <- func(ctx context.Context) {
		stdout, stderr, err = (previewLabHQ{lab: c.Doer}).RunGit(ctx, dir, env, stdin, args)
		c.done <- struct{}{}
	}
	<-c.done
	return stdout, stderr, err
}

// witness: internal/tools/standup_pooled.go | return buildEnd{outcome: buildOvertaken} → return buildEnd{outcome: buildAsked}
// witness: internal/tools/standup_pooled.go | return err == nil && is → return err == nil && !is
// witness: internal/tools/standup_pooled.go | if history() != nil { → if history() == nil {
// witness: internal/tools/standup_pooled.go | return d.askHQ(ctx, progress, sp.repository → return (standupDeps{hqWait: -1}).askHQ(ctx, progress, sp.repository
// witness: internal/tools/standup_report.go | case buildOvertaken: → case buildFailedBeforeRequest:
func TestStandupBuild_ZFOvertaken_TheSummaryNamesTheVersionThatStands(t *testing.T) {
	t.Parallel()
	lab := newNewPartLab(t, true)
	lab.leaseBranch("add-site")
	if err := lab.plan(); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, path := range []string{"zerops.yaml", devsup.DeclarationPath} {
		files[path] = lab.fileAt("app", "refs/heads/add-site", path) + "\n"
	}
	before := lab.refHead("app", "refs/heads/main")
	lab.hq.landAs("app", "Ada", "ada@example.invalid", "Add the site", files)
	main, newer := lab.refHead("app", "refs/heads/main"), strings.Repeat("d", 40)
	id := lab.birth.d.identity()
	read := id.ReadMate(hq.MatePartRepos)
	id.State = answerStateSource{read: func() hq.MateRead { return read }}
	for _, tc := range []struct {
		name, commit, says string
		builds             int
	}{
		{"an older commit is replaced", before, " zcp asked Zerops to build sitestage at " + shortCommit(main) + ".", 1},
		{"a newer commit is kept", newer, " sitepool's part read app-1/app's main at " + shortCommit(main) + ". sitepool was already built." +
			" sitestage keeps the version at " + shortCommit(newer) + " that went live during the stand-up.", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pool, empty, live := builtService("sitepool"), builtService("sitestage"), builtService("sitestage")
			empty.ActiveAppVersion, empty.ID, live.ID = nil, "sitestage-id", "sitestage-id"
			empty.ProjectID, live.ProjectID = "project", "project"
			name := ops.AppVersionName(tc.commit)
			live.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: "v-other", Name: &name}
			build := platform.Process{ID: "other", ActionName: "stack.build", Status: platform.ProcessStatusFinished, ServiceStacks: []platform.ServiceStackRef{{ID: empty.ID}},
				AppVersion: &platform.ProcessAppVersion{ID: "v-other", Name: name}}
			running := build
			running.Status = platform.ProcessStatusRunning
			client := &waitedBuild{live: live, standupFailingBuilds: &standupFailingBuilds{code: "commandExec", service: empty.ID,
				Mock: platform.NewMock().WithServices([]platform.ServiceStack{pool, empty}).WithService(&empty).WithProcess(&build).WithProjectProcesses([]platform.Process{running})}}
			d := standupDeps{batch: batchDeployer{client: client, projectID: "project", stateDir: t.TempDir()},
				readBearer: func(context.Context, string) (string, error) { return "bearer", nil },
				source:     reviewTestSource{yaml: "zerops: [{setup: site}]", repository: "app-1/app"}}
			pair := standupSource{appID: labApp}.pair(workflow.MateTierPair{DevPool: true, RepoName: "app", Dev: workflow.MateTierRuntime{Hostname: "sitepool", Setup: "sitepool"},
				Stages: []workflow.MateTierRuntime{{Hostname: "sitestage", Setup: "site"}}})
			rows := newStandupVerdictRows(newStandupStatus(filepath.Join(t.TempDir(), "status.json")), pooledServices([]*standupPair{pair}))
			git := &cutHistory{Doer: lab.hq.client(), run: make(chan func(context.Context)), done: make(chan struct{})}
			hqc, err := hq.Open(git, id)
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				for run := range git.run {
					run(t.Context())
				}
			}()
			defer close(git.run)
			var out pooledOutcome
			synctest.Test(t, func(t *testing.T) {
				out = d.buildPooled(t.Context(), hqc, []*standupPair{pair}, nil, rows, newStandupProgress(nil))
			})
			if message := standupPooledMessage(out); !strings.HasSuffix(message, tc.says) || len(client.at) != tc.builds {
				t.Errorf("%d builds, %q; want %d and %q", len(client.at), message, tc.builds, tc.says)
			}
		})
	}
}

// standupFailingBuilds fails every build of service with code.
type standupFailingBuilds struct {
	*platform.Mock
	service, code  string
	at             []time.Time
	before         func(*platform.Mock)
	duringWait     func(*platform.Mock)
	duringUpload   func(*platform.Mock)
	loseSecondRead bool
	processReads   int
}

func (s *standupFailingBuilds) GetProcess(ctx context.Context, id string) (*platform.Process, error) {
	if s.loseSecondRead && id == "proc-1" {
		s.processReads++
		if s.processReads == 2 {
			return nil, context.DeadlineExceeded
		}
	}
	return s.Mock.GetProcess(ctx, id)
}

func (s *standupFailingBuilds) UploadAppVersion(ctx context.Context, id string, archive io.Reader) error {
	if s.duringUpload != nil {
		s.duringUpload(s.Mock)
	}
	return s.Mock.UploadAppVersion(ctx, id, archive)
}

func (s *standupFailingBuilds) BuildAndDeployAppVersion(_ context.Context, id, _, _ string) (*platform.Process, error) {
	s.at = append(s.at, time.Now())
	process := &platform.Process{ID: fmt.Sprintf("proc-%d", len(s.at)), ActionName: "stack.build", Status: platform.ProcessStatusFailed, ErrorCode: s.code,
		ServiceStacks: []platform.ServiceStackRef{{ID: s.service}}, AppVersion: &platform.ProcessAppVersion{ID: id}}
	s.WithProcess(process).WithServiceAppVersions(s.service, []platform.AppVersionEvent{{ID: id, ServiceStackID: s.service, Status: platform.BuildStatusBuildFailed.Status()}})
	return process, nil
}

// witness: internal/tools/preview_pass.go | errors.Is(err, ops.ErrZeropsFailed) || → false ||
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
