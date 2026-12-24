package tools

import (
	"context"
	"slices"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

type standupLogSource map[string]*platform.MockLogFetcher

func (source standupLogSource) FetchLogs(ctx context.Context, access *platform.LogAccess, params platform.LogFetchParams) ([]platform.LogEntry, error) {
	if logs := source[params.ServiceID]; logs != nil {
		return logs.FetchLogs(ctx, access, params)
	}
	return nil, nil
}

// witness: internal/tools/standup_pooled.go | if version.Status.Is(platform.BuildStatusDeployFailed) { → if version.Status.Is(platform.BuildStatusPreparingRuntimeFail) {
func TestStandupFailureLogs_SRFailureLog_FailedPhase_ReadsItsOwnLog(t *testing.T) {
	t.Parallel()
	const (
		oom     = "OOM Alert: Process 'MainThread' terminated - memory limit exceeded."
		failed  = "❌ Build command failed"
		before  = "2026-11-30T18:59:30Z"
		after   = "2026-11-30T19:00:14Z"
		private = "fixture-secret-value"
	)
	for _, tc := range []struct {
		name, status, buildLine string
		want                    []string
	}{
		{name: "build", status: platform.BuildStatusBuildFailed.String(), buildLine: failed, want: []string{failed}},
		{name: "prepare", status: platform.BuildStatusPreparingRuntimeFail.String(), buildLine: failed, want: []string{failed}},
		{name: "deploy", status: platform.BuildStatusDeployFailed.String(), buildLine: "✅ BUILD ARTEFACTS READY TO DEPLOY",
			want: []string{oom, "Connection refused for [redacted]"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			source := standupLogSource{
				"": platform.NewMockLogFetcher().WithEntries([]platform.LogEntry{
					{Facility: "local0", Timestamp: after, Tag: "zbuilder@version", Message: tc.buildLine},
					{Facility: "local0", Timestamp: after, Tag: "zbuilder@other", Message: "other version"},
				}),
				"stage": platform.NewMockLogFetcher().WithEntries([]platform.LogEntry{
					{Timestamp: before, Severity: "Error", Message: "an earlier failure"},
					{Timestamp: after, Severity: "Error", Message: oom},
					{Timestamp: after, Severity: "Error", Message: "Connection refused for " + private},
					{Timestamp: after, Severity: "Informational", Message: "restarted"},
				}),
			}
			client := platform.NewMock().WithLogAccess(&platform.LogAccess{URL: "https://logs.example"}).
				WithServiceEnv("stage", []platform.ServiceEnvVar{{Key: "APP_TOKEN", Content: private, Sensitive: true}})
			stage := &platform.ServiceStack{ID: "stage", Name: "appstage"}
			d := standupDeps{batch: batchDeployer{client: client, projectID: "project", logFetcher: source}}
			builder, start := "builder", "2026-11-30T18:59:31Z"
			version := &platform.AppVersionEvent{ID: "version", Status: platform.ReadVersionStatus(tc.status),
				Build: &platform.BuildInfo{ServiceStackID: &builder, PipelineStart: &start}}
			if got := d.failedVersionLogs(t.Context(), stage, version); !slices.Equal(got, tc.want) {
				t.Errorf("failure log = %q, want %q", got, tc.want)
			}
		})
	}
}
