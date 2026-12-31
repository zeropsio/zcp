// Tests for: dev_server.go, dev_server_migrate.go — the zerops_dev_server
// handler on top of a dev service's supervisor: the S7 start-success
// public-access hook (docs/spec-workflows.md §8 O3 PA-1's second hook), the
// move of a dev setup onto the supervisor, and the supervisor as the listener
// fact after a deploy.

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/devservertest"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// TestDevServerStart_Success_EnablesSubdomainOnce pins the S7 dev-server
// start-success hook: a passing health probe on a deferred-start dev-mode
// dynamic runtime (which never auto-enabled at deploy time — no listener
// existed then, per TestEnsurePublicAccess_DeferredStartNoListener_SkipsWithoutStamp
// in deploy_subdomain_test.go) forces listener=true and fires the one-time
// auto-enable. A second start on the same hostname must NOT enable again —
// the first call's stamp blocks it (PA-2).
func TestDevServerStart_Success_EnablesSubdomainOnce(t *testing.T) {
	dir := t.TempDir()
	if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{
		Hostname:         "appdev",
		Mode:             topology.PlanModeDev,
		BootstrapSession: "sess1",
		BootstrappedAt:   "2026-04-22",
	}); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "appdev", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
				Ports: []platform.Port{{Port: 3000, Protocol: "tcp", Scheme: "http"}},
				ServiceStackTypeInfo: platform.ServiceTypeInfo{
					ServiceStackTypeCategoryName: "USER",
					ServiceStackTypeVersionName:  "nodejs@22",
				}},
		}).
		WithService(&platform.ServiceStack{
			ID: "svc-1", Name: "appdev", ProjectID: "proj-1",
			Ports: []platform.Port{{Port: 3000, Protocol: "tcp", Scheme: "http"}},
			ServiceStackTypeInfo: platform.ServiceTypeInfo{
				ServiceStackTypeCategoryName: "USER",
				ServiceStackTypeVersionName:  "nodejs@22",
			},
		}).
		WithProject(&platform.Project{
			ID: "proj-1", Name: "test", Status: "ACTIVE",
			SubdomainHost: "abc1.prg1.zerops.app",
		}).
		WithProcess(&platform.Process{
			ID:     "proc-subdomain-enable-svc-1",
			Status: platform.ProcessStatusFinished,
		})
	c := devservertest.NewSupervised("")

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDevServer(srv, DevServerDeps{Client: mock, HTTPClient: okHTTP, ProjectID: "proj-1", SSH: c, StateDir: dir})

	result := callTool(t, srv, "zerops_dev_server", map[string]any{
		"action": "start", "hostname": "appdev",
		"command": "npm run start:dev", "port": 3000,
	})
	if result.IsError {
		t.Fatalf("unexpected error: %s", getTextContent(t, result))
	}

	var dr struct {
		Running bool `json:"running"`
	}
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &dr); err != nil {
		t.Fatalf("parse result: %v", err)
	}
	if !dr.Running {
		t.Fatalf("expected Running=true for the supervised start")
	}
	if mock.CallCounts["EnableSubdomainAccess"] != 1 {
		t.Errorf("EnableSubdomainAccess calls: want 1 after first successful start, got %d", mock.CallCounts["EnableSubdomainAccess"])
	}

	meta, err := workflow.FindServiceMeta(dir, "appdev")
	if err != nil {
		t.Fatalf("FindServiceMeta: %v", err)
	}
	if got := meta.PublicAccessFor("appdev").SubdomainEnabledByZcpAt; got == "" {
		t.Error("SubdomainEnabledByZcpAt: want non-empty stamp after start-success hook enables")
	}

	// Second start on the same hostname: the stamp from the first call
	// must block a second auto-enable (PA-2).
	srv2 := mcp.NewServer(&mcp.Implementation{Name: "test2", Version: "0.1"}, nil)
	RegisterDevServer(srv2, DevServerDeps{Client: mock, HTTPClient: okHTTP, ProjectID: "proj-1", SSH: c, StateDir: dir})
	result2 := callTool(t, srv2, "zerops_dev_server", map[string]any{
		"action": "start", "hostname": "appdev",
		"command": "npm run start:dev", "port": 3000,
	})
	if result2.IsError {
		t.Fatalf("unexpected error on second start: %s", getTextContent(t, result2))
	}
	if mock.CallCounts["EnableSubdomainAccess"] != 1 {
		t.Errorf("EnableSubdomainAccess calls after second start: want still 1 (PA-2 — stamped, never re-enable), got %d",
			mock.CallCounts["EnableSubdomainAccess"])
	}
}

// TestDevServer_RunningOnlyWhereChecked: a log read checks nothing, so its
// answer says nothing of whether the server runs — `running` is left out,
// never a `false` the Mate would read as "it stopped". An action that does
// check says it.
func TestDevServer_RunningOnlyWhereChecked(t *testing.T) {
	tests := []struct {
		name        string
		action      string
		wantRunning bool
	}{
		{name: "a log read", action: "logs"},
		{name: "a start that came up", action: "start", wantRunning: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			mock := platform.NewMock().
				WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "appdev", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
					Ports: []platform.Port{{Port: 3000, Protocol: "tcp", Scheme: "http"}}}}).
				WithService(&platform.ServiceStack{ID: "svc-1", Name: "appdev", ProjectID: "proj-1"})
			c := devservertest.NewSupervised(`{"version":1,"servers":[{"name":"appdev","port":3000,"command":"npm run start:dev","cwd":"."}]}`)
			c.Logs = map[string][]string{"appdev": {"line 1", "line 2"}}
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterDevServer(srv, DevServerDeps{Client: mock, HTTPClient: okHTTP, ProjectID: "proj-1", SSH: c, StateDir: dir})
			result := callTool(t, srv, "zerops_dev_server", map[string]any{
				"action": tt.action, "hostname": "appdev", "command": "npm run start:dev", "port": 3000,
			})
			if result.IsError {
				t.Fatalf("unexpected error: %s", getTextContent(t, result))
			}
			var answer map[string]any
			if err := json.Unmarshal([]byte(getTextContent(t, result)), &answer); err != nil {
				t.Fatalf("parse result: %v", err)
			}
			running, said := answer["running"]
			if said != tt.wantRunning || (said && running != true) {
				t.Errorf("running = %v (said %v), want said=%v", running, said, tt.wantRunning)
			}
		})
	}
}

// todaysDevSetup is a dev setup from before the supervisor: the dev server
// was started over SSH and run.start kept the container idle.
const todaysDevSetup = `zerops:
  - setup: dev
    build:
      base: bun@1.3
      deployFiles: ./
    run:
      base: bun@1.3
      ports:
        - port: 3000
          httpSupport: true
      start: zsc noop --silent
`

// migrationToolServer registers zerops_dev_server for appdev, a dev service
// whose deploys the platform mock reports with buildStatus.
func migrationToolServer(t *testing.T, c ops.SSHDeployer, buildStatus string) (*mcp.Server, string) {
	t.Helper()
	dir := t.TempDir()
	if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{
		Hostname: "appdev", Mode: topology.PlanModeDev, BootstrapSession: "sess1",
		BootstrappedAt: "2026-10-14", PrimarySetupName: "dev",
	}); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
	mock := platform.NewMock().WithPushes(make(chan struct{})).
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "appdev", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "bun@1.3"}}}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{ID: "av-2", ProjectID: "proj-1", ServiceStackID: "svc-1", Status: platform.ReadVersionStatus(buildStatus), Sequence: 2},
		})
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDevServer(srv, DevServerDeps{
		Client: mock, ProjectID: "proj-1", SSH: c, StateDir: dir,
		AuthInfo: &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"},
	})
	return srv, dir
}

type devServerAnswer struct {
	Running bool   `json:"running"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
	URL     string `json:"url"`

	MigratedToSupervisor *bool    `json:"migratedToSupervisor"`
	Warnings             []string `json:"warnings"`
}

func callDevServer(t *testing.T, srv *mcp.Server, args map[string]any) devServerAnswer {
	t.Helper()
	result := callTool(t, srv, "zerops_dev_server", args)
	text := getTextContent(t, result)
	if result.IsError {
		t.Fatalf("zerops_dev_server %v: %s", args, text)
	}
	var a devServerAnswer
	if err := json.Unmarshal([]byte(text), &a); err != nil {
		t.Fatalf("parse %s: %v", text, err)
	}
	return a
}

// TestDevServer_FirstStartWithoutSupervisor_MigratesIt (orchestrator decision
// 2026-10-14 23:05, replacing TEST-PLAN E1 #13): a dev service without the
// supervisor is moved onto it by its first dev-server start — the dev setup
// gains its run.start, the server is declared, the dev service is redeployed
// once from inside and the server runs under the supervisor; one sentence
// says what changed. Nothing runs on the old SSH path, and the next start
// redeploys nothing.
func TestDevServer_FirstStartWithoutSupervisor_MigratesIt(t *testing.T) {
	t.Parallel()
	c := &devservertest.Container{YAMLFile: "zerops.yml", YAML: todaysDevSetup}
	srv, _ := migrationToolServer(t, c, "ACTIVE")

	a := callDevServer(t, srv, map[string]any{"action": "start", "hostname": "appdev", "command": "bun --watch index.ts", "port": 3000})
	if !a.Running || a.URL != "http://appdev:3000/" {
		t.Fatalf("after the move the server is not up: %+v", a)
	}
	if !strings.HasPrefix(a.Message, `zcp moved appdev onto the dev-server supervisor: setup "dev" in zerops.yml now runs zcp-devsup (run.start)`) ||
		strings.Count(a.Message, "zcp moved") != 1 {
		t.Errorf("message = %q, want one sentence saying what changed, then the start's own answer", a.Message)
	}
	if a.MigratedToSupervisor == nil || !*a.MigratedToSupervisor {
		t.Errorf("a migrating start carries migratedToSupervisor=true as data, got %v", a.MigratedToSupervisor)
	}
	if c.Deploys != 1 {
		t.Errorf("redeploys = %d, want exactly one", c.Deploys)
	}
	if !strings.Contains(c.YAML, "start: zcp-devsup run") || strings.Contains(c.YAML, ops.DevsupAsset) || !strings.Contains(c.YAML, "httpSupport: true") {
		t.Errorf("zerops.yml after the move:\n%s", c.YAML)
	}
	d, err := devsup.ParseDeclaration([]byte(c.Declaration))
	if err != nil || len(d.Servers) != 1 || d.Servers[0].Name != "appdev" || d.Servers[0].Command != "bun --watch index.ts" || d.Servers[0].Port != 3000 {
		t.Errorf("declaration = %s (%v), want appdev's one server", c.Declaration, err)
	}
	if c.Status("appdev") != devsup.StatusRunning {
		t.Errorf("supervisor status = %q, want running", c.Status("appdev"))
	}
	for _, cmd := range c.Sent() {
		// The migration's redeploy is a push, whose upload measurement runs
		// under setsid of its own (docs/spec-workflows.md §8 DM-9).
		if strings.Contains(cmd, "zcli push") {
			continue
		}
		if strings.Contains(cmd, "setsid") || strings.Contains(cmd, "nohup") || strings.Contains(cmd, "pkill") {
			t.Errorf("the old SSH start ran: %q", cmd)
		}
	}

	again := callDevServer(t, srv, map[string]any{"action": "restart", "hostname": "appdev"})
	if !again.Running || strings.Contains(again.Message, "zcp moved") || again.MigratedToSupervisor != nil || c.Deploys != 1 {
		t.Errorf("a later start moved the dev setup again (deploys %d): %+v", c.Deploys, again)
	}
}

// A start on a dev service whose supervisor runs but does not answer in time
// is reported unresponsive and never moves the dev setup: no zerops.yaml
// rewrite, no redeploy while the stalled supervisor lives.
func TestDevServer_AStartOnASupervisorThatDoesNotAnswerIsReportedUnresponsiveAndDoesNotRedeploy(t *testing.T) {
	t.Parallel()
	c := devservertest.NewSupervised(`{"version":1,"servers":[{"name":"appdev","port":3000,"command":"next dev","cwd":"."}]}`)
	c.Unresponsive = true
	yaml := c.YAML
	srv, _ := migrationToolServer(t, c, "ACTIVE")

	a := callDevServer(t, srv, map[string]any{"action": "start", "hostname": "appdev"})
	if a.Reason != "supervisor_unresponsive" || a.Running || a.MigratedToSupervisor != nil {
		t.Errorf("start = %+v, want supervisor_unresponsive with no move", a)
	}
	if c.Deploys != 0 || c.YAML != yaml {
		t.Errorf("a start on a stalled supervisor redeployed %d time(s) or rewrote zerops.yaml:\n%s", c.Deploys, c.YAML)
	}
}

// A dev-server call on a dev container that does not answer over SSH in time
// answers not answering with ssh's own error and what to check, never an
// UNKNOWN error and never a restart.
func TestDevServer_ACallOnAContainerThatDoesNotAnswerSSHAnswersNotAnsweringNeverUnknown(t *testing.T) {
	t.Parallel()
	c := devservertest.NewSupervised(`{"version":1,"servers":[{"name":"appdev","port":3000,"command":"next dev","cwd":"."}]}`)
	c.Silent = true
	srv, _ := migrationToolServer(t, c, "ACTIVE")

	a := callDevServer(t, srv, map[string]any{"action": "status", "hostname": "appdev"})
	if a.Reason != "supervisor_unresponsive" || !strings.Contains(a.Message, "appdev did not answer over SSH") ||
		!strings.Contains(a.Message, "context deadline exceeded") || !strings.Contains(a.Message, "zerops_scale") ||
		strings.Contains(a.Message, "restart") {
		t.Errorf("status = %+v, want supervisor_unresponsive naming the host, ssh's error and zerops_scale, no restart", a)
	}
}

// The move's final start passes the start's memory rule: when the server the
// redeploy brought up has ended, a single-part app on a nearly full 0.5 GiB
// grant has no server running, so its start reaches the supervisor and answers
// how the server ended, never a memory refusal.
func TestDevServer_MigrationsFinalStartWithNoServerRunning_IsNotRefusedOnMemory(t *testing.T) {
	t.Parallel()
	c := &devservertest.Container{YAMLFile: "zerops.yml", YAML: todaysDevSetup,
		MemMaxB: 512 << 20, MemCurrentB: 400 << 20, Crash: map[string]bool{"appdev": true}}
	srv, _ := migrationToolServer(t, c, "ACTIVE")

	result := callTool(t, srv, "zerops_dev_server", map[string]any{"action": "start", "hostname": "appdev", "command": "bun --watch index.ts", "port": 3000})
	if text := getTextContent(t, result); strings.Contains(text, "Not starting") {
		t.Fatalf("the move's final start was refused on memory: %s", text)
	}
	finalStart := slices.ContainsFunc(c.Sent(), func(cmd string) bool { return strings.Contains(cmd, "ctl 'start' 'appdev'") })
	if c.Deploys != 1 || !finalStart {
		t.Errorf("the final start must reach the supervisor after the one redeploy (deploys %d)", c.Deploys)
	}
}

// slowContainer is a dev container whose zcli push and supervisor calls after
// it take a while, as a real container's do.
type slowContainer struct {
	*devservertest.Container
	push, afterPush time.Duration
	mu              sync.Mutex
	pushed          bool
}

func (s *slowContainer) ExecSSH(ctx context.Context, host, cmd string) ([]byte, error) {
	s.mu.Lock()
	switch {
	case strings.Contains(cmd, "zcli push"):
		s.pushed = true
		s.mu.Unlock()
		time.Sleep(s.push)
	case s.pushed && strings.Contains(cmd, "@@zcp-devsup ctl"):
		s.mu.Unlock()
		time.Sleep(s.afterPush)
	default:
		s.mu.Unlock()
	}
	return s.Container.ExecSSH(ctx, host, cmd)
}

func (s *slowContainer) ExecSSHStdin(ctx context.Context, hostname, command string, _ []byte) ([]byte, error) {
	return s.ExecSSH(ctx, hostname, command)
}

// TestDevServer_MigrationSaysEachPhaseAndItsTime: a start that moves the dev
// setup onto the supervisor tells a client that asked for progress when the
// redeploy begins and when the dev server's start under the supervisor
// begins after it, and its answer says where the time went.
func TestDevServer_MigrationSaysEachPhaseAndItsTime(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const push, afterPush = 40 * time.Millisecond, 30 * time.Millisecond
		c := &slowContainer{Container: &devservertest.Container{YAMLFile: "zerops.yml", YAML: todaysDevSetup}, push: push, afterPush: afterPush}
		srv, _ := migrationToolServer(t, c, "ACTIVE")
		st, ct := mcp.NewInMemoryTransports()
		ss, err := srv.Connect(t.Context(), st, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer ss.Close()
		var mu sync.Mutex
		var said []string
		client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0.1"}, &mcp.ClientOptions{
			ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
				mu.Lock()
				defer mu.Unlock()
				said = append(said, req.Params.Message)
			},
		})
		session, err := client.Connect(t.Context(), ct, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		params := &mcp.CallToolParams{Name: "zerops_dev_server", Arguments: map[string]any{"action": "start", "hostname": "appdev", "command": "bun --watch index.ts", "port": 3000}}
		params.SetProgressToken("start-1")
		result, err := session.CallTool(t.Context(), params)
		if err != nil || result.IsError {
			t.Fatalf("zerops_dev_server: %v %+v", err, result)
		}
		var a struct {
			Running        bool `json:"running"`
			MigrationTimes *struct {
				PushMillis      int64 `json:"pushMillis"`
				BuildMillis     int64 `json:"buildMillis"`
				DevServerMillis int64 `json:"devServerMillis"`
			} `json:"migrationTimes"`
		}
		if err := json.Unmarshal([]byte(getTextContent(t, result)), &a); err != nil {
			t.Fatal(err)
		}
		if !a.Running || a.MigrationTimes == nil {
			t.Fatalf("answer = %s, want it running with the move's times", getTextContent(t, result))
		}
		if a.MigrationTimes.PushMillis < push.Milliseconds() || a.MigrationTimes.DevServerMillis < afterPush.Milliseconds() || a.MigrationTimes.BuildMillis < 0 {
			t.Errorf("times = %+v, want the push ≥ %s and the dev server's start ≥ %s", *a.MigrationTimes, push, afterPush)
		}
		mu.Lock()
		defer mu.Unlock()
		redeploy := slices.IndexFunc(said, func(m string) bool { return m == "moving appdev onto the dev-server supervisor: redeploying it once" })
		start := slices.IndexFunc(said, func(m string) bool {
			return strings.HasPrefix(m, "appdev redeployed in ") && strings.HasSuffix(m, "; starting its dev server under the supervisor")
		})
		if redeploy < 0 || start <= redeploy {
			t.Errorf("progress said %q, want the redeploy and then the dev server's start", said)
		}
	})
}

// variantBDevMeta is webdev's pair recorded as variant B (docs/spec-mate.md
// §2.8a.4a): its repository on the code volume vol at /var/www/ws, which the
// further dev service apidev (setup dev-api) mounts too.
func variantBDevMeta() *workflow.ServiceMeta {
	return &workflow.ServiceMeta{
		Hostname: "webdev", Stages: []topology.StageRef{{Hostname: "webstage", SetupName: "web"}}, Mode: topology.PlanModeStandard,
		BootstrapSession: "sess1", BootstrappedAt: "2026-10-15", PrimarySetupName: "dev",
		CodeVolume: &topology.CodeVolume{Hostname: "vol", MountPath: "/var/www/ws",
			DevServices: []topology.DevServiceRef{{Hostname: "apidev", SetupName: "dev-api"}}},
	}
}

// variantBDevSetup is apidev's dev setup before the supervisor.
const variantBDevSetup = `zerops:
  - setup: dev-api
    build:
      base: go@1
      deployFiles: [.]
    run:
      base: go@1
      volume:
        hostname: vol
        mountPath: /var/www/ws
      ports:
        - port: 8080
          httpSupport: true
      start: zsc noop --silent
`

// TestDevServer_FirstStartOnAVariantBDevService_RunsTheSupervisorOnTheCodeVolume
// (docs/spec-mate.md §2.8a.2): moving a variant-B dev service onto the
// supervisor edits the dev setup where its repository lives, on the code
// volume, makes run.start `zcp-devsup run --root <mountPath>` so the
// supervisor reads the shared declaration, and redeploys from there; what that
// would lose is read from the volume's repository.
// witness: internal/tools/dev_server_migrate.go | ops.RedeployLoses(ctx, d.SSH, host, root) → ops.RedeployLoses(ctx, d.SSH, host, "")
func TestDevServer_FirstStartOnAVariantBDevService_RunsTheSupervisorOnTheCodeVolume(t *testing.T) {
	t.Parallel()
	c := &devservertest.Container{YAMLFile: "zerops.yml", YAML: variantBDevSetup}
	dir := t.TempDir()
	if err := workflow.WriteServiceMeta(dir, variantBDevMeta()); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-api", Name: "apidev", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
				ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "go@1"}},
			{ID: "svc-vol", Name: "vol", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
				ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "local-storage:single@1", ServiceStackTypeCategoryName: "STANDARD"}},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{{ID: "av-2", ProjectID: "proj-1", ServiceStackID: "svc-api", Status: platform.AppVersionStatusActive.Status(), Sequence: 2}})
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDevServer(srv, DevServerDeps{
		Client: mock, ProjectID: "proj-1", SSH: c, StateDir: dir,
		AuthInfo: &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"},
	})

	a := callDevServer(t, srv, map[string]any{"action": "start", "hostname": "apidev", "command": "go run ./apps/api", "port": 8080})
	if a.Reason == reasonMigrationDeployFailed || c.Deploys != 1 {
		t.Errorf("the redeploy did not run once (%d): %+v", c.Deploys, a)
	}
	if !strings.HasPrefix(a.Message, `zcp moved apidev onto the dev-server supervisor: setup "dev-api"`) {
		t.Errorf("message = %q", a.Message)
	}
	if !strings.Contains(c.YAML, "start: zcp-devsup run --root /var/www/ws\n") || strings.Contains(c.YAML, ops.DevsupAsset) {
		t.Errorf("zerops.yml after the move:\n%s", c.YAML)
	}
	var read, wrote, pushed, guarded bool
	for _, cmd := range c.Sent() {
		read = read || (strings.Contains(cmd, "@@zcp-file") && strings.Contains(cmd, "'/var/www/ws'/\"$f\""))
		wrote = wrote || strings.Contains(cmd, "'/var/www/ws/zerops.yml.zcp-tmp'")
		guarded = guarded || (strings.Contains(cmd, "@@ listed") && strings.Contains(cmd, "'/var/www/ws' worktree list"))
		pushed = pushed || (strings.Contains(cmd, "zcli push") && strings.HasPrefix(cmd, "cd '/var/www/ws' &&"))
	}
	if !read || !wrote || !pushed || !guarded {
		t.Errorf("the dev setup is read %v, written %v, redeployed %v and what that would lose read %v on the code volume, want all four:\n%s", read, wrote, pushed, guarded, strings.Join(c.Sent(), "\n"))
	}
}

// TestDevServer_VariantBDevService_WarnsThatPoolMigrateMovesItsPair
// (docs/spec-mate.md §2.8a.4a): a variant-B dev service's dev servers keep
// running from the code volume, and the answer says that zcp sets up no
// shared code volume any more and names the pool migration that moves the
// pair onto one dev pool per part.
func TestDevServer_VariantBDevService_WarnsThatPoolMigrateMovesItsPair(t *testing.T) {
	t.Parallel()
	c := &devservertest.Container{YAMLFile: "zerops.yml", YAML: variantBDevSetup}
	dir := t.TempDir()
	if err := workflow.WriteServiceMeta(dir, variantBDevMeta()); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-api", Name: "apidev", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
				ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "go@1"}},
			{ID: "svc-vol", Name: "vol", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
				ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "local-storage:single@1", ServiceStackTypeCategoryName: "STANDARD"}},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{{ID: "av-2", ProjectID: "proj-1", ServiceStackID: "svc-api", Status: platform.AppVersionStatusActive.Status(), Sequence: 2}})
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDevServer(srv, DevServerDeps{
		Client: mock, ProjectID: "proj-1", SSH: c, StateDir: dir,
		AuthInfo: &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"},
	})

	a := callDevServer(t, srv, map[string]any{"action": "start", "hostname": "apidev", "command": "go run ./apps/api", "port": 8080})
	if !steersToPoolMigrate(a.Warnings) {
		t.Errorf("warnings = %q, want the pool-migrate steer", a.Warnings)
	}
}

// TestDevServer_DeclarationOfAVariantBDevService_LivesOnTheCodeVolume
// (docs/spec-mate.md §2.8a.1): the file the supervisor reads is the volume's
// .zcp/dev-servers.json, so the declaration zcp writes for a variant-B dev
// service goes there, never to /var/www/.zcp.
func TestDevServer_DeclarationOfAVariantBDevService_LivesOnTheCodeVolume(t *testing.T) {
	t.Parallel()
	c := &devservertest.Container{YAMLFile: "zerops.yml", YAML: variantBDevSetup}
	dir := t.TempDir()
	if err := workflow.WriteServiceMeta(dir, variantBDevMeta()); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-api", Name: "apidev", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
				ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "go@1"}},
			{ID: "svc-vol", Name: "vol", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
				ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "local-storage:single@1", ServiceStackTypeCategoryName: "STANDARD"}},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{{ID: "av-2", ProjectID: "proj-1", ServiceStackID: "svc-api", Status: platform.AppVersionStatusActive.Status(), Sequence: 2}})
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDevServer(srv, DevServerDeps{
		Client: mock, ProjectID: "proj-1", SSH: c, StateDir: dir,
		AuthInfo: &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"},
	})

	callDevServer(t, srv, map[string]any{"action": "start", "hostname": "apidev", "command": "go run ./apps/api", "port": 8080, "workDir": "/var/www/ws/apps/api"})

	var onVolume, onVarWww bool
	for _, cmd := range c.Sent() {
		onVolume = onVolume || strings.Contains(cmd, "'/var/www/ws/.zcp/dev-servers.json.tmp'")
		onVarWww = onVarWww || strings.Contains(cmd, "'/var/www/.zcp")
	}
	if !onVolume || onVarWww {
		t.Errorf("declaration written on the volume %v, on /var/www/.zcp %v:\n%s", onVolume, onVarWww, strings.Join(c.Sent(), "\n"))
	}
}

// TestDevServer_MigrationRedeployFails: when the redeploy that brings up the
// supervisor fails, the answer says so with what is written and how to finish.
func TestDevServer_MigrationRedeployFails(t *testing.T) {
	t.Parallel()
	c := &devservertest.Container{YAMLFile: "zerops.yaml", YAML: todaysDevSetup}
	srv, _ := migrationToolServer(t, c, platform.BuildStatusBuildFailed.String())

	a := callDevServer(t, srv, map[string]any{"action": "start", "hostname": "appdev", "command": "bun index.ts", "port": 3000})
	if a.Running || a.Reason != reasonMigrationDeployFailed {
		t.Fatalf("answer = %+v, want %s", a, reasonMigrationDeployFailed)
	}
	if !strings.Contains(a.Message, "Once appdev is deployed, the supervisor starts the server.") || !strings.Contains(c.YAML, "start: zcp-devsup run") {
		t.Errorf("message = %q, want the written files and the way to finish", a.Message)
	}
}

// TestDevServer_DSMoveWaits_WhatOnlyTheContainerHoldsKeepsIt: the answer names
// each file, the folder that outlives the redeploy and the way back, and
// nothing changed.
// witness: internal/tools/dev_server_migrate.go | if len(lost) > 0 { → if false {
func TestDevServer_DSMoveWaits_WhatOnlyTheContainerHoldsKeepsIt(t *testing.T) {
	t.Parallel()
	start := map[string]any{"action": "start", "hostname": "appdev", "command": "bun --watch index.ts", "port": 3000}
	c := &devservertest.Container{YAMLFile: "zerops.yml", YAML: todaysDevSetup, OnlyHere: []string{"?? /var/www/.crew/ada/draft.md", "@@ tree ", "!! uploads/", "!! dev.db"}}
	srv, _ := migrationToolServer(t, c, "ACTIVE")

	a := callDevServer(t, srv, start)
	if a.Running || a.Reason != reasonMoveWaits {
		t.Fatalf("answer = %+v, want %s", a, reasonMoveWaits)
	}
	for _, want := range []string{"holds: .crew/ada/draft.md, uploads/, dev.db. ", topology.KeepOutCommand("appdev"), "if /var/www/kept-files/appdev already stands, rename it first", "cp -a --backup=numbered /var/www/kept-files/appdev/. /var/www/appdev/"} {
		if !strings.Contains(a.Message, want) {
			t.Errorf("message = %q, want %q", a.Message, want)
		}
	}
	if c.Deploys != 0 || c.YAML != todaysDevSetup || c.Declaration != "" {
		t.Errorf("something changed: deploys %d, declaration %q, zerops.yml:\n%s", c.Deploys, c.Declaration, c.YAML)
	}

	c.OnlyHere = nil
	if a := callDevServer(t, srv, start); !a.Running || c.Deploys != 1 {
		t.Errorf("with nothing left to lose the move did not run (deploys %d): %+v", c.Deploys, a)
	}
}

// TestDevServer_MigrationNeedsADevSetup: a zerops.yaml whose dev setup zcp
// cannot tell is left as it is and nothing is redeployed.
func TestDevServer_MigrationNeedsADevSetup(t *testing.T) {
	t.Parallel()
	yml := "zerops:\n  - setup: web\n  - setup: api\n"
	c := &devservertest.Container{YAMLFile: "zerops.yaml", YAML: yml}
	srv, dir := migrationToolServer(t, c, "ACTIVE")
	if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{Hostname: "appdev", Mode: topology.PlanModeDev, BootstrapSession: "s", BootstrappedAt: "2026-10-14"}); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
	result := callTool(t, srv, "zerops_dev_server", map[string]any{"action": "start", "hostname": "appdev", "command": "bun index.ts", "port": 3000})
	if !result.IsError || !strings.Contains(getTextContent(t, result), "cannot tell the dev setup") {
		t.Fatalf("answer = %s, want the dev setup named", getTextContent(t, result))
	}
	if c.YAML != yml || c.Deploys != 0 {
		t.Errorf("zerops.yaml changed or a redeploy ran (%d)", c.Deploys)
	}
}

// TestDeployListener_SupervisorReportsListener (TEST-PLAN E1 #12): a
// preview's subdomain is enabled after its first deploy when the supervisor
// reports a listener — a declared server with a port that runs — and only
// then; a dev setup without the supervisor keeps the runtime's static class.
func TestDeployListener_SupervisorReportsListener(t *testing.T) {
	t.Parallel()
	web := `{"version":1,"servers":[{"name":"app","port":3000,"command":"bun index.ts","cwd":"."}]}`
	tests := []struct {
		name       string
		container  func() *devservertest.Container
		wantEnable int
	}{
		{name: "a declared server runs on its port", container: func() *devservertest.Container { return devservertest.NewSupervised(web) }, wantEnable: 1},
		{name: "the declared server crashed", container: func() *devservertest.Container {
			c := devservertest.NewSupervised("")
			c.Declaration, c.Crash = web, map[string]bool{"app": true}
			c.Redeploy()
			return c
		}},
		{name: "only a worker without a port", container: func() *devservertest.Container {
			return devservertest.NewSupervised(`{"version":1,"servers":[{"name":"worker","command":"bun worker.ts","cwd":"."}]}`)
		}},
		{name: "no supervisor", container: func() *devservertest.Container { return &devservertest.Container{} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeMeta(t, dir, topology.PlanModeDev)
			mock := autoEnableTestMockWithType(t, false, "nodejs@22")
			result := &ops.DeployResult{TargetService: "app", TargetServiceID: "svc-1"}
			c := tt.container()
			ensurePublicAccess(context.Background(), mock, okHTTP, "proj-1", dir, "app", result, deployListener(context.Background(), c, dir, "app", result)...)
			if got := mock.CallCounts["EnableSubdomainAccess"]; got != tt.wantEnable {
				t.Errorf("EnableSubdomainAccess calls = %d, want %d", got, tt.wantEnable)
			}
			for _, cmd := range c.Sent() {
				if strings.Contains(cmd, "zsc noop") {
					t.Errorf("listener read from zsc noop: %q", cmd)
				}
			}
		})
	}
}

// recordingUnits records the unit prefixes removed.
type recordingUnits struct {
	removed []string
	err     error
}

func (u *recordingUnits) RemoveUnits(_ context.Context, prefix string) error {
	u.removed = append(u.removed, prefix)
	return u.err
}

// TestRetireDevServerKeeper (TEST-PLAN E1 #14, orchestrator decision B): an
// upgraded zcp removes the deleted keeper's devservers- units and nothing else.
func TestRetireDevServerKeeper(t *testing.T) {
	t.Parallel()
	units := &recordingUnits{}
	if err := RetireDevServerKeeper(context.Background(), units); err != nil {
		t.Fatalf("RetireDevServerKeeper: %v", err)
	}
	if !slices.Equal(units.removed, []string{"devservers-"}) {
		t.Errorf("units removed = %q, want the keeper's devservers- units", units.removed)
	}
	// A second run finds nothing left and is no error.
	if err := RetireDevServerKeeper(context.Background(), units); err != nil {
		t.Errorf("second run: %v", err)
	}
	units.err = errors.New("systemctl: boom")
	if err := RetireDevServerKeeper(context.Background(), units); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("a unit removal failure is not reported: %v", err)
	}
}

// TestDevServer_DSTEnvelope_ResultCarriesThePartsEnvelope (TEST-PLAN E1 #16): a status
// answers with the envelope and the dev service's devServers[].
//
// witness: internal/tools/dev_server.go | resp.Envelope = &withServers → _ = withServers
func TestDevServer_DSTEnvelope_ResultCarriesThePartsEnvelope(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "appdev", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
		ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "bun@1.3"}}})
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDevServer(srv, DevServerDeps{Client: mock, ProjectID: "proj-1", StateDir: t.TempDir(),
		SSH: devservertest.NewSupervised(`{"version":1,"servers":[{"name":"appdev","port":3000,"command":"bun index.ts","cwd":"."}]}`)})
	text := getTextContent(t, callTool(t, srv, "zerops_dev_server", map[string]any{"action": "status", "hostname": "appdev"}))
	if !strings.Contains(text, `"envelope"`) || !strings.Contains(text, `"devServers"`) {
		t.Errorf("the result carries no envelope with devServers:\n%s", text)
	}
}

// TestDeploy_NewVariantBDevSetup_RunsTheSupervisorOnTheCodeVolume
// (docs/spec-mate.md §2.8a.2): the first deploy of a variant-B dev service
// runs from the code volume, so the dev setup
// there gets the supervisor, and its run.start is `zcp-devsup run --root <mountPath>`.
func TestDeploy_NewVariantBDevSetup_RunsTheSupervisorOnTheCodeVolume(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := workflow.WriteServiceMeta(dir, variantBDevMeta()); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-api", Name: "apidev", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
				ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "go@1"}},
			{ID: "svc-vol", Name: "vol", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
				ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "local-storage:single@1", ServiceStackTypeCategoryName: "STANDARD"}},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{{ID: "av-1", ProjectID: "proj-1", ServiceStackID: "svc-api", Status: platform.AppVersionStatusActive.Status(), Sequence: 1}})
	c := &devservertest.Container{YAMLFile: "zerops.yml", YAML: variantBDevSetup}
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", c, &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"},
		nil, runtime.Info{}, dir, testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{"targetService": "apidev", "setup": "dev-api"})
	if result.IsError {
		t.Fatalf("zerops_deploy: %s", getTextContent(t, result))
	}
	if !strings.Contains(c.YAML, "start: zcp-devsup run --root /var/www/ws\n") || strings.Contains(c.YAML, ops.DevsupAsset) {
		t.Errorf("zerops.yml after the first deploy:\n%s", c.YAML)
	}
	var read, wrote bool
	for _, cmd := range c.Sent() {
		read = read || (strings.Contains(cmd, "@@zcp-file") && strings.Contains(cmd, "'/var/www/ws'/\"$f\""))
		wrote = wrote || strings.Contains(cmd, "'/var/www/ws/zerops.yml.zcp-tmp'")
	}
	if !read || !wrote {
		t.Errorf("the dev setup is read %v and written %v on the code volume, want both:\n%s", read, wrote, strings.Join(c.Sent(), "\n"))
	}
}

// TestDeploy_DSHostDeploy_ANewDevSetupRunsUnderTheSupervisor (docs/spec-mate.md §2.8a.2,
// orchestrator decision for mono-z-devtool-2): the first deploy of a dev
// service makes `zcp-devsup run` its dev setup's run.start, so its first
// dev-server start redeploys nothing. Only a ZCP_DEVSUP_URL adds a line that
// downloads that build. A stage or an already deployed dev service keeps its
// dev setup, and the first start migrates it.
// witness: internal/tools/dev_server_migrate.go | if svc.HasDeployedCode() { → if !svc.HasDeployedCode() {
func TestDeploy_DSHostDeploy_ANewDevSetupRunsUnderTheSupervisor(t *testing.T) {
	t.Parallel()
	const override = "https://storage.example.com/devsup/zcp-devsup-linux-amd64"
	tests := []struct {
		name       string
		override   string
		deployed   bool
		target     string
		supervised bool
	}{
		{name: "the zcp-devsup Zerops provides", target: "appdev", supervised: true},
		{name: "ZCP_DEVSUP_URL names a build", override: override, target: "appdev", supervised: true},
		{name: "the dev service was deployed before", deployed: true, target: "appdev"},
		{name: "the stage of the pair", target: "appstage"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			meta := &workflow.ServiceMeta{
				Hostname: "appdev", Stages: []topology.StageRef{{Hostname: "appstage", SetupName: "prod"}}, Mode: topology.PlanModeStandard,
				BootstrapSession: "sess1", BootstrappedAt: "2026-10-14", PrimarySetupName: "dev",
			}
			var version *platform.ActiveAppVersionDigest
			if tt.deployed {
				meta.FirstDeployedAt = "2026-10-14T20:00:00Z"
				version = &platform.ActiveAppVersionDigest{ID: "previous", Source: "CLI", Built: true}
			}
			if err := workflow.WriteServiceMeta(dir, meta); err != nil {
				t.Fatalf("WriteServiceMeta: %v", err)
			}
			mock := platform.NewMock().
				WithServices([]platform.ServiceStack{
					{ID: "svc-1", Name: "appdev", ProjectID: "proj-1", ActiveAppVersion: version, Status: platform.ReadServiceStatus("ACTIVE"),
						ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "bun@1.3"}},
					{ID: "svc-2", Name: "appstage", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
						ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "bun@1.3"}},
				}).
				WithAppVersionEvents([]platform.AppVersionEvent{
					{ID: "av-1", ProjectID: "proj-1", ServiceStackID: "svc-1", Status: platform.AppVersionStatusActive.Status(), Sequence: 1},
					{ID: "av-2", ProjectID: "proj-1", ServiceStackID: "svc-2", Status: platform.AppVersionStatusActive.Status(), Sequence: 1},
				})
			c := &devservertest.Container{YAMLFile: "zerops.yml", YAML: todaysDevSetup}
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterDeploySSH(srv, mock, okHTTP, "proj-1", c, &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"},
				nil, runtime.Info{}, dir, testDeployEngine(t), nil, DevsupSource{Override: tt.override})

			result := callTool(t, srv, "zerops_deploy", map[string]any{"targetService": tt.target, "setup": "dev"})
			text := getTextContent(t, result)
			if result.IsError {
				t.Fatalf("zerops_deploy: %s", text)
			}
			if c.Deploys != 1 {
				t.Errorf("deploys = %d, want 1", c.Deploys)
			}
			if !tt.supervised {
				if c.YAML != todaysDevSetup {
					t.Errorf("the dev setup changed:\n%s", c.YAML)
				}
				return
			}
			if !strings.Contains(c.YAML, "start: zcp-devsup run") || strings.Contains(c.YAML, ops.DevsupAsset) != (tt.override != "") || !strings.Contains(c.YAML, tt.override) || !strings.Contains(c.YAML, "httpSupport: true") {
				t.Errorf("zerops.yml after the first deploy:\n%s", c.YAML)
			}
			if !strings.Contains(text, `setup \"dev\" in zerops.yml now runs zcp-devsup (run.start)`) {
				t.Errorf("the deploy does not say what changed: %s", text)
			}
			RegisterDevServer(srv, DevServerDeps{Client: mock, ProjectID: "proj-1", SSH: c, StateDir: dir,
				AuthInfo: &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}})
			a := callDevServer(t, srv, map[string]any{"action": "start", "hostname": "appdev", "command": "bun --watch index.ts", "port": 3000})
			if !a.Running || c.Deploys != 1 || strings.Contains(a.Message, "zcp moved") {
				t.Errorf("first start after the first deploy: %+v, deploys = %d; want it running with no redeploy", a, c.Deploys)
			}
		})
	}
}

// pushFails is a dev container whose zcli push fails before the build starts.
type pushFails struct{ *devservertest.Container }

func (c pushFails) ExecSSH(ctx context.Context, hostname, command string) ([]byte, error) {
	if strings.Contains(command, "zcli push") {
		return nil, &platform.SSHExecError{Hostname: hostname, Output: "connection reset", Err: errors.New("exit status 255")}
	}
	return c.Container.ExecSSH(ctx, hostname, command)
}

func (c pushFails) ExecSSHStdin(ctx context.Context, hostname, command string, _ []byte) ([]byte, error) {
	return c.ExecSSH(ctx, hostname, command)
}

// zcp takes the download line out before the deploy runs, so a deploy that
// then fails still says zcp changed the file: the agent never meets an
// unexplained zerops.yaml diff.
// witness: internal/tools/deploy_batch.go | .told(nil)) → .failedSentence[:0])
// witness: internal/tools/dev_server_migrate.go | if svc.HasDeployedCode() { → if false {
func TestDeploy_DSDownloadTold_AFailedDeployStillSaysTheDevSetupChanged(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"zerops_deploy", "zerops_deploy_batch"} {
		t.Run(tool, func(t *testing.T) {
			t.Parallel()
			aFailedPushSaysTheDevSetupChanged(t, tool)
		})
	}
}

func aFailedPushSaysTheDevSetupChanged(t *testing.T, tool string) {
	t.Helper()
	const older = "https://github.com/zeropsio/zcp/releases/download/v9.200.0/zcp-devsup-linux-amd64"
	dir := t.TempDir()
	if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{
		Hostname: "appdev", Mode: topology.PlanModeDev, BootstrapSession: "sess1",
		BootstrappedAt: "2026-10-14", PrimarySetupName: "dev", FirstDeployedAt: "2026-10-14T20:00:00Z",
	}); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "appdev", ProjectID: "proj-1", ActiveAppVersion: &platform.ActiveAppVersionDigest{ID: "previous", Source: "CLI", Built: true}, Status: platform.ReadServiceStatus("ACTIVE"),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "bun@1.3"}}}).
		WithAppVersionEvents([]platform.AppVersionEvent{{ID: "av-1", ProjectID: "proj-1", ServiceStackID: "svc-1", Status: platform.AppVersionStatusActive.Status(), Sequence: 1}})
	pinnedSetup, _, _, err := ops.AdoptSupervisorYAML([]byte(todaysDevSetup), "dev", "appdev", older, "")
	if err != nil {
		t.Fatalf("AdoptSupervisorYAML: %v", err)
	}
	// The supervisor on appdev lists no declaration format zcp writes, the
	// one reason zcp takes the line out.
	c := &devservertest.Container{YAMLFile: "zerops.yml", YAML: string(pinnedSetup), Installed: true, Running: true, SupervisorVersion: "v9.200.0"}
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	account := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}
	target := map[string]any{"targetService": "appdev", "setup": "dev"}
	if tool == "zerops_deploy" {
		RegisterDeploySSH(srv, mock, okHTTP, "proj-1", pushFails{c}, account, nil, runtime.Info{}, dir, testDeployEngine(t), nil, DevsupSource{})
	} else {
		RegisterDeployBatch(srv, mock, okHTTP, "proj-1", pushFails{c}, account, nil, runtime.Info{}, dir, testDeployEngine(t), nil, DevsupSource{})
		target = map[string]any{"targets": []map[string]any{target}}
	}

	text := getTextContent(t, callTool(t, srv, tool, target))
	if !strings.Contains(text, "connection reset") {
		t.Fatalf("%s with a failing push = %s, want its error", tool, text)
	}
	if c.YAML == string(pinnedSetup) {
		t.Fatalf("zcp did not edit zerops.yml before the deploy: %s", c.YAML)
	}
	if !strings.Contains(text, `zcp removed the zcp-devsup download line (v9.200.0) from setup \"dev\" of zerops.yml`) {
		t.Errorf("the failed deploy does not say zcp changed zerops.yml: %s", text)
	}
}

// A build that fails after the download line went changed no container: the
// deploy says the next successful one runs Zerops' zcp-devsup, never this one.
// witness: internal/tools/dev_server_migrate.go | this deploy failed, so %s %s only after its next successful deploy → after this deploy %s %s
func TestDeploy_DSDownloadBuild_AFailedBuildSaysTheNextSuccessfulDeployRunsZeropsOwn(t *testing.T) {
	t.Parallel()
	const older = "https://github.com/zeropsio/zcp/releases/download/v9.200.0/zcp-devsup-linux-amd64"
	dir := t.TempDir()
	if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{
		Hostname: "appdev", Mode: topology.PlanModeDev, BootstrapSession: "sess1",
		BootstrappedAt: "2026-10-14", PrimarySetupName: "dev", FirstDeployedAt: "2026-10-14T20:00:00Z",
	}); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "appdev", ProjectID: "proj-1", ActiveAppVersion: &platform.ActiveAppVersionDigest{ID: "previous", Source: "CLI", Built: true}, Status: platform.ReadServiceStatus("ACTIVE"),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "bun@1.3"}}}).
		WithAppVersionEvents([]platform.AppVersionEvent{{ID: "av-2", ProjectID: "proj-1", ServiceStackID: "svc-1", Status: platform.BuildStatusBuildFailed.Status(), Sequence: 2}})
	pinnedSetup, _, _, err := ops.AdoptSupervisorYAML([]byte(todaysDevSetup), "dev", "appdev", older, "")
	if err != nil {
		t.Fatalf("AdoptSupervisorYAML: %v", err)
	}
	c := &devservertest.Container{YAMLFile: "zerops.yml", YAML: string(pinnedSetup), Installed: true, Running: true, SupervisorVersion: "v9.200.0",
		Git: &devservertest.Repo{Branch: "feat-x"}}
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", c, &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"},
		nil, runtime.Info{}, dir, testDeployEngine(t), nil, DevsupSource{})

	text := getTextContent(t, callTool(t, srv, "zerops_deploy", map[string]any{"targetService": "appdev", "setup": "dev"}))
	var parsed ops.DeployResult
	if err := json.Unmarshal([]byte(text), &parsed); err != nil {
		t.Fatalf("parse %s: %v", text, err)
	}
	if !parsed.End.Failed() || parsed.End.Phase() != platform.VersionPhaseBuild {
		t.Fatalf("end = %s, want a failed build: %s", parsed.End.Line(), text)
	}
	if want := `Before this deploy zcp removed the zcp-devsup download line (v9.200.0) from setup "dev" of zerops.yml, because the supervisor on appdev (zcp-devsup v9.200.0) cannot run declaration format 1, the one zcp writes; this deploy failed, so appdev runs the zcp-devsup Zerops provides only after its next successful deploy. zcp committed zerops.yml on branch feat-x as a commit of its own`; !strings.HasPrefix(parsed.Message, want) {
		t.Errorf("message = %q, want it to start %q", parsed.Message, want)
	}
}

// witness: internal/tools/dev_server_migrate.go | if svc.HasDeployedCode() { → if meta.IsDeployed() {
func TestDevelop_DSAdopted_TheDevVersionDecidesScopeAndSetup(t *testing.T) {
	t.Parallel()
	placeholder := &platform.ActiveAppVersionDigest{ID: "import", Source: platform.AppVersionSourceNone}
	built := &platform.ActiveAppVersionDigest{ID: "build", Source: "CLI", Built: true}
	for _, tc := range []struct {
		name, stamp               string
		version                   *platform.ActiveAppVersionDigest
		unread, leaveStage, first bool
	}{
		{name: "only Stage built", stamp: "2026-10-14", version: placeholder, leaveStage: true, first: true},
		{name: "dev built before adoption", version: built},
		{name: "direct read failed", stamp: "2026-10-14", unread: true, leaveStage: true},
		{name: "dev missing", stamp: "2026-10-14", leaveStage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			meta := &workflow.ServiceMeta{
				Hostname: "appdev", Mode: topology.ModeStandard, Stages: []topology.StageRef{{Hostname: "appstage"}},
				BootstrappedAt: "2026-10-14", FirstDeployedAt: tc.stamp, PrimarySetupName: "dev",
			}
			if err := workflow.WriteServiceMeta(dir, meta); err != nil {
				t.Fatal(err)
			}
			services := []platform.ServiceStack{{Name: "appstage", ActiveAppVersion: built}}
			if tc.version != nil {
				services = append(services, platform.ServiceStack{
					Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE"), ActiveAppVersion: tc.version,
					ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "bun@1.3"},
				})
			}
			client := platform.NewMock().WithServices(services)
			if tc.unread {
				client.WithError("ListServicesDirect", errors.New("unavailable"))
			}
			stages := mateStandUpStages(t.Context(), client, "proj", workflow.ManagedRuntimeIndex([]*workflow.ServiceMeta{meta}), []string{"appdev"})
			if (len(stages) == 1 && stages[0] == "appstage") != tc.leaveStage {
				t.Errorf("stages left out = %v, want Stage left out = %t", stages, tc.leaveStage)
			}
			const edit = "# local change\n"
			yaml := edit + todaysDevSetup
			c := &devservertest.Container{YAMLFile: "zerops.yml", YAML: yaml, Git: &devservertest.Repo{Branch: "work", Uncommitted: []string{"zerops.yml"}}}
			if _, err := superviseDevSetup(t.Context(), nil, client, "proj", c, dir, DevsupSource{}, "", "appdev", "dev", ""); err != nil {
				t.Fatal(err)
			}
			if tc.first {
				if !strings.Contains(c.YAML, "start: zcp-devsup run") {
					t.Error("empty dev kept its old start command")
				}
			} else if c.YAML != yaml {
				t.Error("rewrote the dev setup without evidence of an empty dev")
			}
			if !strings.Contains(c.YAML, edit) || len(c.Git.Commits) != 0 {
				t.Error("lost or committed a local edit")
			}
		})
	}
}
