// Tests for: tools/mount.go — zerops_mount MCP tool handler.
package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

// stubMounter is a minimal Mounter for tool-layer tests.
type stubMounter struct {
	states   map[string]platform.MountState
	writable map[string]bool
	mountErr error
	units    map[string]bool
}

func newStubMounter() *stubMounter {
	return &stubMounter{
		states:   make(map[string]platform.MountState),
		writable: make(map[string]bool),
		units:    make(map[string]bool),
	}
}

func (s *stubMounter) CheckMount(_ context.Context, path string) (platform.MountState, error) {
	state, ok := s.states[path]
	if !ok {
		return platform.MountStateNotMounted, nil
	}
	return state, nil
}

func (s *stubMounter) Mount(_ context.Context, _, localPath string) error {
	if s.mountErr != nil {
		return s.mountErr
	}
	s.states[localPath] = platform.MountStateActive
	return nil
}

func (s *stubMounter) Unmount(_ context.Context, _, path string) error {
	delete(s.states, path)
	return nil
}

func (s *stubMounter) ForceUnmount(_ context.Context, _, path string) error {
	delete(s.states, path)
	return nil
}

func (s *stubMounter) IsWritable(_ context.Context, path string) (bool, error) {
	return s.writable[path], nil
}

func (s *stubMounter) ListMountDirs(_ context.Context, _ string) ([]string, error) {
	return nil, nil
}

func (s *stubMounter) HasUnit(_ context.Context, hostname string) (bool, error) {
	return s.units[hostname], nil
}

func (s *stubMounter) CleanupUnit(_ context.Context, _ string) error {
	return nil
}

func mountServer(mock platform.Client, mounter ops.Mounter) *mcp.Server {
	return mountServerWithRT(mock, mounter, runtime.Info{}, nil)
}

func mountServerWithRT(mock platform.Client, mounter ops.Mounter, rtInfo runtime.Info, engine *workflow.Engine) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterMount(srv, mock, "proj-1", mounter, rtInfo, "", engine, nil)
	return srv
}

// mountServerWithDevelop creates a server with a work session for workflow context tests.
func mountServerWithDevelop(t *testing.T, mock platform.Client, mounter ops.Mounter) *mcp.Server {
	t.Helper()
	stateDir := t.TempDir()
	ws := workflow.NewWorkSession("proj-1", "container", "test", []string{"appdev"})
	if err := workflow.SaveWorkSession(stateDir, ws); err != nil {
		t.Fatalf("save work session: %v", err)
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterMount(srv, mock, "proj-1", mounter, runtime.Info{}, stateDir, nil, nil)
	return srv
}

// mountServerWithSession creates a server with an active bootstrap session for workflow context tests.
func mountServerWithSession(t *testing.T, mock platform.Client, mounter ops.Mounter) *mcp.Server {
	t.Helper()
	stateDir := t.TempDir()
	engine := workflow.NewEngine(stateDir, workflow.EnvContainer, nil)
	if _, err := engine.BootstrapStart("proj-1", "test"); err != nil {
		t.Fatalf("bootstrap start: %v", err)
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterMount(srv, mock, "proj-1", mounter, runtime.Info{}, stateDir, engine, nil)
	return srv
}

func TestMountTool_Mount(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "svc-1", Name: "app"},
	})
	mounter := newStubMounter()
	srv := mountServerWithDevelop(t, mock, mounter)

	result := callTool(t, srv, "zerops_mount", map[string]any{
		"action":          "mount",
		"serviceHostname": "app",
	})

	if result.IsError {
		t.Errorf("unexpected error: %s", getTextContent(t, result))
	}

	var parsed ops.MountResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &parsed); err != nil {
		t.Fatalf("parse result: %v", err)
	}
	if parsed.Status != mountStatusMounted {
		t.Errorf("status = %s, want MOUNTED", parsed.Status)
	}
}

// witness: internal/tools/mount.go | client := ops.ServicesOnce(client) → client := client
func TestMountTool_DISvcOnceMount_ReadsTheProjectsServicesOnce(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "app"}})
	srv := mountServerWithDevelop(t, mock, newStubMounter())
	before := mock.CallCount("ListServicesDirect")

	result := callTool(t, srv, "zerops_mount", map[string]any{"action": "mount", "serviceHostname": "app"})

	if result.IsError {
		t.Fatalf("mount: %s", getTextContent(t, result))
	}
	if n := mock.CallCount("ListServicesDirect") - before; n != 1 {
		t.Errorf("one mount read the project's services %d times, want 1", n)
	}
}

func TestMountTool_Unmount(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "svc-1", Name: "app"},
	})
	mounter := newStubMounter()
	mounter.states["/var/www/app"] = platform.MountStateActive
	srv := mountServer(mock, mounter)

	result := callTool(t, srv, "zerops_mount", map[string]any{
		"action":          "unmount",
		"serviceHostname": "app",
	})

	if result.IsError {
		t.Errorf("unexpected error: %s", getTextContent(t, result))
	}

	var parsed ops.MountResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &parsed); err != nil {
		t.Fatalf("parse result: %v", err)
	}
	if parsed.Status != "UNMOUNTED" {
		t.Errorf("status = %s, want UNMOUNTED", parsed.Status)
	}
}

func TestMountTool_UnmountStale(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "svc-1", Name: "app"},
	})
	mounter := newStubMounter()
	mounter.states["/var/www/app"] = platform.MountStateStale
	srv := mountServer(mock, mounter)

	result := callTool(t, srv, "zerops_mount", map[string]any{
		"action":          "unmount",
		"serviceHostname": "app",
	})

	if result.IsError {
		t.Errorf("unexpected error: %s", getTextContent(t, result))
	}

	var parsed ops.MountResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &parsed); err != nil {
		t.Fatalf("parse result: %v", err)
	}
	if parsed.Status != "UNMOUNTED" {
		t.Errorf("status = %s, want UNMOUNTED", parsed.Status)
	}
}

func TestMountTool_Status(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "svc-1", Name: "app"},
		{ID: "svc-2", Name: "worker"},
	})
	mounter := newStubMounter()
	mounter.states["/var/www/app"] = platform.MountStateActive
	srv := mountServer(mock, mounter)

	result := callTool(t, srv, "zerops_mount", map[string]any{
		"action": "status",
	})

	if result.IsError {
		t.Errorf("unexpected error: %s", getTextContent(t, result))
	}

	var parsed ops.MountStatusResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &parsed); err != nil {
		t.Fatalf("parse result: %v", err)
	}
	if len(parsed.Mounts) != 2 {
		t.Fatalf("mounts count = %d, want 2", len(parsed.Mounts))
	}
}

func TestMountTool_StatusStale(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "svc-1", Name: "app"},
	})
	mounter := newStubMounter()
	mounter.states["/var/www/app"] = platform.MountStateStale
	srv := mountServer(mock, mounter)

	result := callTool(t, srv, "zerops_mount", map[string]any{
		"action": "status",
	})

	if result.IsError {
		t.Errorf("unexpected error: %s", getTextContent(t, result))
	}

	var parsed ops.MountStatusResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &parsed); err != nil {
		t.Fatalf("parse result: %v", err)
	}
	if len(parsed.Mounts) != 1 {
		t.Fatalf("mounts count = %d, want 1", len(parsed.Mounts))
	}
	m := parsed.Mounts[0]
	if m.Mounted {
		t.Error("stale mount should report mounted=false")
	}
	if !m.Stale {
		t.Error("stale mount should report stale=true")
	}
}

func TestMountTool_NoAction(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock()
	mounter := newStubMounter()
	srv := mountServer(mock, mounter)

	err := callToolMayError(t, srv, "zerops_mount", map[string]any{})
	if err == nil {
		t.Error("expected error for missing action")
	}
}

func TestMountTool_InvalidAction(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock()
	mounter := newStubMounter()
	srv := mountServer(mock, mounter)

	result := callTool(t, srv, "zerops_mount", map[string]any{
		"action": "invalid",
	})

	if !result.IsError {
		t.Error("expected IsError for invalid action")
	}
}

func TestMountTool_ServiceNotFound(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "svc-1", Name: "app"},
	})
	mounter := newStubMounter()
	srv := mountServerWithSession(t, mock, mounter)

	result := callTool(t, srv, "zerops_mount", map[string]any{
		"action":          "mount",
		"serviceHostname": "nonexistent",
	})

	if !result.IsError {
		t.Error("expected IsError for nonexistent service")
	}
}

func TestMountTool_UnmountOrphanUnit(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "svc-1", Name: "app"},
	})
	mounter := newStubMounter()
	mounter.units["app"] = true
	// No FUSE mount — state is NotMounted by default.
	srv := mountServer(mock, mounter)

	result := callTool(t, srv, "zerops_mount", map[string]any{
		"action":          "unmount",
		"serviceHostname": "app",
	})

	if result.IsError {
		t.Errorf("unexpected error: %s", getTextContent(t, result))
	}

	var parsed ops.MountResult
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &parsed); err != nil {
		t.Fatalf("parse result: %v", err)
	}
	if parsed.Status != "UNIT_CLEANED" {
		t.Errorf("status = %s, want UNIT_CLEANED", parsed.Status)
	}
}

func TestMountTool_MountAllowedWithBootstrapSession(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "svc-1", Name: "app"},
	})
	mounter := newStubMounter()
	srv := mountServerWithSession(t, mock, mounter)

	result := callTool(t, srv, "zerops_mount", map[string]any{
		"action":          "mount",
		"serviceHostname": "app",
	})

	if result.IsError {
		t.Errorf("mount should succeed with bootstrap session, got: %s", getTextContent(t, result))
	}
}

func TestMountTool_MountBlockedWithoutWorkflow(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "svc-1", Name: "app"},
	})
	mounter := newStubMounter()
	// stateDir with no develop marker and nil engine = no workflow context.
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterMount(srv, mock, "proj-1", mounter, runtime.Info{}, t.TempDir(), nil, nil)

	result := callTool(t, srv, "zerops_mount", map[string]any{
		"action":          "mount",
		"serviceHostname": "app",
	})

	if !result.IsError {
		t.Error("mount should be blocked without workflow context")
	}
	text := getTextContent(t, result)
	if !strings.Contains(text, "workflow") {
		t.Errorf("error should mention workflow, got: %s", text)
	}
}

func TestMountTool_StatusAllowedWithoutWorkflow(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "svc-1", Name: "app"},
	})
	mounter := newStubMounter()
	// No engine — status should still work.
	srv := mountServer(mock, mounter)

	result := callTool(t, srv, "zerops_mount", map[string]any{
		"action": "status",
	})

	if result.IsError {
		t.Errorf("status action should work without workflow, got error: %s", getTextContent(t, result))
	}
}

func TestMountTool_SelfMount_Blocked(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "svc-1", Name: "zcp"},
	})
	mounter := newStubMounter()
	engine := workflow.NewEngine(t.TempDir(), workflow.EnvContainer, nil)
	if _, err := engine.BootstrapStart("proj-1", "test"); err != nil {
		t.Fatalf("bootstrap start: %v", err)
	}

	srv := mountServerWithRT(mock, mounter, runtime.Info{
		InContainer: true,
		ServiceName: "zcp",
	}, engine)

	result := callTool(t, srv, "zerops_mount", map[string]any{
		"action":          "mount",
		"serviceHostname": "zcp",
	})

	if !result.IsError {
		t.Fatal("expected self-mount to be blocked")
	}
	text := getTextContent(t, result)
	if !strings.Contains(text, platform.ErrSelfServiceBlocked) {
		t.Errorf("expected error code %s, got: %s", platform.ErrSelfServiceBlocked, text)
	}
}

func TestMountTool_SelfMount_CaseInsensitive(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "svc-1", Name: "zcp"},
	})
	mounter := newStubMounter()
	engine := workflow.NewEngine(t.TempDir(), workflow.EnvContainer, nil)
	if _, err := engine.BootstrapStart("proj-1", "test"); err != nil {
		t.Fatalf("bootstrap start: %v", err)
	}

	srv := mountServerWithRT(mock, mounter, runtime.Info{
		InContainer: true,
		ServiceName: "zcp",
	}, engine)

	result := callTool(t, srv, "zerops_mount", map[string]any{
		"action":          "mount",
		"serviceHostname": "ZCP",
	})

	if !result.IsError {
		t.Fatal("expected case-insensitive self-mount to be blocked")
	}
}

func TestMountTool_SelfMount_LocalDev_Allowed(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "svc-1", Name: "zcp"},
	})
	mounter := newStubMounter()
	engine := workflow.NewEngine(t.TempDir(), workflow.EnvContainer, nil)
	if _, err := engine.BootstrapStart("proj-1", "test"); err != nil {
		t.Fatalf("bootstrap start: %v", err)
	}

	// InContainer=false: guard should not activate.
	srv := mountServerWithRT(mock, mounter, runtime.Info{}, engine)

	result := callTool(t, srv, "zerops_mount", map[string]any{
		"action":          "mount",
		"serviceHostname": "zcp",
	})

	if result.IsError {
		t.Errorf("local dev mount should succeed, got: %s", getTextContent(t, result))
	}
}

func TestMountTool_SelfUnmount_Allowed(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "svc-1", Name: "zcp"},
	})
	mounter := newStubMounter()

	// Even in container, unmount of self should be allowed (cleanup).
	srv := mountServerWithRT(mock, mounter, runtime.Info{
		InContainer: true,
		ServiceName: "zcp",
	}, nil)

	result := callTool(t, srv, "zerops_mount", map[string]any{
		"action":          "unmount",
		"serviceHostname": "zcp",
	})

	if result.IsError {
		t.Errorf("self-unmount should be allowed, got: %s", getTextContent(t, result))
	}
}

func TestMountTool_SelfStatus_Allowed(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "svc-1", Name: "zcp"},
	})
	mounter := newStubMounter()

	// Even in container, status of self should be allowed.
	srv := mountServerWithRT(mock, mounter, runtime.Info{
		InContainer: true,
		ServiceName: "zcp",
	}, nil)

	result := callTool(t, srv, "zerops_mount", map[string]any{
		"action":          "status",
		"serviceHostname": "zcp",
	})

	if result.IsError {
		t.Errorf("self-status should be allowed, got: %s", getTextContent(t, result))
	}
}

// TestMountTool_ParkedLease_RefusedWithUnpark pins that zerops_mount refuses a
// parked lease and names its unpark (docs/spec-workflows.md §8 DP-28): its
// container is stopped, so an sshfs mount would block for about 42 s and fail.
func TestMountTool_ParkedLease_RefusedWithUnpark(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	ws := workflow.NewWorkSession("proj-1", "container", "test", []string{"appdev"})
	if err := workflow.SaveWorkSession(stateDir, ws); err != nil {
		t.Fatalf("save work session: %v", err)
	}
	writeLeaseFile(t, stateDir)
	mounter := newStubMounter()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterMount(srv, platform.NewMock(), "proj-1", mounter, runtime.Info{}, stateDir, nil, nil, mountVouchParked())

	result := callTool(t, srv, "zerops_mount", map[string]any{"action": "mount", "serviceHostname": "webpool-3"})

	text := getTextContent(t, result)
	if !result.IsError || !strings.Contains(text, "webpool-3 is parked") || !strings.Contains(text, "zerops_lease action=unpark lease=webpool-3") {
		t.Fatalf("result = (error %v) %s, want a refusal naming the parked lease and its unpark", result.IsError, text)
	}
	if len(mounter.states) != 0 {
		t.Errorf("mounted a parked lease: %v", mounter.states)
	}
}

// TestMountTool_LeaseNoOneVouchesFor_NeverMounted: a mount of a lease reaches
// its container over sshfs, so it asks the pool's orchestrator first whose the
// container is (docs/spec-workflows.md §8 DP-2); a zcp that cannot ask — no
// orchestrator wired here — mounts nothing and says why.
func TestMountTool_LeaseNoOneVouchesFor_NeverMounted(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	ws := workflow.NewWorkSession("proj-1", "container", "test", []string{"appdev"})
	if err := workflow.SaveWorkSession(stateDir, ws); err != nil {
		t.Fatalf("save work session: %v", err)
	}
	writeLeaseFile(t, stateDir)
	mounter := newStubMounter()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterMount(srv, platform.NewMock(), "proj-1", mounter, runtime.Info{}, stateDir, nil, nil)

	result := callTool(t, srv, "zerops_mount", map[string]any{"action": "mount", "serviceHostname": "webpool-3"})

	text := getTextContent(t, result)
	if !result.IsError || !strings.Contains(text, "webpool-3") || !strings.Contains(text, "orchestrator") {
		t.Fatalf("result = (error %v) %s, want a refusal: zcp cannot ask whose the container is", result.IsError, text)
	}
	if len(mounter.states) != 0 {
		t.Errorf("mounted a lease no orchestrator vouched for: %v", mounter.states)
	}
}

// TestMountTool_ParkedLease_NoWorkflow_StillNamesUnpark pins that the parked
// refusal comes before the workflow gate (DP-28): a mount of a parked lease
// outside any workflow names the unpark, not WORKFLOW_REQUIRED (live: the gate
// answered first and never named the unpark).
func TestMountTool_ParkedLease_NoWorkflow_StillNamesUnpark(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	writeLeaseFile(t, stateDir)
	mounter := newStubMounter()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterMount(srv, platform.NewMock(), "proj-1", mounter, runtime.Info{}, stateDir, nil, nil, mountVouchParked())

	result := callTool(t, srv, "zerops_mount", map[string]any{"action": "mount", "serviceHostname": "webpool-3"})

	text := getTextContent(t, result)
	if !result.IsError || !strings.Contains(text, "webpool-3 is parked") || !strings.Contains(text, "zerops_lease action=unpark lease=webpool-3") {
		t.Fatalf("result = (error %v) %s, want the parked refusal naming the unpark", result.IsError, text)
	}
	if strings.Contains(text, platform.ErrWorkflowRequired) {
		t.Errorf("the workflow gate answered before the parked refusal: %s", text)
	}
}

// TestMountTool_AliasShapedName_MountedOnlyWithALeaseRecord: whether a name
// is a lease is decided by zcp's lease record, never by its shape. A name
// shaped like an alias that zcp holds no lease of is looked up as a service —
// none has it, so it is refused before sshfs runs (no unit for a host nothing
// resolves); the alias of a lease zcp holds and its orchestrator vouches for
// is mounted without a service lookup (DP-2).
func TestMountTool_AliasShapedName_MountedOnlyWithALeaseRecord(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		host      string
		withLease bool
		wantErr   bool
	}{
		{name: "no lease record: looked up, refused", host: "devpool-31", wantErr: true},
		{name: "a lease zcp holds: mounted", host: "webpool-3", withLease: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			ws := workflow.NewWorkSession("proj-1", "container", "test", []string{"appdev"})
			if err := workflow.SaveWorkSession(stateDir, ws); err != nil {
				t.Fatalf("save work session: %v", err)
			}
			if tt.withLease {
				writeLeaseFile(t, stateDir)
			}
			mock := platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "appdev"}})
			mounter := newStubMounter()
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterMount(srv, mock, "proj-1", mounter, runtime.Info{}, stateDir, nil, nil, mountVouchHeld())

			result := callTool(t, srv, "zerops_mount", map[string]any{"action": "mount", "serviceHostname": tt.host})

			text := getTextContent(t, result)
			if !tt.wantErr {
				if result.IsError || mounter.states["/var/www/"+tt.host] != platform.MountStateActive {
					t.Fatalf("result = (error %v) %s, mounts %v: want %s mounted", result.IsError, text, mounter.states, tt.host)
				}
				return
			}
			if !result.IsError || !strings.Contains(text, platform.ErrServiceNotFound) {
				t.Fatalf("result = (error %v) %s, want SERVICE_NOT_FOUND: no service and no lease has %s", result.IsError, text, tt.host)
			}
			if len(mounter.states) != 0 {
				t.Errorf("sshfs was asked to mount %s, which nothing resolves: %v", tt.host, mounter.states)
			}
		})
	}
}
