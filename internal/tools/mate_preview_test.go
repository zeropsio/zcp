package tools

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"testing/synctest"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// witness: internal/tools/mate_preview.go | p.publish(ctx, nil) → p.publish(ctx, []string{"apistage"})
func TestMatePreview_RBPreviewPush_PublishesWhatZeropsPushes(t *testing.T) {
	t.Parallel()
	path, stateDir := filepath.Join(t.TempDir(), "status.json"), t.TempDir()
	if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{Hostname: "apidev", HQ: &workflow.HQRepoRef{AppID: "app", Repo: "code"},
		Stages: []topology.StageRef{{Hostname: "apistage"}}}); err != nil {
		t.Fatal(err)
	}
	stage := func(version string) []platform.ServiceStack {
		return []platform.ServiceStack{{ID: "stage", Name: "apistage", ActiveAppVersion: &platform.ActiveAppVersionDigest{ID: version, Source: "GIT", Built: true}}}
	}
	redeploy := platform.Process{ID: "redeploy", ActionName: "stack.deploy.backup", Status: platform.ProcessStatusRunning,
		ServiceStacks: []platform.ServiceStackRef{{ID: "stage"}}}
	ended := redeploy
	ended.Status = platform.ProcessStatusFinished
	mock := platform.NewMock().WithServices(stage("replaced"))
	p := matePreview{client: mock, projectID: "project", stateDir: stateDir, statusPath: path, log: func(line string) { t.Error(line) }}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		wakes := make(chan struct{})
		go p.keep(ctx, func(context.Context) <-chan struct{} { return wakes })
		older := "older"
		// A person redeploys an older version in Zerops: zcp started neither push.
		for _, step := range []struct {
			name     string
			process  platform.Process
			services []platform.ServiceStack
			want     *string
		}{
			{"the redeploy runs", redeploy, stage("replaced"), nil},
			{"the redeploy ended", ended, stage(older), &older},
		} {
			mock.WithProjectProcesses([]platform.Process{step.process}).WithServices(step.services)
			wakes <- struct{}{}
			synctest.Wait()
			status, err := mate.ReadStatus(path)
			want := []mate.PreviewStage{{Repo: "code", Part: "apistage", AppVersionID: step.want}}
			if err != nil || status.Preview == nil || !reflect.DeepEqual(*status.Preview, want) {
				t.Fatalf("%s: the status file holds %+v (%v), want %s", step.name, status.Preview, err, previewSetText(want))
			}
		}
	})
}
