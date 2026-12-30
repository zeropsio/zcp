package platform

import (
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/zeropsio/zerops-go/dto/output"
	"github.com/zeropsio/zerops-go/types"
	"github.com/zeropsio/zerops-go/types/uuid"
)

// AV-PAGES — The app-version page reader keeps every row of a recorded page (whatever total the page states), and continues after a full page until a short or empty page.
// witness: internal/platform/zerops_appversion.go | if len(page) < directListLimit { → if len(page) <= directListLimit {
func TestAppVersionPages_AVPages_ReturnsEveryRow(t *testing.T) {
	t.Parallel()

	_, raw := loadRecordings(t)
	var recorded output.ServiceStackList
	decodeRaw(t, raw, "GET /api/rest/public/project/{id}/service-stack", &recorded)
	if len(recorded.List) == 0 {
		t.Fatal("recorded service-stack page has no rows")
	}
	recordedIDs := make([]string, len(recorded.List))
	for i, item := range recorded.List {
		recordedIDs[i] = item.Id.Native()
	}
	full := make([]string, directListLimit)
	for i := range full {
		full[i] = strconv.Itoa(i)
	}
	short := []string{"last-1", "last-2"}
	fullThenShort := append(slices.Clone(full), short...)
	tests := []struct {
		name  string
		pages [][]string
		want  []string
	}{
		{"recorded page", [][]string{recordedIDs}, recordedIDs},
		{"full then short", [][]string{full, short}, fullThenShort},
		{"full then empty", [][]string{full, nil}, full},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := readAppVersionPages(func(offset int) ([]string, error) {
				start := 0
				for _, page := range tt.pages {
					if offset == start {
						return page, nil
					}
					start += len(page)
				}
				return nil, fmt.Errorf("no page at offset %d", offset)
			})
			if err != nil {
				t.Fatalf("read pages: %v", err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("got %d rows, want %d matching rows", len(got), len(tt.want))
			}
		})
	}
}

// witness: internal/platform/zerops_appversion.go | Build:          mapAppVersionBuild(av.Build), → Build:          mapAppVersionBuild(nil),
func TestDirectAppVersion_AVBuild_PreservesBuildFacts(t *testing.T) {
	t.Parallel()
	const (
		stack   = "abcdefghijklmnopqrstuv"
		started = "2026-11-30T18:59:31.123Z"
		created = "2026-11-30T19:00:04.456Z"
	)
	start, err := time.Parse(time.RFC3339Nano, started)
	if err != nil {
		t.Fatal(err)
	}
	container, err := time.Parse(time.RFC3339Nano, created)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		build *output.AppVersionBuild
		want  *BuildInfo
	}{
		{name: "start without code"},
		{name: "empty build facts", build: &output.AppVersionBuild{}},
		{
			name: "deployed version",
			build: &output.AppVersionBuild{
				ServiceStackId:         uuid.NewServiceStackIdNullFromString(stack),
				PipelineStart:          types.NewDateTimeNull(start),
				ContainerCreationStart: types.NewDateTimeNull(container),
			},
			want: &BuildInfo{ServiceStackID: strPtr(stack), PipelineStart: strPtr(started), ContainerCreationStart: strPtr(created)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := mapDirectAppVersion(output.GetAppVersion{Build: tc.build}).Build
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("build facts = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// witness: internal/platform/zerops_appversion.go | if out.List == nil { → if false {
// witness: internal/platform/zerops_direct.go | if out.List == nil { → if false {
func TestAppVersionPages_AVHistory_OnlyAnExplicitEmptyListProvesAbsence(t *testing.T) {
	t.Parallel()
	for _, body := range []string{`{}`, `{"list":null}`, `{"list":[]}`} {
		route := &recordedRoute{method: http.MethodGet, path: regexp.MustCompile(`/(app-version|process)$`), body: []byte(body)}
		client := newZeropsClientOn(func() string { return "recorded" }, "https://zerops.recorded.invalid/", &http.Client{Transport: &recordedTransport{t: t, routes: []*recordedRoute{route}}})
		_, versions := client.ListServiceAppVersions(t.Context(), "service")
		_, processes := client.GetProjectProcessesDirect(t.Context(), "project")
		empty := body == `{"list":[]}`
		if (versions == nil) != empty || (processes == nil) != empty {
			t.Fatalf("answer %s gave versions %v and processes %v", body, versions, processes)
		}
	}
}
