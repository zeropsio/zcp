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
			main, _, err := setupRunVariables(mainZerops, "apipool")
			if err != nil {
				t.Fatalf("setupRunVariables: %v", err)
			}
			if got := poolSetupLag(main, tt.deployed); !slices.Equal(got, tt.want) {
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

// setupClient is the platform on which a pool's build ends ended, and makes
// its version the pool's active one when that is FINISHED.
type setupClient struct {
	*platform.Mock
	ended string

	mu     sync.Mutex
	built  string
	builds int
}

func (c *setupClient) BuildAndDeployAppVersion(ctx context.Context, id, config, setup string) (*platform.Process, error) {
	c.mu.Lock()
	c.builds++
	if c.ended == platform.ProcessStatusFinished {
		c.built = id
	}
	c.mu.Unlock()
	c.WithProcess(&platform.Process{ID: "build-" + id, Status: c.ended})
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
	client := &setupClient{Mock: mock, ended: platform.ProcessStatusFinished}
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

// heldBack is the background work a lease call started and that has not run.
type heldBack struct {
	mu   sync.Mutex
	work []func()
}

func (h *heldBack) hold(fn func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.work = append(h.work, fn)
}

func (h *heldBack) run() {
	h.mu.Lock()
	work := h.work
	h.work = nil
	h.mu.Unlock()
	for _, fn := range work {
		fn()
	}
}

// witness: internal/ops/lease_pool_setup.go | if len(lag) == 0 { → if len(lag) != 0 {
// witness: internal/ops/lease_pool_setup.go | d.Warm.spawn(func() { → func(run func()) { run() }(func() {
// witness: internal/ops/lease_pool_setup.go | rollOut := func() { rollOutPool(context.WithoutCancel(ctx), d, rp) } → rollOut := func() {}
// witness: internal/ops/lease_pool_setup.go | writePoolSetupCheck(d.StateDir, pool, poolSetupCheck{Main: head, Version: active.ID}) → _ = head
func TestLeaseAcquire_LPSetupRebuild_AnAcquireHasItsCopyBeforeThePoolIsRebuilt(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name        string
		vars        []platform.ServiceEnvVar
		wantRebuild bool
	}{
		{name: "the pool runs main's variables, in a version zcp did not compare yet", vars: []platform.ServiceEnvVar{{Key: "DATABASE_URL", Content: "${db_connectionString}"}}},
		{name: "main moved DATABASE_URL into the pool setup", wantRebuild: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fx, client := newSetupFixture(t, "v-old", tt.vars)
			fx.swarm.acquired = acquiredAs(10)
			var later heldBack
			fx.deps.Warm = &LeaseWarm{Go: later.hold}

			view, err := LeaseAcquire(t.Context(), fx.deps, testPoolHost, setupRepo, "crew-feature")
			if err != nil {
				t.Fatalf("LeaseAcquire: %v", err)
			}
			if client.builds != 0 {
				t.Error("the pool was built before the acquire answered, want the build in the background")
			}
			later.run()
			if !tt.wantRebuild {
				// The rebuild that made the version may have ended with its zcp
				// before the pool was rolled out.
				if client.builds != 0 || fx.swarm.rollouts != 1 || strings.Contains(view.Note, "main") {
					t.Errorf("%d builds, %d rollouts, note %q, want one rollout alone", client.builds, fx.swarm.rollouts, view.Note)
				}
				fx.swarm.acquired = acquiredAs(11)
				if _, err := LeaseAcquire(t.Context(), fx.deps, testPoolHost, setupRepo, "crew-second"); err != nil {
					t.Fatalf("LeaseAcquire: %v", err)
				}
				later.run()
				if fx.swarm.rollouts != 1 {
					t.Errorf("%d rollouts after a second acquire of the same version, want 1", fx.swarm.rollouts)
				}
				return
			}
			if client.built != "av-svc-pool-"+AppVersionName(setupHead) || fx.swarm.rollouts != 1 {
				t.Errorf("built %q and rolled out %d times, want main's head built into the pool and one rollout", client.built, fx.swarm.rollouts)
			}
			if !strings.Contains(view.Note, "DATABASE_URL") || !strings.Contains(view.Note, "in the background") {
				t.Errorf("note %q, want the variable the pool runs otherwise than main, and the rebuild in the background", view.Note)
			}
		})
	}
}

// witness: internal/ops/lease_pool_setup.go | Over: &rp.svc.ActiveAppVersion.ID, → Over: nil,
func TestLeaseAcquire_LPSetupOvertaken_APoolDeployedAfterTheComparisonKeepsItsVersion(t *testing.T) {
	t.Parallel()
	fx, client := newSetupFixture(t, "v-old", nil)
	fx.swarm.acquired = acquiredAs(10)
	var later heldBack
	fx.deps.Warm = &LeaseWarm{Go: later.hold}
	view, err := LeaseAcquire(t.Context(), fx.deps, testPoolHost, setupRepo, "crew-feature")
	if err != nil || !strings.Contains(view.Note, "DATABASE_URL") {
		t.Fatalf("want an acquire that found the missing variable, got %q, %v", view.Note, err)
	}
	client.built = "v-new"
	later.run()
	if client.builds != 0 || fx.swarm.rollouts != 0 || client.built != "v-new" {
		t.Errorf("%d builds, %d rollouts, active %q, want the newer version left alone", client.builds, fx.swarm.rollouts, client.built)
	}
	if check := readPoolSetupCheck(fx.deps.StateDir, testPoolHost); check != (poolSetupCheck{}) {
		t.Errorf("saved %+v for a rebuild that never started", check)
	}
}

// witness: internal/ops/lease_pool_setup.go | return kept.Note → return ""
// witness: internal/ops/lease_pool_setup.go | if kept.Main == head && kept.Version == active.ID { → if kept.Note == "" && kept.Main == head && kept.Version == active.ID {
// witness: internal/ops/lease_pool_setup.go | targetService=%q sha=\"origin/main\"", differs → targetService=%q", differs
func TestLeaseAcquire_LPSetupFailed_AFailedRebuildIsSaidAndNotRepeated(t *testing.T) {
	t.Parallel()
	fx, client := newSetupFixture(t, "v-old", nil)
	client.ended = platform.ProcessStatusFailed
	fx.deps.Warm = &LeaseWarm{Go: func(fn func()) { fn() }}
	var last LeaseView
	for i, branch := range []string{"crew-one", "crew-two"} {
		fx.swarm.acquired = acquiredAs(int64(10 + i))
		view, err := LeaseAcquire(t.Context(), fx.deps, testPoolHost, setupRepo, branch)
		if err != nil {
			t.Fatalf("LeaseAcquire %s: %v", branch, err)
		}
		last = view
	}
	if client.builds != 1 {
		t.Errorf("builds = %d, want the failed build of the same main not started again", client.builds)
	}
	for _, want := range []string{"could not rebuild it", "its build ended failed", `targetService="devpool" sha="origin/main"`} {
		if !strings.Contains(last.Note, want) {
			t.Errorf("note %q, want %q: that the rebuild failed, on what, and how to try again", last.Note, want)
		}
	}
}
