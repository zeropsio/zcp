package tools

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

type previewRequests struct {
	*previewPublicStage
	kept        previewMarks
	lost        string
	errors      int // how many of the first build requests Zerops answers with a 500
	asks        []string
	builds      int
	yaml, setup string
}

func (s *previewRequests) DeleteAppVersion(ctx context.Context, id string) error {
	if s.lost != "delete" {
		return s.Mock.DeleteAppVersion(ctx, id)
	}
	if _, err := s.previewPublicStage.BuildAndDeployAppVersion(ctx, id, "", ""); err != nil {
		return err
	}
	return &platform.PlatformError{Code: platform.ErrAPIError, APICode: "appVersionIsBeingBuilt"}
}

func (s *previewRequests) BuildAndDeployAppVersion(ctx context.Context, id, yaml, setup string) (*platform.Process, error) {
	s.asks = append(s.asks, id)
	s.yaml, s.setup = yaml, setup
	if !slices.ContainsFunc([]string{"apistage", "site"}, func(part string) bool { return s.kept[part] == id }) {
		return nil, errors.New("HQ did not keep this version")
	}
	if len(s.asks) == 1 && s.lost == "named 404" {
		s.WithServiceAppVersions(s.service.ID, nil)
		return nil, &platform.PlatformError{Code: platform.ErrServiceNotFound, APICode: "appVersionNotFound"}
	}
	if len(s.asks) == 1 && (s.lost == "before" || s.lost == "generic 404") {
		s.WithServiceAppVersions(s.service.ID, []platform.AppVersionEvent{{ID: id, Status: platform.AppVersionStatusUploading.Status()}})
		if s.lost == "generic 404" {
			return nil, &platform.PlatformError{Code: platform.ErrZeropsWriteUncertain}
		}
		return nil, io.ErrUnexpectedEOF
	}
	if len(s.asks) <= s.errors {
		s.WithServiceAppVersions(s.service.ID, []platform.AppVersionEvent{{ID: id, Status: platform.AppVersionStatusUploading.Status()}})
		return nil, &platform.PlatformError{Code: platform.ErrZeropsWriteUncertain, Message: "Zerops did not answer", Cause: errors.New("500 Internal Server Error: too many rules")}
	}
	env, err := s.GetServiceEnv(ctx, s.service.ID)
	if err != nil {
		return nil, err
	}
	process, err := s.previewPublicStage.BuildAndDeployAppVersion(ctx, id, yaml, setup)
	s.WithServiceEnv(s.service.ID, env)
	if err == nil {
		s.builds++
	}
	if len(s.asks) == 1 {
		switch s.lost {
		case "after":
			return nil, io.ErrUnexpectedEOF
		case "duplicate":
			return nil, &platform.PlatformError{Code: platform.ErrAPIError, APICode: "appVersionIsNotBeingUploaded"}
		}
	}
	return process, err
}

func previewRequestRun(t *testing.T, kept previewMarks, doer checkLogDoer) (previewRun, *previewRequests) {
	t.Helper()
	return previewRequestRunOf(t, kept, doer, "zerops: [{setup: api}]")
}

func previewRequestRunOf(t *testing.T, kept previewMarks, doer checkLogDoer, yaml string) (previewRun, *previewRequests) {
	t.Helper()
	d := previewTestDeps(t)
	svc := previewTestPreview()
	svc.Ports = nil
	stage := &previewRequests{previewPublicStage: &previewPublicStage{Mock: previewTestServices(d.client.(*platform.Mock), svc), service: svc}, kept: kept}
	d.client = stage
	report := &previewReport{hq: previewTestHQ(t, doer), buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1", Steps: []hq.PreviewBuildStep{}}}
	return previewTestRun(t, d, report, reviewTestSource{yaml: yaml, pageFile: versionTestMenu}), stage
}

// witness: internal/tools/review_build_run.go | if sequence == report.Sequence && kept != nil { → if sequence == report.Sequence {
func TestPreviewDeploy_RBPermission_AnEmptyMapStillNeedsDirectHistory(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, reply   string
		creates, asks int
	}{
		{"empty", hqtest.Change(t, "progress.empty"), 1, 1},
		{"missing", `{"buildId":"build-1","state":"building","sequence":1}`, 0, 0},
		{"null", `{"buildId":"build-1","state":"building","sequence":1,"kept":null}`, 0, 0},
		{"malformed", `{"buildId":"build-1","state":"building","sequence":1,"kept":false}`, 0, 0},
		{"wrong build", `{"buildId":"other","state":"building","sequence":1,"kept":{}}`, 0, 0},
		{"unknown part", `{"buildId":"build-1","state":"building","sequence":1,"kept":{"other":"id"}}`, 0, 0},
		{"unresolved", hqtest.Change(t, "progress.empty"), 0, 0},
		{"cut mark", hqtest.Change(t, "progress.empty"), 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			kept := previewMarks{}
			run, stage := previewRequestRun(t, kept, func(req *http.Request) (*http.Response, error) {
				sent, _ := previewAnswerProgress(t, req)
				if sent.Sequence == 1 || tc.creates == 0 {
					return previewTestAnswer(tc.reply), nil
				}
				if tc.name == "cut mark" {
					return nil, io.ErrUnexpectedEOF
				}
				for _, step := range sent.Steps {
					if step.AppVersionID != "" {
						kept[step.Part] = step.AppVersionID
					}
				}
				return kept.reply(t, sent.Sequence), nil
			})
			run.report.taken = map[string]bool{"apistage": true}
			if tc.name == "unresolved" {
				stage.WithServiceAppVersions("preview", []platform.AppVersionEvent{{ID: "prior", Status: platform.AppVersionStatusUploading.Status()}})
			}
			part, _, err := previewTestPass(t, &run, previewTestBinding(), partUnread)
			if stage.CallCount("CreateAppVersion") != tc.creates || len(stage.asks) != tc.asks || tc.asks == 1 && (err != nil || part.Outcome != previewOK) {
				t.Fatalf("created %d, asked %v, part %+v, %v", stage.CallCount("CreateAppVersion"), stage.asks, part, err)
			}
		})
	}
}

// witness: internal/tools/review_build.go | seen == seenAbsent || seen == seenUploading → seen == seenAbsent
// witness: internal/tools/review_build_run.go | platform.AppVersionRefusal(err) == platform.VersionAlreadyAsked → platform.AppVersionRefusal(err) == platform.VersionBeingBuilt
func TestPreviewDeploy_RBSubmission_ALostRequestReusesTheKeptUpload(t *testing.T) {
	t.Parallel()
	for _, lost := range []string{"before", "after", "duplicate", "generic 404", "named 404"} {
		t.Run(lost, func(t *testing.T) {
			t.Parallel()
			kept := previewMarks{}
			run, stage := previewRequestRun(t, kept, func(req *http.Request) (*http.Response, error) {
				_, reply := kept.answer(t, req)
				return reply, nil
			})
			stage.lost = lost
			if lost == "named 404" {
				kept["apistage"] = "displaced"
				stage.WithServiceAppVersions(stage.service.ID, []platform.AppVersionEvent{{ID: "displaced", Status: platform.AppVersionStatusUploading.Status()}})
				run.report.kept = previewMarks{"apistage": "displaced"}
			}
			waits := 0
			run.report.waits.retryAt = func(context.Context, time.Time) (<-chan struct{}, error) {
				if waits++; waits > 20 {
					return nil, errors.New("the kept upload is never asked for")
				}
				return rung(), nil
			}
			binding := previewTestBinding()
			result := hq.PreviewBuildFinish{TakeID: "take-1", Repos: previewFinishRepos(run.work.build), Parts: []hq.PreviewBuildPart{{PreviewPart: binding.part}}}
			err := run.run(t.Context(), []previewBinding{binding}, &result)
			want := []string{kept["apistage"]}
			switch lost {
			case "before", "generic 404":
				want = append(want, want[0])
			case "named 404":
				want = []string{"displaced", kept["apistage"]}
			}
			if err != nil || result.Outcome != hq.PreviewBuildPassed || result.Parts[0].AppVersionID != kept["apistage"] || !slices.Equal(stage.asks, want) || stage.builds != 1 || stage.CallCount("CreateAppVersion") != 1 || stage.CallCount("UploadAppVersion") != 1 {
				t.Fatalf("asks %v, builds %d, result %+v, %v", stage.asks, stage.builds, result, err)
			}
		})
	}
}

// witness: internal/tools/review_build_run.go | if part.saidTimes >= previewSameAnswers { → if false {
// witness: internal/platform/zerops_errors.go | pe.Code != ErrZeropsWriteUncertain || pe.Cause == nil → true
func TestPreviewDeploy_RBSameAnswer_ARepeatedZeropsErrorFailsThePartWithItsWords(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		errors, asks int
		outcome      hq.PreviewBuildState
	}{
		"again and again":       {errors: 100, asks: previewSameAnswers, outcome: hq.PreviewBuildFailed},
		"and then it builds it": {errors: previewSameAnswers - 1, asks: previewSameAnswers, outcome: hq.PreviewBuildPassed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			kept := previewMarks{}
			run, stage := previewRequestRun(t, kept, func(req *http.Request) (*http.Response, error) {
				_, reply := kept.answer(t, req)
				return reply, nil
			})
			stage.errors = tc.errors
			waits := 0
			run.report.waits.retryAt = func(context.Context, time.Time) (<-chan struct{}, error) {
				if waits++; waits > 20 {
					return nil, errors.New("the same error never ends the build")
				}
				return rung(), nil
			}
			var logged []string
			run.report.log = func(line string) { logged = append(logged, line) }
			binding := previewTestBinding()
			result := hq.PreviewBuildFinish{TakeID: "take-1", Repos: previewFinishRepos(run.work.build), Parts: []hq.PreviewBuildPart{{PreviewPart: binding.part}}}
			err := run.run(t.Context(), []previewBinding{binding}, &result)
			if err != nil || result.Outcome != tc.outcome || len(stage.asks) != tc.asks {
				t.Fatalf("asked %d times, result %+v, %v", len(stage.asks), result, err)
			}
			const said = "Zerops did not start the build: 500 Internal Server Error: too many rules"
			if !strings.Contains(strings.Join(logged, "\n"), said) {
				t.Errorf("the journal reads %q; want Zerops's answer", logged)
			}
			if tc.outcome == hq.PreviewBuildFailed && result.Parts[0].Reason != said {
				t.Errorf("the part's reason is %q, want %q", result.Parts[0].Reason, said)
			}
		})
	}
}

// witness: internal/ops/deploy_validate.go | entry.Setup == setup && n > mostRedirects → entry.Setup == setup && n > 2*mostRedirects
// witness: internal/tools/review_build_run.go | if why := ops.TooManyRedirects(yaml, part.binding.part.Setup); why != "" { → if why := ""; why != "" {
func TestPreviewDeploy_RBRedirects_ZeropsErrorToTooManyRedirectsIsNamedAtOnce(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		redirects, errors, asks int
		outcome                 hq.PreviewBuildState
		reason                  string
	}{
		"more than it builds":              {redirects: 262, errors: 100, asks: 1, outcome: hq.PreviewBuildFailed, reason: "zerops.yml has 262 redirects."},
		"more, and Zerops builds them now": {redirects: 262, asks: 1, outcome: hq.PreviewBuildPassed},
		"as many as it builds":             {redirects: 220, errors: 1, asks: 2, outcome: hq.PreviewBuildPassed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			kept := previewMarks{}
			run, stage := previewRequestRunOf(t, kept, func(req *http.Request) (*http.Response, error) {
				_, reply := kept.answer(t, req)
				return reply, nil
			}, "zerops: [{setup: api, run: {routing: {redirects: ["+strings.Repeat("{from: /a, to: /b, status: 301},", tc.redirects)+"]}}}]")
			stage.errors = tc.errors
			waits := 0
			run.report.waits.retryAt = func(context.Context, time.Time) (<-chan struct{}, error) {
				if waits++; waits > 20 {
					return nil, errors.New("the build never ends")
				}
				return rung(), nil
			}
			binding := previewTestBinding()
			result := hq.PreviewBuildFinish{TakeID: "take-1", Repos: previewFinishRepos(run.work.build), Parts: []hq.PreviewBuildPart{{PreviewPart: binding.part}}}
			err := run.run(t.Context(), []previewBinding{binding}, &result)
			if err != nil || result.Outcome != tc.outcome || len(stage.asks) != tc.asks || !strings.HasPrefix(result.Parts[0].Reason, tc.reason) {
				t.Fatalf("asked %d times, result %+v, %v", len(stage.asks), result, err)
			}
		})
	}
}

// witness: internal/tools/review_build_progress.go | report.Steps[index].InsteadOf = previous → report.Steps[index].InsteadOf = ""
// witness: internal/tools/review_build_progress.go | report.Steps = append([]hq.PreviewBuildStep{}, p.last.Steps...) → report.Steps = p.last.Steps
// witness: internal/tools/review_build_run.go | r.report.name(ctx, name, found.id, previous) → r.report.name(ctx, name, found.id, "")
//
//nolint:maintidx // one replacement through each way its report can end, kept together.
func TestPreviewDeploy_RBMark_AReplacementTravelsOnlyOnItsOwnReport(t *testing.T) {
	t.Parallel()
	for _, end := range []string{"cut", "refused", "winner", "Mate update", "ended"} {
		t.Run(end, func(t *testing.T) {
			t.Parallel()
			kept := previewMarks{"apistage": "old"}
			var proposals []hq.PreviewBuildProgress
			var stage *previewRequests
			var run previewRun
			run, stage = previewRequestRun(t, kept, func(req *http.Request) (*http.Response, error) {
				var sent hq.PreviewBuildProgress
				if err := json.NewDecoder(req.Body).Decode(&sent); err != nil {
					t.Fatal(err)
				}
				if sent.Sequence == 2 {
					if len(stage.asks) != 0 || stage.CallCount("UploadAppVersion") != 1 {
						t.Fatal("the build or another upload preceded agreement")
					}
					proposals = append(proposals, sent)
					if len(proposals) > 2 {
						t.Fatal("the proposal did not settle")
					}
					step := sent.Steps[0]
					if step.InsteadOf != "old" || step.AppVersionID == "" || step.AppVersionID == "old" {
						t.Fatalf("wrong replacement %+v", sent)
					}
					switch end {
					case "refused":
						return previewTestRefusal(400, `{"code":"invalid"}`), nil
					case "ended":
						return previewTestRefusal(409, hqtest.Change(t, "take.build-ended")), nil
					case "winner":
						kept["apistage"] = "winner"
						svc := stage.service
						svc.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: "winner"}
						previewTestServices(stage.Mock, svc).WithServiceAppVersions("preview", []platform.AppVersionEvent{{ID: "winner", Status: platform.AppVersionStatusActive.Status()}})
					case "Mate update":
						if len(proposals) == 1 {
							return previewTestRefusal(409, hqNeedsUpdateBody), nil
						}
						kept["apistage"] = step.AppVersionID
					case "cut":
						kept["apistage"] = step.AppVersionID
						if len(proposals) == 1 {
							return nil, io.ErrUnexpectedEOF
						}
					}
				} else {
					for _, step := range sent.Steps {
						if step.AppVersionID != "" || step.InsteadOf != "" || sent.Wait != "" {
							t.Fatalf("ordinary report retained the instruction or wait: %+v", sent)
						}
					}
				}
				return kept.reply(t, sent.Sequence), nil
			})
			run.report.last.Wait = previewWaitUnavailable
			run.report.waits.retryAt = func(context.Context, time.Time) (<-chan struct{}, error) { return rung(), nil }
			stage.WithServiceAppVersions("preview", nil)
			part, state, err := previewTestPass(t, &run, previewTestBinding(), partUnread)
			if end == "ended" {
				if !previewFinishBlocked(err) || len(stage.asks) != 0 {
					t.Fatalf("ended take asked %v, %v", stage.asks, err)
				}
				return
			}
			if err != nil || len(proposals) == 0 {
				t.Fatalf("part %+v, %v", part, err)
			}
			if end == "refused" {
				if state != partUnavailable || len(stage.asks) != 0 {
					t.Fatalf("refusal left state %v, asks %v", state, stage.asks)
				}
				return
			}
			if end == "winner" {
				if len(stage.asks) != 0 || part.AppVersionID != "winner" {
					t.Fatalf("winner ignored: %+v, asks %v", part, stage.asks)
				}
			} else if len(proposals) != 2 || !reflect.DeepEqual(proposals[0], proposals[1]) || !slices.Equal(stage.asks, []string{kept["apistage"]}) {
				t.Fatalf("proposals %+v, asks %v", proposals, stage.asks)
			}
			if part.Outcome != previewOK {
				t.Fatalf("part %+v", part)
			}
			if err := run.report.step(t.Context(), "site", reviewPhaseBuild, previewStarted); err != nil || len(run.report.last.Steps) != 4 {
				t.Fatalf("next part %+v, %v", run.report.last, err)
			}
		})
	}
	t.Run("the replacement starts before deletion", func(t *testing.T) {
		t.Parallel()
		kept := previewMarks{"apistage": "old"}
		run, stage := previewRequestRun(t, kept, func(req *http.Request) (*http.Response, error) {
			_, reply := kept.answer(t, req)
			return reply, nil
		})
		stage.lost = "delete"
		waiting := platform.AppVersionEvent{ID: "replacement", ServiceStackID: "preview", Name: previewTestVersion, Status: platform.AppVersionStatusUploading.Status()}
		stage.WithServiceAppVersions("preview", []platform.AppVersionEvent{waiting}).WithAppVersionEvents([]platform.AppVersionEvent{waiting})
		part, _, err := previewTestPass(t, &run, previewTestBinding(), partUnread)
		if err != nil || part.Outcome != previewOK || part.AppVersionID != waiting.ID || kept["apistage"] != waiting.ID || len(stage.asks) != 0 || stage.CallCount("CreateAppVersion") != 0 {
			t.Fatalf("part %+v, kept %v, asks %v, %v", part, kept, stage.asks, err)
		}
	})
	t.Run("the next part's report", func(t *testing.T) {
		t.Parallel()
		kept := previewMarks{"apistage": "old"}
		var last hq.PreviewBuildProgress
		run, _ := previewRequestRun(t, kept, func(req *http.Request) (*http.Response, error) {
			last = hq.PreviewBuildProgress{}
			if err := json.NewDecoder(req.Body).Decode(&last); err != nil {
				t.Fatal(err)
			}
			if id := last.Steps[0].AppVersionID; id != "" {
				kept["apistage"] = id
			}
			return kept.reply(t, last.Sequence), nil
		})
		if err := run.report.confirm(t.Context(), "apistage", reviewPhaseBuild); err != nil {
			t.Fatal(err)
		}
		if err := run.report.name(t.Context(), "apistage", "new", "old"); err != nil || last.Steps[0].InsteadOf != "old" {
			t.Fatalf("the naming report = %+v, %v", last, err)
		}
		if err := run.report.step(t.Context(), "site", reviewPhaseBuild, previewStarted); err != nil {
			t.Fatal(err)
		}
		if len(last.Steps) != 2 || last.Steps[0].AppVersionID != "" || last.Steps[0].InsteadOf != "" {
			t.Errorf("the next part's report = %+v, want no named version", last)
		}
	})
}

// witness: internal/tools/review_build_progress.go | report.Sequence = answer.Sequence + 1 → report.Sequence = answer.Sequence
// witness: internal/tools/review_build_run.go | return s.DeploySource.Open(ctx, repository, s.commit) → return s.DeploySource.Open(ctx, repository, "")
func TestPreviewDeploy_RBReopen_ALateReportKeepsThePinnedSourceAndPages(t *testing.T) {
	t.Parallel()
	for _, active := range []bool{false, true} {
		kept := previewMarks{"site": "site-version"}
		var seq []int
		run, stage := previewRequestRun(t, kept, func(req *http.Request) (*http.Response, error) {
			sent, reply := kept.answer(t, req)
			seq = append(seq, sent.Sequence)
			if len(seq) == 1 {
				return previewTestAnswer(hqtest.Change(t, "progress.replay")), nil
			}
			if len(seq) == 2 && sent.Sequence != 3 {
				t.Fatalf("resumed at %v", seq)
			}
			return reply, nil
		})
		build := run.work.build
		site := build.Parts[1]
		binding := previewTestBinding()
		binding.part, binding.main = site.PreviewPart, site.Main
		mark := topology.PreviewMark{Number: 7, Part: "site", Role: topology.PreviewCaller, App: "app"}
		svc := stage.service
		status := platform.AppVersionStatusUploading.Status()
		if active {
			status = platform.AppVersionStatusActive.Status()
			svc.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: "site-version"}
		}
		previewTestServices(stage.Mock, svc).WithServiceEnv(svc.ID, []platform.ServiceEnvVar{{Key: topology.PreviewMarkKey, Content: mark.Encode()}}).WithServiceAppVersions(svc.ID, []platform.AppVersionEvent{{ID: "site-version", Status: status}})
		run.plain = reviewTestSource{repository: "app/site", commit: strings.Repeat("e", 40), yaml: "zerops: [{setup: site}]", pageFile: strings.ReplaceAll(versionTestMenu, "api", "site")}
		run.report.resumed = true
		run.report.last.Steps = build.Steps
		run.trees["code"] = reviewTestTree
		result := hq.PreviewBuildFinish{TakeID: build.TakeID, Repos: previewFinishRepos(build), Parts: []hq.PreviewBuildPart{{PreviewPart: site.PreviewPart}}}
		err := run.run(t.Context(), []previewBinding{binding}, &result)
		pages, pageErr := ops.ReadVersionPages(run.d.stateDir)
		if err != nil || result.Outcome != hq.PreviewBuildPassed || len(seq) < 2 || stage.CallCount("CreateAppVersion") != 0 || stage.CallCount("UploadAppVersion") != 0 || result.Parts[0].Commit != site.Main || result.Parts[0].AppVersionID != "site-version" || pageErr != nil || len(pages[svc.ID]) != 1 || pages[svc.ID][0].AppVersionID != "site-version" || len(pages[svc.ID][0].Pages.Pages) != 1 || pages[svc.ID][0].Pages.Pages[0].Key != "menu" {
			t.Fatalf("active %v, reports %v, result %+v, %v, pages %+v, %v", active, seq, result, err, pages, pageErr)
		}
		if active && len(stage.asks) != 0 || !active && (!slices.Equal(stage.asks, []string{"site-version"}) || stage.setup != "site" || !strings.Contains(stage.yaml, "site")) {
			t.Fatalf("asks %v with setup %q and YAML %q", stage.asks, stage.setup, stage.yaml)
		}
	}
}

// witness: internal/tools/review_build_progress.go | return fmt.Errorf("HQ refused the check's progress: %w", err) → return fmt.Errorf("HQ refused the version of %s: %w", part, err)
func TestPreviewReport_RBRefusedresume_NamesNoVersion(t *testing.T) {
	t.Parallel()
	report := previewReport{buildID: "build-1", waits: &previewWaits{}, resumed: true, last: hq.PreviewBuildProgress{TakeID: "take-1"},
		hq: previewTestHQ(t, func(*http.Request) (*http.Response, error) {
			return previewTestRefusal(http.StatusConflict, `{"code":"conflict","reason":"build_ended"}`), nil
		})}
	err := report.require(t.Context(), "", "", "")
	if err == nil || !strings.HasPrefix(err.Error(), "HQ refused the check's progress: ") || !strings.Contains(err.Error(), "build_ended") {
		t.Fatalf("the refused resume = %v", err)
	}
}
