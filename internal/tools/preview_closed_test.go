package tools

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// closedTestPart records apistage's public access as intent.
func closedTestPart(t *testing.T, dir string, intent topology.PublicAccessIntent) {
	t.Helper()
	if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{Hostname: "apistage", Mode: topology.PlanModeSimple,
		BootstrapSession: "s", BootstrappedAt: "2026-12-25",
		PublicAccess: map[string]topology.PublicAccessRecord{"apistage": {Intent: intent}}}); err != nil {
		t.Fatal(err)
	}
}

// witness: internal/tools/review_build_run.go | mark, vault, part.binding.http && !closed, → mark, vault, part.binding.http && (closed || !closed),
func TestPreviewImport_RBClosedBorn_AClosedPartsPreviewIsBornClosed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		intent topology.PublicAccessIntent
		public bool
	}{{topology.PublicAccessNone, false}, {topology.PublicAccessSubdomain, true}} {
		d := previewTestDeps(t)
		closedTestPart(t, d.stateDir, tc.intent)
		project := &previewProject{Mock: d.client.(*platform.Mock).WithServices([]platform.ServiceStack{previewTestMain()}).
			WithError("BuildAndDeployAppVersion", errors.New("the build is not this case's"))}
		d.client = project
		report := previewReport{hq: previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
			_, reply := previewAnswerProgress(t, req)
			return reply, nil
		}), buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
		run := previewTestRun(t, d, &report, reviewTestSource{yaml: "zerops: [{setup: api}]"})
		binding := previewTestBinding()
		binding.http = true
		if _, _, err := previewTestPass(t, &run, binding, partUnread); err != nil {
			t.Fatal(err)
		}
		if len(project.imports) != 1 || project.imports[0].EnableSubdomainAccess != tc.public {
			t.Errorf("a part of intent %s: imports %+v, want one, public %t", tc.intent, project.imports, tc.public)
		}
	}
}

// disableCalls names the services whose subdomain was switched off, in turn.
type disableCalls struct {
	*platform.Mock
	off []string
}

func (c *disableCalls) DisableSubdomainAccess(ctx context.Context, id string) (*platform.Process, error) {
	c.off = append(c.off, id)
	return c.Mock.DisableSubdomainAccess(ctx, id)
}

// witness: internal/tools/review_build_run.go | case closed && svc.SubdomainAccess: → case closed && false:
// witness: internal/tools/review_build_run.go | if serves && !closed { → if serves {
// witness: internal/tools/review_build_run.go | case serves && !closed: → case serves:
func TestPreviewProbe_RBClosedBuild_AClosedPartsPreviewHasNoAddress(t *testing.T) {
	t.Parallel()
	for _, open := range []bool{false, true} {
		d := previewTestDeps(t)
		closedTestPart(t, d.stateDir, topology.PublicAccessNone)
		preview := previewTestPreview()
		preview.SubdomainAccess = open
		mock := previewTestServices(d.client.(*platform.Mock), preview).
			WithProject(&platform.Project{ID: d.rt.ProjectID, SubdomainHost: "test.prg1.zerops.app"}).
			WithProcess(&platform.Process{ID: "proc-subdomain-disable-preview", Status: platform.ProcessStatusFinished})
		stage := &previewPublicStage{Mock: mock, service: preview, ports: []platform.Port{{Port: 3000, Scheme: "http"}}}
		d.client = stage
		var probed []string
		d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
			probed = append(probed, req.URL.String())
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})
		report := previewReport{hq: previewTestHQ(t, func(req *http.Request) (*http.Response, error) {
			_, reply := previewAnswerProgress(t, req)
			return reply, nil
		}), buildID: "build-1", last: hq.PreviewBuildProgress{TakeID: "take-1"}}
		run := previewTestRun(t, d, &report, reviewTestSource{yaml: "zerops:\n  - setup: api\n    run:\n      ports:\n        - port: 3000\n          httpSupport: true\n      healthCheck:\n        httpGet:\n          path: /ready\n"})
		run.subdomainHost = "test.prg1.zerops.app"
		binding := previewTestBinding()
		binding.stage.Ports, binding.http = stage.ports, true
		result := hq.PreviewBuildFinish{TakeID: "take-1", Parts: []hq.PreviewBuildPart{{PreviewPart: binding.part}}}
		if err := run.run(t.Context(), []previewBinding{binding}, &result); err != nil {
			t.Fatal(err)
		}
		part, switched := result.Parts[0], 0
		if open {
			switched = 1
		}
		if part.Outcome != previewOK || part.Address != "" || !slices.Equal(probed, []string{"http://apic7:3000/ready"}) ||
			stage.service.SubdomainAccess != open || mock.CallCounts["DisableSubdomainAccess"] != switched {
			t.Errorf("open before %t: part %+v, probed %q, switched off %d times; want it passed over the private name, no address, %d", open, part, probed, mock.CallCounts["DisableSubdomainAccess"], switched)
		}
	}
}

// witness: internal/tools/subdomain.go | if preview.Mark.Part != part || → if preview.Mark.Part == part ||
func TestSubdomainTool_RBClosedFollows_ACloseReachesTheChangesPreviews(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	closedTestPart(t, dir, topology.PublicAccessSubdomain)
	service := func(name string) platform.ServiceStack {
		return platform.ServiceStack{ID: name, Name: name, ProjectID: "project", SubdomainAccess: true, Status: platform.ReadServiceStatus("ACTIVE"),
			Ports: []platform.Port{{Port: 3000, Protocol: "tcp"}}}
	}
	mock := platform.NewMock().WithProject(&platform.Project{ID: "project"}).
		WithServices([]platform.ServiceStack{service("apistage"), service("apic7"), service("webc7")}).
		WithServiceEnv("apic7", previewTestMark(7, "apistage")).WithServiceEnv("webc7", previewTestMark(7, "webstage"))
	for _, id := range []string{"apistage", "apic7", "webc7"} {
		mock.WithProcess(&platform.Process{ID: "proc-subdomain-disable-" + id, Status: platform.ProcessStatusFinished})
	}
	client := &disableCalls{Mock: mock}
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterSubdomain(srv, client, okHTTP, "project", dir, runtime.Info{MateEnabled: true})
	callTool(t, srv, "zerops_subdomain", map[string]any{"serviceHostname": "apistage", "action": "disable"})
	if want := []string{"apistage", "apic7"}; !slices.Equal(client.off, want) {
		t.Errorf("switched off %q, want %q", client.off, want)
	}
}
