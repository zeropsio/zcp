package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// uploadSSH is a clean checkout that holds one ignored upload, its files on
// this machine under root.
type uploadSSH struct {
	*leaseStubSSH
	root string
}

func newUploadSSH(t *testing.T) uploadSSH {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "upload"), []byte("photo"), 0o600); err != nil {
		t.Fatal(err)
	}
	clean := (&workSSH{}).ssh()
	return uploadSSH{root: root, leaseStubSSH: &leaseStubSSH{fn: func(command string) ([]byte, error) {
		if strings.Contains(command, "status --porcelain") {
			return []byte("!! upload\n"), nil
		}
		return clean.fn(command)
	}}}
}

func (s uploadSSH) ExecSSHStdio(ctx context.Context, _, command string, in io.Reader, out, errs io.Writer) (int, error) {
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", strings.ReplaceAll(command, "'/var/www'", "'"+s.root+"'")) //nolint:gosec // running the composed command is the test
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, errs
	if err := cmd.Run(); err != nil {
		return 1, err
	}
	return 0, nil
}

// witness: internal/tools/delete.go | kept, err := saves.Sent(err) → kept := ""
// witness: internal/tools/import.go | kept, err := saves.Sent(err) → kept := ""
// witness: internal/tools/scale.go | kept, err := saves.Sent(err) → kept := ""
func TestDestructiveCalls_LPKeepCalls_EveryAnswerLeavesTheFiles(t *testing.T) {
	t.Parallel()
	newServer := func() *mcp.Server {
		return mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	}
	mate := func(t *testing.T, deps ops.LeaseDeps) ops.LeaseDeps {
		t.Helper()
		deps.MateEnabled, deps.SSH = true, newUploadSSH(t)
		deps.Env = func(name string) (string, bool) { return leaseTestToken, name == "devpool_LEASE_TOKEN" }
		return deps
	}
	for _, route := range []struct {
		tool, method string
		args         map[string]any
		setup        func(t *testing.T) (*mcp.Server, *platform.Mock, string)
	}{
		{"zerops_delete", "DeleteService", map[string]any{"serviceHostname": "dev", "consent": "dev"}, func(t *testing.T) (*mcp.Server, *platform.Mock, string) {
			t.Helper()
			deps := mate(t, acquireCLIDeps(t, &fakeOrchestrator{}))
			mock := deps.Client.(*platform.Mock)
			mock.WithServices([]platform.ServiceStack{poolMigrateRuntime("dev", "svc-pool")}).
				WithProcess(&platform.Process{ID: "proc-delete-svc-pool", ActionName: "delete", Status: "FINISHED"})
			if err := workflow.WriteServiceMeta(deps.StateDir, &workflow.ServiceMeta{Hostname: "dev", Mode: topology.PlanModeDev}); err != nil {
				t.Fatal(err)
			}
			srv := newServer()
			RegisterDelete(srv, mock, deps.ProjectID, deps.StateDir, nil, runtime.Info{}, nil, WithDeletedCopies(func() ops.LeaseDeps { return deps }))
			return srv, mock, deps.StateDir
		}},
		{"zerops_import", "ImportServices", map[string]any{"content": "services:\n" + ovrAPI, "override": true, "consent": []string{"api"}}, func(t *testing.T) (*mcp.Server, *platform.Mock, string) {
			t.Helper()
			mock := overrideMock()
			deps := mate(t, ops.LeaseDeps{Client: mock, ProjectID: "proj-1", StateDir: t.TempDir()})
			if err := workflow.WriteServiceMeta(deps.StateDir, &workflow.ServiceMeta{Hostname: "api", Mode: topology.PlanModeDev}); err != nil {
				t.Fatal(err)
			}
			srv := newServer()
			RegisterImport(srv, mock, "proj-1", testEngine(t), "", nil, runtime.Info{}, WithReplacedCopies(func() ops.LeaseDeps { return deps }))
			return srv, mock, deps.StateDir
		}},
		{"zerops_scale", "SetAutoscaling", map[string]any{"serviceHostname": "devpool", "maxContainers": 0}, func(t *testing.T) (*mcp.Server, *platform.Mock, string) {
			t.Helper()
			deps := acquireCLIDeps(t, &fakeOrchestrator{})
			mock := deps.Client.(*platform.Mock)
			pool := swarmPoolService("svc-pool", "devpool", "ACTIVE")
			pool.CustomAutoscaling = &platform.CustomAutoscaling{HorizontalMinCount: 0, HorizontalMaxCount: 5}
			mock.WithServices([]platform.ServiceStack{pool})
			if _, err := ops.LeaseAcquireGroupChange(t.Context(), deps, []string{"devpool"}, leaseTestRepo, "feature"); err != nil {
				t.Fatal(err)
			}
			deps = mate(t, deps)
			srv := newServer()
			RegisterScale(srv, mock, "proj-1", runtime.Info{}, nil, WithPoolOrchestratorsForScale(deps.StateDir, deps.Swarm), WithScaledCopies(func() ops.LeaseDeps { return deps }))
			return srv, mock, deps.StateDir
		}},
	} {
		for answer, code := range map[string]string{"taken": "", "too many calls": platform.ErrAPIRateLimited, "refused": platform.ErrAPIError} {
			t.Run(route.tool+" "+answer, func(t *testing.T) {
				t.Parallel()
				srv, mock, stateDir := route.setup(t)
				taken := code == ""
				if !taken {
					mock.WithError(route.method, platform.NewPlatformError(code, "no", ""))
				}
				args := maps.Clone(route.args)
				res := callTool(t, srv, route.tool, args)
				if res.IsError {
					if r := parseScaleRefusal(t, res); r.WouldDestroy != nil {
						args["confirmDestructive"] = map[string]any{"operation": r.WouldDestroy.Operation, "acknowledgedTargets": r.WouldDestroy.Targets}
						res = callTool(t, srv, route.tool, args)
					}
				}
				if res.IsError == taken {
					t.Fatalf("taken %t: %s", taken, getTextContent(t, res))
				}
				kept, err := filepath.Glob(filepath.Join(stateDir, "kept", "save-*", "checkout", "upload"))
				if err != nil || len(kept) != 1 || !strings.Contains(getTextContent(t, res), filepath.Dir(filepath.Dir(kept[0]))) {
					t.Fatalf("left %v, %v and said %s", kept, err, getTextContent(t, res))
				}
			})
		}
	}
}

// The project's values are written before the services are sent. When that
// write is the one that got no answer, nothing was replaced.
//
// witness: internal/ops/import.go | if p.BeforeSend != nil { → if false {
// witness: internal/tools/import.go | plan.BeforeSend = saves.Save → _ = saves.Save(ctx)
func TestImport_LPKeepImport_NothingIsSavedBeforeTheImportGoes(t *testing.T) {
	t.Parallel()
	for _, answered := range []bool{true, false} {
		mock := overrideMock()
		if !answered {
			mock.WithError("CreateProjectEnv", platform.NewPlatformError(platform.ErrZeropsWriteUncertain, "no answer", ""))
		}
		deps := ops.LeaseDeps{Client: mock, ProjectID: "proj-1", StateDir: t.TempDir(), MateEnabled: true, SSH: newUploadSSH(t)}
		if err := workflow.WriteServiceMeta(deps.StateDir, &workflow.ServiceMeta{Hostname: "api", Mode: topology.PlanModeDev}); err != nil {
			t.Fatal(err)
		}
		srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0"}, nil)
		RegisterImport(srv, mock, "proj-1", testEngine(t), "", nil, runtime.Info{}, WithReplacedCopies(func() ops.LeaseDeps { return deps }))
		args := map[string]any{"content": "project:\n  envVariables:\n    PLACE: Brno\nservices:\n" + ovrAPI, "override": true, "consent": []string{"api"}}
		res := callTool(t, srv, "zerops_import", args)
		if r := parseScaleRefusal(t, res); r.WouldDestroy != nil {
			args["confirmDestructive"] = map[string]any{"operation": r.WouldDestroy.Operation, "acknowledgedTargets": r.WouldDestroy.Targets}
			res = callTool(t, srv, "zerops_import", args)
		}
		kept, err := filepath.Glob(filepath.Join(deps.StateDir, "kept", "*save-*"))
		if err != nil || res.IsError == answered || (len(kept) == 1) != answered || mock.CallCount("CreateProjectEnv") != 1 {
			t.Fatalf("answered %t left %v: %s", answered, kept, getTextContent(t, res))
		}
	}
}

// The question before a deletion names every ignored file, the small ones it
// saves first too.
//
// witness: internal/ops/copy_work.go | copies[i].Text += "; " + first → _ = first
// witness: internal/ops/copy_work.go | w.First = d.saves.savedFirst(host) → w.First = ""
// witness: internal/ops/copy_work.go | words += ", but only part or nothing of " + rest → _ = rest
// witness: internal/tools/delete_copies.go | return "Tell the person what this deletes. " → return "Tell the person what would be lost. "
func TestDeletedCopies_LPKeepAsked_TheQuestionSaysWhatIsSavedFirst(t *testing.T) {
	t.Parallel()
	for _, host := range []string{"devpool", "dev"} {
		for _, inMate := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s in a Mate %t", host, inMate), func(t *testing.T) {
				t.Parallel()
				deps := acquireCLIDeps(t, &fakeOrchestrator{})
				svc := swarmPoolService("svc-pool", "devpool", "ACTIVE")
				if host == "devpool" {
					if _, err := ops.LeaseAcquireGroupChange(t.Context(), deps, []string{host}, leaseTestRepo, "feature"); err != nil {
						t.Fatal(err)
					}
				} else {
					svc = poolMigrateRuntime(host, "svc-dev")
					if err := workflow.WriteServiceMeta(deps.StateDir, &workflow.ServiceMeta{Hostname: host, Mode: topology.PlanModeDev}); err != nil {
						t.Fatal(err)
					}
				}
				upload := newUploadSSH(t)
				ignored := upload.fn
				// Small files, too many together for one save.
				for i := range 11 {
					name := filepath.Join(upload.root, "thumbs", fmt.Sprint(i))
					if err := errors.Join(os.MkdirAll(filepath.Dir(name), 0o750), os.WriteFile(name, nil, 0o600), os.Truncate(name, 19_000_000)); err != nil {
						t.Fatal(err)
					}
				}
				upload.fn = func(command string) ([]byte, error) {
					if strings.Contains(command, "zcp-census") {
						return []byte(poolMigrateCensusFor("main", "origin", "main", "", "TS ? notes.txt")), nil
					}
					if strings.Contains(command, "status --porcelain") {
						return []byte("!! upload\n!! thumbs/\n"), nil
					}
					return ignored(command)
				}
				deps.MateEnabled, deps.SSH = inMate, upload
				deps.Env = func(name string) (string, bool) { return leaseTestToken, name == "devpool_LEASE_TOKEN" }
				var saves ops.CopySaves
				defer saves.Close()
				loss, err := deletedCopies(t.Context(), saves.ReadWith(deps), &svc)
				if err != nil {
					t.Fatal(err)
				}
				asked := workSuggestion(loss)
				if len(loss.Loss.UnsavedWork) == 0 || strings.Contains(asked, "lost") || strings.Contains(asked, "zcp first saves its ignored files, for up to fourteen days, but only part or nothing of thumbs/") != inMate {
					t.Fatalf("asked %q", asked)
				}
			})
		}
	}
}

// witness: internal/tools/lease_callers.go | said += ". " + view.Recovery → _ = view.Recovery
func TestLeaseCallers_LPKeepCaller_TheAnswerNamesTheFolder(t *testing.T) {
	t.Parallel()
	r := newCallersRig(t)
	r.c.pass(t.Context(), callersApp, callersBranch, nil)
	lease, ok, err := ops.LeaseTarget(r.deps.StateDir, "webpool-7")
	if err != nil || !ok {
		t.Fatal(err)
	}
	r.c.lease.MateEnabled, r.c.lease.SSH = true, newUploadSSH(t)
	r.c.lease.Env = func(name string) (string, bool) { return "webpool-orchestrator-fixture", name == "webpool_LEASE_TOKEN" }
	said := r.c.release(t.Context(), lease, "webstage")
	if !strings.Contains(said, "zcp released its copy webpool-7. Saved checkout/upload in ") {
		t.Fatalf("said %q", said)
	}
}

// One name given to a second service is another holding: the first one's
// save is its only one.
//
// witness: internal/ops/copy_work.go | acquired: id} → acquired: ""}
func TestDeletedCopies_LPKeepService_ANewServiceOfTheNameIsAnotherHolding(t *testing.T) {
	t.Parallel()
	deps := acquireCLIDeps(t, &fakeOrchestrator{})
	upload := newUploadSSH(t)
	ignored := upload.fn
	upload.fn = func(command string) ([]byte, error) {
		if strings.Contains(command, "zcp-census") {
			return []byte(poolMigrateCensusFor("main", "origin", "main", "", "TS ? notes.txt")), nil
		}
		return ignored(command)
	}
	deps.MateEnabled, deps.SSH = true, upload
	if err := workflow.WriteServiceMeta(deps.StateDir, &workflow.ServiceMeta{Hostname: "dev", Mode: topology.PlanModeDev}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"svc-one", "svc-two"} {
		svc := poolMigrateRuntime("dev", id)
		var saves ops.CopySaves
		if _, err := deletedCopies(t.Context(), saves.ReadWith(deps), &svc); err != nil {
			t.Fatal(err)
		}
		if err := saves.Save(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, err := saves.Sent(nil); err != nil {
			t.Fatal(err)
		}
		saves.Close()
	}
	if kept, err := filepath.Glob(filepath.Join(deps.StateDir, "kept", "save-*")); err != nil || len(kept) != 2 {
		t.Fatalf("left %v, want a save of each service (%v)", kept, err)
	}
}
