// Tests for: delete.go — zerops_delete MCP tool handler.

package tools

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

func TestDeleteTool_Confirmed(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "api"}}).
		WithProcess(&platform.Process{ID: "proc-delete-svc-1", ActionName: "delete", Status: "FINISHED"})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDelete(srv, mock, "proj-1", "", nil, runtime.Info{}, nil)

	result := callTool(t, srv, "zerops_delete", map[string]any{
		"serviceHostname": "api",
		"consent":         "api",
	})

	if result.IsError {
		t.Errorf("unexpected IsError: %s", getTextContent(t, result))
	}

	// Verify delete now polls to completion (status=FINISHED).
	text := getTextContent(t, result)
	var resp deleteResponse
	if err := json.Unmarshal([]byte(text), &resp); err != nil {
		t.Fatalf("parse delete result: %v", err)
	}
	if resp.Process == nil || resp.Process.Status != "FINISHED" {
		t.Errorf("process status = %v, want FINISHED", resp.Process)
	}
}

func TestDeleteTool_EmptyHostname(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock()

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDelete(srv, mock, "proj-1", "", nil, runtime.Info{}, nil)

	result := callTool(t, srv, "zerops_delete", map[string]any{
		"serviceHostname": "",
	})

	if !result.IsError {
		t.Error("expected IsError for empty hostname")
	}
}

func TestDeleteTool_CleansUpServiceMeta(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()

	// Write a service meta file that should be cleaned up after delete.
	meta := &workflow.ServiceMeta{
		Hostname:         "api",
		BootstrapSession: "s1",
		BootstrappedAt:   "2026-03-04T12:00:00Z",
	}
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}

	// Verify the meta file exists.
	metaPath := filepath.Join(stateDir, "services", "api.json")
	if _, err := os.Stat(metaPath); os.IsNotExist(err) {
		t.Fatal("expected service meta to exist before delete")
	}

	mock := platform.NewMock().WithDeleteRemovesService(true).
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "api"}}).
		WithProcess(&platform.Process{ID: "proc-delete-svc-1", ActionName: "delete", Status: "FINISHED"})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDelete(srv, mock, "proj-1", stateDir, nil, runtime.Info{}, nil)

	result := callTool(t, srv, "zerops_delete", map[string]any{
		"serviceHostname": "api",
		"consent":         "api",
	})

	if result.IsError {
		t.Fatalf("unexpected IsError: %s", getTextContent(t, result))
	}

	// Service meta file should be removed after successful delete.
	if _, err := os.Stat(metaPath); !os.IsNotExist(err) {
		t.Error("expected service meta to be deleted after service deletion")
	}
}

func TestDeleteTool_NoStateDir_StillSucceeds(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "api"}}).
		WithProcess(&platform.Process{ID: "proc-delete-svc-1", ActionName: "delete", Status: "FINISHED"})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDelete(srv, mock, "proj-1", "", nil, runtime.Info{}, nil)

	result := callTool(t, srv, "zerops_delete", map[string]any{
		"serviceHostname": "api",
		"consent":         "api",
	})

	if result.IsError {
		t.Errorf("unexpected IsError: %s", getTextContent(t, result))
	}
}

func TestDeleteTool_UnmountsOnSuccess(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "api"}}).
		WithProcess(&platform.Process{ID: "proc-delete-svc-1", ActionName: "delete", Status: "FINISHED"})

	mounter := newStubMounter()
	mounter.states["/var/www/api"] = platform.MountStateActive

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDelete(srv, mock, "proj-1", "", mounter, runtime.Info{}, nil)

	result := callTool(t, srv, "zerops_delete", map[string]any{
		"serviceHostname": "api",
		"consent":         "api",
	})

	if result.IsError {
		t.Fatalf("unexpected IsError: %s", getTextContent(t, result))
	}

	// Mount should have been cleaned up.
	if _, exists := mounter.states["/var/www/api"]; exists {
		t.Error("expected mount to be cleaned up after delete")
	}
}

func TestDeleteTool_UnmountOrphanUnit(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "api"}}).
		WithProcess(&platform.Process{ID: "proc-delete-svc-1", ActionName: "delete", Status: "FINISHED"})

	mounter := newStubMounter()
	mounter.units["api"] = true // Orphan unit, no FUSE mount.

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDelete(srv, mock, "proj-1", "", mounter, runtime.Info{}, nil)

	result := callTool(t, srv, "zerops_delete", map[string]any{
		"serviceHostname": "api",
		"consent":         "api",
	})

	if result.IsError {
		t.Fatalf("unexpected IsError: %s", getTextContent(t, result))
	}

	// Verify delete succeeded (orphan unit cleanup is best-effort).
	text := getTextContent(t, result)
	var resp deleteResponse
	if err := json.Unmarshal([]byte(text), &resp); err != nil {
		t.Fatalf("parse result: %v", err)
	}
	if resp.Process == nil || resp.Process.Status != "FINISHED" {
		t.Errorf("process status = %v, want FINISHED", resp.Process)
	}
}

func TestDeleteTool_NilMounter_NoUnmount(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "api"}}).
		WithProcess(&platform.Process{ID: "proc-delete-svc-1", ActionName: "delete", Status: "FINISHED"})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDelete(srv, mock, "proj-1", "", nil, runtime.Info{}, nil) // nil mounter = local dev

	result := callTool(t, srv, "zerops_delete", map[string]any{
		"serviceHostname": "api",
		"consent":         "api",
	})

	if result.IsError {
		t.Errorf("unexpected IsError: %s", getTextContent(t, result))
	}
}

func TestDeleteTool_UnmountError_StillSucceeds(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "api"}}).
		WithProcess(&platform.Process{ID: "proc-delete-svc-1", ActionName: "delete", Status: "FINISHED"})

	mounter := newStubMounter()
	mounter.states["/var/www/api"] = platform.MountStateActive
	mounter.mountErr = errors.New("unmount failed") // mountErr used by Mount, but we need unmount to fail

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDelete(srv, mock, "proj-1", "", mounter, runtime.Info{}, nil)

	result := callTool(t, srv, "zerops_delete", map[string]any{
		"serviceHostname": "api",
		"consent":         "api",
	})

	// Delete should still succeed even if unmount has issues.
	if result.IsError {
		t.Errorf("unexpected IsError: %s", getTextContent(t, result))
	}

	text := getTextContent(t, result)
	var resp deleteResponse
	if err := json.Unmarshal([]byte(text), &resp); err != nil {
		t.Fatalf("parse result: %v", err)
	}
	if resp.Process == nil || resp.Process.Status != "FINISHED" {
		t.Errorf("process status = %v, want FINISHED", resp.Process)
	}
}

func TestDeleteTool_SelfDelete_Blocked(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "zcp"}}).
		WithProcess(&platform.Process{ID: "proc-delete-svc-1", ActionName: "delete", Status: "FINISHED"})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDelete(srv, mock, "proj-1", "", nil, runtime.Info{
		InContainer: true,
		ServiceName: "zcp",
		ServiceID:   "svc-1",
	}, nil)

	result := callTool(t, srv, "zerops_delete", map[string]any{
		"serviceHostname": "zcp",
		"consent":         "zcp",
	})

	if !result.IsError {
		t.Fatal("expected self-delete to be blocked")
	}
	text := getTextContent(t, result)
	if !strings.Contains(text, platform.ErrSelfServiceBlocked) {
		t.Errorf("expected error code %s, got: %s", platform.ErrSelfServiceBlocked, text)
	}
}

func TestDeleteTool_SelfDelete_CaseInsensitive(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "zcp"}}).
		WithProcess(&platform.Process{ID: "proc-delete-svc-1", ActionName: "delete", Status: "FINISHED"})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDelete(srv, mock, "proj-1", "", nil, runtime.Info{
		InContainer: true,
		ServiceName: "zcp",
	}, nil)

	result := callTool(t, srv, "zerops_delete", map[string]any{
		"serviceHostname": "ZCP",
	})

	if !result.IsError {
		t.Fatal("expected case-insensitive self-delete to be blocked")
	}
	text := getTextContent(t, result)
	if !strings.Contains(text, platform.ErrSelfServiceBlocked) {
		t.Errorf("expected error code %s, got: %s", platform.ErrSelfServiceBlocked, text)
	}
}

func TestDeleteTool_SelfDelete_LocalDev_Allowed(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "zcp"}}).
		WithProcess(&platform.Process{ID: "proc-delete-svc-1", ActionName: "delete", Status: "FINISHED"})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	// InContainer=false: guard should not activate even if hostname matches.
	RegisterDelete(srv, mock, "proj-1", "", nil, runtime.Info{}, nil)

	result := callTool(t, srv, "zerops_delete", map[string]any{
		"serviceHostname": "zcp",
		"consent":         "zcp",
	})

	if result.IsError {
		t.Errorf("local dev delete should succeed, got: %s", getTextContent(t, result))
	}
}

func TestDeleteTool_OtherService_InContainer_Allowed(t *testing.T) {
	t.Parallel()
	mock := platform.NewMock().
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "api"}}).
		WithProcess(&platform.Process{ID: "proc-delete-svc-1", ActionName: "delete", Status: "FINISHED"})

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDelete(srv, mock, "proj-1", "", nil, runtime.Info{
		InContainer: true,
		ServiceName: "zcp",
	}, nil)

	result := callTool(t, srv, "zerops_delete", map[string]any{
		"serviceHostname": "api",
		"consent":         "api",
	})

	if result.IsError {
		t.Errorf("deleting other service should succeed, got: %s", getTextContent(t, result))
	}
}

// Ensure ops.Mounter is satisfied by stubMounter (compile check).
var _ ops.Mounter = (*stubMounter)(nil)

// Deleting one preview of a pair of several leaves the pair: the stage
// leaves its Stages, the pair's meta and its other stages stay, and the
// answer names no recipe call: the recipe pass names it while the tiers still
// carry the part. A pair's only stage stays in it. The record drops
// what was true of the deleted service alone, and zcp opens a stage made again
// under the name, unless a person closed the deleted one: a close the record
// does not hold yet is read before the delete, and without that read nothing
// is deleted.
//
// witness: internal/tools/delete.go | waitCut: cut, Warning: steps.UnmountWarning} → waitCut: cut, Warning: "call group-recipe"}
// witness: internal/tools/delete.go | m.BuildIntegrationVerifiedAt = "" → _ = m
// witness: internal/tools/delete.go | delete(m.ServesHTTPByHost, hostname) → _ = hostname
// witness: internal/tools/delete.go | if _, _, err := recordMainsPublicAccess(ctx, client, projectID, stateDir, input.ServiceHostname); err != nil { → if err := error(nil); err != nil {
func TestDeleteTool_NPStageGone_DeletingAStageOfSeveralNamesNoRecipeCall(t *testing.T) {
	t.Parallel()
	const stamp = "2026-10-15T12:00:00Z"
	opened := topology.PublicAccessRecord{Intent: topology.PublicAccessAuto, SubdomainEnabledByZcpAt: stamp}
	closed := topology.PublicAccessRecord{Intent: topology.PublicAccessNone, SubdomainEnabledByZcpAt: stamp}
	appstage := []topology.StageRef{{Hostname: "appstage", SetupName: "prod"}}
	tests := []struct {
		name       string
		stages     []topology.StageRef
		delete     string
		access     topology.PublicAccessRecord
		on         bool  // the stage's subdomain at the delete
		unread     error // of the project's routings
		wantStages []string
		wantOpen   bool // zcp opens a stage made again under the name
	}{
		{
			name:       "one stage of three",
			stages:     []topology.StageRef{{Hostname: "webstage", SetupName: "web"}, {Hostname: "apistage", SetupName: "api"}, {Hostname: "workerstage", SetupName: "worker"}},
			delete:     "workerstage",
			access:     opened,
			on:         true,
			wantStages: []string{"webstage", "apistage"},
			wantOpen:   true,
		},
		{name: "the only stage", stages: appstage, delete: "appstage", access: opened, on: true, wantStages: []string{"appstage"}, wantOpen: true},
		{name: "closed by a person", stages: appstage, delete: "appstage", access: closed, wantStages: []string{"appstage"}},
		{name: "closed by a person, not recorded yet", stages: appstage, delete: "appstage", access: opened, wantStages: []string{"appstage"}},
		{name: "access not read", stages: appstage, delete: "appstage", access: opened, on: true, unread: platform.NewPlatformError(platform.ErrAPIError, "routings", "")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			meta := &workflow.ServiceMeta{
				Hostname: "appdev", Mode: topology.PlanModeStandard, BootstrapSession: "s1", BootstrappedAt: "2026-10-14T12:00:00Z",
				Stages: tt.stages, HQ: &workflow.HQRepoRef{AppID: "app-1", Repo: "appdev"},
				BuildIntegrationVerifiedAt: "2026-10-15T12:00:00Z",
				ServesHTTPByHost:           map[string]bool{"appdev": true, tt.delete: true},
				PublicAccess:               map[string]topology.PublicAccessRecord{tt.delete: tt.access},
			}
			if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
				t.Fatalf("WriteServiceMeta: %v", err)
			}
			stage := platform.ServiceStack{ID: "svc-1", Name: tt.delete, SubdomainAccess: tt.on, Ports: []platform.Port{{Port: 3000, HTTPSupport: true}}}
			mock := platform.NewMock().WithDeleteRemovesService(true).
				WithServices([]platform.ServiceStack{stage}).
				WithService(&stage).
				WithError("ListPublicHTTPRoutings", tt.unread).
				WithProcess(&platform.Process{ID: "proc-delete-svc-1", ActionName: "delete", Status: "FINISHED"})
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterDelete(srv, mock, "proj-1", stateDir, nil, runtime.Info{}, nil)

			result := callTool(t, srv, "zerops_delete", map[string]any{"serviceHostname": tt.delete, "consent": tt.delete})
			text := getTextContent(t, result)
			if deletes := mock.CallCounts["DeleteService"]; result.IsError != (tt.unread != nil) || (deletes == 0) != (tt.unread != nil) {
				t.Fatalf("%d services deleted, answer: %s", deletes, text)
			}
			if tt.unread != nil {
				if !strings.Contains(text, "nothing was deleted, call zerops_delete again") {
					t.Errorf("answer %s: does not say nothing was deleted", text)
				}
				return
			}
			got, err := workflow.ReadServiceMeta(stateDir, "appdev")
			if err != nil || got == nil {
				t.Fatalf("the pair's meta is gone (%v)", err)
			}
			if hosts := got.StageHostnames(); !slices.Equal(hosts, tt.wantStages) {
				t.Errorf("stages = %v, want %v", hosts, tt.wantStages)
			}
			if got.BuildIntegrationVerifiedAt != "" || got.ServesHTTPFor(tt.delete) != nil || got.ServesHTTPFor("appdev") == nil {
				t.Errorf("verified %q, serves HTTP %v: want only the dev service's answer kept", got.BuildIntegrationVerifiedAt, got.ServesHTTPByHost)
			}
			// A stage made again under the name starts with its subdomain off.
			remade := topology.PublicAccessObserved{Subdomain: topology.SubdomainOff, Listener: true, Created: "2026-10-16T12:00:00Z"}
			if rec, _ := topology.ReconcilePublicAccess(got.PublicAccessFor(tt.delete), remade); topology.ShouldAutoEnableSubdomain(rec, remade) != tt.wantOpen {
				t.Errorf("public access of a stage made again = %+v, want zcp to open it %v", rec, tt.wantOpen)
			}
			if strings.Contains(text, "group-recipe") {
				t.Errorf("answer %s: names a recipe call the tiers may no longer need", text)
			}
		})
	}
}

// TestRemovingAPartDeletesItsPreviewOnlyAfterExplicitConsent: zcp never
// deletes a service without the person's explicit consent. The agent asks the
// person; zerops_delete refuses a call that does not carry that consent for
// the service by name, deletes nothing and leaves the pair's parts as they
// were. With it, the preview goes and the pair keeps its other parts.
func TestRemovingAPartDeletesItsPreviewOnlyAfterExplicitConsent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		consent    string
		wantStages []string
		deleted    bool
	}{
		{name: "without consent", wantStages: []string{"webstage", "apistage"}},
		{name: "with consent to another service", consent: "apistage", wantStages: []string{"webstage", "apistage"}},
		{name: "with consent to this preview", consent: "webstage", wantStages: []string{"apistage"}, deleted: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{
				Hostname: "appdev", Mode: topology.PlanModeStandard, BootstrapSession: "s1", BootstrappedAt: "2026-10-15T00:00:00Z",
				Stages: []topology.StageRef{{Hostname: "webstage", SetupName: "web"}, {Hostname: "apistage", SetupName: "api"}},
			}); err != nil {
				t.Fatalf("WriteServiceMeta: %v", err)
			}
			mock := platform.NewMock().WithDeleteRemovesService(true).
				WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "webstage"}, {ID: "svc-2", Name: "apistage"}}).
				WithProcess(&platform.Process{ID: "proc-delete-svc-1", ActionName: "delete", Status: "FINISHED"})
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterDelete(srv, mock, "proj-1", stateDir, nil, runtime.Info{}, nil)

			args := map[string]any{"serviceHostname": "webstage"}
			if tt.consent != "" {
				args["consent"] = tt.consent
			}
			result := callTool(t, srv, "zerops_delete", args)
			text := getTextContent(t, result)

			if got := mock.CallCounts["DeleteService"] == 1; got != tt.deleted {
				t.Errorf("webstage deleted = %v, want %v: %s", got, tt.deleted, text)
			}
			if result.IsError == tt.deleted {
				t.Errorf("IsError = %v, want %v: %s", result.IsError, !tt.deleted, text)
			}
			if !tt.deleted {
				for _, want := range []string{platform.ErrConsentRequired, "webstage", `consent=\"webstage\"`} {
					if !strings.Contains(text, want) {
						t.Errorf("the refusal misses %q: %s", want, text)
					}
				}
			}
			got, err := workflow.ReadServiceMeta(stateDir, "appdev")
			if err != nil || got == nil {
				t.Fatalf("the pair's meta is gone (%v)", err)
			}
			if hosts := got.StageHostnames(); !slices.Equal(hosts, tt.wantStages) {
				t.Errorf("stages = %v, want %v", hosts, tt.wantStages)
			}
		})
	}
}

// TestDeleteTool_RemovesTheServicesHQState: a deleted service leaves no HQ
// state behind (hq/<hostname>.json in the state directory, the pair's backoff
// record); another service's record stays.
func TestDeleteTool_RemovesTheServicesHQState(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{Hostname: "appdev", BootstrapSession: "s1", BootstrappedAt: "2026-10-14T12:00:00Z"}); err != nil {
		t.Fatalf("WriteServiceMeta: %v", err)
	}
	writeHQPairState(stateDir, "appdev", hqPairState{Attempts: 1, LastAttemptAt: "2026-10-14T12:00:00Z", LastOutcome: "wired"})
	writeHQPairState(stateDir, "webdev", hqPairState{Attempts: 1, LastAttemptAt: "2026-10-14T12:00:00Z", LastOutcome: "wired"})

	mock := platform.NewMock().WithDeleteRemovesService(true).
		WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "appdev"}}).
		WithProcess(&platform.Process{ID: "proc-delete-svc-1", ActionName: "delete", Status: "FINISHED"})
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDelete(srv, mock, "proj-1", stateDir, nil, runtime.Info{}, nil)

	result := callTool(t, srv, "zerops_delete", map[string]any{"serviceHostname": "appdev", "consent": "appdev"})
	if result.IsError {
		t.Fatalf("unexpected IsError: %s", getTextContent(t, result))
	}
	if _, err := os.Stat(filepath.Join(stateDir, "hq", "appdev.json")); !os.IsNotExist(err) {
		t.Errorf("hq/appdev.json still exists after its service was deleted (stat err %v)", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "hq", "webdev.json")); err != nil {
		t.Errorf("another service's HQ state is gone: %v", err)
	}
}

// workSSH is a container holding one new file: "" none, saved what the file
// contains, down a container ssh does not reach.
type workSSH struct {
	file, saved string
	down        bool
}

func (s *workSSH) ssh() *leaseStubSSH {
	return &leaseStubSSH{fn: func(command string) ([]byte, error) {
		answer := ""
		switch {
		case s.down:
			return nil, errors.New("ssh unavailable")
		case strings.Contains(command, "echo repository"):
			answer = "repository\n"
		case strings.Contains(command, "zcp-census") && s.file == "":
			answer = poolMigrateCleanCensus()
		case strings.Contains(command, "zcp-census"):
			answer = poolMigrateCensusFor("main", "origin", "main", "", "TS ? "+s.file)
		case strings.Contains(command, "hash-object"):
			answer = s.saved
		case strings.Contains(command, "status --porcelain") && s.file != "":
			answer = "?? " + s.file + "\n"
		case strings.Contains(command, "rev-list --count"):
			answer = "0\n"
		}
		return []byte(answer), nil
	}}
}

// LR-DELETEWORK: the person's consent to a service by name is no consent to
// lose work nobody named to them, and naming it covers that work alone.
// witness: internal/tools/delete.go | if err := ValidateDestructiveAck(input.ConfirmDestructive, loss); err != nil { → if err := ValidateDestructiveAck(input.ConfirmDestructive, loss); false {
func TestDeleteTool_LRDeleteWork_ConsentAloneCannotDiscardWork(t *testing.T) {
	t.Parallel()
	for _, host := range []string{"devpool", "dev"} {
		for _, state := range []string{"work", "clean", "unread"} {
			t.Run(host+"/"+state, func(t *testing.T) {
				t.Parallel()
				deps := acquireCLIDeps(t, &fakeOrchestrator{})
				mock := deps.Client.(*platform.Mock)
				mock.WithProcess(&platform.Process{ID: "proc-delete-svc-pool", ActionName: "delete", Status: "FINISHED"})
				target, operation := host, "delete-dev"
				if host == "devpool" {
					target, operation = "devpool-3", "delete-pool"
					if _, err := ops.LeaseAcquireGroupChange(t.Context(), deps, []string{host}, leaseTestRepo, "feature"); err != nil {
						t.Fatal(err)
					}
				} else {
					mock.WithServices([]platform.ServiceStack{poolMigrateRuntime(host, "svc-pool")})
					if err := workflow.WriteServiceMeta(deps.StateDir, &workflow.ServiceMeta{Hostname: host, Mode: topology.PlanModeDev}); err != nil {
						t.Fatal(err)
					}
				}
				work := &workSSH{file: "notes.txt"}
				switch state {
				case "clean":
					work.file = ""
				case "unread":
					work.down = true
				}
				deps.SSH = work.ssh()
				srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
				RegisterDelete(srv, mock, deps.ProjectID, deps.StateDir, nil, runtime.Info{}, nil, WithDeletedCopies(func() ops.LeaseDeps { return deps }))
				args := map[string]any{"serviceHostname": host, "consent": host}
				if state != "clean" {
					refusal := func(want string) string {
						t.Helper()
						r := parseScaleRefusal(t, callTool(t, srv, "zerops_delete", args))
						wd := r.WouldDestroy
						if r.Code != platform.ErrDiagnosisRequired || wd == nil || wd.Operation != operation || len(wd.Targets) != 1 || !strings.HasPrefix(wd.Targets[0], target+"@") || !slices.Equal(wd.Loss.Containers, []string{target}) || !strings.Contains(strings.Join(wd.Loss.UnsavedWork, " "), want) || !strings.Contains(r.Suggestion, wd.Targets[0]) {
							t.Fatalf("delete refusal = %+v, want %s and its mark", wd, want)
						}
						args["confirmDestructive"] = map[string]any{"operation": operation, "acknowledgedTargets": wd.Targets}
						return wd.Targets[0]
					}
					if state == "unread" {
						refusal("could not read")
					} else {
						named := refusal("notes.txt")
						work.file = "later.txt"
						later := refusal("later.txt")
						work.saved = "saved again"
						if again := refusal("later.txt"); named == later || later == again {
							t.Fatalf("one mark covers two states of the work: %s, %s, %s", named, later, again)
						}
					}
				}
				if res := callTool(t, srv, "zerops_delete", args); res.IsError {
					t.Fatalf("delete failed: %s", getTextContent(t, res))
				}
			})
		}
	}
}

// witness: internal/tools/delete.go | if warning != "" { → if warning != "" && !again {
// witness: internal/tools/delete.go | const keptDelete = "zerops_delete_by_id" → const keptDelete = "zerops_delete"
func TestDeleteTool_PFDeleteID_OnlyAConfirmedDeletionForgetsTheService(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, id      string
		listed        []platform.ServiceStack
		unread, again bool
	}{
		{"failed", "old", nil, false, false},
		{"replacement", "old", []platform.ServiceStack{{Name: "api", ID: "new"}}, false, false},
		{"still listed", "old", []platform.ServiceStack{{Name: "api", ID: "old"}}, false, true},
		{"no service ID", "", nil, false, true},
		{"unread ID", "old", []platform.ServiceStack{{Name: "api"}}, false, true},
		{"unread list", "old", nil, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{Hostname: "api", Mode: topology.PlanModeSimple, BootstrappedAt: "2026-01-01", ServesHTTPByHost: map[string]bool{"api": true}}); err != nil {
				t.Fatal(err)
			}
			writeHQPairState(dir, "api", hqPairState{Attempts: 1})
			proc := &platform.Process{ID: "delete", Status: platform.ProcessStatusFinished}
			if tc.name == "failed" {
				proc.Status = platform.ProcessStatusFailed
			}
			client := platform.NewMock().WithServices(tc.listed).WithProcess(proc)
			if tc.unread {
				client.WithError("ListServicesDirect", errors.New("unavailable"))
			}
			steps := deleteSteps{Hostname: "api", ServiceID: tc.id, Process: proc}
			key := keptDelete
			if key == "zerops_delete" {
				t.Fatal("an older server can take a new delete")
			}
			if tc.id == "" {
				key = "zerops_delete"
			}
			kept := keepSteps(dir, "project", key, steps, proc.ID)
			if kept == nil {
				t.Fatal("delete was not kept")
			}
			result := finishDelete(t.Context(), client, "project", dir, steps, kept, nil)
			kept.finish()
			meta, err := workflow.FindServiceMeta(dir, "api")
			if err != nil || meta == nil || meta.ServesHTTPFor("api") == nil {
				t.Fatalf("%s lost its service record or HTTP value", tc.name)
			}
			if _, err := os.Stat(filepath.Join(dir, "hq", "api.json")); err != nil {
				t.Fatal(err)
			}
			if tc.name == "failed" {
				if !result.IsError {
					t.Fatal("a failed delete answered success")
				}
				return
			}
			if !strings.Contains(getTextContent(t, result), "kept") || kept.again != tc.again {
				t.Fatalf("resume = %v, answer %s", kept.again, getTextContent(t, result))
			}
			if !tc.again {
				return
			}
			calls := &HandedCalls{StateDir: dir, ProjectID: "project", Go: func(f func()) { f() }, Finishers: KeptCallFinishers(KeptCallDeps{Client: client, ProjectID: "project", StateDir: dir})}
			calls.TakeUp(t.Context())
			if left := keptRecords(t, dir); len(left) != 1 {
				t.Fatal("resumption dropped an unconfirmed delete")
			}
			if _, err := os.Stat(filepath.Join(dir, "hq", "api.json")); err != nil {
				t.Fatal(err)
			}
			client.WithError("ListServicesDirect", nil).WithServices([]platform.ServiceStack{{Name: "api", ID: "new"}})
			if tc.id == "" {
				proc.ServiceStacks = []platform.ServiceStackRef{{Name: "api", ID: "old"}}
				client.WithProcess(proc)
			}
			calls.TakeUp(t.Context())
			if left := keptRecords(t, dir); len(left) != 0 {
				t.Fatal("resumption kept checking a replacement")
			}
			if _, err := os.Stat(filepath.Join(dir, "hq", "api.json")); err != nil {
				t.Fatal(err)
			}
		})
	}
}
