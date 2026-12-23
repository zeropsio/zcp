// Tests for: ops/mount.go — MountService, UnmountService, MountStatus.
package ops

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// mockMounter tracks calls and returns configurable results. Its methods
// hold mu: a pool's wake mounts its leases from one goroutine each.
type mockMounter struct {
	mu             sync.Mutex
	states         map[string]platform.MountState
	writable       map[string]bool
	mountErr       error
	umountErr      error
	forceUmountErr error
	checkErr       error
	mountDirs      []string
	mountDirsErr   error
	units          map[string]bool
	cleanupErr     error
	cleanupCalls   []string
}

func newMockMounter() *mockMounter {
	return &mockMounter{
		states:   make(map[string]platform.MountState),
		writable: make(map[string]bool),
		units:    make(map[string]bool),
	}
}

func (m *mockMounter) CheckMount(_ context.Context, path string) (platform.MountState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.checkErr != nil {
		return platform.MountStateNotMounted, m.checkErr
	}
	state, ok := m.states[path]
	if !ok {
		return platform.MountStateNotMounted, nil
	}
	return state, nil
}

func (m *mockMounter) Mount(_ context.Context, _, localPath string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mountErr != nil {
		return m.mountErr
	}
	m.states[localPath] = platform.MountStateActive
	return nil
}

func (m *mockMounter) Unmount(_ context.Context, _, path string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.umountErr != nil {
		return m.umountErr
	}
	delete(m.states, path)
	return nil
}

func (m *mockMounter) ForceUnmount(_ context.Context, _, path string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.forceUmountErr != nil {
		return m.forceUmountErr
	}
	delete(m.states, path)
	return nil
}

func (m *mockMounter) IsWritable(_ context.Context, path string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.writable[path], nil
}

func (m *mockMounter) ListMountDirs(_ context.Context, _ string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.mountDirs, m.mountDirsErr
}

func (m *mockMounter) HasUnit(_ context.Context, hostname string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.units[hostname], nil
}

func (m *mockMounter) CleanupUnit(_ context.Context, hostname string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cleanupCalls = append(m.cleanupCalls, hostname)
	return m.cleanupErr
}

func testServices() []platform.ServiceStack {
	return []platform.ServiceStack{
		{ID: "svc-1", Name: "app"},
		{ID: "svc-2", Name: "worker"},
		{ID: "svc-3", Name: "db"},
	}
}

func TestMountService_Success(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		hostname   string
		wantStatus string
	}{
		{
			name:       "new mount",
			hostname:   "app",
			wantStatus: "MOUNTED",
		},
		{
			name:       "different service",
			hostname:   "worker",
			wantStatus: "MOUNTED",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mock := platform.NewMock().WithServices(testServices())
			mounter := newMockMounter()

			result, err := MountService(context.Background(), mock, "proj-1", mounter, tt.hostname)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if result.Status != tt.wantStatus {
				t.Errorf("status = %s, want %s", result.Status, tt.wantStatus)
			}
			if result.Hostname != tt.hostname {
				t.Errorf("hostname = %s, want %s", result.Hostname, tt.hostname)
			}
			if result.MountPath != "/var/www/"+tt.hostname {
				t.Errorf("mountPath = %s, want /var/www/%s", result.MountPath, tt.hostname)
			}
		})
	}
}

func TestMountService_AlreadyMounted(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices(testServices())
	mounter := newMockMounter()
	mounter.states["/var/www/app"] = platform.MountStateActive
	mounter.writable["/var/www/app"] = true

	result, err := MountService(context.Background(), mock, "proj-1", mounter, "app")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Status != "ALREADY_MOUNTED" {
		t.Errorf("status = %s, want ALREADY_MOUNTED", result.Status)
	}
	if !result.Writable {
		t.Error("expected writable=true for already mounted service")
	}
}

func TestMountService_ServiceNotFound(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices(testServices())
	mounter := newMockMounter()

	_, err := MountService(context.Background(), mock, "proj-1", mounter, "nonexistent")
	if err == nil {
		t.Fatal("expected error for nonexistent service")
	}

	var pe *platform.PlatformError
	if !errors.As(err, &pe) {
		t.Fatalf("expected PlatformError, got %T: %v", err, err)
	}
	if pe.Code != platform.ErrServiceNotFound {
		t.Errorf("code = %s, want %s", pe.Code, platform.ErrServiceNotFound)
	}
}

func TestMountService_InvalidHostname(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		hostname string
		wantCode string
	}{
		{name: "empty", hostname: "", wantCode: platform.ErrServiceRequired},
		{name: "starts with digit", hostname: "1app", wantCode: platform.ErrInvalidHostname},
		{name: "special chars", hostname: "app;rm -rf", wantCode: platform.ErrInvalidHostname},
		{name: "spaces", hostname: "my app", wantCode: platform.ErrInvalidHostname},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mock := platform.NewMock().WithServices(testServices())
			mounter := newMockMounter()

			_, err := MountService(context.Background(), mock, "proj-1", mounter, tt.hostname)
			if err == nil {
				t.Fatal("expected error")
			}

			var pe *platform.PlatformError
			if !errors.As(err, &pe) {
				t.Fatalf("expected PlatformError, got %T: %v", err, err)
			}
			if pe.Code != tt.wantCode {
				t.Errorf("code = %s, want %s", pe.Code, tt.wantCode)
			}
		})
	}
}

func TestMountService_MountError(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices(testServices())
	mounter := newMockMounter()
	mounter.mountErr = errors.New("sshfs: connection refused")

	_, err := MountService(context.Background(), mock, "proj-1", mounter, "app")
	if err == nil {
		t.Fatal("expected error")
	}

	var pe *platform.PlatformError
	if !errors.As(err, &pe) {
		t.Fatalf("expected PlatformError, got %T: %v", err, err)
	}
	if pe.Code != platform.ErrMountFailed {
		t.Errorf("code = %s, want %s", pe.Code, platform.ErrMountFailed)
	}
}

func TestMountService_CheckError(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices(testServices())
	mounter := newMockMounter()
	mounter.checkErr = errors.New("mountpoint command not found")

	_, err := MountService(context.Background(), mock, "proj-1", mounter, "app")
	if err == nil {
		t.Fatal("expected error")
	}

	var pe *platform.PlatformError
	if !errors.As(err, &pe) {
		t.Fatalf("expected PlatformError, got %T: %v", err, err)
	}
	if pe.Code != platform.ErrMountFailed {
		t.Errorf("code = %s, want %s", pe.Code, platform.ErrMountFailed)
	}
}

func TestMountService_StaleRemounted(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices(testServices())
	mounter := newMockMounter()
	mounter.states["/var/www/app"] = platform.MountStateStale

	result, err := MountService(context.Background(), mock, "proj-1", mounter, "app")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Status != "MOUNTED" {
		t.Errorf("status = %s, want MOUNTED", result.Status)
	}
	if result.MountPath != "/var/www/app" {
		t.Errorf("mountPath = %s, want /var/www/app", result.MountPath)
	}
}

func TestUnmountService_Success(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices(testServices())
	mounter := newMockMounter()
	mounter.states["/var/www/app"] = platform.MountStateActive

	result, err := UnmountService(context.Background(), mock, "proj-1", mounter, "app")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Status != "UNMOUNTED" {
		t.Errorf("status = %s, want UNMOUNTED", result.Status)
	}
	if result.MountPath != "/var/www/app" {
		t.Errorf("mountPath = %s, want /var/www/app", result.MountPath)
	}
}

func TestUnmountService_NotMounted(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices(testServices())
	mounter := newMockMounter()

	result, err := UnmountService(context.Background(), mock, "proj-1", mounter, "app")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Status != "NOT_MOUNTED" {
		t.Errorf("status = %s, want NOT_MOUNTED", result.Status)
	}
}

func TestUnmountService_UnmountError(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices(testServices())
	mounter := newMockMounter()
	mounter.states["/var/www/app"] = platform.MountStateActive
	mounter.umountErr = errors.New("device busy")

	_, err := UnmountService(context.Background(), mock, "proj-1", mounter, "app")
	if err == nil {
		t.Fatal("expected error")
	}

	var pe *platform.PlatformError
	if !errors.As(err, &pe) {
		t.Fatalf("expected PlatformError, got %T: %v", err, err)
	}
	if pe.Code != platform.ErrUnmountFailed {
		t.Errorf("code = %s, want %s", pe.Code, platform.ErrUnmountFailed)
	}
}

func TestUnmountService_StaleMountSuccess(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices(testServices())
	mounter := newMockMounter()
	mounter.states["/var/www/app"] = platform.MountStateStale

	result, err := UnmountService(context.Background(), mock, "proj-1", mounter, "app")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Status != "UNMOUNTED" {
		t.Errorf("status = %s, want UNMOUNTED", result.Status)
	}
	if result.MountPath != "/var/www/app" {
		t.Errorf("mountPath = %s, want /var/www/app", result.MountPath)
	}
}

func TestUnmountService_StaleMountForceUnmountFails(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices(testServices())
	mounter := newMockMounter()
	mounter.states["/var/www/app"] = platform.MountStateStale
	mounter.forceUmountErr = errors.New("permission denied")

	_, err := UnmountService(context.Background(), mock, "proj-1", mounter, "app")
	if err == nil {
		t.Fatal("expected error")
	}

	var pe *platform.PlatformError
	if !errors.As(err, &pe) {
		t.Fatalf("expected PlatformError, got %T: %v", err, err)
	}
	if pe.Code != platform.ErrUnmountFailed {
		t.Errorf("code = %s, want %s", pe.Code, platform.ErrUnmountFailed)
	}
}

func TestUnmountService_ActiveServiceDeleted(t *testing.T) {
	t.Parallel()

	// Service exists in mount but not in API (deleted).
	mock := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "svc-2", Name: "worker"},
	})
	mounter := newMockMounter()
	mounter.states["/var/www/app"] = platform.MountStateActive

	result, err := UnmountService(context.Background(), mock, "proj-1", mounter, "app")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Status != "UNMOUNTED" {
		t.Errorf("status = %s, want UNMOUNTED", result.Status)
	}
}

func TestMountStatus_SingleService(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices(testServices())
	mounter := newMockMounter()
	mounter.states["/var/www/app"] = platform.MountStateActive
	mounter.writable["/var/www/app"] = true

	result, err := MountStatus(context.Background(), mock, "proj-1", mounter, "app")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.Mounts) != 1 {
		t.Fatalf("mounts count = %d, want 1", len(result.Mounts))
	}
	m := result.Mounts[0]
	if m.Hostname != "app" {
		t.Errorf("hostname = %s, want app", m.Hostname)
	}
	if !m.Mounted {
		t.Error("expected mounted=true")
	}
	if !m.Writable {
		t.Error("expected writable=true")
	}
}

func TestMountStatus_AllServices(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices(testServices())
	mounter := newMockMounter()
	mounter.states["/var/www/app"] = platform.MountStateActive

	result, err := MountStatus(context.Background(), mock, "proj-1", mounter, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.Mounts) != 3 {
		t.Fatalf("mounts count = %d, want 3", len(result.Mounts))
	}

	// Verify app is mounted, others are not.
	for _, m := range result.Mounts {
		if m.Hostname == "app" {
			if !m.Mounted {
				t.Error("app should be mounted")
			}
		} else {
			if m.Mounted {
				t.Errorf("%s should not be mounted", m.Hostname)
			}
		}
	}
}

func TestMountStatus_ServiceNotFound(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices(testServices())
	mounter := newMockMounter()

	_, err := MountStatus(context.Background(), mock, "proj-1", mounter, "nonexistent")
	if err == nil {
		t.Fatal("expected error for nonexistent service")
	}

	var pe *platform.PlatformError
	if !errors.As(err, &pe) {
		t.Fatalf("expected PlatformError, got %T: %v", err, err)
	}
	if pe.Code != platform.ErrServiceNotFound {
		t.Errorf("code = %s, want %s", pe.Code, platform.ErrServiceNotFound)
	}
}

func TestMountStatus_StaleMount(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices(testServices())
	mounter := newMockMounter()
	mounter.states["/var/www/app"] = platform.MountStateStale

	result, err := MountStatus(context.Background(), mock, "proj-1", mounter, "app")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result.Mounts) != 1 {
		t.Fatalf("mounts count = %d, want 1", len(result.Mounts))
	}
	m := result.Mounts[0]
	if m.Mounted {
		t.Error("stale mount should report mounted=false")
	}
	if !m.Stale {
		t.Error("stale mount should report stale=true")
	}
}

func TestMountStatus_Messages(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		services    []platform.ServiceStack
		mountDirs   []string
		states      map[string]platform.MountState
		hostname    string
		wantMessage string
	}{
		{
			name: "stale mount message",
			services: []platform.ServiceStack{
				{ID: "svc-1", Name: "app"},
			},
			states: map[string]platform.MountState{
				"/var/www/app": platform.MountStateStale,
			},
			hostname:    "app",
			wantMessage: "Mount is stale (transport disconnected). Will auto-reconnect when service is running. If service is stopped, start it first.",
		},
		{
			name: "orphan stale mount message",
			services: []platform.ServiceStack{
				{ID: "svc-1", Name: "app"},
			},
			mountDirs: []string{"app", "deleted"},
			states: map[string]platform.MountState{
				"/var/www/deleted": platform.MountStateStale,
			},
			hostname:    "deleted",
			wantMessage: "Service was deleted but mount is stale. Use unmount to clean up.",
		},
		{
			name: "orphan not-mounted directory is filtered out",
			services: []platform.ServiceStack{
				{ID: "svc-1", Name: "app"},
			},
			mountDirs:   []string{"app", "oldservice"},
			states:      map[string]platform.MountState{},
			hostname:    "oldservice",
			wantMessage: "", // plain dirs are no longer reported
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mock := platform.NewMock().WithServices(tt.services)
			mounter := newMockMounter()
			mounter.mountDirs = tt.mountDirs
			maps.Copy(mounter.states, tt.states)

			// Use empty hostname to get all services + orphans.
			result, err := MountStatus(context.Background(), mock, "proj-1", mounter, "")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			var found bool
			for _, m := range result.Mounts {
				if m.Hostname == tt.hostname {
					found = true
					if m.Message != tt.wantMessage {
						t.Errorf("message = %q, want %q", m.Message, tt.wantMessage)
					}
				}
			}
			if tt.wantMessage == "" {
				// Expect hostname to be filtered out (plain dir orphan).
				if found {
					t.Errorf("hostname %s should not appear in results (filtered out)", tt.hostname)
				}
			} else if !found {
				t.Errorf("hostname %s not found in results", tt.hostname)
			}
		})
	}
}

func TestMountStatus_OrphanDetection(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		services   []platform.ServiceStack
		mountDirs  []string
		states     map[string]platform.MountState
		wantCount  int
		wantOrphan string
	}{
		{
			name: "orphan stale mount from deleted service",
			services: []platform.ServiceStack{
				{ID: "svc-1", Name: "app"},
			},
			mountDirs: []string{"app", "deleted"},
			states: map[string]platform.MountState{
				"/var/www/deleted": platform.MountStateStale,
			},
			wantCount:  2,
			wantOrphan: "deleted",
		},
		{
			name: "orphan not-mounted directory filtered out",
			services: []platform.ServiceStack{
				{ID: "svc-1", Name: "app"},
			},
			mountDirs:  []string{"app", "oldservice"},
			states:     map[string]platform.MountState{},
			wantCount:  1,
			wantOrphan: "",
		},
		{
			name: "hidden directories ignored",
			services: []platform.ServiceStack{
				{ID: "svc-1", Name: "app"},
			},
			mountDirs:  []string{"app", ".claude", ".zcp"},
			states:     map[string]platform.MountState{},
			wantCount:  1,
			wantOrphan: "",
		},
		{
			name: "no orphans when all dirs match services",
			services: []platform.ServiceStack{
				{ID: "svc-1", Name: "app"},
				{ID: "svc-2", Name: "worker"},
			},
			mountDirs:  []string{"app", "worker"},
			states:     map[string]platform.MountState{},
			wantCount:  2,
			wantOrphan: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mock := platform.NewMock().WithServices(tt.services)
			mounter := newMockMounter()
			mounter.mountDirs = tt.mountDirs
			maps.Copy(mounter.states, tt.states)

			result, err := MountStatus(context.Background(), mock, "proj-1", mounter, "")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(result.Mounts) != tt.wantCount {
				t.Fatalf("mounts count = %d, want %d", len(result.Mounts), tt.wantCount)
			}

			if tt.wantOrphan != "" {
				var found bool
				for _, m := range result.Mounts {
					if m.Hostname == tt.wantOrphan {
						found = true
						if !m.Orphan {
							t.Errorf("expected orphan=true for %s", tt.wantOrphan)
						}
					}
				}
				if !found {
					t.Errorf("orphan %s not found in results", tt.wantOrphan)
				}
			}
		})
	}
}

func TestUnmountService_OrphanUnit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		hasUnit    bool
		cleanupErr error
		wantStatus string
		wantErr    bool
		wantCode   string
	}{
		{
			name:       "orphan unit cleaned",
			hasUnit:    true,
			wantStatus: "UNIT_CLEANED",
		},
		{
			name:       "no unit returns NOT_MOUNTED",
			hasUnit:    false,
			wantStatus: "NOT_MOUNTED",
		},
		{
			name:       "cleanup fails returns error",
			hasUnit:    true,
			cleanupErr: errors.New("zsc remove failed"),
			wantErr:    true,
			wantCode:   platform.ErrUnmountFailed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mock := platform.NewMock().WithServices(testServices())
			mounter := newMockMounter()
			mounter.units["app"] = tt.hasUnit
			mounter.cleanupErr = tt.cleanupErr

			result, err := UnmountService(context.Background(), mock, "proj-1", mounter, "app")
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				var pe *platform.PlatformError
				if !errors.As(err, &pe) {
					t.Fatalf("expected PlatformError, got %T: %v", err, err)
				}
				if pe.Code != tt.wantCode {
					t.Errorf("code = %s, want %s", pe.Code, tt.wantCode)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if result.Status != tt.wantStatus {
				t.Errorf("status = %s, want %s", result.Status, tt.wantStatus)
			}
			if tt.hasUnit && tt.cleanupErr == nil {
				if len(mounter.cleanupCalls) != 1 || mounter.cleanupCalls[0] != "app" {
					t.Errorf("cleanupCalls = %v, want [app]", mounter.cleanupCalls)
				}
			}
		})
	}
}

func TestMountService_CleansOrphanUnit(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices(testServices())
	mounter := newMockMounter()
	mounter.units["app"] = true

	result, err := MountService(context.Background(), mock, "proj-1", mounter, "app")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Status != "MOUNTED" {
		t.Errorf("status = %s, want MOUNTED", result.Status)
	}
	if len(mounter.cleanupCalls) != 1 || mounter.cleanupCalls[0] != "app" {
		t.Errorf("cleanupCalls = %v, want [app]", mounter.cleanupCalls)
	}
}

func TestMountStatus_PendingState(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		services    []platform.ServiceStack
		mountDirs   []string
		units       map[string]bool
		hostname    string
		wantPending bool
		wantOrphan  bool
		wantInclude bool
	}{
		{
			name: "known service with orphan unit shows pending",
			services: []platform.ServiceStack{
				{ID: "svc-1", Name: "app"},
			},
			units:       map[string]bool{"app": true},
			hostname:    "app",
			wantPending: true,
			wantInclude: true,
		},
		{
			name: "orphan dir with orphan unit shows pending+orphan",
			services: []platform.ServiceStack{
				{ID: "svc-1", Name: "app"},
			},
			mountDirs:   []string{"app", "deleted"},
			units:       map[string]bool{"deleted": true},
			hostname:    "deleted",
			wantPending: true,
			wantOrphan:  true,
			wantInclude: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			mock := platform.NewMock().WithServices(tt.services)
			mounter := newMockMounter()
			mounter.mountDirs = tt.mountDirs
			maps.Copy(mounter.units, tt.units)

			var result *MountStatusResult
			var err error
			if tt.hostname != "" && !tt.wantOrphan {
				result, err = MountStatus(context.Background(), mock, "proj-1", mounter, tt.hostname)
			} else {
				result, err = MountStatus(context.Background(), mock, "proj-1", mounter, "")
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			var found bool
			for _, m := range result.Mounts {
				if m.Hostname == tt.hostname {
					found = true
					if m.Pending != tt.wantPending {
						t.Errorf("pending = %v, want %v", m.Pending, tt.wantPending)
					}
					if m.Orphan != tt.wantOrphan {
						t.Errorf("orphan = %v, want %v", m.Orphan, tt.wantOrphan)
					}
					if m.Message == "" {
						t.Error("expected non-empty message for pending state")
					}
				}
			}
			if tt.wantInclude && !found {
				t.Errorf("hostname %s not found in results", tt.hostname)
			}
		})
	}
}

func TestMountStatus_LeaseNotOrphan(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices(testServices())
	mounter := newMockMounter()
	mounter.mountDirs = []string{"app", "apppool-3", "deleted"}
	mounter.states["/var/www/apppool-3"] = platform.MountStateActive
	mounter.states["/var/www/deleted"] = platform.MountStateStale

	result, err := MountStatus(context.Background(), mock, "proj-1", mounter, "")
	if err != nil {
		t.Fatalf("MountStatus: %v", err)
	}
	byHost := map[string]MountInfo{}
	for _, m := range result.Mounts {
		byHost[m.Hostname] = m
	}
	lease, ok := byHost["apppool-3"]
	if !ok {
		t.Fatalf("mounts = %+v, want the lease mount apppool-3 reported", result.Mounts)
	}
	if lease.Orphan {
		t.Errorf("lease mount reported as a deleted-service orphan: %+v", lease)
	}
	if !lease.Lease || !lease.Mounted {
		t.Errorf("lease mount = %+v, want Lease and Mounted", lease)
	}
	if !strings.Contains(lease.Message, "zerops_lease") {
		t.Errorf("lease message %q must point at zerops_lease for the lease's state", lease.Message)
	}
	if !byHost["deleted"].Orphan {
		t.Errorf("a stale mount of a deleted service must still be an orphan: %+v", byHost["deleted"])
	}
}

func TestMountStatus_LeaseAlias_NoServiceLookup(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices(testServices())
	mounter := newMockMounter()
	mounter.states["/var/www/apppool-3"] = platform.MountStateActive

	result, err := MountStatus(context.Background(), mock, "proj-1", mounter, "apppool-3")
	if err != nil {
		t.Fatalf("MountStatus(lease alias): %v", err)
	}
	if len(result.Mounts) != 1 || result.Mounts[0].Hostname != "apppool-3" || !result.Mounts[0].Mounted || !result.Mounts[0].Lease || result.Mounts[0].Orphan {
		t.Errorf("mounts = %+v, want one mounted lease apppool-3", result.Mounts)
	}
}

func TestMountLease_NoServiceLookup(t *testing.T) {
	t.Parallel()

	mounter := newMockMounter()

	got, err := MountLease(context.Background(), mounter, "apppool-3")
	if err != nil {
		t.Fatalf("MountLease: %v", err)
	}
	if got.Status != "MOUNTED" || got.MountPath != "/var/www/apppool-3" {
		t.Errorf("result = %+v, want MOUNTED at /var/www/apppool-3", got)
	}
	if mounter.states["/var/www/apppool-3"] != platform.MountStateActive {
		t.Error("the mounter was not asked to mount the alias")
	}
}

func TestUnmountService_LeaseAlias_NoServiceLookup(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices(testServices())
	mounter := newMockMounter()
	mounter.states["/var/www/apppool-3"] = platform.MountStateActive

	got, err := UnmountService(context.Background(), mock, "proj-1", mounter, "apppool-3")
	if err != nil {
		t.Fatalf("UnmountService(lease alias): %v", err)
	}
	if got.Status != "UNMOUNTED" {
		t.Errorf("status = %q, want UNMOUNTED (a lease is not a service, so it must not take the deleted-service path)", got.Status)
	}
	if _, still := mounter.states["/var/www/apppool-3"]; still {
		t.Error("the alias is still mounted")
	}
}

// TestMountService_AliasShapedName_LookedUpLikeAnyName: MountService decides
// nothing by a name's shape — a name shaped like a lease alias is looked up
// as a service like any other, and one no service has is refused before the
// mounter is asked (a lease is mounted through MountLease, by the holder of
// its record).
func TestMountService_AliasShapedName_LookedUpLikeAnyName(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().WithServices(testServices())
	mounter := newMockMounter()

	_, err := MountService(context.Background(), mock, "proj-1", mounter, "devpool-31")
	var pe *platform.PlatformError
	if !errors.As(err, &pe) || pe.Code != platform.ErrServiceNotFound {
		t.Fatalf("err = %v, want SERVICE_NOT_FOUND: no service is named devpool-31", err)
	}
	if len(mounter.states) != 0 {
		t.Errorf("the mounter was asked to mount a host nothing resolves: %v", mounter.states)
	}
	if n := mock.CallCount("ListServicesDirect"); n != 1 {
		t.Errorf("ListServicesDirect calls = %d, want the one lookup", n)
	}
}

// probeWatch is the mock mounter, noting every path it write-probes.
type probeWatch struct {
	*mockMounter
	probed []string
}

func (p *probeWatch) IsWritable(ctx context.Context, path string) (bool, error) {
	p.probed = append(p.probed, path)
	return p.mockMounter.IsWritable(ctx, path)
}

// TestMountStatus_LeaseMount_NeverWriteProbed: a lease's mount reaches
// whoever holds its container now — sshfs reconnects to the same hostname
// after the lease ended outside zcp — and a status asks no orchestrator, so it
// never writes a probe file through a lease's mount, named or found among the
// mounts; a service's mount is still probed.
func TestMountStatus_LeaseMount_NeverWriteProbed(t *testing.T) {
	t.Parallel()
	for _, hostname := range []string{"apppool-3", ""} {
		mock := platform.NewMock().WithServices(testServices())
		mounter := &probeWatch{mockMounter: newMockMounter()}
		mounter.mountDirs = []string{"app", "apppool-3"}
		mounter.states["/var/www/apppool-3"] = platform.MountStateActive
		mounter.states["/var/www/app"] = platform.MountStateActive

		result, err := MountStatus(context.Background(), mock, "proj-1", mounter, hostname)
		if err != nil {
			t.Fatalf("MountStatus(%q): %v", hostname, err)
		}
		for _, p := range mounter.probed {
			if p == "/var/www/apppool-3" {
				t.Errorf("MountStatus(%q) write-probed the lease mount %s", hostname, p)
			}
		}
		for _, m := range result.Mounts {
			if m.Hostname == "apppool-3" && (!m.Mounted || !m.Lease) {
				t.Errorf("MountStatus(%q): lease mount = %+v, want mounted, a lease", hostname, m)
			}
		}
		if hostname == "" && !slices.Contains(mounter.probed, "/var/www/app") {
			t.Errorf("MountStatus: probed %v, want the service mount /var/www/app still probed", mounter.probed)
		}
	}
}
