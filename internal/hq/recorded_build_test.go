package hq_test

import (
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
)

type recordedBuild struct{ whole, single string }

func (b recordedBuild) Do(req *http.Request) (*http.Response, error) {
	body := hqtest.PreviewState(b.whole)
	if req.URL.Path == "/api/mate/preview-builds/build-1" {
		body = b.single
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// witness: internal/hq/mate_delivered.go | return *answer.Build, true, nil → answer.Build.Parts = nil; return *answer.Build, true, nil
func TestRecordedAnswers_RATakenParts_BothReadsKeepTheTakenParts(t *testing.T) {
	t.Parallel()
	id := hq.Identity{Origin: "https://hq.example", ProjectID: "project", Key: "key"}
	id.State = hq.NewHQMateStateSource(recordedBuild{hqtest.Change(t, "state.previewBuild.building"), hqtest.Change(t, "build.building")}, id, "")
	builds, err := id.ReadMate(hq.MatePartPreviewBuilds).PreviewBuilds()
	if err != nil || len(builds) != 1 || len(builds[0].Parts) != 2 || builds[0].Parts[0].Part != "apistage" || len(builds[0].Repos) != 1 || builds[0].Repos[0].Main != hqtest.PreviewMain {
		t.Fatalf("whole state returned %+v, %v", builds, err)
	}
	if site := builds[0].Parts[1]; site.Part != "site" || site.Main != strings.Repeat("e", 40) || site.AppVersionID != "site-version" {
		t.Fatalf("whole state lost the caller: %+v", site)
	}
	single, found, err := id.ReadMateBuild(t.Context(), "build-1")
	if err != nil || !found || !reflect.DeepEqual(single, builds[0]) {
		t.Errorf("single build returned %+v, %v, want %+v", single, err, builds[0])
	}
}

// witness: internal/hq/changes.go | if a.Kept == nil { → if a.Sequence == 0 {
func TestRecordedAnswers_RAKept_AReplayNamesTheSameVersion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body string
		valid      bool
		site       string
	}{
		{"empty", hqtest.Change(t, "progress.empty"), true, ""},
		{"kept", hqtest.Change(t, "progress.kept"), true, "site-version"},
		{"replay", hqtest.Change(t, "progress.replay"), true, "site-version"},
		{"missing", `{"sequence":1}`, false, ""},
		{"null", `{"sequence":1,"kept":null}`, false, ""},
		{"wrong type", `{"sequence":1,"kept":[]}`, false, ""},
		{"blank", `{"sequence":1,"kept":{"site":""}}`, false, ""},
		{"contradiction", `{"sequence":1,"kept":{"site":"one","api":"one"}}`, false, ""},
	} {
		var a hq.PreviewBuildProgressReceipt
		err := json.Unmarshal([]byte(tc.body), &a)
		if (err == nil && a.Complete()) != tc.valid || tc.valid && a.Kept["site"] != tc.site {
			t.Errorf("%s returned %+v, %v", tc.name, a, err)
		}
	}
}
