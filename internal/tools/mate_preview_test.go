package tools

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// previewStageBuilds is a project whose stage builds end by themselves.
type previewStageBuilds struct {
	platform.Client
	ends map[string]time.Time
	// lagging is the process the list still shows running after its end.
	lagging string
}

func (b previewStageBuilds) process(stage string, listed bool) platform.Process {
	status := platform.ProcessStatusFinished
	if time.Now().Before(b.ends[stage]) || listed && stage == b.lagging {
		status = platform.ProcessStatusRunning
	}
	return platform.Process{ID: stage, ActionName: "stack.build", Status: status, ServiceStacks: []platform.ServiceStackRef{{ID: stage}}}
}

func (b previewStageBuilds) GetProcess(_ context.Context, id string) (*platform.Process, error) {
	process := b.process(id, false)
	return &process, nil
}

func (b previewStageBuilds) GetProjectProcessesDirect(context.Context, string) ([]platform.Process, error) {
	return []platform.Process{b.process("apistage", true), b.process("webstage", true)}, nil
}

func (b previewStageBuilds) ListServicesDirect(context.Context, string) ([]platform.ServiceStack, error) {
	services := make([]platform.ServiceStack, 0, 2)
	for _, stage := range []string{"apistage", "webstage"} {
		version := "old"
		if !time.Now().Before(b.ends[stage]) {
			version = "new"
		}
		services = append(services, platform.ServiceStack{ID: stage, Name: stage,
			ActiveAppVersion: &platform.ActiveAppVersionDigest{ID: version, Source: "GIT", Built: true}})
	}
	return services, nil
}

// non-parallel: the publisher finds the status file through the process environment.
// witness: internal/tools/mate_preview.go | if got.err != nil { → if got.err == nil {
func TestMatePreview_RBPreviewFollow_PublishesWhenTheProcessEnds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	t.Setenv(mate.EnvStatusFile, path)
	stateDir := t.TempDir()
	if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{Hostname: "dev", HQ: &workflow.HQRepoRef{AppID: "app", Repo: "code"},
		Stages: []topology.StageRef{{Hostname: "apistage"}, {Hostname: "webstage"}}}); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		defer time.Sleep(previewFollowBound) // a follow ends by its bound
		started := time.Now()
		builds := previewStageBuilds{lagging: "apistage", ends: map[string]time.Time{
			"apistage": started.Add(time.Minute), "webstage": started.Add(18 * time.Minute)}}
		stopped, cancel := context.WithCancel(t.Context())
		cancel()
		publishMatePreview(stopped, builds, "project", stateDir, runtime.Info{MateEnabled: true})
		newID := "new"
		for _, step := range []struct {
			at       time.Duration
			api, web *string
		}{{0, nil, nil}, {2 * time.Minute, &newID, nil}, {19 * time.Minute, &newID, &newID}} {
			time.Sleep(step.at - time.Since(started))
			synctest.Wait()
			status, err := mate.ReadStatus(path)
			want := []mate.PreviewStage{{Repo: "code", Part: "apistage", AppVersionID: step.api}, {Repo: "code", Part: "webstage", AppVersionID: step.web}}
			if err != nil || status.Preview == nil || !reflect.DeepEqual(*status.Preview, want) {
				t.Fatalf("after %s the status file holds %+v (%v), want %s", step.at, status.Preview, err, previewSetText(want))
			}
		}
	})
}
