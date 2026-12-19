package ops

import (
	"context"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// mainZerops is main's zerops file with the api's pool setup, which extends
// a base setup, and the api's stage setup.
const mainZerops = `zerops:
  - setup: base
    run:
      envVariables:
        LOG_LEVEL: info
  - setup: apipool
    extends: base
    run:
      base: nodejs@22
      envVariables:
        DATABASE_URL: ${db_connectionString}
        PORT: 3000
      start: zcp-devsup run
  - setup: api
    run:
      envVariables:
        STAGE_ONLY: "yes"
`

// witness: internal/ops/lease_pool_setup.go | if have, ok := deployed[name]; !ok || have != want { → if have, ok := deployed[name]; !ok && have != want {
func TestPoolSetupLag_LPSetupLag_EachVariableMainSetsDifferentlyIsNamed(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		deployed map[string]string
		want     []string
	}{
		{name: "the same names with the same values", deployed: map[string]string{"LOG_LEVEL": "info", "DATABASE_URL": "${db_connectionString}", "PORT": "3000"}},
		{name: "main moved a variable into the pool setup", deployed: map[string]string{"LOG_LEVEL": "info", "PORT": "3000"}, want: []string{"DATABASE_URL"}},
		{name: "main dropped a variable the version still sets", deployed: map[string]string{"LOG_LEVEL": "info", "DATABASE_URL": "${db_connectionString}", "PORT": "3000", "OLD_URL": "http://old"}, want: []string{"OLD_URL"}},
		{name: "main changed a value", deployed: map[string]string{"LOG_LEVEL": "info", "DATABASE_URL": "${db_url}", "PORT": "3000"}, want: []string{"DATABASE_URL"}},
		{name: "a variable the setup takes from the one it extends", deployed: map[string]string{"DATABASE_URL": "${db_connectionString}", "PORT": "3000"}, want: []string{"LOG_LEVEL"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := poolSetupLag(mainZerops, "apipool", tt.deployed)
			if err != nil {
				t.Fatalf("poolSetupLag: %v", err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("lag = %q, want %q", got, tt.want)
			}
		})
	}
}

// setupRepo is a repository on the Mate's HQ: organization, application, name.
const setupRepo = leaseHQURL + "/git/o1/a1/api"

// setupHead is main's head the fake HQ answers.
const setupHead = "c0ffee0000000000000000000000000000000001"

// setupSource is HQ's deploy source of main's head.
type setupSource struct{}

func (setupSource) Open(context.Context, string, string) (CommitSource, error) {
	return CommitSource{Archive: io.NopCloser(strings.NewReader("source")), ZeropsYaml: setupZerops}, nil
}

// setupZerops is main's zerops file: the pool's setup gives it DATABASE_URL.
const setupZerops = `zerops:
  - setup: devpool
    run:
      base: nodejs@22
      envVariables:
        DATABASE_URL: ${db_connectionString}
      start: zcp-devsup run
`

// setupClient is the platform whose pool's active version becomes the one a
// build makes, and which notes how many reservations came before the build.
type setupClient struct {
	*platform.Mock
	swarm *fakeSwarm

	mu                  sync.Mutex
	built               string
	reservedBeforeBuild int
}

func (c *setupClient) BuildAndDeployAppVersion(ctx context.Context, id, config, setup string) (*platform.Process, error) {
	c.mu.Lock()
	c.built, c.reservedBeforeBuild = id, len(c.swarm.acquireReqs)
	c.mu.Unlock()
	c.WithProcess(&platform.Process{ID: "build-" + id, Status: platform.ProcessStatusFinished})
	return c.Mock.BuildAndDeployAppVersion(ctx, id, config, setup)
}

func (c *setupClient) GetService(ctx context.Context, id string) (*platform.ServiceStack, error) {
	svc, err := c.Mock.GetService(ctx, id)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil || c.built == "" {
		return svc, err
	}
	out := *svc
	out.ActiveAppVersion = &platform.ActiveAppVersionDigest{ID: c.built}
	return &out, nil
}

// newSetupFixture is a Mate's lease fixture whose pool runs version active,
// deployed with the variables vars, its repository on the Mate's HQ.
func newSetupFixture(t *testing.T, active string, vars []platform.ServiceEnvVar) (*leaseFixture, *setupClient) {
	t.Helper()
	fx := newLeaseFixture(t)
	mock := platform.NewMock().
		WithProject(&platform.Project{ID: "p1", Name: "proj"}).
		WithServices([]platform.ServiceStack{{
			ID: "svc-pool", ProjectID: "p1", Name: testPoolHost, Status: platform.ReadServiceStatus("ACTIVE"),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "swarm@1", ServiceStackTypeCategoryName: "USER"},
			ActiveAppVersion:     &platform.ActiveAppVersionDigest{ID: active},
		}}).
		WithAppVersionUserData(active, vars)
	client := &setupClient{Mock: mock, swarm: fx.swarm}
	fx.deps.Client = client
	fx.deps.MateEnabled = true
	fx.deps.HQAddress = func() string { return leaseHQURL }
	fx.deps.Env = func(key string) (string, bool) { return testPoolToken, key == testPoolHost+"_API_TOKEN" }
	fx.deps.PoolMain = PoolMain{
		Head:       func(context.Context, string) (string, error) { return setupHead, nil },
		ZeropsYaml: func(context.Context, string, string, string) (string, error) { return setupZerops, nil },
		Source:     setupSource{},
	}
	return fx, client
}

// witness: internal/ops/lease_pool_setup.go | if len(lag) == 0 { → if len(lag) != 0 {
func TestLeaseAcquire_LPSetupRebuild_APoolBehindMainsVariablesIsRebuiltBeforeTheReservation(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name        string
		vars        []platform.ServiceEnvVar
		wantRebuild bool
	}{
		{name: "the pool runs main's variables", vars: []platform.ServiceEnvVar{{Key: "DATABASE_URL", Content: "${db_connectionString}"}}},
		{name: "main moved DATABASE_URL into the pool setup", wantRebuild: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fx, client := newSetupFixture(t, "v-old", tt.vars)
			fx.swarm.acquired = acquiredAs(10)

			view, err := LeaseAcquire(t.Context(), fx.deps, testPoolHost, setupRepo, "crew-feature")
			if err != nil {
				t.Fatalf("LeaseAcquire: %v", err)
			}
			if !tt.wantRebuild {
				if client.built != "" || fx.swarm.rollouts != 0 {
					t.Errorf("built %q and rolled out %d times, want nothing for a pool that runs main's variables", client.built, fx.swarm.rollouts)
				}
				return
			}
			if client.built != "av-svc-pool-"+AppVersionName(setupHead) || client.reservedBeforeBuild != 0 {
				t.Errorf("built %q after %d reservations, want main's head built into the pool before any reservation", client.built, client.reservedBeforeBuild)
			}
			if fx.swarm.rollouts != 1 {
				t.Errorf("rollouts = %d, want the pool rolled out once its build is active", fx.swarm.rollouts)
			}
			if !strings.Contains(view.Note, "DATABASE_URL") {
				t.Errorf("note %q: want it to name the variable the pool ran otherwise than main", view.Note)
			}
		})
	}
}

// swapSwarm reserves its queue's containers in turn.
type swapSwarm struct {
	*fakeSwarm
	queue []platform.SwarmAcquired
}

func (s *swapSwarm) Acquire(ctx context.Context, req platform.SwarmAcquireRequest) (platform.SwarmAcquired, error) {
	s.acquired, s.queue = s.queue[0], s.queue[1:]
	return s.fakeSwarm.Acquire(ctx, req)
}

// witness: internal/ops/lease_pool_setup.go | return err != nil || len(lag) == 0 → return err != nil || len(lag) >= 0
func TestLeaseAcquire_LPSetupSwap_AContainerOfAnOlderVersionIsHandedBack(t *testing.T) {
	t.Parallel()
	fx, client := newSetupFixture(t, "v-new", []platform.ServiceEnvVar{{Key: "DATABASE_URL", Content: "${db_connectionString}"}})
	client.WithAppVersionUserData("v-old", nil)
	older, current := acquiredAs(4), acquiredAs(10)
	older.Container.ID, older.Container.AppVersionID = "c-old", "v-old"
	current.Container.ID, current.Container.AppVersionID = "c-new", "v-new"
	swarm := &swapSwarm{fakeSwarm: fx.swarm, queue: []platform.SwarmAcquired{older, current}}
	fx.deps.Swarm = func(string, string) SwarmAPI { return swarm }

	view, err := LeaseAcquire(t.Context(), fx.deps, testPoolHost, setupRepo, "crew-feature")
	if err != nil {
		t.Fatalf("LeaseAcquire: %v", err)
	}
	if len(fx.swarm.deletes) != 1 || fx.swarm.deletes[0].id != "c-old" {
		t.Errorf("deletes = %+v, want the older version's container handed back with its own lease", fx.swarm.deletes)
	}
	if view.Alias != "devpool-10" {
		t.Errorf("leased %s, want devpool-10, the container that runs main's variables", view.Alias)
	}
}
