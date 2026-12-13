package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

var errExpected = errors.New("simulated SSH failure")

// routedSSH dispatches commands by substring match. Each entry's value
// is returned as stdout when its key is found in the command. Use
// `errs` for failure injection. Order matters — the first matching
// substring wins, so register more-specific keys first.
type routedSSH struct {
	responses map[string]string
	errs      map[string]error
}

func (s *routedSSH) ExecSSH(_ context.Context, _ string, command string) ([]byte, error) {
	for k, e := range s.errs {
		if strings.Contains(command, k) {
			return nil, e
		}
	}
	for k, v := range s.responses {
		if strings.Contains(command, k) {
			return []byte(v), nil
		}
	}
	return nil, nil
}

func (s *routedSSH) ExecSSHStdin(ctx context.Context, hostname, command string, _ []byte) ([]byte, error) {
	return s.ExecSSH(ctx, hostname, command)
}

func (s *routedSSH) ExecSSHBackground(_ context.Context, _, _ string, _ time.Duration) ([]byte, error) {
	return nil, nil
}

const exportTestZeropsYAML = `zerops:
  - setup: appdev
    build:
      base: php@8.4
      buildCommands:
        - composer install
      deployFiles: ["./"]
    run:
      base: php-apache@8.4
      envVariables:
        APP_ENV: dev
        DB_HOST: ${db_hostname}
`

func newExportMock(svcs []platform.ServiceStack, projectEnvs []platform.ProjectEnvVar) *platform.Mock {
	m := platform.NewMock().
		WithProject(&platform.Project{ID: "proj1", Name: "demo", Status: "ACTIVE"}).
		WithServices(svcs).
		WithProjectEnv(projectEnvs)
	return m
}

func runtimeService(hostname, typeVersion string, subdomain bool) platform.ServiceStack {
	return platform.ServiceStack{
		ID:   "svc-" + hostname,
		Name: hostname,
		ServiceStackTypeInfo: platform.ServiceTypeInfo{
			ServiceStackTypeVersionName:  typeVersion,
			ServiceStackTypeCategoryName: "USER",
		},
		Status:          platform.ReadServiceStatus("ACTIVE"),
		Mode:            "NON_HA",
		SubdomainAccess: subdomain,
	}
}

// managedService returns a fixed db@postgresql@16 stub. Every export
// test today uses the same managed dep shape; parametrize when a second
// shape is needed.
func managedService() platform.ServiceStack {
	return platform.ServiceStack{
		ID:   "svc-db",
		Name: "db",
		ServiceStackTypeInfo: platform.ServiceTypeInfo{
			ServiceStackTypeVersionName:  "postgresql@16",
			ServiceStackTypeCategoryName: "DB", // any non-USER category surfaces as infrastructure
		},
		Status: platform.ReadServiceStatus("ACTIVE"),
		Mode:   "NON_HA",
	}
}

// writeBootstrappedMeta seeds a ServiceMeta into stateDir for tests
// that exercise the export handler's meta-required code paths. The
// hostname is fixed to "appdev" — the export handler always reads the
// per-hostname meta keyed by the inbound TargetService, and the
// fixture suite only ever exercises that single hostname. Callers
// vary the topology.Mode + GitPushState dimensions instead.
func writeBootstrappedMeta(t *testing.T, dir string, mode topology.Mode, gitPushState topology.GitPushState) {
	t.Helper()
	meta := &workflow.ServiceMeta{
		Hostname:                 "appdev",
		Mode:                     mode,
		BootstrapSession:         "test-session",
		BootstrappedAt:           time.Now().UTC().Format(time.RFC3339),
		FirstDeployedAt:          time.Now().UTC().Format(time.RFC3339),
		CloseDeployMode:          topology.CloseModeManual,
		CloseDeployModeConfirmed: true,
		GitPushState:             gitPushState,
	}
	if err := workflow.WriteServiceMeta(dir, meta); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
}

func decodeExportJSON(t *testing.T, result *mcp.CallToolResult) map[string]any {
	t.Helper()
	text := getTextContent(t, result)
	var doc map[string]any
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatalf("decode export response: %v\nbody=%s", err, text)
	}
	return doc
}

// TestHandleExport_NoTargetService_ReturnsScopePrompt covers Phase A.1:
// agent calls with no targetService and receives the runtime list.
func TestHandleExport_NoTargetService_ReturnsScopePrompt(t *testing.T) {
	t.Parallel()
	mock := newExportMock([]platform.ServiceStack{
		runtimeService("appdev", "php-apache@8.4", false),
		runtimeService("workerdev", "nodejs@22", false),
		managedService(),
	}, nil)

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, mock, nil, "proj1", nil, nil, nil, t.TempDir(), "", nil, nil, runtime.Info{InContainer: true}, "")

	result := callTool(t, srv, "zerops_workflow", map[string]any{"workflow": "export"})
	if result.IsError {
		t.Fatalf("scope prompt should not error, got: %s", getTextContent(t, result))
	}

	body := decodeExportJSON(t, result)
	if body["status"] != "scope-prompt" {
		t.Errorf("expected status=scope-prompt, got %v", body["status"])
	}
	runtimes, _ := body["runtimes"].([]any)
	if len(runtimes) != 2 {
		t.Errorf("expected 2 runtime hostnames, got %v", runtimes)
	}
	for _, want := range []string{"appdev", "workerdev"} {
		found := false
		for _, r := range runtimes {
			if r == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("scope prompt missing runtime %q in %v", want, runtimes)
		}
	}
}

// TestHandleExport_SimpleMode_SkipsVariantPrompt verifies the
// single-half source-mode path: ModeSimple does not solicit a variant
// since there is no pair half to choose between. The handler proceeds
// straight to Phase A's SSH probe.
func TestHandleExport_SimpleMode_SkipsVariantPrompt(t *testing.T) {
	t.Parallel()
	mock := newExportMock(
		[]platform.ServiceStack{runtimeService("appdev", "nodejs@22", false)},
		[]platform.ProjectEnvVar{{Key: "LOG_LEVEL", Content: "info"}},
	)

	dir := t.TempDir()
	writeBootstrappedMeta(t, dir, topology.ModeSimple, topology.GitPushConfigured)

	ssh := &routedSSH{responses: map[string]string{
		"cat /var/www/zerops.yaml": exportTestZeropsYAML,
		"git remote get-url":       "https://github.com/example/simple.git",
	}}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, mock, nil, "proj1", nil, nil, nil, dir, "", nil, ssh, runtime.Info{InContainer: true}, "")

	result := callTool(t, srv, "zerops_workflow", map[string]any{
		"workflow":      "export",
		"targetService": "appdev",
	})
	if result.IsError {
		t.Fatalf("simple-mode export should not error, got: %s", getTextContent(t, result))
	}

	body := decodeExportJSON(t, result)
	if body["status"] == "variant-prompt" {
		t.Errorf("ModeSimple should skip variant prompt, got status=%v", body["status"])
	}
	if body["status"] != "classify-prompt" {
		t.Errorf("expected classify-prompt for ModeSimple with envs present, got %v", body["status"])
	}
}

// TestHandleExport_MissingZeropsYaml_ChainsToScaffold pins Q5:
// empty /var/www/zerops.yaml routes the agent to scaffold-zerops-yaml.
func TestHandleExport_MissingZeropsYaml_ChainsToScaffold(t *testing.T) {
	t.Parallel()
	mock := newExportMock([]platform.ServiceStack{runtimeService("appdev", "php-apache@8.4", false)}, nil)

	dir := t.TempDir()
	writeBootstrappedMeta(t, dir, topology.ModeStandard, topology.GitPushUnconfigured)

	ssh := &routedSSH{responses: map[string]string{
		"cat /var/www/zerops.yaml": "", // empty body
	}}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, mock, nil, "proj1", nil, nil, nil, dir, "", nil, ssh, runtime.Info{InContainer: true}, "")

	result := callTool(t, srv, "zerops_workflow", map[string]any{
		"workflow":      "export",
		"targetService": "appdev",
		"variant":       "dev",
	})
	if result.IsError {
		t.Fatalf("scaffold chain should not error, got: %s", getTextContent(t, result))
	}

	body := decodeExportJSON(t, result)
	if body["status"] != "scaffold-required" {
		t.Errorf("expected status=scaffold-required, got %v", body["status"])
	}
}

// TestHandleExport_MissingGitRemote_ChainsToGitPushSetup pins the
// no-remote branch — handler chains to git-push-setup before BuildBundle
// runs (avoids a pointless empty-remote composition error).
func TestHandleExport_MissingGitRemote_ChainsToGitPushSetup(t *testing.T) {
	t.Parallel()
	mock := newExportMock([]platform.ServiceStack{runtimeService("appdev", "php-apache@8.4", false)}, nil)

	dir := t.TempDir()
	writeBootstrappedMeta(t, dir, topology.ModeStandard, topology.GitPushUnconfigured)

	ssh := &routedSSH{responses: map[string]string{
		"cat /var/www/zerops.yaml": exportTestZeropsYAML,
		"git remote get-url":       "", // no remote
	}}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, mock, nil, "proj1", nil, nil, nil, dir, "", nil, ssh, runtime.Info{InContainer: true}, "")

	result := callTool(t, srv, "zerops_workflow", map[string]any{
		"workflow":      "export",
		"targetService": "appdev",
		"variant":       "dev",
	})
	if result.IsError {
		t.Fatalf("missing-remote chain should not error, got: %s", getTextContent(t, result))
	}

	body := decodeExportJSON(t, result)
	if body["status"] != "git-push-setup-required" {
		t.Errorf("expected status=git-push-setup-required, got %v", body["status"])
	}
	steps, _ := body["nextSteps"].([]any)
	if len(steps) == 0 {
		t.Error("expected nextSteps with git-push-setup pointer")
	}
}

// TestHandleExport_ClassifyPrompt covers Phase B.2: project envs
// present + EnvClassifications empty → preview + classify-prompt.
func TestHandleExport_ClassifyPrompt(t *testing.T) {
	t.Parallel()
	mock := newExportMock(
		[]platform.ServiceStack{runtimeService("appdev", "php-apache@8.4", false)},
		[]platform.ProjectEnvVar{
			{Key: "APP_KEY", Content: "old-key"},
			{Key: "DB_HOST", Content: "${db_hostname}"},
		},
	)

	dir := t.TempDir()
	writeBootstrappedMeta(t, dir, topology.ModeStandard, topology.GitPushConfigured)

	ssh := &routedSSH{responses: map[string]string{
		"cat /var/www/zerops.yaml": exportTestZeropsYAML,
		"git remote get-url":       "https://github.com/example/demo.git",
	}}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, mock, nil, "proj1", nil, nil, nil, dir, "", nil, ssh, runtime.Info{InContainer: true}, "")

	result := callTool(t, srv, "zerops_workflow", map[string]any{
		"workflow":      "export",
		"targetService": "appdev",
		"variant":       "dev",
	})
	if result.IsError {
		t.Fatalf("classify prompt should not error, got: %s", getTextContent(t, result))
	}

	body := decodeExportJSON(t, result)
	if body["status"] != "classify-prompt" {
		t.Errorf("expected status=classify-prompt, got %v", body["status"])
	}
	rows, _ := body["envClassificationTable"].([]any)
	if len(rows) != 2 {
		t.Fatalf("expected 2 env classification rows, got %d", len(rows))
	}
	preview, _ := body["preview"].(map[string]any)
	if preview["importYaml"] == "" {
		t.Error("preview.importYaml should be populated")
	}
}

// TestHandleExport_ClassifyPromptCarriesSuggestedBucket pins Phase 2 of
// plans/archive/env-discover-three-changes-2026-05-20.md on the export side:
// every classify-prompt row carries server-computed suggestedBucket +
// rationale, derived from the env key NAME alone. ZCP_API_KEY hits the
// IsClassifyInfrastructure override; APP_KEY hits credentialPattern;
// LOG_LEVEL falls through to plain-config. Defense-in-depth assert that
// no raw env value appears in the response.
func TestHandleExport_ClassifyPromptCarriesSuggestedBucket(t *testing.T) {
	t.Parallel()
	mock := newExportMock(
		[]platform.ServiceStack{runtimeService("appdev", "php-apache@8.4", false)},
		[]platform.ProjectEnvVar{
			{Key: "APP_KEY", Content: "framework-key", Type: platform.ProjectEnvUser},
			{Key: "LOG_LEVEL", Content: "info", Type: platform.ProjectEnvUser},
			{Key: "ZCP_API_KEY", Content: "control-plane-token", Type: platform.ProjectEnvUser},
		},
	)
	dir := t.TempDir()
	writeBootstrappedMeta(t, dir, topology.ModeStandard, topology.GitPushConfigured)
	ssh := &routedSSH{responses: map[string]string{
		"cat /var/www/zerops.yaml": exportTestZeropsYAML,
		"git remote get-url":       "https://github.com/example/demo.git",
	}}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, mock, nil, "proj1", nil, nil, nil, dir, "", nil, ssh, runtime.Info{InContainer: true}, "")

	result := callTool(t, srv, "zerops_workflow", map[string]any{
		"workflow":      "export",
		"targetService": "appdev",
		"variant":       "dev",
	})
	if result.IsError {
		t.Fatalf("classify-prompt should not error: %s", getTextContent(t, result))
	}
	text := getTextContent(t, result)
	for _, raw := range []string{"framework-key", "control-plane-token"} {
		if strings.Contains(text, raw) {
			t.Errorf("response leaked raw env value %q", raw)
		}
	}

	body := decodeExportJSON(t, result)
	rows, _ := body["envClassificationTable"].([]any)
	if len(rows) != 3 {
		t.Fatalf("expected 3 rows, got %d (%+v)", len(rows), rows)
	}
	wantBias := map[string]string{
		"APP_KEY":     "auto-secret",
		"LOG_LEVEL":   "plain-config",
		"ZCP_API_KEY": "infrastructure",
	}
	for _, r := range rows {
		row, _ := r.(map[string]any)
		key, _ := row["key"].(string)
		if got, want := row["suggestedBucket"], wantBias[key]; got != want {
			t.Errorf("row %q: suggestedBucket = %v, want %v", key, got, want)
		}
		if r, _ := row["rationale"].(string); r == "" {
			t.Errorf("row %q: rationale must be populated", key)
		}
		if _, hasValue := row["value"]; hasValue {
			t.Errorf("row %q: must not carry raw value field", key)
		}
	}
}

// TestHandleExport_SystemEnvsDroppedFromClassifyPrompt pins the codex-
// identified regression risk that drove the readProjectEnvs typing
// fix in Phase 2 of plans/archive/env-discover-three-changes-2026-05-20.md:
// project envs of Type=SYSTEM must be filtered out before the classify-
// prompt response is built. Earlier readProjectEnvs dropped Type at the
// boundary; envclass would then default to USER → SYSTEM envs would
// surface in the row table awaiting an agent classification they should
// never be subjected to. The probe now preserves SDK Type so envclass
// Rule 2 (Type=SYSTEM → Drop) takes effect end-to-end.
func TestHandleExport_SystemEnvsDroppedFromClassifyPrompt(t *testing.T) {
	t.Parallel()
	mock := newExportMock(
		[]platform.ServiceStack{runtimeService("appdev", "php-apache@8.4", false)},
		[]platform.ProjectEnvVar{
			{Key: "APP_KEY", Content: "framework-key", Type: platform.ProjectEnvUser},
			{Key: "zeropsSubdomainHost", Content: "abc.zerops.app", Type: platform.ProjectEnvSystem},
			{Key: "envIsolation", Content: "project", Type: platform.ProjectEnvSystem, Editable: true},
			{Key: "staticCdnUrl", Content: "https://static.cdn", Type: platform.ProjectEnvSystem},
			{Key: "DB_HOST", Content: "${db_hostname}", Type: platform.ProjectEnvUser},
		},
	)
	dir := t.TempDir()
	writeBootstrappedMeta(t, dir, topology.ModeStandard, topology.GitPushConfigured)
	ssh := &routedSSH{responses: map[string]string{
		"cat /var/www/zerops.yaml": exportTestZeropsYAML,
		"git remote get-url":       "https://github.com/example/demo.git",
	}}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, mock, nil, "proj1", nil, nil, nil, dir, "", nil, ssh, runtime.Info{InContainer: true}, "")

	result := callTool(t, srv, "zerops_workflow", map[string]any{
		"workflow":      "export",
		"targetService": "appdev",
		"variant":       "dev",
	})
	if result.IsError {
		t.Fatalf("classify-prompt should not error: %s", getTextContent(t, result))
	}
	body := decodeExportJSON(t, result)
	rows, _ := body["envClassificationTable"].([]any)
	if len(rows) != 2 {
		t.Fatalf("expected 2 USER rows (APP_KEY + DB_HOST), got %d", len(rows))
	}
	keysSeen := map[string]bool{}
	for _, r := range rows {
		row, _ := r.(map[string]any)
		if key, _ := row["key"].(string); key != "" {
			keysSeen[key] = true
		}
	}
	for _, banned := range []string{"zeropsSubdomainHost", "envIsolation", "staticCdnUrl"} {
		if keysSeen[banned] {
			t.Errorf("SYSTEM env %q must not appear in classify-prompt rows", banned)
		}
	}
	if !keysSeen["APP_KEY"] || !keysSeen["DB_HOST"] {
		t.Errorf("USER-scope keys missing from classify-prompt: %+v", keysSeen)
	}
}

// TestHandleExport_GitPushUnconfigured_ChainsAfterClassify confirms the
// chain fires AFTER classifications are accepted (so the agent has
// already seen the preview / chosen buckets) when meta.GitPushState
// has not been provisioned.
// TestHandleExport_GitPushUnconfigured_DeliversComposeReady: when the bundle
// validates clean but git-push is NOT configured, export DELIVERS the bundle as
// compose-ready (R5/R7) rather than blocking at git-push-setup-required. The
// validated importYaml + zeropsYaml are handed back; git-push is offered as an
// optional follow-on in nextSteps.
func TestHandleExport_GitPushUnconfigured_DeliversComposeReady(t *testing.T) {
	t.Parallel()
	mock := newExportMock(
		[]platform.ServiceStack{runtimeService("appdev", "php-apache@8.4", false)},
		[]platform.ProjectEnvVar{{Key: "LOG_LEVEL", Content: "info"}},
	)

	dir := t.TempDir()
	writeBootstrappedMeta(t, dir, topology.ModeStandard, topology.GitPushUnconfigured)

	ssh := &routedSSH{responses: map[string]string{
		"cat /var/www/zerops.yaml": exportTestZeropsYAML,
		"git remote get-url":       "https://github.com/example/demo.git",
	}}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, mock, nil, "proj1", nil, nil, nil, dir, "", nil, ssh, runtime.Info{InContainer: true}, "")

	result := callTool(t, srv, "zerops_workflow", map[string]any{
		"workflow":           "export",
		"targetService":      "appdev",
		"variant":            "dev",
		"envClassifications": map[string]any{"LOG_LEVEL": "plain-config"},
	})
	if result.IsError {
		t.Fatalf("compose-ready terminal should not error, got: %s", getTextContent(t, result))
	}

	body := decodeExportJSON(t, result)
	if body["status"] != "compose-ready" {
		t.Errorf("expected status=compose-ready (deliverable decoupled from git-push), got %v", body["status"])
	}
	bundle, _ := body["bundle"].(map[string]any)
	if bundle == nil || bundle["importYaml"] == "" {
		t.Error("compose-ready must deliver the bundle (importYaml + zeropsYaml)")
	}
}

// TestHandleExport_PublishReady covers the happy path: variant resolved,
// classifications accepted, GitPushState=configured → publish-ready
// response with bundle + write/commit/push instructions.
func TestHandleExport_PublishReady(t *testing.T) {
	t.Parallel()
	mock := newExportMock(
		[]platform.ServiceStack{
			runtimeService("appdev", "php-apache@8.4", true), // subdomain enabled
			managedService(),
		},
		[]platform.ProjectEnvVar{
			{Key: "APP_KEY", Content: "old-key"},
			{Key: "DB_HOST", Content: "${db_hostname}"},
			{Key: "LOG_LEVEL", Content: "info"},
		},
	)

	dir := t.TempDir()
	writeBootstrappedMeta(t, dir, topology.ModeStandard, topology.GitPushConfigured)

	ssh := &routedSSH{responses: map[string]string{
		"cat /var/www/zerops.yaml": exportTestZeropsYAML,
		"git remote get-url":       "https://github.com/example/demo.git",
	}}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, mock, nil, "proj1", nil, nil, nil, dir, "", nil, ssh, runtime.Info{InContainer: true}, "")

	result := callTool(t, srv, "zerops_workflow", map[string]any{
		"workflow":      "export",
		"targetService": "appdev",
		"variant":       "dev",
		"envClassifications": map[string]any{
			"APP_KEY":   "auto-secret",
			"DB_HOST":   "infrastructure",
			"LOG_LEVEL": "plain-config",
		},
	})
	if result.IsError {
		t.Fatalf("publish-ready should not error, got: %s", getTextContent(t, result))
	}

	body := decodeExportJSON(t, result)
	if body["status"] != "publish-ready" {
		t.Errorf("expected status=publish-ready, got %v", body["status"])
	}
	if body["targetService"] != "appdev" {
		t.Errorf("targetService = %v, want appdev", body["targetService"])
	}
	bundle, _ := body["bundle"].(map[string]any)
	if bundle == nil {
		t.Fatal("bundle should be present")
	}
	importYaml, _ := bundle["importYaml"].(string)
	if !strings.Contains(importYaml, "buildFromGit") {
		t.Errorf("importYaml missing buildFromGit, got: %s", importYaml)
	}
	if !strings.Contains(importYaml, "<@generateRandomString") {
		t.Errorf("importYaml missing auto-secret directive, got: %s", importYaml)
	}
	steps, _ := body["nextSteps"].([]any)
	if len(steps) < 3 {
		t.Errorf("expected at least 3 next steps (write yaml, commit, deploy), got %d", len(steps))
	}
	// Ensure the deploy step is included.
	hasDeploy := false
	for _, s := range steps {
		if str, ok := s.(string); ok && strings.Contains(str, "zerops_deploy") {
			hasDeploy = true
			break
		}
	}
	if !hasDeploy {
		t.Error("publish-ready nextSteps should include zerops_deploy strategy=git-push")
	}
}

// TestHandleExport_NilSSH_Errors verifies handler rejects when SSH is
// unavailable (CLI mode without container access).
func TestHandleExport_NilSSH_Errors(t *testing.T) {
	t.Parallel()
	mock := newExportMock([]platform.ServiceStack{runtimeService("appdev", "php-apache@8.4", false)}, nil)

	dir := t.TempDir()
	writeBootstrappedMeta(t, dir, topology.ModeStandard, topology.GitPushUnconfigured)

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, mock, nil, "proj1", nil, nil, nil, dir, "", nil, nil, runtime.Info{InContainer: true}, "")

	result := callTool(t, srv, "zerops_workflow", map[string]any{
		"workflow":      "export",
		"targetService": "appdev",
		"variant":       "dev",
	})
	if !result.IsError {
		t.Fatalf("nil SSH should error, got: %s", getTextContent(t, result))
	}
	if !strings.Contains(getTextContent(t, result), "SSH access unavailable") {
		t.Errorf("expected SSH-unavailable hint, got: %s", getTextContent(t, result))
	}
}

// TestHandleExport_UnbootstrappedService_Errors verifies the meta gate.
func TestHandleExport_UnbootstrappedService_Errors(t *testing.T) {
	t.Parallel()
	mock := newExportMock([]platform.ServiceStack{runtimeService("appdev", "php-apache@8.4", false)}, nil)

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	// stateDir is empty → no ServiceMeta exists for appdev
	RegisterWorkflow(srv, mock, nil, "proj1", nil, nil, nil, t.TempDir(), "", nil, nil, runtime.Info{InContainer: true}, "")

	result := callTool(t, srv, "zerops_workflow", map[string]any{
		"workflow":      "export",
		"targetService": "appdev",
	})
	if !result.IsError {
		t.Fatalf("unbootstrapped service should error, got: %s", getTextContent(t, result))
	}
	if !strings.Contains(getTextContent(t, result), "no bootstrapped meta") {
		t.Errorf("expected no-meta hint, got: %s", getTextContent(t, result))
	}
}

// TestHandleExport_ManagedServiceTarget_Errors verifies the runtime-only
// gate: managed services cannot be export targets.
func TestHandleExport_ManagedServiceTarget_Errors(t *testing.T) {
	t.Parallel()
	mock := newExportMock([]platform.ServiceStack{managedService()}, nil)

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, mock, nil, "proj1", nil, nil, nil, t.TempDir(), "", nil, nil, runtime.Info{InContainer: true}, "")

	result := callTool(t, srv, "zerops_workflow", map[string]any{
		"workflow":      "export",
		"targetService": "db",
	})
	if !result.IsError {
		t.Fatalf("managed-service target should error, got: %s", getTextContent(t, result))
	}
	if !strings.Contains(getTextContent(t, result), "managed service") {
		t.Errorf("expected managed-service hint, got: %s", getTextContent(t, result))
	}
}

// TestHandleExport_StageHalf_ResolvesModeStage pins EXPORT-1 + the
// variant-dimension removal. A stage half is the STAGE hostname of a
// STANDARD pair (NOT a meta with Mode=ModeStage — that shape never lands
// on disk). The handler must project the mode for the CHOSEN hostname via
// meta.ModeFor(appstage)==ModeStage (not the pair's dev-half
// meta.Mode==ModeStandard), and exporting the stage hostname must PROCEED
// — there is no longer a dev/stage variant-prompt (the chosen hostname
// alone determines the half; the variant was inert ceremony).
func TestHandleExport_StageHalf_ResolvesModeStage(t *testing.T) {
	t.Parallel()
	mock := newExportMock(
		[]platform.ServiceStack{
			runtimeService("appdev", "php-apache@8.4", false),
			runtimeService("appstage", "php-apache@8.4", false),
		},
		[]platform.ProjectEnvVar{{Key: "LOG_LEVEL", Content: "info"}},
	)

	dir := t.TempDir()
	meta := &workflow.ServiceMeta{
		Hostname:                 "appdev",
		Stages:                   []topology.StageRef{{Hostname: "appstage"}},
		Mode:                     topology.ModeStandard,
		BootstrapSession:         "test-session",
		BootstrappedAt:           time.Now().UTC().Format(time.RFC3339),
		FirstDeployedAt:          time.Now().UTC().Format(time.RFC3339),
		CloseDeployMode:          topology.CloseModeManual,
		CloseDeployModeConfirmed: true,
		GitPushState:             topology.GitPushUnconfigured,
	}
	if err := workflow.WriteServiceMeta(dir, meta); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
	// EXPORT-1 sanity: the stage hostname projects ModeStage, not the
	// pair's dev-half ModeStandard.
	if got := meta.ModeFor("appstage"); got != topology.ModeStage {
		t.Fatalf("ModeFor(appstage): got %q want ModeStage", got)
	}

	ssh := &routedSSH{responses: map[string]string{
		"cat /var/www/zerops.yaml": exportTestZeropsYAML,
		"git remote get-url":       "https://github.com/example/app.git",
	}}
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, mock, nil, "proj1", nil, nil, nil, dir, "", nil, ssh, runtime.Info{InContainer: true}, "")

	result := callTool(t, srv, "zerops_workflow", map[string]any{
		"workflow":      "export",
		"targetService": "appstage",
	})
	body := decodeExportJSON(t, result)
	// The dev/stage variant-prompt was removed — a stage-half export must
	// never solicit a variant.
	if body["status"] == "variant-prompt" {
		t.Errorf("variant-prompt was removed; stage-half export must proceed, got status=%v", body["status"])
	}
}

// TestHandleExport_PartialClassifications_RePromptsClassify covers the
// Codex Phase 3 POST-WORK Amendment 3 fix: when EnvClassifications is
// non-empty but missing some project envs, the handler MUST re-prompt
// (it previously skipped the prompt for any non-empty map).
func TestHandleExport_PartialClassifications_RePromptsClassify(t *testing.T) {
	t.Parallel()
	mock := newExportMock(
		[]platform.ServiceStack{runtimeService("appdev", "php-apache@8.4", false)},
		[]platform.ProjectEnvVar{
			{Key: "APP_KEY", Content: "old"},
			{Key: "DB_HOST", Content: "${db_hostname}"},
			{Key: "LOG_LEVEL", Content: "info"},
		},
	)

	dir := t.TempDir()
	writeBootstrappedMeta(t, dir, topology.ModeStandard, topology.GitPushConfigured)

	ssh := &routedSSH{responses: map[string]string{
		"cat /var/www/zerops.yaml": exportTestZeropsYAML,
		"git remote get-url":       "https://github.com/example/demo.git",
	}}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, mock, nil, "proj1", nil, nil, nil, dir, "", nil, ssh, runtime.Info{InContainer: true}, "")

	result := callTool(t, srv, "zerops_workflow", map[string]any{
		"workflow":      "export",
		"targetService": "appdev",
		"variant":       "dev",
		"envClassifications": map[string]any{
			"APP_KEY": "auto-secret",
			// DB_HOST and LOG_LEVEL intentionally omitted
		},
	})
	if result.IsError {
		t.Fatalf("partial-classifications path should not error, got: %s", getTextContent(t, result))
	}

	body := decodeExportJSON(t, result)
	if body["status"] != "classify-prompt" {
		t.Errorf("expected status=classify-prompt for partial classifications, got %v", body["status"])
	}
}

// TestHandleExport_ExtraClassificationKeys_NoSuppress pins the policy:
// classifications keys that don't map to any project env are
// informational — they don't affect prompt suppression. Per Codex
// Phase 3 POST-WORK Amendment 6.
func TestHandleExport_ExtraClassificationKeys_NoSuppress(t *testing.T) {
	t.Parallel()
	mock := newExportMock(
		[]platform.ServiceStack{runtimeService("appdev", "php-apache@8.4", false)},
		[]platform.ProjectEnvVar{{Key: "LOG_LEVEL", Content: "info"}},
	)

	dir := t.TempDir()
	writeBootstrappedMeta(t, dir, topology.ModeStandard, topology.GitPushConfigured)

	ssh := &routedSSH{responses: map[string]string{
		"cat /var/www/zerops.yaml": exportTestZeropsYAML,
		"git remote get-url":       "https://github.com/example/demo.git",
	}}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, mock, nil, "proj1", nil, nil, nil, dir, "", nil, ssh, runtime.Info{InContainer: true}, "")

	result := callTool(t, srv, "zerops_workflow", map[string]any{
		"workflow":      "export",
		"targetService": "appdev",
		"variant":       "dev",
		"envClassifications": map[string]any{
			"LOG_LEVEL":    "plain-config",
			"GHOST_VAR":    "plain-config", // not in projectEnvs — informational
			"ANOTHER_GONE": "auto-secret",  // not in projectEnvs — informational
		},
	})
	if result.IsError {
		t.Fatalf("extra-keys map should not error, got: %s", getTextContent(t, result))
	}

	body := decodeExportJSON(t, result)
	if body["status"] != "publish-ready" {
		t.Errorf("expected publish-ready (LOG_LEVEL covered, extras ignored), got %v", body["status"])
	}
}

// TestHandleExport_SSHReadError_Propagates pins SSH error propagation.
// Per Codex Phase 3 POST-WORK Amendment 5: prior tests exercised only
// happy-path SSH responses; ExecSSH failures (network drop, container
// gone) need explicit coverage.
func TestHandleExport_SSHReadError_Propagates(t *testing.T) {
	t.Parallel()
	mock := newExportMock([]platform.ServiceStack{runtimeService("appdev", "php-apache@8.4", false)}, nil)

	dir := t.TempDir()
	writeBootstrappedMeta(t, dir, topology.ModeStandard, topology.GitPushUnconfigured)

	ssh := &routedSSH{errs: map[string]error{
		"cat /var/www/zerops.yaml": errExpected,
	}}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, mock, nil, "proj1", nil, nil, nil, dir, "", nil, ssh, runtime.Info{InContainer: true}, "")

	result := callTool(t, srv, "zerops_workflow", map[string]any{
		"workflow":      "export",
		"targetService": "appdev",
		"variant":       "dev",
	})
	if !result.IsError {
		t.Fatalf("SSH read error must propagate, got: %s", getTextContent(t, result))
	}
	if !strings.Contains(getTextContent(t, result), "Read zerops.yaml") {
		t.Errorf("expected SSH error remediation hint, got: %s", getTextContent(t, result))
	}
}

// TestHandleExport_ClassifyPromptDoesNotLeakValues pins the redaction
// invariant per plan §14.2 #2 + Codex Phase 3 POST-WORK Blocker 1.
// The classify-prompt response MUST NOT contain raw env values
// inline — neither in the rendered import.yaml nor in the per-env
// table. Live zerops.yaml is allowed (no rendered secrets).
func TestHandleExport_ClassifyPromptDoesNotLeakValues(t *testing.T) {
	t.Parallel()
	const sentinelValue = "S3CRET_SENTINEL_VALUE_DO_NOT_LEAK"
	mock := newExportMock(
		[]platform.ServiceStack{runtimeService("appdev", "php-apache@8.4", false)},
		[]platform.ProjectEnvVar{{Key: "APP_KEY", Content: sentinelValue}},
	)

	dir := t.TempDir()
	writeBootstrappedMeta(t, dir, topology.ModeStandard, topology.GitPushConfigured)

	ssh := &routedSSH{responses: map[string]string{
		"cat /var/www/zerops.yaml": exportTestZeropsYAML,
		"git remote get-url":       "https://github.com/example/demo.git",
	}}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, mock, nil, "proj1", nil, nil, nil, dir, "", nil, ssh, runtime.Info{InContainer: true}, "")

	result := callTool(t, srv, "zerops_workflow", map[string]any{
		"workflow":      "export",
		"targetService": "appdev",
		"variant":       "dev",
	})
	if result.IsError {
		t.Fatalf("classify-prompt should not error, got: %s", getTextContent(t, result))
	}

	text := getTextContent(t, result)
	if strings.Contains(text, sentinelValue) {
		t.Errorf("classify-prompt response leaked raw env value %q in body: %s", sentinelValue, text)
	}

	body := decodeExportJSON(t, result)
	if body["status"] != "classify-prompt" {
		t.Fatalf("expected status=classify-prompt, got %v", body["status"])
	}
	rows, _ := body["envClassificationTable"].([]any)
	if len(rows) != 1 {
		t.Fatalf("expected 1 row, got %d", len(rows))
	}
	row, _ := rows[0].(map[string]any)
	if _, hasValue := row["value"]; hasValue {
		t.Error("classify-prompt rows must NOT include the raw env value field")
	}
}

// TestNeedsClassifyPrompt covers the partial-classification logic
// directly. Per Codex Phase 3 POST-WORK Amendment 3: the original
// implementation treated any non-empty map as fully classified. Phase 2
// of plans/archive/env-discover-three-changes-2026-05-20.md added the envclass-
// PromptUser filter so SYSTEM envs (Type=ProjectEnvSystem, e.g.
// zeropsSubdomain*) never trip the prompt — they're auto-dropped by the
// composer and don't need the agent's judgment.
func TestNeedsClassifyPrompt(t *testing.T) {
	t.Parallel()
	envs := []platform.ProjectEnvVar{
		{Key: "APP_KEY", Content: "x", Type: platform.ProjectEnvUser},
		{Key: "DB_HOST", Content: "y", Type: platform.ProjectEnvUser},
	}
	systemEnv := []platform.ProjectEnvVar{
		{Key: "zeropsSubdomainHost", Content: "abc.zerops.app", Type: platform.ProjectEnvSystem},
	}
	tests := []struct {
		name string
		in   map[string]string
		envs []platform.ProjectEnvVar
		want bool
	}{
		{"empty input + envs → prompt", nil, envs, true},
		{"all classified → no prompt", map[string]string{"APP_KEY": "auto-secret", "DB_HOST": "infrastructure"}, envs, false},
		{"partial classified → prompt", map[string]string{"APP_KEY": "auto-secret"}, envs, true},
		{"empty envs → no prompt regardless", map[string]string{"APP_KEY": "auto-secret"}, nil, false},
		{"extra unmapped keys + all envs covered → no prompt", map[string]string{"APP_KEY": "auto-secret", "DB_HOST": "infrastructure", "GHOST": "plain-config"}, envs, false},
		{"SYSTEM env alone → no prompt", nil, systemEnv, false},
		{"SYSTEM env mixed with classified USER envs → no prompt", map[string]string{"APP_KEY": "auto-secret", "DB_HOST": "infrastructure"}, append([]platform.ProjectEnvVar{}, append(envs, systemEnv...)...), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := needsClassifyPrompt(tt.in, tt.envs)
			if got != tt.want {
				t.Errorf("needsClassifyPrompt = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestHandleExport_ValidationFailed covers the Phase 5 validation gate:
// when bundle.Errors is non-empty the handler MUST return
// status="validation-failed" instead of publish-ready, and the response
// MUST surface the schema errors via the response payload's `errors`
// field. Per Codex Phase 5 POST-WORK amendment 3.
//
// Trigger: bundled `zerops.yaml` is missing the `setup:` key in one of
// its zerops list entries — schema enforces `setup` as required, so the
// validator surfaces a leaf error pointing at the missing field. The
// setup name `appdev` is still present elsewhere so the handler's pick
// logic resolves; the schema-validate step catches the structural gap.
func TestHandleExport_ValidationFailed(t *testing.T) {
	t.Parallel()
	const invalidZeropsYAML = `zerops:
  - setup: appdev
    build:
      base: php@8.4
    run:
      base: php-apache@8.4
  - run:
      base: nodejs@22
`
	mock := newExportMock(
		[]platform.ServiceStack{runtimeService("appdev", "php-apache@8.4", false)},
		[]platform.ProjectEnvVar{{Key: "LOG_LEVEL", Content: "info"}},
	)

	dir := t.TempDir()
	writeBootstrappedMeta(t, dir, topology.ModeStandard, topology.GitPushConfigured)

	ssh := &routedSSH{responses: map[string]string{
		"cat /var/www/zerops.yaml": invalidZeropsYAML,
		"git remote get-url":       "https://github.com/example/demo.git",
	}}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, mock, nil, "proj1", nil, nil, nil, dir, "", nil, ssh, runtime.Info{InContainer: true}, "")

	result := callTool(t, srv, "zerops_workflow", map[string]any{
		"workflow":      "export",
		"targetService": "appdev",
		"variant":       "dev",
		"envClassifications": map[string]any{
			"LOG_LEVEL": "plain-config",
		},
	})
	if result.IsError {
		t.Fatalf("validation-failed response should not error, got: %s", getTextContent(t, result))
	}

	body := decodeExportJSON(t, result)
	if body["status"] != "validation-failed" {
		t.Errorf("expected status=validation-failed, got %v", body["status"])
	}

	errs, _ := body["errors"].([]any)
	if len(errs) == 0 {
		t.Fatalf("expected errors slice populated, got %v", body["errors"])
	}
	preview, _ := body["preview"].(map[string]any)
	if preview == nil {
		t.Error("preview should be present alongside errors so the agent can review")
	}
	previewErrors, _ := preview["errors"].([]any)
	if len(previewErrors) == 0 {
		t.Error("preview.errors should mirror the top-level errors field")
	}
	steps, _ := body["nextSteps"].([]any)
	if len(steps) == 0 {
		t.Error("validation-failed should carry actionable nextSteps")
	}
}

// TestHandleExport_ValidationOutranksGitPushSetup covers the Phase 5
// branch-order amendment: when both validation errors AND missing
// GitPushState fire, validation-failed wins. The git-push-setup chain
// would otherwise mask a structural bundle problem the agent must fix
// before publish becomes meaningful.
func TestHandleExport_ValidationOutranksGitPushSetup(t *testing.T) {
	t.Parallel()
	const invalidZeropsYAML = `zerops:
  - setup: appdev
    build:
      base: php@8.4
    run:
      base: php-apache@8.4
  - run:
      base: nodejs@22
`
	mock := newExportMock(
		[]platform.ServiceStack{runtimeService("appdev", "php-apache@8.4", false)},
		[]platform.ProjectEnvVar{{Key: "LOG_LEVEL", Content: "info"}},
	)

	dir := t.TempDir()
	// GitPushUnconfigured AND validation errors present → validation
	// must still win.
	writeBootstrappedMeta(t, dir, topology.ModeStandard, topology.GitPushUnconfigured)

	ssh := &routedSSH{responses: map[string]string{
		"cat /var/www/zerops.yaml": invalidZeropsYAML,
		"git remote get-url":       "https://github.com/example/demo.git",
	}}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, mock, nil, "proj1", nil, nil, nil, dir, "", nil, ssh, runtime.Info{InContainer: true}, "")

	result := callTool(t, srv, "zerops_workflow", map[string]any{
		"workflow":      "export",
		"targetService": "appdev",
		"variant":       "dev",
		"envClassifications": map[string]any{
			"LOG_LEVEL": "plain-config",
		},
	})
	if result.IsError {
		t.Fatalf("validation-outranks should not error, got: %s", getTextContent(t, result))
	}

	body := decodeExportJSON(t, result)
	if body["status"] != "validation-failed" {
		t.Errorf("expected validation-failed (outranks git-push-setup-required), got %v", body["status"])
	}
}

// TestHandleExport_RemoteURLDrift_SurfacesWarning covers the Phase-3
// systemic-fix invariant: when the cached meta.RemoteURL is probe-proven
// (GitPushState=configured) but the live origin differs, the bundle
// surfaces a drift warning AND preserves the probe-proven cache.
// ZCP refuses to silently overwrite a probe-proven URL with an
// unverified live value — agent must re-run git-push-setup to probe the
// new URL before the cache updates.
func TestHandleExport_RemoteURLDrift_SurfacesWarning(t *testing.T) {
	t.Parallel()
	mock := newExportMock(
		[]platform.ServiceStack{runtimeService("appdev", "php-apache@8.4", false)},
		[]platform.ProjectEnvVar{{Key: "LOG_LEVEL", Content: "info"}},
	)

	dir := t.TempDir()
	// Seed meta with a stale remote URL.
	meta := &workflow.ServiceMeta{
		Hostname:                 "appdev",
		Mode:                     topology.ModeStandard,
		BootstrapSession:         "test-session",
		BootstrappedAt:           time.Now().UTC().Format(time.RFC3339),
		FirstDeployedAt:          time.Now().UTC().Format(time.RFC3339),
		CloseDeployMode:          topology.CloseModeManual,
		CloseDeployModeConfirmed: true,
		GitPushState:             topology.GitPushConfigured,
		RemoteURL:                "https://github.com/old/stale-fork.git",
	}
	if err := workflow.WriteServiceMeta(dir, meta); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}

	const liveURL = "https://github.com/example/canonical.git"
	ssh := &routedSSH{responses: map[string]string{
		"cat /var/www/zerops.yaml": exportTestZeropsYAML,
		"git remote get-url":       liveURL,
	}}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, mock, nil, "proj1", nil, nil, nil, dir, "", nil, ssh, runtime.Info{InContainer: true}, "")

	result := callTool(t, srv, "zerops_workflow", map[string]any{
		"workflow":      "export",
		"targetService": "appdev",
		"variant":       "dev",
		"envClassifications": map[string]any{
			"LOG_LEVEL": "plain-config",
		},
	})
	if result.IsError {
		t.Fatalf("RemoteURL drift handling should not error, got: %s", getTextContent(t, result))
	}

	body := decodeExportJSON(t, result)
	bundle, _ := body["bundle"].(map[string]any)
	if bundle == nil {
		// publish-ready returns nested bundle; classify-prompt may return preview only
		preview, _ := body["preview"].(map[string]any)
		if preview != nil {
			bundle = preview
		}
	}
	if bundle == nil {
		t.Fatalf("expected bundle/preview in response, got: %s", getTextContent(t, result))
	}
	warnings, _ := bundle["warnings"].([]any)
	driftFound := false
	for _, w := range warnings {
		s, _ := w.(string)
		if strings.Contains(s, "probe-proven") && strings.Contains(s, "drift detected") {
			driftFound = true
			break
		}
	}
	if !driftFound {
		t.Errorf("expected probe-proven RemoteURL drift warning in bundle.warnings, got %v", warnings)
	}

	// Cache must NOT be overwritten — probe-proven value is preserved
	// until git-push-setup probes the new URL.
	refreshed, err := workflow.FindServiceMeta(dir, "appdev")
	if err != nil {
		t.Fatalf("re-read meta: %v", err)
	}
	if refreshed == nil || refreshed.RemoteURL != "https://github.com/old/stale-fork.git" {
		t.Errorf("meta.RemoteURL = %q, probe-proven cache should be preserved (drift surfaces as warning only)", refreshedRemoteURL(refreshed))
	}
}

// TestHandleExport_RemoteURLAligned_NoWarning covers the happy path:
// cache matches live, no drift warning, no meta write.
func TestHandleExport_RemoteURLAligned_NoWarning(t *testing.T) {
	t.Parallel()
	mock := newExportMock(
		[]platform.ServiceStack{runtimeService("appdev", "php-apache@8.4", false)},
		[]platform.ProjectEnvVar{{Key: "LOG_LEVEL", Content: "info"}},
	)

	dir := t.TempDir()
	const liveURL = "https://github.com/example/canonical.git"
	meta := &workflow.ServiceMeta{
		Hostname:                 "appdev",
		Mode:                     topology.ModeStandard,
		BootstrapSession:         "test-session",
		BootstrappedAt:           time.Now().UTC().Format(time.RFC3339),
		FirstDeployedAt:          time.Now().UTC().Format(time.RFC3339),
		CloseDeployMode:          topology.CloseModeManual,
		CloseDeployModeConfirmed: true,
		GitPushState:             topology.GitPushConfigured,
		RemoteURL:                liveURL, // already aligned
	}
	if err := workflow.WriteServiceMeta(dir, meta); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}

	ssh := &routedSSH{responses: map[string]string{
		"cat /var/www/zerops.yaml": exportTestZeropsYAML,
		"git remote get-url":       liveURL,
	}}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, mock, nil, "proj1", nil, nil, nil, dir, "", nil, ssh, runtime.Info{InContainer: true}, "")

	result := callTool(t, srv, "zerops_workflow", map[string]any{
		"workflow":      "export",
		"targetService": "appdev",
		"variant":       "dev",
		"envClassifications": map[string]any{
			"LOG_LEVEL": "plain-config",
		},
	})
	if result.IsError {
		t.Fatalf("aligned RemoteURL should not error, got: %s", getTextContent(t, result))
	}

	body := decodeExportJSON(t, result)
	bundle, _ := body["bundle"].(map[string]any)
	if bundle == nil {
		t.Fatal("expected bundle in publish-ready response")
	}
	warnings, _ := bundle["warnings"].([]any)
	for _, w := range warnings {
		s, _ := w.(string)
		if strings.Contains(s, "drifted") {
			t.Errorf("aligned cache should produce no drift warning, got %q", s)
		}
	}
}

// TestHandleExport_FreshMetaCacheSeed covers the cache-empty case:
// meta.RemoteURL is empty (never set; e.g., bootstrap predates the
// git-push-setup confirm step). Phase 6 fills it from the live read
// without surfacing a "drift" warning — empty → set is initialization,
// not drift.
func TestHandleExport_FreshMetaCacheSeed(t *testing.T) {
	t.Parallel()
	mock := newExportMock(
		[]platform.ServiceStack{runtimeService("appdev", "php-apache@8.4", false)},
		[]platform.ProjectEnvVar{{Key: "LOG_LEVEL", Content: "info"}},
	)

	dir := t.TempDir()
	const liveURL = "https://github.com/example/seed.git"
	meta := &workflow.ServiceMeta{
		Hostname:                 "appdev",
		Mode:                     topology.ModeStandard,
		BootstrapSession:         "test-session",
		BootstrappedAt:           time.Now().UTC().Format(time.RFC3339),
		FirstDeployedAt:          time.Now().UTC().Format(time.RFC3339),
		CloseDeployMode:          topology.CloseModeManual,
		CloseDeployModeConfirmed: true,
		GitPushState:             topology.GitPushConfigured,
		// RemoteURL deliberately empty
	}
	if err := workflow.WriteServiceMeta(dir, meta); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}

	ssh := &routedSSH{responses: map[string]string{
		"cat /var/www/zerops.yaml": exportTestZeropsYAML,
		"git remote get-url":       liveURL,
	}}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, mock, nil, "proj1", nil, nil, nil, dir, "", nil, ssh, runtime.Info{InContainer: true}, "")

	result := callTool(t, srv, "zerops_workflow", map[string]any{
		"workflow":           "export",
		"targetService":      "appdev",
		"variant":            "dev",
		"envClassifications": map[string]any{"LOG_LEVEL": "plain-config"},
	})
	if result.IsError {
		t.Fatalf("fresh-cache seed should not error, got: %s", getTextContent(t, result))
	}

	body := decodeExportJSON(t, result)
	bundle, _ := body["bundle"].(map[string]any)
	if bundle == nil {
		t.Fatal("expected bundle in publish-ready response")
	}
	warnings, _ := bundle["warnings"].([]any)
	for _, w := range warnings {
		s, _ := w.(string)
		if strings.Contains(s, "drifted") {
			t.Errorf("empty-to-set cache seed should NOT produce drift warning, got %q", s)
		}
	}

	refreshed, err := workflow.FindServiceMeta(dir, "appdev")
	if err != nil {
		t.Fatalf("re-read meta: %v", err)
	}
	if refreshed == nil || refreshed.RemoteURL != liveURL {
		t.Errorf("meta.RemoteURL = %q, want seeded to %q", refreshedRemoteURL(refreshed), liveURL)
	}
}

func refreshedRemoteURL(m *workflow.ServiceMeta) string {
	if m == nil {
		return "<nil>"
	}
	return m.RemoteURL
}

// TestRefreshRemoteURLCache covers the helper directly across every
// branch the handler-level tests exercise indirectly. Per Codex Phase 6
// POST-WORK recommendation 1: helper-level table test pins each guard
// (nil meta, empty live URL, aligned URL, empty-cache seed, stale-cache
// drift, write failure) without MCP fixture overhead.
func TestRefreshRemoteURLCache(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		meta           *workflow.ServiceMeta
		liveURL        string
		expectWarnings int
		expectError    bool
		expectWrite    bool
	}{
		{
			name:           "nil meta is no-op",
			meta:           nil,
			liveURL:        "https://github.com/example/x.git",
			expectWarnings: 0,
		},
		{
			name:           "empty liveURL is no-op",
			meta:           &workflow.ServiceMeta{Hostname: "appdev", RemoteURL: "https://github.com/example/x.git", BootstrappedAt: "2026-04-29T00:00:00Z"},
			liveURL:        "",
			expectWarnings: 0,
		},
		{
			name:           "aligned cache is no-op",
			meta:           &workflow.ServiceMeta{Hostname: "appdev", RemoteURL: "https://github.com/example/x.git", BootstrappedAt: "2026-04-29T00:00:00Z"},
			liveURL:        "https://github.com/example/x.git",
			expectWarnings: 0,
		},
		{
			// ".git"/slash-only difference is the SAME repo — no drift, no
			// warning, no churn (cache keeps the probe-proven value).
			name:           "canonical-equal (.git vs no-.git) is no-op",
			meta:           &workflow.ServiceMeta{Hostname: "appdev", RemoteURL: "https://github.com/example/x.git", BootstrappedAt: "2026-04-29T00:00:00Z"},
			liveURL:        "https://github.com/example/x",
			expectWarnings: 0,
		},
		{
			name:           "empty-cache seed: no warning, write occurs",
			meta:           &workflow.ServiceMeta{Hostname: "appdev", RemoteURL: "", BootstrappedAt: "2026-04-29T00:00:00Z"},
			liveURL:        "https://github.com/example/seeded.git",
			expectWarnings: 0,
			expectWrite:    true,
		},
		{
			name:           "stale-cache drift: warning + write",
			meta:           &workflow.ServiceMeta{Hostname: "appdev", RemoteURL: "https://github.com/old/stale.git", BootstrappedAt: "2026-04-29T00:00:00Z"},
			liveURL:        "https://github.com/example/canonical.git",
			expectWarnings: 1,
			expectWrite:    true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			// Seed the meta on disk first: in production the caller reads it
			// from disk before refreshRemoteURLCache, so the locked
			// UpdateServiceMeta re-read finds it. (Pre-rebuild this test mutated
			// an in-memory-only meta; XCUT-1's locked write path re-reads disk.)
			if tt.meta != nil {
				if err := workflow.WriteServiceMeta(dir, tt.meta); err != nil {
					t.Fatalf("seed meta on disk: %v", err)
				}
			}
			warnings, err := refreshRemoteURLCache(dir, tt.meta, tt.liveURL)
			if (err != nil) != tt.expectError {
				t.Errorf("err = %v, want error=%v", err, tt.expectError)
			}
			if len(warnings) != tt.expectWarnings {
				t.Errorf("warnings count = %d, want %d (warnings=%v)", len(warnings), tt.expectWarnings, warnings)
			}
			if tt.expectWrite {
				if tt.meta == nil {
					t.Fatal("test setup: expectWrite requires non-nil meta")
				}
				if tt.meta.RemoteURL != tt.liveURL {
					t.Errorf("meta.RemoteURL = %q, want %q (write should land in-memory)", tt.meta.RemoteURL, tt.liveURL)
				}
			}
		})
	}
}

// TestRefreshRemoteURLCache_WriteFailure pins the non-fatal-error path:
// when WriteServiceMeta fails (read-only state dir), the helper still
// emits any drift warning AND returns the underlying error so the
// handler can append a non-fatal warning. Per Codex Phase 6 POST-WORK
// recommendation 2.
func TestRefreshRemoteURLCache_WriteFailure(t *testing.T) {
	t.Parallel()
	// Read-only state directory forces WriteServiceMeta to fail.
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("chmod readonly: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	meta := &workflow.ServiceMeta{
		Hostname:       "appdev",
		Mode:           topology.ModeStandard,
		RemoteURL:      "https://github.com/old/stale.git",
		BootstrappedAt: "2026-04-29T00:00:00Z",
	}
	warnings, err := refreshRemoteURLCache(dir, meta, "https://github.com/example/canonical.git")
	if err == nil {
		t.Fatal("expected write error when state dir is read-only")
	}
	driftSeen := false
	for _, w := range warnings {
		if strings.Contains(w, "drifted") {
			driftSeen = true
			break
		}
	}
	if !driftSeen {
		t.Errorf("expected drift warning even when write fails, got %v", warnings)
	}
}

// TestPickSetupName covers the setup-resolution heuristic across hostname/
// mode combinations and edge cases (missing zerops, malformed yaml, no
// match with multiple options).
func TestPickSetupName(t *testing.T) {
	t.Parallel()
	const twoSetupYAML = `zerops:
  - setup: appdev
    run: { base: php-apache@8.4 }
  - setup: appprod
    run: { base: php-apache@8.4 }
`
	tests := []struct {
		name     string
		body     string
		hostname string
		mode     topology.Mode
		want     string
		errSub   string
	}{
		{
			name:     "exact hostname match",
			body:     twoSetupYAML,
			hostname: "appdev",
			mode:     topology.ModeStandard,
			want:     "appdev",
		},
		{
			name:     "stage hostname → appprod via prefix-strip then suffix",
			body:     twoSetupYAML,
			hostname: "appstage",
			mode:     topology.ModeStage,
			want:     "appprod",
		},
		{
			name:     "single setup → fallback regardless of hostname",
			body:     `zerops:` + "\n  - setup: only\n    run: { base: nodejs@22 }\n",
			hostname: "anyhost",
			mode:     topology.ModeSimple,
			want:     "only",
		},
		{
			name:     "no match, multiple setups → error listing options",
			body:     twoSetupYAML,
			hostname: "ghost",
			mode:     topology.ModeSimple,
			errSub:   "Cannot resolve",
		},
		{
			name:     "malformed yaml errors with parse hint",
			body:     "zerops:\n  - setup: x\n  bad indent",
			hostname: "x",
			mode:     topology.ModeSimple,
			errSub:   "Parse zerops.yaml",
		},
		{
			name:     "no zerops list → no-setup-blocks error",
			body:     "name: nope\n",
			hostname: "x",
			mode:     topology.ModeSimple,
			errSub:   "no setup blocks",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := pickSetupName(tt.body, tt.hostname, tt.mode)
			if tt.errSub != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got %q", tt.errSub, got)
				}
				if !strings.Contains(err.Error(), tt.errSub) {
					t.Errorf("err %q missing %q", err.Error(), tt.errSub)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if got != tt.want {
				t.Errorf("pickSetupName = %q, want %q", got, tt.want)
			}
		})
	}
}

// exportCallLogSSH counts every command an export handler sends, so a test can
// prove a refusal happened before any container was reached.
type exportCallLogSSH struct {
	commands []string
}

func (s *exportCallLogSSH) ExecSSH(_ context.Context, _ string, command string) ([]byte, error) {
	s.commands = append(s.commands, command)
	return nil, nil
}

// ExecSSHStdin answers one command as ExecSSH does; the input is not read.
func (s *exportCallLogSSH) ExecSSHStdin(ctx context.Context, host, command string, _ []byte) ([]byte, error) {
	return s.ExecSSH(ctx, host, command)
}

func (s *exportCallLogSSH) ExecSSHBackground(_ context.Context, _, command string, _ time.Duration) ([]byte, error) {
	s.commands = append(s.commands, command)
	return nil, nil
}

// TestExport_PoolAsRuntime_Refused pins spec-workflows.md §8 PS-3: a Swarm
// pool named as the export target is refused with a reason that names it
// before any SSH read — a read by pool hostname reaches a random container.
func TestExport_PoolAsRuntime_Refused(t *testing.T) {
	t.Parallel()

	for _, poolType := range []string{"swarm@1", "swarm-vm@1"} {
		t.Run(poolType, func(t *testing.T) {
			t.Parallel()
			mock := newExportMock([]platform.ServiceStack{
				runtimeService("appdev", "php-apache@8.4", false),
				runtimeService("workers", poolType, false),
			}, nil)

			dir := t.TempDir()
			// A complete meta under the pool's hostname: nothing but the pool
			// check may stop the handler before it reaches SSH.
			if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{
				Hostname:                 "workers",
				Mode:                     topology.ModeDev,
				BootstrapSession:         "test-session",
				BootstrappedAt:           time.Now().UTC().Format(time.RFC3339),
				FirstDeployedAt:          time.Now().UTC().Format(time.RFC3339),
				CloseDeployMode:          topology.CloseModeManual,
				CloseDeployModeConfirmed: true,
				GitPushState:             topology.GitPushConfigured,
			}); err != nil {
				t.Fatalf("WriteServiceMeta: %v", err)
			}

			ssh := &exportCallLogSSH{}
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterWorkflow(srv, mock, nil, "proj1", nil, nil, nil, dir, "", nil, ssh, runtime.Info{InContainer: true}, "")

			result := callTool(t, srv, "zerops_workflow", map[string]any{
				"workflow":      "export",
				"targetService": "workers",
			})
			if !result.IsError {
				t.Fatalf("a pool as export target must be refused, got: %s", getTextContent(t, result))
			}
			text := getTextContent(t, result)
			if !strings.Contains(text, "workers") || !strings.Contains(text, "Swarm pool") {
				t.Errorf("refusal must name the service and say it is a Swarm pool, got: %s", text)
			}
			if len(ssh.commands) != 0 {
				t.Errorf("no SSH command may run before the pool refusal, got: %v", ssh.commands)
			}
		})
	}
}

// TestExport_SandboxAsRuntime_Refused pins the Box half of PS-3: a Zerops
// Box named as the export target is refused by name before any SSH read.
func TestExport_SandboxAsRuntime_Refused(t *testing.T) {
	t.Parallel()

	for _, boxType := range []string{"ubuntu/zbox@1", "zbox@1"} {
		t.Run(boxType, func(t *testing.T) {
			t.Parallel()
			mock := newExportMock([]platform.ServiceStack{
				runtimeService("appdev", "php-apache@8.4", false),
				runtimeService("sandbox", boxType, false),
			}, nil)

			dir := t.TempDir()
			if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{
				Hostname:                 "sandbox",
				Mode:                     topology.ModeDev,
				BootstrapSession:         "test-session",
				BootstrappedAt:           time.Now().UTC().Format(time.RFC3339),
				FirstDeployedAt:          time.Now().UTC().Format(time.RFC3339),
				CloseDeployMode:          topology.CloseModeManual,
				CloseDeployModeConfirmed: true,
				GitPushState:             topology.GitPushConfigured,
			}); err != nil {
				t.Fatalf("WriteServiceMeta: %v", err)
			}

			ssh := &exportCallLogSSH{}
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterWorkflow(srv, mock, nil, "proj1", nil, nil, nil, dir, "", nil, ssh, runtime.Info{InContainer: true}, "")

			result := callTool(t, srv, "zerops_workflow", map[string]any{
				"workflow":      "export",
				"targetService": "sandbox",
			})
			if !result.IsError {
				t.Fatalf("a Box as export target must be refused, got: %.300s", getTextContent(t, result))
			}
			text := getTextContent(t, result)
			if !strings.Contains(text, "sandbox") || !strings.Contains(text, "Zerops Box") {
				t.Errorf("refusal must name the service and say it is a Zerops Box, got: %s", text)
			}
			if len(ssh.commands) != 0 {
				t.Errorf("no SSH command may run before the Box refusal, got: %v", ssh.commands)
			}
		})
	}
}

// TestExport_ScopePrompt_PoolAndSandbox_NotListedAsRuntimes pins that the
// "pick a runtime" list never offers a pool or Box (PS-3).
func TestExport_ScopePrompt_PoolAndSandbox_NotListedAsRuntimes(t *testing.T) {
	t.Parallel()
	mock := newExportMock([]platform.ServiceStack{
		runtimeService("appdev", "php-apache@8.4", false),
		runtimeService("workers", "swarm@1", false),
		runtimeService("box", "ubuntu/zbox@1", false),
		managedService(),
	}, nil)

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, mock, nil, "proj1", nil, nil, nil, t.TempDir(), "", nil, nil, runtime.Info{InContainer: true}, "")

	result := callTool(t, srv, "zerops_workflow", map[string]any{"workflow": "export"})
	doc := decodeExportJSON(t, result)
	got, _ := doc["runtimes"].([]any)
	if len(got) != 1 || got[0] != "appdev" {
		t.Errorf("scope prompt runtimes = %v, want [appdev]", got)
	}
}
