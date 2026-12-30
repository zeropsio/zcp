package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/tools/tier_services.go | if !ended && → if (!ended || true) &&
// witness: internal/tools/tier_services.go | len(building[svc.Name]) == 0 → len(building[""]) == 0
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
		g := tierGate{client: mock, project: "project", yaml: tier("mailpit", "imgproxy", "search"), utilities: []string{"mailpit", "imgproxy", "search"}}
		g.services = g.utilities
		got, err := g.addTierServices(t.Context(), []string{"imgproxy"})
		if err != nil || !slices.Equal(got, []string{"imgproxy"}) {
			t.Fatalf("the tier a merge brought an image proxy to = %v, %v, want the image proxy", got, err)
		}
		if y := mock.CapturedImportYAML; !strings.Contains(y, "buildFromGit: https://github.com/example/imgproxy") || strings.Contains(y, "mailpit") {
			t.Errorf("imported:\n%s\nwant the image proxy alone, with its build", y)
		}

		mock.WithServices([]platform.ServiceStack{{ID: "svc-search", Name: "search", ProjectID: "project", Status: platform.ReadServiceStatus("READY_TO_DEPLOY")}})
		mock.WithProjectProcesses([]platform.Process{{ID: "proc-build", ActionName: "stack.build", Status: platform.ProcessStatusRunning,
			ServiceStacks: []platform.ServiceStackRef{{ID: "svc-search", Name: "search"}}}})
		if err := g.relist(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := g.waitServices(t.Context()); err == nil || !strings.Contains(err.Error(), "search does not run yet") {
			t.Errorf("a service still in its first build = %v, want the tier not taken yet", err)
		}
		mock.WithProjectProcesses(nil)
		if err := g.waitServices(t.Context()); err != nil {
			t.Errorf("a failed build holds main: %v", err)
		}
	})
}

// orderedCalls is a client that keeps the order in which a tier's variables and
// services were written.
type orderedCalls struct {
	*platform.Mock
	order []string
}

func (c *orderedCalls) CreateProjectEnv(ctx context.Context, projectID, key, content string, sensitive bool) (*platform.Process, error) {
	c.order = append(c.order, key)
	return c.Mock.CreateProjectEnv(ctx, projectID, key, content, sensitive)
}

func (c *orderedCalls) ImportServices(ctx context.Context, projectID, content string) (*platform.ImportResult, error) {
	c.order = append(c.order, "services")
	c.WithServices([]platform.ServiceStack{{ID: "imgproxy", Name: "imgproxy", ProjectID: projectID}})
	return c.Mock.ImportServices(ctx, projectID, content)
}

// A service a tier brings finds the project's variables that came with it as it
// first starts.
//
// witness: internal/tools/tier_gate.go | lines, err := g.addProject(ctx) → lines, err := []string{}, error(nil)
func TestAddTierToProject_MRServicesAfter_TheVariablesAreThereBeforeTheServiceStarts(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		client := &orderedCalls{Mock: platform.NewMock().WithProject(&platform.Project{ID: "project"}).
			WithProcess(&platform.Process{ID: "proc-projenvset", Status: platform.ProcessStatusFinished}).
			WithImportResult(&platform.ImportResult{ProjectID: "project"})}
		const tier = "project:\n  name: shop\n  vault:\n    IMGPROXY_KEY: shared\nservices:\n  - hostname: imgproxy\n    type: alpine@3.21\n    buildFromGit: https://github.com/example/imgproxy\n"
		g := tierGate{client: client, project: "project", stateDir: t.TempDir(), yaml: tier, allowed: map[string]string{"imgproxy": "ask"}, services: []string{"imgproxy"}}
		if _, err := g.create(t.Context()); err != nil {
			t.Fatal(err)
		}
		if want := []string{"IMGPROXY_KEY", "services"}; !slices.Equal(client.order, want) {
			t.Errorf("written in the order %q, want %q", client.order, want)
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
	gone []string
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
	if c.looks > 2 {
		live = slices.DeleteFunc(live, func(svc platform.ServiceStack) bool { return slices.Contains(c.gone, svc.Name) })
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
// witness: internal/tools/tier_services.go | if g.live[host] != nil { → if g.live[host] != nil && host != "queue" {
// witness: internal/tools/tier_services.go | time.Since(start) > tierServiceWait → true
// witness: internal/tools/tier_services.go | return g.live[host] == nil }); i >= 0 → return g.live[host] == nil }); i > 0
// witness: internal/tools/tier_services.go | if ctx.Err() != nil || platform → if true || platform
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
		gone    []string
	}{
		{"the other creates both", []platform.ServiceStack{creating("cache"), creating("queue")}, nil, 0, nil},
		{"the other creates the cache alone", []platform.ServiceStack{creating("cache")}, []string{"queue"}, 0, nil},
		{"one look goes unanswered", []platform.ServiceStack{creating("cache"), creating("queue")}, nil, 2, nil},
		{"the other fails to create them", []platform.ServiceStack{creating("cache"), creating("queue")}, nil, 0, []string{"cache", "queue"}},
		{"the other fails to create the cache alone", []platform.ServiceStack{creating("cache"), creating("queue")}, nil, 0, []string{"cache"}},
		{"the other fails to create the queue alone", []platform.ServiceStack{creating("cache"), creating("queue")}, nil, 0, []string{"queue"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				client := &besideImport{Mock: platform.NewMock().WithProject(&platform.Project{ID: "project"}).
					WithImportResult(&platform.ImportResult{ProjectID: "project"}), during: tc.during, lost: tc.lost, gone: tc.gone}
				g := tierGate{client: client, project: "project", yaml: tier, services: []string{"cache", "queue"}}
				created, err := g.addTierServices(t.Context(), g.services)
				if err == nil {
					err = g.waitServices(t.Context())
				}
				if tc.gone != nil {
					if err == nil {
						t.Fatal("the service disappeared while the other run created it")
					}
					return
				}
				if err != nil || !slices.Equal(created, tc.created) {
					t.Fatalf("created %q (%v), want %q", created, err, tc.created)
				}
				if client.looks < 4 {
					t.Errorf("the tier passed as taken while a service was still being created")
				}
			})
		})
	}
}
