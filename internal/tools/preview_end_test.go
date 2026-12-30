package tools

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/zeropsio/zcp/internal/runtime"
)

// witness: internal/tools/review_build_run.go | if result.Outcome == hq.PreviewBuildPassed { → if false {
// witness: internal/tools/review_build_run.go | if result.Outcome == hq.PreviewBuildPassed { → if result.Outcome != "" {
func TestPreviewFinish_RBEndRefused_AnEndHQRefusesNeverTurnsFailed(t *testing.T) {
	t.Parallel()
	for sent, want := range map[hq.PreviewBuildState]hq.PreviewBuildState{
		hq.PreviewBuildPassed:      hq.PreviewBuildUnavailable,
		hq.PreviewBuildFailed:      hq.PreviewBuildFailed,
		hq.PreviewBuildUnavailable: hq.PreviewBuildUnavailable,
	} {
		t.Run(string(sent), func(t *testing.T) {
			t.Parallel()
			var ends []hq.PreviewBuildFinish
			hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				var end hq.PreviewBuildFinish
				if err := json.NewDecoder(req.Body).Decode(&end); err != nil {
					return nil, err
				}
				ends = append(ends, end)
				if len(ends) == 1 {
					return previewTestRefusal(http.StatusBadRequest, `{"code":"invalid"}`), nil
				}
				if end.Outcome == hq.PreviewBuildFailed {
					return previewTestAnswer(hqtest.Change(t, "finish.failed")), nil
				}
				return previewTestAnswer(recordedReceipt(t, "finish.unavailable")), nil
			})
			part := hq.PreviewBuildPart{PreviewPart: previewTestBinding().part, Outcome: previewOK, AppVersionID: "version"}
			if sent == hq.PreviewBuildFailed {
				part.Outcome, part.Phase, part.Reason = reviewOutcomeFailed, reviewPhaseBuild, "a reason HQ refuses"
			}
			if sent == hq.PreviewBuildUnavailable {
				part.Outcome = previewNotRun
			}
			report := previewReport{hq: hqc, buildID: "build-1", waits: &previewWaits{}}

			settled, err := report.complete(t.Context(), hq.PreviewBuildFinish{TakeID: "take-1", Outcome: sent, Parts: []hq.PreviewBuildPart{part},
				Repos: []hq.FinishRepo{{Repo: "code", Head: hqtest.PreviewHead, BuiltTree: reviewTestTree}}}, nil)

			if err != nil || settled.Outcome != want || len(ends) != 2 {
				t.Fatalf("a refused %s end settled %+v after %d ends, %v; want %s after 2", sent, settled, len(ends), err, want)
			}
			last := ends[1]
			if last.Outcome != want || last.Reason == "" || last.Repos[0].BuiltTree != "" || last.Parts[0].Reason != "" || last.Parts[0].Phase != part.Phase {
				t.Errorf("the second end = %+v, want %s with its own reason and no evidence", last, want)
			}
		})
	}
}

// treesServed is a repository whose tree is read only after its refusals.
type treesServed struct {
	ops.DeploySource
	refusals *[]error
}

func (s treesServed) Open(ctx context.Context, repository, commit string) (ops.CommitSource, error) {
	if left := *s.refusals; len(left) != 0 {
		*s.refusals = left[1:]
		return ops.CommitSource{}, left[0]
	}
	return s.DeploySource.Open(ctx, repository, commit)
}

// witness: internal/tools/review_build_run.go | case errors.As(err, &treeConflict): → case false:
// witness: internal/tools/review_build_run.go | case platform.ClassOf(err) == platform.ClassRefused: → case false:
// witness: internal/tools/review_build_run.go | if err != nil && ctx.Err() == nil { → if false {
func TestPreviewFinish_RBTreeAgain_ATreeHQDidNotGiveIsReadAgain(t *testing.T) {
	t.Parallel()
	away := &ops.PreviewFetchError{Err: errors.New("the remote end hung up")}
	for _, tc := range []struct {
		name     string
		refusals []error
		want     hq.PreviewBuildState
		reason   string
		waits    int
	}{
		{"HQ away for eleven reads", slices.Repeat([]error{away}, 11), hq.PreviewBuildPassed, "", 11},
		{"the change conflicts with main", []error{&ops.MergeConflictError{Paths: []string{"zerops.yaml"}}}, hq.PreviewBuildUnavailable, "merge conflict: zerops.yaml", 0},
		{"another history", []error{&ops.UnrelatedHistoryError{Main: "main", Head: "head"}}, hq.PreviewBuildUnavailable, "HQ refused the built tree of code", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var journal []string
			var waits []time.Duration
			report := previewReport{buildID: "build-1", seen: time.Now(), log: func(line string) { journal = append(journal, line) },
				waits: &previewWaits{retryAt: func(_ context.Context, at time.Time) (<-chan struct{}, error) {
					waits = append(waits, time.Until(at).Round(time.Second))
					return rung(), nil
				}}}
			sources := previewSources{app: "app", merged: map[string]ops.DeploySource{"code": treesServed{reviewTestSource{yaml: "zerops: []"}, &tc.refusals}}}
			end := hq.PreviewBuildFinish{Outcome: hq.PreviewBuildPassed, Repos: []hq.FinishRepo{{Repo: "code", Head: hqtest.PreviewHead}}}

			err := report.fillTrees(t.Context(), sources, nil, &end)

			if err != nil || end.Outcome != tc.want || (end.Outcome == hq.PreviewBuildPassed) != (end.Repos[0].BuiltTree == reviewTestTree) || !strings.HasPrefix(end.Reason, tc.reason) {
				t.Errorf("end = %+v, %v; want %s with the reason %q", end, err, tc.want, tc.reason)
			}
			want := make([]time.Duration, 0, tc.waits)
			for i := range tc.waits {
				want = append(want, previewRetryWaits[min(i, len(previewRetryWaits)-1)])
			}
			if tc.want == hq.PreviewBuildUnavailable {
				if len(journal) != 1 || !strings.Contains(journal[0], "read the built tree of code") {
					t.Errorf("want the terminal cause in the journal, got %q", journal)
				}
				journal = nil
			}
			if !slices.Equal(waits, want) || len(journal) != tc.waits {
				t.Errorf("read again after %v, journal %q; want waits %v, each with its cause", waits, journal, want)
			}
			for _, line := range journal {
				if !strings.Contains(line, "read the built tree of code: the remote end hung up") {
					t.Errorf("journal line %q names no cause", line)
				}
			}
		})
	}
}

// witness: internal/tools/review_build_run.go | time.Since(cmp.Or(p.heard, p.seen)) >= previewSilenceEnds → false
// witness: internal/tools/review_build_run.go | time.Since(cmp.Or(p.heard, p.seen)) → time.Since(p.seen)
func TestPreviewFinish_RBTreeEnd_AnUnreadTreeEndsAtHQsOwnDeadline(t *testing.T) {
	t.Parallel()
	away := slices.Repeat([]error{&ops.PreviewFetchError{Err: errors.New("the remote end hung up")}}, 100)
	for name, want := range map[string]time.Duration{"HQ took the last report ten minutes before": 35*time.Minute + 10*time.Second, "resumed": 45*time.Minute + 10*time.Second} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				report := previewReport{buildID: "build-1", waits: &previewWaits{retryAt: ringAt}, seen: start}
				if name != "resumed" {
					report.heard = start.Add(-10 * time.Minute)
				}
				refusals := slices.Clone(away)
				sources := previewSources{app: "app", merged: map[string]ops.DeploySource{"code": treesServed{reviewTestSource{yaml: "zerops: []"}, &refusals}}}
				end := hq.PreviewBuildFinish{Outcome: hq.PreviewBuildPassed, Repos: []hq.FinishRepo{{Repo: "code", Head: hqtest.PreviewHead}}}

				err := report.fillTrees(t.Context(), sources, nil, &end)

				if err != nil || end.Outcome != hq.PreviewBuildUnavailable || !strings.Contains(end.Reason, "read the built tree of code: the remote end hung up") || time.Since(start) != want {
					t.Errorf("after %s end = %+v, %v; want unavailable with the last cause after %s", time.Since(start), end, err, want)
				}
			})
		})
	}
}

// witness: internal/tools/review_build_run.go | 		report.deleteUntaken(ctx, d, work, end.PreviewBuildFinish) → 		_ = report
// witness: internal/tools/review_build_run.go | d.client != nil && end.Outcome == hq.PreviewBuildPassed { → end.Outcome == hq.PreviewBuildPassed {
func TestPreviewWatch_RBKeptShrank_AResumedPassDeletesADroppedPartBeforeHQHearsIt(t *testing.T) {
	t.Parallel()
	for name, want := range map[string][]string{"seconds after": {"worker"}, "ten minutes after": nil, "without Zerops": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			worker := previewTestPreview()
			worker.ID, worker.Name = "worker", "workerc7"
			project := &previewProject{Mock: previewTestServices(d.client.(*platform.Mock), previewTestPreview(), worker).WithServiceEnv("worker", previewTestMark(7, "workerstage"))}
			d.client = project
			seen := time.Now()
			switch name {
			case "ten minutes after":
				seen = seen.Add(-10 * time.Minute)
			case "without Zerops":
				d.client = nil
			}
			sent := 0
			hqc := previewTestHQ(t, func(*http.Request) (*http.Response, error) {
				sent++
				if !slices.Equal(project.deleted, want) {
					t.Errorf("HQ got the pass with %q deleted, want %q", project.deleted, want)
				}
				return previewTestAnswer(recordedReceipt(t, "take.passed")), nil
			})
			state := previewTestState(t, hqtest.Change(t, "state.previewBuild.building"))
			build := state.Mate.PreviewBuilds[0]
			end := ops.PreviewEnd{SeenAt: seen, PreviewBuildFinish: hq.PreviewBuildFinish{TakeID: build.TakeID, Outcome: hq.PreviewBuildPassed,
				Repos: []hq.FinishRepo{{Repo: "code", Head: hqtest.PreviewHead, BuiltTree: reviewTestTree}},
				Parts: []hq.PreviewBuildPart{{PreviewPart: previewTestBinding().part, Outcome: previewOK}}}}

			err := resumePreviewEnd(t.Context(), d, hqc, previewTestWork(state, build), end)

			if err != nil || sent != 1 {
				t.Errorf("sent %d ends, %v; want one", sent, err)
			}
		})
	}
}

func resumeTestEnd(t *testing.T, d devGitDeps, hqc hq.Client, work *previewWork) (bool, error) {
	t.Helper()
	end, err := ops.KeptPreviewEnd(d.stateDir, work.build.ID, work.build.TakeID)
	if err != nil || end == nil {
		return false, err
	}
	return true, resumePreviewEnd(t.Context(), d, hqc, work, *end)
}

// witness: internal/tools/review_build_run.go | 			r.keepSettled(ctx) → 			_ = ctx
// witness: internal/tools/review_build_run.go | 			r.result.Repos[i].BuiltTree = r.trees[repo.Repo] → 			_, _ = i, repo
func TestPreviewWatch_RBLastReport_ARestartWhileTheLastReportWaitsSendsThePass(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		d := previewTestDeps(t)
		service := previewTestPreview()
		service.Ports, service.ActiveAppVersion = nil, &platform.ActiveAppVersionDigest{ID: "version"}
		mock := previewTestServices(d.client.(*platform.Mock), service).
			WithServiceAppVersions("preview", []platform.AppVersionEvent{{ID: "version", Status: platform.AppVersionStatusActive.Status()}}).
			WithProjectProcesses([]platform.Process{reviewTestProcess(previewTestVersion, platform.ProcessStatusFinished)})
		answers := false
		var ends []hq.PreviewBuildFinish
		hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/progress") {
				sent, reply := previewAnswerProgress(t, req)
				if slices.ContainsFunc(sent.Steps, func(s hq.PreviewBuildStep) bool { return s.Phase == previewPhaseHealth && s.State == previewPassed }) {
					return previewTestRefusal(http.StatusConflict, hqNeedsUpdateBody), nil
				}
				return reply, nil
			}
			var end hq.PreviewBuildFinish
			if err := json.NewDecoder(req.Body).Decode(&end); err != nil {
				return nil, err
			}
			ends = append(ends, end)
			if !answers {
				t.Error("the end was sent before the restart")
			}
			return previewTestAnswer(recordedReceipt(t, "take.passed")), nil
		})
		state := previewTestState(t, hqtest.Change(t, "state.previewBuild.building"))
		build := state.Mate.PreviewBuilds[0]
		report := previewReport{hq: hqc, buildID: build.ID, stateDir: d.stateDir, waits: &previewWaits{retryAt: ringAt},
			last: hq.PreviewBuildProgress{TakeID: build.TakeID}}
		run := previewTestRun(t, d, &report, reviewTestSource{yaml: "zerops: [{setup: api}]"})
		run.trees["code"] = reviewTestTree
		binding := previewTestBinding()
		ctx, stop := context.WithTimeout(t.Context(), time.Minute)
		defer stop()
		if _, err := run.build(ctx, []previewBinding{binding}, hq.PreviewBuildFinish{TakeID: build.TakeID, Repos: previewFinishRepos(build),
			Parts: []hq.PreviewBuildPart{{PreviewPart: binding.part, Outcome: previewNotRun}}}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("the stopped run ended with %v", err)
		}

		kept, err := ops.KeptPreviewEnd(d.stateDir, build.ID, build.TakeID)
		if err != nil || kept == nil || len(kept.Repos) != 1 || kept.Repos[0].BuiltTree != reviewTestTree {
			t.Fatalf("the last report waited with %+v, %v on disk, want the tree that the part built", kept, err)
		}
		answers = true
		mock.WithError("ListServicesDirect", errors.New("Zerops did not answer")).WithError("GetProjectProcessesDirect", errors.New("Zerops did not answer"))
		err = resumePreviewEnd(t.Context(), d, hqc, previewTestWork(state, build), *kept)

		if err != nil || len(ends) != 1 || ends[0].Outcome != hq.PreviewBuildPassed || ends[0].Parts[0].Outcome != previewOK || ends[0].Repos[0].BuiltTree != reviewTestTree {
			t.Fatalf("the restarted zcp sent %+v, %v, want the pass that the first run saw, once", ends, err)
		}
	})
}

// witness: internal/tools/review_build_run.go | 	part.result.Outcome, part.result.Phase, part.result.Reason = reviewOutcomeFailed, phase, part.reason → 	defer func() { part.result.Outcome, part.result.Phase, part.result.Reason = reviewOutcomeFailed, phase, part.reason }()
func TestPreviewBuild_RBKeptFailure_AFailureIsKeptBeforeHQHearsOfIt(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	hqc := previewTestHQ(t, func(*http.Request) (*http.Response, error) {
		return previewTestRefusal(http.StatusConflict, hqNeedsUpdateBody), nil
	})
	stopped := errors.New("zcp stops")
	ctx, stop := context.WithCancelCause(t.Context())
	defer stop(nil)
	report := previewReport{hq: hqc, buildID: "build-1", stateDir: stateDir, last: hq.PreviewBuildProgress{TakeID: "take-1"},
		waits: &previewWaits{retryAt: func(context.Context, time.Time) (<-chan struct{}, error) {
			stop(stopped)
			return make(chan struct{}), nil
		}}}
	run := previewTestRun(t, previewTestDeps(t), &report, reviewTestSource{yaml: "zerops: [{setup: api}]"})
	binding := previewTestBinding()
	run.result = &hq.PreviewBuildFinish{TakeID: "take-1", Parts: []hq.PreviewBuildPart{{PreviewPart: binding.part, Outcome: previewNotRun}}}
	part := previewPart{binding: binding, result: &run.result.Parts[0], reason: "Zerops refused the import"}

	err := run.fail(ctx, &part, importRefused)

	kept, readErr := ops.KeptPreviewEnd(stateDir, "build-1", "take-1")
	if err == nil || readErr != nil || kept == nil || kept.Outcome != hq.PreviewBuildFailed || kept.Parts[0].Phase != reviewPhaseDeploy || kept.Parts[0].Reason != "Zerops refused the import" {
		t.Errorf("zcp stopped in its first report (%v) and kept %+v, %v; want the failure with its reason", err, kept, readErr)
	}
}

// witness: internal/tools/review_build_run.go | treeErr := report.fillTrees(ctx, previewSourcesOf(d, work.app, build.Repos), nil, &end.PreviewBuildFinish) → var treeErr error
func TestPreviewWatch_RBKeptTree_AKeptPassWithoutItsTreeReadsItFirst(t *testing.T) {
	requireGitForLab(t)
	t.Parallel()
	fake := newFakeHQ(t)
	fake.landOnMain("code", map[string]string{"zerops.yaml": "zerops:\n  - setup: api\n"})
	main := fake.git(t.Context(), fake.repoDir(labApp, "code"), "rev-parse", "main")
	head := fake.pushBranch("code", hqBase, "feature", map[string]string{"page.txt": "new\n"})
	want := fake.git(t.Context(), fake.repoDir(labApp, "code"), "rev-parse", head+"^{tree}")
	d := previewTestDeps(t)
	d.httpClient = fake.client()
	d.rt = runtime.Info{ProjectID: labMate, OrgID: labOrg, HQ: fake.link(t)}
	state := previewTestState(t, hqtest.Change(t, "state.previewBuild.building"))
	build := state.Mate.PreviewBuilds[0]
	build.Repos = []hq.BuildRepo{{Repo: "code", Head: head, Main: main}}
	if err := ops.KeepPreviewEnd(d.stateDir, build.ID, ops.PreviewEnd{SeenAt: time.Now(), PreviewBuildFinish: hq.PreviewBuildFinish{
		TakeID: build.TakeID, Outcome: hq.PreviewBuildPassed, Repos: previewFinishRepos(build)}}); err != nil {
		t.Fatal(err)
	}
	var ends []hq.PreviewBuildFinish
	hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
		var end hq.PreviewBuildFinish
		if err := json.NewDecoder(req.Body).Decode(&end); err != nil {
			return nil, err
		}
		ends = append(ends, end)
		return previewTestAnswer(recordedReceipt(t, "take.passed")), nil
	})
	work := previewTestWork(state, build)
	work.app = labApp

	sent, err := resumeTestEnd(t, d, hqc, work)

	if err != nil || !sent || len(ends) != 1 || ends[0].Outcome != hq.PreviewBuildPassed || ends[0].Repos[0].BuiltTree != want {
		t.Errorf("sent %+v, %t, %v; want the pass with the merged tree %s", ends, sent, err, want)
	}
}

// witness: internal/tools/review_build_run.go | OrgID: p.hq.OrgID() → OrgID: ""
// witness: internal/tools/review_build_watch.go | if !ok && end == nil { → if !ok {
// witness: internal/tools/review_build_watch.go | o.clientAgain = time.After(hqRetryDelay(o.clientTries)) → o.clientAgain = nil
func TestPreviewObserver_RBNoClient_ZeropsIsAwayAtStart(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"queued", "building", "kept", "kept without a tree"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				d := previewTestDeps(t)
				record := "state.previewBuild.building"
				if name == "queued" {
					record = "state.previewBuild.queued"
				}
				state := previewTestState(t, hqtest.Change(t, record))
				build := state.Mate.PreviewBuilds[0]
				if name == "building" {
					site := previewTestMain()
					site.ID, site.Name = "site", "site"
					previewTestServices(d.client.(*platform.Mock), previewTestPreview(), site)
				}
				if strings.HasPrefix(name, "kept") {
					end := hq.PreviewBuildFinish{
						TakeID: build.TakeID, Outcome: hq.PreviewBuildPassed,
						Repos: []hq.FinishRepo{{Repo: "code", Head: hqtest.PreviewHead, BuiltTree: reviewTestTree}},
						Parts: []hq.PreviewBuildPart{{PreviewPart: build.Parts[0].PreviewPart, Outcome: previewOK}, {PreviewPart: build.Parts[1].PreviewPart, Outcome: previewOK, Main: build.Parts[1].Main, Commit: build.Parts[1].Main, AppVersionID: build.Parts[1].AppVersionID}}}
					if name == "kept without a tree" {
						end.Repos[0].BuiltTree = ""
					}
					client, err := hq.Open(d.httpClient, hqIdentity(d.rt))
					if err != nil {
						t.Fatal(err)
					}
					report := previewReport{hq: client, stateDir: d.stateDir, buildID: build.ID}
					report.keep(t.Context(), end)
					if _, _, err := ops.AcceptReleaseDue(t.Context(), d.stateDir, build.ID, false, time.Now()); err != nil {
						t.Fatal(err)
					}
				}
				d.client.(*platform.Mock).WithProjectProcesses([]platform.Process{reviewTestProcess(previewTestVersion, platform.ProcessStatusFailed)}).
					WithServiceAppVersions("preview", []platform.AppVersionEvent{{ID: "version", Status: platform.BuildStatusBuildFailed.Status()}})
				var calls []string
				answer := checkLogDoer(func(req *http.Request) (*http.Response, error) {
					switch {
					case strings.HasSuffix(req.URL.Path, "/take"):
						calls = append(calls, "take")
						return previewTestAnswer(recordedReceipt(t, "take.passed")), nil
					case strings.HasSuffix(req.URL.Path, "/progress"):
						_, reply := (previewMarks{"site": "site-version"}).answer(t, req)
						return reply, nil
					case strings.HasSuffix(req.URL.Path, "/finish"):
						var finish hq.PreviewBuildFinish
						if err := readWithoutSnapshot(t, req, &finish); err != nil {
							return nil, err
						}
						calls = append(calls, string(finish.Outcome))
						if finish.Outcome == hq.PreviewBuildPassed {
							if finish.TakeID != build.TakeID || finish.Repos[0].BuiltTree != reviewTestTree {
								t.Errorf("wrong end %+v", finish)
							}
							return previewTestAnswer(recordedReceipt(t, "take.passed")), nil
						}
						return previewTestAnswer(hqtest.Change(t, "finish.failed")), nil
					default:
						return previewTestAnswer(hqtest.Recipe(t, "tier.absent")), nil
					}
				})
				d.httpClient = struct {
					hq.Doer
					outsideGit
				}{answer, outsideGit{}}
				start := time.Now()
				var attempts []time.Duration
				o := previewObserver{read: state.read, mains: finishedMains(state.read()), log: func(line string) { t.Log(line) },
					jobs: make(map[string]*previewJob), retry: make(chan previewRetry), done: make(chan previewDone),
					deps: func(context.Context) (devGitDeps, bool) {
						age := time.Since(start)
						attempts = append(attempts, age)
						if age < 10*time.Minute {
							onlyHQ := d
							onlyHQ.client, onlyHQ.rt.OrgID = nil, ""
							return onlyHQ, false
						}
						return d, true
					}}
				<-o.mains.wake
				reads := make(chan hq.MateRead, 1)
				reads <- state.read()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go o.run(ctx, reads, nil, nil)
				time.Sleep(15 * time.Minute)
				synctest.Wait()
				want, tries := "failed", 13
				if name == "queued" {
					want = "take"
				}
				if strings.HasPrefix(name, "kept") {
					want, tries = "passed", 1
					if owed, _ := takeAcceptRelease(t.Context(), d.stateDir, build, true); owed != nil {
						t.Error("the kept Accept still owes a release")
					}
				}
				if !slices.Equal(calls, []string{want}) || len(attempts) != tries {
					t.Errorf("calls %v, platform attempts %v, want %s once after %d attempts", calls, attempts, want, tries)
				}
			})
		})
	}
}
