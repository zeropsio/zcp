package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

const versionTestMenu = `{"service":"api","page":"menu","label":"Lunch menu","purpose":"app","path":"/"}` + "\n"

// Every deploy zcp makes of a part a person opens says the pages of the tree
// it built, so what they open is called the same in the Draft, in the change's
// preview and on main; a build whose answer was lost may run, so it says them too.
// witness: internal/ops/commit_deploy.go | Commit: req.Commit, PageFile: opened.PageFile}, true, err → Commit: req.Commit}, true, err
// witness: internal/tools/preview_pass.go | ops.RecordVersionPages(ctx, d.stateDir, s.svc.ID, s.setup, result) → ops.RecordVersionPages(ctx, d.stateDir, s.svc.ID, "", result)
// witness: internal/tools/standup_pooled.go | ops.RecordVersionPages(ctx, d.batch.stateDir, svc.ID, s.setup, res) → ops.RecordVersionPages(ctx, d.batch.stateDir, svc.ID, "", res)
// witness: internal/tools/review_build_run.go | ops.RecordVersionPages(ctx, r.d.stateDir, part.svc.ID, part.binding.part.Setup, res) → ops.RecordVersionPages(ctx, r.d.stateDir, part.svc.ID, "", res)
// witness: internal/tools/mate_runs.go | return v.AppVersionID == run.AppVersionID }) → return v.AppVersionID != "" })
// witness: internal/tools/mate_runs.go | &mate.RunPagesAt{Commit: *run.Commit} → nil
func TestMateRuns_MRVersionPages_APreviewAndMainSayThePagesTheirVersionWasBuiltWith(t *testing.T) {
	// non-parallel: the HTTP readiness wait's bounds are the package's.
	restore := ops.OverrideHTTPReadyConfigForTest(time.Millisecond, 50*time.Millisecond)
	defer restore()
	commit := strings.Repeat("c", 40)
	source := reviewTestSource{yaml: "zerops: [{setup: api}]", pageFile: versionTestMenu}
	version := "av-apistage-id-" + ops.AppVersionName(commit)
	stageMock := func(stage *platform.ServiceStack, lost error) *platform.Mock {
		stage.ProjectID = "project"
		return platform.NewMock().WithError("BuildAndDeployAppVersion", lost).WithProject(&platform.Project{ID: "project", SubdomainHost: runsTestSubdomainHost}).
			WithServices([]platform.ServiceStack{*stage}).WithService(stage).
			WithProcess(&platform.Process{ID: "build-" + version, Status: platform.ProcessStatusFinished}).
			WithServiceAppVersions(stage.ID, []platform.AppVersionEvent{{ID: version, ServiceStackID: stage.ID, Status: platform.AppVersionStatusActive.Status()}})
	}
	pair := runsTestPair("api", "apipool", "apistage")
	for _, tc := range []struct {
		name   string
		deploy func(t *testing.T, stateDir string, lost error) (svc platform.ServiceStack, version string)
	}{
		{"the preview pass brings main to its preview", func(t *testing.T, stateDir string, lost error) (platform.ServiceStack, string) {
			t.Helper()
			stage := runsTestService("apistage", 3000, "v-older")
			d := devGitDeps{client: stageMock(&stage, lost), stateDir: stateDir, rt: runtime.Info{ProjectID: "project"}}
			if _, err := (mainStage{svc: &stage, setup: "api", repo: "code", main: commit, gained: gainedIn(t.TempDir())}).deploy(t.Context(), d, source, "app"); !errors.Is(err, lost) {
				t.Fatal(err)
			}
			return stage, version
		}},
		{"the stand-up builds main's preview", func(t *testing.T, stateDir string, lost error) (platform.ServiceStack, string) {
			t.Helper()
			stage := runsTestService("apistage", 3000, "v-older")
			d := standupDeps{batch: batchDeployer{client: stageMock(&stage, lost), httpClient: okHTTP, projectID: "project", stateDir: stateDir}, source: source}
			of := &standupPair{repository: "app/code", pair: workflow.MateTierPair{RepoName: "api", Dev: workflow.MateTierRuntime{Hostname: "apipool"}}}
			service := pooledService{pair: of, host: "apistage", kind: mate.RowStage, setup: "api"}
			rows := newStandupVerdictRows(newStandupStatus(filepath.Join(t.TempDir(), "status.json")), []pooledService{service})
			if end := d.commitDeployOne(t.Context(), of, service, &stage, commit, nil, rows, newStandupProgress(nil)); lost == nil && !end.started {
				t.Fatal("the deploy of main to apistage did not start")
			}
			return stage, version
		}},
		{"an Accept builds the change's preview", func(t *testing.T, stateDir string, lost error) (platform.ServiceStack, string) {
			t.Helper()
			d := previewTestDeps(t)
			d.stateDir = stateDir
			d.client.(*platform.Mock).WithError("BuildAndDeployAppVersion", lost)
			hqc := previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
				_, reply := previewAnswerProgress(t, req)
				return reply, nil
			})
			report := previewReport{hq: hqc, buildID: "build-1", waits: &previewWaits{}, last: hq.PreviewBuildProgress{TakeID: "take-1"}}
			run := previewTestRun(t, d, &report, source)
			svc, binding := previewTestPreview(), previewTestBinding()
			part := previewPart{binding: binding, svc: &svc, result: &hq.PreviewBuildPart{PreviewPart: binding.part}}
			part.source = run.readySource(&part)
			if seen, err := run.submit(t.Context(), &part); err != nil || (seen == submitAccepted) != (lost == nil) {
				t.Fatalf("submit = %v, %v", seen, err)
			}
			return svc, "av-" + svc.ID + "-" + previewTestVersion
		}},
	} {
		for _, lost := range []error{nil, platform.NewPlatformError(platform.ErrZeropsWriteUncertain, "the stage did not answer", "")} {
			t.Run(fmt.Sprintf("%s, lost answer %t", tc.name, lost != nil), func(t *testing.T) {
				stateDir := t.TempDir()
				if err := workflow.WriteServiceMeta(stateDir, pair); err != nil {
					t.Fatal(err)
				}
				svc, built := tc.deploy(t, stateDir, lost)
				pagesOf := func(active string) string {
					svc.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: active}
					read := mateRunsRead{metas: []*workflow.ServiceMeta{pair}, services: []platform.ServiceStack{svc},
						failed: map[string]bool{}, unread: map[string]bool{}, names: map[string]string{svc.ID: "zcp " + commit}}
					read.pages, _ = ops.ReadVersionPages(stateDir)
					run := mate.RunMain
					if svc.Name != "apistage" {
						run = mate.RunPreview
						read.records = map[string]ops.PreviewRecord{svc.ID: {AppVersionID: active, Commit: hqtest.PreviewHead}}
						read.previews = []ops.PreviewService{{Service: svc, Mark: runsTestMark("apistage", topology.PreviewChanged)}}
					}
					runs := mateRunsOf(read, nil)
					if len(runs) != 1 || runs[0].Slot != run {
						t.Fatalf("runs = %+v, want one %s", runs, run)
					}
					if at := runs[0].PagesAt; at != nil && (runs[0].Commit == nil || at.Commit != *runs[0].Commit) {
						t.Fatalf("pages read at %s, want at the commit it runs", at.Commit)
					}
					raw, err := json.Marshal([]any{runs[0].Pages, runs[0].PagesAt != nil})
					if err != nil {
						t.Fatal(err)
					}
					return string(raw)
				}
				want := `[{"state":"described","pages":[{"key":"menu","label":"Lunch menu","purpose":"app","path":"/"}]},true]`
				if got := pagesOf(built); !reflect.DeepEqual(runsJSON(t, json.RawMessage(got)), runsJSON(t, json.RawMessage(want))) {
					t.Errorf("on the version it built: pages %s, want %s", got, want)
				}
				if got := pagesOf("v-other"); got != `[{"state":"unknown"},false]` && got != `[null,false]` {
					t.Errorf("on a version zcp holds no pages of: pages %s, want none said", got)
				}
			})
		}
	}
}
