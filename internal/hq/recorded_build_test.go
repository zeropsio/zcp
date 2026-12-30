package hq_test

import (
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
)

type recordedBuild string

func (b recordedBuild) Do(req *http.Request) (*http.Response, error) {
	body := hqtest.PreviewState(string(b))
	if req.URL.Path == "/api/mate/preview-builds/build-1" {
		body = `{"build":` + string(b) + `}`
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// witness: internal/hq/mate_delivered.go | return *answer.Build, true, nil → answer.Build.Parts = nil; return *answer.Build, true, nil
func TestRecordedAnswers_RATakenParts_BothReadsKeepTheTakenParts(t *testing.T) {
	t.Parallel()
	id := hq.Identity{Origin: "https://hq.example", ProjectID: "project", Key: "key"}
	id.State = hq.NewHQMateStateSource(recordedBuild(hqtest.Change(t, "state.previewBuild.building")), id, "")
	builds, err := id.ReadMate(hq.MatePartPreviewBuilds).PreviewBuilds()
	if err != nil || len(builds) != 1 || len(builds[0].Parts) != 1 || builds[0].Parts[0].Part != "apistage" || len(builds[0].Repos) != 1 || builds[0].Repos[0].Main != hqtest.PreviewMain {
		t.Fatalf("whole state returned %+v, %v", builds, err)
	}
	single, found, err := id.ReadMateBuild(t.Context(), "build-1")
	if err != nil || !found || !reflect.DeepEqual(single, builds[0]) {
		t.Errorf("single build returned %+v, %v, want %+v", single, err, builds[0])
	}
}
