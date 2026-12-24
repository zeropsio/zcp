// Tests for: tools/tier_services.go: a merged Draft's managed service is in
// every other Mate before main's code runs there (mate_runs_SENTENCES.md
// MR-SERVICES).
package tools

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/tools/tier_services.go | return slices.Contains(taken, host) || slices.ContainsFunc( → return slices.ContainsFunc(
// witness: internal/tools/tier_services.go | && svc.Status.Settling() → && false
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
	service := func(id, name, status string) platform.ServiceStack {
		return platform.ServiceStack{ID: id, Name: name, ProjectID: "project", Status: platform.ReadServiceStatus(status),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "valkey:single@7", ServiceStackTypeCategoryName: "USER"}}
	}
	mock := platform.NewMock().WithProject(&platform.Project{ID: "project"}).WithServices([]platform.ServiceStack{service("svc-db", "db", "ACTIVE")}).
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

	// A queue an earlier try created, whose wait ended before it ran.
	mock.WithServices([]platform.ServiceStack{service("svc-db", "db", "ACTIVE"), service("svc-queue", "queue", "CREATING")})
	if _, err := take(tier("db", "gone", "cache", "queue")); err == nil {
		t.Error("a queue still being created passed as taken: main would deploy without it")
	}
	mock.WithServices([]platform.ServiceStack{service("svc-db", "db", "ACTIVE"), service("svc-queue", "queue", "ACTIVE")})
	if got, err := take(tier("db", "gone", "cache", "queue")); err != nil || len(got) != 0 {
		t.Errorf("the queue runs = %v, %v, want the tier taken", got, err)
	}
}

// A Mate that saw its application without a recipe takes the services of the
// first tier another Mate's work brings; one that took a tier keeps its record.
//
// witness: internal/tools/tier_values.go | standsOnNoTier(d.stateDir) → error(nil)
// witness: internal/tools/tier_services.go | !errors.Is(err, fs.ErrNotExist) { → false {
func TestTierValues_MRServicesFirst_TheFirstMainsServicesComeToAMateOlderThanIt(t *testing.T) {
	t.Parallel()
	main := strings.Repeat("c", 40)
	app := "app"
	code := hq.HeardMateRead(hq.MateFacts{AppID: &app, Repos: []hq.MateRepo{{Name: "api", MainHead: &main}}})
	for _, tt := range []struct {
		name  string
		taken []string
		want  []string
	}{
		{"none taken yet", nil, []string{}},
		{"a tier taken", []string{"db"}, []string{"db"}},
	} {
		stateDir := t.TempDir()
		path := filepath.Join(stateDir, hqStateDir, tierServicesFile)
		if tt.taken != nil {
			if err := writeTierServices(path, tt.taken); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := (&tierValues{}).bring(t.Context(), devGitDeps{stateDir: stateDir}, code, nil); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		var got []string
		if err := json.Unmarshal(data, &got); err != nil || !slices.Equal(got, tt.want) {
			t.Errorf("%s: recorded %s (%v), want %q", tt.name, data, err, tt.want)
		}
	}
}
