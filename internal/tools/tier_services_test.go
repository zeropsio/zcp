// Tests for: tools/tier_services.go: a merged Draft's managed service is in
// every other Mate before main's code runs there (mate_runs_SENTENCES.md
// MR-SERVICES).
package tools

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/tools/tier_services.go | return slices.Contains(taken, host) || slices.ContainsFunc( → return slices.ContainsFunc(
func TestAddTierServices_MRServices_TheServicesAMergeBroughtOnceEach(t *testing.T) {
	t.Parallel()
	tier := func(hosts ...string) string {
		var b strings.Builder
		b.WriteString("project:\n  name: shop\nservices:\n  - hostname: appstage\n    type: nodejs@22\n")
		for _, host := range hosts {
			b.WriteString("  - hostname: " + host + "\n    type: valkey:single@7\n    mode: NON_HA\n")
		}
		return b.String()
	}
	service := func(id, name string) platform.ServiceStack {
		return platform.ServiceStack{ID: id, Name: name, ProjectID: "project", Status: platform.ReadServiceStatus("ACTIVE"),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "valkey:single@7", ServiceStackTypeCategoryName: "USER"}}
	}
	mock := platform.NewMock().WithProject(&platform.Project{ID: "project"}).WithServices([]platform.ServiceStack{service("svc-db", "db")}).
		WithProcess(&platform.Process{ID: "proc-cache", Status: platform.ProcessStatusFinished}).
		WithImportResult(&platform.ImportResult{ProjectID: "project", ServiceStacks: []platform.ImportedServiceStack{
			{ID: "svc-cache", Name: "cache", Processes: []platform.Process{{ID: "proc-cache", Status: platform.ProcessStatusPending}}}}})
	stateDir := t.TempDir()
	take := func(tierYAML string) ([]string, error) {
		return addTierServices(t.Context(), mock, "project", stateDir, "", tierYAML)
	}

	// The tier the Mate stands on: "gone" its agent deleted here.
	if got, err := take(tier("db", "gone")); err != nil || len(got) != 0 || mock.CallCount("ImportServices") != 0 {
		t.Fatalf("the first tier = %v, %v, %d imports, want it recorded alone", got, err, mock.CallCount("ImportServices"))
	}
	mock.WithError("ImportServices", errors.New("refused"))
	if _, err := take(tier("db", "gone", "cache")); err == nil {
		t.Fatal("a refused import passed as taken: main would deploy without its cache")
	}
	mock.WithError("ImportServices", nil)
	got, err := take(tier("db", "gone", "cache"))
	if err != nil || !slices.Equal(got, []string{"cache"}) {
		t.Fatalf("the tier a merge brought a cache to = %v, %v, want the cache", got, err)
	}
	if y := mock.CapturedImportYAML; !strings.Contains(y, "hostname: cache") || strings.Contains(y, "gone") || strings.Contains(y, "hostname: db") {
		t.Errorf("imported:\n%s\nwant the cache alone", y)
	}
	imports := mock.CallCount("ImportServices")
	if got, err := take(tier("db", "gone", "cache")); err != nil || len(got) != 0 || mock.CallCount("ImportServices") != imports {
		t.Errorf("the same tier again = %v, %v, want nothing", got, err)
	}
}
