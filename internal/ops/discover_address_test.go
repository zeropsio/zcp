package ops

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/ops/discover.go | && env["value"] != nil && !svc.SubdomainEnabled { → && env["value"] != nil {
func TestDiscover_DINoAddress_ASubdomainThatIsOffIsNoAddress(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		on    bool
		value string
		want  bool
	}{
		{"a Stage before its first merge", false, "https://appstage-1ca1.prg1.zerops.app", true},
		{"a Stage that serves", true, "https://appstage-1ca1-3000.prg1.zerops.app", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			svc := platform.ServiceStack{ID: "svc-1", Name: "appstage", ProjectID: "p1",
				Status:               platform.ReadServiceStatus("ACTIVE"),
				ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"},
				SubdomainAccess:      tc.on}
			client := platform.NewMock().
				WithProject(&platform.Project{ID: "p1", Name: "shop", Status: "ACTIVE"}).
				WithServices([]platform.ServiceStack{svc}).
				WithService(&svc).
				WithServiceEnv("svc-1", []platform.ServiceEnvVar{{ID: "e1", Key: "zeropsSubdomain", Content: tc.value}})
			result, err := Discover(t.Context(), client, "p1", "appstage", true, true, false)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(strings.Join(result.Notes, "\n"), "none to give a person"); got != tc.want {
				t.Errorf("notes = %q, says it is no address: %v, want %v", result.Notes, got, tc.want)
			}
		})
	}
}
