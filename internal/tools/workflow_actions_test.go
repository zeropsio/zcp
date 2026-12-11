package tools

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"slices"
	"strconv"
	"testing"

	"github.com/zeropsio/zcp/internal/content"
)

// witness: internal/content/atoms_lint.go | "record-deploy", "release", "pool-env", "retire", → "record-deploy", "release", "pool-env", "retire", "build",
func TestWorkflowActions_WAVocab_DispatcherMatchesTheVocabulary(t *testing.T) {
	t.Parallel()
	src, err := fs.ReadFile(poolGuardToolsSource, "workflow.go")
	if err != nil {
		t.Fatal(err)
	}
	f, err := parser.ParseFile(token.NewFileSet(), "workflow.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	consts := map[string]string{}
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
	dispatched := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.BinaryExpr: // the guards before the switch: input.Action == "X"
			if sel, ok := n.X.(*ast.SelectorExpr); ok && sel.Sel.Name == "Action" && n.Op == token.EQL {
				if v, ok := stringLiteral(n.Y, consts); ok {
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
