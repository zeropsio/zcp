package topology_test

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// These tests pin the authoring boundary (docs/spec-authoring-boundary.md):
// internal/authoring/ is the maintainer-only authoring domain (recipe
// engine, recipe-repo publish lifecycle, run-analysis harness), env-gated
// behind ZCP_AUTHORING and structurally severable from the end-user
// product. Two laws, each with the same effect as a .golangci.yaml
// depguard rule, so a boundary regression is caught without the linter.
//
//	L1 — core never imports authoring (composition root: internal/server).
//	L2 — authoring imports core only through the enumerated allowlist.

// TestAuthoringBoundary_CoreDoesNotImportAuthoring — L1. Walks all of
// internal/ except the authoring subtree itself and the composition
// root (internal/server, which constructs the store and registers the
// gated tools), plus the repo-root test harness (e2e/) — it sits
// outside internal/ so the depguard glob misses it, but a direct
// authoring import there would couple the harness to the domain and
// break its severability; it exercises authoring only through the
// composed server (gate env), never by import.
func TestAuthoringBoundary_CoreDoesNotImportAuthoring(t *testing.T) {
	t.Parallel()
	for _, rule := range []layerRule{
		{
			name:          "core-not-authoring",
			rootDir:       "", // ".." relative to internal/topology/ = all of internal/
			excludeSubdir: []string{"authoring", "server"},
			deny: []string{
				"github.com/zeropsio/zcp/internal/authoring",
			},
			reason: "core must not import the authoring domain; only internal/server composes it (L1, docs/spec-authoring-boundary.md)",
		},
		{
			name:    "e2e-not-authoring",
			rootDir: "../e2e",
			deny: []string{
				"github.com/zeropsio/zcp/internal/authoring",
			},
			reason: "the e2e harness reaches authoring only through the composed server (L1, docs/spec-authoring-boundary.md)",
		},
	} {
		rule.check(t)
	}
}

// authoringImportAllowlist enumerates every import prefix the authoring
// domain may use (L2). Extending it is a deliberate contract change —
// update docs/spec-authoring-boundary.md and the matching depguard
// rule (.golangci.yaml::authoring-allowlist) alongside.
var authoringImportAllowlist = []string{
	"github.com/zeropsio/zcp/internal/authoring", // self + sub-packages
	"github.com/zeropsio/zcp/internal/topology",
	"github.com/zeropsio/zcp/internal/schema",
	"github.com/zeropsio/zcp/internal/knowledge",
	"github.com/zeropsio/zcp/internal/platform",
	"github.com/zeropsio/zcp/internal/sync",
}

// TestAuthoringBoundary_AuthoringImportsAllowlistedOnly — L2. The
// inverse direction of L1: collect every zcp-internal import under
// internal/authoring/ and fail any that is not on the allowlist.
// Third-party and stdlib imports are out of scope here (depguard's
// strict list-mode covers them).
func TestAuthoringBoundary_AuthoringImportsAllowlistedOnly(t *testing.T) {
	t.Parallel()
	violations, err := scanImportsOutsideAllowlist("../authoring", "github.com/zeropsio/zcp/", authoringImportAllowlist)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	for _, v := range violations {
		t.Errorf("%s imports %q — not on the authoring allowlist (L2, docs/spec-authoring-boundary.md); adding an edge is a deliberate contract change", v.File, v.Import)
	}
}

// boundaryViolation is one offending import or selector reference.
type boundaryViolation struct {
	File   string
	Import string
}

// scanImportsOutsideAllowlist walks root and returns every import that
// starts with modulePrefix but matches no allowlist entry (exact or
// "<entry>/" prefix).
func scanImportsOutsideAllowlist(root, modulePrefix string, allowlist []string) ([]boundaryViolation, error) {
	var violations []boundaryViolation
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, imp := range f.Imports {
			ipath := strings.Trim(imp.Path.Value, `"`)
			if !strings.HasPrefix(ipath, modulePrefix) {
				continue
			}
			allowed := false
			for _, a := range allowlist {
				if ipath == a || strings.HasPrefix(ipath, a+"/") {
					allowed = true
					break
				}
			}
			if !allowed {
				violations = append(violations, boundaryViolation{File: path, Import: ipath})
			}
		}
		return nil
	})
	return violations, err
}

// TestBoundaryImportScanner_FiresOnFixture — scanner self-test (house
// style: a lint test must prove it can fire). Parses an in-memory
// fixture importing a non-allowlisted core package and asserts the
// matcher logic flags it.
func TestBoundaryImportScanner_FiresOnFixture(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	src := `package fixture

import (
	_ "github.com/zeropsio/zcp/internal/ops"
	_ "github.com/zeropsio/zcp/internal/topology"
)
`
	if err := os.WriteFile(filepath.Join(dir, "fixture.go"), []byte(src), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	violations, err := scanImportsOutsideAllowlist(dir, "github.com/zeropsio/zcp/", authoringImportAllowlist)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(violations) != 1 || violations[0].Import != "github.com/zeropsio/zcp/internal/ops" {
		t.Fatalf("scanner must flag exactly the ops import, got %+v", violations)
	}
}

type layerRule struct {
	name          string
	rootDir       string   // e.g. "topology" → ../topology relative to this file
	excludeSubdir []string // sub-directories under rootDir to skip
	deny          []string // import path prefixes that must not appear
	reason        string
}

func (r layerRule) check(t *testing.T) {
	t.Helper()
	root := filepath.Join("..", r.rootDir)
	excludes := make(map[string]bool, len(r.excludeSubdir))
	for _, d := range r.excludeSubdir {
		excludes[d] = true
	}
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			if rel != "." {
				// Match the FIRST path segment against excludes — that's
				// the immediate child of rootDir.
				first := rel
				if i := strings.IndexByte(first, filepath.Separator); i >= 0 {
					first = first[:i]
				}
				if excludes[first] {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		// Self-imports (a `_test.go` file with `package x_test` importing
		// its own production package or a sub-package of it) are always
		// allowed — they're standard Go test mechanics, not a layering
		// concern.
		ownRoot := "github.com/zeropsio/zcp/internal/" + r.rootDir
		for _, imp := range f.Imports {
			ipath := strings.Trim(imp.Path.Value, `"`)
			if ipath == ownRoot || strings.HasPrefix(ipath, ownRoot+"/") {
				continue
			}
			for _, denied := range r.deny {
				// Match if denied ends with "/" (prefix match) or matches exactly.
				if strings.HasSuffix(denied, "/") {
					if strings.HasPrefix(ipath, denied) {
						t.Errorf("%s: %s imports %q (forbidden by rule %q: %s)",
							r.name, path, ipath, r.name, r.reason)
					}
				} else if ipath == denied || strings.HasPrefix(ipath, denied+"/") {
					t.Errorf("%s: %s imports %q (forbidden by rule %q: %s)",
						r.name, path, ipath, r.name, r.reason)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
}
