// Tests for: the service listings zerops_deploy, zerops_deploy_batch and
// zerops_manage make. Each is a read the agent waits for:
// the pool and Box checks the dev-pool work added read a service's type from
// one list the call already holds, so a call in a project without a pool
// lists no more than it did before pools existed.
package tools

import (
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
)

// Lists of the project's services each call makes, the envelope of its result
// included.
const (
	wantSelfDeployListings  = 4
	wantCrossDeployListings = 4
	wantBatchListings       = 6
	wantManageListings      = 1
)

// serviceLists counts every list of the project's services, by the search or
// by the direct read.
func serviceLists(mock *platform.Mock) int {
	return mock.CallCount("ListServices") + mock.CallCount("ListServicesDirect")
}

func listingCountServices() []platform.ServiceStack {
	return []platform.ServiceStack{
		{ID: "svc-dev", Name: "appdev", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
		{ID: "svc-stage", Name: "appstage", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
		{ID: "svc-api", Name: "apistage", ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}},
	}
}

func listingCountMock() *platform.Mock {
	return platform.NewMock().
		WithServices(listingCountServices()).
		WithAppVersionEvents([]platform.AppVersionEvent{
			{ID: "av-dev", ServiceStackID: "svc-dev", Status: "ACTIVE", Sequence: 1},
			{ID: "av-stage", ServiceStackID: "svc-stage", Status: "ACTIVE", Sequence: 1},
			{ID: "av-api", ServiceStackID: "svc-api", Status: "ACTIVE", Sequence: 1},
		}).
		WithProcess(&platform.Process{ID: "proc-stop-svc-stage", Status: platform.ProcessStatusFinished}).
		WithProcess(&platform.Process{ID: "proc-restart-svc-stage", Status: platform.ProcessStatusFinished})
}

func TestDeployTool_NoPoolProject_ListsAsBeforePools(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args map[string]any
		want int
	}{
		{name: "self-deploy", args: map[string]any{"targetService": "appdev"}, want: wantSelfDeployListings},
		{name: "cross-deploy", args: map[string]any{"sourceService": "appdev", "targetService": "appstage"}, want: wantCrossDeployListings},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mock := listingCountMock()
			authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterDeploySSH(srv, mock, okHTTP, "proj-1", &stubSSH{output: []byte("ok")}, authInfo, nil, runtime.Info{}, "", testDeployEngine(t), nil, DevsupSource{})

			result := callTool(t, srv, "zerops_deploy", tt.args)
			if result.IsError {
				t.Fatalf("deploy: %s", getTextContent(t, result))
			}
			if n := serviceLists(mock); n > tt.want {
				t.Errorf("service lists = %d, want at most %d", n, tt.want)
			}
		})
	}
}

func TestDeployBatchTool_NoPoolProject_ListsAsBeforePools(t *testing.T) {
	t.Parallel()
	mock := listingCountMock()
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeployBatch(srv, mock, okHTTP, "proj-1", &stubSSH{output: []byte("ok")}, authInfo, nil, runtime.Info{InContainer: true}, "", testDeployEngine(t), nil, DevsupSource{})

	result := callTool(t, srv, "zerops_deploy_batch", map[string]any{
		"targets": []map[string]any{
			{"sourceService": "appdev", "targetService": "appstage", "setup": "prod"},
			{"sourceService": "appdev", "targetService": "apistage", "setup": "prod"},
		},
	})
	if result.IsError {
		t.Fatalf("batch: %s", getTextContent(t, result))
	}
	if n := serviceLists(mock); n > wantBatchListings {
		t.Errorf("service lists = %d, want at most %d", n, wantBatchListings)
	}
}

// witness: internal/ops/manage.go | client.ListServicesDirect(ctx, projectID) → client.ListServices(ctx, projectID)
func TestManageTool_StopRestart_ListsTheServicesOnce(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"stop", "restart"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			mock := listingCountMock()
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			RegisterManage(srv, mock, "proj-1", runtime.Info{})

			result := callTool(t, srv, "zerops_manage", map[string]any{"action": action, "serviceHostname": "appstage"})
			if result.IsError {
				t.Fatalf("%s: %s", action, getTextContent(t, result))
			}
			if n := mock.CallCount("ListServices"); n != 0 {
				t.Errorf("searches = %d: a %s must not wait for Zerops' search", n, action)
			}
			if n := serviceLists(mock); n != wantManageListings {
				t.Errorf("service lists = %d, want %d: the Box check reads the service the %s resolved", n, wantManageListings, action)
			}
		})
	}
}

// TestDeployTool_RedirectedDeploy_ListsNothing: a deploy asks the adoption
// gate first, from zcp's records; it lists the project's services only for
// what needs a service's type — the gate's pool exemption once the gate
// refuses, a source zcp has not adopted, the push itself. So a deploy the
// delivery redirect refuses, in a project with no pool, lists nothing, as
// before pools existed.
func TestDeployTool_RedirectedDeploy_ListsNothing(t *testing.T) {
	t.Parallel()
	for _, local := range []bool{false, true} {
		name := "container"
		if local {
			name = "local"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			seedL1Meta(t, stateDir, "appdev", topology.PlanModeStandard, "appstage", topology.BuildIntegrationWebhook)
			mock := listingCountMock()
			authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			if local {
				RegisterDeployLocal(srv, mock, okHTTP, "proj-1", authInfo, nil, stateDir, testDeployEngine(t), nil)
			} else {
				RegisterDeploySSH(srv, mock, okHTTP, "proj-1", &stubSSH{output: []byte("ok")}, authInfo, nil, runtime.Info{InContainer: true}, stateDir, testDeployEngine(t), nil, DevsupSource{})
			}

			text := getTextContent(t, callTool(t, srv, "zerops_deploy", map[string]any{"targetService": "appdev"}))

			if !strings.Contains(text, "push-delivery-required") {
				t.Fatalf("want the delivery redirect: %s", text)
			}
			if n := serviceLists(mock); n != 0 {
				t.Errorf("service lists = %d, want none before the redirect refused", n)
			}
		})
	}
}
