// Tests for: dev_server.go, dev_server_envelope.go, dev_server_memory.go — a
// dev server in a dev-pool lease (docs/spec-workflows.md §8 "Dev pools (DP)",
// docs/spec-mate.md §2.8a): the lease alias is the host the supervisor is
// driven over, and the pool is the service every platform fact comes from.
package ops

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/ops/devservertest"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/state/leases"
)

// previewDeclaration declares web (:3000) with a preview base of 9000.
const previewDeclaration = `{"version":1,"previewPortBase":9000,"servers":[{"name":"web","port":3000,"command":"pnpm dev"}]}`

// leaseState is a state directory holding the record of lease devpool-3.
func leaseState(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := writeLeaseRecord(dir, leases.Record{
		PoolHostname: "devpool", PoolServiceID: "svc-pool", ContainerID: "c-3", ContainerNumber: 3,
		ContainerHostname: "node-id-3.runtime.devpool.zerops", Lease: "lease-secret", Branch: "feat-x", Repo: testRepoID, AcquiredAt: "2026-10-23T12:00:00Z",
	}); err != nil {
		t.Fatalf("write lease record: %v", err)
	}
	return dir
}

// poolClient is a project whose only service is the pool devpool: it has no
// service named after the lease alias.
func poolClient(maxRAM float64, ports ...platform.Port) *platform.Mock {
	pool := platform.ServiceStack{
		ID: "svc-pool", Name: "devpool", ProjectID: "p1", Status: platform.ReadServiceStatus("ACTIVE"), SubdomainAccess: true, Ports: ports,
		ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeCategoryName: "USER", ServiceStackTypeVersionName: "swarm@1"},
	}
	if maxRAM > 0 {
		pool.CustomAutoscaling = &platform.CustomAutoscaling{MaxRAM: maxRAM}
	}
	return platform.NewMock().
		WithProject(&platform.Project{ID: "p1", Name: "test", SubdomainHost: "abc1.prg1.zerops.app"}).
		WithServices([]platform.ServiceStack{pool})
}

// hostRecorder records the host every SSH command is sent to.
type hostRecorder struct {
	*devservertest.Container
	mu    sync.Mutex
	hosts []string
}

func (h *hostRecorder) ExecSSH(ctx context.Context, hostname, command string) ([]byte, error) {
	h.mu.Lock()
	h.hosts = append(h.hosts, hostname)
	h.mu.Unlock()
	return h.Container.ExecSSH(ctx, hostname, command)
}

func (h *hostRecorder) sentTo() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.hosts)
}

func TestDevServer_LeaseAlias_DrivesSupervisorOverAlias(t *testing.T) {
	t.Parallel()
	stateDir := leaseState(t)
	for _, action := range []string{"start", "status", "stop", "logs"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			c := devservertest.NewSupervised(previewDeclaration)
			c.Servers["web"].PreviewPort = 9003
			c.Logs = map[string][]string{"web": {"ready"}}
			rec := &hostRecorder{Container: c}

			result, err := ExecuteDevServer(context.Background(), rec, poolClient(0), "p1",
				DevServerParams{Action: action, Hostname: "devpool-3", StateDir: stateDir})
			if err != nil {
				t.Fatalf("%s on a lease alias: %v", action, err)
			}

			hosts := rec.sentTo()
			if len(hosts) == 0 {
				t.Fatal("nothing was sent over SSH")
			}
			for _, h := range hosts {
				if h != "devpool-3" {
					t.Errorf("SSH was sent to %q, want the alias devpool-3 only (all: %v)", h, hosts)
				}
			}
			if sentWith(c, "zcp-devsup ctl") == 0 {
				t.Errorf("the supervisor was never driven: %v", c.Sent())
			}
			if result.Hostname != "devpool-3" || result.Pool != "devpool" {
				t.Errorf("hostname/pool = %q/%q, want devpool-3/devpool", result.Hostname, result.Pool)
			}
			if result.PreviewPort != 9003 {
				t.Errorf("previewPort = %d, want the supervisor's 9003", result.PreviewPort)
			}
		})
	}
}

func TestDevServer_LeaseAlias_NeedsNoServiceOfThatName(t *testing.T) {
	t.Parallel()
	stateDir := leaseState(t)
	c := devservertest.NewSupervised(previewDeclaration)
	// devpool-4 has the shape of an alias but no record: it is looked up as the
	// service it would have to be, as before, and is not found.
	_, err := ExecuteDevServer(context.Background(), c, poolClient(0), "p1",
		DevServerParams{Action: "status", Hostname: "devpool-4", StateDir: stateDir})
	var pe *platform.PlatformError
	if !errors.As(err, &pe) || pe.Code != platform.ErrServiceNotFound {
		t.Fatalf("an unrecorded alias: err = %v, want service not found", err)
	}
	if len(c.Sent()) != 0 {
		t.Errorf("nothing may be sent to an unrecorded alias: %v", c.Sent())
	}
}

func TestDevServer_LeaseAlias_WithoutSupervisorIsNotMovedOntoOne(t *testing.T) {
	t.Parallel()
	stateDir := leaseState(t)
	c := &devservertest.Container{Declaration: previewDeclaration}

	_, err := ExecuteDevServer(context.Background(), c, poolClient(0), "p1",
		DevServerParams{Action: "start", Hostname: "devpool-3", StateDir: stateDir, Command: "pnpm dev", Port: 3000})

	// The move onto the supervisor redeploys a dev service; a lease is a pool
	// container, which only a rollout of its pool replaces.
	var noSup *NoSupervisorError
	var pe *platform.PlatformError
	if errors.As(err, &noSup) || !errors.As(err, &pe) {
		t.Fatalf("err = %v, want a refusal that is not NoSupervisorError", err)
	}
	if !strings.Contains(pe.Message, "devpool") || !strings.Contains(pe.Suggestion, "action=rollout pool=\"devpool\"") {
		t.Errorf("the refusal must name the pool and its rollout: %q / %q", pe.Message, pe.Suggestion)
	}
}

func TestLeasePreviewURL_BuiltFromThePoolsSubdomainAndThePreviewPort(t *testing.T) {
	t.Parallel()
	httpPorts := []platform.Port{{Port: 9001, HTTPSupport: true}, {Port: 9002, HTTPSupport: true}, {Port: 9003, HTTPSupport: true}}
	tests := []struct {
		name   string
		client *platform.Mock
		port   int
		want   string
	}{
		{name: "the slot's port is declared with httpSupport", client: poolClient(0, httpPorts...), port: 9003, want: "https://devpool-abc1-9003.prg1.zerops.app"},
		{name: "a port the pool does not declare", client: poolClient(0, httpPorts...), port: 9009},
		// A pool reports its preview ports without httpSupport while its
		// subdomain is off — the flag follows the subdomain — and right after
		// it was switched on (2026-10-27, every pool of three sessions): the
		// lease's preview port, previewPortBase + its stable number, is
		// declared all the same, and its subdomain serves it.
		{name: "a declared preview port the pool reports without httpSupport", client: poolClient(0, platform.Port{Port: 9003, Protocol: "tcp"}), port: 9003, want: "https://devpool-abc1-9003.prg1.zerops.app"},
		{name: "no preview port", client: poolClient(0, httpPorts...), port: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := LeasePreviewURL(context.Background(), tt.client, "p1", "devpool", tt.port)
			if got != tt.want {
				t.Fatalf("LeasePreviewURL = %q, want %q", got, tt.want)
			}
		})
	}

	// witness: internal/ops/dev_server_envelope.go | if requireOn && !svc.SubdomainAccess { → if false {
	t.Run("the pool's subdomain is off", func(t *testing.T) {
		t.Parallel()
		off := poolClient(0, httpPorts...)
		off.WithServices([]platform.ServiceStack{{ID: "svc-pool", Name: "devpool", ProjectID: "p1", Status: platform.ReadServiceStatus("ACTIVE"), Ports: httpPorts}})
		if got := LeasePreviewURL(context.Background(), off, "p1", "devpool", 9003); got != "" {
			t.Fatalf("LeasePreviewURL = %q with the subdomain off, want none", got)
		}
	})
}

func TestDevServerStates_LeaseAlias_PreviewServerCarriesThePreviewURL(t *testing.T) {
	t.Parallel()
	stateDir := leaseState(t)
	c := devservertest.NewSupervised(previewDeclaration)
	c.Servers["web"].PreviewPort = 9003
	client := poolClient(0, platform.Port{Port: 9003, HTTPSupport: true})
	result, err := ExecuteDevServer(context.Background(), c, client, "p1",
		DevServerParams{Action: "status", Hostname: "devpool-3", StateDir: stateDir})
	if err != nil {
		t.Fatal(err)
	}

	states := DevServerStates(context.Background(), client, "p1", result)

	if len(states) != 1 || states[0].Name != "web" || states[0].Port != 3000 {
		t.Fatalf("states = %+v, want web on its declared port 3000", states)
	}
	if want := "https://devpool-abc1-9003.prg1.zerops.app"; states[0].URL != want {
		t.Errorf("url = %q, want the preview URL %q", states[0].URL, want)
	}
}

func TestDevServerMemory_LeaseAdviceNamesPool(t *testing.T) {
	t.Parallel()
	stateDir := leaseState(t)
	c := memoryContainer(6, 5, map[string]float64{"web": 2.5})
	// The pool's max RAM is the ceiling: it scales every container of the pool.
	client := poolClient(6)

	_, err := ExecuteDevServer(context.Background(), c, client, "p1",
		DevServerParams{Action: "start", Hostname: "devpool-3", Name: "api", StateDir: stateDir})

	var pe *platform.PlatformError
	if !errors.As(err, &pe) {
		t.Fatalf("want a memory refusal, got %v", err)
	}
	for _, want := range []string{"Not starting api on devpool-3", "6.0 GiB"} {
		if !strings.Contains(pe.Message, want) {
			t.Errorf("message %q lacks %q", pe.Message, want)
		}
	}
	if !strings.Contains(pe.Message, "devpool") || !strings.Contains(pe.Message, "every container of the pool") {
		t.Errorf("the advice must name the pool and say its max RAM scales every container: %q", pe.Message)
	}
	if strings.Contains(pe.Message, "the service's max RAM") {
		t.Errorf("a lease is not advised to raise a service's max RAM: %q", pe.Message)
	}
	if !strings.Contains(pe.Suggestion, `serviceHostname="devpool"`) || !strings.Contains(pe.Suggestion, "action=stop") {
		t.Errorf("suggestion %q must scale the pool and still offer stopping a server", pe.Suggestion)
	}
}

func TestDevServerMemory_LeaseCeilingIsThePoolsMaxRAM(t *testing.T) {
	t.Parallel()
	stateDir := leaseState(t)
	// 4 GiB granted, 3 used, web holds 2.5: against the grant it is refused; the
	// pool can grow to 8 GiB, which leaves room.
	c := memoryContainer(4, 3, map[string]float64{"web": 2.5})
	if _, err := ExecuteDevServer(context.Background(), c, poolClient(8), "p1",
		DevServerParams{Action: "start", Hostname: "devpool-3", Name: "api", StateDir: stateDir}); err != nil {
		t.Fatalf("an 8 GiB pool ceiling leaves room for api: %v", err)
	}
}

func TestDeclareDevServer_KeepsThePreviewPortBaseAndMarks(t *testing.T) {
	t.Parallel()
	d, err := devsup.ParseDeclaration([]byte(`{"version":1,"previewPortBase":9000,"servers":[{"name":"web","port":3000,"command":"a","preview":true}]}`))
	if err != nil {
		t.Fatal(err)
	}
	// A start that adds a server, and one that changes web's command, both
	// write the file back: the repo's preview base and mark must survive.
	for name, want := range map[string]devsup.Server{
		"added":   {Name: "api", Port: 8080, Command: "b"},
		"changed": {Name: "web", Port: 3000, Command: "c", Preview: true},
	} {
		got, changed := DeclareDevServer(d, want)
		if !changed {
			t.Fatalf("%s: not written", name)
		}
		if got.PreviewPortBase != 9000 {
			t.Errorf("%s: previewPortBase = %d, want 9000", name, got.PreviewPortBase)
		}
		if i := slices.IndexFunc(got.Servers, func(s devsup.Server) bool { return s.Name == "web" }); i < 0 || !got.Servers[i].Preview {
			t.Errorf("%s: web lost its preview mark: %+v", name, got.Servers)
		}
	}
}

// wiringRepo is the repository of the wiring tests' branch feat-x.
const wiringRepo = "https://github.com/acme/app"

// wiringState is a state directory holding branch feat-x of wiringRepo on two
// pools — hqpool-7 and webpool-3, the group — and apipool-2 on another branch.
func wiringState(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, r := range []leases.Record{
		{PoolHostname: "hqpool", PoolServiceID: "svc-hq", ContainerID: "c-7", ContainerNumber: 7, ContainerHostname: "node-id-7.runtime.hqpool.zerops",
			Lease: "hq-lease", Branch: "feat-x", Repo: wiringRepo, AcquiredAt: "2026-10-23T11:00:00Z"},
		{PoolHostname: "webpool", PoolServiceID: "svc-web", ContainerID: "c-3", ContainerNumber: 3, ContainerHostname: "node-id-3.runtime.webpool.zerops",
			Lease: "web-lease", Branch: "feat-x", Repo: wiringRepo, AcquiredAt: "2026-10-23T12:00:00Z"},
		{PoolHostname: "apipool", PoolServiceID: "svc-api", ContainerID: "c-2", ContainerNumber: 2, ContainerHostname: "node-id-2.runtime.apipool.zerops",
			Lease: "api-lease", Branch: "other", Repo: wiringRepo, AcquiredAt: "2026-10-23T10:00:00Z"},
	} {
		if err := writeLeaseRecord(dir, r); err != nil {
			t.Fatalf("write lease record: %v", err)
		}
	}
	return dir
}

// siblingDeclaration declares web (:3000).
const siblingDeclaration = `{"version":1,"servers":[{"name":"web","port":3000,"command":"pnpm dev"}]}`

// onlyAPIYAML has web's servers read only the api's host, a part the branch
// does not lease.
const onlyAPIYAML = `zerops:
  - setup: webpool
    run:
      envVariables:
        API_HOST: apistage
`

// wiredContainer is a lease running siblingDeclaration whose checkout's
// zerops.yaml (overlayYAML) has web's servers read hq's host (the branch
// leases hqpool), the api's (it does not) and its own.
func wiredContainer() *devservertest.Container {
	c := devservertest.NewSupervised(siblingDeclaration)
	c.YAML = overlayYAML
	return c
}

// wantWebOverlay is the overlay webpool-3's servers get from overlayYAML.
var wantWebOverlay = map[string]string{"HQ_HOST": "node-id-7.runtime.hqpool.zerops", "SELF_HOST": "node-id-3.runtime.webpool.zerops"}

// firstSent is the index of the first command containing every part, -1 when none.
func firstSent(cmds []string, parts ...string) int {
	for i, cmd := range cmds {
		all := true
		for _, p := range parts {
			all = all && strings.Contains(cmd, p)
		}
		if all {
			return i
		}
	}
	return -1
}

func TestDevServer_LeaseSiblingEnv_SendsFullOverlayBeforeStart(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		params DevServerParams
		// runs: a server new to the lease runs outside the declaration (ctl run),
		// which the start never writes.
		runs bool
	}{
		{name: "a declared server", params: DevServerParams{Action: "start", Name: "web"}},
		{name: "a restart of a declared server", params: DevServerParams{Action: "restart", Name: "web"}},
		{name: "a new server, run outside the declaration", params: DevServerParams{Action: "start", Name: "admin", Command: "pnpm admin", Port: 4200}, runs: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := wiredContainer()
			p := tt.params
			p.Hostname, p.StateDir = "webpool-3", wiringState(t)

			p.PoolParts = overlayParts
			result, err := ExecuteDevServer(context.Background(), c, overlayClient(), "p1", p)
			if err != nil {
				t.Fatalf("%s: %v", p.Action, err)
			}

			cmds := c.Sent()
			env := firstSent(cmds, "zcp-devsup ctl 'env'")
			if env < 0 {
				t.Fatalf("no ctl env was sent: %v", cmds)
			}
			want := "zcp-devsup ctl 'env' '--set' 'HQ_HOST=node-id-7.runtime.hqpool.zerops' '--set' 'SELF_HOST=node-id-3.runtime.webpool.zerops' --json"
			if !strings.Contains(cmds[env], want) {
				t.Errorf("ctl env = %q, want the full overlay, every value quoted:\n%s", cmds[env], want)
			}
			start := firstSent(cmds, "zcp-devsup ctl '"+p.Action+"' '"+p.Name+"'")
			if start < 0 {
				start = firstSent(cmds, "zcp-devsup ctl 'start' '"+p.Name+"'")
			}
			if tt.runs {
				start = firstSent(cmds, "zcp-devsup ctl 'run' '--name' '"+p.Name+"'")
			}
			if start < 0 || env > start {
				t.Errorf("ctl env (%d) must come before the start (%d): %v", env, start, cmds)
			}
			if tt.runs {
				if write := firstSent(cmds, "dev-servers.json.tmp"); write >= 0 {
					t.Errorf("a lease's new server was written into the declaration: %v", cmds[write])
				}
			}
			if !maps.Equal(c.Env, wantWebOverlay) {
				t.Errorf("the supervisor's overlay = %v, want %v", c.Env, wantWebOverlay)
			}
			if result.Reaches == nil || !slices.Equal(slices.Sorted(maps.Keys(result.Reaches.Set)), []string{"HQ_HOST", "SELF_HOST"}) || !slices.Equal(result.Reaches.LeftToContainerEnv, []string{"API_HOST"}) {
				t.Errorf("reaches = %+v, want HQ_HOST and SELF_HOST set and API_HOST left to the container's env", result.Reaches)
			}
			if !result.Running {
				t.Errorf("result = %+v, want the server running", result)
			}
		})
	}
}

func TestDevServer_LeaseSiblingEnv_PoolNotHeld_LeftToContainerEnv(t *testing.T) {
	t.Parallel()
	// apipool is leased, but on another branch: it is no member of feat-x's
	// group, so API_HOST keeps the container's own value (the part's stage).
	c := wiredContainer()
	result, err := ExecuteDevServer(context.Background(), c, overlayClient(), "p1",
		DevServerParams{Action: "start", Hostname: "webpool-3", Name: "web", StateDir: wiringState(t), PoolParts: overlayParts})
	if err != nil {
		t.Fatal(err)
	}
	if _, set := c.Env["API_HOST"]; set {
		t.Errorf("API_HOST is in the overlay (%v): another branch's lease of apipool is no sibling", c.Env)
	}
	if strings.Contains(strings.Join(c.Sent(), "\n"), "apipool") {
		t.Errorf("a command names apipool: %v", c.Sent())
	}
	if result.Reaches == nil || !slices.Equal(result.Reaches.LeftToContainerEnv, []string{"API_HOST"}) {
		t.Fatalf("reaches = %+v, want API_HOST left to the container's env", result.Reaches)
	}
	for _, want := range []string{"API_HOST", "apistage", "container's own", "HQ_HOST reaching hqstage at node-id-7.runtime.hqpool.zerops", "feat-x"} {
		if !strings.Contains(result.Message, want) {
			t.Errorf("message %q lacks %q", result.Message, want)
		}
	}
}

func TestDevServer_LeaseEmptyOverlay_StillSentToReplaceAPreviousHolders(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		yaml string
	}{
		{name: "no value points at a part", yaml: devservertest.SupervisedYAML},
		{name: "values point only at parts the branch does not lease", yaml: onlyAPIYAML},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := devservertest.NewSupervised(previewDeclaration)
			c.YAML = tt.yaml
			// What the container's previous holder left on its supervisor.
			c.Env = map[string]string{"HQ_HOST": "node-id-9.runtime.hqpool.zerops"}

			if _, err := ExecuteDevServer(context.Background(), c, overlayClient(), "p1",
				DevServerParams{Action: "start", Hostname: "webpool-3", Name: "web", StateDir: wiringState(t), PoolParts: overlayParts}); err != nil {
				t.Fatal(err)
			}
			cmds := c.Sent()
			env, start := firstSent(cmds, "zcp-devsup ctl 'env' '--clear' --json"), firstSent(cmds, "zcp-devsup ctl 'start' 'web'")
			if env < 0 || start < 0 || env > start {
				t.Fatalf("want ctl env --clear before the start, got %v", cmds)
			}
			if len(c.Env) != 0 {
				t.Errorf("the overlay = %v, want the previous holder's cleared", c.Env)
			}
		})
	}
}

func TestDevServer_SupervisorWithoutEnvCapability_NotSentEnv(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		yaml     string
		wantLeft []string
	}{
		{name: "no value points at a part", yaml: devservertest.SupervisedYAML},
		{name: "values point only at parts the branch does not lease", yaml: onlyAPIYAML, wantLeft: []string{"API_HOST"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := devservertest.NewSupervised(previewDeclaration)
			c.YAML = tt.yaml
			c.Capabilities = nil // a pool image pinning a zcp-devsup older than `ctl env`

			result, err := ExecuteDevServer(context.Background(), c, overlayClient(), "p1",
				DevServerParams{Action: "start", Hostname: "webpool-3", Name: "web", StateDir: wiringState(t), PoolParts: overlayParts})
			if err != nil {
				t.Fatalf("an empty overlay starts as before on an older supervisor: %v", err)
			}
			if n := sentWith(c, "zcp-devsup ctl 'env'"); n != 0 {
				t.Errorf("ctl env sent %d times to a supervisor that does not list it: %v", n, c.Sent())
			}
			if !result.Running {
				t.Errorf("result = %+v, want web running", result)
			}
			if len(tt.wantLeft) > 0 && (result.Reaches == nil || !slices.Equal(result.Reaches.LeftToContainerEnv, tt.wantLeft)) {
				t.Errorf("reaches = %+v, want %v left to the container's env", result.Reaches, tt.wantLeft)
			}
		})
	}
}

func TestDevServer_SupervisorWithoutEnvCapability_NonEmptyOverlay_RefusedWithRecovery(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"start", "restart"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			c := wiredContainer()
			c.Capabilities = nil

			_, err := ExecuteDevServer(context.Background(), c, overlayClient(), "p1",
				DevServerParams{Action: action, Hostname: "webpool-3", Name: "web", StateDir: wiringState(t), PoolParts: overlayParts})
			var pe *platform.PlatformError
			if !errors.As(err, &pe) {
				t.Fatalf("err = %v, want a refusal", err)
			}
			for _, want := range []string{"webpool-3", "webpool", "v9.300.0", "HQ_HOST", "env"} {
				if !strings.Contains(pe.Message, want) {
					t.Errorf("message %q lacks %q", pe.Message, want)
				}
			}
			for _, want := range []string{"zcp-devsup", `zerops_lease action=release lease="webpool-3"`, "acquire"} {
				if !strings.Contains(pe.Suggestion, want) {
					t.Errorf("suggestion %q lacks %q", pe.Suggestion, want)
				}
			}
			for _, banned := range []string{"zcp-devsup ctl 'env'", "dev-servers.json.tmp", "zcp-devsup ctl 'reload'", "zcp-devsup ctl 'start'", "zcp-devsup ctl 'restart'"} {
				if n := sentWith(c, banned); n != 0 {
					t.Errorf("a refused start sent %q: %v", banned, c.Sent())
				}
			}
		})
	}
}

func TestDevServer_LeaseSiblingEnv_ChangedOverlay_ReadsStatusBeforeStart(t *testing.T) {
	t.Parallel()
	// web runs under the overlay a previous start set; the new one restarts it
	// in the supervisor's own goroutine, after the env answer.
	c := wiredContainer()
	c.Env = map[string]string{"HQ_HOST": "node-id-9.runtime.hqpool.zerops"}

	result, err := ExecuteDevServer(context.Background(), c, overlayClient(), "p1",
		DevServerParams{Action: "start", Hostname: "webpool-3", Name: "web", StateDir: wiringState(t), PoolParts: overlayParts})
	if err != nil {
		t.Fatal(err)
	}
	cmds := c.Sent()
	env, start := firstSent(cmds, "zcp-devsup ctl 'env'"), firstSent(cmds, "zcp-devsup ctl 'start' 'web'")
	status := -1
	for i := env + 1; env >= 0 && i < len(cmds); i++ {
		if strings.Contains(cmds[i], "zcp-devsup ctl 'status' --json") {
			status = i
			break
		}
	}
	if env < 0 || status < 0 || start < 0 || status > start {
		t.Fatalf("want ctl env, then a status read, then the start: %v", cmds)
	}
	if got := c.Servers["web"]; got.Restarts != 1 || got.LastRestartReason != "env changed" {
		t.Errorf("web restarts = %d (%q), want the supervisor's one restart under the new overlay, and no second", got.Restarts, got.LastRestartReason)
	}
	if !result.Running {
		t.Errorf("result = %+v, want web running", result)
	}
}

func TestDevServer_DevServiceNotALease_NoEnvCall(t *testing.T) {
	t.Parallel()
	// A dev service's values may point at a part (a repository shared with
	// pools): zcp sends an overlay only to a lease's supervisor.
	c := devservertest.NewSupervised(`{"version":1,"servers":[{"name":"appdev","port":3000,"command":"pnpm dev"}]}`)
	c.YAML = overlayYAML
	result := runDevServer(t, c, DevServerParams{Action: "start", Hostname: "appdev", StateDir: wiringState(t), PoolParts: overlayParts})
	if n := sentWith(c, "zcp-devsup ctl 'env'"); n != 0 {
		t.Errorf("ctl env sent to a dev service: %v", c.Sent())
	}
	if result.Reaches != nil || len(c.Env) != 0 {
		t.Errorf("reaches = %+v, overlay %v; want none on a dev service", result.Reaches, c.Env)
	}
}

// witness: internal/ops/dev_server.go | runtimeEntry := p.lease != nil && !isDeclared && leaseHasDeclaredPreview(ds.Declared, p.lease.Pool) → runtimeEntry := p.lease != nil && !isDeclared
func TestDevServer_LeaseDeclaresItsPoolAsService(t *testing.T) {
	t.Parallel()
	// The repository's one declaration holds every part's servers; a lease's
	// supervisor runs only those naming its pool (or none).
	c := devservertest.NewSupervised(`{"version":1,"servers":[{"name":"hq","port":8080,"command":"go run .","cwd":"apps/hq","service":"hqpool"}]}`)
	stateDir := leaseState(t)

	if _, err := ExecuteDevServer(context.Background(), c, poolClient(0), "p1",
		DevServerParams{Action: "start", Hostname: "devpool-3", Name: "web", Command: "pnpm dev", Port: 3000, StateDir: stateDir}); err != nil {
		t.Fatal(err)
	}
	d, err := devsup.ParseDeclaration([]byte(c.Declaration))
	if err != nil {
		t.Fatal(err)
	}
	services := map[string]string{}
	for _, s := range d.Servers {
		services[s.Name] = s.Service
	}
	if want := map[string]string{"hq": "hqpool", "web": "devpool"}; !maps.Equal(services, want) {
		t.Errorf("declared services = %v, want %v (the new entry names the lease's pool)", services, want)
	}
}

// witness: internal/ops/dev_server.go | case runtimeEntry || ownRun: → case runtimeEntry:
// witness: internal/ops/dev_server.go | case p.lease != nil && isDeclared: → case false:
// witness: internal/ops/dev_server_supervisor.go | own.Replaces != nil && own.Replaces.SameRun(s) → false
func TestDevServer_DSLeaseRun_ACommandStaysInItsCopy(t *testing.T) {
	t.Parallel()
	c := devservertest.NewSupervised(previewDeclaration)
	state := leaseState(t)
	own := "pnpm dev --host"
	for _, call := range []struct {
		action, command, runs string
		restarts              int
	}{
		{"start", own, own, 1},
		{"status", "", own, 1},
		{"start", "", own, 1},
		{"restart", own, own, 2},
		{"restart", "pnpm dev", "", 3},
	} {
		result, err := ExecuteDevServer(context.Background(), c, poolClient(0), "p1",
			DevServerParams{Action: call.action, Hostname: "devpool-3", Name: "web", Command: call.command, StateDir: state})
		if err != nil {
			t.Fatalf("%s %q: %v", call.action, call.command, err)
		}
		if c.Declaration != previewDeclaration {
			t.Fatalf("%s %q edited the repository's declaration: %s", call.action, call.command, c.Declaration)
		}
		if web := c.Servers["web"]; web.Command != call.runs || web.Restarts != call.restarts {
			t.Errorf("%s %q left web on its own %q after %d restarts, want %q after %d", call.action, call.command, web.Command, web.Restarts, call.runs, call.restarts)
		}
		if told := strings.Contains(result.Message, devsup.DeclarationPath+" is unchanged and declares `pnpm dev`"); told != (call.runs != "") {
			t.Errorf("%s %q answered %q; it names the declaration while the copy runs its own command, and only then", call.action, call.command, result.Message)
		}
	}
}

// witness: internal/ops/dev_server.go | if ownRun && !ds.Supervisor.Supports(devsup.CapabilityRunDeclared) { → if false {
// witness: internal/ops/dev_server.go | if p.lease != nil && isDeclared && want.Port != existing.Port { → if false {
func TestDevServer_DSLeaseRunRefused_NothingChanges(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		older bool
		p     DevServerParams
	}{
		{"an older supervisor", true, DevServerParams{Command: "pnpm dev --host"}},
		{"another port", false, DevServerParams{Command: "pnpm dev --port 4000", Port: 4000}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := devservertest.NewSupervised(previewDeclaration)
			if tt.older {
				c.Capabilities = slices.DeleteFunc(c.Capabilities, func(s string) bool { return s == "run-declared" })
			}
			tt.p.Action, tt.p.Hostname, tt.p.Name, tt.p.StateDir = "start", "devpool-3", "web", leaseState(t)
			_, err := ExecuteDevServer(context.Background(), c, poolClient(0), "p1", tt.p)
			var pe *platform.PlatformError
			if !errors.As(err, &pe) || !strings.Contains(pe.Suggestion, devsup.DeclarationPath) {
				t.Fatalf("answered %v, want a refusal whose next step is the declaration", err)
			}
			if web := c.Servers["web"]; c.Declaration != previewDeclaration || web.Replaces != nil || web.Restarts != 0 {
				t.Errorf("the refused start changed the copy: %s, %+v", c.Declaration, web)
			}
		})
	}
}

func TestDevServer_LeaseReadsItsPoolsEntries(t *testing.T) {
	t.Parallel()
	// A lease's supervisor runs the entries naming its pool, so a status
	// without a name finds web — never the alias, which no entry names.
	c := devservertest.NewSupervised(`{"version":1,"servers":[` +
		`{"name":"web","port":3000,"command":"pnpm dev","service":"devpool"},` +
		`{"name":"hq","port":8080,"command":"go run .","service":"hqpool"}]}`)

	result, err := ExecuteDevServer(context.Background(), c, poolClient(0), "p1",
		DevServerParams{Action: "status", Hostname: "devpool-3", StateDir: leaseState(t)})
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if result.Name != "web" || !result.Running {
		t.Errorf("result = %+v, want web running (devpool's one entry)", result)
	}
	states := DevServerStates(context.Background(), poolClient(0), "p1", result)
	if len(states) == 0 || states[0].Name != "web" {
		t.Errorf("devServers = %+v, want web first, as devpool's declared entry", states)
	}
}

// TestDevServerStatus_StaleWiring_Named: a status of a lease whose servers run
// with an overlay naming a container no lease of its group holds — one whose
// lease zcp released while this lease could not be reached, or another
// branch's — says wiring: stale, names the variable and the call that sends the
// overlay again, and sends nothing. Wiring naming the group's own leases is
// not stale, nor an overlay no server runs under.
func TestDevServerStatus_StaleWiring_Named(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		env       map[string]string
		stopped   bool
		wantStale bool
	}{
		{name: "a container no lease of the group holds", env: map[string]string{"HQ_HOST": "node-id-9.runtime.hqpool.zerops", "SELF_HOST": "node-id-3.runtime.webpool.zerops"}, wantStale: true},
		{name: "another branch's lease", env: map[string]string{"API_HOST": "node-id-2.runtime.apipool.zerops"}, wantStale: true},
		{name: "the group's own leases", env: wantWebOverlay},
		{name: "no server runs under it", env: map[string]string{"HQ_HOST": "node-id-9.runtime.hqpool.zerops"}, stopped: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := wiredContainer()
			c.Env = tt.env
			if tt.stopped {
				c.Servers["web"].Status, c.Servers["web"].Desired = devsup.StatusStopped, devsup.DesiredStopped
			}

			result, err := ExecuteDevServer(context.Background(), c, overlayClient(), "p1",
				DevServerParams{Action: "status", Hostname: "webpool-3", Name: "web", StateDir: wiringState(t), PoolParts: overlayParts})
			if err != nil {
				t.Fatal(err)
			}
			if got := result.Wiring == LeaseWiringStale; got != tt.wantStale {
				t.Errorf("wiring = %q, want stale=%v (message %q)", result.Wiring, tt.wantStale, result.Message)
			}
			if tt.wantStale {
				for name := range tt.env {
					if tt.env[name] != wantWebOverlay[name] && !strings.Contains(result.Message, name) {
						t.Errorf("message %q does not name %s", result.Message, name)
					}
				}
				if !strings.Contains(result.Message, `zerops_dev_server action=restart hostname="webpool-3" name="web"`) {
					t.Errorf("message %q does not name the call that sends the overlay again", result.Message)
				}
			}
			for _, banned := range []string{"zcp-devsup ctl 'env'", "zcp-devsup ctl 'reload'", "zcp-devsup ctl 'restart'"} {
				if n := sentWith(c, banned); n != 0 {
					t.Errorf("status sent %q: %v", banned, c.Sent())
				}
			}
			if !maps.Equal(c.Env, tt.env) {
				t.Errorf("the overlay = %v after a status, want %v untouched", c.Env, tt.env)
			}
		})
	}
}
