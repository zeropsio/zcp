// Tests for: tools/tier_services.go: a merged Draft's managed service is in
// every other Mate before main's code runs there (mate_runs_SENTENCES.md
// MR-SERVICES).
package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/tools/tier_services.go | return slices.Contains(taken, host) || slices.ContainsFunc( → return slices.ContainsFunc(
// witness: internal/tools/tier_services.go | && svc.Status.Settling() → && false
func TestAddTierServices_MRServices_TheServicesAMergeBroughtOnceEach(t *testing.T) {
	t.Parallel()
	synctest.Test(t, theServicesAMergeBroughtOnceEach)
}

func theServicesAMergeBroughtOnceEach(t *testing.T) {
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

// A service built from a public repository comes as a managed one does, with its
// build. A Mate whose record is older than those creates none of the tier it
// stands on, and one whose build failed holds main back no longer.
//
// witness: internal/tools/tier_services.go | takenUtilities = utilities → takenUtilities = nil
// witness: internal/tools/tier_services.go | || !svc.Status.Is(platform.ServiceStatusReadyToDeploy) → || true
func TestAddTierServices_MRServicesPublic_AServiceBuiltFromAPublicRepositoryComesAlike(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tier := func(hosts ...string) string {
			var body strings.Builder
			body.WriteString("project:\n  name: shop\nservices:\n  - hostname: appstage\n    type: nodejs@22\n    buildFromGit: https://hq.example/git/org/app/api\n    zeropsSetup: app\n")
			for _, host := range hosts {
				fmt.Fprintf(&body, "  - hostname: %s\n    type: alpine@3.21\n    buildFromGit: https://github.com/example/%[1]s\n", host)
			}
			return body.String()
		}
		mock := platform.NewMock().WithProject(&platform.Project{ID: "project"}).
			WithImportResult(&platform.ImportResult{ProjectID: "project"})
		stateDir := t.TempDir()
		if err := writeHosts(filepath.Join(stateDir, hqStateDir, tierServicesFile), []string{}); err != nil {
			t.Fatal(err)
		}
		take := func(tierYAML string) ([]string, error) {
			return addTierServices(t.Context(), mock, "project", stateDir, "", tierYAML)
		}

		if got, err := take(tier("mailpit")); err != nil || len(got) != 0 || mock.CallCount("ImportServices") != 0 {
			t.Fatalf("the tier an older record stands on = %v, %v, %d imports, want it recorded alone", got, err, mock.CallCount("ImportServices"))
		}
		got, err := take(tier("mailpit", "imgproxy"))
		if err != nil || !slices.Equal(got, []string{"imgproxy"}) {
			t.Fatalf("the tier a merge brought an image proxy to = %v, %v, want the image proxy", got, err)
		}
		if y := mock.CapturedImportYAML; !strings.Contains(y, "buildFromGit: https://github.com/example/imgproxy") || strings.Contains(y, "mailpit") {
			t.Errorf("imported:\n%s\nwant the image proxy alone, with its build", y)
		}

		mock.WithServices([]platform.ServiceStack{{ID: "svc-search", Name: "search", ProjectID: "project", Status: platform.ReadServiceStatus("READY_TO_DEPLOY")}})
		if got, err := take(tier("mailpit", "imgproxy", "search")); err != nil || len(got) != 0 {
			t.Errorf("a service whose build failed = %v, %v, want the tier taken", got, err)
		}
	})
}

// besideImport is a client whose import meets the one another run of zcp sent
// first: Zerops refuses it, and lists the services the other run creates
// until each runs.
type besideImport struct {
	*platform.Mock
	during  []platform.ServiceStack
	looks   int
	refused bool
	// lost is a look Zerops does not answer; gone, that the other run's services
	// fail and leave the list.
	lost int
	gone bool
}

func (c *besideImport) ImportServices(ctx context.Context, project, content string) (*platform.ImportResult, error) {
	if c.refused {
		return c.Mock.ImportServices(ctx, project, content)
	}
	c.refused = true
	c.WithServices(append(c.services(ctx), c.during...))
	return nil, &platform.PlatformError{Code: platform.ErrAPIError, APICode: "serviceStackNameUnavailable", Message: "the name is taken"}
}

func (c *besideImport) services(ctx context.Context) []platform.ServiceStack {
	live, _ := c.Mock.ListServicesDirect(ctx, "project")
	return live
}

func (c *besideImport) ListServicesDirect(ctx context.Context, _ string) ([]platform.ServiceStack, error) {
	live := slices.Clone(c.services(ctx))
	if c.refused {
		c.looks++
	}
	if c.lost > 0 && c.looks == c.lost {
		return nil, &platform.PlatformError{Code: platform.ErrAPITimeout, Message: "no answer"}
	}
	if c.gone && c.looks > 2 {
		return nil, nil
	}
	for i := range live {
		if c.looks > 3 {
			live[i].Status = platform.ReadServiceStatus("ACTIVE")
		}
	}
	return live, nil
}

// The stand-up and the pass over main's previews bring one tier at once: the
// run Zerops refuses goes on with the other's service once it runs, and
// creates what the other did not.
//
// witness: internal/tools/tier_services.go | if len(left) == len(gained) { → if true {
// witness: internal/tools/tier_services.go | time.Since(start) > tierServiceWait → true
// witness: internal/tools/tier_services.go | if len(gone) > 0 { → if false {
// witness: internal/tools/tier_services.go | case ctx.Err() != nil || platform → case true || platform
func TestAddTierServices_MRServicesBeside_TheRunThatComesSecondTakesTheOthersService(t *testing.T) {
	t.Parallel()
	const tier = "project:\n  name: shop\nservices:\n  - hostname: cache\n    type: valkey:single@7\n    mode: NON_HA\n  - hostname: queue\n    type: valkey:single@7\n    mode: NON_HA\n"
	creating := func(name string) platform.ServiceStack {
		return platform.ServiceStack{ID: "svc-" + name, Name: name, ProjectID: "project", Status: platform.ReadServiceStatus("CREATING"),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "valkey:single@7", ServiceStackTypeCategoryName: "USER"}}
	}
	for _, tc := range []struct {
		name    string
		during  []platform.ServiceStack
		created []string
		lost    int
		gone    bool
	}{
		{"the other creates both", []platform.ServiceStack{creating("cache"), creating("queue")}, nil, 0, false},
		{"the other creates the cache alone", []platform.ServiceStack{creating("cache")}, []string{"queue"}, 0, false},
		{"one look goes unanswered", []platform.ServiceStack{creating("cache"), creating("queue")}, nil, 2, false},
		{"the other fails to create them", []platform.ServiceStack{creating("cache"), creating("queue")}, nil, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				client := &besideImport{Mock: platform.NewMock().WithProject(&platform.Project{ID: "project"}).
					WithImportResult(&platform.ImportResult{ProjectID: "project"}), during: tc.during, lost: tc.lost, gone: tc.gone}
				stateDir := t.TempDir()
				path := filepath.Join(stateDir, hqStateDir, tierServicesFile)
				if err := writeHosts(path, []string{}); err != nil {
					t.Fatal(err)
				}

				created, err := addTierServices(t.Context(), client, "project", stateDir, "", tier)

				if tc.gone {
					data, readErr := os.ReadFile(path)
					if err == nil || !strings.Contains(err.Error(), "cache, queue") || readErr != nil || string(data) != "[]" {
						t.Errorf("answered %v and recorded %s (%v), want the services named and the record left for the next try", err, data, readErr)
					}
					return
				}
				if err != nil || !slices.Equal(created, tc.created) {
					t.Fatalf("created %q (%v), want %q", created, err, tc.created)
				}
				if client.looks < 4 {
					t.Errorf("the tier passed as taken while a service was still being created")
				}
				if data, err := os.ReadFile(path); err != nil || !strings.Contains(string(data), "cache") {
					t.Errorf("recorded %s (%v), want the tier taken", data, err)
				}
			})
		})
	}
}

// A Mate that saw its application without a recipe takes the services of the
// first tier another Mate's work brings; one that took a tier keeps its record.
//
// witness: internal/tools/tier_values.go | standsOnNoTier(d.stateDir) → error(nil)
// witness: internal/tools/tier_services.go | _, err := os.Stat(path) → err := error(fs.ErrNotExist)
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
			if err := writeHosts(path, tt.taken); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := (&tierValues{}).bring(t.Context(), devGitDeps{stateDir: stateDir}, code, nil); err != nil {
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
