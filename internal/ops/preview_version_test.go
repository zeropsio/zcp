package ops

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

type previewUpload struct {
	*platform.Mock
	win string
}

func (c previewUpload) Open(context.Context, string, string) (CommitSource, error) {
	if c.win == "during settle" {
		c.WithProjectProcesses([]platform.Process{previewBuildProcess("old", platform.ProcessStatusRunning, "")})
	}
	return CommitSource{Archive: io.NopCloser(strings.NewReader("source"))}, nil
}

func (c previewUpload) DeleteAppVersion(ctx context.Context, id string) error {
	if err := c.Mock.DeleteAppVersion(ctx, id); err != nil {
		return err
	}
	if c.win == "during delete" || c.win == "replacement race" {
		c.WithProjectProcesses([]platform.Process{previewBuildProcess(id, platform.ProcessStatusRunning, "")})
		return &platform.PlatformError{Code: platform.ErrAPIError, APICode: "appVersionIsBeingBuilt"}
	}
	return nil
}

func previewBuildProcess(id, status, code string) platform.Process {
	return platform.Process{ID: "process-" + id, ActionName: actionStackBuild, Status: status, ErrorCode: code, ServiceStacks: []platform.ServiceStackRef{{ID: "preview"}}, AppVersion: &platform.ProcessAppVersion{ID: id, Name: AppVersionName("candidate")}}
}

// witness: internal/ops/preview_version.go | if unknown != nil { → if unknown != nil && kept != "" {
// witness: internal/ops/preview_version.go | if platform.AppVersionRefusal(err) == platform.VersionBeingBuilt { → if platform.AppVersionRefusal(err) == platform.VersionMissing {
// witness: internal/ops/preview_version.go | if kept != "" && !v.Status.Is(platform.AppVersionStatusUploading) { → if kept != "" {
// witness: internal/ops/preview_version.go | if kept == "" && out.cut != "" { → if kept != "" && out.cut != "" {
// witness: internal/ops/preview_version.go | if v.Status.Is(platform.AppVersionStatusUploading) && !strings.HasPrefix(named.Name, topology.AppVersionPrefix) { → if v.Status.Is(platform.AppVersionStatusUploading) || !strings.HasPrefix(named.Name, topology.AppVersionPrefix) {
func TestPreviewVersion_SLUpload_OnlyAClosedUploadAllowsCreation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		action           PreviewAction
		deletes, creates int
		wantErr          bool
	}{
		{"search behind", PreviewWait, 0, 0, true},
		{"foreign", PreviewWait, 0, 0, false},
		{"owned", PreviewCreate, 1, 1, false},
		{"replacement", PreviewReplace, 1, 1, false},
		{"foreign replacement", PreviewWait, 0, 0, false},
		{"earlier check", PreviewCreate, 0, 1, false},
		{"earlier check replacement", PreviewReplace, 0, 1, false},
		{"replacement race", PreviewFollow, 1, 0, false},
		{"legacy replacement", PreviewCreate, 1, 1, false},
		{"legacy building", PreviewWait, 0, 0, false},
		{"lost delete", PreviewWait, 1, 0, true},
		{"during settle", PreviewFollow, 0, 0, false},
		{"during delete", PreviewFollow, 1, 0, false},
		{"kept", PreviewAsk, 0, 0, false},
		{"incomplete", PreviewWait, 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			v := platform.AppVersionEvent{ID: "old", ServiceStackID: "preview", Status: platform.AppVersionStatusUploading.Status()}
			mock := platform.NewMock().WithService(&platform.ServiceStack{ID: "preview", ProjectID: "project"}).WithServiceAppVersions("preview", []platform.AppVersionEvent{v})
			v.Name = AppVersionName("candidate")
			if tc.name == "foreign" || tc.name == "foreign replacement" {
				v.Name = "someone else's"
			}
			if strings.HasPrefix(tc.name, "earlier check") {
				v.Name = AppVersionName("other")
			}
			if tc.name != "search behind" {
				mock.WithAppVersionEvents([]platform.AppVersionEvent{v})
			}
			kept := ""
			switch tc.name {
			case "replacement", "foreign replacement", "earlier check replacement", "replacement race", "legacy replacement", "legacy building":
				failed := platform.AppVersionEvent{ID: "failed", Status: platform.BuildStatusBuildFailed.Status(), Sequence: 1}
				v.Sequence = 2
				if tc.name == "legacy building" {
					v.Status = platform.BuildStatusBuilding.Status()
				}
				mock.WithProjectProcesses([]platform.Process{previewBuildProcess("failed", platform.ProcessStatusFailed, "500")}).
					WithServiceAppVersions("preview", []platform.AppVersionEvent{v, failed})
				if !strings.HasPrefix(tc.name, "legacy") {
					kept = failed.ID
				}
			case "lost delete":
				mock.WithError("DeleteAppVersion", errors.New("answer lost"))
			case "kept":
				kept = "old"
			case "incomplete":
				kept = "old"
				mock.WithError("ListServiceAppVersions", errors.New("second page lost"))
			}
			client := previewUpload{mock, tc.name}
			found, _, err := PreparePreview(t.Context(), client, "project", client, CommitDeployRequest{ServiceID: "preview", Commit: "candidate", Setup: "api", Repository: "app/code"}, kept, true)
			if (err != nil) != tc.wantErr || found.Action != tc.action || mock.CallCount("DeleteAppVersion") != tc.deletes || mock.CallCount("CreateAppVersion") != tc.creates || (tc.action == PreviewFollow || tc.name == "legacy building") && found.Version.ID != v.ID {
				t.Fatalf("decision %+v, %v, deleted %d and created %d", found, err, mock.CallCount("DeleteAppVersion"), mock.CallCount("CreateAppVersion"))
			}
		})
	}
}

// witness: internal/ops/preview_version.go | if v.Status.Cancelled() { → if v.Status.Failed() {
// witness: internal/ops/process_outcome.go | if newest == nil || created.After(at) { → if newest == nil || created.Before(at) {
func TestPreviewVersion_SLReplace_OnlyTheNewestFailureOfThisVersionCounts(t *testing.T) {
	t.Parallel()
	internal := previewBuildProcess("one", platform.ProcessStatusFailed, "500")
	internal.Created = "2026-12-29T11:00:00Z"
	ordinary := previewBuildProcess("one", platform.ProcessStatusFailed, "buildFailed")
	ordinary.Created = "2026-12-29T12:00:00Z"
	other := previewBuildProcess("other", platform.ProcessStatusFailed, "internalServerError")
	for _, tc := range []struct {
		name      string
		status    platform.VersionStatus
		processes []platform.Process
		want      PreviewAction
	}{
		{"internal", platform.BuildStatusBuildFailed.Status(), []platform.Process{internal}, PreviewReplace},
		{"cancelled", platform.AppVersionStatusCanceled.Status(), []platform.Process{internal}, PreviewFailed},
		{"newer ordinary", platform.BuildStatusBuildFailed.Status(), []platform.Process{internal, ordinary}, PreviewFailed},
		{"different part", platform.BuildStatusBuildFailed.Status(), []platform.Process{other}, PreviewFailed},
		{"waiting", platform.AppVersionStatusUploading.Status(), nil, PreviewAsk},
		{"missing", platform.VersionStatus{}, nil, PreviewCreate},
		{"process only", platform.VersionStatus{}, []platform.Process{ordinary}, PreviewWait},
	} {
		var versions []platform.AppVersionEvent
		if tc.status.Known() {
			versions = []platform.AppVersionEvent{{ID: "one", Status: tc.status}}
		}
		got, err := previewVersion(t.Context(), platform.NewMock(), "project", &platform.ServiceStack{ID: "preview"}, versions, tc.processes, "candidate", "one")
		if err != nil || got.Action != tc.want {
			t.Errorf("%s returned %+v, %v, want %v", tc.name, got, err, tc.want)
		}
	}
}
