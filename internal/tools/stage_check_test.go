// Tests for: tools/stage_check.go — zerops_deploy check=true, a stage check
// on a private service of the lease's own (docs/spec-mate.md §2.8e).
package tools

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// importingMock adds the imported service to the listing under the
// hostname the import names, as Zerops does.
type importingMock struct {
	*platform.Mock
	add *platform.ServiceStack
}

func (m importingMock) ImportServices(ctx context.Context, projectID, yamlContent string) (*platform.ImportResult, error) {
	result, err := m.Mock.ImportServices(ctx, projectID, yamlContent)
	if err == nil {
		if _, rest, ok := strings.Cut(yamlContent, "hostname: "); ok {
			m.add.Name, _, _ = strings.Cut(rest, "\n")
		}
		services, _ := m.ListServicesDirect(ctx, projectID)
		m.WithServices(append(services, *m.add))
	}
	return result, err
}

// isCheckOf reports whether hostname is a stage check name of webpool-3.
func isCheckOf(hostname string) bool {
	id, ok := strings.CutPrefix(hostname, "webpool3")
	id, chk := strings.CutSuffix(id, "chk")
	return ok && chk && len(id) == 4 && strings.Trim(id, "abcdefghijklmnopqrstuvwxyz") == ""
}

// stageCheckRig is the lease deploy rig in a Mate whose pool webpool is the
// dev half of the pair webpool → appstage (setup prod), and whose check
// service of webpool-3 builds to status.
func stageCheckRig(t *testing.T, status string) (leaseDeployRig, importingMock) {
	t.Helper()
	rig := newLeaseDeployRig(t)
	rig.rt = runtime.Info{InContainer: true, MateEnabled: true, ServiceName: "zcp"}
	if err := workflow.WriteServiceMeta(rig.stateDir, &workflow.ServiceMeta{
		Hostname: "webpool", Mode: topology.PlanModeStandard,
		Stages:           []topology.StageRef{{Hostname: "appstage", SetupName: "prod"}},
		BootstrapSession: "test-session", BootstrappedAt: "2026-10-23T12:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}
	check := &platform.ServiceStack{ID: "svc-chk", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}}
	rig.mock.WithImportResult(&platform.ImportResult{}).
		WithDeleteRemovesService(true).
		WithServiceEnv("svc-chk", []platform.ServiceEnvVar{{Key: "ZCP_STAGE_CHECK", Content: "webpool-3"}}).
		WithProcess(&platform.Process{ID: "proc-delete-svc-chk", Status: platform.ProcessStatusFinished}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{ID: "av-stage", ProjectID: "proj-1", ServiceStackID: "svc-stage", Status: "ACTIVE", Sequence: 1},
			{ID: "av-chk", ProjectID: "proj-1", ServiceStackID: "svc-chk", Status: status, Sequence: 1},
		})
	return rig, importingMock{Mock: rig.mock, add: check}
}

func stageCheckOf(t *testing.T, text string) stageCheckResponse {
	t.Helper()
	var out stageCheckResponse
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("decode %s: %v", text, err)
	}
	return out
}

func serviceNames(t *testing.T, client platform.Client) []string {
	t.Helper()
	services, err := client.ListServicesDirect(t.Context(), "proj-1")
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(services))
	for _, svc := range services {
		names = append(names, svc.Name)
	}
	return names
}

// stageCheck calls zerops_deploy with args on client.
func stageCheck(t *testing.T, rig leaseDeployRig, client platform.Client, ssh *leaseSSH, args map[string]any) (*mcp.CallToolResult, string) {
	t.Helper()
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, client, okHTTP, "proj-1", ssh, authInfo, nil, rig.rt, rig.stateDir, testDeployEngine(t), nil, DevsupSource{}, withVouchHeld())
	result := callTool(t, srv, "zerops_deploy", args)
	return result, getTextContent(t, result)
}

// witness: internal/tools/deploy_ssh.go | if input.Check { → if false {
// witness: internal/ops/stage_check.go | "envVariables":  map[string]string{StageCheckMarkKey: alias}, → "envVariables":  map[string]string{},
func TestMateDeploy_MDStageCheck_TheLeaseRunsOnAPrivateServiceOfItsOwn(t *testing.T) {
	t.Parallel()
	rig, client := stageCheckRig(t, "ACTIVE")
	ssh := &leaseSSH{}
	result, text := stageCheck(t, rig, client, ssh, map[string]any{"sourceService": "webpool-3", "targetService": "appstage", "check": true})
	if result.IsError {
		t.Fatalf("a stage check from a lease of the stage's pair is refused: %s", text)
	}
	out := stageCheckOf(t, text)
	if !out.Passed || !out.Deleted || !isCheckOf(out.Check) || out.Setup != "prod" || out.Deploy == nil || out.Deploy.TargetService != out.Check {
		t.Errorf("check = %+v, want webpool3<id>chk built with setup prod, passed and deleted", out)
	}
	imported := client.CapturedImportYAML
	for _, want := range []string{"hostname: " + out.Check, "type: nodejs@22", "ZCP_STAGE_CHECK: webpool-3"} {
		if !strings.Contains(imported, want) {
			t.Errorf("import %q lacks %q", imported, want)
		}
	}
	if strings.Contains(imported, "enableSubdomainAccess") {
		t.Errorf("import %q opens a subdomain: the check service is private", imported)
	}
	if names := serviceNames(t, client); slices.Contains(names, out.Check) {
		t.Errorf("services after the check %v: its service is left", names)
	}
	for _, c := range ssh.calls {
		if strings.Contains(c.command, "appstage") || strings.Contains(c.command, "svc-stage") {
			t.Errorf("a command named the stage: %s", c.command)
		}
	}
	if n := client.CallCount("RedeployAppVersion"); n != 0 {
		t.Errorf("%d redeploys: the stage is never written", n)
	}
}

// startingMock is Zerops starting the check service once its build is
// followed: imported READY_TO_DEPLOY, running after the deploy.
type startingMock struct {
	importingMock
}

func (m startingMock) ListServiceAppVersions(ctx context.Context, serviceStackID string) ([]platform.AppVersionEvent, error) {
	events, err := m.importingMock.ListServiceAppVersions(ctx, serviceStackID)
	listed, _ := m.ListServicesDirect(ctx, "proj-1")
	services := slices.Clone(listed)
	for i := range services {
		if services[i].Name == m.add.Name {
			services[i].Status = platform.ReadServiceStatus("ACTIVE")
			services[i].Ports = []platform.Port{{Port: 8000}}
		}
	}
	m.WithServices(services)
	return events, err
}

// witness: internal/tools/stage_check.go | after, err := ops.ListProjectServicesDirect(ctx, d.client, d.projectID) → after, err := services, error(nil)
func TestMateDeploy_MDCheckFresh_TheVerifyReadsTheServiceAfterItsDeploy(t *testing.T) {
	t.Parallel()
	rig, client := stageCheckRig(t, "ACTIVE")
	client.add.Status = platform.ReadServiceStatus("READY_TO_DEPLOY")
	result, text := stageCheck(t, rig, startingMock{client}, &leaseSSH{}, map[string]any{"sourceService": "webpool-3", "targetService": "appstage", "check": true})
	if result.IsError {
		t.Fatalf("stage check refused: %s", text)
	}
	out := stageCheckOf(t, text)
	if out.Verify == nil {
		t.Fatalf("check = %+v, want a verify", out)
	}
	for _, c := range out.Verify.Checks {
		if strings.Contains(c.Detail, "READY_TO_DEPLOY") {
			t.Errorf("verify check %+v: the verify read the service as imported, before its deploy", c)
		}
	}
}

// witness: internal/tools/stage_check.go | if err := deleteStageCheck(ctx, d, out.Check, lease.Alias); err != nil { → if err := error(nil); err != nil {
// witness: internal/ops/stage_check.go | case !ok || marked != alias: → case ok && marked != alias:
// witness: internal/tools/stage_check.go | if err := ops.DeleteOwnStageCheck(context.WithoutCancel(ctx), d.client, services, hostname, alias); err != nil { → if err := ops.DeleteOwnStageCheck(ctx, d.client, services, hostname, alias); err != nil {
func TestMateDeploy_MDCheckDelete_TheCheckDeletesItsServiceWhateverItsEnd(t *testing.T) {
	t.Parallel()
	rig, client := stageCheckRig(t, platform.BuildStatusBuildFailed)
	result, text := stageCheck(t, rig, client, &leaseSSH{}, map[string]any{"sourceService": "webpool-3", "targetService": "appstage", "check": true})
	if result.IsError {
		t.Fatalf("a failed build is the check's answer, not a tool error: %s", text)
	}
	out := stageCheckOf(t, text)
	if out.Passed || !out.Deleted || out.Deploy == nil || out.Deploy.Status != platform.BuildStatusBuildFailed {
		t.Errorf("check = %+v, want a failed build, not passed, its service deleted", out)
	}
	if names := serviceNames(t, client); slices.Contains(names, out.Check) {
		t.Errorf("services after a failed check %v: its service is left", names)
	}

	// A service of the check's name zcp did not mark is never deleted.
	own := platform.ServiceStack{ID: "svc-own", Name: "webpool3abcdchk", Status: platform.ReadServiceStatus("ACTIVE")}
	unmarked := platform.NewMock().WithServices([]platform.ServiceStack{own}).WithDeleteRemovesService(true)
	if err := deleteStageCheck(t.Context(), stageCheckDeps{client: unmarked, projectID: "proj-1"}, own.Name, "webpool-3"); err == nil || unmarked.CallCount("DeleteService") != 0 {
		t.Errorf("cleanup over an unmarked %s: %v after %d deletes, want a refusal and none", own.Name, err, unmarked.CallCount("DeleteService"))
	}

	// A cancelled call still deletes its service: the cleanup reads detached.
	check := platform.ServiceStack{ID: "svc-chk", Name: "webpool3chk", Status: platform.ReadServiceStatus("ACTIVE")}
	cancelled := cancelHonoringMock{Mock: platform.NewMock().WithServices([]platform.ServiceStack{check}).
		WithServiceEnv("svc-chk", []platform.ServiceEnvVar{{Key: "ZCP_STAGE_CHECK", Content: "webpool-3"}}).
		WithDeleteRemovesService(true).
		WithProcess(&platform.Process{ID: "proc-delete-svc-chk", Status: platform.ProcessStatusFinished})}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := deleteStageCheck(ctx, stageCheckDeps{client: cancelled, projectID: "proj-1"}, "webpool3chk", "webpool-3"); err != nil {
		t.Errorf("delete after a cancel: %v", err)
	}
	if names := serviceNames(t, cancelled); slices.Contains(names, "webpool3chk") {
		t.Errorf("services after a cancelled check %v, want webpool3chk deleted", names)
	}
}

// witness: internal/tools/stage_check.go | Check: ops.UnusedStageCheckHostname(services, lease.Alias, ops.NewStageCheckID), → Check: ops.StageCheckHostname(lease.Alias, ""),
func TestMateDeploy_MDCheckOwnName_ALeftoverBeingDeletedNeverHoldsTheNextCheck(t *testing.T) {
	t.Parallel()
	rig, client := stageCheckRig(t, "ACTIVE")
	dying := platform.ServiceStack{ID: "svc-old", Name: "webpool3chk", Status: platform.ReadServiceStatus("SERVICE_DELETING")}
	client.WithServices(append(mustServices(t, client), dying)).
		WithServiceEnv("svc-old", []platform.ServiceEnvVar{{Key: "ZCP_STAGE_CHECK", Content: "webpool-3"}}).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{ID: "av-stage", ProjectID: "proj-1", ServiceStackID: "svc-stage", Status: "ACTIVE", Sequence: 1},
			{ID: "av-old", ProjectID: "proj-1", ServiceStackID: "svc-old", Status: "ACTIVE", Sequence: 1},
			{ID: "av-chk", ProjectID: "proj-1", ServiceStackID: "svc-chk", Status: "ACTIVE", Sequence: 1},
		})
	result, text := stageCheck(t, rig, client, &leaseSSH{}, map[string]any{"sourceService": "webpool-3", "targetService": "appstage", "check": true})
	if result.IsError {
		t.Fatalf("a check while the lease's last one is still being deleted is refused: %s", text)
	}
	out := stageCheckOf(t, text)
	if !out.Passed || !out.Deleted || out.Check == dying.Name {
		t.Errorf("check = %+v, want it passed and deleted on a name of its own", out)
	}
	if n := client.CallCount("DeleteService"); n != 1 {
		t.Errorf("%d deletes, want only the check's own: the leftover's delete is already running", n)
	}
}

// witness: internal/tools/stage_check.go | case !isLease: → case isLease && false:
// witness: internal/tools/deploy_ssh.go | if !d.rt.MateEnabled { → if d.rt.MateEnabled && false {
func TestMateDeploy_MDCheckRefused_OnlyALeaseOfTheStagesOwnPair(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, source, target, says string
		outsideMate                bool
	}{
		{"a source that is no lease", "appdev", "appstage", "deploys from a lease", false},
		{"a target that is not the lease's pair's stage", "webpool-3", "appdev", "is not a stage of webpool's pair", false},
		{"outside a Mate, where the stage is the agent's", "webpool-3", "appstage", "a stage check runs in a Mate", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rig, client := stageCheckRig(t, "ACTIVE")
			if tc.outsideMate {
				rig.rt.MateEnabled = false
			}
			result, text := stageCheck(t, rig, client, &leaseSSH{}, map[string]any{"sourceService": tc.source, "targetService": tc.target, "check": true})
			if !result.IsError || !strings.Contains(text, tc.says) || client.CallCount("ImportServices") != 0 {
				t.Errorf("check %s → %s = %s after %d imports, want a refusal saying %q before any", tc.source, tc.target, text, client.CallCount("ImportServices"), tc.says)
			}
		})
	}
}

func mustServices(t *testing.T, client platform.Client) []platform.ServiceStack {
	t.Helper()
	services, err := client.ListServicesDirect(t.Context(), "proj-1")
	if err != nil {
		t.Fatal(err)
	}
	return services
}

// witness: internal/tools/deploy_rollback.go | services, err := ops.ListProjectServicesDirect(ctx, client, projectID) → services, err := ops.ListProjectServices(ctx, client, projectID)
func TestMateDeploy_MDRollbackDirect_ARollbackReadsTheServiceDirectly(t *testing.T) {
	t.Parallel()
	// The search does not list appstage yet; the direct listing does.
	client := platform.NewMock().
		WithProject(&platform.Project{ID: "proj-1", Name: "p"}).
		WithServicesDirect([]platform.ServiceStack{{ID: "s1", Name: "appstage", Status: platform.ReadServiceStatus("ACTIVE")}}).
		WithServiceAppVersions("s1", []platform.AppVersionEvent{
			{ID: "av-new", ServiceStackID: "s1", Status: "ACTIVE", Sequence: 2},
			{ID: "av-old", ServiceStackID: "s1", Status: platform.BuildStatusBackup, Sequence: 1},
		}).
		WithRedeployAppVersionProcess(&platform.Process{ID: "proc-1", Status: platform.ProcessStatusPending, ActionName: "stack.deploy.backup"}).
		WithProcess(&platform.Process{ID: "proc-1", Status: platform.ProcessStatusFinished, ActionName: "stack.deploy.backup"})
	rig := leaseDeployRig{stateDir: t.TempDir(), rt: runtime.Info{InContainer: true, ServiceName: "zcp"}}
	result, text := stageCheck(t, rig, client, &leaseSSH{}, map[string]any{"targetService": "appstage", "appVersion": "av-old"})
	if result.IsError || len(client.CapturedRedeployAppVersion) != 1 || client.CapturedRedeployAppVersion[0].AppVersionID != "av-old" {
		t.Fatalf("rollback to av-old = %s with redeploys %+v, want av-old re-activated", text, client.CapturedRedeployAppVersion)
	}
}

// witness: internal/tools/preview_pass.go | return !isLease(d.stateDir, alias) })...) → return false })...)
// witness: internal/ops/stage_check.go | if deleting := platform.ServiceDeleting(svc.Status); deleting { → if deleting := platform.ServiceDeleting(svc.Status); deleting && false {
func TestPreviewPass_MRCheckLeft_APassDeletesAStageCheckWhoseLeaseEnded(t *testing.T) {
	t.Parallel()
	node := platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}
	mock := platform.NewMock().WithProject(&platform.Project{ID: "project"}).
		WithServices([]platform.ServiceStack{
			{ID: "svc-3", Name: "webpool3chk", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: node},
			{ID: "svc-4", Name: "webpool4chk", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: node},
			{ID: "svc-o", Name: "otherchk", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: node},
			{ID: "svc-5", Name: "webpool5chk", Status: platform.ReadServiceStatus("SERVICE_DELETING"), ServiceStackTypeInfo: node},
		}).
		WithServiceEnv("svc-5", []platform.ServiceEnvVar{{Key: "ZCP_STAGE_CHECK", Content: "webpool-5"}}).
		WithServiceEnv("svc-3", []platform.ServiceEnvVar{{Key: "ZCP_STAGE_CHECK", Content: "webpool-3"}}).
		WithServiceEnv("svc-4", []platform.ServiceEnvVar{{Key: "ZCP_STAGE_CHECK", Content: "webpool-4"}}).
		WithDeleteRemovesService(true).
		WithProcess(&platform.Process{ID: "proc-delete-svc-4", Status: platform.ProcessStatusFinished})
	stateDir := t.TempDir()
	writeLeaseFile(t, stateDir) // webpool-3 is held
	app := "app"
	read := hq.HeardMateRead(hq.MateFacts{AppID: &app, Changes: []hq.MateChange{}, PreviewBuilds: []hq.PreviewBuild{}})
	d := devGitDeps{client: mock, stateDir: stateDir, rt: runtime.Info{ProjectID: "project"}}
	lines := previewPass(t.Context(), d, read, map[string]bool{}, map[string]int{}, func() {})
	if names := serviceNames(t, mock); !slices.Equal(names, []string{"webpool3chk", "otherchk", "webpool5chk"}) || mock.CallCount("DeleteService") != 1 {
		t.Errorf("services after the pass %v (lines %q), want webpool-4's check deleted once, the held lease's and the unmarked service kept and the one being deleted passed by", names, lines)
	}
}

// cancelHonoringMock answers a service's env only on a live context, as
// the platform's HTTP client does.
type cancelHonoringMock struct{ *platform.Mock }

func (m cancelHonoringMock) GetServiceEnv(ctx context.Context, serviceID string) ([]platform.ServiceEnvVar, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return m.Mock.GetServiceEnv(ctx, serviceID)
}
