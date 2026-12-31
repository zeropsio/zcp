package ops

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

type stoppingPreview struct {
	*platform.Mock
	process, version string
	started          *platform.Process
	ignoreFirst      bool
}

func (s *stoppingPreview) CancelProcess(ctx context.Context, id string) (*platform.Process, error) {
	s.process += id
	if s.started != nil {
		s.WithProcess(s.started)
		s.started = nil
		return nil, &platform.PlatformError{Code: platform.ErrAPIError, APICode: "processIsAlreadyRunning"}
	}
	return s.finish(ctx, id), nil
}

func (s *stoppingPreview) CancelAppVersionBuild(ctx context.Context, id string) error {
	s.version += id
	if !s.ignoreFirst || s.version != id {
		s.finish(ctx, "process-"+id)
	}
	return nil
}

func (s *stoppingPreview) finish(ctx context.Context, id string) *platform.Process {
	p, err := s.GetProcess(ctx, id)
	if err != nil {
		return nil
	}
	p.Status = platform.ProcessStatusCanceled
	s.WithProcess(p)
	return p
}

// witness: internal/ops/preview_stop.go | p.AppVersion.ID != id { → p.AppVersion.ID == "" {
// witness: internal/ops/preview_stop.go | active.ID == id → active.ID != id
// witness: internal/ops/preview_stop.go | say("Zerops accepted the cancellation request") → say("Zerops accepted the cancellation request"); return true
// witness: internal/ops/preview_stop.go | say("Zerops is building the upload") → say("Zerops is building the upload"); return
// witness: internal/ops/preview_stop.go | say("cannot verify the preview version") → say("cannot verify the preview version"); return
func TestStopPreview_SLStop_OnlyTheOwnedBuildCanBeCancelled(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, process, version string
		deletes                int
	}{
		{"pending", "process-one", "", 0},
		{"starts", "process-one", "one", 0},
		{"starts deploying", "process-one", "", 0},
		{"still pending", "process-oneprocess-one", "", 0},
		{"starts elsewhere", "process-one", "", 0},
		{"running", "", "one", 0},
		{"first accepted without effect", "", "oneone", 0},
		{"versions answer later", "", "one", 0},
		{"legacy name", "", "one", 0},
		{"legacy upload", "", "", 1},
		{"upload already building", "", "one", 2},
		{"legacy mismatch", "", "", 0},
		{"already active", "", "", 0},
		{"becomes active", "", "one", 0},
		{"other version", "", "", 0},
		{"other service", "", "", 0},
		{"other action", "", "", 0},
		{"terminal", "", "", 0},
		{"deploying", "", "", 0},
		{"unknown phase", "", "", 0},
		{"no service", "", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				svc := platform.ServiceStack{ID: "preview", ProjectID: "project", ActiveAppVersion: &platform.ActiveAppVersionDigest{ID: "old"}}
				p := previewBuildProcess("one", platform.ProcessStatusRunning, "")
				p.AppVersion.Status = platform.BuildStatusBuilding.Status()
				current := p
				v := *p.AppVersion
				current.AppVersion = &v
				kept := "one"
				switch tc.name {
				case "pending", "starts", "starts deploying", "still pending", "starts elsewhere":
					current.Status = platform.ProcessStatusPending
				case "already active":
					svc.ActiveAppVersion.ID = "one"
				case "legacy name", "legacy upload":
					kept = ""
				case "legacy mismatch":
					kept = ""
					p.AppVersion.Name = AppVersionName("foreign")
				case "other version":
					v.ID = "two"
				case "other service":
					current.ServiceStacks = []platform.ServiceStackRef{{ID: "other"}}
				case "other action":
					current.ActionName = "stack.stop"
				case "terminal":
					current.Status = platform.ProcessStatusFinished
				case "deploying":
					v.Status = platform.BuildStatusDeploying.Status()
				case "unknown phase":
					v.Status = platform.ReadVersionStatus("future")
				case "no service":
					svc.ID = "unborn"
				}
				client := &stoppingPreview{Mock: platform.NewMock().WithService(&svc).WithProcess(&current).WithProjectProcesses([]platform.Process{p})}
				if current.Status == platform.ProcessStatusPending && tc.name != "pending" {
					client.started = &p
					switch tc.name {
					case "starts deploying":
						p.AppVersion.Status = platform.BuildStatusDeploying.Status()
					case "still pending":
						p.Status = platform.ProcessStatusPending
					case "starts elsewhere":
						p.ServiceStacks = []platform.ServiceStackRef{{ID: "other"}}
					}
				}
				if tc.name == "legacy upload" {
					svc.ActiveAppVersion = nil
					upload := platform.AppVersionEvent{ID: "one", ServiceStackID: "preview", Name: AppVersionName("candidate"), Status: platform.AppVersionStatusUploading.Status()}
					client.WithService(&svc).WithProjectProcesses(nil).WithServiceAppVersions("preview", []platform.AppVersionEvent{upload}).WithAppVersionEvents([]platform.AppVersionEvent{upload})
				}
				if tc.name == "upload already building" {
					upload := platform.AppVersionEvent{ID: "one", ServiceStackID: "preview", Name: AppVersionName("candidate"), Status: platform.AppVersionStatusUploading.Status()}
					client.WithProjectProcesses(nil).WithServiceAppVersions("preview", []platform.AppVersionEvent{upload}).
						WithError("DeleteAppVersion", &platform.PlatformError{Code: platform.ErrAPIError, APICode: "appVersionIsBeingBuilt"})
					time.AfterFunc(7*time.Second, func() { client.WithProjectProcesses([]platform.Process{p}) })
				}
				client.ignoreFirst = tc.name == "first accepted without effect"
				if tc.name == "becomes active" {
					client.ignoreFirst = true
					time.AfterFunc(time.Second, func() {
						active := svc
						active.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: "one"}
						client.WithService(&active)
					})
				}
				if tc.name == "versions answer later" {
					client.WithError("ListServiceAppVersions", context.DeadlineExceeded)
					time.AfterFunc(7*time.Second, func() { client.WithError("ListServiceAppVersions", nil) })
				}
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				StopPreviewVersion(ctx, client, "project", "preview", "candidate", kept, func(id, msg string) { t.Log(id, msg) })
				if ctx.Err() != nil {
					t.Fatal("withdrawal exhausted the minute")
				}
				if client.process != tc.process || client.version != tc.version || client.CallCount("DeleteAppVersion") != tc.deletes {
					t.Fatalf("cancel process %q, version %q, deletes %d", client.process, client.version, client.CallCount("DeleteAppVersion"))
				}
			})
		})
	}
}
