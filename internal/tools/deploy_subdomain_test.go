// Tests for: deploy_subdomain.go — post-deploy subdomain auto-enable.
//
// Verifies the deploy handler hook that activates the L7 route on first
// deploy for dev/stage/simple/standard/local-stage modes. Phase 1 of the
// foundation fix (plans/subdomain-auto-enable-foundation-fix-2026-05-03.md)
// rewrote the predicate to drop broken DTO checks; the test suite here
// covers the new mode-allowlist + IsSystem() defensive guard, and the
// caller-side serviceStackIsNotHttp benign-skip classification.

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

const (
	autoEnableTestHostname  = "app"
	autoEnableTestServiceID = "svc-1"
)

// autoEnableTestMock builds a mock with the default single-service
// fixture matching real platform pre-enable state. subdomainOn controls
// platform-side SubdomainAccess (which the platform sets only after a
// successful EnableSubdomainAccess call — see live evidence in plans/
// subdomain-auto-enable-foundation-fix-2026-05-03.md §2.2).
//
// Default port HTTPSupport=false: the platform's HttpRouting field (mapped
// to ZCP's HTTPSupport) only flips true alongside subdomain enable, NOT from
// the deployed zerops.yaml's ports[].httpSupport. The new predicate doesn't
// consult Ports[].HTTPSupport at all, so this fixture default matches reality
// and predicate truth values stay correct.
func autoEnableTestMock(t *testing.T, subdomainOn bool) *platform.Mock {
	t.Helper()
	return autoEnableTestMockWithType(t, subdomainOn, "")
}

// autoEnableTestMockWithType is autoEnableTestMock with an explicit service
// type version (e.g. "nodejs@22", "nginx@1.22", "php-nginx@8.4"). Used by
// deferred-start probe-skip tests where the runtime class derived from
// the type version drives whether the HTTP probe fires.
func autoEnableTestMockWithType(t *testing.T, subdomainOn bool, typeVersion string) *platform.Mock {
	t.Helper()
	svc := platform.ServiceStack{
		ID:              autoEnableTestServiceID,
		Name:            autoEnableTestHostname,
		ProjectID:       "proj-1",
		SubdomainAccess: subdomainOn,
		Ports:           []platform.Port{{Port: 3000, Protocol: "tcp", Scheme: "http"}},
		ServiceStackTypeInfo: platform.ServiceTypeInfo{
			ServiceStackTypeCategoryName: "USER",
			ServiceStackTypeVersionName:  typeVersion,
		},
	}
	return platform.NewMock().
		WithServices([]platform.ServiceStack{svc}).
		WithService(&svc).
		WithProject(&platform.Project{
			ID: "proj-1", Name: "test", Status: "ACTIVE",
			SubdomainHost: "abc1.prg1.zerops.app",
		}).
		WithProcess(&platform.Process{
			ID:     "proc-subdomain-enable-" + autoEnableTestServiceID,
			Status: platform.ProcessStatusFinished,
		})
}

// systemStackMock builds a mock with a system-category service (BUILD,
// CORE, etc.) so the IsSystem() defensive guard can be pinned.
func systemStackMock(t *testing.T, category string) *platform.Mock {
	t.Helper()
	svc := platform.ServiceStack{
		ID:        autoEnableTestServiceID,
		Name:      autoEnableTestHostname,
		ProjectID: "proj-1",
		Ports:     []platform.Port{{Port: 3000, Protocol: "tcp", Scheme: "http"}},
		ServiceStackTypeInfo: platform.ServiceTypeInfo{
			ServiceStackTypeCategoryName: category,
		},
	}
	return platform.NewMock().
		WithServices([]platform.ServiceStack{svc}).
		WithService(&svc).
		WithProject(&platform.Project{
			ID: "proj-1", Name: "test", Status: "ACTIVE",
			SubdomainHost: "abc1.prg1.zerops.app",
		})
}

// notHTTPErrorMock builds a mock that fails EnableSubdomainAccess with the
// platform's serviceStackIsNotHttp apiCode — pins the F8 / worker case
// where the predicate fires enable but the platform rejects "not HTTP shape".
func notHTTPErrorMock(t *testing.T) *platform.Mock {
	t.Helper()
	mock := autoEnableTestMock(t, false)
	mock.WithError("EnableSubdomainAccess", &platform.PlatformError{
		Code:    platform.ErrAPIError,
		Message: "Service stack is not http or https",
		APICode: apiCodeServiceStackIsNotHTTP,
	})
	return mock
}

func writeMeta(t *testing.T, dir string, mode topology.Mode) {
	t.Helper()
	if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{
		Hostname:         autoEnableTestHostname,
		Mode:             mode,
		BootstrapSession: "sess1",
		BootstrappedAt:   "2026-04-22",
	}); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
}

// --- Predicate tests (serviceEligibleForSubdomain) -------------------------

func TestServiceEligible_NoMeta_NonSystem_True(t *testing.T) {
	t.Parallel()
	mock := autoEnableTestMock(t, false)
	svc, ok, _ := serviceEligibleForSubdomain(context.Background(), mock, nil, "proj-1", "app")
	if !ok {
		t.Error("no meta + USER-category service should be eligible (recipe-authoring / manual import path)")
	}
	if svc == nil {
		t.Error("eligible path must return the looked-up service for downstream classification")
	}
}

func TestServiceEligible_NoMeta_SystemStack_False(t *testing.T) {
	t.Parallel()
	for _, category := range []string{"BUILD", "CORE", "INTERNAL", "PREPARE_RUNTIME", "HTTP_L7_BALANCER"} {
		t.Run(category, func(t *testing.T) {
			t.Parallel()
			mock := systemStackMock(t, category)
			svc, ok, _ := serviceEligibleForSubdomain(context.Background(), mock, nil, "proj-1", "app")
			if ok {
				t.Errorf("system-category %q should be ineligible (defensive guard)", category)
			}
			if svc != nil {
				t.Errorf("ineligible path must return nil service; got %+v", svc)
			}
		})
	}
}

func TestServiceEligible_MetaMode_AllowList_NonSystem_True(t *testing.T) {
	t.Parallel()
	for _, mode := range []topology.Mode{
		topology.PlanModeDev,
		topology.PlanModeStandard,
		topology.ModeStage,
		topology.PlanModeSimple,
		topology.PlanModeLocalStage,
	} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			meta := &workflow.ServiceMeta{Hostname: autoEnableTestHostname, Mode: mode}
			mock := autoEnableTestMock(t, false)
			if _, ok, _ := serviceEligibleForSubdomain(context.Background(), mock, meta, "proj-1", "app"); !ok {
				t.Errorf("mode %q should be eligible", mode)
			}
		})
	}
}

func TestServiceEligible_LocalOnly_False(t *testing.T) {
	t.Parallel()
	meta := &workflow.ServiceMeta{Hostname: autoEnableTestHostname, Mode: topology.ModeLocalOnly}
	mock := autoEnableTestMock(t, false)
	if _, ok, _ := serviceEligibleForSubdomain(context.Background(), mock, meta, "proj-1", "app"); ok {
		t.Error("local-only mode must be ineligible (no Zerops runtime to route to)")
	}
}

func TestServiceEligible_UnknownMode_False(t *testing.T) {
	t.Parallel()
	meta := &workflow.ServiceMeta{Hostname: autoEnableTestHostname, Mode: topology.Mode("production-future")}
	mock := autoEnableTestMock(t, false)
	if _, ok, _ := serviceEligibleForSubdomain(context.Background(), mock, meta, "proj-1", "app"); ok {
		t.Error("unknown mode must default to ineligible (future-proof: explicit opt-in via modeAllowsSubdomain switch)")
	}
}

func TestServiceEligible_EmptyMode_NonSystem_True(t *testing.T) {
	t.Parallel()
	meta := &workflow.ServiceMeta{Hostname: autoEnableTestHostname} // Mode left empty
	mock := autoEnableTestMock(t, false)
	if _, ok, _ := serviceEligibleForSubdomain(context.Background(), mock, meta, "proj-1", "app"); !ok {
		t.Error("empty Mode should be permissive (recipe-authoring scaffold path)")
	}
}

func TestServiceEligible_LookupFails_False(t *testing.T) {
	t.Parallel()
	mock := autoEnableTestMock(t, false).WithError("ListServicesDirect", &platform.PlatformError{
		Code:    platform.ErrAPIError,
		Message: "transient lookup failure",
	})
	if _, ok, _ := serviceEligibleForSubdomain(context.Background(), mock, nil, "proj-1", "app"); ok {
		t.Error("LookupService failure should soft-fail to ineligible")
	}
}

// --- ensurePublicAccess tests (S7 — O3/E9) ---------------------------------

func TestEnsurePublicAccess_AutoFirstDeploy_EnablesAndStamps(t *testing.T) {
	restore := ops.OverrideHTTPReadyConfigForTest(1*time.Millisecond, 50*time.Millisecond)
	defer restore()

	dir := t.TempDir()
	writeMeta(t, dir, topology.PlanModeDev)

	mock := autoEnableTestMock(t, false /* subdomain off — fresh enable */)
	result := &ops.DeployResult{TargetService: "app", TargetServiceID: "svc-1"}

	ensurePublicAccess(context.Background(), mock, okHTTP, "proj-1", dir, "app", result)

	if !result.SubdomainAccessEnabled {
		t.Error("SubdomainAccessEnabled: want true, got false")
	}
	if mock.CallCounts["EnableSubdomainAccess"] != 1 {
		t.Errorf("EnableSubdomainAccess calls: want 1, got %d", mock.CallCounts["EnableSubdomainAccess"])
	}

	meta, err := workflow.FindServiceMeta(dir, "app")
	if err != nil {
		t.Fatalf("FindServiceMeta: %v", err)
	}
	rec := meta.PublicAccessFor("app")
	if rec.SubdomainEnabledByZcpAt == "" {
		t.Error("PublicAccessFor(app).SubdomainEnabledByZcpAt: want non-empty stamp after auto-enable")
	}
}

// TestEnsurePublicAccess_FirstEnable_MultiPort_ReportsTheHTTPPortURL: a
// service whose first port is not HTTP (mailpit: SMTP 1025, web UI 8025)
// reports the subdomain URL of its HTTP port after the first enable — every
// port has its own address, and the first one is not served over HTTP.
func TestEnsurePublicAccess_FirstEnable_MultiPort_ReportsTheHTTPPortURL(t *testing.T) {
	restore := ops.OverrideHTTPReadyConfigForTest(1*time.Millisecond, 50*time.Millisecond)
	defer restore()

	dir := t.TempDir()
	writeMeta(t, dir, topology.PlanModeSimple)

	mock := autoEnableTestMock(t, false)
	svc := platform.ServiceStack{
		ID: autoEnableTestServiceID, Name: autoEnableTestHostname, ProjectID: "proj-1",
		Ports:                []platform.Port{{Port: 1025, Protocol: "tcp", Scheme: "tcp"}, {Port: 8025, Protocol: "tcp", Scheme: "http"}},
		ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeCategoryName: "USER"},
	}
	mock.WithServices([]platform.ServiceStack{svc}).WithService(&svc)
	result := &ops.DeployResult{TargetService: "app", TargetServiceID: "svc-1"}

	ensurePublicAccess(context.Background(), mock, okHTTP, "proj-1", dir, "app", result)

	if want := "https://app-abc1-8025.prg1.zerops.app"; result.SubdomainURL != want {
		t.Errorf("SubdomainURL = %q, want %q (the HTTP port's address)", result.SubdomainURL, want)
	}
}

// writeMetaWithPublicAccess is writeMeta plus a pre-recorded public-access
// record for autoEnableTestHostname — used by PA-2/PA-3 tests that need a
// prior stamp or intent already on disk.
func writeMetaWithPublicAccess(t *testing.T, dir string, mode topology.Mode, rec topology.PublicAccessRecord) {
	t.Helper()
	if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{
		Hostname:         autoEnableTestHostname,
		Mode:             mode,
		BootstrapSession: "sess1",
		BootstrappedAt:   "2026-04-22",
		PublicAccess:     map[string]topology.PublicAccessRecord{autoEnableTestHostname: rec},
	}); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
}

// TestEnsurePublicAccess_Stamped_UserDisabled_NeverReenables pins PA-2: once
// zcp has auto-enabled a subdomain (stamp set), observing it off on a later
// call means the USER switched it off — zcp must never re-enable, and the
// persisted intent flips from auto to none so a future call stays silent.
func TestEnsurePublicAccess_Stamped_UserDisabled_NeverReenables(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeMetaWithPublicAccess(t, dir, topology.PlanModeDev, topology.PublicAccessRecord{
		Intent:                  topology.PublicAccessAuto,
		SubdomainEnabledByZcpAt: "2026-04-22T00:00:00Z",
	})

	mock := autoEnableTestMock(t, false /* subdomain currently off — user switched it off */)
	result := &ops.DeployResult{TargetService: "app", TargetServiceID: "svc-1"}

	ensurePublicAccess(context.Background(), mock, okHTTP, "proj-1", dir, "app", result)

	if mock.CallCounts["EnableSubdomainAccess"] != 0 {
		t.Errorf("EnableSubdomainAccess calls: want 0 (PA-2 — never re-enable), got %d", mock.CallCounts["EnableSubdomainAccess"])
	}

	meta, err := workflow.FindServiceMeta(dir, "app")
	if err != nil {
		t.Fatalf("FindServiceMeta: %v", err)
	}
	if got := meta.PublicAccessFor("app").Intent; got != topology.PublicAccessNone {
		t.Errorf("Intent = %q, want %q (PA-2 reconcile)", got, topology.PublicAccessNone)
	}
}

// TestEnsurePublicAccess_CustomDomain_NoEnable_IntentDomain pins PA-3: a
// domain routed to this service wins over auto-enable, the answer shows it,
// and the record keeps the person's intent.
func TestEnsurePublicAccess_CustomDomain_NoEnable_IntentDomain(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeMeta(t, dir, topology.PlanModeDev)

	mock := autoEnableTestMock(t, false).WithPublicHTTPRoutings(platform.PublicHTTPRouting{
		ID:      "routing-1",
		Domains: []platform.PublicHTTPDomain{{Name: "example.com"}},
		Locations: []platform.PublicHTTPLocation{
			{Path: "/", Port: 3000, ServiceID: autoEnableTestServiceID},
		},
	})
	result := &ops.DeployResult{TargetService: "app", TargetServiceID: "svc-1"}

	ensurePublicAccess(context.Background(), mock, okHTTP, "proj-1", dir, "app", result)

	if mock.CallCounts["EnableSubdomainAccess"] != 0 {
		t.Errorf("EnableSubdomainAccess calls: want 0 (PA-3 — domains win), got %d", mock.CallCounts["EnableSubdomainAccess"])
	}

	meta, err := workflow.FindServiceMeta(dir, "app")
	if err != nil {
		t.Fatalf("FindServiceMeta: %v", err)
	}
	if got := meta.PublicAccessFor("app").Intent; got != topology.PublicAccessAuto || result.PublicAccess.Intent != string(topology.PublicAccessDomain) {
		t.Errorf("recorded %q, shown %q, want auto and domain (PA-3)", got, result.PublicAccess.Intent)
	}
}

// TestEnsurePublicAccess_DeferredStartNoListener_SkipsWithoutStamp pins the
// deploy-hook half of the two-hook design: a dev-mode dynamic runtime has no
// listener until `zerops_dev_server action=start` runs, so the DEPLOYED-
// result hook must NOT auto-enable (no listener ⇒ ShouldAutoEnableSubdomain
// is false) — the second hook (dev-server start, S7 dev_server.go) is the
// one that fires once a listener actually exists.
func TestEnsurePublicAccess_DeferredStartNoListener_SkipsWithoutStamp(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeMeta(t, dir, topology.PlanModeDev)

	mock := autoEnableTestMockWithType(t, false, "nodejs@22")
	result := &ops.DeployResult{TargetService: "app", TargetServiceID: "svc-1"}

	ensurePublicAccess(context.Background(), mock, okHTTP, "proj-1", dir, "app", result)

	if mock.CallCounts["EnableSubdomainAccess"] != 0 {
		t.Errorf("EnableSubdomainAccess calls: want 0 (deferred-start — no listener yet), got %d", mock.CallCounts["EnableSubdomainAccess"])
	}
	if result.SubdomainAccessEnabled {
		t.Error("SubdomainAccessEnabled: want false, got true")
	}

	meta, err := workflow.FindServiceMeta(dir, "app")
	if err != nil {
		t.Fatalf("FindServiceMeta: %v", err)
	}
	if got := meta.PublicAccessFor("app").SubdomainEnabledByZcpAt; got != "" {
		t.Errorf("SubdomainEnabledByZcpAt = %q, want empty (no stamp without a listener)", got)
	}
}

// TestEnsurePublicAccess_NotHTTP_BenignSkip_NoStamp pins the caller-side
// serviceStackIsNotHttp classification for the new entry point: worker /
// non-HTTP stacks eat one wasted enable attempt (the platform is the source
// of truth on "is this HTTP-shaped?"), get no warning, and — new for
// E9 — no stamp, since the attempt didn't actually enable anything.
func TestEnsurePublicAccess_NotHTTP_BenignSkip_NoStamp(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeMeta(t, dir, topology.PlanModeDev)

	mock := notHTTPErrorMock(t)
	result := &ops.DeployResult{TargetService: "app", TargetServiceID: "svc-1"}

	ensurePublicAccess(context.Background(), mock, okHTTP, "proj-1", dir, "app", result)

	if result.SubdomainAccessEnabled {
		t.Error("serviceStackIsNotHttp must NOT set SubdomainAccessEnabled")
	}
	for _, w := range result.Warnings {
		if strings.Contains(w, "subdomain") {
			t.Errorf("serviceStackIsNotHttp must NOT surface a subdomain warning (benign signal); got %q", w)
		}
	}
	if mock.CallCounts["EnableSubdomainAccess"] != 1 {
		t.Errorf("EnableSubdomainAccess calls: want 1 (caller attempts then classifies response), got %d",
			mock.CallCounts["EnableSubdomainAccess"])
	}

	meta, err := workflow.FindServiceMeta(dir, "app")
	if err != nil {
		t.Fatalf("FindServiceMeta: %v", err)
	}
	if got := meta.PublicAccessFor("app").SubdomainEnabledByZcpAt; got != "" {
		t.Errorf("SubdomainEnabledByZcpAt = %q, want empty (benign skip must not stamp)", got)
	}
}

// --- more ensurePublicAccess tests (carried over from maybeAutoEnableSubdomain,
// still valid under the O3/E9 design) ---------------------------------------

func TestEnsurePublicAccess_AlreadyEnabled_SetsURL_NoAPICall(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeMeta(t, dir, topology.PlanModeStandard)

	mock := autoEnableTestMock(t, true /* subdomain already on */)
	result := &ops.DeployResult{TargetService: "app", TargetServiceID: "svc-1"}

	ensurePublicAccess(context.Background(), mock, okHTTP, "proj-1", dir, "app", result)

	if !result.SubdomainAccessEnabled {
		t.Error("SubdomainAccessEnabled: want true on already-on, got false")
	}
	if result.SubdomainURL == "" {
		t.Error("SubdomainURL: want non-empty (URL resolved from observed state), got empty")
	}
	// Core invariant: ops.Subdomain.Enable check-before-mutate skips the
	// API call when subdomain is already active — and ensurePublicAccess
	// doesn't even attempt an enable once obs.Observed.Subdomain is on.
	if mock.CallCounts["EnableSubdomainAccess"] != 0 {
		t.Errorf("EnableSubdomainAccess calls: want 0 (already-on), got %d", mock.CallCounts["EnableSubdomainAccess"])
	}
}

func TestEnsurePublicAccess_AlreadyEnabled_SkipsHTTPProbe(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeMeta(t, dir, topology.PlanModeDev)

	mock := autoEnableTestMock(t, true /* already on */)

	// HTTPDoer that counts calls so we can verify it was NOT invoked.
	doer := &countingDoer{status: http.StatusOK}
	result := &ops.DeployResult{TargetService: "app", TargetServiceID: "svc-1"}
	ensurePublicAccess(context.Background(), mock, doer, "proj-1", dir, "app", result)

	if doer.calls != 0 {
		t.Errorf("HTTP probe must be skipped on already_enabled; got %d calls", doer.calls)
	}
}

func TestEnsurePublicAccess_OtherError_AddsWarning(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeMeta(t, dir, topology.PlanModeDev)

	mock := autoEnableTestMock(t, false)
	mock.WithError("EnableSubdomainAccess", &platform.PlatformError{
		Code:    platform.ErrAPIError,
		Message: "transient platform failure",
		APICode: "someOtherApiCode",
	})
	result := &ops.DeployResult{TargetService: "app", TargetServiceID: "svc-1"}

	ensurePublicAccess(context.Background(), mock, okHTTP, "proj-1", dir, "app", result)

	if result.SubdomainAccessEnabled {
		t.Error("must NOT set SubdomainAccessEnabled when enable failed")
	}
	if len(result.Warnings) == 0 {
		t.Fatal("want warnings populated on non-benign enable failure")
	}
	found := false
	for _, w := range result.Warnings {
		if strings.Contains(w, "auto-enable subdomain failed") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("Warnings must include auto-enable failure; got %v", result.Warnings)
	}
}

func TestEnsurePublicAccess_LocalOnlyMode_NoEnableCall(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeMeta(t, dir, topology.PlanModeLocalOnly)

	mock := autoEnableTestMock(t, false)
	result := &ops.DeployResult{TargetService: "app", TargetServiceID: "svc-1"}

	ensurePublicAccess(context.Background(), mock, okHTTP, "proj-1", dir, "app", result)

	if result.SubdomainAccessEnabled {
		t.Error("local-only mode must skip auto-enable (no Zerops runtime to route to)")
	}
	if mock.CallCounts["EnableSubdomainAccess"] != 0 {
		t.Errorf("EnableSubdomainAccess calls: want 0 (local-only mode rejected at predicate), got %d",
			mock.CallCounts["EnableSubdomainAccess"])
	}
}

func TestEnsurePublicAccess_NoMeta_SystemService_NoEnableCall(t *testing.T) {
	t.Parallel()
	dir := t.TempDir() // no meta

	mock := systemStackMock(t, "BUILD")
	result := &ops.DeployResult{TargetService: "app", TargetServiceID: "svc-1"}
	ensurePublicAccess(context.Background(), mock, okHTTP, "proj-1", dir, "app", result)

	if result.SubdomainAccessEnabled {
		t.Error("system-category service should skip auto-enable")
	}
	if mock.CallCounts["EnableSubdomainAccess"] != 0 {
		t.Errorf("EnableSubdomainAccess calls: want 0 (IsSystem defensive guard), got %d",
			mock.CallCounts["EnableSubdomainAccess"])
	}
}

func TestEnsurePublicAccess_AllEligibleModes_TriggerEnable(t *testing.T) {
	// t.Parallel omitted at the top level so the Override helper's config
	// mutation doesn't interleave with sibling tests in the package.
	restore := ops.OverrideHTTPReadyConfigForTest(1*time.Millisecond, 50*time.Millisecond)
	defer restore()

	cases := []struct {
		name string
		mode topology.Mode
		want bool
	}{
		{"Dev", topology.PlanModeDev, true},
		{"Standard", topology.PlanModeStandard, true},
		{"Stage", topology.ModeStage, true},
		{"Simple", topology.PlanModeSimple, true},
		{"LocalStage", topology.PlanModeLocalStage, true},
		{"LocalOnly", topology.PlanModeLocalOnly, false},
		{"Unknown", topology.Mode("production-future"), false}, // future-proof
		{"Empty", topology.Mode(""), true},                     // permissive: recipe-authoring path
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeMeta(t, dir, tc.mode)

			mock := autoEnableTestMock(t, false)
			result := &ops.DeployResult{TargetService: "app", TargetServiceID: "svc-1"}
			ensurePublicAccess(context.Background(), mock, okHTTP, "proj-1", dir, "app", result)

			if result.SubdomainAccessEnabled != tc.want {
				t.Errorf("mode %q: SubdomainAccessEnabled = %v, want %v", tc.mode, result.SubdomainAccessEnabled, tc.want)
			}
		})
	}
}

// Regression pin for the E8 pair-keyed invariant: stage cross-deploy must
// resolve the meta via FindServiceMeta (dev-pair-keyed) and auto-enable
// when meta.Mode is in the allow-list. meta.FirstDeployedAt is stamped on
// the dev half and useless as a first-deploy signal for stage; the new
// design doesn't read it — predicate fires Enable, platform classifies.
func TestEnsurePublicAccess_StageCrossDeploy_EnablesForStage(t *testing.T) {
	restore := ops.OverrideHTTPReadyConfigForTest(1*time.Millisecond, 50*time.Millisecond)
	defer restore()

	dir := t.TempDir()
	// Pair meta keyed by dev, StageHostname set.
	if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{
		Hostname:         "appdev",
		Stages:           []topology.StageRef{{Hostname: "appstage"}},
		Mode:             topology.PlanModeStandard,
		BootstrapSession: "sess1",
		BootstrappedAt:   "2026-04-22",
		FirstDeployedAt:  "2026-04-22", // dev already deployed; stage hasn't
	}); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}

	stageSvc := platform.ServiceStack{
		ID:        "svc-stage",
		Name:      "appstage",
		ProjectID: "proj-1",
		Ports:     []platform.Port{{Port: 3000, Protocol: "tcp", Scheme: "http"}},
		ServiceStackTypeInfo: platform.ServiceTypeInfo{
			ServiceStackTypeCategoryName: "USER",
		},
	}
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-dev", Name: "appdev",
				ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeCategoryName: "USER"},
				Ports:                []platform.Port{{Port: 3000, Protocol: "tcp", Scheme: "http"}}},
			stageSvc,
		}).
		WithService(&stageSvc).
		WithProject(&platform.Project{
			ID: "proj-1", Name: "test", Status: "ACTIVE",
			SubdomainHost: "abc1.prg1.zerops.app",
		}).
		WithProcess(&platform.Process{
			ID:     "proc-subdomain-enable-svc-stage",
			Status: platform.ProcessStatusFinished,
		})

	result := &ops.DeployResult{TargetService: "appstage", TargetServiceID: "svc-stage"}
	ensurePublicAccess(context.Background(), mock, okHTTP, "proj-1", dir, "appstage", result)

	if !result.SubdomainAccessEnabled {
		t.Error("stage cross-deploy must trigger enable — pair-keyed meta lookup + platform classifies")
	}
	if mock.CallCounts["EnableSubdomainAccess"] != 1 {
		t.Errorf("EnableSubdomainAccess calls: want 1 for stage cross-deploy, got %d", mock.CallCounts["EnableSubdomainAccess"])
	}
}

// --- Deferred-start probe-skip tests ---------------------------------------
//
// Subtractive root fix for the post-deploy 502 friction (eval suite
// 20260503-211240, 4-of-9 scenarios flagged the noise): when the runtime
// is dev-mode dynamic with `run.start` omitted (the container boots idle,
// no app process), no app is expected to be HTTP-reachable until
// `zerops_dev_server action=start` fires. Probing in this state always
// returns 502 and emits a misleading warning. Skip the probe entirely;
// the agent's next move (dev_server start) tests HTTP readiness more
// reliably anyway.
//
// The predicate (topology.IsDeferredStart) gates only on (mode in
// {Dev, Standard}) AND (class == Dynamic). Stage / simple modes auto-start
// via run.start; static + implicit-webserver runtimes auto-serve regardless
// of mode — those keep the probe + warning path.
//
// The dev/standard-mode-dynamic cases themselves are covered by
// TestEnsurePublicAccess_DeferredStartNoListener_SkipsWithoutStamp above —
// under the O3/E9 design the deploy hook no longer even attempts an enable
// there (no listener yet), so there's nothing left to probe.

func TestEnsurePublicAccess_DevModeStatic_StillProbes(t *testing.T) {
	// t.Parallel omitted — OverrideHTTPReadyConfigForTest mutates package
	// state shared with WaitHTTPReady; sibling parallel tests would race.
	restore := ops.OverrideHTTPReadyConfigForTest(1*time.Millisecond, 50*time.Millisecond)
	defer restore()

	dir := t.TempDir()
	writeMeta(t, dir, topology.PlanModeDev)

	mock := autoEnableTestMockWithType(t, false, "nginx@1.22")
	doer := &countingDoer{status: 200}
	result := &ops.DeployResult{TargetService: "app", TargetServiceID: "svc-1"}

	synctest.Test(t, func(t *testing.T) {
		ensurePublicAccess(context.Background(), mock, doer, "proj-1", dir, "app", result)
	})

	if doer.calls == 0 {
		t.Error("static runtime must still probe — nginx auto-serves; 502 in dev mode is a real problem there")
	}
}

func TestEnsurePublicAccess_DevModePHPNginx_StillProbes(t *testing.T) {
	restore := ops.OverrideHTTPReadyConfigForTest(1*time.Millisecond, 50*time.Millisecond)
	defer restore()

	dir := t.TempDir()
	writeMeta(t, dir, topology.PlanModeDev)

	mock := autoEnableTestMockWithType(t, false, "php-nginx@8.4")
	doer := &countingDoer{status: 200}
	result := &ops.DeployResult{TargetService: "app", TargetServiceID: "svc-1"}

	synctest.Test(t, func(t *testing.T) {
		ensurePublicAccess(context.Background(), mock, doer, "proj-1", dir, "app", result)
	})

	if doer.calls == 0 {
		t.Error("implicit-webserver must still probe — php-nginx auto-starts; 502 means the deploy is broken")
	}
}

// TestEnsurePublicAccess_StageDynamic_StillProbes pins the stage-half rule:
// stage runtime runs run.start, so a 502 IS a real problem and the probe
// must run. The fixture mirrors production shape — pair-keyed standard
// meta (Hostname=dev half, StageHostname=stage half), targetService is
// the stage hostname (= autoEnableTestHostname here, to reuse the
// shared mock fixture). ServiceMeta.ModeFor projects target=StageHostname
// as ModeStage even though m.Mode is ModeStandard; IsDeferredStart
// returns false for stage; probe runs.
func TestEnsurePublicAccess_StageDynamic_StillProbes(t *testing.T) {
	restore := ops.OverrideHTTPReadyConfigForTest(1*time.Millisecond, 50*time.Millisecond)
	defer restore()

	dir := t.TempDir()
	if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{
		Hostname:         "appdev",                                                // dev half (pair primary key)
		Stages:           []topology.StageRef{{Hostname: autoEnableTestHostname}}, // stage half — the deploy target below
		Mode:             topology.PlanModeStandard,
		BootstrapSession: "sess1",
		BootstrappedAt:   "2026-04-22",
	}); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}

	mock := autoEnableTestMockWithType(t, false, "nodejs@22")
	doer := &countingDoer{status: 200}
	result := &ops.DeployResult{TargetService: autoEnableTestHostname, TargetServiceID: "svc-1"}

	synctest.Test(t, func(t *testing.T) {
		ensurePublicAccess(context.Background(), mock, doer, "proj-1", dir, autoEnableTestHostname, result)
	})

	if doer.calls == 0 {
		t.Error("stage half of a standard pair must still probe — run.start runs the real app; 502 means the deploy is broken")
	}
}

func TestEnsurePublicAccess_NoMeta_DynamicType_StillProbes(t *testing.T) {
	// No meta = no mode info, so we can't classify deferred-start. Fail
	// closed: probe runs (recipe-authoring / manual-import path).
	restore := ops.OverrideHTTPReadyConfigForTest(1*time.Millisecond, 50*time.Millisecond)
	defer restore()

	dir := t.TempDir() // no meta written

	mock := autoEnableTestMockWithType(t, false, "nodejs@22")
	doer := &countingDoer{status: 200}
	result := &ops.DeployResult{TargetService: "app", TargetServiceID: "svc-1"}

	synctest.Test(t, func(t *testing.T) {
		ensurePublicAccess(context.Background(), mock, doer, "proj-1", dir, "app", result)
	})

	if doer.calls == 0 {
		t.Error("no-meta path must still probe (fail closed) — recipe-authoring / manual import has no mode info")
	}
}

// --- isServiceStackIsNotHTTPErr tests --------------------------------------

func TestIsServiceStackIsNotHTTPErr_Match(t *testing.T) {
	t.Parallel()
	err := &platform.PlatformError{
		Code:    platform.ErrAPIError,
		Message: "Service stack is not http or https",
		APICode: apiCodeServiceStackIsNotHTTP,
	}
	if !isServiceStackIsNotHTTPErr(err) {
		t.Error("error with apiCode=serviceStackIsNotHttp should match")
	}
}

func TestIsServiceStackIsNotHTTPErr_Mismatch(t *testing.T) {
	t.Parallel()
	err := &platform.PlatformError{
		Code:    platform.ErrAPIError,
		Message: "Some other error",
		APICode: "someOtherCode",
	}
	if isServiceStackIsNotHTTPErr(err) {
		t.Error("error with different apiCode should not match")
	}
}

func TestIsServiceStackIsNotHTTPErr_NonPlatformError(t *testing.T) {
	t.Parallel()
	if isServiceStackIsNotHTTPErr(errors.New("plain error")) {
		t.Error("non-platform error should not match")
	}
	if isServiceStackIsNotHTTPErr(nil) {
		t.Error("nil error should not match")
	}
}

// --- helpers ---------------------------------------------------------------

type countingDoer struct {
	calls  int
	status int
}

func (d *countingDoer) Do(*http.Request) (*http.Response, error) {
	d.calls++
	return &http.Response{StatusCode: d.status, Body: io.NopCloser(strings.NewReader(""))}, nil
}

// personAt is a client under which a person closes the subdomain, on record, as
// zcp makes the named call.
type personAt struct {
	*platform.Mock
	call   string
	closes func()
}

func (c personAt) EnableSubdomainAccess(ctx context.Context, serviceID string) (*platform.Process, error) {
	if c.call == "enable" {
		c.closes()
	}
	return c.Mock.EnableSubdomainAccess(ctx, serviceID)
}

func (c personAt) GetProjectProcessesDirect(ctx context.Context, projectID string) ([]platform.Process, error) {
	if c.call == "processes" {
		c.closes()
	}
	return c.Mock.GetProjectProcessesDirect(ctx, projectID)
}

func (c personAt) GetService(ctx context.Context, serviceID string) (*platform.ServiceStack, error) {
	svc, err := c.Mock.GetService(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	read := *svc
	read.SubdomainAccess = read.SubdomainAccess || c.CallCounts["EnableSubdomainAccess"] > 0
	return &read, nil
}

// witness: internal/tools/deploy_subdomain.go | if now != rec { → if false {
// witness: internal/tools/deploy_subdomain.go | if err != nil || rec.Intent != topology.PublicAccessNone { → if err != nil || true {
// witness: internal/tools/deploy_subdomain.go | if rec.Intent == topology.PublicAccessNone && obs.Observed.Subdomain == topology.SubdomainOn { → if false {
func TestEnsurePublicAccess_MRCloseWins_APersonsCloseOutlastsZcpsOwnSwitch(t *testing.T) {
	// non-parallel: the HTTP readiness wait's bounds are the package's.
	defer ops.OverrideHTTPReadyConfigForTest(time.Millisecond, 50*time.Millisecond)()
	const stamp = "2026-12-01T10:00:00Z"
	switched := func(to, status string) []platform.Process {
		return []platform.Process{{ID: "p-" + to, ActionName: "stack." + to + "SubdomainAccess", Status: status, Created: "2026-12-20T10:00:00Z",
			ServiceStacks: []platform.ServiceStackRef{{ID: autoEnableTestServiceID}}}}
	}
	for _, tc := range []struct {
		name            string
		rec             topology.PublicAccessRecord
		on              bool
		history         []platform.Process
		at, end         string // zcp's call a person closes it at, and how zcp's switch-on ends
		enable, disable int
	}{
		{"closed while zcp switches it on", topology.PublicAccessRecord{Intent: topology.PublicAccessAuto}, false, nil, "enable", platform.ProcessStatusFinished, 1, 1},
		{"closed while zcp's switch-on fails", topology.PublicAccessRecord{Intent: topology.PublicAccessAuto}, false, nil, "enable", platform.ProcessStatusFailed, 1, 1},
		{"closed while zcp reads it", topology.PublicAccessRecord{Intent: topology.PublicAccessSubdomain, SubdomainEnabledByZcpAt: stamp}, false, switched("enable", platform.ProcessStatusFinished), "processes", platform.ProcessStatusFinished, 0, 0},
		{"closed, its switch-off still running", topology.PublicAccessRecord{Intent: topology.PublicAccessNone}, true, switched("disable", platform.ProcessStatusRunning), "", platform.ProcessStatusFinished, 0, 0},
	} {
		dir := t.TempDir()
		writeMetaWithPublicAccess(t, dir, topology.PlanModeStandard, tc.rec)
		mock := autoEnableTestMock(t, tc.on).WithProjectProcesses(tc.history).
			WithProcess(&platform.Process{ID: "proc-subdomain-enable-" + autoEnableTestServiceID, Status: tc.end}).
			WithProcess(&platform.Process{ID: "proc-subdomain-disable-" + autoEnableTestServiceID, Status: platform.ProcessStatusFinished})
		client := personAt{Mock: mock, call: tc.at, closes: func() {
			if _, err := workflow.ChangePublicAccess(dir, autoEnableTestHostname, func(rec topology.PublicAccessRecord) topology.PublicAccessRecord {
				rec.Intent = topology.PublicAccessNone
				return rec
			}); err != nil {
				t.Error(err)
			}
		}}
		ensurePublicAccess(t.Context(), client, okHTTP, "proj-1", dir, autoEnableTestHostname, &ops.DeployResult{})
		meta, err := workflow.FindServiceMeta(dir, autoEnableTestHostname)
		if err != nil {
			t.Fatal(err)
		}
		if got := meta.PublicAccessFor(autoEnableTestHostname).Intent; got != topology.PublicAccessNone {
			t.Errorf("%s: recorded %q, want none", tc.name, got)
		}
		if on, off := mock.CallCounts["EnableSubdomainAccess"], mock.CallCounts["DisableSubdomainAccess"]; on != tc.enable || off != tc.disable {
			t.Errorf("%s: switched on %d and off %d times, want %d and %d", tc.name, on, off, tc.enable, tc.disable)
		}
	}
}

// discoveredNote is what zerops_discover says of how the test's service is opened.
func discoveredNote(t *testing.T, client platform.Client, stateDir string) string {
	t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDiscover(srv, client, "proj-1", stateDir, nil)
	var out ops.DiscoverResult
	if err := json.Unmarshal([]byte(getTextContent(t, callTool(t, srv, "zerops_discover", map[string]any{"service": autoEnableTestHostname}))), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Services) != 1 || out.Services[0].PublicAccess == nil {
		t.Fatalf("discover = %+v, want the service's public access", out.Services)
	}
	return out.Services[0].PublicAccess.Note
}

// The rows of the table in docs/spec-workflows.md §8 O3 as deploys see them:
// zcp's looks at one name, each at the service that has it then.
//
// witness: internal/ops/public_access.go | 			Created:   svc.Created, →
// witness: internal/tools/discover.go | if idx[s.Hostname] == nil { → if false {
// witness: internal/tools/lease.go | } else if result.PublicAccess != nil && result.PublicAccess.Note != "" { → } else if false {
// witness: internal/ops/public_access.go | if created.After(formerNewest) { → if false && created.After(formerNewest) {
// witness: internal/ops/public_access.go | if rec.Intent == topology.PublicAccessNone && obs.Subdomain == topology.SubdomainOff { → if false {
// witness: internal/tools/deploy_subdomain.go | && !out.Marks(obs.Created) { → && out.SubdomainEnabledByZcpAt == "" {
// witness: internal/tools/deploy_subdomain.go | && obs.Subdomain == topology.SubdomainOn && !out.Marks → && obs.Subdomain != topology.SubdomainOff && !out.Marks
// witness: internal/tools/deploy_subdomain.go | 	rec.SubdomainEnabledByZcpAt = time.Now().UTC().Format(time.RFC3339) → 	if rec.SubdomainEnabledByZcpAt == "" { rec.SubdomainEnabledByZcpAt = time.Now().UTC().Format(time.RFC3339) }
func TestEnsurePublicAccess_MRMadeAgain_OnlyAPersonsCloseKeepsAnAddressClosed(t *testing.T) {
	// non-parallel: the HTTP readiness wait's bounds are the package's.
	defer ops.OverrideHTTPReadyConfigForTest(time.Millisecond, 50*time.Millisecond)()
	const before = "2026-12-01T10:00:00Z"
	opened := topology.PublicAccessRecord{Intent: topology.PublicAccessAuto, SubdomainEnabledByZcpAt: before}
	type look struct {
		made     string // when the service that has the name now was created
		on       bool
		domain   bool
		portless bool // the version it runs has no HTTP port, so Zerops refuses a switch-on
		switches []platform.Process
		enable   bool // the person calls zerops_subdomain enable first
		enabled  int  // zcp's switch-ons by the end of the look
	}
	closedOf := func(id string) []platform.Process {
		return []platform.Process{{ID: "p-off", ActionName: "stack.disableSubdomainAccess", Status: platform.ProcessStatusFinished, Created: "2026-12-20T09:00:00Z",
			ServiceStacks: []platform.ServiceStackRef{{ID: id, Name: autoEnableTestHostname}}}}
	}
	switchingOn := []platform.Process{{ID: "p-on", ActionName: "stack.enableSubdomainAccess", Status: platform.ProcessStatusRunning, Created: "2026-12-20T10:01:00Z",
		ServiceStacks: []platform.ServiceStackRef{{ID: autoEnableTestServiceID, Name: autoEnableTestHostname}}}}
	const first, again = "2026-11-30T10:00:00Z", "2026-12-20T10:00:00Z"
	for _, tc := range []struct {
		name  string
		rec   topology.PublicAccessRecord
		looks []look
		want  topology.PublicAccessIntent
	}{
		{"made again, then closed", opened, []look{{made: again, enabled: 1}, {made: again, enabled: 1}}, topology.PublicAccessNone},
		{"made again with its subdomain on, then closed", opened, []look{{made: again, on: true}, {made: again}}, topology.PublicAccessNone},
		{"opened by its import, then closed", topology.PublicAccessRecord{Intent: topology.PublicAccessAuto}, []look{{made: again, on: true}, {made: again}}, topology.PublicAccessNone},
		{"made again, opened by a person, then closed", opened, []look{{made: again, on: true, enable: true}, {made: again}}, topology.PublicAccessNone},
		{"opened by its import, then a version without a port came and went", topology.PublicAccessRecord{Intent: topology.PublicAccessAuto}, []look{{made: again, on: true}, {made: again, portless: true, enabled: 1}, {made: again, enabled: 2}}, topology.PublicAccessAuto},
		{"its import's switch-on failed", topology.PublicAccessRecord{Intent: topology.PublicAccessAuto}, []look{{made: again, switches: switchingOn}, {made: again, enabled: 1}}, topology.PublicAccessAuto},
		{"closed beside a custom domain, which goes later", opened, []look{{made: first, domain: true}, {made: first}}, topology.PublicAccessNone},
		{"closed in Zerops unread, deleted and made again", opened, []look{{made: again, switches: closedOf("svc-before")}, {made: again}}, topology.PublicAccessNone},
		{"another service was closed", opened, []look{{made: again, on: true, switches: []platform.Process{{ID: "p", ActionName: "stack.disableSubdomainAccess", Created: "2026-12-20T09:00:00Z", ServiceStacks: []platform.ServiceStackRef{{ID: "svc-other", Name: "other"}}}}}}, topology.PublicAccessAuto},
	} {
		dir := t.TempDir()
		writeMetaWithPublicAccess(t, dir, topology.PlanModeStandard, tc.rec)
		mock := autoEnableTestMock(t, false)
		var result *ops.DeployResult
		for i, l := range tc.looks {
			svc := platform.ServiceStack{ID: autoEnableTestServiceID, Name: autoEnableTestHostname, ProjectID: "proj-1", Created: l.made, SubdomainAccess: l.on,
				Ports: []platform.Port{{Port: 3000, Protocol: "tcp", Scheme: "http"}}, ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeCategoryName: "USER"}}
			var refused error
			if l.portless {
				svc.Ports, refused = nil, &platform.PlatformError{Code: platform.ErrAPIError, Message: "not http", APICode: apiCodeServiceStackIsNotHTTP}
			}
			mock.WithError("EnableSubdomainAccess", refused)
			routing := platform.PublicHTTPRouting{ID: "routing-1", Locations: []platform.PublicHTTPLocation{{Path: "/", Port: 3000, ServiceID: autoEnableTestServiceID}}}
			if l.domain {
				routing.Domains = []platform.PublicHTTPDomain{{Name: "example.com"}}
			}
			mock.WithServices([]platform.ServiceStack{svc}).WithService(&svc).WithProjectProcesses(l.switches).WithPublicHTTPRoutings(routing)
			if l.enable {
				if err := recordExplicitPublicAccess(dir, autoEnableTestHostname, actionEnable, false); err != nil {
					t.Fatal(err)
				}
			}
			result = &ops.DeployResult{}
			ensurePublicAccess(t.Context(), mock, okHTTP, "proj-1", dir, autoEnableTestHostname, result)
			if got := mock.CallCounts["EnableSubdomainAccess"]; got != l.enabled {
				t.Errorf("%s: after look %d zcp switched it on %d times, want %d", tc.name, i+1, got, l.enabled)
			}
		}
		meta, err := workflow.FindServiceMeta(dir, autoEnableTestHostname)
		if err != nil {
			t.Fatal(err)
		}
		if got := meta.PublicAccessFor(autoEnableTestHostname).Intent; got != tc.want {
			t.Errorf("%s: recorded %q, want %q", tc.name, got, tc.want)
		}
		notes := map[string]string{"deploy": result.PublicAccess.Note}
		if tc.want == topology.PublicAccessNone {
			_, notes["lease"] = leasePublicAccess(mock, "proj-1", dir)(t.Context(), autoEnableTestHostname)
			notes["discover"] = discoveredNote(t, mock, dir)
		}
		for from, note := range notes {
			if told := strings.Contains(note, "zerops_subdomain action=\"enable\""); told != (tc.want == topology.PublicAccessNone) {
				t.Errorf("%s: the note of %s is %q", tc.name, from, note)
			}
		}
		mock.WithProjectProcesses(closedOf(autoEnableTestServiceID))
		if note := discoveredNote(t, mock, ""); note != "" { // a service zcp has no record of, as a change's preview
			t.Errorf("%s: discover advises %q of a service with no record", tc.name, note)
		}
	}
}
