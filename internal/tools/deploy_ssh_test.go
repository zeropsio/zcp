// Tests for: tools/deploy_ssh.go — zerops_deploy SSH mode MCP tool handler.
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

type stubSSH struct {
	output []byte
	err    error
}

// ExecSSH is command-blind EXCEPT for one pattern: item 4's HeadStatus
// round trip (docs/spec-workflows.md §4.9), which this generic stub
// answers as "no git repo" — the realistic default for a stub that
// doesn't simulate any actual repo state. Tests that DO want to exercise
// a working-tree deploy's HEAD recording use the command-aware stubSSHSHA
// instead (deploy_ssh_sha_test.go).
func (s *stubSSH) ExecSSH(_ context.Context, _ string, command string) ([]byte, error) {
	if strings.Contains(command, "rev-parse --verify HEAD") && strings.Contains(command, "git status --porcelain") {
		return nil, errStubSSHNoRepo
	}
	return s.output, s.err
}

func (s *stubSSH) ExecSSHStdin(ctx context.Context, hostname, command string, _ []byte) ([]byte, error) {
	return s.ExecSSH(ctx, hostname, command)
}

// errStubSSHNoRepo simulates HeadStatus's `git rev-parse --verify HEAD`
// failing on a source with no git repo — stubSSH's default assumption.
var errStubSSHNoRepo = &stubSSHNoRepoError{}

type stubSSHNoRepoError struct{}

func (*stubSSHNoRepoError) Error() string { return "fatal: not a git repository" }
func (s *stubSSH) ExecSSHBackground(_ context.Context, _, _ string, _ time.Duration) ([]byte, error) {
	return s.output, s.err
}

func TestDeployTool_SSHMode(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "builder"},
			{ID: "svc-2", Name: "app"},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{
				ID:             "av-1",
				ProjectID:      "proj-1",
				ServiceStackID: "svc-2",
				Status:         statusActive,
				Sequence:       1,
			},
		})
	ssh := &stubSSH{output: []byte("ok")}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, "", testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"sourceService": "builder",
		"targetService": "app",
	})

	if result.IsError {
		t.Errorf("unexpected IsError: %s", getTextContent(t, result))
	}

	var parsed ops.DeployResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &parsed); err != nil {
		t.Fatalf("failed to parse result: %v", err)
	}
	if parsed.Mode != "ssh" {
		t.Errorf("mode = %s, want ssh", parsed.Mode)
	}
	if parsed.Status != statusDeployed {
		t.Errorf("status = %s, want DEPLOYED", parsed.Status)
	}
	if parsed.BuildStatus != statusActive {
		t.Errorf("buildStatus = %s, want ACTIVE", parsed.BuildStatus)
	}
	if parsed.MonitorHint != "" {
		t.Errorf("monitorHint should be empty after successful deploy, got %q", parsed.MonitorHint)
	}
	if !parsed.SSHReady {
		t.Error("expected SSHReady=true after successful deploy with SSH deployer")
	}

	// F10 fix (round-3 audit): SSH deploy response MUST carry the
	// workSessionState lifecycle signal — pre-fix only local/batch/
	// git-push/verify/record-deploy paths included it, leaving the
	// container default deploy as the asymmetric outlier.
	if !strings.Contains(getTextContent(t, result), `"workSessionState"`) {
		t.Errorf("response missing workSessionState field; got:\n%s", getTextContent(t, result))
	}
}

func TestDeployIntoDerivedClosedSession_SucceedsAndRecords(t *testing.T) {
	t.Parallel()

	projectRoot := t.TempDir()
	stateDir := filepath.Join(projectRoot, ".zcp", "state")
	now := time.Now().UTC().Format(time.RFC3339)
	if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{
		Hostname:                 "appdev",
		Mode:                     topology.PlanModeDev,
		BootstrapSession:         "test-session",
		BootstrappedAt:           now,
		CloseDeployMode:          topology.CloseModeAuto,
		CloseDeployModeConfirmed: true,
		PrimarySetupName:         "appdev",
	}); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
	mountDir := filepath.Join(projectRoot, "appdev")
	if err := os.MkdirAll(mountDir, 0o755); err != nil {
		t.Fatalf("mkdir mount: %v", err)
	}
	minimalYaml := "zerops:\n  - setup: appdev\n    build:\n      base: nodejs@22\n      deployFiles: [.]\n    run:\n      ports:\n        - port: 3000\n          httpSupport: true\n      start: node server.js\n"
	if err := os.WriteFile(filepath.Join(mountDir, "zerops.yaml"), []byte(minimalYaml), 0o600); err != nil {
		t.Fatalf("write zerops.yaml: %v", err)
	}
	ws := workflow.NewWorkSession("proj-1", string(workflow.EnvContainer), "already green", []string{"appdev"})
	// The verify is seeded in the FUTURE so the in-test deploy (stamped at
	// real time.Now) can never postdate it — the staleVerify ordering rule
	// would otherwise re-open the gate whenever the test crossed a second
	// boundary under load (the flake this determinism fix removes). The
	// test pins "derived-closed sessions accept new deploys", not verify
	// ordering (TestServiceAutoCloseReady_VerifyOrdering owns that).
	futureVerify := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	ws.Deploys = map[string][]workflow.DeployAttempt{"appdev": {{AttemptedAt: now, SucceededAt: now}}}
	ws.Verifies = map[string][]workflow.VerifyAttempt{"appdev": {{AttemptedAt: futureVerify, PassedAt: futureVerify, Passed: true}}}
	if err := workflow.SaveWorkSession(stateDir, ws); err != nil {
		t.Fatalf("SaveWorkSession: %v", err)
	}
	t.Cleanup(func() { _ = workflow.DeleteWorkSession(stateDir, os.Getpid()) })
	if closed, _, reason := workflow.DeriveCloseState(stateDir, ws); !closed || reason != workflow.CloseReasonAutoComplete {
		t.Fatalf("precondition: session should be derived-closed auto-complete, got closed=%v reason=%q", closed, reason)
	}

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{
				ID:     "svc-1",
				Name:   "appdev",
				Status: serviceStatusRunning,
				ServiceStackTypeInfo: platform.ServiceTypeInfo{
					ServiceStackTypeVersionName: "nodejs@22",
				},
			},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{ID: "av-1", ProjectID: "proj-1", ServiceStackID: "svc-1", Status: statusActive, Sequence: 1},
		})
	ssh := &stubSSH{output: []byte("ok")}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, stateDir, testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{"targetService": "appdev"})
	if result.IsError {
		t.Fatalf("deploy into derived-closed session should succeed, got: %s", getTextContent(t, result))
	}
	text := getTextContent(t, result)
	if !strings.Contains(text, `"status":"auto-closed"`) {
		t.Errorf("response should keep wire status auto-closed, got:\n%s", text)
	}

	loaded, err := workflow.LoadWorkSession(stateDir, os.Getpid())
	if err != nil {
		t.Fatalf("LoadWorkSession: %v", err)
	}
	attempts := loaded.Deploys["appdev"]
	if len(attempts) != 2 {
		t.Fatalf("recorded deploy attempts = %d, want 2: %+v", len(attempts), attempts)
	}
	if attempts[1].SucceededAt == "" {
		t.Errorf("second deploy should be recorded as successful, got %+v", attempts[1])
	}
}

// Plan 2: after a successful deploy on a dev/stage/simple/standard/local-stage
// runtime whose subdomain is currently off, the handler auto-enables the L7
// route before returning. Result payload exposes SubdomainAccessEnabled +
// SubdomainURL; agent never calls zerops_subdomain explicitly.
func TestDeployTool_SSHMode_AutoEnablesSubdomain(t *testing.T) {
	// t.Parallel omitted — OverrideHTTPReadyConfigForTest mutates a
	// package-level config; parallel tests would clobber each other's
	// interval/timeout values even though the mutex keeps the race
	// detector green.
	restore := ops.OverrideHTTPReadyConfigForTest(1*time.Millisecond, 50*time.Millisecond)
	defer restore()

	// Pre-flight reads zerops.yaml from the source service's SSHFS mount
	// (`<projectRoot>/<sourceHostname>/zerops.yaml`) — the canonical
	// container-env layout that mirrors what `ops.deploySSH` reads at
	// deploy time.
	projectRoot := t.TempDir()
	stateDir := filepath.Join(projectRoot, ".zcp", "state")
	if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{
		Hostname:         "app",
		Mode:             topology.PlanModeDev,
		BootstrapSession: "sess1",
		BootstrappedAt:   "2026-04-22",
	}); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
	mountDir := filepath.Join(projectRoot, "app")
	if err := os.MkdirAll(mountDir, 0o755); err != nil {
		t.Fatalf("mkdir mount: %v", err)
	}
	minimalYaml := "zerops:\n  - setup: app\n    build:\n      base: nodejs@22\n      deployFiles: [.]\n    run:\n      ports:\n        - port: 3000\n          httpSupport: true\n      start: node server.js\n"
	if err := os.WriteFile(filepath.Join(mountDir, "zerops.yaml"), []byte(minimalYaml), 0o600); err != nil {
		t.Fatalf("write zerops.yaml: %v", err)
	}

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "app",
				SubdomainAccess: false,
				Ports:           []platform.Port{{Port: 3000, Protocol: "tcp", HTTPSupport: true}},
				ServiceStackTypeInfo: platform.ServiceTypeInfo{
					ServiceStackTypeCategoryName: "USER",
				}},
		}).
		WithService(&platform.ServiceStack{
			ID: "svc-1", Name: "app",
			SubdomainAccess: false,
			Ports:           []platform.Port{{Port: 3000, Protocol: "tcp", HTTPSupport: true}},
			ServiceStackTypeInfo: platform.ServiceTypeInfo{
				ServiceStackTypeCategoryName: "USER",
			},
		}).
		WithProject(&platform.Project{
			ID: "proj-1", Name: "test", Status: statusActive,
			SubdomainHost: "abc1.prg1.zerops.app",
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{ID: "av-1", ProjectID: "proj-1", ServiceStackID: "svc-1", Status: statusActive, Sequence: 1},
		}).
		WithProcess(&platform.Process{
			ID:     "proc-subdomain-enable-svc-1",
			Status: statusFinished,
		})
	ssh := &stubSSH{output: []byte("ok")}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, stateDir, testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"targetService": "app",
	})
	if result.IsError {
		t.Fatalf("unexpected IsError: %s", getTextContent(t, result))
	}

	var parsed ops.DeployResult
	text := getTextContent(t, result)
	if err := json.Unmarshal([]byte(text), &parsed); err != nil {
		t.Fatalf("parse result: %v (raw: %s)", err, text)
	}
	if parsed.Status != statusDeployed {
		t.Fatalf("status = %s, want DEPLOYED (raw: %s)", parsed.Status, text)
	}
	if !parsed.SubdomainAccessEnabled {
		t.Error("SubdomainAccessEnabled: want true after auto-enable, got false")
	}
	if parsed.SubdomainURL == "" {
		t.Error("SubdomainURL: want non-empty, got empty")
	}
	if mock.CallCounts["EnableSubdomainAccess"] != 1 {
		t.Errorf("EnableSubdomainAccess calls: want 1, got %d", mock.CallCounts["EnableSubdomainAccess"])
	}
}

// TestDeployResult_CarriesPublicAccessSummary pins PA-5 (docs/spec-
// workflows.md §8 O3): every URL-bearing surface renders `publicAccess
// {intent, subdomain, url, domains[]}`. Same fixture as
// TestDeployTool_SSHMode_AutoEnablesSubdomain (auto intent, fresh
// auto-enable succeeds) — asserts the new structured field instead of the
// legacy flat SubdomainAccessEnabled/SubdomainURL pair.
func TestDeployResult_CarriesPublicAccessSummary(t *testing.T) {
	restore := ops.OverrideHTTPReadyConfigForTest(1*time.Millisecond, 50*time.Millisecond)
	defer restore()

	projectRoot := t.TempDir()
	stateDir := filepath.Join(projectRoot, ".zcp", "state")
	if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{
		Hostname:         "app",
		Mode:             topology.PlanModeDev,
		BootstrapSession: "sess1",
		BootstrappedAt:   "2026-04-22",
	}); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
	mountDir := filepath.Join(projectRoot, "app")
	if err := os.MkdirAll(mountDir, 0o755); err != nil {
		t.Fatalf("mkdir mount: %v", err)
	}
	minimalYaml := "zerops:\n  - setup: app\n    build:\n      base: nodejs@22\n      deployFiles: [.]\n    run:\n      ports:\n        - port: 3000\n          httpSupport: true\n      start: node server.js\n"
	if err := os.WriteFile(filepath.Join(mountDir, "zerops.yaml"), []byte(minimalYaml), 0o600); err != nil {
		t.Fatalf("write zerops.yaml: %v", err)
	}

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "app",
				SubdomainAccess: false,
				Ports:           []platform.Port{{Port: 3000, Protocol: "tcp", HTTPSupport: true}},
				ServiceStackTypeInfo: platform.ServiceTypeInfo{
					ServiceStackTypeCategoryName: "USER",
				}},
		}).
		WithService(&platform.ServiceStack{
			ID: "svc-1", Name: "app",
			SubdomainAccess: false,
			Ports:           []platform.Port{{Port: 3000, Protocol: "tcp", HTTPSupport: true}},
			ServiceStackTypeInfo: platform.ServiceTypeInfo{
				ServiceStackTypeCategoryName: "USER",
			},
		}).
		WithProject(&platform.Project{
			ID: "proj-1", Name: "test", Status: statusActive,
			SubdomainHost: "abc1.prg1.zerops.app",
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{ID: "av-1", ProjectID: "proj-1", ServiceStackID: "svc-1", Status: statusActive, Sequence: 1},
		}).
		WithProcess(&platform.Process{
			ID:     "proc-subdomain-enable-svc-1",
			Status: statusFinished,
		})
	ssh := &stubSSH{output: []byte("ok")}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, stateDir, testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"targetService": "app",
	})
	if result.IsError {
		t.Fatalf("unexpected IsError: %s", getTextContent(t, result))
	}

	var parsed ops.DeployResult
	text := getTextContent(t, result)
	if err := json.Unmarshal([]byte(text), &parsed); err != nil {
		t.Fatalf("parse result: %v (raw: %s)", err, text)
	}
	if parsed.PublicAccess == nil {
		t.Fatalf("PublicAccess: want non-nil (raw: %s)", text)
	}
	if parsed.PublicAccess.Intent != "auto" {
		t.Errorf("PublicAccess.Intent = %q, want %q", parsed.PublicAccess.Intent, "auto")
	}
	if parsed.PublicAccess.Subdomain != "on" {
		t.Errorf("PublicAccess.Subdomain = %q, want %q", parsed.PublicAccess.Subdomain, "on")
	}
	if parsed.PublicAccess.URL == "" {
		t.Error("PublicAccess.URL: want non-empty, got empty")
	}
}

func TestDeployTool_SelfDeploy_TargetOnly(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "app"},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{
				ID:             "av-1",
				ProjectID:      "proj-1",
				ServiceStackID: "svc-1",
				Status:         statusActive,
				Sequence:       1,
			},
		})
	ssh := &stubSSH{output: []byte("ok")}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, "", testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"targetService": "app",
	})

	if result.IsError {
		t.Errorf("unexpected IsError: %s", getTextContent(t, result))
	}

	var parsed ops.DeployResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &parsed); err != nil {
		t.Fatalf("failed to parse result: %v", err)
	}
	if parsed.Mode != "ssh" {
		t.Errorf("mode = %s, want ssh", parsed.Mode)
	}
	if parsed.SourceService != "app" {
		t.Errorf("sourceService = %s, want app (auto-inferred)", parsed.SourceService)
	}
	if parsed.Status != statusDeployed {
		t.Errorf("status = %s, want DEPLOYED", parsed.Status)
	}
	if !parsed.SSHReady {
		t.Error("expected SSHReady=true after successful self-deploy with SSH deployer")
	}
}

func TestDeployTool_ActiveDeploy_WithBuildWarnings(t *testing.T) {
	t.Parallel()

	buildSvcID := "build-svc-42"
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "builder"},
			{ID: "svc-2", Name: "app"},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{
				ID:             "av-1",
				ProjectID:      "proj-1",
				ServiceStackID: "svc-2",
				Status:         statusActive,
				Sequence:       1,
				Build: &platform.BuildInfo{
					ServiceStackID: &buildSvcID,
				},
			},
		}).
		WithLogAccess(&platform.LogAccess{
			URL: "https://log.example.com/logs",
		})
	logFetcher := platform.NewMockLogFetcher().WithEntries([]platform.LogEntry{
		{Severity: "Warning", Facility: "local0", Tag: "zbuilder@av-1", Message: "WARN: deployFiles paths not found: dist"},
	})
	ssh := &stubSSH{output: []byte("ok")}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, logFetcher, runtime.Info{}, "", testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"sourceService": "builder",
		"targetService": "app",
	})

	if result.IsError {
		t.Errorf("unexpected IsError: %s", getTextContent(t, result))
	}

	var parsed ops.DeployResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &parsed); err != nil {
		t.Fatalf("failed to parse result: %v", err)
	}
	if parsed.Status != statusDeployed {
		t.Errorf("status = %s, want DEPLOYED", parsed.Status)
	}
	if len(parsed.BuildLogs) != 1 {
		t.Fatalf("expected 1 build warning line, got %d", len(parsed.BuildLogs))
	}
	if parsed.BuildLogs[0] != "WARN: deployFiles paths not found: dist" {
		t.Errorf("buildLogs[0] = %q, want warning about deployFiles", parsed.BuildLogs[0])
	}
	if parsed.BuildLogsSource != buildContainerSource {
		t.Errorf("buildLogsSource = %q, want %q", parsed.BuildLogsSource, buildContainerSource)
	}
}

func TestDeployTool_ActiveDeploy_NoBuildWarnings(t *testing.T) {
	t.Parallel()

	buildSvcID := "build-svc-43"
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "builder"},
			{ID: "svc-2", Name: "app"},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{
				ID:             "av-1",
				ProjectID:      "proj-1",
				ServiceStackID: "svc-2",
				Status:         statusActive,
				Sequence:       1,
				Build: &platform.BuildInfo{
					ServiceStackID: &buildSvcID,
				},
			},
		}).
		WithLogAccess(&platform.LogAccess{
			URL: "https://log.example.com/logs",
		})
	logFetcher := platform.NewMockLogFetcher().WithEntries([]platform.LogEntry{})
	ssh := &stubSSH{output: []byte("ok")}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, logFetcher, runtime.Info{}, "", testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"sourceService": "builder",
		"targetService": "app",
	})

	var parsed ops.DeployResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &parsed); err != nil {
		t.Fatalf("failed to parse result: %v", err)
	}
	if parsed.Status != statusDeployed {
		t.Errorf("status = %s, want DEPLOYED", parsed.Status)
	}
	if len(parsed.BuildLogs) != 0 {
		t.Errorf("expected no buildLogs for clean deploy, got %d", len(parsed.BuildLogs))
	}
	if parsed.BuildLogsSource != "" {
		t.Errorf("buildLogsSource should be empty for clean deploy, got %q", parsed.BuildLogsSource)
	}
}

func TestDeployTool_BuildFailed(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "app"},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{
				ID:             "av-1",
				ProjectID:      "proj-1",
				ServiceStackID: "svc-1",
				Status:         statusBuildFailed,
				Sequence:       1,
			},
		})
	ssh := &stubSSH{output: []byte("ok")}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, "", testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"targetService": "app",
	})

	if result.IsError {
		t.Errorf("unexpected IsError: %s", getTextContent(t, result))
	}

	var parsed ops.DeployResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &parsed); err != nil {
		t.Fatalf("failed to parse result: %v", err)
	}
	if parsed.Status != statusBuildFailed {
		t.Errorf("status = %s, want BUILD_FAILED", parsed.Status)
	}
	if parsed.BuildStatus != statusBuildFailed {
		t.Errorf("buildStatus = %s, want BUILD_FAILED", parsed.BuildStatus)
	}
	if !strings.Contains(parsed.Suggestion, "before producing logs") {
		t.Errorf("suggestion should acknowledge logs absent (no logFetcher), got: %s", parsed.Suggestion)
	}
	if len(parsed.BuildLogs) != 0 {
		t.Errorf("expected empty buildLogs without logFetcher, got %d entries", len(parsed.BuildLogs))
	}
}

func TestDeployTool_BuildFailed_WithBuildLogs(t *testing.T) {
	t.Parallel()

	buildSvcID := "build-svc-99"
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "app"},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{
				ID:             "av-1",
				ProjectID:      "proj-1",
				ServiceStackID: "svc-1",
				Status:         statusBuildFailed,
				Sequence:       1,
				Build: &platform.BuildInfo{
					ServiceStackID: &buildSvcID,
				},
			},
		}).
		WithLogAccess(&platform.LogAccess{
			URL: "https://log.example.com/logs",
		})
	logFetcher := platform.NewMockLogFetcher().WithEntries([]platform.LogEntry{
		{Facility: "local0", Tag: "zbuilder@av-1", Message: "npm error code ERESOLVE"},
		{Facility: "local0", Tag: "zbuilder@av-1", Message: "Build command failed with exit code 1"},
	})
	ssh := &stubSSH{output: []byte("ok")}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, logFetcher, runtime.Info{}, "", testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"targetService": "app",
	})

	if result.IsError {
		t.Errorf("unexpected IsError: %s", getTextContent(t, result))
	}

	var parsed ops.DeployResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &parsed); err != nil {
		t.Fatalf("failed to parse result: %v", err)
	}
	if parsed.Status != statusBuildFailed {
		t.Errorf("status = %s, want BUILD_FAILED", parsed.Status)
	}
	if len(parsed.BuildLogs) != 2 {
		t.Fatalf("expected 2 build log lines, got %d", len(parsed.BuildLogs))
	}
	if parsed.BuildLogs[0] != "npm error code ERESOLVE" {
		t.Errorf("buildLogs[0] = %q, want %q", parsed.BuildLogs[0], "npm error code ERESOLVE")
	}
	if parsed.BuildLogsSource != buildContainerSource {
		t.Errorf("buildLogsSource = %q, want %q", parsed.BuildLogsSource, buildContainerSource)
	}
	if !strings.Contains(parsed.Suggestion, "buildLogs") {
		t.Errorf("suggestion should mention buildLogs, got: %s", parsed.Suggestion)
	}
}

// A build the platform stopped for memory says so in the deploy reply: the
// platform's OOM alert for the build container (logged without the build's
// tag) reaches buildLogs and failureClassification, so the agent does not
// rebuild on its dev container to find a cause the log tail never showed.
func TestAFailedBuildStoppedForMemorySaysSoInTheDeployReply(t *testing.T) {
	t.Parallel()

	const oom = "OOM Alert: Process 'next-build (v16' terminated - memory limit exceeded. Consider increasing the memory limits (min or minFree) in the service configuration."
	buildSvcID := "build-svc-99"
	pipelineStart := "2026-10-16T03:51:33.711080515Z"
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "webstage"}}).
		WithAppVersionEvents([]platform.AppVersionEvent{{
			ID: "av-1", ProjectID: "proj-1", ServiceStackID: "svc-1", Status: statusBuildFailed, Sequence: 1,
			Build: &platform.BuildInfo{ServiceStackID: &buildSvcID, PipelineStart: &pipelineStart},
		}}).
		WithLogAccess(&platform.LogAccess{URL: "https://log.example.com/logs"})
	logFetcher := platform.NewMockLogFetcher().WithEntries([]platform.LogEntry{
		{Timestamp: "2026-10-16T03:53:17Z", Facility: "local0", Severity: "Informational", Tag: "zbuilder@av-1", Message: "Creating an optimized production build ..."},
		{Timestamp: "2026-10-16T03:59:55.737026329Z", Facility: "local0", Severity: "Error", Message: oom},
		{Timestamp: "2026-10-16T03:59:59.1957Z", Facility: "local0", Severity: "Informational", Tag: "zbuilder@av-1", Message: "┃   ZEROPS BUILD CONTAINER STARTED   ┃"},
	})
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", &stubSSH{output: []byte("ok")}, authInfo, logFetcher, runtime.Info{}, "", testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{"targetService": "webstage"})

	var parsed ops.DeployResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &parsed); err != nil {
		t.Fatalf("failed to parse result: %v", err)
	}
	if !slices.Contains(parsed.BuildLogs, oom) {
		t.Errorf("buildLogs = %q, want the platform's OOM alert", parsed.BuildLogs)
	}
	cls := parsed.FailureClassification
	if cls == nil || !slices.Contains(cls.Signals, "build:oom-killed") || !strings.Contains(cls.LikelyCause, "next-build") {
		t.Fatalf("failureClassification = %+v, want build:oom-killed naming the killed next-build", cls)
	}
	if !strings.Contains(parsed.Suggestion, "8 GB") {
		t.Errorf("suggestion = %q, want the build container's 8 GB cap", parsed.Suggestion)
	}
}

type stubSSHWithReadiness struct {
	deployOutput []byte
	deployErr    error
	readyErr     error
}

func (s *stubSSHWithReadiness) ExecSSH(_ context.Context, _ string, command string) ([]byte, error) {
	if command == "true" {
		return nil, s.readyErr
	}
	return s.deployOutput, s.deployErr
}

func (s *stubSSHWithReadiness) ExecSSHStdin(ctx context.Context, hostname, command string, _ []byte) ([]byte, error) {
	return s.ExecSSH(ctx, hostname, command)
}
func (s *stubSSHWithReadiness) ExecSSHBackground(_ context.Context, _, _ string, _ time.Duration) ([]byte, error) {
	return s.deployOutput, s.deployErr
}

func TestDeployTool_SSHReadinessTimeout(t *testing.T) {
	restore := ops.OverrideSSHReadyConfigForTest(time.Millisecond, 10*time.Millisecond)
	defer restore()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "app"},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{
				ID:             "av-1",
				ProjectID:      "proj-1",
				ServiceStackID: "svc-1",
				Status:         statusActive,
				Sequence:       1,
			},
		})
	ssh := &stubSSHWithReadiness{
		deployOutput: []byte("ok"),
		readyErr:     fmt.Errorf("connection refused"),
	}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, "", testDeployEngine(t), nil, DevsupSource{})

	var result *mcp.CallToolResult
	synctest.Test(t, func(t *testing.T) {
		result = callTool(t, srv, "zerops_deploy", map[string]any{"targetService": "app"})
	})

	if result.IsError {
		t.Errorf("unexpected IsError: %s", getTextContent(t, result))
	}

	var parsed ops.DeployResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &parsed); err != nil {
		t.Fatalf("failed to parse result: %v", err)
	}
	if parsed.Status != statusDeployed {
		t.Errorf("status = %s, want DEPLOYED", parsed.Status)
	}
	if parsed.SSHReady {
		t.Error("expected SSHReady=false when SSH readiness times out")
	}
	if len(parsed.Warnings) == 0 {
		t.Error("expected warning about SSH readiness timeout")
	}
	foundWarning := false
	for _, w := range parsed.Warnings {
		if strings.Contains(w, "did not answer within") {
			foundWarning = true
			break
		}
	}
	if !foundWarning {
		t.Errorf("expected warning containing 'did not answer within', got: %v", parsed.Warnings)
	}
}

// TestDeployTool_SelfDeploy_NeutralMessage pins the honest post-deploy
// message contract (DS-01). For a self-deploy to a dynamic runtime, the
// message reports what the platform told us (deploy succeeded, new
// container replaced old) and points the agent at the next right tool.
// It does NOT assert process liveness the code did not check. Dev-server
// lifecycle guidance is owned by atoms (prescribing zerops_dev_server)
// and by zerops_verify — not by free-text assertions in deploy_poll.go.
// See plans/dev-server-canonical-primitive.md invariant DS-01.
func TestDeployTool_SelfDeploy_NeutralMessage(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{
				ID:   "svc-1",
				Name: "appdev",
				ServiceStackTypeInfo: platform.ServiceTypeInfo{
					ServiceStackTypeVersionName: "nodejs@22",
				},
			},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{ID: "av-1", ProjectID: "proj-1", ServiceStackID: "svc-1", Status: statusActive, Sequence: 1},
		})
	ssh := &stubSSH{output: []byte("ok")}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, "", testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"targetService": "appdev",
	})

	if result.IsError {
		t.Errorf("unexpected IsError: %s", getTextContent(t, result))
	}

	var parsed ops.DeployResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &parsed); err != nil {
		t.Fatalf("failed to parse result: %v", err)
	}
	if parsed.TargetServiceType != "nodejs@22" {
		t.Errorf("targetServiceType = %q, want %q", parsed.TargetServiceType, "nodejs@22")
	}
	if !strings.Contains(parsed.Message, "Successfully deployed") {
		t.Errorf("message should report deploy success, got: %s", parsed.Message)
	}
	forbidden := []string{"NOT running", "idle start", "auto-start", "Built-in webserver"}
	for _, phrase := range forbidden {
		if strings.Contains(parsed.Message, phrase) {
			t.Errorf("message must not assert runtime state (%q), got: %s", phrase, parsed.Message)
		}
		if strings.Contains(parsed.NextActions, phrase) {
			t.Errorf("nextActions must not assert runtime state (%q), got: %s", phrase, parsed.NextActions)
		}
	}
}

func TestDeployTool_CrossDeploy_StandardResponse(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{
				ID:   "svc-1",
				Name: "appdev",
				ServiceStackTypeInfo: platform.ServiceTypeInfo{
					ServiceStackTypeVersionName: "nodejs@22",
				},
			},
			{
				ID:   "svc-2",
				Name: "appstage",
				ServiceStackTypeInfo: platform.ServiceTypeInfo{
					ServiceStackTypeVersionName: "nodejs@22",
				},
			},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{ID: "av-1", ProjectID: "proj-1", ServiceStackID: "svc-2", Status: statusActive, Sequence: 1},
		})
	ssh := &stubSSH{output: []byte("ok")}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, "", testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"sourceService": "appdev",
		"targetService": "appstage",
	})

	if result.IsError {
		t.Errorf("unexpected IsError: %s", getTextContent(t, result))
	}

	var parsed ops.DeployResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &parsed); err != nil {
		t.Fatalf("failed to parse result: %v", err)
	}
	if parsed.TargetServiceType != "nodejs@22" {
		t.Errorf("targetServiceType = %q, want %q", parsed.TargetServiceType, "nodejs@22")
	}
	// Cross-deploy message is neutral — the self-deploy addendum (new
	// container, SSH sessions dead) does not apply.
	if strings.Contains(parsed.Message, "NOT running") {
		t.Errorf("message must not assert runtime state, got: %s", parsed.Message)
	}
	if strings.Contains(parsed.NextActions, "NOT running") {
		t.Errorf("nextActions must not assert runtime state, got: %s", parsed.NextActions)
	}
	if strings.Contains(parsed.Message, "New container replaced old") {
		t.Errorf("cross-deploy must not carry self-deploy SSH-sessions-dead addendum, got: %s", parsed.Message)
	}
}

func TestDeployTool_NoParams(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock()
	ssh := &stubSSH{}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, "", testDeployEngine(t), nil, DevsupSource{})

	// targetService is required — SDK validates and returns error for missing field.
	err := callToolMayError(t, srv, "zerops_deploy", map[string]any{})
	if err == nil {
		t.Error("expected error for missing required targetService")
	}
}

func TestDeployTool_SSHMode_Exit255PollsSuccessfully(t *testing.T) {
	restore := ops.OverrideSSHReadyConfigForTest(time.Millisecond, 10*time.Millisecond)
	defer restore()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "builder"},
			{ID: "svc-2", Name: "app"},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{
				ID:             "av-1",
				ProjectID:      "proj-1",
				ServiceStackID: "svc-2",
				Status:         statusActive,
				Sequence:       1,
			},
		})
	// SSH returns exit 255 but output indicates build was triggered.
	ssh := &stubSSH{
		output: []byte("BUILD ARTEFACTS READY TO DEPLOY\nConnection closed.\n"),
		err:    fmt.Errorf("ssh builder: process exited with status 255"),
	}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, "", testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"sourceService": "builder",
		"targetService": "app",
	})

	if result.IsError {
		t.Errorf("unexpected IsError: %s", getTextContent(t, result))
	}

	var parsed ops.DeployResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &parsed); err != nil {
		t.Fatalf("failed to parse result: %v", err)
	}
	if parsed.Status != statusDeployed {
		t.Errorf("status = %s, want DEPLOYED", parsed.Status)
	}
	if parsed.BuildStatus != statusActive {
		t.Errorf("buildStatus = %s, want ACTIVE", parsed.BuildStatus)
	}
}

func TestDeployTool_Error(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "builder"},
			{ID: "svc-2", Name: "app"},
		})
	ssh := &stubSSH{err: fmt.Errorf("ssh failed")}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, "", testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"sourceService": "builder",
		"targetService": "app",
	})

	if !result.IsError {
		t.Error("expected IsError for SSH failure")
	}
}

// TestDeployTool_SelfDeploySSHFailed_NoContainerArtifactBuilt_SuggestsAppVersionRedeploy
// pins docs/spec-workflows.md §8 R2: a self-deploy SSH failure against a
// never-activated buildFromGit target (READY_TO_DEPLOY, DEPLOY_FAILED
// appVersion, no container) gets its Suggestion overridden to the
// appVersion=latest corrective — retrying SSH against a target with no
// container to source from can never succeed. RecoveryState.Then is the
// single producer of that text (R2); this site consumes it verbatim.
func TestDeployTool_SelfDeploySSHFailed_NoContainerArtifactBuilt_SuggestsAppVersionRedeploy(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "s1", Name: "api", Status: platform.ServiceStatusReadyToDeploy},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{ID: "av-2", ServiceStackID: "s1", Status: platform.BuildStatusDeployFailed, Source: "GIT", Created: "2026-09-14T10:00:00Z"},
		}).
		WithServiceAppVersions("s1", []platform.AppVersionEvent{
			{ID: "av-2", ServiceStackID: "s1", Status: platform.BuildStatusDeployFailed, Source: "GIT", Sequence: 2},
		})
	ssh := &stubSSH{err: fmt.Errorf("ssh failed: no route to host")}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, "", testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"targetService": "api", // self-deploy: sourceService omitted
	})
	if !result.IsError {
		t.Fatalf("expected IsError for SSH failure")
	}
	var wire ErrorWire
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &wire); err != nil {
		t.Fatalf("parse error wire: %v", err)
	}
	if !strings.Contains(wire.Suggestion, "appVersion=latest") {
		t.Errorf("Suggestion = %q, want it to name the appVersion=latest in-place redeploy", wire.Suggestion)
	}
}

func TestDeployTool_PreparingRuntimeFailed(t *testing.T) {
	t.Parallel()

	buildSvcID := "build-svc-99"
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "app"},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{
				ID:             "av-1",
				ProjectID:      "proj-1",
				ServiceStackID: "svc-1",
				Status:         "PREPARING_RUNTIME_FAILED",
				Sequence:       1,
				Build: &platform.BuildInfo{
					ServiceStackID: &buildSvcID,
				},
			},
		}).
		WithLogAccess(&platform.LogAccess{
			URL: "https://log.example.com/logs",
		})
	logFetcher := platform.NewMockLogFetcher().WithEntries([]platform.LogEntry{
		{Facility: "local0", Tag: "zbuilder@av-1", Message: "prepare command failed"},
	})
	ssh := &stubSSH{output: []byte("ok")}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, logFetcher, runtime.Info{}, "", testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"targetService": "app",
	})

	if result.IsError {
		t.Errorf("unexpected IsError — failed deploy is a valid response: %s", getTextContent(t, result))
	}

	var parsed ops.DeployResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &parsed); err != nil {
		t.Fatalf("failed to parse result: %v", err)
	}
	if parsed.Status != "PREPARING_RUNTIME_FAILED" {
		t.Errorf("status = %s, want PREPARING_RUNTIME_FAILED", parsed.Status)
	}
	if parsed.BuildStatus != "PREPARING_RUNTIME_FAILED" {
		t.Errorf("buildStatus = %s, want PREPARING_RUNTIME_FAILED", parsed.BuildStatus)
	}
	if len(parsed.BuildLogs) == 0 {
		t.Error("expected buildLogs to be populated for PREPARING_RUNTIME_FAILED")
	}
	if parsed.BuildLogsSource != buildContainerSource {
		t.Errorf("buildLogsSource = %q, want %q", parsed.BuildLogsSource, buildContainerSource)
	}
	if parsed.Suggestion == "" {
		t.Error("expected non-empty suggestion")
	}
	if !strings.Contains(parsed.Suggestion, "NOT buildCommands") {
		t.Errorf("suggestion should indicate prepare phase failed (not build), got: %s", parsed.Suggestion)
	}
	if !strings.Contains(parsed.Suggestion, "prepareCommands") {
		t.Errorf("suggestion should direct agent to prepareCommands, got: %s", parsed.Suggestion)
	}
}

func TestDeployTool_PreparingRuntimeFailed_CarriesPrepareStderr(t *testing.T) {
	t.Parallel()

	buildSvcID := "build-svc-99"
	created := "2026-10-15T01:00:00Z"
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "app"}}).
		WithAppVersionEvents([]platform.AppVersionEvent{{
			ID: "av-1", ProjectID: "proj-1", ServiceStackID: "svc-1",
			Status: "PREPARING_RUNTIME_FAILED", Sequence: 1,
			Build: &platform.BuildInfo{ServiceStackID: &buildSvcID, ContainerCreationStart: &created},
		}}).
		WithLogAccess(&platform.LogAccess{URL: "https://log.example.com/logs"})
	// The prepare phase logs under the build's tag; the runtime container
	// holds only its own SSH/sudo lines (live, appVersion KP0LkKL6QvensaDAsu0uEw).
	logFetcher := platform.NewMockLogFetcher().WithEntries([]platform.LogEntry{
		{Facility: "local0", Tag: "zbuilder@av-1", Timestamp: "2026-10-15T01:00:01Z", Message: "downloading source"},
		{Facility: "local0", Tag: "zbuilder@av-1", Timestamp: "2026-10-15T01:00:05Z", Message: "Error: unknown command \"add\" for \"zsc\""},
		{Facility: "local0", Tag: "sudo", Timestamp: "2026-10-15T01:00:06Z", Message: "pam_unix(sudo:session): session opened for user root"},
	})
	ssh := &stubSSH{output: []byte("ok")}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, logFetcher, runtime.Info{}, "", testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{"targetService": "app"})

	var parsed ops.DeployResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &parsed); err != nil {
		t.Fatalf("failed to parse result: %v", err)
	}
	if !slices.ContainsFunc(parsed.BuildLogs, func(l string) bool { return strings.Contains(l, "unknown command") }) {
		t.Errorf("buildLogs = %v, want the prepare phase's stderr line", parsed.BuildLogs)
	}
	if len(parsed.RuntimeLogs) != 0 {
		t.Errorf("runtimeLogs = %v, want none: the prepare phase does not run in the runtime container", parsed.RuntimeLogs)
	}
}

func TestDeployTool_UnknownBuildStatus_TreatedAsFailure(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "app"},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{
				ID:             "av-1",
				ProjectID:      "proj-1",
				ServiceStackID: "svc-1",
				Status:         "SOME_FUTURE_STATUS",
				Sequence:       1,
			},
		})
	ssh := &stubSSH{output: []byte("ok")}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, "", testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"targetService": "app",
	})

	if result.IsError {
		t.Errorf("unexpected IsError — unknown build status is a valid response: %s", getTextContent(t, result))
	}

	var parsed ops.DeployResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &parsed); err != nil {
		t.Fatalf("failed to parse result: %v", err)
	}
	if parsed.Status != "SOME_FUTURE_STATUS" {
		t.Errorf("status = %s, want SOME_FUTURE_STATUS", parsed.Status)
	}
	if parsed.Suggestion == "" {
		t.Error("expected non-empty suggestion for unknown status")
	}
	if !strings.Contains(parsed.Suggestion, "SOME_FUTURE_STATUS") {
		t.Errorf("suggestion should mention the status, got: %s", parsed.Suggestion)
	}
}

func TestDeployTool_DescriptionByEnvironment(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		rtInfo       runtime.Info
		wantContains string
		wantAbsent   string
	}{
		{
			name:         "container_omit_workingDir",
			rtInfo:       runtime.Info{InContainer: true, ServiceName: "zcp"},
			wantContains: "Omit workingDir",
		},
		{
			name:         "local_defaults",
			rtInfo:       runtime.Info{},
			wantContains: "defaults to",
			wantAbsent:   "Omit workingDir",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mock := platform.NewMock()
			ssh := &stubSSH{}
			authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, tt.rtInfo, "", testDeployEngine(t), nil, DevsupSource{})

			ctx := context.Background()
			st, ct := mcp.NewInMemoryTransports()
			ss, err := srv.Connect(ctx, st, nil)
			if err != nil {
				t.Fatalf("server connect: %v", err)
			}
			defer ss.Close()

			client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.1"}, nil)
			session, err := client.Connect(ctx, ct, nil)
			if err != nil {
				t.Fatalf("client connect: %v", err)
			}
			defer session.Close()

			result, err := session.ListTools(ctx, &mcp.ListToolsParams{})
			if err != nil {
				t.Fatalf("list tools: %v", err)
			}

			var desc string
			for _, tool := range result.Tools {
				if tool.Name == "zerops_deploy" {
					desc = tool.Description
					break
				}
			}
			if desc == "" {
				t.Fatal("zerops_deploy not found in tool list")
			}
			if tt.wantContains != "" && !strings.Contains(desc, tt.wantContains) {
				t.Errorf("description = %q, want to contain %q", desc, tt.wantContains)
			}
			if tt.wantAbsent != "" && strings.Contains(desc, tt.wantAbsent) {
				t.Errorf("description = %q, should NOT contain %q", desc, tt.wantAbsent)
			}
		})
	}
}

// testDeployEngine creates an Engine for deploy tests.
func testDeployEngine(t *testing.T) *workflow.Engine {
	t.Helper()
	dir := t.TempDir()
	return workflow.NewEngine(dir, workflow.EnvContainer, nil)
}

// setupAdoptedService writes a ServiceMeta so the service is "known" to ZCP.
func setupAdoptedService(t *testing.T, stateDir, hostname, stageHostname string) {
	t.Helper()
	mode := topology.PlanModeSimple
	if stageHostname != "" {
		mode = topology.PlanModeStandard
	}
	meta := &workflow.ServiceMeta{
		Hostname:         hostname,
		Mode:             mode,
		Stages:           []topology.StageRef{{Hostname: stageHostname}},
		BootstrapSession: "test-session",
		BootstrappedAt:   "2026-03-04T12:00:00Z",
	}
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
}

// setupDeployedService writes a ServiceMeta with FirstDeployedAt stamped so
// deploy-state derivation (compute_envelope.DeriveDeployed) reports
// Deployed=true for hostname. Under plan A.3 the stamp is driven by
// RecordDeployAttempt-on-success and adoption-at-ACTIVE; tests needing the
// bit set up front use this helper and plant the timestamp directly.
//
// for any future deployed-state test targeting a different fixture hostname;
// keeping the parameter keeps the call site self-documenting (parallel to
// markGitPushConfigured below).
//
//nolint:unparam // hostname always "appdev" today but the helper is reusable
func setupDeployedService(t *testing.T, stateDir, hostname, stageHostname string) {
	t.Helper()
	setupAdoptedService(t, stateDir, hostname, stageHostname)
	meta, err := workflow.ReadServiceMeta(stateDir, hostname)
	if err != nil || meta == nil {
		t.Fatalf("ReadServiceMeta after setup: %v", err)
	}
	meta.FirstDeployedAt = "2026-04-19T10:00:00Z"
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatalf("WriteServiceMeta stamp: %v", err)
	}
}

// markGitPushConfigured stamps GitPushState=GitPushConfigured on an
// existing meta so tests that target downstream git-push failures
// (missing GIT_TOKEN, no committed code, etc.) bypass the meta-level
// R-state pre-flight added by deploy-decomp P4. Pair-keyed lookup:
// hostname must match the primary meta hostname.
//
// reusable for any future git-push test that targets a different fixture
// hostname; keeping the parameter keeps the call site self-documenting.
func markGitPushConfigured(t *testing.T, stateDir, hostname string) {
	t.Helper()
	meta, err := workflow.ReadServiceMeta(stateDir, hostname)
	if err != nil || meta == nil {
		t.Fatalf("ReadServiceMeta: %v", err)
	}
	meta.GitPushState = topology.GitPushConfigured
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
}

func TestDeployTool_AdoptionGate_BlocksUnadoptedService(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	// Create services/ dir (bootstrap ran for another service) but NOT for "docs".
	setupAdoptedService(t, stateDir, "other", "")

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "docs"}})
	ssh := &stubSSH{output: []byte("ok")}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	// SSH handler is container-only; pass InContainer=true so the
	// recovery suggestion picks the bootstrap path (not adopt-local).
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{InContainer: true, ServiceName: "zcp"}, stateDir, testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"targetService": "docs",
	})

	if !result.IsError {
		t.Fatal("expected IsError for unadopted service, got success")
	}
	text := getTextContent(t, result)
	if !strings.Contains(text, "not adopted") {
		t.Errorf("error should mention 'not adopted', got: %s", text)
	}
	if !strings.Contains(text, "bootstrap") {
		t.Errorf("error should suggest bootstrap, got: %s", text)
	}
}

func TestDeployTool_AdoptionGate_AllowsAdoptedService(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	setupAdoptedService(t, stateDir, "appdev", "appstage")

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "appdev"}}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{ID: "av-1", ProjectID: "proj-1", ServiceStackID: "svc-1", Status: statusActive, Sequence: 1},
		})
	ssh := &stubSSH{output: []byte("ok")}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, stateDir, testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"targetService": "appdev",
	})

	// Adoption gate must let an adopted service through. Downstream may
	// still fail on preflight (no zerops.yaml in the test setup), so we
	// only assert the failure isn't the gate itself.
	text := getTextContent(t, result)
	if strings.Contains(text, "not adopted") || strings.Contains(text, platform.ErrPrerequisiteMissing) {
		t.Errorf("adoption gate blocked an adopted service: %s", text)
	}
}

func TestDeployTool_AdoptionGate_AllowsStageHostname(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	setupAdoptedService(t, stateDir, "appdev", "appstage")

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "appdev"},
			{ID: "svc-2", Name: "appstage"},
		}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{ID: "av-1", ProjectID: "proj-1", ServiceStackID: "svc-2", Status: statusActive, Sequence: 1},
		})
	ssh := &stubSSH{output: []byte("ok")}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, stateDir, testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"sourceService": "appdev",
		"targetService": "appstage",
	})

	// Adoption gate must let a stage hostname pass when its dev pair was
	// adopted. Downstream may still fail on preflight (no zerops.yaml);
	// we only check the failure isn't the gate.
	text := getTextContent(t, result)
	if strings.Contains(text, "not adopted") || strings.Contains(text, platform.ErrPrerequisiteMissing) {
		t.Errorf("adoption gate blocked stage hostname: %s", text)
	}
}

func TestDeployTool_AdoptionGate_GitPush_BlocksUnadopted(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	// Create services/ dir (bootstrap ran) but NOT for "docs".
	setupAdoptedService(t, stateDir, "other", "")

	mock := platform.NewMock()
	ssh := &stubSSH{output: []byte("ok")}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, stateDir, testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"targetService": "docs",
		"strategy":      "git-push",
		"remoteUrl":     "https://github.com/example/repo",
	})

	if !result.IsError {
		t.Fatal("expected IsError for unadopted git-push, got success")
	}
	text := getTextContent(t, result)
	if !strings.Contains(text, "not adopted") {
		t.Errorf("error should mention 'not adopted', got: %s", text)
	}
}

// stubSSHWithCommands dispatches on command content for fine-grained test control.
// Pre-flight order in handleGitPush: committed-code check → GIT_TOKEN check →
// push. A push to this Mate's HQ takes its own route (hq_git_push_test.go).
type stubSSHWithCommands struct {
	committedOutput []byte // output for committed-code check command ("1" = has commits, "0" = no)
	committedErr    error
	tokenOutput     []byte // output for GIT_TOKEN check command ("1" = set, "0" = missing)
	tokenErr        error
	yamlContent     []byte // output for zerops.yaml cat; nil = no yaml found
	yamlErr         error
	statusOutput    []byte // output for `git status --porcelain` (dirty-tree probe); nil/empty = clean
	statusErr       error
	pushOutput      []byte // output for the actual push command
	pushErr         error

	committedCalls int // committed-code check invocation counter
	tokenCalls     int // GIT_TOKEN check invocation counter
	yamlCalls      int // zerops.yaml cat invocation counter
	statusCalls    int // dirty-tree probe invocation counter
	pushCalls      int // push invocation counter
	// commands records every command this stub saw, in order — for tests
	// that assert on the SEQUENCE.
	commands []string
}

func (s *stubSSHWithCommands) ExecSSH(_ context.Context, _ string, command string) ([]byte, error) {
	s.commands = append(s.commands, command)
	// Committed-code pre-flight: looks at HEAD.
	// The push command itself contains neither rev-parse nor `test -n` —
	// auth is the inline credential helper, so substring discrimination
	// keys on the preflight command shapes, not on the retired "netrc".
	if strings.Contains(command, "rev-parse HEAD") {
		s.committedCalls++
		out := s.committedOutput
		if out == nil {
			// Default: repo has commits. Tests that want "no commits" override explicitly.
			out = []byte("1")
		}
		return out, s.committedErr
	}
	// GIT_TOKEN pre-flight (test -n ... && echo 1 || echo 0).
	if strings.Contains(command, `test -n "$GIT_TOKEN"`) {
		s.tokenCalls++
		return s.tokenOutput, s.tokenErr
	}
	if strings.Contains(command, "zerops.yaml") || strings.Contains(command, "zerops.yml") {
		s.yamlCalls++
		if len(s.yamlContent) == 0 {
			return s.yamlContent, s.yamlErr
		}
		// The read names the file it found on its first line.
		return append([]byte("@@zcp-file zerops.yaml\n"), s.yamlContent...), s.yamlErr
	}
	// Dirty-tree probe (`git status --porcelain`) — MUST precede the push
	// fallthrough, else the porcelain command mis-routes to the push branch
	// and corrupts pushCalls assertions.
	if strings.Contains(command, "status --porcelain") {
		s.statusCalls++
		return s.statusOutput, s.statusErr
	}
	s.pushCalls++
	return s.pushOutput, s.pushErr
}

func (s *stubSSHWithCommands) ExecSSHStdin(ctx context.Context, hostname, command string, _ []byte) ([]byte, error) {
	return s.ExecSSH(ctx, hostname, command)
}
func (s *stubSSHWithCommands) ExecSSHBackground(_ context.Context, _, _ string, _ time.Duration) ([]byte, error) {
	return s.pushOutput, s.pushErr
}

// TestDeployTool_GitPush_TokenMissing_PointsAtSetupRerun pins the
// diagnose branch under the session-env model (spec-git-delivery-target
// §4): fresh SSH sessions read the LIVE platform env, so `test -n
// "$GIT_TOKEN"` returning 0 while meta says `configured` means the
// service env genuinely lacks the secret — not propagation lag, and a
// restart would change nothing. Recovery is the single owner:
// git-push-setup re-run (probe-first re-write + fresh-session verify).
func TestDeployTool_GitPush_TokenMissing_PointsAtSetupRerun(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	setupDeployedService(t, stateDir, "appdev", "")
	markGitPushConfigured(t, stateDir, "appdev")

	mock := platform.NewMock()
	// GIT_TOKEN check returns "0" — token not in shell env, even though
	// meta says configured (the diagnose branch).
	ssh := &stubSSHWithCommands{
		tokenOutput: []byte("0"),
		pushOutput:  []byte("ok"),
	}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, stateDir, testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"targetService": "appdev",
		"strategy":      "git-push",
		"remoteUrl":     "https://github.com/example/repo",
	})

	text := getTextContent(t, result)

	wantParts := []string{
		"GIT_TOKEN_MISSING",                   // uses platform error constant
		"action=\\\"git-push-setup\\\"",       // single-owner recovery, NOT a restart
		"service=\\\"appdev\\\"",              // setup target
		"missing secret, not propagation lag", // session-env model: fresh sessions read live env
	}
	for _, part := range wantParts {
		if !strings.Contains(text, part) {
			t.Errorf("stale-shell prerequisite response should contain %q, got:\n%s", part, text)
		}
	}
}

// TestDeployTool_GitPush_CredentialFailure_DegradesMetaToBroken pins
// the Phase-5 token-rotation handling: when a previously probe-verified
// configured state hits a credential failure during push (PAT rotated
// or revoked upstream), the handler degrades meta.GitPushState from
// configured to broken so the next launch source-control gate refuses
// cleanly + chains the agent into a fresh git-push-setup probe.
func TestDeployTool_GitPush_CredentialFailure_DegradesMetaToBroken(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	setupDeployedService(t, stateDir, "appdev", "")
	markGitPushConfigured(t, stateDir, "appdev")

	mock := platform.NewMock()
	// Token check passes (token in shell), committed-code check passes,
	// but the push itself fails with a credential-class error from git.
	ssh := &stubSSHWithCommands{
		tokenOutput:     []byte("1"),
		committedOutput: []byte("1"),
		pushErr:         &platform.SSHExecError{Output: "fatal: Authentication failed for 'https://github.com/example/repo'", Err: fmt.Errorf("exit status 128")},
	}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, stateDir, testDeployEngine(t), nil, DevsupSource{})

	_ = callTool(t, srv, "zerops_deploy", map[string]any{
		"targetService": "appdev",
		"strategy":      "git-push",
		"remoteUrl":     "https://github.com/example/repo",
	})

	// Meta should be degraded from configured to broken.
	refreshed, err := workflow.FindServiceMeta(stateDir, "appdev")
	if err != nil {
		t.Fatalf("re-read meta: %v", err)
	}
	if refreshed == nil {
		t.Fatal("expected meta to exist post-deploy")
	}
	if refreshed.GitPushState != topology.GitPushBroken {
		t.Errorf("expected GitPushState=broken (degraded from configured); got %q", refreshed.GitPushState)
	}
}

// TestDeployTool_GitPush_NonFastForward_SurfacesStderrAndClassifiesConfig
// pins D2: a non-fast-forward push rejection must (1) surface the real git
// stderr ("fetch first") instead of a bare "exit status 1", and (2) be
// classified as config — NOT the network/transport baseline that pre-fix
// sent the agent chasing connectivity/PAT. Parity with the local path.
func TestDeployTool_GitPush_NonFastForward_SurfacesStderrAndClassifiesConfig(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	setupDeployedService(t, stateDir, "appdev", "")
	markGitPushConfigured(t, stateDir, "appdev")

	mock := platform.NewMock()
	ssh := &stubSSHWithCommands{
		tokenOutput:     []byte("1"),
		committedOutput: []byte("1"),
		pushErr: &platform.SSHExecError{
			Output: " ! [rejected]        main -> main (fetch first)\nerror: failed to push some refs to 'https://github.com/example/repo'\nhint: Updates were rejected because the remote contains work that you do not\nhint: have locally.",
			Err:    fmt.Errorf("exit status 1"),
		},
	}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, stateDir, testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"targetService": "appdev",
		"strategy":      "git-push",
		"remoteUrl":     "https://github.com/example/repo",
	})
	text := getTextContent(t, result)
	if !strings.Contains(text, "fetch first") {
		t.Errorf("expected the real git stderr (\"fetch first\") surfaced, got: %s", text)
	}
	if !strings.Contains(text, `"category":"config"`) {
		t.Errorf("expected non-fast-forward classified as config, got: %s", text)
	}
	if strings.Contains(text, `"category":"network"`) {
		t.Errorf("non-fast-forward must NOT be classified as network, got: %s", text)
	}
}

// TestDeployTool_GitPush_TokenNeverSetInProject_PointsAtSetup pins the
// other branch: when meta.GitPushState is not `configured` (no probe
// ever ran) AND the container shell has no GIT_TOKEN, the recovery
// points at git-push-setup so the agent runs the probe-first verifier.
func TestDeployTool_GitPush_TokenNeverSetInProject_PointsAtSetup(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	setupDeployedService(t, stateDir, "appdev", "")
	// Intentionally NOT calling markGitPushConfigured — meta is in the
	// default unconfigured state.

	mock := platform.NewMock()
	ssh := &stubSSHWithCommands{
		tokenOutput: []byte("0"),
		pushOutput:  []byte("ok"),
	}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, stateDir, testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"targetService": "appdev",
		"strategy":      "git-push",
		"remoteUrl":     "https://github.com/example/repo",
	})

	// gitPushMetaPreflight fires FIRST (meta.GitPushState != configured),
	// returning the git-push-setup pointer before we ever exec the SSH
	// token check. So this test pins the meta-preflight chain, not the
	// shell-test branch.
	text := getTextContent(t, result)
	if !strings.Contains(text, "git-push not configured") {
		t.Errorf("expected meta-preflight pointer at git-push-setup, got:\n%s", text)
	}
	if !strings.Contains(text, "action=\\\"git-push-setup\\\"") {
		t.Errorf("expected git-push-setup pointer in recovery, got:\n%s", text)
	}
}

func TestDeployTool_GitPush_WithGitToken_Succeeds(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	setupDeployedService(t, stateDir, "appdev", "")
	markGitPushConfigured(t, stateDir, "appdev")

	mock := platform.NewMock()
	// GIT_TOKEN check returns "1" — token is set.
	ssh := &stubSSHWithCommands{
		tokenOutput: []byte("1"),
		pushOutput:  []byte("ok"),
	}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1", Email: "test@test.com", FullName: "Test"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, stateDir, testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"targetService": "appdev",
		"strategy":      "git-push",
		"remoteUrl":     "https://github.com/example/repo",
	})

	if result.IsError {
		t.Fatalf("expected success when GIT_TOKEN exists, got error: %s", getTextContent(t, result))
	}
	text := getTextContent(t, result)
	if !strings.Contains(text, "PUSHED") && !strings.Contains(text, "NOTHING_TO_PUSH") {
		t.Errorf("expected push result status, got: %s", text)
	}
}

// TestDeployTool_GitPush_DirtyTree_WarnsAndDoesNotClaimPushLanded pins F1a:
// strategy=git-push transmits the committed HEAD only, never staging or
// committing. When the working tree carries uncommitted/untracked changes AND
// the remote already has HEAD ("Everything up-to-date"), the response must
// (a) carry a warning naming the dropped files + the commit contract, and
// (b) NOT phrase nextActions as a successful push ("Push landed"). Reproduces
// the p.txt #1 episode where an untracked .github/workflows/ file was silently
// dropped behind a calm NOTHING_TO_PUSH "remote is up to date".
func TestDeployTool_GitPush_DirtyTree_WarnsAndDoesNotClaimPushLanded(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	setupDeployedService(t, stateDir, "appdev", "")
	markGitPushConfigured(t, stateDir, "appdev")

	ssh := &stubSSHWithCommands{
		committedOutput: []byte("1"),
		tokenOutput:     []byte("1"),
		statusOutput:    []byte("?? .github/workflows/zerops-prod.yml\n"),
		pushOutput:      []byte("Everything up-to-date"),
	}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, platform.NewMock(), okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, stateDir, testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"targetService": "appdev",
		"strategy":      "git-push",
		"remoteUrl":     "https://github.com/example/repo",
	})
	if result.IsError {
		t.Fatalf("dirty-tree up-to-date push must not be an error, got: %s", getTextContent(t, result))
	}
	text := getTextContent(t, result)
	// (a) warning names the dropped file + the commit contract.
	for _, want := range []string{"zerops-prod.yml", "committed HEAD"} {
		if !strings.Contains(text, want) {
			t.Errorf("expected dirty-tree warning to contain %q, got: %s", want, text)
		}
	}
	// (b) NOTHING_TO_PUSH must not claim a successful push.
	if strings.Contains(text, "Push landed") {
		t.Errorf("NOTHING_TO_PUSH on a dirty tree must not say 'Push landed', got: %s", text)
	}
	// The porcelain probe ran exactly once (and did not mis-route to push).
	if ssh.statusCalls != 1 {
		t.Errorf("status --porcelain calls = %d, want 1", ssh.statusCalls)
	}
	if ssh.pushCalls != 1 {
		t.Errorf("push calls = %d, want 1 (porcelain must not mis-route to push)", ssh.pushCalls)
	}
}

func TestDeployTool_GitPush_RecordsServesHTTPFromSetup(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	setupAdoptedService(t, stateDir, "appdev", "")
	markGitPushConfigured(t, stateDir, "appdev")

	ssh := &stubSSHWithCommands{
		committedOutput: []byte("1"),
		tokenOutput:     []byte("1"),
		yamlContent: []byte(`zerops:
  - setup: worker
    build:
      base: php-nginx@8.4
      deployFiles: [.]
    run:
      start: php artisan queue:work
`),
		pushOutput: []byte("ok"),
	}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1", Email: "test@test.com", FullName: "Test"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, platform.NewMock(), okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, stateDir, testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"targetService": "appdev",
		"strategy":      "git-push",
		"setup":         "worker",
		"remoteUrl":     "https://github.com/example/repo",
	})
	if result.IsError {
		t.Fatalf("expected success on git-push, got error: %s", getTextContent(t, result))
	}
	if ssh.yamlCalls != 1 {
		t.Errorf("yaml cat calls = %d, want 1", ssh.yamlCalls)
	}

	meta, err := workflow.FindServiceMeta(stateDir, "appdev")
	if err != nil {
		t.Fatalf("FindServiceMeta: %v", err)
	}
	if meta == nil {
		t.Fatal("expected service meta")
	}
	if meta.PrimarySetupName != "worker" {
		t.Errorf("PrimarySetupName = %q, want worker", meta.PrimarySetupName)
	}
	serves := meta.ServesHTTPFor("appdev")
	if serves == nil {
		t.Fatal("ServesHTTP = nil, want recorded bool")
	}
	if *serves {
		t.Errorf("ServesHTTP = true, want false for worker setup without ports")
	}
}

// TestDeployTool_GitPush_DoesNotStampDeployed pins C2 closure (audit-
// prerelease-internal-testing-2026-04-29). Container path: the pre-fix
// handler stamped FirstDeployedAt synchronously after `git push`
// returned, which made ServiceSnapshot.Deployed report true while the
// platform-side build (BuildIntegration={webhook,actions}) was still
// running async. Agents then verified against stale state. After the
// fix, push success records an in-flight DeployAttempt (no SucceededAt)
// without auto-stamping; the response carries NextActions naming
// zerops_events + record-deploy as the bridge.
func TestDeployTool_GitPush_DoesNotStampDeployed(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	// Use setupAdoptedService so FirstDeployedAt starts empty (a
	// previously-deployed setup would have FirstDeployedAt already set
	// and mask the regression we're guarding against).
	setupAdoptedService(t, stateDir, "appdev", "")
	markGitPushConfigured(t, stateDir, "appdev")

	mock := platform.NewMock()
	ssh := &stubSSHWithCommands{
		committedOutput: []byte("1"),
		tokenOutput:     []byte("1"),
		pushOutput:      []byte("ok"),
	}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1", Email: "t@t.com", FullName: "T"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, stateDir, testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"targetService": "appdev",
		"strategy":      "git-push",
		"remoteUrl":     "https://github.com/example/repo",
	})
	if result.IsError {
		t.Fatalf("expected success on git-push, got error: %s", getTextContent(t, result))
	}

	meta, err := workflow.ReadServiceMeta(stateDir, "appdev")
	if err != nil {
		t.Fatalf("ReadServiceMeta: %v", err)
	}
	if meta == nil {
		t.Fatal("expected meta to exist")
	}
	if meta.FirstDeployedAt != "" {
		t.Errorf("FirstDeployedAt = %q, want empty (git-push must not auto-stamp; record-deploy bridges after Status=ACTIVE)", meta.FirstDeployedAt)
	}

	text := getTextContent(t, result)
	// F2/F3 fix (round-3 audit): tighten substring asserts to also pin the
	// canonical events arg name. Pre-fix the response said
	// `zerops_events filterServices=[..]` — an arg the events tool does not
	// accept; the loose 3-substring check let the typo land in green.
	for _, want := range []string{
		"record-deploy",
		"zerops_events",
		"Status=ACTIVE",
		"serviceHostname=",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("response missing %q in NextActions; got:\n%s", want, text)
		}
	}
	if strings.Contains(text, "filterServices") {
		t.Errorf("response uses retired arg `filterServices` (events tool only accepts serviceHostname):\n%s", text)
	}
}

// TestDeployTool_GitPush_NoFutureBuild_NeverRecordsDanglingAttempt pins the
// fix for the observed-live bug: a push to a remote with no
// BuildIntegration wired (nothing rebuilds the target) used to unconditionally record an in-flight workflow.DeployAttempt (no
// SucceededAt, no Error, no FailureClass) under deploys.<pushSource> before
// even knowing whether anything would ever resolve it. Neither case has a
// completion mechanism — no build watch runs, no record-deploy bridge is
// offered — so the attempt sat there forever, and deployAttemptsToInfo
// (compute_envelope.go) renders any SucceededAt=="" attempt as
// Success:false: a permanent, unexplained "failed deploy" on the push
// source. A git-push that no build follows is delivery, not a deploy of
// that service, so it must not appear in Deploys at all for these two
// cases. The genuine async path (BuildIntegration=webhook/actions, a real
// build watch that can resolve or hand off to record-deploy) keeps
// recording the in-flight placeholder — see the sibling
// TestDeployTool_GitPush_WebhookIntegration_StillRecordsInFlightAttempt.
func TestDeployTool_GitPush_NoFutureBuild_NeverRecordsDanglingAttempt(t *testing.T) {
	tests := []struct {
		name      string
		remoteURL string
		setup     func(t *testing.T)
	}{
		{
			name:      "no build integration wired on a user remote",
			remoteURL: "https://github.com/example/repo",
			setup:     func(t *testing.T) { t.Helper() },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stateDir := t.TempDir()
			setupAdoptedService(t, stateDir, "appdev", "")
			markGitPushConfigured(t, stateDir, "appdev")
			tt.setup(t)

			ws := workflow.NewWorkSession("proj-1", string(workflow.EnvContainer), "ship it", []string{"appdev"})
			if err := workflow.SaveWorkSession(stateDir, ws); err != nil {
				t.Fatalf("SaveWorkSession: %v", err)
			}
			t.Cleanup(func() { _ = workflow.DeleteWorkSession(stateDir, os.Getpid()) })

			mock := platform.NewMock()
			ssh := &stubSSHWithCommands{
				committedOutput: []byte("1"),
				tokenOutput:     []byte("1"),
				pushOutput:      []byte("ok"),
			}
			authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1", Email: "t@t.com", FullName: "T"}

			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, stateDir, testDeployEngine(t), nil, DevsupSource{})

			result := callTool(t, srv, "zerops_deploy", map[string]any{
				"targetService": "appdev",
				"strategy":      "git-push",
				"remoteUrl":     tt.remoteURL,
			})
			if result.IsError {
				t.Fatalf("expected success on git-push, got error: %s", getTextContent(t, result))
			}

			loaded, err := workflow.LoadWorkSession(stateDir, os.Getpid())
			if err != nil {
				t.Fatalf("LoadWorkSession: %v", err)
			}
			if attempts := loaded.Deploys["appdev"]; len(attempts) != 0 {
				t.Errorf("Deploys[appdev] = %+v, want none: nothing will ever resolve this attempt", attempts)
			}
		})
	}
}

// TestDeployTool_GitPush_UntrackableDestination_FailureRecordsNoDanglingAttempt
// is item 5 of the judge's review: a genuine PRE-FLIGHT failure (never even
// reaches the push) for a destination nothing will ever resolve — no
// BuildIntegration wired — must not record a failed
// DeployAttempt either. GF-13 already stopped the SUCCESS side from leaving
// a permanent, unexplained placeholder there; recording the FAILURE side
// left the exact same kind of placeholder, since nothing later records a
// successful attempt to supersede it. The error is still returned to the
// agent either way — only the dangling record is skipped.
func TestDeployTool_GitPush_UntrackableDestination_FailureRecordsNoDanglingAttempt(t *testing.T) {
	tests := []struct {
		name      string
		remoteURL string
		setup     func(t *testing.T)
	}{
		{
			name:      "no build integration wired on a user remote",
			remoteURL: "https://github.com/example/repo",
			setup:     func(t *testing.T) { t.Helper() },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stateDir := t.TempDir()
			setupAdoptedService(t, stateDir, "appdev", "")
			markGitPushConfigured(t, stateDir, "appdev")
			tt.setup(t)

			ws := workflow.NewWorkSession("proj-1", string(workflow.EnvContainer), "ship it", []string{"appdev"})
			if err := workflow.SaveWorkSession(stateDir, ws); err != nil {
				t.Fatalf("SaveWorkSession: %v", err)
			}
			t.Cleanup(func() { _ = workflow.DeleteWorkSession(stateDir, os.Getpid()) })

			mock := platform.NewMock()
			// No committed code — a genuine pre-flight failure, never reaches
			// the push itself.
			ssh := &stubSSHWithCommands{committedOutput: []byte("0")}
			authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, stateDir, testDeployEngine(t), nil, DevsupSource{})

			result := callTool(t, srv, "zerops_deploy", map[string]any{
				"targetService": "appdev",
				"strategy":      "git-push",
				"remoteUrl":     tt.remoteURL,
			})
			if !result.IsError {
				t.Fatalf("expected an error result on the untrackable destination's own pre-flight failure, got success")
			}

			loaded, err := workflow.LoadWorkSession(stateDir, os.Getpid())
			if err != nil {
				t.Fatalf("LoadWorkSession: %v", err)
			}
			if attempts := loaded.Deploys["appdev"]; len(attempts) != 0 {
				t.Errorf("Deploys[appdev] = %+v, want none: nothing will ever resolve this attempt either", attempts)
			}
		})
	}
}

// TestDeployTool_GitPush_TrackableDestination_FailureStillRecordsAttempt is
// the regression guard for the fix above: a destination with a wired
// BuildIntegration (something COULD resolve a later success) still records
// a genuine failure as before — the FailureClass-carrying terminal state
// GF-13 always meant for a real push failure.
func TestDeployTool_GitPush_TrackableDestination_FailureStillRecordsAttempt(t *testing.T) {
	stateDir := t.TempDir()
	setupAdoptedService(t, stateDir, "appdev", "")
	markGitPushConfigured(t, stateDir, "appdev")
	if err := workflow.UpdateServiceMeta(stateDir, "appdev", func(m *workflow.ServiceMeta) error {
		m.BuildIntegration = topology.BuildIntegrationWebhook
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	ws := workflow.NewWorkSession("proj-1", string(workflow.EnvContainer), "ship it", []string{"appdev"})
	if err := workflow.SaveWorkSession(stateDir, ws); err != nil {
		t.Fatalf("SaveWorkSession: %v", err)
	}
	t.Cleanup(func() { _ = workflow.DeleteWorkSession(stateDir, os.Getpid()) })

	mock := platform.NewMock()
	ssh := &stubSSHWithCommands{committedOutput: []byte("0")}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, stateDir, testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"targetService": "appdev",
		"strategy":      "git-push",
		"remoteUrl":     "https://github.com/example/repo",
	})
	if !result.IsError {
		t.Fatal("expected an error result")
	}

	loaded, err := workflow.LoadWorkSession(stateDir, os.Getpid())
	if err != nil {
		t.Fatalf("LoadWorkSession: %v", err)
	}
	attempts := loaded.Deploys["appdev"]
	if len(attempts) != 1 || attempts[0].Error == "" || attempts[0].FailureClass == "" {
		t.Errorf("Deploys[appdev] = %+v, want one failed attempt with Error+FailureClass", attempts)
	}
}

// TestDeployTool_GitPush_WebhookIntegration_StillRecordsInFlightAttempt pins
// that the genuine async path is unchanged by the fix above: when the target
// has a ZCP-managed BuildIntegration wired, a successful push still records
// an in-flight DeployAttempt (no SucceededAt) — the build watch (or, on
// timeout/compaction, the manual record-deploy bridge) is what can complete
// it later.
func TestDeployTool_GitPush_WebhookIntegration_StillRecordsInFlightAttempt(t *testing.T) {
	stateDir := t.TempDir()
	setupAdoptedService(t, stateDir, "appdev", "")
	markGitPushConfigured(t, stateDir, "appdev")
	meta, err := workflow.ReadServiceMeta(stateDir, "appdev")
	if err != nil || meta == nil {
		t.Fatalf("ReadServiceMeta: %v", err)
	}
	meta.BuildIntegration = topology.BuildIntegrationWebhook
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}

	ws := workflow.NewWorkSession("proj-1", string(workflow.EnvContainer), "ship it", []string{"appdev"})
	if err := workflow.SaveWorkSession(stateDir, ws); err != nil {
		t.Fatalf("SaveWorkSession: %v", err)
	}
	t.Cleanup(func() { _ = workflow.DeleteWorkSession(stateDir, os.Getpid()) })

	// No matching service in the mock: the build-watch lookup fails and
	// finishGitPushWithBuildWatch degrades to the manual bridge — the point
	// here is only whether the pre-watch in-flight placeholder was recorded.
	mock := platform.NewMock()
	ssh := &stubSSHWithCommands{
		committedOutput: []byte("1"),
		tokenOutput:     []byte("1"),
		pushOutput:      []byte("ok"),
	}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1", Email: "t@t.com", FullName: "T"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, stateDir, testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"targetService": "appdev",
		"strategy":      "git-push",
		"remoteUrl":     "https://github.com/example/repo",
	})
	if result.IsError {
		t.Fatalf("expected success on git-push, got error: %s", getTextContent(t, result))
	}

	loaded, err := workflow.LoadWorkSession(stateDir, os.Getpid())
	if err != nil {
		t.Fatalf("LoadWorkSession: %v", err)
	}
	attempts := loaded.Deploys["appdev"]
	if len(attempts) != 1 {
		t.Fatalf("Deploys[appdev] = %+v, want exactly 1 in-flight attempt", attempts)
	}
	if attempts[0].SucceededAt != "" {
		t.Errorf("in-flight attempt should have no SucceededAt yet, got %+v", attempts[0])
	}
}

// TestDeployTool_GitPush_NoCommittedCode_Refuses pins the committed-code
// guard in handleGitPush: git-push requires an actual commit at workingDir
// so the push has something to transmit. If the working dir isn't a git
// repo, or the repo has no commits, the tool refuses up front instead of
// silently auto-committing (which used to hide bugs) or pushing an empty
// state.
func TestDeployTool_GitPush_NoCommittedCode_Refuses(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	// Any adopted service — deploy-state no longer matters for the git-push
	// precondition (FirstDeployedAt is dropped; see plan phase A.3).
	setupAdoptedService(t, stateDir, "appdev", "")
	markGitPushConfigured(t, stateDir, "appdev")

	mock := platform.NewMock()
	// Committed-code pre-flight returns "0" — no commits on container.
	ssh := &stubSSHWithCommands{committedOutput: []byte("0"), tokenOutput: []byte("1"), pushOutput: []byte("ok")}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, stateDir, testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"targetService": "appdev",
		"strategy":      "git-push",
		"remoteUrl":     "https://github.com/example/repo",
	})
	if !result.IsError {
		t.Fatalf("expected error for git-push without committed code, got:\n%s", getTextContent(t, result))
	}
	text := getTextContent(t, result)
	for _, needle := range []string{"committed code", "commit"} {
		if !strings.Contains(text, needle) {
			t.Errorf("response missing %q. Got:\n%s", needle, text)
		}
	}
	// No downstream calls should have happened — guard runs first.
	if ssh.tokenCalls != 0 {
		t.Errorf("GIT_TOKEN check fired despite committed-code guard refusing (%d calls)", ssh.tokenCalls)
	}
	if ssh.pushCalls != 0 {
		t.Errorf("push fired despite committed-code guard refusing (%d calls)", ssh.pushCalls)
	}
}

// TestDeployTool_GitPush_AdoptedNeverDeployed_Proceeds locks in the
// FirstDeployedAt decoupling: a service adopted by ZCP but never deployed
// through a ZCP verify cycle (legacy state or fresh adopt) must still be
// able to git-push as long as the container has committed code. The old
// gate (meta.IsDeployed) blocked this class of users — most visibly
// during export of an already-running service whose meta ZCP never stamped.
func TestDeployTool_GitPush_AdoptedNeverDeployed_Proceeds(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	// Adopted, no FirstDeployedAt. Under the old gate this would fail;
	// under the new model the gate looks at the repo, not the meta —
	// FirstDeployedAt stays empty, but markGitPushConfigured stamps the
	// post-setup GitPushState so the deploy-decomp P4 R-state pre-flight
	// passes (the test's assertion is push proceeds despite empty
	// FirstDeployedAt, which the helper preserves).
	setupAdoptedService(t, stateDir, "appdev", "")
	markGitPushConfigured(t, stateDir, "appdev")

	mock := platform.NewMock()
	ssh := &stubSSHWithCommands{
		committedOutput: []byte("1"), // repo has commits
		tokenOutput:     []byte("1"), // GIT_TOKEN present
		pushOutput:      []byte("ok"),
	}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1", Email: "t@t.com", FullName: "Test"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, stateDir, testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"targetService": "appdev",
		"strategy":      "git-push",
		"remoteUrl":     "https://github.com/example/repo",
	})
	if result.IsError {
		t.Fatalf("expected success for adopted-never-deployed + committed code, got:\n%s", getTextContent(t, result))
	}
	if ssh.committedCalls != 1 {
		t.Errorf("committed-code pre-flight must run exactly once, got %d calls", ssh.committedCalls)
	}
	if ssh.tokenCalls != 1 {
		t.Errorf("GIT_TOKEN pre-flight must run after committed-code check, got %d calls", ssh.tokenCalls)
	}
	if ssh.pushCalls != 1 {
		t.Errorf("push must fire after both pre-flights pass, got %d calls", ssh.pushCalls)
	}
}

func TestDeployTool_AdoptionGate_EmptyStateDir_Skips(t *testing.T) {
	t.Parallel()

	// Empty stateDir = no check, allows deploy (backward compat).
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "app"}}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{ID: "av-1", ProjectID: "proj-1", ServiceStackID: "svc-1", Status: statusActive, Sequence: 1},
		})
	ssh := &stubSSH{output: []byte("ok")}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, "", testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"targetService": "app",
	})

	if result.IsError {
		t.Errorf("expected success with empty stateDir, got error: %s", getTextContent(t, result))
	}
}

func TestDeployTool_AdoptionGate_NoServicesDir_Skips(t *testing.T) {
	t.Parallel()

	// stateDir exists but has no services/ subdirectory (no bootstrap ever ran).
	// Gate should not activate — allows deploy for fresh projects.
	stateDir := t.TempDir()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "app"}}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{ID: "av-1", ProjectID: "proj-1", ServiceStackID: "svc-1", Status: statusActive, Sequence: 1},
		})
	ssh := &stubSSH{output: []byte("ok")}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, stateDir, testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"targetService": "app",
	})

	if result.IsError {
		t.Errorf("expected success with no services dir, got error: %s", getTextContent(t, result))
	}
}

func TestDeployTool_PreFlight_BlocksWithoutZeropsYaml(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stateDir := dir

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "app"}})
	ssh := &stubSSH{output: []byte("ok")}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}

	// Write ServiceMeta so pre-flight activates, but no zerops.yaml.
	meta := &workflow.ServiceMeta{
		Hostname:       "app",
		Mode:           "simple",
		BootstrappedAt: "2026-01-01T00:00:00Z",
	}
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}

	eng := workflow.NewEngine(dir, workflow.EnvContainer, nil)

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	// Container env: the missing-yaml BLOCK is container-mount behavior.
	// In local env the SSH-source pre-flight DEFERS to deploy time
	// (TestDeployPreFlight_LocalEnv_SSHSource_DefersToDeployTime).
	RegisterDeploySSH(srv, mock, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{InContainer: true}, stateDir, eng, nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy", map[string]any{
		"targetService": "app",
	})

	// Pre-flight blocks (not IsError — returns structured result).
	text := getTextContent(t, result)
	if !strings.Contains(text, "zerops_yml_exists") && !strings.Contains(text, "zerops.yaml") {
		t.Errorf("expected pre-flight to mention zerops.yaml, got: %s", text)
	}
}

// non-parallel: the publisher finds the status file through the process environment.
// witness: internal/tools/mate_preview.go | return slices.Contains(targets, stage.Part) → return !slices.Contains(targets, stage.Part)
func TestDeploySSH_RBPreviewDeploy_StatusNamesWhatTheStageRuns(t *testing.T) {
	for _, tc := range []struct{ name, process, want string }{
		{"deployed", platform.ProcessStatusFinished, "version"},
		{"failed", platform.ProcessStatusFailed, "prior"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "status.json")
			t.Setenv(mate.EnvStatusFile, path)
			stateDir := t.TempDir()
			if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{Hostname: "apidev", HQ: &workflow.HQRepoRef{AppID: "app", Repo: "code"},
				Stages: []topology.StageRef{{Hostname: "apistage"}}}); err != nil {
				t.Fatal(err)
			}
			stage := platform.ServiceStack{ID: "stage", Name: "apistage", Status: platform.ServiceStatusActive,
				ActiveAppVersion: &platform.ActiveAppVersionDigest{ID: tc.want}}
			mock := platform.NewMock().WithServices([]platform.ServiceStack{stage}).
				WithServiceAppVersions("stage", []platform.AppVersionEvent{{ID: "version", ServiceStackID: "stage", Status: platform.BuildStatusDeployFailed, Source: "GIT", Sequence: 2}}).
				WithAppVersionZeropsYaml("version", "run:\n  start: npm start\n").
				WithRedeployAppVersionProcess(&platform.Process{ID: "process", Status: platform.ProcessStatusPending, ActionName: "stack.deploy"}).
				WithProcess(&platform.Process{ID: "process", Status: tc.process, ActionName: "stack.deploy"})
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterDeploySSH(srv, mock, okHTTP, "project", &countingSSH{}, &auth.Info{Key: func() string { return "t" }}, nil,
				runtime.Info{MateEnabled: true}, stateDir, testDeployEngine(t), nil, DevsupSource{})
			callTool(t, srv, "zerops_deploy", map[string]any{"targetService": "apistage", "appVersion": "latest", "setup": "api"})
			if len(mock.CapturedRedeployAppVersion) != 1 {
				t.Fatalf("the deploy was submitted %d times", len(mock.CapturedRedeployAppVersion))
			}
			status, err := mate.ReadStatus(path)
			if want := []mate.PreviewStage{{Repo: "code", Part: "apistage", AppVersionID: &tc.want}}; err != nil || status.Preview == nil || !reflect.DeepEqual(*status.Preview, want) {
				t.Fatalf("after the deploy the status file holds %+v (%v), want %s", status.Preview, err, previewSetText(want))
			}
		})
	}
}
