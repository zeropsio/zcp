package testexec

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
)

// Unguarded lists, as path:line under root, every os.WriteFile in a _test.go
// whose mode is a literal with an execute bit: a write that bypasses
// WriteFile (TX-ONEWRITER). Files in skipDir are left out.
func Unguarded(root, skipDir string) ([]string, error) {
	var found []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); path != root && (strings.HasPrefix(name, ".") || name == "node_modules" || name == "testdata" || name == "vendor") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") || filepath.Dir(path) == skipDir {
			return nil
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if line, ok := execWrite(fset, n); ok {
				rel, _ := filepath.Rel(root, path)
				found = append(found, rel+":"+strconv.Itoa(line))
			}
			return true
		})
		return nil
	})
	return found, err
}

// execWrite reports whether n is os.WriteFile with a literal execute-bit mode.
func execWrite(fset *token.FileSet, n ast.Node) (int, bool) {
	call, ok := n.(*ast.CallExpr)
	if !ok || len(call.Args) != 3 {
		return 0, false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "WriteFile" {
		return 0, false
	}
	if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "os" {
		return 0, false
	}
	lit, ok := call.Args[2].(*ast.BasicLit)
	if !ok || lit.Kind != token.INT {
		return 0, false
	}
	mode, err := strconv.ParseUint(lit.Value, 0, 32)
	if err != nil || mode&0o111 == 0 {
		return 0, false
	}
	return fset.Position(call.Pos()).Line, true
}
