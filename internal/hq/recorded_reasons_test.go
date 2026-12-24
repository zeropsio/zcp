package hq_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/hq/hqtest"
)

// witness: internal/tools/hq_change_description.go | refused.Reason == "head_moved" && keepErr == nil → refused.Reason == "head_has_moved" && keepErr == nil
func TestRecordedAnswers_RAReasons_ZcpNamesOnlyHQsOwn(t *testing.T) {
	t.Parallel()
	refusals := hqtest.Refusals(t)
	reasons := map[string]bool{}
	for _, of := range refusals {
		for _, reason := range of {
			reasons[reason] = true
		}
	}
	named := namedRefusals(t, ".", "../ops", "../tools", "../../cmd/zcp")
	if len(named) == 0 {
		t.Fatal("no code or reason of HQ's found in zcp's code")
	}
	for name, where := range named {
		word := name.word
		_, isCode := refusals[word]
		if code, reason, pair := strings.Cut(word, name.join); name.join != "" && pair {
			isCode = slices.Contains(refusals[code], reason)
		}
		if name.of == "Reason" && !reasons[word] || name.of != "Reason" && !isCode {
			t.Errorf("%s: zcp names HQ's %s %q, which HQ's list of refusals does not hold", where, strings.ToLower(name.of), word)
		}
	}
}

// refusalWord is a word zcp compares HQ's refusal with: its Code, its Reason,
// or both joined by join.
type refusalWord struct{ of, join, word string }

// refusalScan reads zcp's packages for the words they compare HQ's refusals
// with.
type refusalScan struct {
	tb     testing.TB
	files  *token.FileSet
	consts map[string]string          // "<package>.<name>" to its string
	keys   map[string][]ast.Expr      // "<package>.<map>" to its keys
	funcs  map[string]*ast.FuncDecl   // "<package>.<function>"
	calls  map[string][]*ast.CallExpr // "<package>.<function>" to its calls
	named  map[refusalWord]string     // to where it is named
}

// namedRefusals is each code and reason the product code of dirs compares a
// refusal of HQ's with, and where: in a comparison, a switch, a map's keys,
// or a function given one.
func namedRefusals(tb testing.TB, dirs ...string) map[refusalWord]string {
	tb.Helper()
	s := &refusalScan{tb: tb, files: token.NewFileSet(), consts: map[string]string{}, keys: map[string][]ast.Expr{},
		funcs: map[string]*ast.FuncDecl{}, calls: map[string][]*ast.CallExpr{}, named: map[refusalWord]string{}}
	type parsed struct {
		pkg  string
		file *ast.File
	}
	var all []parsed
	for _, dir := range dirs {
		paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(paths) == 0 {
			tb.Fatalf("no Go files in %s: %v", dir, err)
		}
		for _, path := range paths {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			file, err := parser.ParseFile(s.files, path, nil, parser.SkipObjectResolution)
			if err != nil {
				tb.Fatal(err)
			}
			all = append(all, parsed{file.Name.Name, file})
			s.index(file.Name.Name, file)
		}
	}
	for _, p := range all {
		for _, decl := range p.file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
				s.read(p.pkg, fn, nil)
			}
		}
	}
	return s.named
}

func (s *refusalScan) index(pkg string, file *ast.File) {
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ValueSpec:
			for i, name := range n.Names {
				if i >= len(n.Values) {
					break
				}
				if word, ok := literal(n.Values[i]); ok {
					s.consts[pkg+"."+name.Name] = word
				}
				if made, ok := n.Values[i].(*ast.CompositeLit); ok {
					for _, element := range made.Elts {
						if pair, ok := element.(*ast.KeyValueExpr); ok {
							s.keys[pkg+"."+name.Name] = append(s.keys[pkg+"."+name.Name], pair.Key)
						}
					}
				}
			}
		case *ast.FuncDecl:
			if n.Recv == nil {
				s.funcs[pkg+"."+n.Name.Name] = n
			}
		case *ast.CallExpr:
			if callee, ok := n.Fun.(*ast.Ident); ok {
				s.calls[pkg+"."+callee.Name] = append(s.calls[pkg+"."+callee.Name], n)
			}
		}
		return true
	})
}

// read records the words fn compares a refusal with; given names its
// parameters that carry a refusal's Code or Reason.
func (s *refusalScan) read(pkg string, fn *ast.FuncDecl, given map[string]string) {
	refusals, carries := map[string]bool{}, maps.Clone(given)
	if carries == nil {
		carries = map[string]string{}
	}
	for _, field := range append(slices.Clone(fn.Type.Params.List), receiver(fn)...) {
		for _, name := range field.Names {
			refusals[name.Name] = isRefusal(field.Type)
		}
	}
	// of is what expr carries of a refusal: its Code, its Reason, or both and
	// what joins them.
	var of func(expr ast.Expr) (string, string)
	of = func(expr ast.Expr) (string, string) {
		switch expr := expr.(type) {
		case *ast.Ident:
			return carries[expr.Name], ""
		case *ast.SelectorExpr:
			if x, ok := expr.X.(*ast.Ident); ok && refusals[x.Name] && (expr.Sel.Name == "Code" || expr.Sel.Name == "Reason") {
				return expr.Sel.Name, ""
			}
		case *ast.BinaryExpr:
			left, ok := expr.X.(*ast.BinaryExpr)
			if !ok || expr.Op != token.ADD {
				return "", ""
			}
			code, _ := of(left.X)
			reason, _ := of(expr.Y)
			if join, ok := literal(left.Y); ok && code == "Code" && reason == "Reason" {
				return "Code and Reason", join
			}
		}
		return "", ""
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ValueSpec:
			for _, name := range n.Names {
				refusals[name.Name] = n.Type != nil && isRefusal(n.Type)
			}
		case *ast.AssignStmt:
			if len(n.Lhs) == 1 && len(n.Rhs) == 1 {
				if name, ok := n.Lhs[0].(*ast.Ident); ok {
					if kind, _ := of(n.Rhs[0]); kind != "" {
						carries[name.Name] = kind
					}
				}
			}
		case *ast.BinaryExpr:
			if n.Op != token.EQL && n.Op != token.NEQ {
				return true
			}
			for _, side := range [][2]ast.Expr{{n.X, n.Y}, {n.Y, n.X}} {
				kind, join := of(side[0])
				if other, _ := of(side[1]); kind != "" && other == "" {
					s.record(pkg, fn, refusalWord{of: kind, join: join}, side[1])
				}
			}
		case *ast.SwitchStmt:
			if n.Tag == nil {
				return true
			}
			if kind, join := of(n.Tag); kind != "" {
				for _, clause := range n.Body.List {
					for _, word := range clause.(*ast.CaseClause).List {
						s.record(pkg, fn, refusalWord{of: kind, join: join}, word)
					}
				}
			}
		case *ast.IndexExpr:
			if kind, _ := of(n.Index); kind != "" {
				if table, ok := n.X.(*ast.Ident); ok {
					for _, word := range s.keys[pkg+"."+table.Name] {
						s.record(pkg, fn, refusalWord{of: kind}, word)
					}
				}
			}
		case *ast.CallExpr:
			callee, ok := n.Fun.(*ast.Ident)
			called := s.funcs[pkg+"."+nameOf(callee, ok)]
			if called == nil || called.Body == nil {
				return true
			}
			for i, arg := range n.Args {
				if kind, _ := of(arg); kind != "" {
					if name := parameter(called, i); given[name] == "" {
						s.read(pkg, called, map[string]string{name: kind})
					}
				}
			}
		}
		return true
	})
}

// record records the word expr stands for, and for a parameter of fn every
// word its callers give it.
func (s *refusalScan) record(pkg string, fn *ast.FuncDecl, name refusalWord, expr ast.Expr) {
	word, ok := literal(expr)
	if ident, isIdent := expr.(*ast.Ident); isIdent {
		if word, ok = s.consts[pkg+"."+ident.Name]; !ok {
			for i := range fn.Type.Params.NumFields() {
				if parameter(fn, i) == ident.Name {
					for _, call := range s.calls[pkg+"."+fn.Name.Name] {
						s.record(pkg, fn, name, call.Args[i])
					}
					return
				}
			}
		}
	}
	if selected, isSelector := expr.(*ast.SelectorExpr); isSelector {
		if from, isIdent := selected.X.(*ast.Ident); isIdent {
			word, ok = s.consts[from.Name+"."+selected.Sel.Name]
		}
	}
	where := s.files.Position(expr.Pos()).String()
	if !ok {
		s.tb.Errorf("%s: this test cannot read which word of HQ's stands here", where)
		return
	}
	if name.word = word; word != "" {
		s.named[name] = where
	}
}

// isRefusal reports whether expr is the type of a refusal of HQ's: zcp's
// RefusedError or UnavailableError, or the struct its code and reason are
// decoded into.
func isRefusal(expr ast.Expr) bool {
	if pointer, ok := expr.(*ast.StarExpr); ok {
		expr = pointer.X
	}
	if selected, ok := expr.(*ast.SelectorExpr); ok {
		from, _ := selected.X.(*ast.Ident)
		return from != nil && from.Name == "hq" && (selected.Sel.Name == "RefusedError" || selected.Sel.Name == "UnavailableError")
	}
	if name, ok := expr.(*ast.Ident); ok {
		return name.Name == "RefusedError" || name.Name == "UnavailableError"
	}
	made, ok := expr.(*ast.StructType)
	return ok && slices.ContainsFunc(made.Fields.List, func(field *ast.Field) bool {
		return field.Tag != nil && field.Tag.Value == "`json:\"reason\"`"
	})
}

func receiver(fn *ast.FuncDecl) []*ast.Field {
	if fn.Recv == nil {
		return nil
	}
	return fn.Recv.List
}

// parameter is the name of fn's i-th parameter, "" past the last.
func parameter(fn *ast.FuncDecl, i int) string {
	for _, field := range fn.Type.Params.List {
		if i < len(field.Names) {
			return field.Names[i].Name
		}
		i -= len(field.Names)
	}
	return ""
}

func nameOf(ident *ast.Ident, ok bool) string {
	if !ok {
		return ""
	}
	return ident.Name
}

func literal(expr ast.Expr) (string, bool) {
	text, ok := expr.(*ast.BasicLit)
	if !ok || text.Kind != token.STRING {
		return "", false
	}
	word, err := strconv.Unquote(text.Value)
	return word, err == nil
}
