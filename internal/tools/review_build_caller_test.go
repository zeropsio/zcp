package tools

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// witness: internal/tools/review_build_take.go | mains[part.Repo] = part.Main → mains[part.Repo] = previewMain(read, part.Repo)
// witness: internal/tools/review_build_run.go | take.Parts[i].Main = binding.main → take.Parts[i].Main = ""
func TestPreviewTake_RBPinnedCaller_ARestartUsesTheSelectedMain(t *testing.T) {
	t.Parallel()
	for _, repo := range []string{"web", "code"} {
		t.Run(repo, func(t *testing.T) {
			state := previewTestState(t, hqtest.Change(t, "state.previewBuild.queued"))
			selected := hqtest.PreviewMain
			if repo == "web" {
				selected = strings.Repeat("d", 40)
				state.Mate.Repos = append(state.Mate.Repos, hq.MateRepo{Name: repo, MainHead: &selected})
			}
			state.Mate.PreviewBuilds[0].Selection = []hq.PartRef{{Repo: "code", Part: "apistage"}}
			work := previewTestWork(state, state.Mate.PreviewBuilds[0])
			caller := hq.PreviewPart{Repo: repo, Part: "webstage", Role: topology.PreviewCaller, Setup: "web", Calls: []string{"apistage"}}
			prepared := previewPrepared{at: previewMainsAt(t, state), bindings: []previewBinding{previewTestBinding(), {part: caller, main: selected}}}
			var take hq.PreviewBuildTake
			client := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				if err := json.NewDecoder(req.Body).Decode(&take); err != nil {
					t.Fatal(err)
				}
				return previewTestAnswer(hqtest.Change(t, "take.building")), nil
			})
			receipt, _, err := admitPreviewBuild(t.Context(), client, work, prepared)
			if err != nil || len(take.Parts) != 2 || take.Parts[0].Main != "" || take.Parts[1].Main != selected || !reflect.DeepEqual(take.Parts[1].PreviewPart, caller) {
				t.Fatalf("Take = %+v, %v, want caller at %s", take, err, selected)
			}
			build := work.build
			build.State, build.TakeID, build.Repos = receipt.State, receipt.TakeID, take.Repos
			for _, part := range take.Parts {
				build.Parts = append(build.Parts, hq.PreviewBuildPart{PreviewPart: part.PreviewPart, Main: part.Main})
			}
			moved := strings.Repeat("e", 40)
			state.Mate.Repos[len(state.Mate.Repos)-1].MainHead = &moved
			state.Mate.PreviewBuilds[0] = build
			checkResumedCaller(t, state, build, selected, true)
		})
	}
}

// witness: internal/tools/review_build_run.go | part.binding.unconfirmedMain && kept != "" && !choice.Confirms(ctx, r.candidate(part.binding)) → part.binding.unconfirmedMain && kept == "" && !choice.Confirms(ctx, r.candidate(part.binding))
func TestPreviewTake_RBLegacyCaller_OnlyACompatibleCandidatePasses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, repo, kept string
		pass             bool
	}{
		{"covered main moved", "code", "", true},
		{"matching external candidate", "web", "", true},
		{"matching kept version", "web", "version", true},
		{"kept version of another main", "web", "version", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := previewTestState(t, hqtest.Change(t, "state.previewBuild.building"))
			build := state.Mate.PreviewBuilds[0]
			moved := strings.Repeat("e", 40)
			state.Mate.Repos[0].MainHead = &moved
			external := strings.Repeat("d", 40)
			state.Mate.Repos = append(state.Mate.Repos, hq.MateRepo{Name: "web", MainHead: &external})
			build.Parts = append(build.Parts[:1], hq.PreviewBuildPart{PreviewPart: hq.PreviewPart{Repo: tc.repo, Part: "webstage", Role: topology.PreviewCaller, Setup: "web", Calls: []string{"apistage"}}, AppVersionID: tc.kept})
			want := external
			if tc.repo == "code" {
				want = hqtest.PreviewMain
			}
			checkResumedCaller(t, state, build, want, tc.pass)
		})
	}
	t.Run("a complete saved end precedes source discovery", func(t *testing.T) {
		state := previewTestState(t, hqtest.Change(t, "state.previewBuild.building"))
		build := state.Mate.PreviewBuilds[0]
		caller := hq.PreviewPart{Repo: "web", Part: "webstage", Role: topology.PreviewCaller, Setup: "web", Calls: []string{"apistage"}}
		build.Parts = append(build.Parts[:1], hq.PreviewBuildPart{PreviewPart: caller})
		main := strings.Repeat("d", 40)
		end := ops.PreviewEnd{PreviewBuildFinish: hq.PreviewBuildFinish{
			TakeID: build.TakeID, Outcome: hq.PreviewBuildPassed,
			Repos: []hq.FinishRepo{{Repo: "code", Head: hqtest.PreviewHead, BuiltTree: reviewTestTree}},
			Parts: []hq.PreviewBuildPart{
				{PreviewPart: build.Parts[0].PreviewPart, Outcome: previewOK, Commit: hqtest.PreviewHead, Main: hqtest.PreviewMain, Service: "apic7", AppVersionID: "api"},
				{PreviewPart: caller, Outcome: previewOK, Commit: main, Main: main, Service: "webc7", AppVersionID: "web"},
			},
		}}
		d := previewTestDeps(t)
		var sent hq.PreviewBuildFinish
		d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
			if !strings.HasSuffix(req.URL.Path, "/finish") {
				t.Fatalf("unexpected request %s", req.URL.Path)
			}
			if err := json.NewDecoder(req.Body).Decode(&sent); err != nil {
				t.Fatal(err)
			}
			return previewTestAnswer(recordedReceipt(t, "finish.passed")), nil
		})
		observer := previewObserver{log: func(line string) { t.Log(line) }}
		if err := observer.execute(t.Context(), d, previewTestWork(state, build), &end); err != nil || !reflect.DeepEqual(sent, end.PreviewBuildFinish) {
			t.Fatalf("Finish = %+v, %v, want the saved end %+v", sent, err, end.PreviewBuildFinish)
		}
	})
}

func checkResumedCaller(t *testing.T, state previewStateFixture, build hq.PreviewBuild, want string, pass bool) {
	t.Helper()
	d := previewTestDeps(t)
	stage, svc := previewTestMain(), previewTestPreview()
	stage.ID, stage.Name = "web", "webstage"
	svc.Name, svc.Ports = "webc7", nil
	svc.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: "version"}
	mark := topology.PreviewMark{Number: 7, Part: stage.Name, Role: topology.PreviewCaller, App: "app"}
	version := platform.AppVersionEvent{ID: "version", Status: platform.AppVersionStatusActive.Status()}
	named := version
	name := ops.AppVersionName(previewCandidateName(build.ID, want, want))
	named.ServiceStackID, named.ProjectID, named.Name = svc.ID, "project", name
	if !pass {
		main := strings.Repeat("e", 40)
		named.Name = ops.AppVersionName(previewCandidateName(build.ID, main, main))
	}
	mock := d.client.(*platform.Mock)
	mock.WithServices([]platform.ServiceStack{previewTestMain(), stage, svc}).WithServiceEnv(svc.ID, []platform.ServiceEnvVar{{Key: topology.PreviewMarkKey, Content: mark.Encode()}}).
		WithServiceAppVersions(svc.ID, []platform.AppVersionEvent{version}).WithAppVersionEvents([]platform.AppVersionEvent{named})
	submits := &previewSubmission{Client: mock}
	d.client = submits
	kept := previewMarks(previewKept(build.Parts))
	hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
		_, reply := kept.answer(t, req)
		return reply, nil
	})
	work := previewTestWork(state, build)
	prepared, err := preparePreviewBuild(t.Context(), d, hqc, *work)
	if err != nil || len(prepared.bindings) != 2 {
		t.Fatalf("resumed parts = %+v, %v", prepared.bindings, err)
	}
	b := prepared.bindings[1]
	if !reflect.DeepEqual(b.part, build.Parts[1].PreviewPart) {
		t.Fatalf("resumed caller = %+v, want %+v", b.part, build.Parts[1].PreviewPart)
	}
	report := previewReport{hq: hqc, kept: previewKept(build.Parts), buildID: build.ID, last: hq.PreviewBuildProgress{TakeID: build.TakeID}, waits: &work.waits}
	run := previewRunOf(t.Context(), d, work, build.Repos, &report, prepared.values)
	run.plain = reviewTestSource{repository: "app/" + b.part.Repo, commit: want, yaml: "zerops: [{setup: web}]"}
	if got := run.from(b); got != (hq.BuildRepo{Repo: b.part.Repo, Main: want}) {
		t.Errorf("setup and vault source = %+v, want %s", got, want)
	}
	if got := ops.AppVersionName(run.candidate(b)); got != name {
		t.Fatalf("candidate = %s, want %s", got, name)
	}
	part, status, err := previewTestPass(t, &run, b, partUnread)
	if err != nil || submits.creates != 0 {
		t.Fatalf("caller = %+v, %v, created %d versions", part, err, submits.creates)
	}
	if pass {
		if status != partPassed || part.Main != want || part.Commit != want || part.AppVersionID != "version" {
			t.Errorf("caller = %+v, want a pass at %s", part, want)
		}
	} else if part.Outcome != reviewUnavailable || part.Commit != "" || part.Main != "" || part.AppVersionID != "" {
		t.Errorf("conflicting caller = %+v, want unavailable without a guessed commit", part)
	}
}
