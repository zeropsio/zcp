package platform

import (
	"regexp"
	"testing"
	"time"

	"github.com/zeropsio/zerops-go/dto/output"
	"github.com/zeropsio/zerops-go/types"
	"github.com/zeropsio/zerops-go/types/enum"
)

// rfc3339Re matches RFC3339/RFC3339Nano timestamps (contains "T", ends with "Z" or offset).
var rfc3339Re = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}`)

// witness: internal/platform/zerops_mappers.go | if s, ok := fr.(string); ok && s != "" { → if s, ok := fr.(string); ok {
func TestMapProcess_PMReason_AProcessCarriesItsFailReason(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		publicMeta     types.MapNull
		wantFailReason *string
	}{
		{
			name:           "no_public_meta",
			publicMeta:     types.MapNull{},
			wantFailReason: nil,
		},
		{
			name:           "public_meta_with_failReason",
			publicMeta:     types.NewMapNull(map[string]any{"failReason": "build timeout exceeded"}),
			wantFailReason: strPtr("build timeout exceeded"),
		},
		{
			name:           "public_meta_without_failReason",
			publicMeta:     types.NewMapNull(map[string]any{"otherKey": "value"}),
			wantFailReason: nil,
		},
		{
			name:           "public_meta_with_empty_failReason",
			publicMeta:     types.NewMapNull(map[string]any{"failReason": ""}),
			wantFailReason: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			input := output.Process{
				Created:    types.NewDateTime(time.Now()),
				Status:     enum.ProcessStatusEnumFailed,
				PublicMeta: tt.publicMeta,
			}
			result := mapProcess(input)

			if tt.wantFailReason == nil {
				if result.FailReason != nil {
					t.Errorf("FailReason = %q, want nil", *result.FailReason)
				}
			} else {
				if result.FailReason == nil {
					t.Fatal("FailReason is nil, want non-nil")
				}
				if *result.FailReason != *tt.wantFailReason {
					t.Errorf("FailReason = %q, want %q", *result.FailReason, *tt.wantFailReason)
				}
			}
		})
	}
}

func TestMapEsAppVersionEvent_TimestampsRFC3339(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 3, 23, 14, 30, 0, 0, time.UTC)
	later := now.Add(10 * time.Second)

	input := output.EsAppVersion{
		Created:    types.NewDateTime(now),
		LastUpdate: types.NewDateTime(later),
		Status:     enum.AppVersionStatusEnumUploading,
		Source:     enum.AppVersionSourceEnumCli,
	}

	result := mapEsAppVersionEvent(input)

	if !rfc3339Re.MatchString(result.Created) {
		t.Errorf("Created not RFC3339: %q", result.Created)
	}
	if result.Created != now.Format(time.RFC3339Nano) {
		t.Errorf("Created = %q, want %q", result.Created, now.Format(time.RFC3339Nano))
	}
	if !rfc3339Re.MatchString(result.LastUpdate) {
		t.Errorf("LastUpdate not RFC3339: %q", result.LastUpdate)
	}
	if result.LastUpdate != later.Format(time.RFC3339Nano) {
		t.Errorf("LastUpdate = %q, want %q", result.LastUpdate, later.Format(time.RFC3339Nano))
	}
}

func TestMapEsAppVersionEvent_BuildTimestampsRFC3339(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 3, 23, 14, 30, 0, 0, time.UTC)
	pipeStart := now.Add(1 * time.Second)
	pipeFinish := now.Add(30 * time.Second)

	input := output.EsAppVersion{
		Created:    types.NewDateTime(now),
		LastUpdate: types.NewDateTime(now),
		Status:     enum.AppVersionStatusEnumUploading,
		Source:     enum.AppVersionSourceEnumCli,
		Build: &output.AppVersionBuild{
			PipelineStart:  types.NewDateTimeNull(pipeStart),
			PipelineFinish: types.NewDateTimeNull(pipeFinish),
		},
	}

	result := mapEsAppVersionEvent(input)

	if result.Build == nil {
		t.Fatal("Build is nil, want non-nil")
	}
	if result.Build.PipelineStart == nil {
		t.Fatal("PipelineStart is nil")
	}
	if !rfc3339Re.MatchString(*result.Build.PipelineStart) {
		t.Errorf("PipelineStart not RFC3339: %q", *result.Build.PipelineStart)
	}
	if *result.Build.PipelineStart != pipeStart.Format(time.RFC3339Nano) {
		t.Errorf("PipelineStart = %q, want %q", *result.Build.PipelineStart, pipeStart.Format(time.RFC3339Nano))
	}
	if result.Build.PipelineFinish == nil {
		t.Fatal("PipelineFinish is nil")
	}
	if !rfc3339Re.MatchString(*result.Build.PipelineFinish) {
		t.Errorf("PipelineFinish not RFC3339: %q", *result.Build.PipelineFinish)
	}
}

func strPtr(s string) *string {
	return &s
}

// TestMapEsAppVersionEvent_MapsEnrichedBuildFields — Phase 5: the dropped
// upstream fields are now mapped. FetchRuntimeLogs relies on
// ContainerCreationStart as the authoritative Since anchor.
func TestMapEsAppVersionEvent_MapsEnrichedBuildFields(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 4, 22, 6, 4, 0, 0, time.UTC)
	pipeStart := now
	pipeFinish := now.Add(90 * time.Second)
	containerStart := now.Add(91 * time.Second)
	startDate := now.Add(2 * time.Second)
	endDate := now.Add(10 * time.Second)

	input := output.EsAppVersion{
		Created:    types.NewDateTime(now),
		LastUpdate: types.NewDateTime(now),
		Status:     enum.AppVersionStatusEnumUploading,
		Source:     enum.AppVersionSourceEnumCli,
		Build: &output.AppVersionBuild{
			PipelineStart:          types.NewDateTimeNull(pipeStart),
			PipelineFinish:         types.NewDateTimeNull(pipeFinish),
			ContainerCreationStart: types.NewDateTimeNull(containerStart),
			StartDate:              types.NewDateTimeNull(startDate),
			EndDate:                types.NewDateTimeNull(endDate),
		},
	}

	result := mapEsAppVersionEvent(input)

	if result.Build == nil {
		t.Fatal("Build nil")
	}

	checks := []struct {
		name string
		got  *string
		want time.Time
	}{
		{"ContainerCreationStart", result.Build.ContainerCreationStart, containerStart},
		{"StartDate", result.Build.StartDate, startDate},
		{"EndDate", result.Build.EndDate, endDate},
	}
	for _, c := range checks {
		if c.got == nil {
			t.Errorf("%s is nil", c.name)
			continue
		}
		if *c.got != c.want.Format(time.RFC3339Nano) {
			t.Errorf("%s = %q, want %q", c.name, *c.got, c.want.Format(time.RFC3339Nano))
		}
	}
}
