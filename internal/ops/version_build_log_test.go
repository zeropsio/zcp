package ops

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

type unavailableAlertFetcher struct{}

func (unavailableAlertFetcher) FetchLogs(_ context.Context, _ *platform.LogAccess, params platform.LogFetchParams) ([]platform.LogEntry, error) {
	if params.ServiceID != "" {
		return nil, errors.New("alerts unavailable")
	}
	return nil, nil
}

// witness: internal/ops/build_logs.go | if versions[i].ID == versionID { → if versions[i].ID != versionID {
func TestVersionBuildLog_VBL1_ReadsOnlyTheNamedVersion(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, stage, version string
		want                 []string
		wantError            bool
	}{
		{"private older version", "stage", "old", []string{"old failure"}, false},
		{"public older version", "stage.example", "old", []string{"old failure"}, false},
		{"newer version", "stage", "new", []string{"new failure"}, false},
		{"missing version", "stage", "missing", nil, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client := platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc", Name: "stage"}}).
				WithPublicHTTPRoutings(platform.PublicHTTPRouting{Domains: []platform.PublicHTTPDomain{{Name: "stage.example"}}, Locations: []platform.PublicHTTPLocation{{ServiceID: "svc"}}}).
				WithServiceAppVersions("svc", []platform.AppVersionEvent{{ID: "new"}, {ID: "old"}}).
				WithLogAccess(&platform.LogAccess{URL: "https://logs.example"})
			fetcher := platform.NewMockLogFetcher().WithEntries([]platform.LogEntry{
				{Facility: "local0", Tag: "zbuilder@new", Message: "new failure"},
				{Facility: "local0", Tag: "zbuilder@old", Message: "old failure"},
			})
			got, err := FetchVersionBuildLogs(context.Background(), client, fetcher, "p1", tt.stage, tt.version, 100)
			if (err != nil) != tt.wantError || !slices.Equal(got, tt.want) {
				t.Errorf("lines = %q, error = %v; want %q, error %v", got, err, tt.want, tt.wantError)
			}
		})
	}
}

// witness: internal/ops/build_logs.go | projectID, event, "", limit, true) → projectID, event, "", limit)
func TestVersionBuildLog_VBL2_SeparatesUnavailableReadsFromEmptyLogs(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, failMethod     string
		logError, alertError bool
		wantError            bool
	}{
		{"empty", "", false, false, false},
		{"version list failed", "ListServiceAppVersions", false, false, true},
		{"search unavailable", "SearchAppVersions", false, false, false},
		{"log access failed", "GetProjectLog", false, false, true},
		{"log backend failed", "", true, false, true},
		{"build alerts failed", "", false, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			event := platform.AppVersionEvent{ID: "v1", Build: &platform.BuildInfo{}}
			if tt.alertError {
				stack, started := "build-svc", "2026-11-26T20:00:00Z"
				event.Build = &platform.BuildInfo{ServiceStackID: &stack, PipelineStart: &started}
			}
			client := platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc", Name: "stage"}}).
				WithServiceAppVersions("svc", []platform.AppVersionEvent{event}).
				WithLogAccess(&platform.LogAccess{URL: "https://logs.example"})
			if tt.failMethod != "" {
				client.WithError(tt.failMethod, errors.New("unavailable"))
			}
			fetcher := platform.NewMockLogFetcher()
			if tt.logError {
				fetcher.WithError(errors.New("unavailable"))
			}
			var source platform.LogFetcher = fetcher
			if tt.alertError {
				source = unavailableAlertFetcher{}
			}
			got, err := FetchVersionBuildLogs(context.Background(), client, source, "p1", "stage", "v1", 100)
			if len(got) != 0 || (err != nil) != tt.wantError {
				t.Errorf("lines = %q, error = %v; want error %v", got, err, tt.wantError)
			}
		})
	}
}

// witness: internal/ops/build_logs.go | if !strings.EqualFold(strings.TrimSuffix(domain.Name, "."), strings.TrimSuffix(stage, ".")) { → if strings.EqualFold(strings.TrimSuffix(domain.Name, "."), strings.TrimSuffix(stage, ".")) {
func TestVersionBuildLog_VBL3_UsesOnlyTheNamedPublicStageRouting(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, stage string
		want        []string
		wantError   bool
	}{
		{"matched host", "stage.example", []string{"stage-svc"}, false},
		{"absent host", "absent.example", nil, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			client := platform.NewMock().WithPublicHTTPRoutings(
				platform.PublicHTTPRouting{Domains: []platform.PublicHTTPDomain{{Name: "other.example"}}, Locations: []platform.PublicHTTPLocation{{ServiceID: "other-svc"}}},
				platform.PublicHTTPRouting{Domains: []platform.PublicHTTPDomain{{Name: "stage.example"}}, Locations: []platform.PublicHTTPLocation{{ServiceID: "stage-svc"}}},
			)
			got, err := stageServiceIDs(context.Background(), client, "p1", tt.stage)
			if !slices.Equal(got, tt.want) || (err != nil) != tt.wantError {
				t.Errorf("services = %q, error = %v; want %q, error %v", got, err, tt.want, tt.wantError)
			}
			if err != nil && !strings.Contains(err.Error(), "stage") {
				t.Errorf("error does not name the stage: %v", err)
			}
		})
	}
}

// witness: internal/ops/logs_build.go | return versions[i], true, nil → return platform.AppVersionEvent{ID: versions[i].ID, Status: versions[i].Status}, true, nil
func TestServiceBuildLog_VBLDirect_LatestBuild_ReadsDirectBuildFacts(t *testing.T) {
	t.Parallel()
	const (
		stack     = "builder"
		start     = "2026-11-30T18:59:31Z"
		before    = "2026-11-30T18:59:30Z"
		after     = "2026-11-30T18:59:41Z"
		buildLine = "Building the application"
		alert     = "OOM Alert: build container exceeded its memory limit"
	)
	for _, tc := range []struct {
		name      string
		withBuild bool
		want      []string
	}{
		{name: "direct build facts", withBuild: true, want: []string{buildLine, alert}},
		{name: "tag without build stack", want: []string{buildLine}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			svc := platform.ServiceStack{ID: "stage", Name: "appstage", ProjectID: "project"}
			version := platform.AppVersionEvent{ID: "version", Source: "CLI", Status: platform.BuildStatusBuildFailed}
			if tc.withBuild {
				stackID, pipelineStart := stack, start
				version.Build = &platform.BuildInfo{ServiceStackID: &stackID, PipelineStart: &pipelineStart}
			}
			client := platform.NewMock().WithServices([]platform.ServiceStack{svc}).
				WithServiceAppVersions(svc.ID, []platform.AppVersionEvent{version}).
				WithLogAccess(&platform.LogAccess{URL: "https://logs.example"}).
				WithError("SearchAppVersions", errors.New("search unavailable"))
			fetcher := newRecordingLogFetcher([]platform.LogEntry{
				{Timestamp: before, Facility: "local0", Severity: "Error", Message: "earlier build error"},
				{Timestamp: start, Facility: "local0", Severity: "Informational", Tag: "zbuilder@version", Message: buildLine},
				{Timestamp: after, Facility: "local0", Severity: "Error", Message: alert},
			})
			got, err := FetchLogs(t.Context(), client, fetcher, svc.ProjectID, svc.Name, LogFacilityBuild, "", "", 10, "")
			if err != nil {
				t.Fatal(err)
			}
			lines := make([]string, 0, len(got.Entries))
			for _, entry := range got.Entries {
				lines = append(lines, entry.Message)
			}
			if !slices.Equal(lines, tc.want) {
				t.Errorf("log = %q, want %q", lines, tc.want)
			}
			if tc.withBuild {
				query := fetcher.lastCall(t)
				if query.ServiceID != stack || query.Since.Format(time.RFC3339) != start {
					t.Errorf("alert read addresses %q at %s, want %q at %s", query.ServiceID, query.Since, stack, start)
				}
			}
		})
	}
}
