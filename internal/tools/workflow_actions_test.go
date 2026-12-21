package tools

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"slices"
	"strconv"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/content"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// witness: internal/content/atoms_lint.go | "record-deploy", "release", "pool-env", "retire", → "record-deploy", "release", "pool-env", "retire", "build",
func TestWorkflowActions_WAVocab_DispatcherMatchesTheVocabulary(t *testing.T) {
	t.Parallel()
	// workflow.go dispatches the actions; pool-migrate's own calls are
	// picked before it, by poolMigrateHandler in workflow_pool_migrate.go.
	names := []string{"workflow.go", "workflow_pool_migrate.go"}
	files := make([]*ast.File, 0, len(names))
	for _, name := range names {
		src, err := fs.ReadFile(poolGuardToolsSource, name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	consts := map[string]string{}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			if spec, ok := n.(*ast.ValueSpec); ok {
				for i, name := range spec.Names {
					if i < len(spec.Values) {
						if v, ok := stringLiteral(spec.Values[i], nil); ok {
							consts[name.Name] = v
						}
					}
				}
			}
			return true
		})
	}
	dispatched := map[string]bool{}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.BinaryExpr: // the guards before the switch: input.Action == "X"
				if sel, ok := n.X.(*ast.SelectorExpr); ok && sel.Sel.Name == "Action" && n.Op == token.EQL {
					if v, ok := stringLiteral(n.Y, consts); ok && v != "" { // "" is no action, not one
						dispatched[v] = true
					}
				}
			case *ast.FuncDecl:
				if n.Name.Name != "handleWorkflowAction" {
					return true
				}
				ast.Inspect(n.Body, func(in ast.Node) bool {
					if cc, ok := in.(*ast.CaseClause); ok {
						for _, e := range cc.List {
							if v, ok := stringLiteral(e, consts); ok {
								dispatched[v] = true
							}
						}
					}
					return true
				})
				return false
			}
			return true
		})
	}
	for action := range dispatched {
		if !slices.Contains(content.AcceptedWorkflowActions, action) {
			t.Errorf("the dispatcher takes action %q, which content.AcceptedWorkflowActions lacks", action)
		}
	}
	for _, action := range content.AcceptedWorkflowActions {
		if !dispatched[action] {
			t.Errorf("content.AcceptedWorkflowActions names %q, which the dispatcher refuses as unknown", action)
		}
	}
}

// stringLiteral is e's string value: a literal, or a constant named in consts.
func stringLiteral(e ast.Expr, consts map[string]string) (string, bool) {
	switch e := e.(type) {
	case *ast.BasicLit:
		if e.Kind == token.STRING {
			v, err := strconv.Unquote(e.Value)
			return v, err == nil
		}
	case *ast.Ident:
		v, ok := consts[e.Name]
		return v, ok
	}
	return "", false
}

// witness: internal/tools/workflow.go | 	if input.Workflow == "" || input.Workflow == workflowBootstrap { → 	if input.Workflow != workflowLaunchProduction {
func TestWorkflowActions_WAReset_DevelopResetLeavesBootstrapSession(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	engine := workflow.NewEngine(dir, workflow.EnvLocal, nil)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterWorkflow(srv, nil, nil, "proj1", nil, engine, nil, dir, "", nil, nil, runtime.Info{}, "")

	if _, err := engine.BootstrapStart("proj1", "a node app"); err != nil {
		t.Fatal(err)
	}
	bootstrapSession := engine.SessionID()
	if bootstrapSession == "" {
		t.Fatal("bootstrap start opened no session")
	}
	if err := workflow.SaveWorkSession(dir, workflow.NewWorkSession("proj1", "local", "fix the login", []string{"app"})); err != nil {
		t.Fatal(err)
	}

	result := callTool(t, srv, "zerops_workflow", map[string]any{"action": "reset", "workflow": "develop"})
	if result.IsError {
		t.Fatalf("reset develop: %s", getTextContent(t, result))
	}
	if engine.SessionID() != bootstrapSession {
		t.Errorf("reset develop cleared bootstrap's session %q (now %q)", bootstrapSession, engine.SessionID())
	}
	if ws, _ := workflow.CurrentWorkSession(dir); ws != nil {
		t.Errorf("reset develop left the work session open: %+v", ws)
	}

	refused := callTool(t, srv, "zerops_workflow", map[string]any{"action": "reset", "workflow": "export"})
	if !refused.IsError {
		t.Errorf("reset of a workflow it does not own was accepted: %s", getTextContent(t, refused))
	}
	if engine.SessionID() != bootstrapSession {
		t.Errorf("a refused reset cleared bootstrap's session")
	}
}

// witness: internal/tools/workflow_close_mode.go | 	topology.CloseModeManual, → 	topology.CloseModeManual, "git-push",
func TestWorkflowActions_WACloseMode_RetiredGitPushRefused(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{
		Hostname: "app", Mode: topology.PlanModeLocalOnly,
		BootstrapSession: "s", BootstrappedAt: "2026-12-01",
	}); err != nil {
		t.Fatal(err)
	}
	result, _, err := handleCloseMode(WorkflowInput{CloseModes: map[string]string{"app": "git-push"}}, dir, runtime.Info{})
	if err != nil {
		t.Fatal(err)
	}
	if !result.IsError {
		t.Errorf("close-mode git-push was taken: %s", getTextContent(t, result))
	}
	meta, _ := workflow.ReadServiceMeta(dir, "app")
	if meta == nil || meta.CloseDeployMode == topology.CloseModeAuto {
		t.Errorf("a local-only service's record became auto: %+v", meta)
	}
}
