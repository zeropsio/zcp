package ops

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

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
