package tools

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// keptProject is a Mate's project: appc1 is change #12's preview of
// appstage, doc1 has a preview's name and a ZCP_PREVIEW that does not decode,
// appdev/appstage are a pair and db a database; extra are listed after them.
func keptProject(extra ...platform.ServiceStack) *platform.Mock {
	mark := topology.PreviewMark{Number: 12, Part: "appstage", Role: topology.PreviewChanged}.Encode()
	node := platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}
	return platform.NewMock().
		WithProject(&platform.Project{ID: "proj-1", Name: "mate"}).
		WithServices(append([]platform.ServiceStack{
			{ID: "svc-preview", Name: "appc1", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: node},
			{ID: "svc-doc", Name: "doc1", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: node},
			{ID: "svc-dev", Name: "appdev", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: node},
			{ID: "svc-stage", Name: "appstage", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: node},
			{ID: "svc-db", Name: "db", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "postgresql@16"}},
		}, extra...)).
		WithServiceEnv("svc-preview", []platform.ServiceEnvVar{{Key: topology.PreviewMarkKey, Content: mark}}).
		WithServiceEnv("svc-doc", []platform.ServiceEnvVar{{Key: topology.PreviewMarkKey, Content: `{"repo":"web"}`}}).
		WithProcess(&platform.Process{ID: "proc", Status: platform.ProcessStatusFinished})
}

// keptStateDir records the pair appdev → appstage and a lease of webpool.
func keptStateDir(t *testing.T) string {
	t.Helper()
	stateDir := filepath.Join(t.TempDir(), ".zcp", "state")
	if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{
		Hostname: "appdev", Mode: topology.PlanModeStandard,
		Stages: []topology.StageRef{{Hostname: "appstage"}}, BootstrapSession: "s", BootstrappedAt: "2026-12-09T00:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}
	writeLeaseFile(t, stateDir)
	return stateDir
}

// keptWireCode is the code of a tool's error result, "" for a success.
func keptWireCode(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	if !result.IsError {
		return ""
	}
	var wire ErrorWire
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &wire); err != nil {
		t.Fatalf("decode error wire: %v", err)
	}
	return wire.Code
}

// witness: internal/tools/envelope_wire.go | options = append(options, workflow.WithLeaseHQ(mateChangesRead(rt)), workflow.WithPreviewNames(previewNames(client))) → options = append(options, workflow.WithLeaseHQ(mateChangesRead(rt)))
// witness: internal/workflow/compute_envelope.go | return marked[svc.Name] }) → return !marked[svc.Name] })
// witness: internal/tools/envelope_wire.go | return nil, fmt.Errorf("read previews: %w", err) → return ops.PreviewHostnames(previews), nil
// witness: internal/tools/workflow.go | return passPreviews(ctx, client, rt.MateEnabled, services) → return services, nil
// witness: internal/tools/standup.go | if services, err = passPreviews(ctx, d.batch.client, d.batch.rtInfo.MateEnabled, services); err != nil { → if err != nil {
// witness: internal/tools/hq_recipe_inputs.go | return marked[svc.Hostname] }) → return !marked[svc.Hostname] })
// witness: internal/tools/preview_kept.go | if !mate { → if mate {
func TestMateRuns_MRPassedBy_ReadersPassAPreviewBy(t *testing.T) {
	t.Parallel()
	mate := runtime.Info{InContainer: true, MateEnabled: true, ServiceName: "zcp", ProjectID: "proj-1"}
	readers := map[string]func(t *testing.T, client *platform.Mock, rt runtime.Info) ([]string, error){
		"envelope": func(t *testing.T, client *platform.Mock, rt runtime.Info) ([]string, error) {
			t.Helper()
			stateDir := t.TempDir()
			env, err := workflow.ComputeEnvelope(t.Context(), client, stateDir, "proj-1", rt, time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC),
				leaseEnvelopeOptions(client, "proj-1", stateDir, rt, time.Second)...)
			names := make([]string, 0, len(env.Services))
			for _, svc := range env.Services {
				names = append(names, svc.Hostname)
			}
			return names, err
		},
		"bootstrap discovery": func(t *testing.T, client *platform.Mock, rt runtime.Info) ([]string, error) {
			t.Helper()
			services, err := listExistingServices(t.Context(), client, "proj-1", rt)
			names := make([]string, 0, len(services))
			for _, svc := range services {
				names = append(names, svc.Name)
			}
			return names, err
		},
		"stand-up": func(t *testing.T, client *platform.Mock, rt runtime.Info) ([]string, error) {
			t.Helper()
			live, err := standupDeps{batch: batchDeployer{client: client, projectID: "proj-1", rtInfo: rt}}.liveServices(t.Context())
			names := make([]string, 0, len(live))
			for name := range live {
				names = append(names, name)
			}
			return names, err
		},
		"recipe pass": func(t *testing.T, client *platform.Mock, _ runtime.Info) ([]string, error) {
			t.Helper()
			discovered, err := discoverWithoutPreviews(t.Context(), client, "proj-1")
			var names []string
			if discovered != nil {
				for _, svc := range discovered.Services {
					names = append(names, svc.Hostname)
				}
			}
			return names, err
		},
	}
	for _, tc := range []struct {
		name, reader string
		rt           runtime.Info
		unread       bool
		want         []string
		wantErr      bool
	}{
		{name: "a Mate's envelope", reader: "envelope", rt: mate, want: []string{"appdev", "appstage", "db", "doc1"}},
		{name: "an envelope outside a Mate", reader: "envelope", rt: runtime.Info{InContainer: true, ServiceName: "zcp"}, want: []string{"appc1", "appdev", "appstage", "db", "doc1"}},
		{name: "a Mate's envelope with a mark unread", reader: "envelope", rt: mate, unread: true, wantErr: true},
		{name: "a Mate's bootstrap discovery", reader: "bootstrap discovery", rt: mate, want: []string{"appdev", "appstage", "db", "doc1"}},
		{name: "bootstrap discovery outside a Mate", reader: "bootstrap discovery", rt: runtime.Info{InContainer: true}, want: []string{"appc1", "appdev", "appstage", "db", "doc1"}},
		{name: "a Mate's stand-up", reader: "stand-up", rt: mate, want: []string{"appdev", "appstage", "db", "doc1"}},
		{name: "a Mate's recipe pass", reader: "recipe pass", rt: mate, want: []string{"appdev", "appstage", "db", "doc1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := keptProject()
			if tc.unread {
				client.WithError("GetServiceEnv", platform.NewPlatformError(platform.ErrNetworkError, "connection reset", ""))
			}
			got, err := readers[tc.reader](t, client, tc.rt)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("read = %v, want the unread mark's error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("services = %v, want %v", got, tc.want)
			}
		})
	}
}

// witness: internal/tools/preview_kept.go | if len(previews) > 0 { → if len(previews) > 1 {
// witness: internal/tools/preview_kept.go | failed = &copied → _ = copied
// witness: internal/tools/manage.go | if err := refuseKeptService(ctx, client, projectID, "", rt.MateEnabled, input.ServiceHostname, ""); err != nil { → if err := refuseKeptService(ctx, client, projectID, "", rt.MateEnabled, input.ServiceHostname, ""); err == nil {
// witness: internal/tools/scale.go | if err := refuseKeptService(ctx, client, projectID, "", rt.MateEnabled, input.ServiceHostname, ""); err != nil { → if err := refuseKeptService(ctx, client, projectID, "", rt.MateEnabled, input.ServiceHostname, ""); err == nil {
// witness: internal/tools/subdomain.go | if err := refuseKeptService(ctx, client, projectID, stateDir, rt.MateEnabled, input.ServiceHostname, ""); err != nil { → if err := refuseKeptService(ctx, client, projectID, stateDir, rt.MateEnabled, input.ServiceHostname, ""); err == nil {
// witness: internal/tools/delete.go | if err := refuseKeptService(ctx, client, projectID, stateDir, rtInfo.MateEnabled, input.ServiceHostname, ""); err != nil { → if err := refuseKeptService(ctx, client, projectID, stateDir, rtInfo.MateEnabled, input.ServiceHostname, ""); err == nil {
// witness: internal/tools/env.go | return input, refuseKeptService(ctx, client, projectID, "", inMate, input.ServiceHostname, "") → return input, refuseKeptService(ctx, client, projectID, "", false, input.ServiceHostname, "")
func TestMateRuns_MRKeptWrite_RefusedBeforeActing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, host string
		mate       bool
		unread     bool
		wantCode   string
		wantClass  platform.ErrorClass
	}{
		{name: "a change's preview", host: "appc1", mate: true, wantCode: platform.ErrInvalidUsage},
		{name: "a preview's name without a mark that decodes", host: "doc1", mate: true},
		{name: "a change's preview outside a Mate", host: "appc1"},
		{name: "a mark that cannot be read", host: "appc1", mate: true, unread: true, wantCode: platform.ErrNetworkError, wantClass: platform.ClassUnreachable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := keptProject()
			if tc.unread {
				client.WithError("GetServiceEnv", platform.NewPlatformError(platform.ErrNetworkError, "connection reset", ""))
			}
			err := refuseKeptService(t.Context(), client, "proj-1", t.TempDir(), tc.mate, tc.host, "")
			var pe *platform.PlatformError
			switch {
			case tc.wantCode == "" && err != nil:
				t.Fatalf("refusal = %v, want the write to go on", err)
			case tc.wantCode != "" && (!errors.As(err, &pe) || pe.Code != tc.wantCode || platform.ClassOf(err) != tc.wantClass):
				t.Fatalf("refusal = %#v, want code %s class %q", err, tc.wantCode, tc.wantClass)
			}
		})
	}

	mate := runtime.Info{InContainer: true, MateEnabled: true, ServiceName: "zcp"}
	for _, tc := range []struct {
		name, tool string
		args       map[string]any
		register   func(srv *mcp.Server, client *platform.Mock)
		wantCode   string
	}{
		{name: "stop", tool: "zerops_manage", args: map[string]any{"action": "stop", "serviceHostname": "appc1"},
			register: func(srv *mcp.Server, client *platform.Mock) { RegisterManage(srv, client, "proj-1", mate) }, wantCode: platform.ErrInvalidUsage},
		{name: "scale", tool: "zerops_scale", args: map[string]any{"serviceHostname": "appc1", "maxRam": 2},
			register: func(srv *mcp.Server, client *platform.Mock) { RegisterScale(srv, client, "proj-1", mate, nil) }, wantCode: platform.ErrInvalidUsage},
		{name: "subdomain", tool: "zerops_subdomain", args: map[string]any{"serviceHostname": "appc1", "action": "disable"},
			register: func(srv *mcp.Server, client *platform.Mock) {
				RegisterSubdomain(srv, client, okHTTP, "proj-1", "", mate)
			}, wantCode: platform.ErrInvalidUsage},
		{name: "delete", tool: "zerops_delete", args: map[string]any{"serviceHostname": "appc1", "consent": "appc1"},
			register: func(srv *mcp.Server, client *platform.Mock) { RegisterDelete(srv, client, "proj-1", "", nil, mate) }, wantCode: platform.ErrInvalidUsage},
		{name: "its vault", tool: "zerops_env", args: map[string]any{"action": "set", "serviceHostname": "appc1", "variables": []string{"A=1"}, "skipRestart": true},
			register: func(srv *mcp.Server, client *platform.Mock) { RegisterEnv(srv, client, "proj-1", "zcp", WithAskCard()) }, wantCode: platform.ErrInvalidUsage},
		{name: "the Shared vault", tool: "zerops_env", args: map[string]any{"action": "set", "project": true, "serviceHostname": "appc1", "variables": []string{"A=1"}, "skipRestart": true},
			register: func(srv *mcp.Server, client *platform.Mock) { RegisterEnv(srv, client, "proj-1", "zcp", WithAskCard()) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := keptProject()
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			tc.register(srv, client)
			if got := keptWireCode(t, callTool(t, srv, tc.tool, tc.args)); got != tc.wantCode {
				t.Errorf("%s on appc1 = code %q, want %q", tc.tool, got, tc.wantCode)
			}
		})
	}
}

// witness: internal/tools/preview_kept.go | if _, stage := meta.StageFor(hostname); stage { → if _, stage := meta.StageFor(hostname); !stage {
// witness: internal/tools/preview_kept.go | if !topology.IsPoolOrSandboxType(typ) && !topology.IsManagedService(typ) { → if topology.IsPoolOrSandboxType(typ) && !topology.IsManagedService(typ) {
// witness: internal/tools/deploy_ssh.go | if err := refuseKeptService(ctx, d.client, d.projectID, d.stateDir, d.rt.MateEnabled, input.TargetService, cmp.Or(input.SourceService, input.TargetService)); err != nil { → if err := refuseKeptService(ctx, d.client, d.projectID, d.stateDir, d.rt.MateEnabled, input.TargetService, cmp.Or(input.SourceService, input.TargetService)); err == nil {
// witness: internal/tools/deploy_batch.go | if err := refuseKeptService(ctx, client, projectID, stateDir, rtInfo.MateEnabled, t.TargetService, cmp.Or(t.SourceService, t.TargetService)); err != nil { → if err := refuseKeptService(ctx, client, projectID, stateDir, rtInfo.MateEnabled, t.TargetService, cmp.Or(t.SourceService, t.TargetService)); err == nil {
func TestMateDeploy_MDKeptTarget_StageAndPreviewRefused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, source, target string
		mate, refused        bool
	}{
		{name: "a recorded stage from its dev half", source: "appdev", target: "appstage", mate: true, refused: true},
		{name: "a recorded stage self-deployed", source: "appstage", target: "appstage", mate: true, refused: true},
		{name: "a runtime recorded as dev, from a lease", source: "webpool-3", target: "appdev", mate: true, refused: true},
		{name: "a change's preview", source: "appdev", target: "appc1", mate: true, refused: true},
		{name: "a lease's pool", source: "webpool-3", target: "webpool", mate: true},
		{name: "a dev half from itself", source: "appdev", target: "appdev", mate: true},
		{name: "a recorded stage outside a Mate", source: "appdev", target: "appstage"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := keptProject(platform.ServiceStack{ID: "svc-pool", Name: "webpool", Status: platform.ReadServiceStatus("ACTIVE"),
				ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "swarm@1"}})
			err := refuseKeptService(t.Context(), client, "proj-1", keptStateDir(t), tc.mate, tc.target, tc.source)
			if (err != nil) != tc.refused {
				t.Fatalf("deploy %s → %s refusal = %v, want refused %v", tc.source, tc.target, err, tc.refused)
			}
		})
	}

	mate := runtime.Info{InContainer: true, MateEnabled: true, ServiceName: "zcp"}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{tool: "zerops_deploy", args: map[string]any{"sourceService": "appdev", "targetService": "appstage"}},
		{tool: "zerops_deploy_batch", args: map[string]any{"targets": []map[string]any{{"sourceService": "appdev", "targetService": "appstage"}}}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			t.Parallel()
			client, stateDir := keptProject(), keptStateDir(t)
			ssh := &leaseSSH{}
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterDeploySSH(srv, client, okHTTP, "proj-1", ssh, authInfo, nil, mate, stateDir, testDeployEngine(t), nil, DevsupSource{}, withVouchHeld())
			RegisterDeployBatch(srv, client, okHTTP, "proj-1", ssh, authInfo, nil, mate, stateDir, testDeployEngine(t), nil, DevsupSource{}, withVouchHeld())
			if got := keptWireCode(t, callTool(t, srv, tc.tool, tc.args)); got != platform.ErrInvalidUsage || len(ssh.hosts()) != 0 {
				t.Errorf("%s to a Mate's stage = code %q after ssh to %v, want %s before any", tc.tool, got, ssh.hosts(), platform.ErrInvalidUsage)
			}
		})
	}
}
