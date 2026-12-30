package tools

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
)

type unreadPreviewMark struct{ *platform.Mock }

func (c unreadPreviewMark) GetServiceEnv(ctx context.Context, id string) ([]platform.ServiceEnvVar, error) {
	if id == "webc15-id" {
		return nil, context.DeadlineExceeded
	}
	return c.Mock.GetServiceEnv(ctx, id)
}

// witness: internal/ops/preview_service.go | return nil, readErr → return marked, readErr
func TestPreviewPass_MRMarks_AnUnreadMarkPreventsStopsAndDeletes(t *testing.T) {
	t.Parallel()
	api, web := runsTestService("apic15", 3000, "api"), runsTestService("webc15", 3000, "web")
	api.ProjectID, web.ProjectID = "project", "project"
	app := "app"
	for _, tc := range []struct {
		action, state, previews string
	}{
		{"StopService", hq.ChangeOpen, hq.PreviewsStop},
		{"DeleteService", hq.ChangeClosed, ""},
	} {
		for _, services := range [][]platform.ServiceStack{{api, web}, {web, api}} {
			t.Run(tc.action+"/"+services[0].Name, func(t *testing.T) {
				t.Parallel()
				mock := platform.NewMock().WithProject(&platform.Project{ID: "project"}).WithServices(slices.Clone(services)).
					WithServiceEnv(api.ID, previewTestMark(15, "apistage")).WithServiceEnv(web.ID, previewTestMark(15, "webstage"))
				for _, svc := range services {
					for _, verb := range []string{"stop", "delete"} {
						mock.WithProcess(&platform.Process{ID: "proc-" + verb + "-" + svc.ID, Status: platform.ProcessStatusFinished})
					}
				}
				change := hq.MateChange{Number: 15, State: tc.state, Previews: tc.previews, AcceptedVersion: 1, Repos: []hq.ChangeRepo{{Repo: "api"}, {Repo: "web"}}}
				read := hq.HeardMateRead(hq.MateFacts{AppID: &app, Changes: []hq.MateChange{change}, PreviewBuilds: []hq.PreviewBuild{}})
				d := devGitDeps{client: unreadPreviewMark{mock}, stateDir: t.TempDir(), rt: runtime.Info{ProjectID: "project"}}
				lines, _ := previewPass(t.Context(), d, read, nil, func() {})
				if len(lines) != 1 || !strings.Contains(lines[0], web.Name) || mock.CallCount("StopService")+mock.CallCount("DeleteService") != 0 {
					t.Fatalf("unread mark: %d stops, %d deletes, %v", mock.CallCount("StopService"), mock.CallCount("DeleteService"), lines)
				}
				d.client = mock
				previewPass(t.Context(), d, read, nil, func() {})
				if n := mock.CallCount(tc.action); n != 2 {
					t.Fatalf("complete read: %d calls to %s, want 2", n, tc.action)
				}
			})
		}
	}
}

// witness: internal/ops/preview_service.go | previews, err := ReadPreviewMarks(ctx, client, services) → previews, err := ReadPreviewServices(ctx, client, services)
func TestSubdomainTool_RBMarks_AnUnreadMarkLeavesKnownPreviewsInTheClose(t *testing.T) {
	t.Parallel()
	api, web := runsTestService("apic15", 3000, "api"), runsTestService("webc15", 3000, "web")
	api.ProjectID, web.ProjectID = "project", "project"
	for _, services := range [][]platform.ServiceStack{{api, web}, {web, api}} {
		mock := platform.NewMock().WithProject(&platform.Project{ID: "project"}).WithServices(services).
			WithServiceEnv(api.ID, previewTestMark(15, "apistage")).
			WithProcess(&platform.Process{ID: "proc-subdomain-disable-" + api.ID, Status: platform.ProcessStatusFinished})
		left := switchPreviewsOf(t.Context(), unreadPreviewMark{mock}, hq.Identity{}, "project", t.TempDir(), "apistage", actionDisable)
		if n := mock.CallCount("DisableSubdomainAccess"); n != 1 || len(left) != 1 || !strings.Contains(left[0], web.Name) {
			t.Errorf("closed %d previews, warnings %v", n, left)
		}
	}
}
