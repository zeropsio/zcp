package tools

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
)

type withdrawnStage struct {
	*platform.Mock
	cut                       context.CancelCauseFunc
	race                      string
	asked, deleted, cancelled []string
	second                    time.Time
}

func (s *withdrawnStage) GetServiceEnv(ctx context.Context, id string) ([]platform.ServiceEnvVar, error) {
	return unreadPreviewMark{s.Mock}.GetServiceEnv(ctx, id)
}

func (s *withdrawnStage) live(id string) {
	p := reviewTestProcess(previewTestVersion, platform.ProcessStatusRunning)
	p.AppVersion.ID = id
	p.AppVersion.Status = platform.BuildStatusBuilding.Status()
	other := reviewTestProcess("next", platform.ProcessStatusRunning)
	other.ID, other.AppVersion.ID = "other", "later"
	other.AppVersion.Status = p.AppVersion.Status
	s.WithProjectProcesses([]platform.Process{p, other}).WithProcess(&p).WithProcess(&other)
}

func (s *withdrawnStage) BuildAndDeployAppVersion(_ context.Context, id, _, _ string) (*platform.Process, error) {
	s.asked = append(s.asked, id)
	s.WithServiceAppVersions("preview", []platform.AppVersionEvent{{ID: id, Status: platform.AppVersionStatusUploading.Status()}})
	s.cut(errPreviewWithdrawn)
	return nil, io.ErrUnexpectedEOF
}

func (s *withdrawnStage) DeleteAppVersion(_ context.Context, id string) error {
	s.deleted = append(s.deleted, id)
	switch s.race {
	case "PUT wins", "lost delete":
		s.live(id)
		if s.race == "lost delete" {
			return io.ErrUnexpectedEOF
		}
		return &platform.PlatformError{Code: platform.ErrAPIError, APICode: "appVersionIsBeingBuilt"}
	case "lost and absent":
		s.WithServiceAppVersions("preview", nil)
		return io.ErrUnexpectedEOF
	}
	return nil
}

func (s *withdrawnStage) CancelAppVersionBuild(ctx context.Context, id string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("unbounded cleanup")
	}
	if s.race == "two parts" && id == "version" {
		time.Sleep(time.Second)
		return nil
	}
	process := "process"
	if id == "web-version" {
		process = "web-process"
		s.second = time.Now()
	}
	s.cancelled = append(s.cancelled, id)
	p, err := s.GetProcess(ctx, process)
	if err != nil {
		return errors.New("missing test process " + process)
	}
	p.Status = platform.ProcessStatusCanceled
	s.WithProcess(p)
	return nil
}

func scopedPreview(t *testing.T, name string) checkLogDoer {
	t.Helper()
	return func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.Path != "/api/mate/preview-builds/build-1" {
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
		}
		if name == "removed" {
			return previewTestRefusal(404, `{"code":"build_not_found"}`), nil
		}
		body := hqtest.Change(t, "build.stopped")
		if name == "void" || name == "no_report" {
			body = hqtest.Change(t, "build."+name)
		}
		body = strings.NewReplacer("build-8", "build-1", "take-8", "take-1", "build-9", "build-1", "take-9", "take-1", "build-11", "build-1", "take-11", "take-1").Replace(body)
		switch name {
		case "passed", "failed", "unavailable", "unknown", "building":
			body = strings.Replace(body, "stopped", name, 1)
		case "wrong take":
			body = strings.Replace(body, "take-1", "take-2", 1)
		case "wrong build":
			body = strings.Replace(body, "build-1", "build-2", 1)
		case "unanswered":
			return nil, io.ErrUnexpectedEOF
		}
		return previewTestAnswer(body), nil
	}
}

// witness: internal/tools/review_build_run.go | r.withdraw(ctx, err) → r.withdraw(context.WithoutCancel(ctx), err)
//
//nolint:maintidx // one Stop in each state it can meet, kept together.
func TestPreviewWatch_RBStop_StopRequestsOnlyTheRunningVersion(t *testing.T) {
	t.Parallel()
	// witness: internal/tools/review_build_stop.go | for _, part := range r.parts { → for _, part := range r.parts { workers.Wait()
	// witness: internal/ops/preview_stop.go | say("outcome unknown") → return
	t.Run("parts share the minute", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			run, requests := previewRequestRun(t, nil, nil)
			stage := &withdrawnStage{Mock: requests.Mock, race: "two parts"}
			api, web := previewTestPreview(), previewTestPreview()
			web.ID, web.Name = "web", "webc7"
			previewTestServices(stage.Mock, api, web).WithServiceEnv("web", previewTestMark(7, "webstage"))
			first := reviewTestProcess(previewTestVersion, platform.ProcessStatusRunning)
			first.AppVersion.Status = platform.BuildStatusBuilding.Status()
			second := reviewTestProcess(previewTestVersion, platform.ProcessStatusRunning)
			second.ID, second.ServiceStacks[0].ID, second.AppVersion.ID = "web-process", "web", "web-version"
			second.AppVersion.Status = first.AppVersion.Status
			stage.WithProjectProcesses([]platform.Process{first, second}).WithProcess(&first).WithProcess(&second)
			run.d.client = stage
			run.report.kept = previewMarks{"apistage": "version", "webstage": "web-version"}
			b := previewTestBinding()
			b.part.Part = "webstage"
			run.parts = []previewPart{{binding: previewTestBinding(), svc: &api}, {binding: b, svc: &web}}
			var lines []string
			run.report.log = func(line string) { lines = append(lines, line) }
			ctx, cut := context.WithCancelCause(t.Context())
			cut(errPreviewWithdrawn)
			start := time.Now()
			run.d.rt.HQ.HTTP = scopedPreview(t, "stopped")
			run.withdraw(ctx, ctx.Err())
			//nolint:dupword // "process" is the word and the test process's id.
			if !stage.second.Equal(start) || time.Since(start) != time.Minute ||
				linesWith(lines, "part apistage version version: process process outcome unknown") != 1 ||
				linesWith(lines, "process process request version build cancellation") != 1 ||
				linesWith(lines, "process process observed RUNNING phase BUILDING") != 1 ||
				linesWith(lines, "process process Zerops accepted the cancellation request") != 1 {
				t.Fatalf("second at %v, elapsed %v, journal %v", stage.second, time.Since(start), lines)
			}
		})
	})
	// witness: internal/tools/review_build_stop.go | for err != nil && pauseFor(ctx, 5*time.Second) { → for false {
	// witness: internal/tools/review_build_stop.go | if view.err == nil || part.svc != nil && ops.IsServiceGone(view.err) { → if true {
	t.Run("HQ and marks recover", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			run, requests := previewRequestRun(t, nil, nil)
			stage := &withdrawnStage{Mock: requests.Mock}
			stage.live("version")
			run.d.client = stage
			run.report.kept = previewMarks{"apistage": "version"}
			svc := previewTestPreview()
			run.parts = []previewPart{{binding: previewTestBinding(), svc: &svc}}
			start := time.Now()
			run.d.rt.HQ.HTTP = checkLogDoer(func(req *http.Request) (*http.Response, error) {
				if time.Since(start) < 7*time.Second {
					return nil, io.ErrUnexpectedEOF
				}
				return scopedPreview(t, "stopped")(req)
			})
			stage.WithError("GetServiceEnv", io.ErrUnexpectedEOF)
			time.AfterFunc(17*time.Second, func() { stage.WithError("GetServiceEnv", nil) })
			ctx, cut := context.WithCancelCause(t.Context())
			cut(errPreviewWithdrawn)
			var lines []string
			run.report.log = func(line string) { lines = append(lines, line) }
			run.withdraw(ctx, ctx.Err())
			if !slices.Equal(stage.cancelled, []string{"version"}) || linesWith(lines, "HQ did not confirm") != 1 || linesWith(lines, "cannot verify preview ownership") != 1 || linesWith(lines, "unknown") != 0 {
				t.Fatalf("cancelled %v, journal %v", stage.cancelled, lines)
			}
		})
	})
	for _, door := range []string{"delivery", "whole read", "refused progress", "waiting for parts"} {
		t.Run(door, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				d := previewTestDeps(t)
				svc := previewTestPreview()
				svc.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: "previous"}
				stage := &withdrawnStage{Mock: previewTestServices(d.client.(*platform.Mock), svc).WithPushes(make(chan struct{}))}
				stage.live("version")
				d.client = stage
				state := previewTestState(t, hqtest.Change(t, "state.previewBuild.building"))
				build := &state.Mate.PreviewBuilds[0]
				build.Parts, build.Steps = build.Parts[:1], nil
				build.Parts[0].AppVersionID = "version"
				kept := previewMarks(previewKept(build.Parts))
				if door == "waiting for parts" {
					stage.WithError("ListServicesDirect", io.ErrUnexpectedEOF)
				}
				var waiting bool
				d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
					if !strings.HasSuffix(req.URL.Path, "/progress") {
						t.Errorf("unexpected request %s", req.URL.Path)
						return nil, io.ErrUnexpectedEOF
					}
					if door == "refused progress" {
						return previewTestRefusal(409, hqtest.Change(t, "take.build-ended")), nil
					}
					sent, reply := kept.answer(t, req)
					if door == "waiting for parts" {
						waiting = sent.Wait == "unavailable" && sent.RetryAt != "" && sent.Steps != nil && len(sent.Steps) == 0
					}
					return reply, nil
				})
				d.rt.HQ.HTTP = checkLogDoer(func(req *http.Request) (*http.Response, error) {
					if door != "waiting for parts" {
						if err := ops.PreviewUnheld(d.stateDir, time.Now(), func(held map[int]bool) {
							if !held[7] {
								t.Error("hold released before withdrawal")
							}
						}); err != nil {
							t.Error(err)
						}
					}
					return scopedPreview(t, "stopped")(req)
				})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				read := state.read()
				var lines []string
				o := previewObserver{read: func() hq.MateRead { return read }, mains: finishedMains(read), log: func(line string) { lines = append(lines, line) }, deps: func(context.Context) (devGitDeps, bool) { return d, true }, jobs: map[string]*previewJob{}, retry: make(chan previewRetry), done: make(chan previewDone)}
				reads := make(chan hq.MateRead, 1)
				reads <- read
				go o.run(ctx, reads, nil, nil)
				synctest.Wait()
				if door != "refused progress" {
					if door == "waiting for parts" {
						if !waiting {
							t.Fatalf("no preparation wait with empty steps: %v", lines)
						}
						stage.WithError("ListServicesDirect", nil)
					} else if linesWith(lines, "follow process") == 0 {
						t.Fatalf("no live process: %v", lines)
					}
					if door == "delivery" {
						var ok bool
						read, _, ok = patchDeliveries(ctx, read, []hq.MateDelivery{{Type: hq.DeliveryBuild, ID: build.ID, Delivery: "withdraw"}}, map[string]bool{}, hqIdentity(d.rt).ReadMateBuild)
						if !ok {
							t.Fatal("delivery did not patch the read")
						}
					} else {
						empty := previewTestState(t, "")
						read = empty.read()
					}
					reads <- read
					synctest.Wait()
					reads <- read
					synctest.Wait()
				}
				time.Sleep(5 * time.Second)
				synctest.Wait()
				//nolint:dupword // "process" is the word and the test process's id.
				if !slices.Equal(stage.cancelled, []string{"version"}) || len(stage.deleted) != 0 || linesWith(lines, "HQ confirmed withdrawal stopped") != 1 || linesWith(lines, "part apistage version version: process process observed CANCELED phase BUILDING") != 1 {
					t.Fatalf("cancelled %v, deleted %v, journal %v", stage.cancelled, stage.deleted, lines)
				}
				if err := ops.PreviewUnheld(d.stateDir, time.Now(), func(held map[int]bool) {
					if held[7] {
						t.Error("hold remains")
					}
				}); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

// witness: internal/ops/preview_stop.go | if !choice.Version.Status.Is(platform.AppVersionStatusUploading) { → if !choice.Version.Status.Is(platform.BuildStatusBuilding) {
// witness: internal/tools/review_build_run.go | part.upload = id → part.upload = previous
func TestPreviewBuild_RBCutStop_StopClosesTheUploadOrFindsItsBuild(t *testing.T) {
	t.Parallel()
	for _, race := range []string{"before PUT", "delete wins", "PUT wins", "lost delete", "lost and absent"} {
		t.Run(race, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cut := context.WithCancelCause(t.Context())
				defer cut(nil)
				kept := previewMarks{}
				var stage *withdrawnStage
				run, requests := previewRequestRun(t, kept, func(req *http.Request) (*http.Response, error) {
					if !strings.HasSuffix(req.URL.Path, "/progress") {
						t.Fatalf("unexpected request %s", req.URL.Path)
					}
					sent, reply := kept.answer(t, req)
					if race == "before PUT" && sent.Sequence == 2 {
						stage.WithServiceAppVersions("preview", []platform.AppVersionEvent{{ID: kept["apistage"], Status: platform.AppVersionStatusUploading.Status()}})
						return previewTestRefusal(409, hqtest.Change(t, "take.build-ended")), nil
					}
					return reply, nil
				})
				stage = &withdrawnStage{Mock: requests.Mock, cut: cut, race: race}
				run.d.client = stage
				run.d.rt.HQ.HTTP = scopedPreview(t, "stopped")
				var lines []string
				run.report.log = func(line string) { lines = append(lines, line) }
				b := previewTestBinding()
				_, err := run.build(ctx, []previewBinding{b}, hq.PreviewBuildFinish{TakeID: "take-1", Repos: previewFinishRepos(run.work.build), Parts: []hq.PreviewBuildPart{{PreviewPart: b.part}}})
				want := []string{kept["apistage"]}
				var cancel, asks []string
				if race == "PUT wins" || race == "lost delete" {
					cancel = want
				}
				if race != "before PUT" {
					asks = want
				}
				if err == nil || want[0] == "" || !slices.Equal(stage.asked, asks) || !slices.Equal(stage.deleted, want) || !slices.Equal(stage.cancelled, cancel) || race == "lost and absent" && linesWith(lines, "deletion unconfirmed") == 0 {
					t.Fatalf("asked %v, deleted %v, cancelled %v, kept %v: %v %v", stage.asked, stage.deleted, stage.cancelled, kept, err, lines)
				}
			})
		})
	}
}

// witness: internal/tools/review_build_stop.go | end.TakeID != p.last.TakeID → end.TakeID == p.last.TakeID
// witness: internal/tools/review_build_stop.go | end.Reason == previewNoReport → end.Reason != previewNoReport
// witness: internal/tools/review_build_stop.go | if svc := view.of(b.part); svc != nil { → if svc := view.of(b.part); svc != nil && view.err == nil {
func TestPreviewBuild_RBScope_OnlyHQCanWithdrawThisTake(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"passed", "failed", "unavailable", "building", "unknown", "shutdown", "wrong build", "wrong take", "unanswered", "removed", "reused", "deploying", "no_report", "void", "other mark", "own mark"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				run, requests := previewRequestRun(t, nil, nil)
				stage := &withdrawnStage{Mock: requests.Mock}
				stage.live("version")
				run.d.client = stage
				run.d.rt.HQ.HTTP = scopedPreview(t, name)
				run.report.kept = previewMarks{"apistage": "version"}
				svc := previewTestPreview()
				switch name {
				case "other mark":
					previewTestServices(stage.Mock, svc, runsTestService("webc15", 3000, "web"))
				case "own mark":
					stage.WithError("GetServiceEnv", io.ErrUnexpectedEOF)
				}
				if name == "reused" {
					svc.ID = "gone"
				}
				if name == "deploying" {
					p := reviewTestProcess(previewTestVersion, platform.ProcessStatusRunning)
					p.AppVersion.Status = platform.BuildStatusDeploying.Status()
					stage.WithProcess(&p)
				}
				run.parts = []previewPart{{binding: previewTestBinding(), svc: &svc}}
				if name == "other mark" {
					run.parts[0].svc = nil
				}
				var lines []string
				run.report.log = func(line string) { lines = append(lines, line) }
				ctx, cut := context.WithCancelCause(t.Context())
				if name == "shutdown" {
					cut(nil)
				} else {
					cut(errPreviewWithdrawn)
				}
				run.withdraw(ctx, ctx.Err())
				want := name == "no_report" || name == "void" || name == "other mark"
				if (len(stage.cancelled) > 0) != want || len(stage.deleted) > 0 || !want && linesWith(lines, "accepted the cancellation") != 0 || name == "deploying" && linesWith(lines, "no cancellation available") != 1 {
					t.Fatalf("cancelled %v, deleted %v, journal %v", stage.cancelled, stage.deleted, lines)
				}
			})
		})
	}
}
