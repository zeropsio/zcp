package tools

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/platform"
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

// witness: internal/tools/subdomain.go | return svc.Name == part && svc.SubdomainAccess → return svc.Name == part && false
func TestPartClosed_RBClosedReopened_AMainsPreviewSwitchedOnInZeropsIsOpen(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	closedTestPart(t, dir, topology.PublicAccessNone)
	for _, tc := range []struct {
		name     string
		services []platform.ServiceStack
		closed   bool
	}{
		{"off", []platform.ServiceStack{{Name: "apistage"}, {Name: "webstage", SubdomainAccess: true}}, true},
		{"switched on in Zerops", []platform.ServiceStack{{Name: "apistage", SubdomainAccess: true}}, false},
		{"not run yet", nil, true},
	} {
		if closed, err := partClosed(dir, "apistage", tc.services); err != nil || closed != tc.closed {
			t.Errorf("%s: closed %t, %v; want %t", tc.name, closed, err, tc.closed)
		}
	}
}

// switchCalls names the services whose subdomain was switched, in turn.
type switchCalls struct {
	*platform.Mock
	made []string
}

func (c *switchCalls) EnableSubdomainAccess(ctx context.Context, id string) (*platform.Process, error) {
	c.made = append(c.made, "enable "+id)
	return c.Mock.EnableSubdomainAccess(ctx, id)
}

func (c *switchCalls) DisableSubdomainAccess(ctx context.Context, id string) (*platform.Process, error) {
	c.made = append(c.made, "disable "+id)
	return c.Mock.DisableSubdomainAccess(ctx, id)
}

// switchTestTool registers zerops_subdomain in a Mate whose project has the
// services named, public as asked, each at a version: apic7 and webc7 are
// change #7's previews of apistage and webstage.
func switchTestTool(t *testing.T, dir string, public bool, names ...string) (*mcp.Server, *switchCalls) {
	t.Helper()
	mock := platform.NewMock().WithProject(&platform.Project{ID: "project"}).
		WithServiceEnv("apic7", previewTestMark(7, "apistage")).WithServiceEnv("webc7", previewTestMark(7, "webstage"))
	services := make([]platform.ServiceStack, 0, len(names))
	for _, name := range names {
		services = append(services, platform.ServiceStack{ID: name, Name: name, ProjectID: "project", SubdomainAccess: public,
			Status: platform.ReadServiceStatus("ACTIVE"), Ports: []platform.Port{{Port: 3000, Protocol: "tcp", Scheme: "http"}},
			ActiveAppVersion: &platform.ActiveAppVersionDigest{ID: "v-" + name, Created: "2026-12-20T10:00:00Z"}})
		for _, action := range []string{actionEnable, actionDisable} {
			mock.WithProcess(&platform.Process{ID: "proc-subdomain-" + action + "-" + name, Status: platform.ProcessStatusFinished})
		}
	}
	switchTestLedger(t, dir, 7)
	client := &switchCalls{Mock: mock.WithServices(services)}
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterSubdomain(srv, client, okHTTP, "project", dir, linkedTestRuntime(t, placedInAppState))
	return srv, client
}

// switchTestLedger keeps app's change number from before the previews' versions.
func switchTestLedger(t *testing.T, dir string, number int) {
	t.Helper()
	if err := workflow.UpsertHQChange(dir, "app", number, func(c *workflow.HQChange, _ bool) error {
		c.RecordedAt = "2026-12-20T09:00:00Z"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// witness: internal/ops/preview_service.go | if preview.Mark.Part != part || → if preview.Mark.Part == part ||
func TestSubdomainTool_RBClosedFollows_ASwitchReachesTheChangesPreviews(t *testing.T) {
	t.Parallel()
	for _, action := range []string{actionDisable, actionEnable} {
		dir := t.TempDir()
		closedTestPart(t, dir, topology.PublicAccessNone)
		srv, client := switchTestTool(t, dir, action == actionDisable, "apistage", "apic7", "webc7")
		callTool(t, srv, "zerops_subdomain", map[string]any{"serviceHostname": "apistage", "action": action})
		if want := []string{action + " apistage", action + " apic7"}; !slices.Equal(client.made, want) {
			t.Errorf("switched %q, want %q", client.made, want)
		}
	}
}

// witness: internal/tools/subdomain.go | unborn := rt.MateEnabled && err != nil → unborn := false && err != nil
func TestSubdomainTool_RBClosedUnborn_AStageThatComesWithTheMergeIsSwitched(t *testing.T) {
	t.Parallel()
	for action, before := range map[string]topology.PublicAccessIntent{actionEnable: topology.PublicAccessNone, actionDisable: topology.PublicAccessSubdomain} {
		dir := t.TempDir()
		if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{Hostname: "apipool", Mode: topology.PlanModeStandard,
			Stages: []topology.StageRef{{Hostname: "apistage"}}, BootstrapSession: "s", BootstrappedAt: "2026-12-25",
			PublicAccess: map[string]topology.PublicAccessRecord{"apistage": {Intent: before}}}); err != nil {
			t.Fatal(err)
		}
		srv, client := switchTestTool(t, dir, action == actionDisable, "apipool", "apic7")
		result := callTool(t, srv, "zerops_subdomain", map[string]any{"serviceHostname": "apistage", "action": action})
		if want := []string{action + " apic7"}; result.IsError || !slices.Equal(client.made, want) {
			t.Errorf("%s: switched %q, want %q; answer %s", action, client.made, want, getTextContent(t, result))
		}
		meta, err := workflow.FindServiceMeta(dir, "apistage")
		if err != nil {
			t.Fatal(err)
		}
		want := topology.PublicAccessRecord{Intent: topology.PublicAccessSubdomain}
		if action == actionDisable {
			want.Intent = topology.PublicAccessNone
		}
		if got := meta.PublicAccessFor("apistage"); got != want {
			t.Errorf("%s: recorded %+v, want %+v", action, got, want)
		}
		if srv, _ := switchTestTool(t, dir, false, "apipool"); !callTool(t, srv, "zerops_subdomain", map[string]any{"serviceHostname": "nostage", "action": action}).IsError {
			t.Errorf("%s of a service nobody recorded was answered as recorded", action)
		}
	}
}

// witness: internal/tools/subdomain.go | if err != nil || svc == nil || !svc.SubdomainAccess { → if err != nil || svc == nil || svc.SubdomainAccess {
func TestSubdomainTool_RBClosedDevCopy_ACloseNamesTheDevCopyThatStaysPublic(t *testing.T) {
	t.Parallel()
	for _, public := range []bool{true, false} {
		dir := t.TempDir()
		if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{Hostname: "apipool", Mode: topology.PlanModeStandard,
			Stages: []topology.StageRef{{Hostname: "apistage"}}, BootstrapSession: "s", BootstrappedAt: "2026-12-25"}); err != nil {
			t.Fatal(err)
		}
		srv, client := switchTestTool(t, dir, public, "apipool", "apistage")
		text := getTextContent(t, callTool(t, srv, "zerops_subdomain", map[string]any{"serviceHostname": "apistage", "action": actionDisable}))
		if strings.Contains(text, "apipool is still public") != public || slices.Contains(client.made, "disable apipool") {
			t.Errorf("apipool public %t: switched %q, answer %s", public, client.made, text)
		}
	}
}

// closedMeanwhile is a client that has a person close apistage while the
// process named during runs, after which apistage reads on.
type closedMeanwhile struct {
	*switchCalls
	during  string
	closing func()
	closed  bool
}

func (c *closedMeanwhile) GetProcess(ctx context.Context, processID string) (*platform.Process, error) {
	if !c.closed && processID == "proc-subdomain-enable-"+c.during {
		c.closing()
		c.closed = true
	}
	return c.switchCalls.GetProcess(ctx, processID)
}

func (c *closedMeanwhile) GetService(ctx context.Context, serviceID string) (*platform.ServiceStack, error) {
	svc, err := c.switchCalls.GetService(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	read := *svc
	read.SubdomainAccess = c.closed && serviceID == "apistage"
	return &read, nil
}

// witness: internal/tools/subdomain.go | return topology.PublicAccessRecord{Intent: topology.PublicAccessSubdomain} → return rec
// witness: internal/tools/subdomain.go | case unrecorded == nil: → case false:
// witness: internal/tools/subdomain.go | if closed { → if false {
// witness: internal/tools/subdomain.go | err != nil || closed { → err != nil && closed {
func TestSubdomainTool_MRCloseAfter_AnOlderSwitchOnOpensNothing(t *testing.T) {
	t.Parallel()
	for during, want := range map[string][]string{
		"apistage": {"enable apistage", "disable apistage"},
		"apic7":    {"enable apistage", "enable apic7"},
	} {
		dir := t.TempDir()
		closedTestPart(t, dir, topology.PublicAccessNone)
		_, calls := switchTestTool(t, dir, false, "apistage", "apic7", "apic8")
		calls.WithServiceEnv("apic8", previewTestMark(8, "apistage"))
		switchTestLedger(t, dir, 8)
		client := &closedMeanwhile{switchCalls: calls, during: during}
		srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
		RegisterSubdomain(srv, client, okHTTP, "project", dir, linkedTestRuntime(t, placedInAppState))
		client.closing = func() {
			callTool(t, srv, "zerops_subdomain", map[string]any{"serviceHostname": "apistage", "action": actionDisable})
		}
		answer := getTextContent(t, callTool(t, srv, "zerops_subdomain", map[string]any{"serviceHostname": "apistage", "action": actionEnable}))
		meta, err := workflow.FindServiceMeta(dir, "apistage")
		if err != nil {
			t.Fatal(err)
		}
		if got := meta.PublicAccessFor("apistage").Intent; got != topology.PublicAccessNone || !slices.Equal(client.made, want) ||
			strings.Contains(answer, "stays closed") != (during == "apistage") {
			t.Errorf("closed while %s was switched on: recorded %q, switched %q, want none and %q; answer %s", during, got, client.made, want, answer)
		}
	}
}
