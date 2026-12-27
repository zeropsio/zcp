package ops

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/platform/version_status.go | e.Build.PipelineFailed != nil && e.Build.PipelineStart == nil → e.Build.PipelineStart != nil
func TestEvents_EVStart_ABuildThatNeverStartedBlamesNoContainer(t *testing.T) {
	t.Parallel()
	at := "2026-01-01T00:00:00Z"
	// Sequences 1 and 3 of e2e/recordings/service-stack-app-version.json.
	for source, build := range map[string]*platform.BuildInfo{
		"GIT": {PipelineFailed: &at},
		"CLI": {PipelineStart: &at, PipelineFailed: &at},
	} {
		client := platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc", Name: "stage"}}).
			WithServiceAppVersions("svc", []platform.AppVersionEvent{{ID: "v1", ServiceStackID: "svc", Source: source, Created: at,
				Status: platform.BuildStatusBuildFailed.Status(), Build: build}}).
			WithLogAccess(&platform.LogAccess{})
		result, err := Events(t.Context(), client, platform.NewMockLogFetcher(), "project", "stage", 10)
		if err != nil {
			t.Fatal(err)
		}
		event := result.Events[0]
		started := source == "CLI"
		if strings.Contains(event.FailureCause, "before it started") == started ||
			strings.Contains(event.SuggestedAction, "run.envVariables") != started {
			t.Errorf("%s: cause %q, advice %q", source, event.FailureCause, event.SuggestedAction)
		}
	}
}

// witness: internal/ops/events.go | appVersionCandidates[i].Name = names[appVersionCandidates[i].ID] → appVersionCandidates[i].Name = names[""]
func TestEvents_EVName_ServiceVersionsNameTheirHeads(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, processID, version, want string
	}{
		{"review head", "v1", "zcp abcdef123", "zcp abcdef123"},
		{"branch", "v1", "main 1234567", "main 1234567"},
		{"another version", "other", "zcp wrong", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc", Name: "stage"}}).
				WithServiceAppVersions("svc", []platform.AppVersionEvent{{ID: "v1", Status: platform.AppVersionStatusActive.Status()}}).
				WithProjectProcesses([]platform.Process{{ActionName: "stack.build", AppVersion: &platform.ProcessAppVersion{ID: tc.processID, Name: tc.version}}})
			result, err := Events(context.Background(), client, nil, "project", "stage", 10)
			if err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			var answer struct {
				AppVersions []struct {
					Name string `json:"name"`
				} `json:"appVersions"`
			}
			if err := json.Unmarshal(body, &answer); err != nil {
				t.Fatal(err)
			}
			if len(answer.AppVersions) != 1 || answer.AppVersions[0].Name != tc.want {
				t.Errorf("versions = %s, want name %q", body, tc.want)
			}
		})
	}
}
