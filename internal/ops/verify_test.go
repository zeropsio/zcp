// Tests for: zerops_verify — health verification checks.
package ops

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// alwaysOKHTTPDoer answers every request with 200 OK — used by Verify
// orchestrator tests that don't care about the specific HTTP outcome of
// http_internal/http_public, only about which checks are present/skipped/
// failed for OTHER reasons (subdomain state, intent, runtime class).
// http_internal now probes http://<hostname>:<port>/ unconditionally for
// every running needHTTP service (PA-4, docs/spec-workflows.md §8 O3) — a
// bare alwaysOKHTTPDoer{} against a fictitious hostname like "app:3000"
// would attempt a real DNS lookup and fail, which is both slow/flaky for a
// unit test and would silently turn an intended "healthy" fixture into
// "degraded" via an unrelated check.
type alwaysOKHTTPDoer struct{}

func (alwaysOKHTTPDoer) Do(_ *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("OK"))}, nil
}

// callbackLogFetcher returns different log entries based on the fetch params.
type callbackLogFetcher struct {
	fn func(params platform.LogFetchParams) ([]platform.LogEntry, error)
}

func (f *callbackLogFetcher) FetchLogs(_ context.Context, _ *platform.LogAccess, params platform.LogFetchParams) ([]platform.LogEntry, error) {
	return f.fn(params)
}

// --- isManagedCategory ---

func TestIsManagedCategory(t *testing.T) {
	t.Parallel()

	tests := []struct {
		category string
		want     bool
	}{
		{"STANDARD", true},
		{"SHARED_STORAGE", true},
		{"OBJECT_STORAGE", true},
		{"LOCAL_STORAGE", true},
		{"USER", false},
		{"CORE", false},
		{"BUILD", false},
		{"INTERNAL", false},
		{"", false},
	}

	for _, tt := range tests {
		t.Run(tt.category, func(t *testing.T) {
			t.Parallel()
			got := isManagedCategory(tt.category)
			if got != tt.want {
				t.Errorf("isManagedCategory(%q) = %v, want %v", tt.category, got, tt.want)
			}
		})
	}
}

// --- classifyRuntime ---

func TestClassifyRuntime_Dynamic(t *testing.T) {
	t.Parallel()

	tests := []struct {
		serviceType string
		hasPorts    bool
	}{
		{"nodejs@22", true},
		{"go@1", true},
		{"bun@1.3", true},
		{"python@3.12", true},
		{"rust@stable", true},
		{"java@21", true},
		{"deno@2", true},
		{"dotnet@8", true},
	}

	for _, tt := range tests {
		t.Run(tt.serviceType, func(t *testing.T) {
			t.Parallel()
			got := classifyRuntime(tt.serviceType, tt.hasPorts, nil)
			if got != RuntimeDynamic {
				t.Errorf("classifyRuntime(%q, %v) = %v, want RuntimeDynamic", tt.serviceType, tt.hasPorts, got)
			}
		})
	}
}

func TestClassifyRuntime_Static(t *testing.T) {
	t.Parallel()

	tests := []struct {
		serviceType string
		hasPorts    bool
	}{
		{"static", true},
		{"nginx@1.22", true},
	}

	for _, tt := range tests {
		t.Run(tt.serviceType, func(t *testing.T) {
			t.Parallel()
			got := classifyRuntime(tt.serviceType, tt.hasPorts, nil)
			if got != RuntimeStatic {
				t.Errorf("classifyRuntime(%q, %v) = %v, want RuntimeStatic", tt.serviceType, tt.hasPorts, got)
			}
		})
	}
}

func TestClassifyRuntime_Implicit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		serviceType string
		hasPorts    bool
	}{
		{"php-apache@8.3", true},
		{"php-nginx@8.4", true},
	}

	for _, tt := range tests {
		t.Run(tt.serviceType, func(t *testing.T) {
			t.Parallel()
			got := classifyRuntime(tt.serviceType, tt.hasPorts, nil)
			if got != RuntimeImplicit {
				t.Errorf("classifyRuntime(%q, %v) = %v, want RuntimeImplicit", tt.serviceType, tt.hasPorts, got)
			}
		})
	}
}

func TestClassifyRuntime_Worker(t *testing.T) {
	t.Parallel()

	tests := []struct {
		serviceType string
		hasPorts    bool
	}{
		{"nodejs@22", false},
		{"go@1", false},
		{"python@3.12", false},
	}

	for _, tt := range tests {
		t.Run(tt.serviceType, func(t *testing.T) {
			t.Parallel()
			got := classifyRuntime(tt.serviceType, tt.hasPorts, nil)
			if got != RuntimeWorker {
				t.Errorf("classifyRuntime(%q, %v) = %v, want RuntimeWorker", tt.serviceType, tt.hasPorts, got)
			}
		})
	}
}

func TestClassifyRuntime_RecordedSetupOverridesBaseType(t *testing.T) {
	t.Parallel()

	truePtr := func() *bool {
		v := true
		return &v
	}
	falsePtr := func() *bool {
		v := false
		return &v
	}

	tests := []struct {
		name               string
		serviceType        string
		recordedServesHTTP *bool
		want               RuntimeClass
	}{
		{"php_nginx_recorded_worker", "php-nginx@8.4", falsePtr(), RuntimeWorker},
		{"php_nginx_recorded_web", "php-nginx@8.4", truePtr(), RuntimeImplicit},
		{"php_nginx_unrecorded_fallback", "php-nginx@8.4", nil, RuntimeImplicit},
		{"nodejs_recorded_worker", "nodejs@22", falsePtr(), RuntimeWorker},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := classifyRuntime(tt.serviceType, true, tt.recordedServesHTTP)
			if got != tt.want {
				t.Errorf("classifyRuntime(%q, true, recorded=%v) = %v, want %v", tt.serviceType, tt.recordedServesHTTP, got, tt.want)
			}
		})
	}
}

// --- Verify orchestrator tests ---

func TestVerify_DynamicRuntime_AllChecks(t *testing.T) {
	t.Parallel()

	// Dynamic runtime (nodejs) with subdomain disabled → HTTP check fails with recovery.
	// Log+service checks still pass, so aggregate is degraded.
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "app", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22", ServiceStackTypeCategoryName: "USER"}, Status: platform.ReadServiceStatus("ACTIVE"), SubdomainAccess: false, Ports: []platform.Port{{Port: 3000}}},
		}).
		WithLogAccess(&platform.LogAccess{URL: "http://logs.test"})

	fetcher := &callbackLogFetcher{fn: func(params platform.LogFetchParams) ([]platform.LogEntry, error) {
		if params.Severity == "error" {
			return nil, nil // no errors
		}
		if params.Search != "" {
			return []platform.LogEntry{{Message: "listening on port 3000"}}, nil
		}
		return nil, nil
	}}

	result, err := Verify(context.Background(), mock, fetcher, alwaysOKHTTPDoer{}, "proj-1", "app")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Hostname != "app" {
		t.Errorf("Hostname = %q, want %q", result.Hostname, "app")
	}
	if result.Type != "runtime" {
		t.Errorf("Type = %q, want %q", result.Type, "runtime")
	}
	if result.Status != "degraded" {
		t.Errorf("Status = %q, want %q", result.Status, "degraded")
	}
	// Dynamic: service_running, error_logs, http_internal, http_public = 4
	if len(result.Checks) != 4 {
		t.Fatalf("Checks count = %d, want 4; checks: %v", len(result.Checks), checkNames(result.Checks))
	}

	findCheck(t, result, "service_running", "pass")
	findCheck(t, result, "error_logs", "pass")
	findCheck(t, result, "http_internal", "pass")
	findCheck(t, result, "http_public", "fail")
}

func TestVerify_RuntimeStopped(t *testing.T) {
	t.Parallel()

	// SubdomainAccess: true so the §2.1 side fix doesn't replace http_public
	// — the original semantics (service_running fail + remaining skips)
	// stay intact. The side fix is exercised separately in
	// TestVerify_PreservesSubdomainRecoveryWhenServiceNotRunning.
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "app", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22", ServiceStackTypeCategoryName: "USER"}, Status: platform.ReadServiceStatus("READY_TO_DEPLOY"), SubdomainAccess: true, Ports: []platform.Port{{Port: 3000}}},
		})

	result, err := Verify(context.Background(), mock, platform.NewMockLogFetcher(), alwaysOKHTTPDoer{}, "proj-1", "app")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Status != "unhealthy" {
		t.Errorf("Status = %q, want unhealthy", result.Status)
	}
	// Dynamic stopped: 4 checks (service_running fail + 3 skip: error_logs,
	// http_internal, http_public)
	if len(result.Checks) != 4 {
		t.Fatalf("Checks count = %d, want 4; checks: %v", len(result.Checks), checkNames(result.Checks))
	}
	if result.Checks[0].Status != "fail" {
		t.Errorf("service_running status = %q, want fail", result.Checks[0].Status)
	}
	if !strings.Contains(result.Checks[0].Detail, "READY_TO_DEPLOY") {
		t.Errorf("service_running detail = %q, want to contain READY_TO_DEPLOY", result.Checks[0].Detail)
	}
	for i := 1; i < len(result.Checks); i++ {
		if result.Checks[i].Status != "skip" {
			t.Errorf("Check %q: status = %q, want skip", result.Checks[i].Name, result.Checks[i].Status)
		}
	}
}

func TestVerify_RuntimeErrorLogs(t *testing.T) {
	t.Parallel()

	// Error logs are advisory (CheckInfo) — they should NOT cause degraded status.
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "app", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22", ServiceStackTypeCategoryName: "USER"}, Status: platform.ReadServiceStatus("ACTIVE"), SubdomainAccess: true, Ports: []platform.Port{{Port: 3000}}},
		}).
		WithLogAccess(&platform.LogAccess{URL: "http://logs.test"})

	fetcher := &callbackLogFetcher{fn: func(params platform.LogFetchParams) ([]platform.LogEntry, error) {
		if params.Severity == "error" {
			return []platform.LogEntry{{Message: "TypeError: cannot read property"}}, nil
		}
		if params.Search != "" {
			return []platform.LogEntry{{Message: "listening"}}, nil
		}
		return nil, nil
	}}

	result, err := Verify(context.Background(), mock, fetcher, alwaysOKHTTPDoer{}, "proj-1", "app")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Status != "healthy" {
		t.Errorf("Status = %q, want healthy", result.Status)
	}
	findCheck(t, result, "error_logs", "info")
}

func TestVerify_RuntimeNoSubdomain(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "app", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22", ServiceStackTypeCategoryName: "USER"}, Status: platform.ReadServiceStatus("ACTIVE"), SubdomainAccess: false, Ports: []platform.Port{{Port: 3000}}},
		}).
		WithLogAccess(&platform.LogAccess{URL: "http://logs.test"})

	fetcher := &callbackLogFetcher{fn: func(params platform.LogFetchParams) ([]platform.LogEntry, error) {
		if params.Search != "" {
			return []platform.LogEntry{{Message: "listening"}}, nil
		}
		return nil, nil
	}}

	result, err := Verify(context.Background(), mock, fetcher, alwaysOKHTTPDoer{}, "proj-1", "app")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Status != "degraded" {
		t.Errorf("Status = %q, want degraded", result.Status)
	}
	httpPublic := findCheck(t, result, "http_public", "fail")
	if httpPublic.Detail != "subdomain access not enabled — service is not reachable via HTTP" {
		t.Errorf("http_public detail = %q, want subdomain-access failure", httpPublic.Detail)
	}
	if httpPublic.Recovery == nil {
		t.Fatal("http_public recovery is nil")
	}
	if httpPublic.Recovery.Tool != "zerops_subdomain" {
		t.Errorf("recovery.tool = %q, want zerops_subdomain", httpPublic.Recovery.Tool)
	}
	if httpPublic.Recovery.Action != "enable" {
		t.Errorf("recovery.action = %q, want enable", httpPublic.Recovery.Action)
	}
	if got := httpPublic.Recovery.Args["serviceHostname"]; got != "app" {
		t.Errorf("recovery.args.serviceHostname = %q, want app", got)
	}
}

func TestVerify_RuntimeSubdomainAccessUnresolved_SkipsHTTPRoot(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "app", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22", ServiceStackTypeCategoryName: "USER"}, Status: platform.ReadServiceStatus("ACTIVE"), SubdomainAccess: true, Ports: []platform.Port{{Port: 3000}}},
		}).
		WithProject(&platform.Project{ID: "proj-1", SubdomainHost: "a001"}).
		WithLogAccess(&platform.LogAccess{URL: "http://logs.test"})

	fetcher := &callbackLogFetcher{fn: func(params platform.LogFetchParams) ([]platform.LogEntry, error) {
		if params.Search != "" {
			return []platform.LogEntry{{Message: "listening"}}, nil
		}
		return nil, nil
	}}

	result, err := Verify(context.Background(), mock, fetcher, alwaysOKHTTPDoer{}, "proj-1", "app")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Status != "healthy" {
		t.Errorf("Status = %q, want healthy", result.Status)
	}
	httpPublic := findCheck(t, result, "http_public", "skip")
	if httpPublic.Detail != "cannot resolve subdomain URL" {
		t.Errorf("http_public detail = %q, want cannot resolve subdomain URL", httpPublic.Detail)
	}
	if httpPublic.Recovery != nil {
		t.Errorf("http_public recovery = %+v, want nil", httpPublic.Recovery)
	}
}

// TestVerify_RuntimeCrashLoop pins the documented limitation: error_logs is
// advisory ("info"), so a service that's RUNNING + emitting crash traces in
// logs aggregates to `healthy` — verify reports the crash trace via the
// error_logs.Detail field but doesn't downgrade aggregate status. Agents
// must read error_logs detail in the response, not just the headline.
// Earlier the startup_detected check accidentally caught this case (its
// log-search-substring was broken-by-design and always failed); deleting
// that check made the limitation visible. The right fix is to make
// error_logs status threshold-driven rather than re-introducing a broken
// pattern matcher — tracked separately.
func TestVerify_RuntimeCrashLoop(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "app", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22", ServiceStackTypeCategoryName: "USER"}, Status: platform.ReadServiceStatus("ACTIVE"), SubdomainAccess: true, Ports: []platform.Port{{Port: 3000}}},
		}).
		WithProject(&platform.Project{ID: "proj-1", SubdomainHost: "a001"}).
		WithLogAccess(&platform.LogAccess{URL: "http://logs.test"})

	fetcher := &callbackLogFetcher{fn: func(params platform.LogFetchParams) ([]platform.LogEntry, error) {
		if params.Severity == "error" {
			return []platform.LogEntry{{Message: "Error: Cannot find module 'express'"}}, nil
		}
		return nil, nil
	}}

	result, err := Verify(context.Background(), mock, fetcher, alwaysOKHTTPDoer{}, "proj-1", "app")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Status != "healthy" {
		t.Errorf("Status = %q, want healthy", result.Status)
	}
	// Aggregate is healthy because error_logs is advisory; the unresolved
	// subdomain URL skips. Detail of error_logs carries the crash trace for
	// agent introspection.
	findCheck(t, result, "service_running", "pass")
	errLog := findCheck(t, result, "error_logs", "info")
	if !strings.Contains(errLog.Detail, "Cannot find module") {
		t.Errorf("error_logs.detail = %q, want crash trace text", errLog.Detail)
	}
}

func TestVerify_StaticRuntime_SkipsStatusAndStartup(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "web", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "static", ServiceStackTypeCategoryName: "USER"}, Status: platform.ReadServiceStatus("ACTIVE"), SubdomainAccess: false, Ports: []platform.Port{{Port: 80}}},
		}).
		WithLogAccess(&platform.LogAccess{URL: "http://logs.test"})

	result, err := Verify(context.Background(), mock, platform.NewMockLogFetcher(), alwaysOKHTTPDoer{}, "proj-1", "web")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Status != "degraded" {
		t.Errorf("Status = %q, want degraded", result.Status)
	}
	// Static: service_running + http_internal + http_public = 3 checks (no
	// logs, no startup, no status)
	if len(result.Checks) != 3 {
		t.Fatalf("Checks count = %d, want 3; checks: %v", len(result.Checks), checkNames(result.Checks))
	}
	findCheck(t, result, "service_running", "pass")
	findCheck(t, result, "http_internal", "pass")
	findCheck(t, result, "http_public", "fail") // subdomain access disabled
}

func TestVerify_ImplicitWebserver_SkipsStartup(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "phpapp", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "php-nginx@8.4", ServiceStackTypeCategoryName: "USER"}, Status: platform.ReadServiceStatus("ACTIVE"), SubdomainAccess: false, Ports: []platform.Port{{Port: 80}}},
		}).
		WithLogAccess(&platform.LogAccess{URL: "http://logs.test"})

	fetcher := &callbackLogFetcher{fn: func(params platform.LogFetchParams) ([]platform.LogEntry, error) {
		return nil, nil
	}}

	result, err := Verify(context.Background(), mock, fetcher, alwaysOKHTTPDoer{}, "proj-1", "phpapp")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Status != "degraded" {
		t.Errorf("Status = %q, want degraded", result.Status)
	}
	// Implicit: service_running + error_logs + http_internal + http_public =
	// 4 checks (no startup)
	if len(result.Checks) != 4 {
		t.Fatalf("Checks count = %d, want 4; checks: %v", len(result.Checks), checkNames(result.Checks))
	}
	findCheck(t, result, "service_running", "pass")
	findCheck(t, result, "error_logs", "pass")
	findCheck(t, result, "http_internal", "pass")
	findCheck(t, result, "http_public", "fail") // subdomain access disabled
}

func TestVerify_PhpNginxWorker_RecordedSetup_NoHTTPChecks(t *testing.T) {
	t.Parallel()

	recordedWorker := false
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "phpworker", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "php-nginx@8.4", ServiceStackTypeCategoryName: "USER"}, Status: platform.ReadServiceStatus("ACTIVE"), SubdomainAccess: false, Ports: []platform.Port{{Port: 80, Scheme: "http"}}},
		}).
		WithLogAccess(&platform.LogAccess{URL: "http://logs.test"})

	result, err := VerifyWithRuntimeMeta(context.Background(), mock, platform.NewMockLogFetcher(), alwaysOKHTTPDoer{}, "proj-1", "phpworker", RuntimeMeta{
		ServesHTTP: recordedWorker,
		Recorded:   true,
		Setup:      "worker",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Status != StatusHealthy {
		t.Errorf("Status = %q, want healthy", result.Status)
	}
	if result.RuntimeClass != "worker" {
		t.Errorf("RuntimeClass = %q, want worker", result.RuntimeClass)
	}
	if !strings.Contains(result.RuntimeClassification, "classified worker from deployed setup \"worker\"") {
		t.Errorf("RuntimeClassification = %q, want deployed setup provenance", result.RuntimeClassification)
	}
	if len(result.Checks) != 2 {
		t.Fatalf("Checks count = %d, want 2; checks: %v", len(result.Checks), checkNames(result.Checks))
	}
	findCheck(t, result, "service_running", CheckPass)
	findCheck(t, result, "error_logs", CheckPass)
	for _, c := range result.Checks {
		if c.Name == "http_internal" || c.Name == "http_public" {
			t.Fatalf("%s should not be present for recorded php-nginx worker; checks: %v", c.Name, result.Checks)
		}
	}
}

func TestVerify_PhpNginxWeb_RecordedSetup_HTTPProbed(t *testing.T) {
	t.Parallel()

	recordedWeb := true
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "phpweb", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "php-nginx@8.4", ServiceStackTypeCategoryName: "USER"}, Status: platform.ReadServiceStatus("ACTIVE"), SubdomainAccess: false, Ports: []platform.Port{{Port: 80, Scheme: "http"}}},
		}).
		WithLogAccess(&platform.LogAccess{URL: "http://logs.test"})

	result, err := VerifyWithRuntimeMeta(context.Background(), mock, platform.NewMockLogFetcher(), alwaysOKHTTPDoer{}, "proj-1", "phpweb", RuntimeMeta{
		ServesHTTP: recordedWeb,
		Recorded:   true,
		Setup:      "dev",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Status != StatusDegraded {
		t.Errorf("Status = %q, want degraded", result.Status)
	}
	if result.RuntimeClass != "implicit" {
		t.Errorf("RuntimeClass = %q, want implicit", result.RuntimeClass)
	}
	if !strings.Contains(result.RuntimeClassification, "classified HTTP runtime from deployed setup \"dev\"") {
		t.Errorf("RuntimeClassification = %q, want deployed setup provenance", result.RuntimeClassification)
	}
	findCheck(t, result, "http_internal", CheckPass)
	findCheck(t, result, "http_public", CheckFail)
}

func TestVerify_WorkerRuntime_NoHTTPChecks(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "worker", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22", ServiceStackTypeCategoryName: "USER"}, Status: platform.ReadServiceStatus("ACTIVE")},
		}).
		WithLogAccess(&platform.LogAccess{URL: "http://logs.test"})

	fetcher := &callbackLogFetcher{fn: func(params platform.LogFetchParams) ([]platform.LogEntry, error) {
		return nil, nil
	}}

	result, err := Verify(context.Background(), mock, fetcher, alwaysOKHTTPDoer{}, "proj-1", "worker")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Status != "healthy" {
		t.Errorf("Status = %q, want healthy", result.Status)
	}
	// Worker: service_running + error_logs = 2 checks
	if len(result.Checks) != 2 {
		t.Fatalf("Checks count = %d, want 2; checks: %v", len(result.Checks), checkNames(result.Checks))
	}
	findCheck(t, result, "service_running", "pass")
	findCheck(t, result, "error_logs", "pass")

	// No HTTP checks for workers.
	for _, c := range result.Checks {
		if c.Name == "http_internal" || c.Name == "http_public" {
			t.Errorf("%s should not be present for worker runtime", c.Name)
		}
	}
}

func TestVerify_ManagedRunning(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "db", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "postgresql@16", ServiceStackTypeCategoryName: "STANDARD"}, Status: platform.ReadServiceStatus("ACTIVE")},
		})

	result, err := Verify(context.Background(), mock, platform.NewMockLogFetcher(), alwaysOKHTTPDoer{}, "proj-1", "db")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Hostname != "db" {
		t.Errorf("Hostname = %q, want db", result.Hostname)
	}
	if result.Type != "managed" {
		t.Errorf("Type = %q, want managed", result.Type)
	}
	if result.Status != "healthy" {
		t.Errorf("Status = %q, want healthy", result.Status)
	}
	if len(result.Checks) != 1 {
		t.Fatalf("Checks count = %d, want 1", len(result.Checks))
	}
	if result.Checks[0].Name != "service_running" {
		t.Errorf("Check name = %q, want service_running", result.Checks[0].Name)
	}
	if result.Checks[0].Status != "pass" {
		t.Errorf("Check status = %q, want pass", result.Checks[0].Status)
	}
}

func TestVerify_ManagedStopped(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "db", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "postgresql@16", ServiceStackTypeCategoryName: "STANDARD"}, Status: platform.ReadServiceStatus("RESTARTING")},
		})

	result, err := Verify(context.Background(), mock, platform.NewMockLogFetcher(), alwaysOKHTTPDoer{}, "proj-1", "db")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.Status != "unhealthy" {
		t.Errorf("Status = %q, want unhealthy", result.Status)
	}
	if result.Checks[0].Status != "fail" {
		t.Errorf("service_running status = %q, want fail", result.Checks[0].Status)
	}
	if !strings.Contains(result.Checks[0].Detail, "RESTARTING") {
		t.Errorf("detail = %q, want to contain RESTARTING", result.Checks[0].Detail)
	}
}

func TestVerify_LogFetchError(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "app", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22", ServiceStackTypeCategoryName: "USER"}, Status: platform.ReadServiceStatus("ACTIVE"), Ports: []platform.Port{{Port: 3000}}},
		}).
		WithError("GetProjectLog", fmt.Errorf("log backend down"))

	result, err := Verify(context.Background(), mock, platform.NewMockLogFetcher(), alwaysOKHTTPDoer{}, "proj-1", "app")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Log checks should be skip, not fail.
	for _, c := range result.Checks {
		if c.Name == "error_logs" {
			if c.Status != "skip" {
				t.Errorf("Check %q: status = %q, want skip", c.Name, c.Status)
			}
			if !strings.Contains(c.Detail, "log backend unavailable") {
				t.Errorf("Check %q: detail = %q, want to contain 'log backend unavailable'", c.Name, c.Detail)
			}
		}
	}
}

func TestVerify_ServiceNotFound(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "app"},
		})

	_, err := Verify(context.Background(), mock, platform.NewMockLogFetcher(), alwaysOKHTTPDoer{}, "proj-1", "nonexistent")
	if err == nil {
		t.Fatal("expected error for nonexistent service")
	}
	pe, ok := err.(*platform.PlatformError)
	if !ok {
		t.Fatalf("expected *PlatformError, got %T: %v", err, err)
	}
	if pe.Code != platform.ErrServiceNotFound {
		t.Errorf("error code = %q, want %q", pe.Code, platform.ErrServiceNotFound)
	}
}

// --- PublicAccessInput matrix (docs/spec-workflows.md §8 O3 PA-4) ---

// recordingHTTPDoer answers every request with 200 OK and records every
// requested URL — used to assert WHICH url a probe hit (the subdomain URL,
// specifically), which alwaysOKHTTPDoer cannot do.
type recordingHTTPDoer struct {
	urls []string
}

func (d *recordingHTTPDoer) Do(req *http.Request) (*http.Response, error) {
	d.urls = append(d.urls, req.URL.String())
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("OK"))}, nil
}

// TestVerify_PublicAccess_Matrix_Table pins PA-4's http_internal/http_public
// rule set: PublicAccessInput{Record.Intent, DeferredStart} × the live
// ObservePublicAccess read together decide http_internal's skip/probe and
// http_public's skip/pending/fail/probe, independent of the old single
// "subdomain off ⇒ fail" rule. Each row's oracle is PA-4's verbatim text
// (docs/spec-workflows.md §8 O3), not the pre-existing implementation.
func TestVerify_PublicAccess_Matrix_Table(t *testing.T) {
	t.Parallel()

	dynamicSvc := func(subdomainAccess bool) platform.ServiceStack {
		return platform.ServiceStack{
			ID: "svc-1", Name: "app",
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22", ServiceStackTypeCategoryName: "USER"},
			Status:               platform.ReadServiceStatus("ACTIVE"),
			SubdomainAccess:      subdomainAccess,
			Ports:                []platform.Port{{Port: 3000}},
		}
	}

	t.Run("auto/off/listener: internal pass, public fail+recovery", func(t *testing.T) {
		t.Parallel()
		mock := platform.NewMock().WithServices([]platform.ServiceStack{dynamicSvc(false)})
		result, err := VerifyWithMeta(context.Background(), mock, platform.NewMockLogFetcher(), alwaysOKHTTPDoer{}, "proj-1", "app",
			RuntimeMeta{}, PublicAccessInput{Record: topology.PublicAccessRecord{Intent: topology.PublicAccessAuto}, DeferredStart: false})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		findCheck(t, result, "http_internal", CheckPass)
		httpPublic := findCheck(t, result, "http_public", CheckFail)
		if httpPublic.Recovery == nil || httpPublic.Recovery.Tool != "zerops_subdomain" {
			t.Errorf("http_public.Recovery = %+v, want zerops_subdomain enable", httpPublic.Recovery)
		}
	})

	t.Run("auto/off/no-listener (deferred): internal skip, public skip, not degraded", func(t *testing.T) {
		t.Parallel()
		mock := platform.NewMock().WithServices([]platform.ServiceStack{dynamicSvc(false)})
		result, err := VerifyWithMeta(context.Background(), mock, platform.NewMockLogFetcher(), alwaysOKHTTPDoer{}, "proj-1", "app",
			RuntimeMeta{}, PublicAccessInput{Record: topology.PublicAccessRecord{Intent: topology.PublicAccessAuto}, DeferredStart: true})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		findCheck(t, result, "http_internal", CheckSkip)
		findCheck(t, result, "http_public", CheckSkip)
		if result.Status == StatusDegraded {
			t.Errorf("Status = %q, want not degraded (skip must never degrade)", result.Status)
		}
	})

	t.Run("auto/on: public probe hits the resolved subdomain URL", func(t *testing.T) {
		t.Parallel()
		mock := platform.NewMock().
			WithServices([]platform.ServiceStack{dynamicSvc(true)}).
			WithProject(&platform.Project{ID: "proj-1", SubdomainHost: "a001.prg1.zerops.app"})
		wantURL := BuildSubdomainURL("app", "a001.prg1.zerops.app", 3000)
		if wantURL == "" {
			t.Fatal("test setup: BuildSubdomainURL returned empty")
		}
		doer := &recordingHTTPDoer{}
		result, err := VerifyWithMeta(context.Background(), mock, platform.NewMockLogFetcher(), doer, "proj-1", "app",
			RuntimeMeta{}, PublicAccessInput{Record: topology.PublicAccessRecord{Intent: topology.PublicAccessAuto}})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		findCheck(t, result, "http_public", CheckPass)
		found := false
		for _, u := range doer.urls {
			if u == wantURL+"/" {
				found = true
			}
		}
		if !found {
			t.Errorf("probed URLs = %v, want to contain %q", doer.urls, wantURL+"/")
		}
	})

	t.Run("auto/enabling: public pending", func(t *testing.T) {
		t.Parallel()
		mock := platform.NewMock().
			WithServices([]platform.ServiceStack{dynamicSvc(false)}).
			WithProjectProcesses([]platform.Process{{
				ID: "proc-1", ActionName: "stack.enableSubdomainAccess", Status: platform.ProcessStatusPending,
				ServiceStacks: []platform.ServiceStackRef{{ID: "svc-1", Name: "app"}},
				Created:       "2026-09-13T10:00:00Z",
			}})
		result, err := VerifyWithMeta(context.Background(), mock, platform.NewMockLogFetcher(), alwaysOKHTTPDoer{}, "proj-1", "app",
			RuntimeMeta{}, PublicAccessInput{Record: topology.PublicAccessRecord{Intent: topology.PublicAccessAuto}})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		httpPublic := findCheck(t, result, "http_public", CheckPending)
		if httpPublic.Detail != "subdomain is being enabled" {
			t.Errorf("Detail = %q, want %q", httpPublic.Detail, "subdomain is being enabled")
		}
	})

	t.Run("none/off: public skip, no recovery, not degraded", func(t *testing.T) {
		t.Parallel()
		mock := platform.NewMock().WithServices([]platform.ServiceStack{dynamicSvc(false)})
		result, err := VerifyWithMeta(context.Background(), mock, platform.NewMockLogFetcher(), alwaysOKHTTPDoer{}, "proj-1", "app",
			RuntimeMeta{}, PublicAccessInput{Record: topology.PublicAccessRecord{Intent: topology.PublicAccessNone}})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		httpPublic := findCheck(t, result, "http_public", CheckSkip)
		if httpPublic.Recovery != nil {
			t.Errorf("Recovery = %+v, want nil", httpPublic.Recovery)
		}
		if want := `internal-only by intent: ` + closedNote("app"); httpPublic.Detail != want {
			t.Errorf("Detail = %q, want %q", httpPublic.Detail, want)
		}
		if result.Status == StatusDegraded {
			t.Errorf("Status = %q, want not degraded", result.Status)
		}
	})

	t.Run("domain (routing present)/off: public_domain check present, no subdomain recovery", func(t *testing.T) {
		t.Parallel()
		mock := platform.NewMock().
			WithServices([]platform.ServiceStack{dynamicSvc(false)}).
			WithPublicHTTPRoutings(platform.PublicHTTPRouting{
				ID: "routing-1",
				Domains: []platform.PublicHTTPDomain{
					{Name: "custom.example.com", DNSCheckStatus: "OK"},
				},
				Locations: []platform.PublicHTTPLocation{
					{Path: "/", Port: 3000, ServiceID: "svc-1"},
				},
			})
		result, err := VerifyWithMeta(context.Background(), mock, platform.NewMockLogFetcher(), alwaysOKHTTPDoer{}, "proj-1", "app",
			RuntimeMeta{}, PublicAccessInput{Record: topology.PublicAccessRecord{Intent: topology.PublicAccessNone}})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		domainCheck := findCheck(t, result, "public_domain", CheckPass)
		if !strings.Contains(domainCheck.Detail, "custom.example.com") {
			t.Errorf("Detail = %q, want to mention the domain", domainCheck.Detail)
		}
		for _, c := range result.Checks {
			if c.Recovery != nil {
				t.Errorf("check %q carries Recovery %+v, want none for domain intent", c.Name, c.Recovery)
			}
		}
	})

	t.Run("subdomain/off/listener: fail+recovery", func(t *testing.T) {
		t.Parallel()
		mock := platform.NewMock().WithServices([]platform.ServiceStack{dynamicSvc(false)})
		result, err := VerifyWithMeta(context.Background(), mock, platform.NewMockLogFetcher(), alwaysOKHTTPDoer{}, "proj-1", "app",
			RuntimeMeta{}, PublicAccessInput{Record: topology.PublicAccessRecord{Intent: topology.PublicAccessSubdomain}})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		httpPublic := findCheck(t, result, "http_public", CheckFail)
		if httpPublic.Recovery == nil || httpPublic.Recovery.Tool != "zerops_subdomain" {
			t.Errorf("Recovery = %+v, want zerops_subdomain enable", httpPublic.Recovery)
		}
	})

	t.Run("worker runtime class: no http checks at all", func(t *testing.T) {
		t.Parallel()
		mock := platform.NewMock().WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "worker", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22", ServiceStackTypeCategoryName: "USER"}, Status: platform.ReadServiceStatus("ACTIVE")},
		})
		result, err := VerifyWithMeta(context.Background(), mock, platform.NewMockLogFetcher(), alwaysOKHTTPDoer{}, "proj-1", "worker",
			RuntimeMeta{}, PublicAccessInput{Record: topology.PublicAccessRecord{Intent: topology.PublicAccessAuto}})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for _, c := range result.Checks {
			if c.Name == "http_internal" || c.Name == "http_public" {
				t.Errorf("%s should not be present for worker runtime; checks: %v", c.Name, checkNames(result.Checks))
			}
		}
	})
}

// TestVerify_NotRunning_IntentNone_NoSubdomainRecovery pins that the
// not-running short-circuit (verify.go's runningCheck.Status != CheckPass
// branch) never emits the subdomain-enable Recovery for `none`/`domain`
// intent — the parallel hint is intent-gated the same way the running path
// is (PA-4's "never for none/domain").
func TestVerify_NotRunning_IntentNone_NoSubdomainRecovery(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{
				ID: "svc-1", Name: "app",
				ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22", ServiceStackTypeCategoryName: "USER"},
				Status:               platform.ReadServiceStatus("FAILED"),
				SubdomainAccess:      false,
				Ports:                []platform.Port{{Port: 3000}},
			},
		})

	result, err := VerifyWithMeta(context.Background(), mock, platform.NewMockLogFetcher(), alwaysOKHTTPDoer{}, "proj-1", "app",
		RuntimeMeta{}, PublicAccessInput{Record: topology.PublicAccessRecord{Intent: topology.PublicAccessNone}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	httpPublic := findCheck(t, result, "http_public", CheckSkip)
	if httpPublic.Recovery != nil {
		t.Errorf("http_public.Recovery = %+v, want nil for intent=none even while service is down", httpPublic.Recovery)
	}
}

// --- Individual check function tests ---

func TestCheckHTTPRoot_Success(t *testing.T) {
	t.Parallel()

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "Hello World")
	}))
	defer srv.Close()

	c := checkHTTPRoot(context.Background(), srv.Client(), srv.URL)
	if c.Status != CheckPass {
		t.Errorf("status = %q, want pass", c.Status)
	}
	if c.Name != "http_public" {
		t.Errorf("name = %q, want http_public", c.Name)
	}
	if c.HTTPStatus != 200 {
		t.Errorf("httpStatus = %d, want 200", c.HTTPStatus)
	}
}

// TestCheckHTTPRoot_4xxFails locks the inverted rule introduced by Phase 3
// of plans/eval-review-20260518-subset/fix-plan.md: 4xx HTTP responses on
// `/` now FAIL the check (with the status + body excerpt surfaced in detail)
// rather than passing as "server alive."
//
// History: a previous iteration of this check passed on any non-5xx to
// avoid flagging API-only services as "degraded" over `/` 404. Eval
// review 20260518-subset revealed the opposite trap: agents read
// `http_root: pass, httpStatus: 404` as proof the user's endpoints work
// and signed off broken services on `api-node-postgres-classic-dev` and
// related scenarios. The new semantic answers "is the root endpoint
// serving a real response?" — pass on 2xx/3xx, fail on 4xx/5xx.
//
// API-only services where `/` is legitimately not served now produce a
// `fail` that the agent must reason about: verify a real endpoint, or
// accept the failure as cosmetic and surface to the user. Either is
// honest about state. Reachability-only probing (the "is the server up
// at all?" question) lives in WaitHTTPReady for L7 propagation polling.
func TestCheckHTTPRoot_4xxFails(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		handler        http.HandlerFunc
		wantHTTPStatus int
	}{
		{
			name: "404 Not Found (API-only service with no root route)",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, "Not Found")
			},
			wantHTTPStatus: 404,
		},
		{
			name: "401 Unauthorized (auth-gated root)",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprint(w, "Unauthorized")
			},
			wantHTTPStatus: 401,
		},
		{
			name: "405 Method Not Allowed",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusMethodNotAllowed)
			},
			wantHTTPStatus: 405,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewTLSServer(tt.handler)
			defer srv.Close()

			c := checkHTTPRoot(context.Background(), srv.Client(), srv.URL)
			if c.Status != CheckFail {
				t.Errorf("status = %q, want fail (4xx must not pass — agent reads `pass + 4xx` as endpoint working)", c.Status)
			}
			if c.HTTPStatus != tt.wantHTTPStatus {
				t.Errorf("httpStatus = %d, want %d", c.HTTPStatus, tt.wantHTTPStatus)
			}
			if !strings.Contains(c.Detail, "verify a real endpoint or accept as cosmetic") {
				t.Errorf("Detail must teach the agent the resolution path; got %q", c.Detail)
			}
		})
	}
}

// TestCheckHTTPRoot_ServerError_Fail locks the other half of the rule:
// 5xx responses DO fail the check. The server is reachable but broken.
// This is the only status-based failure mode for http_root.
func TestCheckHTTPRoot_ServerError_Fail(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		handler        http.HandlerFunc
		wantDetail     string
		wantHTTPStatus int
	}{
		{
			name: "502 Bad Gateway",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusBadGateway)
				fmt.Fprint(w, "Bad Gateway")
			},
			wantDetail:     "HTTP 502",
			wantHTTPStatus: 502,
		},
		{
			name: "500 Internal Server Error",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprint(w, "Internal Server Error")
			},
			wantDetail:     "HTTP 500",
			wantHTTPStatus: 500,
		},
		{
			name: "503 Service Unavailable",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
			},
			wantDetail:     "HTTP 503",
			wantHTTPStatus: 503,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewTLSServer(tt.handler)
			defer srv.Close()

			c := checkHTTPRoot(context.Background(), srv.Client(), srv.URL)
			if c.Status != CheckFail {
				t.Errorf("status = %q, want fail", c.Status)
			}
			if !strings.Contains(c.Detail, tt.wantDetail) {
				t.Errorf("detail = %q, want to contain %q", c.Detail, tt.wantDetail)
			}
			if c.HTTPStatus != tt.wantHTTPStatus {
				t.Errorf("httpStatus = %d, want %d", c.HTTPStatus, tt.wantHTTPStatus)
			}
		})
	}
}

func TestBatchLogChecks_NoErrors_Pass(t *testing.T) {
	t.Parallel()

	logAccess := &platform.LogAccess{URL: "http://logs.test"}
	fetcher := &callbackLogFetcher{fn: func(params platform.LogFetchParams) ([]platform.LogEntry, error) {
		return nil, nil // no errors
	}}

	checks := batchLogChecks(context.Background(), fetcher, logAccess, nil, "svc-1")
	if len(checks) != 1 {
		t.Fatalf("expected 1 check, got %d", len(checks))
	}
	if checks[0].Name != "error_logs" {
		t.Errorf("name = %q, want error_logs", checks[0].Name)
	}
	if checks[0].Status != CheckPass {
		t.Errorf("status = %q, want pass", checks[0].Status)
	}
}

func TestBatchLogChecks_ErrorsFound_Info(t *testing.T) {
	t.Parallel()

	logAccess := &platform.LogAccess{URL: "http://logs.test"}
	fetcher := &callbackLogFetcher{fn: func(params platform.LogFetchParams) ([]platform.LogEntry, error) {
		if params.Severity == "error" {
			return []platform.LogEntry{
				{Message: "Error: something broke"},
				{Message: "Error: another thing"},
			}, nil
		}
		return nil, nil
	}}

	checks := batchLogChecks(context.Background(), fetcher, logAccess, nil, "svc-1")
	if len(checks) != 1 {
		t.Fatalf("expected 1 check, got %d", len(checks))
	}
	if checks[0].Status != CheckInfo {
		t.Errorf("status = %q, want info", checks[0].Status)
	}
	if !strings.Contains(checks[0].Detail, "Error: something broke") {
		t.Errorf("detail = %q, want to contain error message", checks[0].Detail)
	}
}

func TestBatchLogChecks_LogBackendError_Skip(t *testing.T) {
	t.Parallel()

	checks := batchLogChecks(context.Background(), platform.NewMockLogFetcher(), nil, fmt.Errorf("log backend down"), "svc-1")
	if len(checks) != 1 {
		t.Fatalf("expected 1 check, got %d", len(checks))
	}
	if checks[0].Status != CheckSkip {
		t.Errorf("status = %q, want skip", checks[0].Status)
	}
}

func TestCheckServiceRunning(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		status     string
		wantStatus string
	}{
		{"active", "ACTIVE", "pass"},
		{"a word outside the Zerops list", "RUNNING", "fail"},
		{"active", "ACTIVE", "pass"},
		{"ready to deploy", "READY_TO_DEPLOY", "fail"},
		{"restarting", "RESTARTING", "fail"},
		{"stopped", "STOPPED", "fail"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			svc := &platform.ServiceStack{Status: platform.ReadServiceStatus(tt.status)}
			c := checkServiceRunning(context.Background(), platform.NewMock(), nil, "proj-1", svc)
			if c.Status != tt.wantStatus {
				t.Errorf("status = %q, want %q", c.Status, tt.wantStatus)
			}
		})
	}
}

// --- Status aggregation ---

func TestVerify_StatusAggregation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		checks []CheckResult
		want   string
	}{
		{
			name: "all pass → healthy",
			checks: []CheckResult{
				{Status: "pass"}, {Status: "pass"}, {Status: "pass"},
			},
			want: "healthy",
		},
		{
			name: "pass and skip → healthy",
			checks: []CheckResult{
				{Status: "pass"}, {Status: "skip"}, {Status: "pass"},
			},
			want: "healthy",
		},
		{
			name: "one fail with pass → degraded",
			checks: []CheckResult{
				{Status: "pass"}, {Status: "fail"}, {Status: "pass"},
			},
			want: "degraded",
		},
		{
			name: "service_running fail → unhealthy",
			checks: []CheckResult{
				{Name: "service_running", Status: "fail"}, {Status: "skip"},
			},
			want: "unhealthy",
		},
		{
			name: "info with pass → healthy",
			checks: []CheckResult{
				{Status: "pass"}, {Status: "info"}, {Status: "pass"},
			},
			want: "healthy",
		},
		{
			name: "info with skip → healthy",
			checks: []CheckResult{
				{Status: "pass"}, {Status: "info"}, {Status: "skip"},
			},
			want: "healthy",
		},
		{
			name: "info with fail → degraded (fail wins)",
			checks: []CheckResult{
				{Status: "pass"}, {Status: "info"}, {Status: "fail"},
			},
			want: "degraded",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := aggregateStatus(tt.checks)
			if got != tt.want {
				t.Errorf("aggregateStatus() = %q, want %q", got, tt.want)
			}
		})
	}
}

// --- truncateBody ---

func TestTruncateBody(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		body string
		max  int
		want string
	}{
		{"short", "hello", 10, "hello"},
		{"exact", "hello", 5, "hello"},
		{"truncated", "hello world", 5, "hello..."},
		{"empty", "", 10, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := truncateBody([]byte(tt.body), tt.max)
			if got != tt.want {
				t.Errorf("truncateBody(%q, %d) = %q, want %q", tt.body, tt.max, got, tt.want)
			}
		})
	}
}

// --- VerifyAll ---

func TestVerifyAll_AllHealthy(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "app", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22", ServiceStackTypeCategoryName: "USER"}, Status: platform.ReadServiceStatus("ACTIVE"), SubdomainAccess: true, Ports: []platform.Port{{Port: 3000}}},
			{ID: "svc-2", Name: "db", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "postgresql@16", ServiceStackTypeCategoryName: "STANDARD"}, Status: platform.ReadServiceStatus("ACTIVE")},
		}).
		WithProject(&platform.Project{ID: "proj-1", SubdomainHost: "a001"}).
		WithLogAccess(&platform.LogAccess{URL: "http://logs.test"})

	fetcher := &callbackLogFetcher{fn: func(params platform.LogFetchParams) ([]platform.LogEntry, error) {
		if params.Search != "" {
			return []platform.LogEntry{{Message: "listening"}}, nil
		}
		return nil, nil
	}}

	services, err := VerifyAllWithMeta(context.Background(), mock, fetcher, alwaysOKHTTPDoer{}, "proj-1", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	result := SummarizeVerify(services)
	if result.Status() != "healthy" {
		t.Errorf("Status = %q, want healthy", result.Status())
	}
	if len(services) != 2 {
		t.Errorf("Services count = %d, want 2", len(services))
	}
	if !strings.Contains(result.Summary(), "2/2") {
		t.Errorf("Summary = %q, want to contain '2/2'", result.Summary())
	}
}

func TestVerifyAll_MixedResults(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "app", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22", ServiceStackTypeCategoryName: "USER"}, Status: platform.ReadServiceStatus("READY_TO_DEPLOY"), Ports: []platform.Port{{Port: 3000}}},
			{ID: "svc-2", Name: "db", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "postgresql@16", ServiceStackTypeCategoryName: "STANDARD"}, Status: platform.ReadServiceStatus("ACTIVE")},
		})

	services, err := VerifyAllWithMeta(context.Background(), mock, platform.NewMockLogFetcher(), alwaysOKHTTPDoer{}, "proj-1", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	result := SummarizeVerify(services)
	if result.Status() != "degraded" {
		t.Errorf("Status = %q, want degraded", result.Status())
	}
	if len(services) != 2 {
		t.Errorf("Services count = %d, want 2", len(services))
	}
	if !strings.Contains(result.Summary(), "1/2") {
		t.Errorf("Summary = %q, want to contain '1/2'", result.Summary())
	}
}

func TestVerifyAll_EmptyProject(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{})

	services, err := VerifyAllWithMeta(context.Background(), mock, platform.NewMockLogFetcher(), alwaysOKHTTPDoer{}, "proj-1", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	result := SummarizeVerify(services)
	if result.Status() != "healthy" {
		t.Errorf("Status = %q, want healthy", result.Status())
	}
	if len(services) != 0 {
		t.Errorf("Services count = %d, want 0", len(services))
	}
}

func TestVerifyAll_SingleListServicesCall(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "app1", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22", ServiceStackTypeCategoryName: "USER"}, Status: platform.ReadServiceStatus("ACTIVE"), Ports: []platform.Port{{Port: 3000}}},
			{ID: "svc-2", Name: "app2", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "go@1", ServiceStackTypeCategoryName: "USER"}, Status: platform.ReadServiceStatus("ACTIVE"), Ports: []platform.Port{{Port: 8080}}},
			{ID: "svc-3", Name: "db", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "postgresql@16", ServiceStackTypeCategoryName: "STANDARD"}, Status: platform.ReadServiceStatus("ACTIVE")},
			{ID: "svc-4", Name: "cache", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "valkey@7.2", ServiceStackTypeCategoryName: "STANDARD"}, Status: platform.ReadServiceStatus("ACTIVE")},
			{ID: "svc-5", Name: "worker", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "python@3.12", ServiceStackTypeCategoryName: "USER"}, Status: platform.ReadServiceStatus("ACTIVE")},
		}).
		WithLogAccess(&platform.LogAccess{URL: "http://logs.test"})

	fetcher := &callbackLogFetcher{fn: func(params platform.LogFetchParams) ([]platform.LogEntry, error) {
		if params.Search != "" {
			return []platform.LogEntry{{Message: "listening"}}, nil
		}
		return nil, nil
	}}

	services, err := VerifyAllWithMeta(context.Background(), mock, fetcher, alwaysOKHTTPDoer{}, "proj-1", nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(services) != 5 {
		t.Errorf("Services count = %d, want 5", len(services))
	}

	// VerifyAll should call ListServicesDirect exactly once, not 1+N times.
	calls := mock.CallCounts["ListServicesDirect"]
	if calls != 1 {
		t.Errorf("ListServicesDirect called %d times, want 1 (was %d before fix)", calls, 1+len(services))
	}
}

// findCheck finds a check by name and asserts its status.
func findCheck(t *testing.T, result *VerifyResult, name, wantStatus string) CheckResult {
	t.Helper()
	for _, c := range result.Checks {
		if c.Name == name {
			if c.Status != wantStatus {
				t.Errorf("Check %q: status = %q, want %q", name, c.Status, wantStatus)
			}
			return c
		}
	}
	t.Fatalf("Check %q not found in %v", name, checkNames(result.Checks))
	return CheckResult{}
}

// checkNames returns a slice of check names for debug output.
func checkNames(checks []CheckResult) []string {
	names := make([]string, len(checks))
	for i, c := range checks {
		names[i] = c.Name
	}
	return names
}

// TestVerify_DevPorts_EachDeclaredPort (TEST-PLAN E1 #11): a dev service
// declaring several dev servers gets one http_internal check per server on
// its own port, and while the subdomain is on one http_public per running
// server on that port's subdomain address. A crashed server fails, a
// stopped one is skipped; neither is probed.
func TestVerify_DevPorts_EachDeclaredPort(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{
			ID: "svc-1", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE"), SubdomainAccess: true,
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22", ServiceStackTypeCategoryName: "USER"},
			Ports:                []platform.Port{{Port: 3000, HTTPSupport: true}, {Port: 8080, HTTPSupport: true}, {Port: 9000, HTTPSupport: true}, {Port: 9100, HTTPSupport: true}},
		}}).
		WithProject(&platform.Project{ID: "proj-1", SubdomainHost: "a001.prg1.zerops.app"})
	doer := &recordingHTTPDoer{}
	input := defaultPublicAccessInput()
	input.DevPorts = []DevPort{
		{Name: "web", Port: 3000, Status: devsup.StatusRunning},
		{Name: "api", Port: 8080, Status: devsup.StatusRunning},
		{Name: "admin", Port: 9000, Status: devsup.StatusCrashed},
		{Name: "docs", Port: 9100, Status: devsup.StatusStopped},
	}
	result, err := VerifyWithMeta(context.Background(), mock, platform.NewMockLogFetcher(), doer, "proj-1", "appdev", RuntimeMeta{}, input)
	if err != nil {
		t.Fatalf("VerifyWithMeta: %v", err)
	}
	type key struct {
		name, server string
		port         int
	}
	got := map[key]string{}
	gotURL := map[key]string{}
	for _, c := range result.Checks {
		if c.Name == "http_internal" || c.Name == "http_public" {
			got[key{c.Name, c.Server, c.Port}] = c.Status
			gotURL[key{c.Name, c.Server, c.Port}] = c.URL
		}
	}
	wantURL := map[key]string{
		{"http_internal", "web", 3000}: "http://appdev:3000/",
		{"http_internal", "api", 8080}: "http://appdev:8080/",
		{"http_public", "web", 3000}:   "https://appdev-a001-3000.prg1.zerops.app/",
		{"http_public", "api", 8080}:   "https://appdev-a001-8080.prg1.zerops.app/",
	}
	for k := range got {
		if gotURL[k] != wantURL[k] {
			t.Errorf("%v url = %q, want %q", k, gotURL[k], wantURL[k])
		}
	}
	want := map[key]string{
		{"http_internal", "web", 3000}:   CheckPass,
		{"http_internal", "api", 8080}:   CheckPass,
		{"http_internal", "admin", 9000}: CheckFail,
		{"http_internal", "docs", 9100}:  CheckSkip,
		{"http_public", "web", 3000}:     CheckPass,
		{"http_public", "api", 8080}:     CheckPass,
	}
	if len(got) != len(want) {
		t.Errorf("checks = %v, want %v", got, want)
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%v = %q, want %q (all: %v)", k, got[k], w, got)
		}
	}
	probed := strings.Join(doer.urls, " ")
	for _, u := range []string{"http://appdev:3000/", "http://appdev:8080/"} {
		if !strings.Contains(probed, u) {
			t.Errorf("internal %s not probed; probed: %s", u, probed)
		}
	}
	for _, port := range []string{"9000", "9100"} {
		if strings.Contains(probed, port) {
			t.Errorf("a server not running on %s was probed: %s", port, probed)
		}
	}
	public := 0
	for _, u := range doer.urls {
		if strings.HasPrefix(u, "https://") {
			public++
		}
	}
	if public < 2 {
		t.Errorf("public probes = %d, want one per running port: %s", public, probed)
	}
}

// TestVerify_DevPorts_ProbeEachServersHealthPath: a dev server that declares
// a healthPath is checked at that path, inside and on its subdomain address;
// one that declares none is checked at `/`.
func TestVerify_DevPorts_ProbeEachServersHealthPath(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{
			ID: "svc-1", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE"), SubdomainAccess: true,
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22", ServiceStackTypeCategoryName: "USER"},
			Ports:                []platform.Port{{Port: 3000, HTTPSupport: true}, {Port: 8080, HTTPSupport: true}},
		}}).
		WithProject(&platform.Project{ID: "proj-1", SubdomainHost: "a001.prg1.zerops.app"})
	doer := &recordingHTTPDoer{}
	input := defaultPublicAccessInput()
	input.DevPorts = []DevPort{
		{Name: "web", Port: 3000, Status: devsup.StatusRunning},
		{Name: "api", Port: 8080, Status: devsup.StatusRunning, HealthPath: "/actuator/health"},
	}
	if _, err := VerifyWithMeta(context.Background(), mock, platform.NewMockLogFetcher(), doer, "proj-1", "appdev", RuntimeMeta{}, input); err != nil {
		t.Fatalf("VerifyWithMeta: %v", err)
	}
	want := []string{
		"http://appdev:3000/",
		"http://appdev:8080/actuator/health",
		"https://appdev-a001-3000.prg1.zerops.app/",
		"https://appdev-a001-8080.prg1.zerops.app/actuator/health",
	}
	for _, u := range want {
		if !slices.Contains(doer.urls, u) {
			t.Errorf("%s not probed; probed: %v", u, doer.urls)
		}
	}
	for _, u := range []string{"http://appdev:8080/", "https://appdev-a001-8080.prg1.zerops.app/"} {
		if slices.Contains(doer.urls, u) {
			t.Errorf("api probed at / although it declares /actuator/health: %v", doer.urls)
		}
	}
}

// TestVerify_HealthPath_ProbedInsideAndPublic: a service whose health path is
// not `/` (a deployed readinessCheck path, or its one dev server's
// healthPath) is checked at that path, over the project network and on its
// subdomain address.
func TestVerify_HealthPath_ProbedInsideAndPublic(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{
			ID: "svc-1", Name: "apistage", Status: platform.ReadServiceStatus("ACTIVE"), SubdomainAccess: true,
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22", ServiceStackTypeCategoryName: "USER"},
			Ports:                []platform.Port{{Port: 3000, HTTPSupport: true}},
		}}).
		WithProject(&platform.Project{ID: "proj-1", SubdomainHost: "a001.prg1.zerops.app"})
	doer := &recordingHTTPDoer{}
	input := defaultPublicAccessInput()
	input.HealthPath = "/api/health"
	if _, err := VerifyWithMeta(context.Background(), mock, platform.NewMockLogFetcher(), doer, "proj-1", "apistage", RuntimeMeta{}, input); err != nil {
		t.Fatalf("VerifyWithMeta: %v", err)
	}
	for _, u := range []string{"http://apistage:3000/api/health", "https://apistage-a001-3000.prg1.zerops.app/api/health"} {
		if !slices.Contains(doer.urls, u) {
			t.Errorf("%s not probed; probed: %v", u, doer.urls)
		}
	}
	for _, u := range doer.urls {
		if strings.HasSuffix(u, ":3000/") || strings.HasSuffix(u, ".zerops.app/") {
			t.Errorf("probed / although the health path is /api/health: %v", doer.urls)
		}
	}
}

// A pass on a health path names that path as the one probed, never `/`: the
// detail read "GET / probed only" over a pass on /actuator/health.
func TestVerify_APassOnAHealthPathNamesThePathItProbed(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{
			ID: "svc-1", Name: "vetsstage", Status: platform.ReadServiceStatus("ACTIVE"), SubdomainAccess: true,
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "java@21", ServiceStackTypeCategoryName: "USER"},
			Ports:                []platform.Port{{Port: 8080, HTTPSupport: true}},
		}}).
		WithProject(&platform.Project{ID: "proj-1", SubdomainHost: "a001.prg1.zerops.app"})
	input := defaultPublicAccessInput()
	input.HealthPath = "/actuator/health"
	result, err := VerifyWithMeta(context.Background(), mock, platform.NewMockLogFetcher(), &recordingHTTPDoer{}, "proj-1", "vetsstage", RuntimeMeta{}, input)
	if err != nil {
		t.Fatalf("VerifyWithMeta: %v", err)
	}
	probes := 0
	for _, c := range result.Checks {
		if c.Name != checkNameHTTPInternal && c.Name != checkNameHTTPRoot {
			continue
		}
		probes++
		if c.Status != CheckPass {
			t.Errorf("%s status = %s, want pass", c.Name, c.Status)
		}
		if !strings.Contains(c.Detail, "GET /actuator/health probed only") || strings.Contains(c.Detail, "GET / ") {
			t.Errorf("%s detail = %q, want it to name GET /actuator/health and not GET /", c.Name, c.Detail)
		}
	}
	if probes != 2 {
		t.Errorf("http checks = %d, want the internal and the public one: %+v", probes, result.Checks)
	}
}

// TestHostRefusedInside_PairsByPort: an internal 4xx becomes info only when
// the public check for the same port passed.
func TestHostRefusedInside_PairsByPort(t *testing.T) {
	t.Parallel()
	checks := []CheckResult{
		{Name: checkNameHTTPInternal, Status: CheckFail, HTTPStatus: 403, Server: "web", Port: 3000},
		{Name: checkNameHTTPInternal, Status: CheckFail, HTTPStatus: 403, Server: "api", Port: 8080},
		{Name: checkNameHTTPRoot, Status: CheckPass, Server: "web", Port: 3000},
		{Name: checkNameHTTPRoot, Status: CheckFail, HTTPStatus: 502, Server: "api", Port: 8080},
	}
	hostRefusedInside(checks)
	if checks[0].Status != CheckInfo {
		t.Errorf("web internal = %q, want info (its public address serves)", checks[0].Status)
	}
	if checks[1].Status != CheckFail {
		t.Errorf("api internal = %q, want fail (its public address does not serve)", checks[1].Status)
	}
}
