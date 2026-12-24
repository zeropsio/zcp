package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// scaffoldServiceYaml writes zerops.yaml on the per-service SSHFS mount
// (`<projectRoot>/<hostname>/zerops.yaml`) — the canonical container-env
// layout that mirrors what `ops.deploySSH` reads at deploy time.
func scaffoldServiceYaml(t *testing.T, projectRoot, hostname, body string) {
	t.Helper()
	mountDir := filepath.Join(projectRoot, hostname)
	if err := os.MkdirAll(mountDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", mountDir, err)
	}
	if err := os.WriteFile(filepath.Join(mountDir, "zerops.yaml"), []byte(body), 0o600); err != nil {
		t.Fatalf("write zerops.yaml: %v", err)
	}
}

// TestPreflightEnvRefs_Partition pins the A1 lifecycle partition
// (deploy_preflight.go:243-262): a cross-ref miss to a LIVE/managed sibling is
// a real typo → statusFail (blocks deploy); a miss to a never-deployed runtime
// sibling can't be confirmed (its yaml-baked vars aren't on the platform yet)
// → statusPass + WARN detail; FAIL wins when both classes are present. This is
// the load-bearing A1 behavior shipped without a test (P0 plan-fidelity
// back-fill). Lifecycle-only — the transient-unavailable case is RC2's concern,
// deliberately NOT pinned here so the RC2 refactor can change it.
func TestPreflightEnvRefs_Partition(t *testing.T) {
	t.Parallel()

	const yml = `zerops:
  - setup: app
    run:
      envVariables:
        UPSTREAM: ${api_API_URL}
`
	doc, err := ops.ParseZeropsYmlContent([]byte(yml), "zerops.yaml")
	if err != nil {
		t.Fatalf("parse yaml: %v", err)
	}
	entry := doc.FindEntry("app")
	if entry == nil {
		t.Fatal("no app entry parsed")
	}

	appSvc := platform.ServiceStack{ID: "svc-app", Name: "app", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
		ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}}

	t.Run("live_sibling_miss_FAILs", func(t *testing.T) {
		t.Parallel()
		// api is LIVE (active app version) but lacks API_URL → real typo → FAIL.
		api := platform.ServiceStack{ID: "svc-api", Name: "api", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"},
			ActiveAppVersion:     &platform.ActiveAppVersionDigest{ID: "av-api"}}
		mock := platform.NewMock().
			WithProject(&platform.Project{ID: "proj-1", Name: "test", Status: "ACTIVE"}).
			WithServices([]platform.ServiceStack{appSvc, api}).
			WithServiceEnv("svc-api", []platform.ServiceEnvVar{{ID: "e1", Key: "hostname", Content: "api"}})
		checks := preflightEnvRefs(context.Background(), mock, "proj-1", "app", entry)
		assertSingleEnvRefCheck(t, checks, statusFail, "unknown variable")
	})

	t.Run("never_deployed_sibling_WARNs", func(t *testing.T) {
		t.Parallel()
		// api is a never-deployed runtime (no active app version) → WARN(pass).
		api := platform.ServiceStack{ID: "svc-api", Name: "api", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}}
		mock := platform.NewMock().
			WithProject(&platform.Project{ID: "proj-1", Name: "test", Status: "ACTIVE"}).
			WithServices([]platform.ServiceStack{appSvc, api}).
			WithServiceEnv("svc-api", []platform.ServiceEnvVar{{ID: "e1", Key: "hostname", Content: "api"}})
		checks := preflightEnvRefs(context.Background(), mock, "proj-1", "app", entry)
		assertSingleEnvRefCheck(t, checks, statusPass, "not yet deployed")
	})

	t.Run("mixed_FAIL_wins", func(t *testing.T) {
		t.Parallel()
		const mixedYml = `zerops:
  - setup: app
    run:
      envVariables:
        UPSTREAM: ${api_API_URL}
        OTHER: ${web_FOO}
`
		mdoc, err := ops.ParseZeropsYmlContent([]byte(mixedYml), "zerops.yaml")
		if err != nil {
			t.Fatalf("parse mixed yaml: %v", err)
		}
		mentry := mdoc.FindEntry("app")
		// api LIVE (miss → FAIL); web never-deployed (miss → WARN). FAIL wins.
		api := platform.ServiceStack{ID: "svc-api", Name: "api", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"},
			ActiveAppVersion:     &platform.ActiveAppVersionDigest{ID: "av-api"}}
		web := platform.ServiceStack{ID: "svc-web", Name: "web", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}}
		mock := platform.NewMock().
			WithProject(&platform.Project{ID: "proj-1", Name: "test", Status: "ACTIVE"}).
			WithServices([]platform.ServiceStack{appSvc, api, web}).
			WithServiceEnv("svc-api", []platform.ServiceEnvVar{{ID: "e1", Key: "hostname", Content: "api"}}).
			WithServiceEnv("svc-web", []platform.ServiceEnvVar{{ID: "e2", Key: "hostname", Content: "web"}})
		checks := preflightEnvRefs(context.Background(), mock, "proj-1", "app", mentry)
		assertSingleEnvRefCheck(t, checks, statusFail, "unknown variable")
	})
}

// TestPreflightEnvRefs_LayerUnavailable_NeverFails is the RC2 centerpiece for
// preflight: a TRANSIENT env-layer read failure (project or sibling) must NOT
// masquerade as a "typo / unknown variable" hard FAIL that blocks a valid
// deploy. It surfaces as a non-blocking WARN (statusPass) with a VPN-retry hint.
func TestPreflightEnvRefs_LayerUnavailable_NeverFails(t *testing.T) {
	t.Parallel()
	const yml = `zerops:
  - setup: app
    run:
      envVariables:
        UPSTREAM: ${api_API_URL}
`
	doc, err := ops.ParseZeropsYmlContent([]byte(yml), "zerops.yaml")
	if err != nil {
		t.Fatalf("parse yaml: %v", err)
	}
	entry := doc.FindEntry("app")
	appSvc := platform.ServiceStack{ID: "svc-app", Name: "app", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
		ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}}
	liveAPI := platform.ServiceStack{ID: "svc-api", Name: "api", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
		ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"},
		ActiveAppVersion:     &platform.ActiveAppVersionDigest{ID: "av-api"}}

	t.Run("project_env_unavailable_WARNs_not_FAIL", func(t *testing.T) {
		t.Parallel()
		mock := platform.NewMock().
			WithProject(&platform.Project{ID: "proj-1", Name: "test", Status: "ACTIVE"}).
			WithServices([]platform.ServiceStack{appSvc, liveAPI}).
			WithServiceEnv("svc-api", []platform.ServiceEnvVar{{Key: "hostname", Content: "api"}}).
			WithError("GetProjectEnv", errors.New("vpn down"))
		checks := preflightEnvRefs(context.Background(), mock, "proj-1", "app", entry)
		assertSingleEnvRefCheck(t, checks, statusPass, "unavailable")
	})

	t.Run("sibling_env_unavailable_WARNs_not_FAIL", func(t *testing.T) {
		t.Parallel()
		mock := platform.NewMock().
			WithProject(&platform.Project{ID: "proj-1", Name: "test", Status: "ACTIVE"}).
			WithServices([]platform.ServiceStack{appSvc, liveAPI}).
			WithError("GetServiceEnv", errors.New("vpn down"))
		checks := preflightEnvRefs(context.Background(), mock, "proj-1", "app", entry)
		assertSingleEnvRefCheck(t, checks, statusPass, "unavailable")
	})
}

// TestPreflightEnvRefs_SelfIntroducedVar_DoesNotFail pins E3: a deploy that
// INTRODUCES a new run.envVariables key and self-references it (BAR: ${app_FOO})
// must validate the self-ref against the LOCAL candidate yaml, not the prior
// app-version on the platform (which doesn't have FOO yet). Without the overlay
// the self-introduced FOO false-fails as "unknown variable".
func TestPreflightEnvRefs_SelfIntroducedVar_DoesNotFail(t *testing.T) {
	t.Parallel()
	const yml = `zerops:
  - setup: app
    run:
      envVariables:
        FOO: bar
        BAR: ${app_FOO}
`
	doc, err := ops.ParseZeropsYmlContent([]byte(yml), "zerops.yaml")
	if err != nil {
		t.Fatalf("parse yaml: %v", err)
	}
	entry := doc.FindEntry("app")
	// app is a LIVE runtime whose prior app-version lacks FOO (slim env only).
	app := platform.ServiceStack{ID: "svc-app", Name: "app", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
		ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"},
		ActiveAppVersion:     &platform.ActiveAppVersionDigest{ID: "av-app"}}
	mock := platform.NewMock().
		WithProject(&platform.Project{ID: "proj-1", Name: "test", Status: "ACTIVE"}).
		WithServices([]platform.ServiceStack{app}).
		WithServiceEnv("svc-app", []platform.ServiceEnvVar{{Key: "hostname", Content: "app"}})
	checks := preflightEnvRefs(context.Background(), mock, "proj-1", "app", entry)
	assertSingleEnvRefCheck(t, checks, statusPass, "")
}

func assertSingleEnvRefCheck(t *testing.T, checks []workflow.StepCheck, wantStatus, wantDetailSubstr string) {
	t.Helper()
	if len(checks) != 1 {
		t.Fatalf("want exactly 1 env_refs check, got %d: %+v", len(checks), checks)
	}
	c := checks[0]
	if c.Status != wantStatus {
		t.Errorf("status = %q, want %q (detail: %q)", c.Status, wantStatus, c.Detail)
	}
	if wantDetailSubstr != "" && !strings.Contains(c.Detail, wantDetailSubstr) {
		t.Errorf("detail = %q, want substring %q", c.Detail, wantDetailSubstr)
	}
}

func TestDeployPreFlight_ValidConfig_Passes(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stateDir := filepath.Join(dir, ".zcp", "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Container-env shape: yaml on the source service's mount.
	scaffoldServiceYaml(t, dir, "appdev", `zerops:
  - setup: dev
    build:
      base: nodejs@22
    run:
      start: node index.js
      envVariables:
        NODE_ENV: development
`)

	meta := &workflow.ServiceMeta{
		Hostname:         "appdev",
		Mode:             "dev",
		BootstrapSession: "s1",
		BootstrappedAt:   "2026-04-01T00:00:00Z",
	}
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}

	mock := platform.NewMock()
	_, result, err := deployPreFlight(context.Background(), mock, "proj-1", stateDir, "appdev", "appdev", "", "", true, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	if !result.Passed {
		t.Errorf("expected passed, got failed: %s", result.Summary)
		for _, c := range result.Checks {
			if c.Status == statusFail {
				t.Errorf("  %s: %s", c.Name, c.Detail)
			}
		}
	}
}

// TestDeployPreFlight_SelfShadowEnvVar_Fails pins the Wave-2 fix: the self-shadow
// env check (KEY: ${KEY} → resolves to the literal string "${KEY}", app fails at
// connect) must run on the develop/classic deploy path, not only the recipe-
// generate path. Before the fix deployPreFlight ran preflightEnvRefs but never
// the self-shadow check, so a `db_hostname: ${db_hostname}` anti-pattern (the
// exact thing the develop-active atom warns against) shipped GREEN.
func TestDeployPreFlight_SelfShadowEnvVar_Fails(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stateDir := filepath.Join(dir, ".zcp", "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}

	scaffoldServiceYaml(t, dir, "appdev", `zerops:
  - setup: dev
    build:
      base: nodejs@22
    run:
      start: node index.js
      envVariables:
        db_hostname: ${db_hostname}
        NODE_ENV: development
`)

	meta := &workflow.ServiceMeta{
		Hostname:         "appdev",
		Mode:             "dev",
		BootstrapSession: "s1",
		BootstrappedAt:   "2026-04-01T00:00:00Z",
	}
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}

	mock := platform.NewMock()
	_, result, err := deployPreFlight(context.Background(), mock, "proj-1", stateDir, "appdev", "appdev", "", "", true, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Passed {
		t.Fatal("expected preflight to FAIL on a self-shadowed env var (db_hostname: ${db_hostname})")
	}
	var shadow *workflow.StepCheck
	for i := range result.Checks {
		if result.Checks[i].Name == "appdev_env_self_shadow" {
			shadow = &result.Checks[i]
		}
	}
	if shadow == nil || shadow.Status != statusFail {
		t.Fatalf("expected appdev_env_self_shadow FAIL check; got %+v", shadow)
	}
}

func TestDeployPreFlight_MissingZeropsYaml_Fails(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stateDir := filepath.Join(dir, ".zcp", "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}

	meta := &workflow.ServiceMeta{
		Hostname:         "appdev",
		Mode:             "dev",
		BootstrapSession: "s1",
		BootstrappedAt:   "2026-04-01T00:00:00Z",
	}
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}

	// No zerops.yaml written anywhere.
	mock := platform.NewMock()
	_, result, err := deployPreFlight(context.Background(), mock, "proj-1", stateDir, "appdev", "appdev", "", "", true, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	if result.Passed {
		t.Error("expected fail when zerops.yaml missing")
	}
	hasYmlCheck := false
	for _, c := range result.Checks {
		if c.Name == "zerops_yml_exists" && c.Status == statusFail {
			hasYmlCheck = true
		}
	}
	if !hasYmlCheck {
		t.Error("expected zerops_yml_exists fail check")
	}
}

// TestDeployPreFlight_MissingZeropsYaml_NamesSourceMount pins the failure
// detail when zerops.yaml is missing on the source service's mount: the
// agent must see the canonical mount path AND the hostname so they can
// scaffold at the right location without re-deriving the SSHFS layout
// from CLAUDE.md prose. (Replaces G16's "names per-service path" pin —
// the project-root fallback was removed in the e769c9f7 reverse, so the
// detail no longer mentions it.)
func TestDeployPreFlight_MissingZeropsYaml_NamesSourceMount(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stateDir := filepath.Join(dir, ".zcp", "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Mount directory exists but is empty (no zerops.yaml scaffolded yet).
	if err := os.MkdirAll(filepath.Join(dir, "probe"), 0o755); err != nil {
		t.Fatal(err)
	}

	meta := &workflow.ServiceMeta{
		Hostname:         "probe",
		Mode:             "simple",
		BootstrapSession: "s1",
		BootstrappedAt:   "2026-04-01T00:00:00Z",
	}
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}

	mock := platform.NewMock()
	_, result, err := deployPreFlight(context.Background(), mock, "proj-1", stateDir, "probe", "probe", "", "", true, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil || result.Passed {
		t.Fatalf("expected fail result, got: %+v", result)
	}

	var detail string
	for _, c := range result.Checks {
		if c.Name == "zerops_yml_exists" && c.Status == statusFail {
			detail = c.Detail
			break
		}
	}
	if detail == "" {
		t.Fatal("expected zerops_yml_exists fail check with detail")
	}

	mountPath := filepath.Join(dir, "probe")
	for _, want := range []string{
		mountPath, // source mount path explicitly named
		"probe",   // hostname surfaced for clarity
	} {
		if !strings.Contains(detail, want) {
			t.Errorf("detail should mention %q\ndetail: %q", want, detail)
		}
	}
}

// TestDeployPreFlight_InvalidMountYaml pins that a present-but-malformed
// yaml on the source mount produces a parse-failure diagnostic naming the
// invalid file. The Codex G16 review pinned "no silent fallback" — that
// constraint stayed; the project-root fallback path was removed entirely
// (no fallback anywhere when sourceHostname is set), so the test focuses
// on parse-failure surface clarity.
func TestDeployPreFlight_InvalidMountYaml(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stateDir := filepath.Join(dir, ".zcp", "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}

	mountDir := filepath.Join(dir, "probe")
	if err := os.MkdirAll(mountDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mountDir, "zerops.yaml"), []byte(":not valid: yaml: ["), 0o600); err != nil {
		t.Fatal(err)
	}

	meta := &workflow.ServiceMeta{
		Hostname:         "probe",
		Mode:             "simple",
		BootstrapSession: "s1",
		BootstrappedAt:   "2026-04-01T00:00:00Z",
	}
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}

	mock := platform.NewMock()
	_, result, err := deployPreFlight(context.Background(), mock, "proj-1", stateDir, "probe", "probe", "", "", true, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil || result.Passed {
		t.Fatalf("preflight must fail when source-mount yaml is invalid; got: %+v", result)
	}

	var detail string
	for _, c := range result.Checks {
		if c.Name == "zerops_yml_exists" && c.Status == statusFail {
			detail = c.Detail
			break
		}
	}
	if detail == "" {
		t.Fatal("expected zerops_yml_exists fail check with detail naming the invalid file")
	}
	if !strings.Contains(detail, mountDir) {
		t.Errorf("detail must name the source mount path %q\ndetail: %q", mountDir, detail)
	}
	if !strings.Contains(detail, "invalid") {
		t.Errorf("detail must signal that the source-mount file is invalid (not just missing)\ndetail: %q", detail)
	}
}

// TestDeployPreFlight_MountProbeError pins the degraded-mount tri-state
// guard: when the source-mount probe fails for any reason OTHER than
// confirmed absence (permission denied, stale SSHFS, non-directory),
// preflight surfaces that error immediately rather than silently
// succeeding or falling through to a different lookup. The Codex G16
// re-review motivated the guard.
func TestDeployPreFlight_MountProbeError(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stateDir := filepath.Join(dir, ".zcp", "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Create the mount path as a FILE, not a directory — probing it
	// returns a non-directory error, which is a probe failure (not
	// confirmed absence). Same blast radius as a stale SSHFS mount or
	// a permission-denied stat.
	mountPath := filepath.Join(dir, "probe")
	if err := os.WriteFile(mountPath, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}

	meta := &workflow.ServiceMeta{
		Hostname:         "probe",
		Mode:             "simple",
		BootstrapSession: "s1",
		BootstrappedAt:   "2026-04-01T00:00:00Z",
	}
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}

	mock := platform.NewMock()
	_, result, err := deployPreFlight(context.Background(), mock, "proj-1", stateDir, "probe", "probe", "", "", true, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil || result.Passed {
		t.Fatalf("preflight must fail when source-mount probe errors; got: %+v", result)
	}

	var detail string
	for _, c := range result.Checks {
		if c.Name == "zerops_yml_exists" && c.Status == statusFail {
			detail = c.Detail
			break
		}
	}
	if detail == "" {
		t.Fatal("expected zerops_yml_exists fail check with detail naming the probe failure")
	}
	if !strings.Contains(detail, mountPath) {
		t.Errorf("detail must name the source mount path that failed to probe (%q)\ndetail: %q", mountPath, detail)
	}
	if !strings.Contains(detail, "probe failed") && !strings.Contains(detail, "not a directory") {
		t.Errorf("detail must signal probe failure / non-directory, not just 'not found'\ndetail: %q", detail)
	}
}

func TestDeployPreFlight_MissingSetupEntry_Fails(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stateDir := filepath.Join(dir, ".zcp", "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// zerops.yaml with "prod" setup but no "dev" setup.
	scaffoldServiceYaml(t, dir, "appdev", `zerops:
  - setup: prod
    build:
      base: nodejs@22
    run:
      start: node index.js
`)

	meta := &workflow.ServiceMeta{
		Hostname:         "appdev",
		Mode:             "dev",
		BootstrapSession: "s1",
		BootstrappedAt:   "2026-04-01T00:00:00Z",
	}
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}

	mock := platform.NewMock()
	_, result, err := deployPreFlight(context.Background(), mock, "proj-1", stateDir, "appdev", "appdev", "", "", true, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	if result.Passed {
		t.Error("expected fail when setup entry missing")
	}
	hasSetupCheck := false
	for _, c := range result.Checks {
		if c.Name == "appdev_setup" && c.Status == statusFail {
			hasSetupCheck = true
		}
	}
	if !hasSetupCheck {
		t.Error("expected appdev_setup fail check")
	}
}

func TestDeployPreFlight_ExplicitSetup_Passes(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stateDir := filepath.Join(dir, ".zcp", "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}

	scaffoldServiceYaml(t, dir, "app", `zerops:
  - setup: prod
    build:
      base: nodejs@22
    run:
      start: node index.js
`)

	// Simple mode service — role "simple" maps to "prod" only via explicit param.
	meta := &workflow.ServiceMeta{
		Hostname:         "app",
		Mode:             "simple",
		BootstrapSession: "s1",
		BootstrappedAt:   "2026-04-01T00:00:00Z",
	}
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}

	mock := platform.NewMock()
	_, result, err := deployPreFlight(context.Background(), mock, "proj-1", stateDir, "app", "app", "prod", "", true, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	if !result.Passed {
		t.Errorf("expected passed with explicit setup=prod, got: %s", result.Summary)
	}
}

func TestDeployPreFlight_EmptyStateDir_ReturnsNil(t *testing.T) {
	t.Parallel()

	_, result, err := deployPreFlight(context.Background(), nil, "", "", "appdev", "appdev", "", "", true, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != nil {
		t.Error("expected nil result when stateDir is empty")
	}
}

func TestDeployPreFlight_NoMeta_ReturnsNil(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	_, result, err := deployPreFlight(context.Background(), nil, "", stateDir, "unknown", "unknown", "", "", true, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != nil {
		t.Error("expected nil result when no ServiceMeta exists")
	}
}

// TestDeployPreFlight_DeployFilesNotCheckedInPreflight is a DM-4 regression
// gate (docs/spec-workflows.md §8 Deploy Modes). Deploy-class-aware
// deployFiles validation lives at the push site in ops.ValidateZeropsYml
// (DM-2 self-deploy enforcement) and at the Zerops builder (post-build
// filesystem existence). The tool-layer pre-flight MUST NOT duplicate
// either — that would violate DM-4's layered-authority invariant and
// re-introduce F3-style false positives. A cherry-pick deployFiles
// pointing at a path absent from the pre-build tree must NOT produce
// an `appdev_deploy_files` check of any kind.
func TestDeployPreFlight_DeployFilesNotCheckedInPreflight(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stateDir := filepath.Join(dir, ".zcp", "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}

	scaffoldServiceYaml(t, dir, "appdev", `zerops:
  - setup: dev
    build:
      base: nodejs@22
      deployFiles: dist
    run:
      start: node index.js
`)

	meta := &workflow.ServiceMeta{
		Hostname:         "appdev",
		Mode:             "dev",
		BootstrapSession: "s1",
		BootstrappedAt:   "2026-04-01T00:00:00Z",
	}
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}

	mock := platform.NewMock()
	_, result, err := deployPreFlight(context.Background(), mock, "proj-1", stateDir, "appdev", "appdev", "", "", true, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	for _, c := range result.Checks {
		if c.Name == "appdev_deploy_files" {
			t.Errorf("pre-flight must NOT emit deploy_files check (DM-4): found %+v", c)
		}
	}
}

// TestDeployPreFlight_ResolvedSetupEchoedBack — v8.85. When the caller
// passes empty `setup` and pre-flight resolves it via role fallback, the
// resolved setup name must be returned so the handler can pass it
// explicitly to zcli. Without this, zcli received an empty --setup flag
// and errored with "Cannot find corresponding setup in zerops.yaml" — the
// session-log-16 L145 failure that forced the agent to self-correct.
func TestDeployPreFlight_ResolvedSetupEchoedBack(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stateDir := filepath.Join(dir, ".zcp", "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// zerops.yaml with BOTH dev and prod — like every recipe ships. An
	// empty setup param with hostname=apidev (role=dev) must resolve to
	// "dev", and the resolver must echo "dev" back.
	scaffoldServiceYaml(t, dir, "apidev", `zerops:
  - setup: dev
    build:
      base: nodejs@22
      deployFiles: [.]
    run:
      start: node dist/main.js
      ports:
        - port: 3000
      envVariables:
        NODE_ENV: development
  - setup: prod
    build:
      base: nodejs@22
      deployFiles: [.]
    run:
      start: node dist/main.js
      ports:
        - port: 3000
      envVariables:
        NODE_ENV: production
`)
	meta := &workflow.ServiceMeta{
		Hostname:         "apidev",
		Mode:             "dev",
		BootstrapSession: "s1",
		BootstrappedAt:   "2026-04-01T00:00:00Z",
	}
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}

	mock := platform.NewMock()
	resolved, result, err := deployPreFlight(context.Background(), mock, "proj-1", stateDir, "apidev", "apidev", "", "", true, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	if !result.Passed {
		t.Fatalf("expected pre-flight to pass; got failures: %+v", result.Checks)
	}
	if resolved.setup != "dev" {
		t.Errorf("expected resolvedSetup=\"dev\" (role-based fallback for hostname=apidev); got %q", resolved.setup)
	}
}

func TestDeployRecordsServesHTTP(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		setup     string
		yaml      string
		wantServe bool
	}{
		{
			name:  "worker_setup_without_ports",
			setup: "worker",
			yaml: `zerops:
  - setup: worker
    build:
      base: php-nginx@8.4
      deployFiles: [.]
    run:
      start: php artisan queue:work
`,
			wantServe: false,
		},
		{
			name:  "web_setup_with_ports",
			setup: "dev",
			yaml: `zerops:
  - setup: dev
    build:
      base: php-nginx@8.4
      deployFiles: [.]
    run:
      ports:
        - port: 80
`,
			wantServe: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			stateDir := filepath.Join(dir, ".zcp", "state")
			if err := os.MkdirAll(stateDir, 0o755); err != nil {
				t.Fatal(err)
			}
			scaffoldServiceYaml(t, dir, "appdev", tt.yaml)
			if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{
				Hostname:         "appdev",
				Mode:             "dev",
				BootstrapSession: "s1",
				BootstrappedAt:   "2026-04-01T00:00:00Z",
			}); err != nil {
				t.Fatal(err)
			}

			resolved, result, err := deployPreFlight(context.Background(), platform.NewMock(), "proj-1", stateDir, "appdev", "appdev", tt.setup, "", true, nil)
			if err != nil {
				t.Fatalf("deployPreFlight: %v", err)
			}
			if result == nil || !result.Passed {
				t.Fatalf("expected pre-flight to pass; result=%+v", result)
			}
			if resolved.setup != tt.setup {
				t.Errorf("resolved setup = %q, want %q", resolved.setup, tt.setup)
			}

			meta, err := workflow.FindServiceMeta(stateDir, "appdev")
			if err != nil {
				t.Fatalf("FindServiceMeta: %v", err)
			}
			if meta == nil {
				t.Fatal("expected service meta")
			}
			serves := meta.ServesHTTPFor("appdev")
			if serves == nil {
				t.Fatal("ServesHTTP = nil, want recorded bool")
			}
			if *serves != tt.wantServe {
				t.Errorf("ServesHTTP = %v, want %v", *serves, tt.wantServe)
			}
		})
	}
}

// TestDeployPreFlight_UnknownSetup_ReturnsRequiresSetupInput — Gate B
// (P4) upgrade. When the caller passes an explicit setup that doesn't
// match any block AND the yaml has multiple setups, preflight returns
// the structured *workflow.ErrRequiresSetupInput so the deploy handler
// projects it into a RequiresSetupInputResponse the agent can recover
// from via set-default-setup (P6) instead of parsing prose.
func TestDeployPreFlight_UnknownSetup_ReturnsRequiresSetupInput(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stateDir := filepath.Join(dir, ".zcp", "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}

	scaffoldServiceYaml(t, dir, "apidev", `zerops:
  - setup: dev
    build:
      base: nodejs@22
      deployFiles: [.]
    run:
      start: node dist/main.js
      ports:
        - port: 3000
      envVariables:
        NODE_ENV: development
  - setup: prod
    build:
      base: nodejs@22
      deployFiles: [.]
    run:
      start: node dist/main.js
      ports:
        - port: 3000
      envVariables:
        NODE_ENV: production
`)
	meta := &workflow.ServiceMeta{
		Hostname:         "apidev",
		Mode:             "dev",
		BootstrapSession: "s1",
		BootstrappedAt:   "2026-04-01T00:00:00Z",
	}
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}

	mock := platform.NewMock()
	_, _, err := deployPreFlight(context.Background(), mock, "proj-1", stateDir, "apidev", "apidev", "apidev", "", true, nil)
	if err == nil {
		t.Fatal("expected ErrRequiresSetupInput, got nil")
	}
	var blocker *workflow.ErrRequiresSetupInput
	if !errors.As(err, &blocker) {
		t.Fatalf("error type: want *workflow.ErrRequiresSetupInput, got %T (%v)", err, err)
	}
	if blocker.TargetHostname != "apidev" {
		t.Errorf("blocker.TargetHostname: got %q, want apidev", blocker.TargetHostname)
	}
	wantAvailable := []string{"dev", "prod"}
	if len(blocker.AvailableSetups) != 2 {
		t.Errorf("blocker.AvailableSetups: got %v, want %v", blocker.AvailableSetups, wantAvailable)
	}
}

// TestDeployPreFlight_CrossDeploy_ReadsFromSourceMount pins the source-mount
// canonical layout for cross-deploy (docs/spec-workflows.md §1132 + §8 E8).
// `zerops_deploy sourceService=appdev targetService=appstage setup=prod` is
// the dev→stage promotion every standard pair runs at first deploy. Yaml
// lives on the source service's mount; preflight MUST resolve it from
// there. Pre-fix (commit c53e86b1, 2026-04-14) preflight searched
// /var/www/<targetHostname>/zerops.yaml and fell back to /var/www/zerops.yaml,
// neither of which the recipe layout populates — every cross-deploy bounced
// off PREFLIGHT_FAILED until the agent manually copied yaml to project root
// (commit e769c9f7 documented that workaround as canonical instead of
// fixing the lookup).
func TestDeployPreFlight_CrossDeploy_ReadsFromSourceMount(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stateDir := filepath.Join(dir, ".zcp", "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Standard-pair recipe layout: yaml lives on the dev (source) mount.
	// Stage's mount stays empty until the cross-deploy lands code there.
	scaffoldServiceYaml(t, dir, "appdev", `zerops:
  - setup: dev
    build:
      base: nodejs@22
      deployFiles: [.]
    run:
      start: node dist/main.js
      ports:
        - port: 3000
      envVariables:
        NODE_ENV: development
  - setup: prod
    build:
      base: nodejs@22
      deployFiles: [./dist]
    run:
      start: node dist/main.js
      ports:
        - port: 3000
      envVariables:
        NODE_ENV: production
`)

	// Pair-keyed meta: one file represents both dev and stage halves
	// (spec-workflows.md §8 E8).
	meta := &workflow.ServiceMeta{
		Hostname:         "appdev",
		Stages:           []topology.StageRef{{Hostname: "appstage"}},
		Mode:             "standard",
		BootstrapSession: "s1",
		BootstrappedAt:   "2026-04-01T00:00:00Z",
	}
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}

	mock := platform.NewMock()
	_, result, err := deployPreFlight(
		context.Background(), mock, "proj-1", stateDir,
		"appdev", "appstage", "prod", "", true,
		nil,
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	if !result.Passed {
		t.Errorf("cross-deploy preflight must succeed with yaml on source mount; got: %s", result.Summary)
		for _, c := range result.Checks {
			if c.Status == statusFail {
				t.Errorf("  fail %s: %s", c.Name, c.Detail)
			}
		}
	}
}

// TestDeployPreFlight_PairAwareStageMetaLookup pins spec-workflows.md §8 E8.
// Stage hostname is a field on the dev meta (one file per pair, not two).
// Reading meta by `appstage` directly (the pre-fix `ReadServiceMeta` path)
// returned nil → preflight bailed out permissively. Switching to
// `FindServiceMeta` resolves the dev meta via StageHostname, and
// `RoleFor("appstage")` returns DeployRoleStage so role-based setup
// resolution maps to "prod" (not "dev").
func TestDeployPreFlight_PairAwareStageMetaLookup(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stateDir := filepath.Join(dir, ".zcp", "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}

	scaffoldServiceYaml(t, dir, "appdev", `zerops:
  - setup: dev
    build:
      base: nodejs@22
      deployFiles: [.]
    run:
      start: node dist/main.js
      ports:
        - port: 3000
      envVariables:
        NODE_ENV: development
  - setup: prod
    build:
      base: nodejs@22
      deployFiles: [./dist]
    run:
      start: node dist/main.js
      ports:
        - port: 3000
      envVariables:
        NODE_ENV: production
`)

	meta := &workflow.ServiceMeta{
		Hostname:         "appdev",
		Stages:           []topology.StageRef{{Hostname: "appstage"}},
		Mode:             "standard",
		BootstrapSession: "s1",
		BootstrappedAt:   "2026-04-01T00:00:00Z",
	}
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}

	mock := platform.NewMock()
	resolved, result, err := deployPreFlight(
		context.Background(), mock, "proj-1", stateDir,
		"appdev", "appstage", "", "", true,
		nil,
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil result (pair-aware meta lookup must resolve dev meta via StageHostname)")
	}
	if !result.Passed {
		t.Fatalf("preflight must pass for stage cross-deploy with pair-keyed meta; got: %s", result.Summary)
	}
	// Empty input setup + stage role must resolve to "prod" — proves
	// RoleFor(target) is being used, not PrimaryRole() (which would have
	// returned dev role and resolved to "dev").
	if resolved.setup != "prod" {
		t.Errorf("expected resolvedSetup=\"prod\" via DeployRoleStage; got %q (RoleFor likely not consulted)", resolved.setup)
	}
}

// TestDeployPreFlight_LocalMode_ReadsFromProjectRoot pins the local-env
// lookup path: when sourceHostname is empty (no per-service SSHFS mount —
// the user's developer box), yaml lives at the project root. This is the
// path `ops.deployLocal` reads from, and the only path that makes sense
// when there are no per-service subdirectories.
func TestDeployPreFlight_LocalMode_ReadsFromProjectRoot(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stateDir := filepath.Join(dir, ".zcp", "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Local layout: yaml at the user's working directory.
	if err := os.WriteFile(filepath.Join(dir, "zerops.yaml"), []byte(`zerops:
  - setup: dev
    build:
      base: nodejs@22
    run:
      start: node index.js
`), 0o600); err != nil {
		t.Fatal(err)
	}

	meta := &workflow.ServiceMeta{
		Hostname:         "appdev",
		Mode:             "dev",
		BootstrapSession: "s1",
		BootstrappedAt:   "2026-04-01T00:00:00Z",
	}
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}

	mock := platform.NewMock()
	_, result, err := deployPreFlight(
		context.Background(), mock, "proj-1", stateDir,
		"", "appdev", "", "", true,
		nil,
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil result")
	}
	if !result.Passed {
		t.Errorf("local-mode preflight must read yaml from project root; got: %s", result.Summary)
	}
}

// TestDeployPreFlight_ContainerMode_NoProjectRootFallback pins the
// container-env contract: when sourceHostname is set, preflight MUST
// resolve yaml from the source mount only — never from the project root.
// A stray `<projectRoot>/zerops.yaml` describes nothing the platform
// understands (the recipe-route scaffold places it on the source mount;
// no other valid layout produces a project-root yaml in container env),
// and silently validating it masked the dev→stage cross-deploy failure
// the e769c9f7 atom documentation papered over.
func TestDeployPreFlight_ContainerMode_NoProjectRootFallback(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stateDir := filepath.Join(dir, ".zcp", "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// A perfectly valid yaml at project root — pre-fix the fallback would
	// have silently used it.
	if err := os.WriteFile(filepath.Join(dir, "zerops.yaml"), []byte(`zerops:
  - setup: dev
    build:
      base: nodejs@22
    run:
      start: node index.js
`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Source-mount directory does not exist (or, equivalently, has no
	// zerops.yaml). Either way the source-mount lookup misses; preflight
	// must NOT silently pick up the project-root yaml.
	meta := &workflow.ServiceMeta{
		Hostname:         "appdev",
		Mode:             "dev",
		BootstrapSession: "s1",
		BootstrappedAt:   "2026-04-01T00:00:00Z",
	}
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}

	mock := platform.NewMock()
	_, result, err := deployPreFlight(
		context.Background(), mock, "proj-1", stateDir,
		"appdev", "appdev", "", "", true,
		nil,
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil || result.Passed {
		t.Fatalf("container-env preflight must NOT fall back to project-root yaml; got: %+v", result)
	}
}

// TestDeployPreFlight_SourceWinsOverProjectRoot pins precedence: when both
// `<projectRoot>/<source>/zerops.yaml` AND `<projectRoot>/zerops.yaml`
// exist, container-env preflight must resolve from the source mount and
// completely ignore the project-root file. Closes a Codex-flagged gap —
// without this pin a future regression that re-introduced "try mount,
// fallback to root" would silently revalidate against the wrong yaml when
// the source mount happens to also have a file.
func TestDeployPreFlight_SourceWinsOverProjectRoot(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stateDir := filepath.Join(dir, ".zcp", "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Source mount yaml — declares only setup "dev". This is what preflight
	// must resolve.
	scaffoldServiceYaml(t, dir, "appdev", `zerops:
  - setup: dev
    build:
      base: nodejs@22
    run:
      start: node index.js
`)

	// Project-root yaml — declares only setup "prod". If preflight ever
	// fell back here, calling with empty setup + dev role would still pass
	// (resolves to "dev" — absent in this file → setup_fail). The pass
	// below proves preflight read the SOURCE file, not the root file.
	if err := os.WriteFile(filepath.Join(dir, "zerops.yaml"), []byte(`zerops:
  - setup: prod
    build:
      base: nodejs@22
    run:
      start: node dist/main.js
`), 0o600); err != nil {
		t.Fatal(err)
	}

	meta := &workflow.ServiceMeta{
		Hostname:         "appdev",
		Mode:             "dev",
		BootstrapSession: "s1",
		BootstrappedAt:   "2026-04-01T00:00:00Z",
	}
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}

	mock := platform.NewMock()
	resolved, result, err := deployPreFlight(
		context.Background(), mock, "proj-1", stateDir,
		"appdev", "appdev", "", "", true,
		nil,
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil || !result.Passed {
		t.Fatalf("preflight must pass against source-mount yaml; got: %+v", result)
	}
	// Empty input setup + DeployRoleDev would resolve to "dev". The source
	// yaml has "dev"; the root yaml does not. Resolved="dev" proves source
	// won; resolved="" or anything else means root yaml was read.
	if resolved.setup != "dev" {
		t.Errorf("resolvedSetup=%q, want %q — preflight likely read project-root yaml instead of source mount", resolved.setup, "dev")
	}
}

// TestDeployPreFlight_CrossDeploy_LegacyRootLayoutRejected pins the
// negative cross-deploy case: source=appdev, target=appstage, yaml ONLY at
// `<projectRoot>/zerops.yaml` (the legacy / e769c9f7-doctrine layout) must
// FAIL — never silently succeed off the wrong file. The existing
// `_NoProjectRootFallback` test covers self-deploy; this one closes the
// cross-deploy variant.
func TestDeployPreFlight_CrossDeploy_LegacyRootLayoutRejected(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stateDir := filepath.Join(dir, ".zcp", "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Legacy layout: yaml only at project root, with both setups.
	if err := os.WriteFile(filepath.Join(dir, "zerops.yaml"), []byte(`zerops:
  - setup: dev
    build:
      base: nodejs@22
    run:
      start: node index.js
  - setup: prod
    build:
      base: nodejs@22
    run:
      start: node dist/main.js
`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Standard pair meta — preflight resolves stage role correctly, so the
	// only thing that can fail is yaml lookup itself.
	meta := &workflow.ServiceMeta{
		Hostname:         "appdev",
		Stages:           []topology.StageRef{{Hostname: "appstage"}},
		Mode:             "standard",
		BootstrapSession: "s1",
		BootstrappedAt:   "2026-04-01T00:00:00Z",
	}
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}

	mock := platform.NewMock()
	_, result, err := deployPreFlight(
		context.Background(), mock, "proj-1", stateDir,
		"appdev", "appstage", "prod", "", true,
		nil,
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil || result.Passed {
		t.Fatalf("cross-deploy preflight must fail with yaml only at project root (legacy e769c9f7 layout); got: %+v", result)
	}
}

// TestDeployPreFlight_LocalMode_WorkingDirOverridesProjectRoot pins the
// advertised `workingDir` parameter contract for local-environment deploys.
// When the agent passes workingDir explicitly, preflight checks the yaml
// at THAT directory — not at the state-derived projectRoot. End-to-end
// consistency: ops.DeployLocal already reads from workingDir at deploy
// time; without this gate preflight would silently validate (or reject)
// a different file than the deploy actually uses.
func TestDeployPreFlight_LocalMode_WorkingDirOverridesProjectRoot(t *testing.T) {
	t.Parallel()

	// projectRoot has a yaml that would PASS validation; workingDir has
	// no yaml at all. Pre-fix preflight read projectRoot and falsely
	// reported PASS for a deploy whose workingDir was empty.
	projectRoot := t.TempDir()
	stateDir := filepath.Join(projectRoot, ".zcp", "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectRoot, "zerops.yaml"), []byte(`zerops:
  - setup: dev
    build:
      base: nodejs@22
    run:
      start: node index.js
`), 0o600); err != nil {
		t.Fatal(err)
	}

	// workingDir is a separate temp dir with NO yaml.
	workingDir := t.TempDir()

	meta := &workflow.ServiceMeta{
		Hostname:         "appdev",
		Mode:             "dev",
		BootstrapSession: "s1",
		BootstrappedAt:   "2026-04-01T00:00:00Z",
	}
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}

	mock := platform.NewMock()
	_, result, err := deployPreFlight(
		context.Background(), mock, "proj-1", stateDir,
		"", "appdev", "", workingDir, true,
		nil,
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil || result.Passed {
		t.Fatalf("preflight must FAIL when workingDir has no yaml — even if projectRoot has one (single-source contract); got: %+v", result)
	}
	// The error must name the workingDir path so the user can fix the right
	// file. Pointing at projectRoot would be misleading.
	if len(result.Checks) == 0 || !containsString(result.Checks[0].Detail, workingDir) {
		t.Errorf("preflight failure must name the workingDir path %q in the detail; got: %+v", workingDir, result.Checks)
	}
}

// TestDeployPreFlight_LocalMode_WorkingDirHasYaml_PassesEvenIfProjectRootEmpty
// is the symmetric positive case: workingDir holds a valid yaml; projectRoot
// holds nothing. Pre-fix this scenario failed (preflight checked projectRoot
// and reported missing yaml even though the deploy would have succeeded).
func TestDeployPreFlight_LocalMode_WorkingDirHasYaml_PassesEvenIfProjectRootEmpty(t *testing.T) {
	t.Parallel()

	projectRoot := t.TempDir() // no yaml here
	stateDir := filepath.Join(projectRoot, ".zcp", "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}

	workingDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workingDir, "zerops.yaml"), []byte(`zerops:
  - setup: dev
    build:
      base: nodejs@22
    run:
      start: node index.js
`), 0o600); err != nil {
		t.Fatal(err)
	}

	meta := &workflow.ServiceMeta{
		Hostname:         "appdev",
		Mode:             "dev",
		BootstrapSession: "s1",
		BootstrappedAt:   "2026-04-01T00:00:00Z",
	}
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}

	mock := platform.NewMock()
	_, result, err := deployPreFlight(
		context.Background(), mock, "proj-1", stateDir,
		"", "appdev", "", workingDir, true,
		nil,
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil || !result.Passed {
		t.Fatalf("preflight must PASS when workingDir has a valid yaml (regardless of projectRoot); got: %+v", result)
	}
}

// TestDeployPreFlight_LocalMode_EmptyWorkingDir_FallsBackToProjectRoot
// keeps the legacy "ZCP invoked from repo root" convenience working. When
// no workingDir is passed, preflight falls back to projectRoot. Existing
// users who run ZCP from their repo root (the common case) see no change.
func TestDeployPreFlight_LocalMode_EmptyWorkingDir_FallsBackToProjectRoot(t *testing.T) {
	t.Parallel()

	projectRoot := t.TempDir()
	stateDir := filepath.Join(projectRoot, ".zcp", "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projectRoot, "zerops.yaml"), []byte(`zerops:
  - setup: dev
    build:
      base: nodejs@22
    run:
      start: node index.js
`), 0o600); err != nil {
		t.Fatal(err)
	}

	meta := &workflow.ServiceMeta{
		Hostname:         "appdev",
		Mode:             "dev",
		BootstrapSession: "s1",
		BootstrappedAt:   "2026-04-01T00:00:00Z",
	}
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}

	mock := platform.NewMock()
	_, result, err := deployPreFlight(
		context.Background(), mock, "proj-1", stateDir,
		"", "appdev", "", "", true, nil, // workingDir empty → fallback to projectRoot
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result == nil || !result.Passed {
		t.Fatalf("preflight must PASS with empty workingDir + valid projectRoot yaml (fallback contract); got: %+v", result)
	}
}

func containsString(haystack, needle string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return len(needle) == 0
}

// TestPreflightEnvUnresolved — a `${NAME}` in run.envVariables that nothing
// resolves (not an entry of the service, its own value, a Shared value, a
// platform key, nor `${host_KEY}`) reaches the app as the literal text: a
// broken-at-runtime config, so it FAILs like the other env checks; a read
// that could not confirm it WARNs (pass + detail), never FAILs.
func TestPreflightEnvUnresolved(t *testing.T) {
	t.Parallel()
	app := platform.ServiceStack{ID: "svc-app", Name: "app", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
		ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"},
		ActiveAppVersion:     &platform.ActiveAppVersionDigest{ID: "av-app"}}
	db := platform.ServiceStack{ID: "svc-db", Name: "db", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"),
		ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "postgresql@17"}}
	tests := []struct {
		name       string
		value      string
		mock       func(*platform.Mock) *platform.Mock
		wantStatus string
		wantDetail []string
	}{
		{name: "Shared value", value: "${STRIPE}", wantStatus: statusPass},
		{name: "own value", value: "${APP_KEY_SECRET}", wantStatus: statusPass},
		{name: "another entry", value: "${NODE_ENV}-x", wantStatus: statusPass},
		{name: "platform key on the rows", value: "${hostname}", wantStatus: statusPass},
		{name: "platform key not on the rows", value: "https://${zeropsSubdomain}", wantStatus: statusPass},
		{name: "another service's key is the env_refs check's", value: "${db_pasword}", wantStatus: statusPass},
		{name: "self-shadow is the self-shadow check's", value: "${URL}", wantStatus: statusPass},
		{name: "literal", value: "plain", wantStatus: statusPass},
		{name: "nothing resolves", value: "${STRIPE_KEY}", wantStatus: statusFail, wantDetail: []string{"URL: ${STRIPE_KEY}", "literal"}},
		{
			name:  "own rows unreadable",
			value: "${STRIPE_KEY}",
			mock: func(m *platform.Mock) *platform.Mock {
				return m.WithError("GetServiceEnv", errors.New("vpn down"))
			},
			wantStatus: statusPass,
			wantDetail: []string{"unverified"},
		},
		{
			name:  "Shared rows unreadable",
			value: "${STRIPE_KEY}",
			mock: func(m *platform.Mock) *platform.Mock {
				return m.WithError("GetProjectEnv", errors.New("vpn down"))
			},
			wantStatus: statusPass,
			wantDetail: []string{"unverified"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			entry := &ops.ZeropsYmlEntry{Setup: "app"}
			entry.Run.EnvVariables = map[string]string{"URL": tt.value, "NODE_ENV": "production"}
			mock := platform.NewMock().
				WithProject(&platform.Project{ID: "proj-1", Name: "test", Status: "ACTIVE"}).
				WithServices([]platform.ServiceStack{app, db}).
				WithProjectEnv([]platform.ProjectEnvVar{{ID: "p1", Key: "STRIPE", Content: "x"}}).
				WithServiceEnv("svc-app", []platform.ServiceEnvVar{
					{ID: "u1", Key: "hostname", Content: "app", Type: platform.ServiceEnvSystem},
					{ID: "u2", Key: "APP_KEY_SECRET", Content: "y", Sensitive: true},
				})
			if tt.mock != nil {
				mock = tt.mock(mock)
			}
			check := preflightEnvUnresolved(context.Background(), mock, "proj-1", "app", entry)
			if check.Name != "app_env_unresolved" {
				t.Errorf("name = %q", check.Name)
			}
			if check.Status != tt.wantStatus {
				t.Errorf("status = %q, want %q (detail: %q)", check.Status, tt.wantStatus, check.Detail)
			}
			for _, want := range tt.wantDetail {
				if !strings.Contains(check.Detail, want) {
					t.Errorf("detail misses %q: %q", want, check.Detail)
				}
			}
		})
	}
}
