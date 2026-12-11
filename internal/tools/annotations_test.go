// Tests for: tool annotations — verify all tools have correct metadata.
package tools_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq/hqtest"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/knowledge"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/server"
	"github.com/zeropsio/zcp/internal/tools"
)

// browserAnnotationStub satisfies ops.browserRunner via the exported
// override so the annotations test can register zerops_browser without
// requiring agent-browser installed locally.
type browserAnnotationStub struct{}

func (browserAnnotationStub) LookPath() (string, error) { return "/fake/agent-browser", nil }
func (browserAnnotationStub) Run(_ context.Context, _ string, _ time.Duration, _ []bool) (string, string, bool, error) {
	return "", "", false, nil
}
func (browserAnnotationStub) Acquire(_ context.Context, _ string) (func(bool) (string, error), bool, string, error) {
	return func(bool) (string, error) { return "", nil }, false, "", nil
}

// nopMounter satisfies ops.Mounter for annotation tests (never called).
type nopMounter struct{}

var _ ops.Mounter = (*nopMounter)(nil)

func (*nopMounter) CheckMount(_ context.Context, _ string) (platform.MountState, error) {
	return platform.MountStateNotMounted, nil
}
func (*nopMounter) Mount(_ context.Context, _, _ string) error           { return nil }
func (*nopMounter) Unmount(_ context.Context, _, _ string) error         { return nil }
func (*nopMounter) ForceUnmount(_ context.Context, _, _ string) error    { return nil }
func (*nopMounter) IsWritable(_ context.Context, _ string) (bool, error) { return false, nil }
func (*nopMounter) ListMountDirs(_ context.Context, _ string) ([]string, error) {
	return nil, nil
}
func (*nopMounter) HasUnit(_ context.Context, _ string) (bool, error) { return false, nil }
func (*nopMounter) CleanupUnit(_ context.Context, _ string) error     { return nil }

// nopSSH satisfies ops.SSHDeployer for annotation tests (never called).
type nopSSH struct{}

func (*nopSSH) ExecSSH(_ context.Context, _, _ string) ([]byte, error) { return nil, nil }

func (*nopSSH) ExecSSHStdin(context.Context, string, string, []byte) ([]byte, error) { return nil, nil }
func (*nopSSH) ExecSSHBackground(_ context.Context, _, _ string, _ time.Duration) ([]byte, error) {
	return nil, nil
}

// witness: internal/tools/lease.go | Title:           "Prepare a draft" → Title:           "Lease a pool container"
func TestAnnotations_ANTable_AllToolsHaveTitleAndAnnotations(t *testing.T) {
	t.Parallel()

	// The server outside a container starts nothing that runs a process
	// (a container's start retires the dev-server keeper through systemctl),
	// and zerops_lease, offered in a container only, is registered alone.
	toolMap := listAllTools(t, runtime.Info{})
	toolMap["zerops_lease"] = leaseTool(t)

	tests := []struct {
		name        string
		title       string
		readOnly    bool
		idempotent  bool
		destructive *bool
		openWorld   *bool
	}{
		// Read-only tools
		{name: "zerops_workflow", title: "Workflow orchestration", openWorld: boolPtr(false)},
		{name: "zerops_discover", title: "Discover project and services", readOnly: true, idempotent: true},
		{name: "zerops_knowledge", title: "Zerops knowledge access", readOnly: true, idempotent: true},
		{name: "zerops_logs", title: "Fetch service logs", readOnly: true, idempotent: true},
		{name: "zerops_events", title: "Fetch project activity timeline", readOnly: true, idempotent: true},
		{name: "zerops_verify", title: "Verify service health", readOnly: true, idempotent: true},
		{name: "zerops_export", title: "Export project/service configuration", readOnly: true, idempotent: true},

		// Mutating tools
		{name: "zerops_process", title: "Wait for, check, or cancel async process", idempotent: true, destructive: boolPtr(false)},
		{name: "zerops_manage", title: "Manage service lifecycle", idempotent: true, destructive: boolPtr(false)},
		{name: "zerops_scale", title: "Scale a service", idempotent: true, destructive: boolPtr(false)},
		{name: "zerops_delete", title: "Delete a service", destructive: boolPtr(true)},
		{name: "zerops_subdomain", title: "Enable or disable subdomain", idempotent: true, destructive: boolPtr(false)},
		{name: "zerops_deploy", title: "Deploy code to a service", destructive: boolPtr(true)},
		{name: "zerops_env", title: "Manage environment variables", destructive: boolPtr(true)},
		{name: "zerops_import", title: "Import services from YAML", destructive: boolPtr(true)},
		{name: "zerops_mount", title: "Mount/unmount service filesystems", idempotent: true, destructive: boolPtr(false)},
		{name: "zerops_dev_server", title: "Manage dev server lifecycle", idempotent: true, destructive: boolPtr(false)},
		{name: "zerops_deploy_batch", title: "Deploy batch — parallel deploys", destructive: boolPtr(true)},
		{name: "zerops_lease", title: "Prepare a draft", destructive: boolPtr(true)},
		{name: "zerops_box", title: "Set up a Zerops Box", idempotent: true, destructive: boolPtr(false)},

		// Knowledge / workflow-adjacent
		{name: "zerops_preprocess", title: "Expand Zerops preprocessor expressions", readOnly: true},
		{name: "zerops_record_fact", title: "Record deploy-time fact"},
		{name: "zerops_workspace_manifest", title: "Workspace manifest (read/update)"},
	}

	// Completeness: every registered tool must have a table entry (so a new
	// tool can't ship with nil annotations or wrong hints unnoticed). The
	// table name "AllTools" is now enforced, not aspirational.
	// zerops_browser is exempt — it is container-only (absent from
	// listAllTools under a bare runtime.Info{}) and covered by the dedicated
	// TestAnnotations_BrowserTool. The authoring tools are exempt — they
	// register only under ZCP_AUTHORING=1 (this test is t.Parallel, so it
	// cannot pin the env) and are covered by the dedicated non-parallel
	// TestAnnotations_AuthoringTools.
	tabled := make(map[string]bool, len(tests))
	for _, tt := range tests {
		tabled[tt.name] = true
	}
	exempt := map[string]bool{
		"zerops_browser": true, // container-only, TestAnnotations_BrowserTool
		"zerops_recipe":  true, // ZCP_AUTHORING-gated, TestAnnotations_AuthoringTools
	}
	for name := range toolMap {
		if exempt[name] {
			continue
		}
		if !tabled[name] {
			t.Errorf("registered tool %q has no annotations table entry — add one (this is how wrong destructive/read-only hints ship unnoticed)", name)
		}
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tool, ok := toolMap[tt.name]
			if !ok {
				t.Fatalf("tool %s not found", tt.name)
			}

			// All tools must have non-empty description.
			if tool.Description == "" {
				t.Errorf("tool %s has empty description", tt.name)
			}

			if tool.Annotations == nil {
				t.Fatalf("tool %s has nil annotations", tt.name)
			}

			ann := tool.Annotations

			if ann.Title != tt.title {
				t.Errorf("tool %s: Title = %q, want %q", tt.name, ann.Title, tt.title)
			}
			if ann.ReadOnlyHint != tt.readOnly {
				t.Errorf("tool %s: ReadOnlyHint = %v, want %v", tt.name, ann.ReadOnlyHint, tt.readOnly)
			}
			if ann.IdempotentHint != tt.idempotent {
				t.Errorf("tool %s: IdempotentHint = %v, want %v", tt.name, ann.IdempotentHint, tt.idempotent)
			}
			if !equalBoolPtr(ann.DestructiveHint, tt.destructive) {
				t.Errorf("tool %s: DestructiveHint = %v, want %v", tt.name, ptrStr(ann.DestructiveHint), ptrStr(tt.destructive))
			}
			if !equalBoolPtr(ann.OpenWorldHint, tt.openWorld) {
				t.Errorf("tool %s: OpenWorldHint = %v, want %v", tt.name, ptrStr(ann.OpenWorldHint), ptrStr(tt.openWorld))
			}
		})
	}
}

// leaseTool lists zerops_lease as RegisterLease alone declares it.
func leaseTool(t *testing.T) *mcp.Tool {
	t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{Name: "lease", Version: "0.1"}, nil)
	client := platform.NewMock().WithProject(&platform.Project{ID: "p1", Name: "test"})
	tools.RegisterLease(srv, client, nil, "p1", t.TempDir(), nil, &nopMounter{}, &nopSSH{}, runtime.Info{InContainer: true})

	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0.1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	result, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	for _, tool := range result.Tools {
		if tool.Name == "zerops_lease" {
			return tool
		}
	}
	t.Fatal("RegisterLease declared no zerops_lease")
	return nil
}

func boolPtr(b bool) *bool { return &b }

func equalBoolPtr(a, b *bool) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func ptrStr(p *bool) string {
	if p == nil {
		return "<nil>"
	}
	if *p {
		return "true"
	}
	return "false"
}

func TestAnnotations_DescriptionWordCount(t *testing.T) {
	t.Parallel()

	toolMap := listAllTools(t, runtime.Info{})

	const maxWords = 60

	// Phase 6.2: cap applies to every registered tool, with explicit
	// debt tracking instead of silent grandfathering. The pre-Phase-6.2
	// allowlist excluded six tools "because they were not part of the
	// trim plan" — opaque exemption that let descriptions grow without
	// review. The new shape inverts it: every tool is checked, and
	// each known oversize is named in `untrimmedTools` with its
	// current word count and the reason its trim is non-trivial. Each
	// entry is technical debt; trim the description AND remove the
	// exemption in the same PR. Do NOT add new entries — descriptions
	// for new tools must fit the cap from day one.
	untrimmedTools := map[string]string{
		"zerops_workflow":           "~210 words — orchestration tool spans five workflows + three deploy-axis actions + multi-language trigger phrases for natural-language routing of launch-production (Czech + English); trim path is to move per-workflow blurbs + trigger-phrase tables into an atom-corpus discoverability surface so the description holds just the tool's contract",
		"zerops_dev_server":         "173 words — explains the historical hand-rolled pattern this tool replaces + the reason-code taxonomy; substantial rewrite needed to keep load-bearing parts under 60",
		"zerops_deploy_batch":       "94 words — the parallelism contract, failure semantics and when to batch; trim by moving the STDIO-penalty history to the spec",
		"zerops_record_fact":        "81 words — explains workflow integration semantics; trim by moving workflow context to atom corpus",
		"zerops_preprocess":         "88 words — explains motivation + invariants; trim by referencing spec instead of restating",
		"zerops_workspace_manifest": "66 words — borderline; one-pass copy edit",
	}

	for name, tool := range toolMap {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, exempt := untrimmedTools[name]; exempt {
				t.Skipf("tool %s: documented untrimmed debt — see untrimmedTools map", name)
			}
			words := strings.Fields(tool.Description)
			if len(words) > maxWords {
				t.Errorf("tool %s: description has %d words (max %d). "+
					"Either trim the description, OR add an entry to `untrimmedTools` "+
					"with a one-line rationale (then file a follow-up issue to actually trim it).\n%s",
					name, len(words), maxWords, tool.Description)
			}
		})
	}
}

func TestAnnotations_DescriptionKeywords(t *testing.T) {
	t.Parallel()

	toolMap := listAllTools(t, runtime.Info{InContainer: true})

	tests := []struct {
		name     string
		keywords []string
	}{
		{name: "zerops_discover", keywords: []string{"env var", "includeEnvs", "includeEnvValues"}},
		{name: "zerops_deploy", keywords: []string{"SSH", "zerops.yaml", "deployFiles"}},
		{name: "zerops_import", keywords: []string{"workflow", "YAML"}},
		// A Zerops Box inverts the env-change rule: reload keeps its sandboxes,
		// restart and stop kill them (spec-workflows.md §8 PS-8).
		{name: "zerops_manage", keywords: []string{"reload", "restart", "Zerops Box", "sandboxes"}},
		{name: "zerops_env", keywords: []string{"set", "delete", "restart"}},
		{name: "zerops_subdomain", keywords: []string{"enable", "disable", "subdomain"}},
		{name: "zerops_knowledge", keywords: []string{"briefing", "scope", "query", "recipe"}},
		{name: "zerops_verify", keywords: []string{"health", "pass", "fail", "info"}},
		{name: "zerops_process", keywords: []string{"wait", "cancel", "status"}},
		{name: "zerops_export", keywords: []string{"export", "yaml", "service"}},
		{name: "zerops_box", keywords: []string{"setup", "status", "base", "domain", "zerops_import"}},
		// E2E F15: an agent asked to carry a scale into the group recipe read
		// group-recipe as tiers-only and called the change blocked.
		{name: "zerops_workflow", keywords: []string{`action="group-recipe" scaling=`, `action="mac-pair"`}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tool, ok := toolMap[tt.name]
			if !ok {
				t.Fatalf("tool %s not found", tt.name)
			}
			desc := strings.ToLower(tool.Description)
			for _, kw := range tt.keywords {
				if !strings.Contains(desc, strings.ToLower(kw)) {
					t.Errorf("tool %s: description missing keyword %q:\n%s",
						tt.name, kw, tool.Description)
				}
			}
		})
	}
}

// listAllTools creates a test MCP server for the given runtime.Info and
// returns all registered tools by name. The authoring gate is driven by
// rt.Authoring (single owner — runtime.Detect), so callers select gate
// state via runtime.Info{Authoring: ...}, not env.
func listAllTools(t *testing.T, rt runtime.Info) map[string]*mcp.Tool {
	t.Helper()

	mock := platform.NewMock().
		WithProject(&platform.Project{ID: "p1", Name: "test"}).
		WithServices(nil)
	authInfo := &auth.Info{ProjectID: "p1", Key: func() string { return "test" }, APIHost: "localhost"}
	store, err := knowledge.GetEmbeddedStore()
	if err != nil {
		t.Fatalf("knowledge store: %v", err)
	}
	logFetcher := platform.NewMockLogFetcher()

	srv := server.New(context.Background(), mock, authInfo, store, logFetcher, &nopSSH{}, &nopMounter{}, rt, nil)
	t.Cleanup(srv.Stop) // what New starts in a Mate runs past the test otherwise

	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()

	_, err = srv.MCPServer().Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	session, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { session.Close() })

	result, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}

	toolMap := make(map[string]*mcp.Tool)
	for _, tool := range result.Tools {
		toolMap[tool.Name] = tool
	}
	return toolMap
}

// TestAnnotations_BrowserTool locks the metadata for the container-only
// zerops_browser tool. The tool is gated on InContainer + PATH, so the
// default annotations test (which runs with runtime.Info{}) can never
// see it. This dedicated test brings up a server with InContainer=true
// and a stub runner, then asserts the same title/hint invariants the
// general test enforces for every other tool.
func TestAnnotations_BrowserTool(t *testing.T) {
	// Not parallel: overrides ops.browserRun global. Sequential blocks
	// run before the parallel group in this file.
	restore := ops.OverrideBrowserRunnerForTest(browserAnnotationStub{})
	defer restore()

	mock := platform.NewMock().
		WithProject(&platform.Project{ID: "p1", Name: "test"}).
		WithServices(nil)
	authInfo := &auth.Info{ProjectID: "p1", Key: func() string { return "test" }, APIHost: "localhost"}
	store, err := knowledge.GetEmbeddedStore()
	if err != nil {
		t.Fatalf("knowledge store: %v", err)
	}
	logFetcher := platform.NewMockLogFetcher()

	srv := server.New(context.Background(), mock, authInfo, store, logFetcher, &nopSSH{}, &nopMounter{},
		runtime.Info{InContainer: true, ServiceID: "s1"}, nil)

	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	if _, err := srv.MCPServer().Connect(ctx, st, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	session, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { session.Close() })

	result, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}

	var tool *mcp.Tool
	for _, tl := range result.Tools {
		if tl.Name == "zerops_browser" {
			tool = tl
			break
		}
	}
	if tool == nil {
		t.Fatal("zerops_browser should be registered when InContainer=true and agent-browser is on PATH")
	}

	if tool.Description == "" {
		t.Error("zerops_browser has empty description")
	}
	if tool.Annotations == nil {
		t.Fatal("zerops_browser has nil annotations")
	}
	ann := tool.Annotations
	if ann.Title != "Drive browser via agent-browser" {
		t.Errorf("Title = %q, want %q", ann.Title, "Drive browser via agent-browser")
	}
	if ann.ReadOnlyHint {
		t.Error("browser tool should not be marked ReadOnlyHint (it mutates Chrome state)")
	}
	if ann.IdempotentHint {
		t.Error("browser tool should not be marked IdempotentHint (walks mutate page state)")
	}
	if ann.DestructiveHint == nil || *ann.DestructiveHint {
		t.Errorf("DestructiveHint must be false (tool only drives browser, does not touch Zerops resources), got %v", ann.DestructiveHint)
	}
	if ann.OpenWorldHint == nil || !*ann.OpenWorldHint {
		t.Errorf("OpenWorldHint must be true (browser walks arbitrary URLs), got %v", ann.OpenWorldHint)
	}

	// Description must mention the key safety points that agents rely on.
	keywords := []string{"batch", "lifecycle", "close"}
	desc := strings.ToLower(tool.Description)
	for _, kw := range keywords {
		if !strings.Contains(desc, kw) {
			t.Errorf("description missing keyword %q:\n%s", kw, tool.Description)
		}
	}
}

// TestAnnotations_AuthoringTools locks the metadata for the
// authoring-gated surface (docs/spec-authoring-boundary.md §gate). The
// general annotations test runs gate-off and can never see these tools;
// this dedicated test enables the gate via runtime.Info{Authoring:true}
// and asserts the same title invariant the general test enforces for
// every other tool.
func TestAnnotations_AuthoringTools(t *testing.T) {
	// Not parallel: t.Setenv (recipe mount root). The gate itself is
	// driven by the rt flag, not env.
	t.Setenv("ZCP_RECIPE_MOUNT_ROOT", t.TempDir())

	toolMap := listAllTools(t, runtime.Info{Authoring: true})

	authoring := []struct {
		name  string
		title string
	}{
		{name: "zerops_recipe", title: "Run a Zerops recipe (v3)"},
		{name: "zerops_port", title: "Port OSS software to Zerops (authoring)"},
	}
	for _, tt := range authoring {
		tool, ok := toolMap[tt.name]
		if !ok {
			t.Errorf("%s should be registered when ZCP_AUTHORING=1", tt.name)
			continue
		}
		if tool.Description == "" {
			t.Errorf("%s has empty description", tt.name)
		}
		if tool.Annotations == nil {
			t.Errorf("%s has nil annotations", tt.name)
			continue
		}
		if tool.Annotations.Title != tt.title {
			t.Errorf("%s: Title = %q, want %q", tt.name, tool.Annotations.Title, tt.title)
		}
	}
}

// TestAnnotations_AuthoringToolsAbsentByDefault pins the other half of
// the gate: rt.Authoring=false registers NO authoring tool, so end
// users never pay the schema context cost.
func TestAnnotations_AuthoringToolsAbsentByDefault(t *testing.T) {
	t.Parallel()

	toolMap := listAllTools(t, runtime.Info{})
	for _, name := range []string{"zerops_recipe", "zerops_port"} {
		if _, ok := toolMap[name]; ok {
			t.Errorf("%s registered without ZCP_AUTHORING=1 — the gate leaked", name)
		}
	}
}

// TestAnnotations_DeployLocalTool locks the zerops_deploy annotations on
// the LOCAL registration path (RegisterDeployLocal), which every other
// annotations test in this file never exercises: listAllTools always
// passes a non-nil &nopSSH{}, so the server always wires
// RegisterDeploySSH and registers zerops_deploy from deploy_ssh.go. When
// zcp runs outside a Zerops container (the common laptop case), cmd
// wiring passes a nil SSH deployer and server.New falls back to
// RegisterDeployLocal (deploy_local.go) instead — a second, independent
// registration of the same tool name. This is a drift guard: the two
// registrations must never disagree on safety-relevant annotations
// (Title/ReadOnlyHint/IdempotentHint/DestructiveHint/OpenWorldHint), so
// the expected values here are the same ones the SSH-path table entry
// in TestAnnotations_AllToolsHaveTitleAndAnnotations pins for
// "zerops_deploy" — title "Deploy code to a service",
// destructive=boolPtr(true), all other hints zero-value.
func TestAnnotations_DeployLocalTool(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithProject(&platform.Project{ID: "p1", Name: "test"}).
		WithServices(nil)
	authInfo := &auth.Info{ProjectID: "p1", Key: func() string { return "test" }, APIHost: "localhost"}
	store, err := knowledge.GetEmbeddedStore()
	if err != nil {
		t.Fatalf("knowledge store: %v", err)
	}
	logFetcher := platform.NewMockLogFetcher()

	// sshDeployer=nil is the load-bearing difference from listAllTools:
	// it steers server.New's registerTools onto RegisterDeployLocal
	// instead of RegisterDeploySSH (mirrors internal/server/server_test.go's
	// listServerTools, which passes nil, nil for the same reason).
	srv := server.New(context.Background(), mock, authInfo, store, logFetcher, nil, &nopMounter{}, runtime.Info{}, nil)

	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	if _, err := srv.MCPServer().Connect(ctx, st, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	session, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { session.Close() })

	result, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}

	var tool *mcp.Tool
	for _, tl := range result.Tools {
		if tl.Name == "zerops_deploy" {
			tool = tl
			break
		}
	}
	if tool == nil {
		t.Fatal("zerops_deploy should be registered in local mode (sshDeployer=nil)")
	}
	if tool.Description == "" {
		t.Error("zerops_deploy (local) has empty description")
	}
	if tool.Annotations == nil {
		t.Fatal("zerops_deploy (local) has nil annotations")
	}

	// Expected values mirror the SSH-path table entry for "zerops_deploy"
	// in TestAnnotations_AllToolsHaveTitleAndAnnotations — the two
	// registrations of one tool name must never drift on these.
	const wantTitle = "Deploy code to a service"
	wantDestructive := boolPtr(true)
	var wantReadOnly, wantIdempotent bool
	var wantOpenWorld *bool

	ann := tool.Annotations
	if ann.Title != wantTitle {
		t.Errorf("zerops_deploy (local): Title = %q, want %q", ann.Title, wantTitle)
	}
	if ann.ReadOnlyHint != wantReadOnly {
		t.Errorf("zerops_deploy (local): ReadOnlyHint = %v, want %v", ann.ReadOnlyHint, wantReadOnly)
	}
	if ann.IdempotentHint != wantIdempotent {
		t.Errorf("zerops_deploy (local): IdempotentHint = %v, want %v", ann.IdempotentHint, wantIdempotent)
	}
	if !equalBoolPtr(ann.DestructiveHint, wantDestructive) {
		t.Errorf("zerops_deploy (local): DestructiveHint = %v, want %v", ptrStr(ann.DestructiveHint), ptrStr(wantDestructive))
	}
	if !equalBoolPtr(ann.OpenWorldHint, wantOpenWorld) {
		t.Errorf("zerops_deploy (local): OpenWorldHint = %v, want %v", ptrStr(ann.OpenWorldHint), ptrStr(wantOpenWorld))
	}
}

func TestAnnotations_DeleteToolRequiresExplicitApproval(t *testing.T) {
	t.Parallel()

	mock := platform.NewMock().
		WithProject(&platform.Project{ID: "p1", Name: "test"}).
		WithServices(nil)
	authInfo := &auth.Info{ProjectID: "p1", Key: func() string { return "test" }, APIHost: "localhost"}
	store, err := knowledge.GetEmbeddedStore()
	if err != nil {
		t.Fatalf("knowledge store: %v", err)
	}
	logFetcher := platform.NewMockLogFetcher()

	srv := server.New(context.Background(), mock, authInfo, store, logFetcher, &nopSSH{}, &nopMounter{}, runtime.Info{}, nil)

	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()

	_, err = srv.MCPServer().Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	session, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { session.Close() })

	result, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}

	var deleteTool *mcp.Tool
	for _, tool := range result.Tools {
		if tool.Name == "zerops_delete" {
			deleteTool = tool
			break
		}
	}
	if deleteTool == nil {
		t.Fatal("zerops_delete tool not found")
	}

	// Delete tool description must require explicit user approval.
	if !strings.Contains(deleteTool.Description, "explicit user approval") {
		t.Errorf("zerops_delete description should contain 'explicit user approval', got: %s", deleteTool.Description)
	}
}

// TestAnnotations_StandupTool locks the metadata of the Mate-gated
// zerops_standup, which the general table (runtime.Info{}) never sees: its
// title and hints, the description cap every tool keeps, the phrase that
// routes the first turn to it, and an input with nothing to fill in.
func TestAnnotations_StandupTool(t *testing.T) {
	t.Chdir(t.TempDir())
	mock := platform.NewMock().WithProject(&platform.Project{ID: "p1", Name: "test"}).WithServices(nil)
	store, err := knowledge.GetEmbeddedStore()
	if err != nil {
		t.Fatalf("knowledge store: %v", err)
	}
	srv := server.New(context.Background(), mock, &auth.Info{ProjectID: "p1", Key: func() string { return "test" }, APIHost: "localhost"},
		store, platform.NewMockLogFetcher(), &nopSSH{}, &nopMounter{},
		runtime.Info{InContainer: true, ServiceID: "s1", MateEnabled: true}, nil)
	t.Cleanup(srv.Stop) // what New starts in a Mate writes the state dir
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	if _, err := srv.MCPServer().Connect(ctx, st, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0.1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	result, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	var tool *mcp.Tool
	for _, tl := range result.Tools {
		if tl.Name == "zerops_standup" {
			tool = tl
		}
	}
	if tool == nil {
		t.Fatal("zerops_standup should be registered in a Mate's container")
	}
	ann := tool.Annotations
	if ann == nil || ann.Title != "Stand up development from the recipe" || ann.ReadOnlyHint || !ann.IdempotentHint ||
		ann.DestructiveHint == nil || !*ann.DestructiveHint {
		t.Errorf("annotations = %+v, want the title, idempotent, destructive (it deploys)", ann)
	}
	if words := len(strings.Fields(tool.Description)); words > 60 {
		t.Errorf("description has %d words (max 60):\n%s", words, tool.Description)
	}
	if !strings.Contains(tool.Description, "Stand up development of the project.") {
		t.Error("the description names the message that routes the first turn to the tool")
	}
	schema, err := json.Marshal(tool.InputSchema)
	if err != nil {
		t.Fatalf("marshal schema: %v", err)
	}
	if len(schema) > 120 {
		t.Errorf("input schema is %d bytes, want an empty object: %s", len(schema), schema)
	}
}

func TestAnnotations_ObserveTool(t *testing.T) {
	t.Chdir(t.TempDir())
	tool := listAllTools(t, runtime.Info{InContainer: true, MateEnabled: true})["zerops_observe"]
	if tool == nil {
		t.Fatal("zerops_observe should be registered in a Mate")
	}
	ann := tool.Annotations
	if ann == nil || ann.Title != "Observe stage and production" || !ann.ReadOnlyHint || !ann.IdempotentHint || ann.DestructiveHint == nil || *ann.DestructiveHint {
		t.Fatalf("annotations = %+v", ann)
	}
	if len(strings.Fields(tool.Description)) > 60 {
		t.Fatal("description exceeds 60 words")
	}
}

func TestAnnotations_OriginTool(t *testing.T) {
	t.Chdir(t.TempDir())
	tool := listAllTools(t, runtime.Info{InContainer: true, MateEnabled: true})["zerops_origin"]
	if tool == nil {
		t.Fatal("zerops_origin should be registered in a Mate")
	}
	ann := tool.Annotations
	if ann == nil || ann.Title != "Ask where a repository's code is kept" || !ann.ReadOnlyHint || !ann.IdempotentHint ||
		ann.DestructiveHint == nil || *ann.DestructiveHint || ann.OpenWorldHint == nil || *ann.OpenWorldHint {
		t.Fatalf("annotations = %+v", ann)
	}
	if words := len(strings.Fields(tool.Description)); words > 60 {
		t.Fatalf("description has %d words (max 60)", words)
	}
	// An ask no longer needed is withdrawn, never declared outdated in chat;
	// the ask comes before the code does, never after a clone.
	for _, want := range []string{"withdraw", "not in chat", "Before a repository's code comes in, ask"} {
		if !strings.Contains(tool.Description, want) {
			t.Errorf("description lacks %q: %s", want, tool.Description)
		}
	}
}

func TestAnnotations_PublishPageTool(t *testing.T) {
	t.Chdir(t.TempDir())
	tool := listAllTools(t, runtime.Info{InContainer: true, MateEnabled: true})["zerops_publish_page"]
	if tool == nil {
		t.Fatal("zerops_publish_page should be registered in a Mate")
	}
	ann := tool.Annotations
	if ann == nil || ann.Title != "Publish a page to the conversation" || ann.ReadOnlyHint || !ann.IdempotentHint ||
		ann.DestructiveHint == nil || *ann.DestructiveHint || ann.OpenWorldHint == nil || *ann.OpenWorldHint {
		t.Fatalf("annotations = %+v", ann)
	}
	if words := len(strings.Fields(tool.Description)); words > 60 {
		t.Fatalf("description has %d words (max 60)", words)
	}
	if !strings.Contains(tool.Description, "above your final reply") {
		t.Error("the description says where the person sees the page")
	}
}

// TestAnnotations_MateMessageTools: listing the person's Mates reads only;
// a message starts a run in another Mate, so it is no read, and each call
// is a new message.
// witness: internal/tools/mate_messages.go | Annotations: &mcp.ToolAnnotations{Title: "Message another Mate", DestructiveHint → Annotations: &mcp.ToolAnnotations{Title: "Message another Mate", ReadOnlyHint: true, DestructiveHint
func TestAnnotations_MateMessageTools(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	hqtest.Link(t, "http://hq.invalid", "p1", "fixture")
	t.Chdir(t.TempDir())
	tools := listAllTools(t, runtime.Info{InContainer: true, MateEnabled: true})
	list, message := tools["zerops_list_mates"], tools["zerops_message_mate"]
	if list == nil || message == nil {
		t.Fatalf("zerops_list_mates = %v, zerops_message_mate = %v; both should be registered in a Mate linked to its HQ", list, message)
	}
	if ann := list.Annotations; ann == nil || !ann.ReadOnlyHint || !ann.IdempotentHint || ann.DestructiveHint == nil || *ann.DestructiveHint {
		t.Errorf("zerops_list_mates annotations = %+v, want read-only, idempotent, not destructive", ann)
	}
	if ann := message.Annotations; ann == nil || ann.ReadOnlyHint || ann.IdempotentHint || ann.DestructiveHint == nil || *ann.DestructiveHint {
		t.Errorf("zerops_message_mate annotations = %+v, want not read-only, not idempotent, not destructive", ann)
	}
	schema, err := json.Marshal(message.InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"to"`, `"words"`, `"attachmentTitle"`, `"attachmentText"`} {
		if !strings.Contains(string(schema), field) {
			t.Errorf("input schema lacks %s: %s", field, schema)
		}
	}
}

// TestAnnotations_AppProposeTools: a proposal changes nothing on the
// platform, so it reads as read-only; each call is a new card, so it is not
// idempotent. A secret is asked for on a card, never sent to the Vault.
func TestAnnotations_AppProposeTools(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	tools := listAllTools(t, runtime.Info{InContainer: true, MateEnabled: true})
	for name, title := range map[string]string{
		"zerops_propose_service": "Propose a service action",
		"zerops_propose_env":     "Propose a variable",
		"zerops_propose_mcp":     "Propose an MCP server",
		"zerops_propose_reveal":  "Propose a reveal",

		"zerops_propose_create_service": "Propose creating a service",
		"zerops_propose_release":        "Propose a release",
		"zerops_board_propose":          "Propose a task for the board",
	} {
		tool := tools[name]
		if tool == nil {
			t.Fatalf("%s should be registered in a Mate", name)
		}
		ann := tool.Annotations
		if ann == nil || ann.Title != title || !ann.ReadOnlyHint || ann.IdempotentHint || ann.DestructiveHint == nil || *ann.DestructiveHint {
			t.Errorf("%s annotations = %+v, want %q, read-only, not idempotent, not destructive", name, ann, title)
		}
		if words := len(strings.Fields(tool.Description)); words > 60 {
			t.Errorf("%s description has %d words (max 60)", name, words)
		}
	}
	// Reading the board's open tasks reads only, and twice reads the same.
	if list := tools["zerops_board_list"]; list == nil || list.Annotations == nil || !list.Annotations.ReadOnlyHint || !list.Annotations.IdempotentHint ||
		list.Annotations.DestructiveHint == nil || *list.Annotations.DestructiveHint || len(strings.Fields(list.Description)) > 60 {
		t.Errorf("zerops_board_list = %+v, want registered in a Mate, read-only, idempotent, not destructive, at most 60 words", list)
	}
	// A release is proposed when the person asks for it, never announced after a merge.
	if d := tools["zerops_propose_release"].Description; !strings.Contains(d, "Only when the person asks to release") || !strings.Contains(d, "Never by yourself after a merge") {
		t.Errorf("zerops_propose_release does not keep its card to the person's ask:\n%s", d)
	}
	// A secret in stage or production is asked for on a card, never by sending the person to the Vault.
	if d := tools["zerops_propose_env"].Description; !strings.Contains(d, "secret=true, no value") || !strings.Contains(d, "Never send the person to the Vault") {
		t.Errorf("zerops_propose_env does not ask for a secret on its card:\n%s", d)
	}
	// A server's fields are named and labelled; the person types their values on the card.
	schema, err := json.Marshal(tools["zerops_propose_mcp"].InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(schema), `"value"`) {
		t.Errorf("zerops_propose_mcp offers a value: %s", schema)
	}
	// A reveal names a value and never carries one.
	if schema, err = json.Marshal(tools["zerops_propose_reveal"].InputSchema); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(schema), `"value"`) {
		t.Errorf("zerops_propose_reveal takes a value: %s", schema)
	}
}

// In a Mate, "go live" is the person's release in Mate and launch-production
// refuses, so zerops_workflow's description routes the triggers to the
// release handoff there; elsewhere they still route to launch-production.
func TestAnnotations_WorkflowRoutesGoLiveByMate(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	for _, tc := range []struct {
		name string
		rt   runtime.Info
		mate bool
	}{
		{name: "a Mate", rt: runtime.Info{InContainer: true, MateEnabled: true}, mate: true},
		{name: "a container", rt: runtime.Info{InContainer: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := listAllTools(t, tc.rt)["zerops_workflow"]
			if tool == nil {
				t.Fatal("zerops_workflow should be registered")
			}
			if got := strings.Contains(tool.Description, `"go live", "release" and "deploy to prod" are action="release"`); got != tc.mate {
				t.Errorf("routes go live to the release handoff = %v, want %v", got, tc.mate)
			}
			if got := strings.Contains(tool.Description, "nasaď to na prod"); got == tc.mate {
				t.Errorf("lists launch-production's triggers = %v, want %v", got, !tc.mate)
			}
		})
	}
}

// A 3-part repo promoted its stages one cross-deploy after another while the
// batch description spoke only of "3-deploy clusters". It says that the
// stages fed from one dev service build in parallel in one batch.
func TestAnnotations_DeployBatchSaysTheStagesOfOneDevServiceBuildInParallel(t *testing.T) {
	t.Chdir(t.TempDir())
	tool := listAllTools(t, runtime.Info{InContainer: true})["zerops_deploy_batch"]
	if tool == nil {
		t.Fatal("zerops_deploy_batch should be registered in a container")
	}
	if !strings.Contains(tool.Description, "stages fed from one dev service build in parallel") {
		t.Errorf("description = %q, want it to say the stages fed from one dev service build in parallel", tool.Description)
	}
	if strings.Contains(tool.Description, "3-deploy cluster") {
		t.Errorf("description = %q, still speaks of 3-deploy clusters", tool.Description)
	}
}

// TestAnnotations_DeployBatchTargetsNameACommit pins that a batch target takes
// a sha as zerops_deploy does — so one call can put main on every stage — and
// that zerops_deploy points several deploys at the batch instead of telling
// the agent to serialize them.
func TestAnnotations_DeployBatchTargetsNameACommit(t *testing.T) {
	t.Chdir(t.TempDir())
	tools := listAllTools(t, runtime.Info{InContainer: true})
	batch := tools["zerops_deploy_batch"]
	if batch == nil {
		t.Fatal("zerops_deploy_batch should be registered in a container")
	}
	schema, err := json.Marshal(batch.InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(schema), `"sha"`) || !strings.Contains(string(schema), "origin/main") {
		t.Errorf("batch targets take no sha: %s", schema)
	}
	deploy := tools["zerops_deploy"]
	if deploy == nil {
		t.Fatal("zerops_deploy should be registered in a container")
	}
	if strings.Contains(deploy.Description, "serialize deploys") {
		t.Errorf("zerops_deploy still tells the agent to serialize deploys: %q", deploy.Description)
	}
	if !strings.Contains(deploy.Description, "zerops_deploy_batch") {
		t.Errorf("zerops_deploy does not point several deploys at zerops_deploy_batch: %q", deploy.Description)
	}
}
