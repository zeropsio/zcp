// Tests for: the agent's stage check is gone — zerops_deploy takes no
// check, and a pass deletes the services an earlier zcp left for one
// (docs/spec-mate.md §2.8e); a rollback reads its service directly.
package tools

import (
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
)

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

// deployCall calls zerops_deploy with args on client.
func deployCall(t *testing.T, rig leaseDeployRig, client platform.Client, ssh *leaseSSH, args map[string]any) (*mcp.CallToolResult, string) {
	t.Helper()
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, client, okHTTP, "proj-1", ssh, authInfo, nil, rig.rt, rig.stateDir, testDeployEngine(t), nil, DevsupSource{}, withVouchHeld())
	result := callTool(t, srv, "zerops_deploy", args)
	return result, getTextContent(t, result)
}

// witness: internal/tools/flexbool.go | AdditionalProperties: &jsonschema.Schema{Not: &jsonschema.Schema{}}, → AdditionalProperties: nil,
func TestMateDeploy_MDCheckGone_ACheckIsAParameterThatDoesNotExist(t *testing.T) {
	t.Parallel()
	rig := newLeaseDeployRig(t)
	rig.rt = runtime.Info{InContainer: true, MateEnabled: true, ServiceName: "zcp"}
	result, text := deployCall(t, rig, rig.mock, &leaseSSH{}, map[string]any{"sourceService": "webpool-3", "targetService": "appstage", "check": true})
	if !result.IsError || !strings.Contains(text, `unexpected additional properties ["check"]`) {
		t.Fatalf("zerops_deploy check=true answered %q, want a refusal naming the parameter check", text)
	}
	if n := rig.mock.CallCount("ImportServices"); n != 0 {
		t.Errorf("%d imports: a refused call creates nothing", n)
	}
}

// witness: internal/tools/deploy_rollback.go | return ops.ReactivateAppVersion(ctx, client, *svc, appVersionID) → _ = svc; return ops.ReactivateAppVersion(ctx, client, services[0], appVersionID)
func TestMateDeploy_MDRollbackDirect_ARollbackReadsTheServiceDirectly(t *testing.T) {
	t.Parallel()
	client := platform.NewMock().
		WithProject(&platform.Project{ID: "proj-1", Name: "p"}).
		WithServices([]platform.ServiceStack{
			{ID: "s0", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE")},
			{ID: "s1", Name: "appstage", Status: platform.ReadServiceStatus("ACTIVE")},
		}).
		WithServiceAppVersions("s1", []platform.AppVersionEvent{
			{ID: "av-new", ServiceStackID: "s1", Status: platform.AppVersionStatusActive.Status(), Sequence: 2},
			{ID: "av-old", ServiceStackID: "s1", Status: platform.BuildStatusBackup.Status(), Sequence: 1},
		}).
		WithRedeployAppVersionProcess(&platform.Process{ID: "proc-1", Status: platform.ProcessStatusPending, ActionName: "stack.deploy.backup"}).
		WithProcess(&platform.Process{ID: "proc-1", Status: platform.ProcessStatusFinished, ActionName: "stack.deploy.backup"})
	rig := leaseDeployRig{stateDir: t.TempDir(), rt: runtime.Info{InContainer: true, ServiceName: "zcp"}}
	result, text := deployCall(t, rig, client, &leaseSSH{}, map[string]any{"targetService": "appstage", "appVersion": "av-old"})
	if result.IsError || len(client.CapturedRedeployAppVersion) != 1 || client.CapturedRedeployAppVersion[0].AppVersionID != "av-old" {
		t.Fatalf("rollback to av-old = %s with redeploys %+v, want av-old re-activated", text, client.CapturedRedeployAppVersion)
	}
}

// witness: internal/tools/preview_pass.go | lines = append(lines, ops.DeleteStageCheckLeftovers(ctx, d.client, services)...) → lines = append(lines, []string{}...)
// witness: internal/ops/stage_check_leftover.go | if platform.ServiceDeleting(svc.Status) { → if false {
func TestPreviewPass_MRCheckLeft_APassDeletesEveryStageCheckLeftover(t *testing.T) {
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
		WithProcess(&platform.Process{ID: "proc-delete-svc-3", Status: platform.ProcessStatusFinished}).
		WithProcess(&platform.Process{ID: "proc-delete-svc-4", Status: platform.ProcessStatusFinished})
	stateDir := t.TempDir()
	writeLeaseFile(t, stateDir) // webpool-3 is held, and its leftover goes too
	app := "app"
	read := hq.HeardMateRead(hq.MateFacts{AppID: &app, Changes: []hq.MateChange{}, PreviewBuilds: []hq.PreviewBuild{}})
	d := devGitDeps{client: mock, stateDir: stateDir, rt: runtime.Info{ProjectID: "project"}}
	lines, _ := previewPass(t.Context(), d, read, nil, func() {})
	if names := serviceNames(t, mock); !slices.Equal(names, []string{"otherchk", "webpool5chk"}) || mock.CallCount("DeleteService") != 2 {
		t.Errorf("services after the pass %v (lines %q), want both marked leftovers deleted once each, the unmarked service kept and the one being deleted passed by", names, lines)
	}
}
