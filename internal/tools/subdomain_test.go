// Tests for: subdomain.go — zerops_subdomain MCP tool handler.

package tools

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// stubHTTPAlwaysOK is a minimal ops.HTTPDoer that returns 200 for every
// request without touching the network. Used by subdomain tests that don't
// exercise the L7-readiness path — tests that do exercise it use their own
// sequencingHTTP stub (or override via OverrideHTTPReadyConfigForTest).
type stubHTTPAlwaysOK struct{}

func (stubHTTPAlwaysOK) Do(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
}

var okHTTP ops.HTTPDoer = stubHTTPAlwaysOK{}

func TestSubdomainTool_EnableReturnsUrls(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "app",
				Ports: []platform.Port{{Port: 3000, Protocol: "tcp"}}},
		}).
		WithService(&platform.ServiceStack{
			ID: "svc-1", Name: "app",
			Ports: []platform.Port{{Port: 3000, Protocol: "tcp"}},
		}).
		WithProject(&platform.Project{
			ID: "proj-1", Name: "myproject", Status: "ACTIVE",
			SubdomainHost: "abc1.prg1.zerops.app",
		}).
		WithProcess(&platform.Process{
			ID:     "proc-subdomain-enable-svc-1",
			Status: platform.ProcessStatusFinished,
		})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterSubdomain(srv, mock, okHTTP, "proj-1", "", runtime.Info{})

	result := callTool(t, srv, "zerops_subdomain", map[string]any{
		"serviceHostname": "app", "action": "enable",
	})

	if result.IsError {
		t.Errorf("unexpected IsError: %s", getTextContent(t, result))
	}

	var sr ops.SubdomainResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &sr); err != nil {
		t.Fatalf("failed to parse result: %v", err)
	}
	if len(sr.SubdomainUrls) != 1 {
		t.Fatalf("expected 1 subdomain URL, got %d: %v", len(sr.SubdomainUrls), sr.SubdomainUrls)
	}
	want := "https://app-abc1-3000.prg1.zerops.app"
	if sr.SubdomainUrls[0] != want {
		t.Errorf("SubdomainUrls[0] = %q, want %q", sr.SubdomainUrls[0], want)
	}
}

func TestSubdomainTool_EnableReturnsUrls_BarePrefix(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "app",
				Ports: []platform.Port{{Port: 3000, Protocol: "tcp"}}},
		}).
		WithService(&platform.ServiceStack{
			ID: "svc-1", Name: "app",
			Ports: []platform.Port{{Port: 3000, Protocol: "tcp"}},
		}).
		WithProject(&platform.Project{
			ID: "proj-1", Name: "myproject", Status: "ACTIVE",
			SubdomainHost: "abc1", // bare prefix — no domain suffix
		}).
		WithServiceEnv("svc-1", []platform.ServiceEnvVar{
			{ID: "env-1", Key: "zeropsSubdomain", Content: "https://app-abc1-3000.prg1.zerops.app"},
		}).
		WithProcess(&platform.Process{
			ID:     "proc-subdomain-enable-svc-1",
			Status: platform.ProcessStatusFinished,
		})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterSubdomain(srv, mock, okHTTP, "proj-1", "", runtime.Info{})

	result := callTool(t, srv, "zerops_subdomain", map[string]any{
		"serviceHostname": "app", "action": "enable",
	})

	if result.IsError {
		t.Errorf("unexpected IsError: %s", getTextContent(t, result))
	}

	var sr ops.SubdomainResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &sr); err != nil {
		t.Fatalf("failed to parse result: %v", err)
	}
	if len(sr.SubdomainUrls) != 1 {
		t.Fatalf("expected 1 subdomain URL, got %d: %v", len(sr.SubdomainUrls), sr.SubdomainUrls)
	}
	want := "https://app-abc1-3000.prg1.zerops.app"
	if sr.SubdomainUrls[0] != want {
		t.Errorf("SubdomainUrls[0] = %q, want %q", sr.SubdomainUrls[0], want)
	}
}

func TestSubdomainTool_Enable_PollsProcess(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "api"}}).
		WithProcess(&platform.Process{
			ID:     "proc-subdomain-enable-svc-1",
			Status: platform.ProcessStatusFinished,
		})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterSubdomain(srv, mock, okHTTP, "proj-1", "", runtime.Info{})

	result := callTool(t, srv, "zerops_subdomain", map[string]any{
		"serviceHostname": "api", "action": "enable",
	})

	if result.IsError {
		t.Errorf("unexpected IsError: %s", getTextContent(t, result))
	}

	var sr ops.SubdomainResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &sr); err != nil {
		t.Fatalf("failed to parse result: %v", err)
	}
	if sr.Action != "enable" {
		t.Errorf("action = %q, want %q", sr.Action, "enable")
	}
	if sr.Process == nil {
		t.Fatal("expected process in result")
	}
	if sr.Process.Status != platform.ProcessStatusFinished {
		t.Errorf("process status = %q, want %q (tool must poll to completion)", sr.Process.Status, platform.ProcessStatusFinished)
	}
}

func TestSubdomainTool_Disable_PollsProcess(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "api", SubdomainAccess: true}}).
		WithProcess(&platform.Process{
			ID:     "proc-subdomain-disable-svc-1",
			Status: platform.ProcessStatusFinished,
		})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterSubdomain(srv, mock, okHTTP, "proj-1", "", runtime.Info{})

	result := callTool(t, srv, "zerops_subdomain", map[string]any{
		"serviceHostname": "api", "action": "disable",
	})

	if result.IsError {
		t.Errorf("unexpected IsError: %s", getTextContent(t, result))
	}

	var sr ops.SubdomainResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &sr); err != nil {
		t.Fatalf("failed to parse result: %v", err)
	}
	if sr.Process == nil {
		t.Fatal("expected process in result")
	}
	if sr.Process.Status != platform.ProcessStatusFinished {
		t.Errorf("process status = %q, want %q (tool must poll to completion)", sr.Process.Status, platform.ProcessStatusFinished)
	}
}

func TestSubdomainTool_InvalidAction(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "api"}})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterSubdomain(srv, mock, okHTTP, "proj-1", "", runtime.Info{})

	result := callTool(t, srv, "zerops_subdomain", map[string]any{
		"serviceHostname": "api", "action": "toggle",
	})

	if !result.IsError {
		t.Error("expected IsError for invalid action")
	}
}

func TestSubdomainTool_EmptyHostname(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterSubdomain(srv, mock, okHTTP, "proj-1", "", runtime.Info{})

	result := callTool(t, srv, "zerops_subdomain", map[string]any{
		"serviceHostname": "", "action": "enable",
	})

	if !result.IsError {
		t.Error("expected IsError for empty hostname")
	}
}

// openedMeanwhile is a client whose service reads off until zcp asks to switch
// its subdomain on, and on from then: someone else switched it on first.
type openedMeanwhile struct{ *platform.Mock }

func (c openedMeanwhile) GetService(ctx context.Context, serviceID string) (*platform.ServiceStack, error) {
	svc, err := c.Mock.GetService(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	read := *svc
	read.SubdomainAccess = c.CallCounts["EnableSubdomainAccess"] > 0
	return &read, nil
}

func TestSubdomainTool_Enable_FailedProcess_TreatedAsAlreadyEnabled(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "app",
				Ports: []platform.Port{{Port: 3000, Protocol: "tcp"}}},
		}).
		WithService(&platform.ServiceStack{
			ID: "svc-1", Name: "app",
			Ports: []platform.Port{{Port: 3000, Protocol: "tcp"}},
		}).
		WithProject(&platform.Project{
			ID: "proj-1", Name: "myproject", Status: "ACTIVE",
			SubdomainHost: "abc1.prg1.zerops.app",
		}).
		WithProcess(&platform.Process{
			ID:     "proc-subdomain-enable-svc-1",
			Status: platform.ProcessStatusFailed, // API sometimes returns FAILED instead of error
		})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterSubdomain(srv, openedMeanwhile{mock}, okHTTP, "proj-1", "", runtime.Info{})

	result := callTool(t, srv, "zerops_subdomain", map[string]any{
		"serviceHostname": "app", "action": "enable",
	})

	if result.IsError {
		t.Errorf("unexpected IsError: %s", getTextContent(t, result))
	}

	var sr ops.SubdomainResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &sr); err != nil {
		t.Fatalf("failed to parse result: %v", err)
	}
	if sr.Status != "already_enabled" {
		t.Errorf("status = %q, want %q", sr.Status, "already_enabled")
	}
	if sr.Process != nil {
		t.Error("process should be nil for already_enabled")
	}
	if len(sr.SubdomainUrls) == 0 {
		t.Error("expected subdomainUrls to be populated")
	}
	// Plan 1 commit 3: FAILED normalization must NOT silently swallow the
	// platform's signal. Warnings records the normalization reason so callers
	// can distinguish a genuine TOCTOU race from a future unknown failure
	// mode that happens to pass the URLs-present heuristic.
	if len(sr.Warnings) == 0 {
		t.Error("expected Warnings to be populated when FAILED process is normalized")
	}
}

// Plan 1 commit 3: FailReason from the FAILED process must survive the
// normalization. If the platform ever introduces a new failure mode, the
// reason is visible in Warnings rather than silently dropped.
func TestSubdomainTool_Enable_FailedWithFailReason_PreservedInWarnings(t *testing.T) {
	t.Parallel()
	reason := "subdomain config drift — investigate"
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "app",
				Ports: []platform.Port{{Port: 3000, Protocol: "tcp"}}},
		}).
		WithService(&platform.ServiceStack{
			ID: "svc-1", Name: "app",
			Ports: []platform.Port{{Port: 3000, Protocol: "tcp"}},
		}).
		WithProject(&platform.Project{
			ID: "proj-1", Name: "myproject", Status: "ACTIVE",
			SubdomainHost: "abc1.prg1.zerops.app",
		}).
		WithProcess(&platform.Process{
			ID:         "proc-subdomain-enable-svc-1",
			Status:     platform.ProcessStatusFailed,
			FailReason: &reason,
		})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterSubdomain(srv, openedMeanwhile{mock}, okHTTP, "proj-1", "", runtime.Info{})

	result := callTool(t, srv, "zerops_subdomain", map[string]any{
		"serviceHostname": "app", "action": "enable",
	})

	var sr ops.SubdomainResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &sr); err != nil {
		t.Fatalf("parse result: %v", err)
	}
	if len(sr.Warnings) == 0 {
		t.Fatal("expected Warnings to be populated")
	}
	// At least one warning must reference the FailReason string so a reader
	// can identify the underlying cause.
	found := false
	for _, w := range sr.Warnings {
		if strings.Contains(w, reason) {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("Warnings must preserve FailReason %q; got %v", reason, sr.Warnings)
	}
}

// Plan 1 commit 4: process poll failure (timeout, transient API error on
// GetProcess, etc.) previously discarded via `_ :=`, so the tool returned as
// if enable succeeded even though the state was unknown. Now the timeout
// surfaces in Warnings and the agent can decide to retry or check status.
func TestSubdomainTool_Enable_PollFailure_SurfacedAsWarning(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "app",
				Ports: []platform.Port{{Port: 3000, Protocol: "tcp"}}},
		}).
		WithService(&platform.ServiceStack{
			ID: "svc-1", Name: "app", SubdomainAccess: false,
			Ports: []platform.Port{{Port: 3000, Protocol: "tcp"}},
		}).
		WithProject(&platform.Project{
			ID: "proj-1", Name: "myproject", Status: "ACTIVE",
			SubdomainHost: "abc1.prg1.zerops.app",
		}).
		// Enable returns a Process ID; GetProcess (used by pollManageProcess)
		// is refused.
		WithError("GetProcess", &platform.PlatformError{
			Code:    "API_ERROR",
			Message: "transient failure",
		})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterSubdomain(srv, mock, okHTTP, "proj-1", "", runtime.Info{})

	result := callTool(t, srv, "zerops_subdomain", map[string]any{
		"serviceHostname": "app", "action": "enable",
	})
	if result.IsError {
		t.Fatalf("poll failure must not fail the tool call: %s", getTextContent(t, result))
	}

	var sr ops.SubdomainResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &sr); err != nil {
		t.Fatalf("parse result: %v", err)
	}
	if len(sr.Warnings) == 0 {
		t.Fatal("expected Warnings populated on a refused poll, got empty")
	}
	found := false
	for _, w := range sr.Warnings {
		if strings.Contains(w, "Zerops refused to read process ") && strings.Contains(w, "transient failure") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("Warnings must say the refusal; got %v", sr.Warnings)
	}
}

// Plan 1 commit 5: after enable returns with SubdomainUrls, tool must wait
// for each URL to respond <500 before returning. Empirical L7 propagation
// window is 440ms-1.3s — without this wait the agent's next zerops_verify
// races the L7 balancer and can get a false fail on http_root.
type sequencingHTTPFor500 struct {
	remaining5xx int
	calls        int
}

func (s *sequencingHTTPFor500) Do(*http.Request) (*http.Response, error) {
	s.calls++
	if s.remaining5xx > 0 {
		s.remaining5xx--
		return &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(strings.NewReader(""))}, nil
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
}

func TestSubdomainTool_Enable_WaitsForHTTPReady(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// t.Parallel omitted — OverrideHTTPReadyConfigForTest mutates a
		// package-level config; see deploy_subdomain_test.go for rationale.
		restore := ops.OverrideHTTPReadyConfigForTest(1*time.Millisecond, 500*time.Millisecond)
		defer restore()

		mock := platform.NewMock().
			WithServices([]platform.ServiceStack{
				{ID: "svc-1", Name: "app",
					Ports: []platform.Port{{Port: 3000, Protocol: "tcp"}}},
			}).
			WithService(&platform.ServiceStack{
				ID: "svc-1", Name: "app", SubdomainAccess: false,
				Ports: []platform.Port{{Port: 3000, Protocol: "tcp"}},
			}).
			WithProject(&platform.Project{
				ID: "proj-1", Name: "myproject", Status: "ACTIVE",
				SubdomainHost: "abc1.prg1.zerops.app",
			}).
			WithProcess(&platform.Process{
				ID:     "proc-subdomain-enable-svc-1",
				Status: platform.ProcessStatusFinished,
			})

		// Stub HTTP returns 502 twice (L7 warming), then 200. WaitHTTPReady
		// must retry and eventually succeed without any warning.
		stub := &sequencingHTTPFor500{remaining5xx: 2}

		srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
		RegisterSubdomain(srv, mock, stub, "proj-1", "", runtime.Info{})

		result := callTool(t, srv, "zerops_subdomain", map[string]any{
			"serviceHostname": "app", "action": "enable",
		})
		if result.IsError {
			t.Fatalf("unexpected error: %s", getTextContent(t, result))
		}

		var sr ops.SubdomainResult
		if err := json.Unmarshal([]byte(getTextContent(t, result)), &sr); err != nil {
			t.Fatalf("parse result: %v", err)
		}
		if stub.calls != 3 {
			t.Errorf("readiness probes = %d, want 3 through the first successful response", stub.calls)
		}
		// No warnings when WaitHTTPReady eventually succeeds.
		for _, w := range sr.Warnings {
			if strings.Contains(w, "not HTTP-ready") {
				t.Errorf("should not warn when retry succeeded, got: %s", w)
			}
		}
	})
}

// If HTTP readiness times out, the tool must NOT fail the call — appends
// warning and returns. Verify still has a chance to reach the URL on its
// own probe.
func TestSubdomainTool_Enable_HTTPReadyTimeout_WarningNotFatal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// t.Parallel omitted — OverrideHTTPReadyConfigForTest mutates a
		// package-level config; see deploy_subdomain_test.go for rationale.
		restore := ops.OverrideHTTPReadyConfigForTest(1*time.Millisecond, 10*time.Millisecond)
		defer restore()

		mock := platform.NewMock().
			WithServices([]platform.ServiceStack{
				{ID: "svc-1", Name: "app",
					Ports: []platform.Port{{Port: 3000, Protocol: "tcp"}}},
			}).
			WithService(&platform.ServiceStack{
				ID: "svc-1", Name: "app", SubdomainAccess: false,
				Ports: []platform.Port{{Port: 3000, Protocol: "tcp"}},
			}).
			WithProject(&platform.Project{
				ID: "proj-1", Name: "myproject", Status: "ACTIVE",
				SubdomainHost: "abc1.prg1.zerops.app",
			}).
			WithProcess(&platform.Process{
				ID:     "proc-subdomain-enable-svc-1",
				Status: platform.ProcessStatusFinished,
			})

		// Stub HTTP always returns 503 — WaitHTTPReady will time out.
		stub := &sequencingHTTPFor500{remaining5xx: 999}

		srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
		RegisterSubdomain(srv, mock, stub, "proj-1", "", runtime.Info{})

		result := callTool(t, srv, "zerops_subdomain", map[string]any{
			"serviceHostname": "app", "action": "enable",
		})
		if result.IsError {
			t.Fatalf("HTTP timeout must NOT fail the tool call: %s", getTextContent(t, result))
		}

		var sr ops.SubdomainResult
		if err := json.Unmarshal([]byte(getTextContent(t, result)), &sr); err != nil {
			t.Fatalf("parse result: %v", err)
		}
		found := false
		for _, w := range sr.Warnings {
			if strings.Contains(w, "not HTTP-ready") {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected Warnings to mention HTTP readiness timeout; got %v", sr.Warnings)
		}
	})
}

func TestSubdomainTool_EmptyAction(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterSubdomain(srv, mock, okHTTP, "proj-1", "", runtime.Info{})

	result := callTool(t, srv, "zerops_subdomain", map[string]any{
		"serviceHostname": "api", "action": "",
	})

	if !result.IsError {
		t.Error("expected IsError for empty action")
	}
}

// TestSubdomainTool_Enable_DeferredStart_SkipsProbe pins the explicit-enable
// counterpart of the deferred-start probe-skip rule (see
// deploy_subdomain_test.go for the auto-enable path). When ServiceMeta is
// present and the runtime is dev-mode dynamic, the L7 probe is silenced
// because 502 is the expected steady state until zerops_dev_server runs.
//
// Stub HTTP always returns 502 — if the probe ran we'd see a "not HTTP-ready"
// warning. Skipped probe means no warning AND no Do() calls.
func TestSubdomainTool_Enable_DeferredStart_SkipsProbe(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{
		Hostname:         "app",
		Mode:             topology.PlanModeDev,
		BootstrapSession: "sess1",
		BootstrappedAt:   "2026-04-22",
	}); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{
			{ID: "svc-1", Name: "app",
				Ports: []platform.Port{{Port: 3000, Protocol: "tcp"}},
				ServiceStackTypeInfo: platform.ServiceTypeInfo{
					ServiceStackTypeVersionName: "nodejs@22",
				}},
		}).
		WithService(&platform.ServiceStack{
			ID: "svc-1", Name: "app",
			Ports: []platform.Port{{Port: 3000, Protocol: "tcp"}},
			ServiceStackTypeInfo: platform.ServiceTypeInfo{
				ServiceStackTypeVersionName: "nodejs@22",
			},
		}).
		WithProject(&platform.Project{
			ID: "proj-1", Name: "myproject", Status: "ACTIVE",
			SubdomainHost: "abc1.prg1.zerops.app",
		}).
		WithProcess(&platform.Process{
			ID:     "proc-subdomain-enable-svc-1",
			Status: platform.ProcessStatusFinished,
		})

	stub := &sequencingHTTPFor500{remaining5xx: 999}

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterSubdomain(srv, mock, stub, "proj-1", dir, runtime.Info{})

	result := callTool(t, srv, "zerops_subdomain", map[string]any{
		"serviceHostname": "app", "action": "enable",
	})
	if result.IsError {
		t.Fatalf("unexpected error: %s", getTextContent(t, result))
	}

	var sr ops.SubdomainResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &sr); err != nil {
		t.Fatalf("parse result: %v", err)
	}
	for _, w := range sr.Warnings {
		if strings.Contains(w, "not HTTP-ready") {
			t.Errorf("deferred-start dev-mode dynamic must NOT emit not-HTTP-ready warning; got %q", w)
		}
	}
}

// TestSubdomainTool_Enable_DeferredStart_StaticStillProbes pins the negative:
// dev-mode + static runtime (nginx) auto-serves; 502 there IS a real problem.
// Probe must run, warning fires on persistent 502.
func TestSubdomainTool_Enable_DeferredStart_StaticStillProbes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// t.Parallel omitted — OverrideHTTPReadyConfigForTest mutates package state.
		restore := ops.OverrideHTTPReadyConfigForTest(1*time.Millisecond, 10*time.Millisecond)
		defer restore()

		dir := t.TempDir()
		if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{
			Hostname:         "app",
			Mode:             topology.PlanModeDev,
			BootstrapSession: "sess1",
			BootstrappedAt:   "2026-04-22",
		}); err != nil {
			t.Fatalf("WriteServiceMeta: %v", err)
		}

		mock := platform.NewMock().
			WithServices([]platform.ServiceStack{
				{ID: "svc-1", Name: "app",
					Ports: []platform.Port{{Port: 80, Protocol: "tcp"}},
					ServiceStackTypeInfo: platform.ServiceTypeInfo{
						ServiceStackTypeVersionName: "nginx@1.22",
					}},
			}).
			WithService(&platform.ServiceStack{
				ID: "svc-1", Name: "app",
				Ports: []platform.Port{{Port: 80, Protocol: "tcp"}},
				ServiceStackTypeInfo: platform.ServiceTypeInfo{
					ServiceStackTypeVersionName: "nginx@1.22",
				},
			}).
			WithProject(&platform.Project{
				ID: "proj-1", Name: "myproject", Status: "ACTIVE",
				SubdomainHost: "abc1.prg1.zerops.app",
			}).
			WithProcess(&platform.Process{
				ID:     "proc-subdomain-enable-svc-1",
				Status: platform.ProcessStatusFinished,
			})

		stub := &sequencingHTTPFor500{remaining5xx: 999}

		srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
		RegisterSubdomain(srv, mock, stub, "proj-1", dir, runtime.Info{})

		result := callTool(t, srv, "zerops_subdomain", map[string]any{
			"serviceHostname": "app", "action": "enable",
		})
		if result.IsError {
			t.Fatalf("unexpected error: %s", getTextContent(t, result))
		}

		var sr ops.SubdomainResult
		if err := json.Unmarshal([]byte(getTextContent(t, result)), &sr); err != nil {
			t.Fatalf("parse result: %v", err)
		}
		found := false
		for _, w := range sr.Warnings {
			if strings.Contains(w, "not HTTP-ready") {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("static runtime in dev mode must still probe and warn on persistent 502; got %v", sr.Warnings)
		}
	})
}

// TestSubdomainTool_Enable_StandardPairStageHalf_StillProbes pins the
// target-relative mode projection in skipDeferredStartProbe. A standard-
// pair ServiceMeta carries Mode=ModeStandard for both halves; reading
// m.Mode directly when hostname is the stage half previously matched
// IsDeferredStart and silenced the L7 probe — silently dropping
// legitimate "subdomain not HTTP-ready" warnings on stage subdomains.
// ServiceMeta.ModeFor(stageHostname) projects as ModeStage so the probe
// runs as expected. Persistent 502 on stage IS a real problem (stage
// runs run.start; 502 means the app crashed or never started).
func TestSubdomainTool_Enable_StandardPairStageHalf_StillProbes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// t.Parallel omitted — OverrideHTTPReadyConfigForTest mutates package state.
		restore := ops.OverrideHTTPReadyConfigForTest(1*time.Millisecond, 10*time.Millisecond)
		defer restore()

		dir := t.TempDir()
		// Pair-keyed meta: dev-keyed entry covers both halves (per E8 invariant).
		if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{
			Hostname:         "appdev",
			Stages:           []topology.StageRef{{Hostname: "appstage"}},
			Mode:             topology.PlanModeStandard,
			BootstrapSession: "sess1",
			BootstrappedAt:   "2026-04-22",
		}); err != nil {
			t.Fatalf("WriteServiceMeta: %v", err)
		}

		mock := platform.NewMock().
			WithServices([]platform.ServiceStack{
				{ID: "svc-stage", Name: "appstage",
					Ports: []platform.Port{{Port: 3000, Protocol: "tcp"}},
					ServiceStackTypeInfo: platform.ServiceTypeInfo{
						ServiceStackTypeVersionName: "nodejs@22",
					}},
			}).
			WithService(&platform.ServiceStack{
				ID: "svc-stage", Name: "appstage",
				Ports: []platform.Port{{Port: 3000, Protocol: "tcp"}},
				ServiceStackTypeInfo: platform.ServiceTypeInfo{
					ServiceStackTypeVersionName: "nodejs@22",
				},
			}).
			WithProject(&platform.Project{
				ID: "proj-1", Name: "myproject", Status: "ACTIVE",
				SubdomainHost: "abc1.prg1.zerops.app",
			}).
			WithProcess(&platform.Process{
				ID:     "proc-subdomain-enable-svc-stage",
				Status: platform.ProcessStatusFinished,
			})

		stub := &sequencingHTTPFor500{remaining5xx: 999}

		srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
		RegisterSubdomain(srv, mock, stub, "proj-1", dir, runtime.Info{})

		result := callTool(t, srv, "zerops_subdomain", map[string]any{
			"serviceHostname": "appstage", "action": "enable",
		})
		if result.IsError {
			t.Fatalf("unexpected error: %s", getTextContent(t, result))
		}

		var sr ops.SubdomainResult
		if err := json.Unmarshal([]byte(getTextContent(t, result)), &sr); err != nil {
			t.Fatalf("parse result: %v", err)
		}
		found := false
		for _, w := range sr.Warnings {
			if strings.Contains(w, "not HTTP-ready") {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("standard-pair stage half must still probe and warn on persistent 502 (stage runs run.start, not zsc-noop); got %v", sr.Warnings)
		}
	})
}

// TestSubdomainTool_EnableDisable_RecordsIntent_Table pins E9's explicit-tool
// half: zerops_subdomain is the user's explicit voice — enable records
// Intent=subdomain (and stamps SubdomainEnabledByZcpAt if this is the first
// record, so a later platform-observed "off" reads as PA-2 "user switched it
// off" rather than "never touched"), disable records Intent=none.
func TestSubdomainTool_EnableDisable_RecordsIntent_Table(t *testing.T) {
	tests := []struct {
		name        string
		action      string
		subdomainOn bool
		wantIntent  topology.PublicAccessIntent
	}{
		{name: "enable", action: "enable", subdomainOn: false, wantIntent: topology.PublicAccessSubdomain},
		{name: "disable", action: "disable", subdomainOn: true, wantIntent: topology.PublicAccessNone},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{
				Hostname:         "app",
				Mode:             topology.PlanModeDev,
				BootstrapSession: "sess1",
				BootstrappedAt:   "2026-04-22",
			}); err != nil {
				t.Fatalf("WriteServiceMeta: %v", err)
			}

			mock := platform.NewMock().
				WithServices([]platform.ServiceStack{
					{ID: "svc-1", Name: "app", SubdomainAccess: tc.subdomainOn,
						Ports: []platform.Port{{Port: 3000, Protocol: "tcp"}}},
				}).
				WithService(&platform.ServiceStack{
					ID: "svc-1", Name: "app", SubdomainAccess: tc.subdomainOn,
					Ports: []platform.Port{{Port: 3000, Protocol: "tcp"}},
				}).
				WithProject(&platform.Project{
					ID: "proj-1", Name: "myproject", Status: "ACTIVE",
					SubdomainHost: "abc1.prg1.zerops.app",
				}).
				WithProcess(&platform.Process{
					ID:     "proc-subdomain-" + tc.action + "-svc-1",
					Status: platform.ProcessStatusFinished,
				})

			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterSubdomain(srv, mock, okHTTP, "proj-1", dir, runtime.Info{})

			result := callTool(t, srv, "zerops_subdomain", map[string]any{
				"serviceHostname": "app", "action": tc.action,
			})
			if result.IsError {
				t.Fatalf("unexpected error: %s", getTextContent(t, result))
			}

			meta, err := workflow.FindServiceMeta(dir, "app")
			if err != nil {
				t.Fatalf("FindServiceMeta: %v", err)
			}
			rec := meta.PublicAccessFor("app")
			if rec.Intent != tc.wantIntent {
				t.Errorf("Intent = %q, want %q", rec.Intent, tc.wantIntent)
			}
			if tc.action == "enable" && rec.SubdomainEnabledByZcpAt == "" {
				t.Error("SubdomainEnabledByZcpAt: want non-empty stamp after explicit enable")
			}
		})
	}
}

// witness: internal/tools/subdomain.go | input.ServiceHostname, !failed && !unborn) → input.ServiceHostname, !unborn)
// witness: internal/tools/subdomain.go | subdomainIsOn(ctx, client, result.ServiceID) { → true {
// witness: internal/tools/subdomain.go | failed = outcome == ops.ProcessFailed || outcome == ops.ProcessCanceled → failed = outcome != ops.ProcessFinished
func TestSubdomainTool_MRWish_AFailedSwitchOnIsNoClose(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		unseen  error
		stamped bool
	}{
		{"failed", nil, false},
		{"its end was not seen", platform.NewPlatformError(platform.ErrPermissionDenied, "no access", ""), true},
	} {
		dir := t.TempDir()
		writeMetaWithPublicAccess(t, dir, topology.PlanModeDev, topology.PublicAccessRecord{Intent: topology.PublicAccessNone, SubdomainEnabledByZcpAt: "2026-12-01T10:00:00Z"})
		mock := autoEnableTestMock(t, false).WithProcess(&platform.Process{ID: "proc-subdomain-enable-" + autoEnableTestServiceID, Status: platform.ProcessStatusFailed})
		if tc.unseen != nil {
			mock.WithError("GetProcess", tc.unseen)
		}
		srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
		RegisterSubdomain(srv, mock, okHTTP, "proj-1", dir, runtime.Info{})
		callTool(t, srv, "zerops_subdomain", map[string]any{"serviceHostname": autoEnableTestHostname, "action": "enable"})
		meta, err := workflow.FindServiceMeta(dir, autoEnableTestHostname)
		if err != nil {
			t.Fatal(err)
		}
		got := meta.PublicAccessFor(autoEnableTestHostname)
		if got.Intent != topology.PublicAccessSubdomain || (got.SubdomainEnabledByZcpAt != "") != tc.stamped {
			t.Errorf("%s: the switch-on is recorded %+v, want subdomain, stamped %t", tc.name, got, tc.stamped)
		}
	}
}

// enableRuns is a client whose subdomain switch-on still runs: the service
// reads off until that process was followed to its end.
type enableRuns struct {
	*platform.Mock
	followed bool
}

func (c *enableRuns) GetProcess(ctx context.Context, processID string) (*platform.Process, error) {
	c.followed = c.followed || processID == "p-enable"
	return c.Mock.GetProcess(ctx, processID)
}

func (c *enableRuns) GetService(ctx context.Context, serviceID string) (*platform.ServiceStack, error) {
	svc, err := c.Mock.GetService(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	read := *svc
	read.SubdomainAccess = c.followed
	return &read, nil
}

// witness: internal/ops/subdomain.go | if switches.enabling != "" { → if false {
// witness: internal/ops/public_access.go | if action == liveOpActionSubdomainEnable && IsProcessLive(p.Status) { → if false {
// witness: internal/tools/subdomain.go | rec.Intent = topology.PublicAccessNone → _ = topology.PublicAccessNone
func TestSubdomainTool_MRCloseWaits_ACloseDuringASwitchOnSwitchesItOff(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeMetaWithPublicAccess(t, dir, topology.PlanModeDev, topology.PublicAccessRecord{Intent: topology.PublicAccessSubdomain})
	mock := autoEnableTestMock(t, false).
		WithProjectProcesses([]platform.Process{{ID: "p-enable", ActionName: "stack.enableSubdomainAccess", Status: platform.ProcessStatusRunning,
			Created: "2026-12-20T10:00:00Z", ServiceStacks: []platform.ServiceStackRef{{ID: autoEnableTestServiceID}}}}).
		WithProcess(&platform.Process{ID: "p-enable", Status: platform.ProcessStatusFinished}).
		WithProcess(&platform.Process{ID: "proc-subdomain-disable-" + autoEnableTestServiceID, Status: platform.ProcessStatusFinished})
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterSubdomain(srv, &enableRuns{Mock: mock}, okHTTP, "proj-1", dir, runtime.Info{})
	result := callTool(t, srv, "zerops_subdomain", map[string]any{"serviceHostname": autoEnableTestHostname, "action": "disable"})
	if got := mock.CallCounts["DisableSubdomainAccess"]; got != 1 {
		t.Errorf("the subdomain was switched off %d times, want once after the switch-on ended: %s", got, getTextContent(t, result))
	}
	meta, err := workflow.FindServiceMeta(dir, autoEnableTestHostname)
	if err != nil {
		t.Fatal(err)
	}
	if got := meta.PublicAccessFor(autoEnableTestHostname).Intent; got != topology.PublicAccessNone {
		t.Errorf("recorded %q, want none", got)
	}
}
