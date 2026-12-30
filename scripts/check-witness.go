// Command check-witness enforces the admission evidence of
// zeropsio/mate:docs/testing-rules.md on Go tests: every added case
// carries a `// witness: <owner path> | <old> → <new>` line that still
// applies, unwitnessed cases never grow against the base, and
// a removed test name carries a `Drops-test: <name> — <class>` trailer or its
// deleted file a `Drops-test-file: <path>` trailer.
//
//	go run scripts/check-witness.go --base <rev> [--head <rev>] [--compile] [--replay] [--units]
//	go run scripts/check-witness.go replay <test file>[:<line>]...
//
// It checks a range: a commit about to be made (.githooks/commit-msg), a pushed
// range (scripts/witness-check.sh in pre-push), a landing (scripts/gate), and CI's.
// A witness is new when its line or the body of its case changed (WR-BODY).
// Witnesses in untouched test files that name an owner touched in the range are
// checked too. With --compile, each new witness's mutation must compile; no test
// runs. With --replay, it must compile and each new witness of a short test must
// make its case fail; tests behind a live suite's build tag (e2e, api),
// which a plain `go test` never runs, get the static checks only.
// With --units, new untagged top-level cases must map to a unit ID.
//
// The replay form proves every witness of the named files as they are on disk, committed or not;
// a line names one witness comment, and only that one is checked and replayed. Unlike --replay it
// also runs the cases that skip under -short, and a skipped case is a problem.
package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/zeropsio/zcp/scripts/t1/unit"
)

// dropClasses is the shared rules' removal class set; `reworded` also needs the same
// commit to add a case carrying the dropped case's witness line.
var dropClasses = []string{"copy", "duplicate", "fake-input", "mock", "dead",
	"library", "trivia", "harness", "reworded"}

// bareDropsCutoff is this guard's merge base: commits it contains approve a
// drop with the bare `Drops-test: <name>` form they were written under.
const bareDropsCutoff = "0a28d1db212d6a31d1e7c0609a71f9f185b9780d"

const witnessMarker = "// witness: "

// Owners are product code: a witness on a test, fixture or recording proves
// nothing about behaviour.
var nonOwnerPath = regexp.MustCompile(
	`_test\.go$|(?:^|/)(?:testdata|fixtures?|recordings?)/|\.(?:fixture|recording)s?\.[^/]+$`)

type witness struct{ owner, old, next string }

// local says whether the owner's path stays inside the repository.
func (w witness) local() bool {
	return !path.IsAbs(w.owner) && !slices.Contains(strings.Split(w.owner, "/"), "..")
}

// parseWitness splits `<owner> | <old> → <new>`: the path ends at the first
// " | ", old and new split at the last " →", so code may hold arrows; an
// empty new text deletes the old one.
func parseWitness(text string) (witness, bool) {
	bar := strings.Index(text, " | ")
	if bar <= 0 {
		return witness{}, false
	}
	rest := text[bar+3:]
	arrow := strings.LastIndex(rest, " →")
	end := arrow + len(" →")
	if arrow < 0 || (len(rest) > end && rest[end] != ' ') {
		return witness{}, false
	}
	next := ""
	if len(rest) > end {
		next = rest[end+1:]
	}
	return witness{owner: text[:bar], old: rest[:arrow], next: next}, true
}

// testCase is a top-level Test function or a literal t.Run subtest.
type testCase struct {
	title string
	// own witnesses sit directly above the case; witnesses adds the
	// enclosing cases' ones, which cover every subtest declared inside.
	own, witnesses []string
	// ownLines holds the source line of each own witness.
	ownLines []int
	// suite marks a case declaring literal subtests: they are its cases.
	suite bool
	line  int
	// body is the source of the case's block, its subtests included.
	body string
}

// testFile is one parsed _test.go file.
type testFile struct {
	cases     []testCase
	unclaimed []int
	// live is a file behind a live suite's build tag (liveTags): its cases
	// never run in a replay's plain `go test`.
	live   bool
	tagged bool
}

func (f testFile) witnessLines() map[string]bool {
	lines := map[string]bool{}
	for _, c := range f.cases {
		for _, w := range c.own {
			lines[w] = true
		}
	}
	return lines
}

// only is f with the witness comments at the given lines and no other; it refuses a line that holds
// no witness comment of a case.
func (f testFile) only(file string, lines []int) (testFile, error) {
	kept, found := f, map[int]bool{}
	kept.cases = nil
	kept.unclaimed = nil
	for _, c := range f.cases {
		var own []string
		var at []int
		for i, line := range c.ownLines {
			if slices.Contains(lines, line) {
				own, at, found[line] = append(own, c.own[i]), append(at, line), true
			}
		}
		if len(own) > 0 {
			c.own, c.witnesses, c.ownLines = own, own, at
			kept.cases = append(kept.cases, c)
		}
	}
	for _, line := range lines {
		if !found[line] {
			return testFile{}, fmt.Errorf("%s:%d holds no witness comment of a case: name the line of a `%s` comment", file, line, strings.TrimSpace(witnessMarker))
		}
	}
	return kept, nil
}

// subtestName mirrors the testing package's rewrite of a t.Run name.
func subtestName(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case unicode.IsSpace(r):
			b.WriteByte('_')
		case !strconv.IsPrint(r):
			s := strconv.QuoteRune(r)
			b.WriteString(s[1 : len(s)-1])
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// mentionsTag reports whether expr asks for tag: a negation (`!api`) does
// not, since a file built without the tag is what a plain `go test` runs.
func mentionsTag(expr constraint.Expr, tag string) bool {
	switch e := expr.(type) {
	case *constraint.TagExpr:
		return e.Tag == tag
	case *constraint.NotExpr:
		return false
	case *constraint.AndExpr:
		return mentionsTag(e.X, tag) || mentionsTag(e.Y, tag)
	case *constraint.OrExpr:
		return mentionsTag(e.X, tag) || mentionsTag(e.Y, tag)
	}
	return false
}

func isTestFunc(fn *ast.FuncDecl) bool {
	name := fn.Name.Name
	if fn.Recv != nil || fn.Body == nil || !strings.HasPrefix(name, "Test") || name == "TestMain" {
		return false
	}
	if rest := name[len("Test"):]; rest != "" && unicode.IsLower([]rune(rest)[0]) {
		return false
	}
	params := fn.Type.Params.List
	if len(params) != 1 || len(params[0].Names) > 1 {
		return false
	}
	star, ok := params[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	sel, ok := star.X.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "T"
}

// literalRun returns the name and body of `x.Run("literal", func(...) {...})`.
func literalRun(node ast.Node) (string, *ast.FuncLit, bool) {
	call, ok := node.(*ast.CallExpr)
	if !ok || len(call.Args) != 2 {
		return "", nil, false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Run" {
		return "", nil, false
	}
	lit, ok := call.Args[0].(*ast.BasicLit)
	body, isFunc := call.Args[1].(*ast.FuncLit)
	if !ok || !isFunc || lit.Kind != token.STRING {
		return "", nil, false
	}
	name, err := strconv.Unquote(lit.Value)
	if err != nil {
		return "", nil, false
	}
	return name, body, true
}

func collectCases(file string, src []byte) (testFile, error) {
	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, file, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return testFile{}, fmt.Errorf("parse %s: %w", file, err)
	}
	result := testFile{tagged: unit.Tagged(src)}
	// A witness sits in the block of whole-line comments directly above its case.
	comments := map[int]string{}
	unclaimed := map[int]bool{}
	for _, group := range parsed.Comments {
		for _, c := range group.List {
			pos := fset.Position(c.Slash)
			lineStart := pos.Offset - (pos.Column - 1)
			if !strings.HasPrefix(c.Text, "//") || strings.TrimSpace(string(src[lineStart:pos.Offset])) != "" {
				continue
			}
			if constraint.IsGoBuild(c.Text) {
				result.tagged = true
			}
			text := strings.TrimLeft(c.Text[2:], " \t")
			comments[pos.Line] = text
			if strings.HasPrefix(text, "witness: ") {
				unclaimed[pos.Line] = true
			}
			if c.Slash < parsed.Package {
				if expr, err := constraint.Parse(c.Text); err == nil && slices.ContainsFunc(liveTags, func(tag string) bool { return mentionsTag(expr, tag) }) {
					result.live = true
				}
			}
		}
	}
	witnessesAbove := func(line int) (found []string, lines []int) {
		for l := line - 1; ; l-- {
			text, ok := comments[l]
			if !ok {
				return found, lines
			}
			if unclaimed[l] {
				delete(unclaimed, l)
				found = append([]string{strings.TrimRight(text[len("witness: "):], " \t")}, found...)
				lines = append([]int{l}, lines...)
			}
		}
	}
	var visit func(body ast.Node, parent int, inherited []string)
	add := func(title string, line int, inherited []string, block *ast.BlockStmt) int {
		own, ownLines := witnessesAbove(line)
		result.cases = append(result.cases, testCase{title: title, own: own, ownLines: ownLines,
			witnesses: append(slices.Clone(own), inherited...), line: line,
			body: string(src[fset.Position(block.Pos()).Offset:fset.Position(block.End()).Offset])})
		return len(result.cases) - 1
	}
	visit = func(body ast.Node, parent int, inherited []string) {
		ast.Inspect(body, func(node ast.Node) bool {
			name, fn, ok := literalRun(node)
			if !ok {
				return true
			}
			result.cases[parent].suite = true
			index := add(result.cases[parent].title+"/"+subtestName(name), fset.Position(node.Pos()).Line, inherited, fn.Body)
			visit(fn.Body, index, result.cases[index].witnesses)
			return false
		})
	}
	for _, decl := range parsed.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || !isTestFunc(fn) {
			continue
		}
		// FuncDecl.Pos is the func keyword, so its doc comment is the block above.
		index := add(fn.Name.Name, fset.Position(fn.Pos()).Line, nil, fn.Body)
		visit(fn.Body, index, result.cases[index].witnesses)
	}
	result.unclaimed = slices.Sorted(maps.Keys(unclaimed))
	return result, nil
}

// commit is one commit of a pushed range as the drop rules read it.
type commit struct {
	sha      string
	trailers []string
	// legacy commits predate classed trailers.
	legacy bool
	// A rewording compares the cases on either side of this commit. The
	// witness may have been updated earlier in the range.
	added   map[string]bool
	removed map[string][]string
}

// input is what the rules read; the git layer fills it per mode.
type input struct {
	// base and head hold the touched test files; a file absent on a side
	// did not exist there.
	base, head map[string]testFile
	// witnessed holds untouched test files whose witnesses name a touched owner.
	witnessed map[string]testFile
	touched   map[string]bool
	owner     func(path string) ([]byte, bool)
	// drops enables the trailer rules over commits (range mode).
	drops bool
	// vias hold the test files at revisions inside the range that an earlier push ended
	// on, changed since base: a case one of them held and head lacks is a drop too.
	// viaHead holds those files at head that head does not hold already.
	vias    []map[string]testFile
	viaHead map[string]testFile
	commits []commit
	// unitKeys enables admission of new top-level cases only to named units.
	unitKeys map[string]bool
}

func unwitnessed(files map[string]testFile) int {
	count := 0
	for _, f := range files {
		for _, c := range f.cases {
			if !c.suite && len(c.witnesses) == 0 {
				count++
			}
		}
	}
	return count
}

func titles(files map[string]testFile) map[string]bool {
	set := map[string]bool{}
	for _, f := range files {
		for _, c := range f.cases {
			set[c.title] = true
		}
	}
	return set
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func (in input) witnessProblem(text string) string {
	w, ok := parseWitness(text)
	if !ok || !w.local() {
		return "is not `<owner path> | <old> → <new>` inside the repository"
	}
	if nonOwnerPath.MatchString(w.owner) {
		return "names " + w.owner + ", a test, fixture or recording path, as its owner"
	}
	source, ok := in.owner(w.owner)
	if !ok {
		return "names a missing owner " + w.owner
	}
	if w.old == w.next {
		return "changes nothing: its old text equals its new text"
	}
	count := 0
	if w.old != "" {
		count = bytes.Count(source, []byte(w.old))
	}
	if count != 1 {
		return fmt.Sprintf("old text occurs %d times in %s, not exactly once", count, w.owner)
	}
	return ""
}

// check applies the witness and drop rules; it returns one line per failure.
func check(in input) []string {
	var problems []string
	before, after := titles(in.base), titles(in.head)
	for _, file := range sortedKeys(in.head) {
		for _, line := range in.head[file].unclaimed {
			problems = append(problems, fmt.Sprintf("%s:%d: move the witness directly above a test or a literal t.Run subtest.", file, line))
		}
		for _, c := range in.head[file].cases {
			if !c.suite && len(c.witnesses) == 0 && !before[c.title] {
				problems = append(problems, fmt.Sprintf(
					"%s:%d: added case %s has no `// witness: <owner path> | <old> → <new>` line directly above it.",
					file, c.line, c.title))
			}
		}
	}
	if in.unitKeys != nil {
		for _, file := range sortedKeys(in.head) {
			current := in.head[file]
			if current.tagged {
				continue
			}
			beforeFile := map[string]bool{}
			for _, c := range in.base[file].cases {
				beforeFile[c.title] = true
			}
			for _, c := range current.cases {
				if strings.Contains(c.title, "/") || beforeFile[c.title] || in.unitKeys[unit.CaseKey(c.title)] {
					continue
				}
				problems = append(problems, fmt.Sprintf(
					"%s:%d: %s is a new case outside every unit: give it a sentence in a list and name it for the id, or do not add it",
					file, c.line, c.title))
			}
		}
	}
	// Touched tests check every witness; untouched ones only those naming a touched owner.
	checkFile := func(file string, f testFile, all bool) {
		seen := map[string]bool{}
		for _, c := range f.cases {
			for _, text := range c.own {
				w, _ := parseWitness(text)
				if seen[text] || (!all && !in.touched[w.owner]) {
					continue
				}
				seen[text] = true
				if problem := in.witnessProblem(text); problem != "" {
					problems = append(problems, fmt.Sprintf("%s:%d: witness %q %s.", file, c.line, text, problem))
				}
			}
		}
	}
	for _, file := range sortedKeys(in.head) {
		checkFile(file, in.head[file], true)
	}
	for _, file := range sortedKeys(in.witnessed) {
		checkFile(file, in.witnessed[file], false)
	}
	if baseCount, headCount := unwitnessed(in.base), unwitnessed(in.head); headCount > baseCount {
		problems = append(problems, fmt.Sprintf(
			"Cases without a witness grew from %d at the base to %d in the touched test files; witness each case.",
			baseCount, headCount))
	}
	if in.drops {
		dropped := maps.Clone(before)
		for _, via := range in.vias {
			maps.Copy(dropped, titles(via))
		}
		kept := maps.Clone(after)
		maps.Copy(kept, titles(in.viaHead))
		problems = append(problems, in.dropProblems(dropped, kept)...)
	}
	return problems
}

type approval struct {
	commit commit
	class  string // empty for a bare trailer
}

func (in input) dropProblems(before, after map[string]bool) []string {
	approvals := map[string][]approval{}
	droppedFiles := map[string]bool{}
	for _, c := range in.commits {
		for _, line := range c.trailers {
			if file, ok := strings.CutPrefix(line, "Drops-test-file: "); ok {
				droppedFiles[file] = true
			}
			value, ok := strings.CutPrefix(line, "Drops-test: ")
			if !ok {
				continue
			}
			// Titles may contain " — "; the class is the fixed word after the last one.
			if cut := strings.LastIndex(value, " — "); cut >= 0 && slices.Contains(dropClasses, value[cut+len(" — "):]) {
				approvals[value[:cut]] = append(approvals[value[:cut]], approval{c, value[cut+len(" — "):]})
			}
			approvals[value] = append(approvals[value], approval{commit: c})
		}
	}
	var problems []string
	for _, title := range sortedKeys(before) {
		if after[title] {
			continue
		}
		deleted := false
		for _, side := range append([]map[string]testFile{in.base}, in.vias...) {
			for file, f := range side {
				for _, c := range f.cases {
					if c.title != title {
						continue
					}
					_, kept := in.head[file]
					_, keptElsewhere := in.viaHead[file]
					deleted = deleted || (droppedFiles[file] && !kept && !keptElsewhere)
				}
			}
		}
		approved := deleted
		var reworded []commit
		for _, a := range approvals[title] {
			switch {
			case a.class == "" && a.commit.legacy, a.class != "" && a.class != "reworded":
				approved = true
			case a.class == "reworded":
				reworded = append(reworded, a.commit)
			}
		}
		for _, c := range reworded {
			for _, w := range c.removed[title] {
				approved = approved || c.added[w]
			}
		}
		if approved {
			continue
		}
		for _, c := range reworded {
			problems = append(problems, fmt.Sprintf(
				"Drops-test: %s — reworded needs commit %.12s to add a case carrying the dropped case's witness line.",
				title, c.sha))
		}
		problems = append(problems, fmt.Sprintf(
			"Dropped test %s needs Drops-test: %s — <class> (%s), or Drops-test-file: <path> deleting its file.",
			title, title, strings.Join(dropClasses, ", ")))
	}
	return problems
}

// replayItem is one new witness of a short test, applied to its owner.
type replayItem struct {
	file, title, text string
	line              int
	witness           witness
}

// liveTags are the build tags of the suites a plain `go test` never runs, the
// ones the gate vets apart.
var liveTags = []string{"e2e", "api"}

// newWitnesses lists the own witnesses in touched non-live test files that the
// base version of the file did not carry above the same body (WR-BODY).
func newWitnesses(in input) []replayItem {
	var items []replayItem
	for _, file := range sortedKeys(in.head) {
		f := in.head[file]
		if f.live {
			continue
		}
		type proof struct{ text, body string }
		old := map[proof]bool{}
		for _, c := range in.base[file].cases {
			for _, text := range c.own {
				old[proof{text, c.body}] = true
			}
		}
		for _, c := range f.cases {
			for _, text := range c.own {
				if w, ok := parseWitness(text); ok && !old[proof{text, c.body}] {
					items = append(items, replayItem{file: file, title: c.title, text: text, line: c.line, witness: w})
				}
			}
		}
	}
	return items
}

// unbuildable takes out of the items those whose mutation leaves its owner's package uncompilable and
// names each with the compiler's first error, without a test run (WR-BUILD).
func unbuildable(ctx context.Context, root string, items []replayItem) (problems []string, kept []replayItem, err error) {
	compilers := map[string]func(name string, source []byte) error{}
	built := map[string]map[string]bool{}
	for _, item := range items {
		owner, dir, testDir := item.witness.owner, path.Dir(item.witness.owner), path.Dir(item.file)
		if built[testDir] == nil {
			if built[testDir], err = builtWith(ctx, root, testDir); err != nil {
				return nil, nil, err
			}
		}
		// A case that only reads its owner (WR-SCAN) can fail under a mutation that does not compile.
		if path.Ext(owner) != ".go" || !built[testDir][dir] {
			kept = append(kept, item)
			continue
		}
		if _, ok := compilers[dir]; !ok {
			if compilers[dir], err = packageCompiler(ctx, root, dir); err != nil {
				return nil, nil, err
			}
		}
		source, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(owner)))
		if err != nil {
			return nil, nil, fmt.Errorf("witness owner: %w", err)
		}
		changed := bytes.Replace(source, []byte(item.witness.old), []byte(item.witness.next), 1)
		if failure := compilers[dir](path.Base(owner), changed); failure != nil {
			problems = append(problems, fmt.Sprintf("%s:%d: %s witness %q is not witnessed: the mutation does not compile: %v",
				item.file, item.line, item.title, item.text, failure))
			continue
		}
		kept = append(kept, item)
	}
	return problems, kept, nil
}

// builtWith is the repository's directories whose packages the tests of dir compile.
func builtWith(ctx context.Context, root, dir string) (map[string]bool, error) {
	cmd := exec.CommandContext(ctx, "go", "list", "-e", "-deps", "-test", "-f", "{{with .Module}}{{if .Main}}{{$.ImportPath}} {{.Path}}{{end}}{{end}}", "./"+dir) //nolint:gosec // argv, no shell
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list -test %s: %w", dir, err)
	}
	dirs := map[string]bool{}
	for line := range strings.Lines(string(out)) {
		// A package built for a test reads "path [test] module".
		if fields := strings.Fields(line); len(fields) > 1 {
			dirs[cmp.Or(strings.TrimPrefix(strings.TrimPrefix(fields[0], fields[len(fields)-1]), "/"), ".")] = true
		}
	}
	return dirs, nil
}

// importsBeyond says whether the file imports a package outside its package's present dependencies:
// only the replay can compile that one.
func importsBeyond(file *ast.File, exports map[string]string) bool {
	return slices.ContainsFunc(file.Imports, func(spec *ast.ImportSpec) bool {
		imported, _ := strconv.Unquote(spec.Path.Value)
		return exports[imported] == "" && imported != "unsafe"
	})
}

// packageCompiler type-checks a package with one of its files replaced and gives the compiler's first
// error. It finds none in a package that does not compile as it stands or needs cgo: the replay judges it.
func packageCompiler(ctx context.Context, root, dir string) (func(name string, source []byte) error, error) {
	unjudged := func(string, []byte) error { return nil }
	cmd := exec.CommandContext(ctx, "go", "list", "-e", "-export", "-deps", "-json=ImportPath,Export,DepOnly,GoFiles,CgoFiles,Module", "./"+dir) //nolint:gosec // argv, no shell
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list %s: %w", dir, err)
	}
	type listed struct {
		ImportPath string   `json:"ImportPath"` //nolint:tagliatelle // go list wire format
		Export     string   `json:"Export"`     //nolint:tagliatelle // go list wire format
		DepOnly    bool     `json:"DepOnly"`    //nolint:tagliatelle // go list wire format
		GoFiles    []string `json:"GoFiles"`    //nolint:tagliatelle // go list wire format
		CgoFiles   []string `json:"CgoFiles"`   //nolint:tagliatelle // go list wire format
		Module     *struct {
			GoVersion string `json:"GoVersion"` //nolint:tagliatelle // go list wire format
		} `json:"Module"` //nolint:tagliatelle // go list wire format
	}
	exports, own := map[string]string{}, listed{}
	for decoder := json.NewDecoder(bytes.NewReader(out)); ; {
		var p listed
		if err := decoder.Decode(&p); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("go list %s: %w", dir, err)
		}
		exports[p.ImportPath] = p.Export
		if !p.DepOnly {
			own = p
		}
	}
	if len(own.GoFiles) == 0 || len(own.CgoFiles) > 0 {
		return unjudged, nil
	}
	fset, sources := token.NewFileSet(), map[string]*ast.File{}
	for _, name := range own.GoFiles {
		file, err := parser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(dir), name), nil, parser.SkipObjectResolution)
		if err != nil {
			return unjudged, nil //nolint:nilerr // the package does not compile as it stands
		}
		sources[name] = file
	}
	config := types.Config{Importer: importer.ForCompiler(fset, "gc", func(imported string) (io.ReadCloser, error) {
		return os.Open(exports[imported])
	})}
	if own.Module != nil && own.Module.GoVersion != "" {
		config.GoVersion = "go" + own.Module.GoVersion
	}
	checked := func(name string, file *ast.File) error {
		files := []*ast.File{file}
		for _, other := range own.GoFiles {
			if other != name {
				files = append(files, sources[other])
			}
		}
		_, err := config.Check(own.ImportPath, fset, files, nil)
		return err //nolint:wrapcheck // the compiler's own words
	}
	if first := own.GoFiles[0]; checked(first, sources[first]) != nil {
		return unjudged, nil //nolint:nilerr // the package does not compile as it stands
	}
	return func(name string, source []byte) error {
		if sources[name] == nil {
			return nil
		}
		file, err := parser.ParseFile(fset, name, source, parser.SkipObjectResolution)
		if err != nil {
			return err //nolint:wrapcheck // the compiler's own words
		}
		if importsBeyond(file, exports) {
			return nil
		}
		return checked(name, file)
	}, nil
}

// runPattern selects exactly the case: each -run level is anchored.
func runPattern(title string) string {
	parts := strings.Split(title, "/")
	for i, p := range parts {
		parts[i] = "^" + regexp.QuoteMeta(p) + "$"
	}
	return strings.Join(parts, "/")
}

// testEvent is one `go test -json` line; encoding/json matches test2json's
// capitalised keys case-insensitively.
type testEvent struct {
	Action string `json:"action"`
	Test   string `json:"test"`
	Output string `json:"output"`
	// OutputType is "error" on the first line a case reports with Error or Fatal.
	OutputType string `json:"outputType"`
}

type runner struct {
	root string
	env  []string
	// short runs the cases with -short, where one that skips is not replayed.
	short bool
	// bound is a mutated run's -timeout from its package's unmutated wall time (hungBound).
	bound func(unmutated time.Duration) time.Duration
	// cacheProg is the GOCACHEPROG argv of a mutated run without its own directory (serveCache);
	// empty, a mutated run builds into the shared cache.
	cacheProg []string
	// wide is how many mutated runs go side by side; 0 is one.
	wide int
}

// testRun is one `go test -json` run: each test's final action, the output, the run's wall
// time and whether its test binary ended itself at -timeout.
type testRun struct {
	actions map[string]string
	errors  []testError
	output  string
	wall    time.Duration
	hung    bool
}

// hungBound is how long a mutated run's test binary may run before it ends itself as hung: five
// times its package's unmutated run, plus ten seconds. The mutated binary runs the unmutated
// one's tests with one line changed, on the same machine under the same load, so a mutant that
// still finishes takes about as long; the ten seconds cover a run of milliseconds. Without it a
// mutant that loops runs to go test's own ten minutes and reads as no failure. A hung run is not
// witnessed: a witness proves itself by failing an assertion, and a hang is none. Its miss: a
// mutant that would have failed after the bound reads as hung, and its author picks a witness that
// fails within it.
func hungBound(unmutated time.Duration) time.Duration {
	return 5*unmutated + 10*time.Second
}

// timedOut opens what ends a binary past -timeout: the testing package's panic or, for a binary
// that hangs before its tests start (package init, TestMain), cmd/go's kill a minute later;
// test2json then reports only the package's fail, never the running test's.
var timedOut = []string{"panic: test timed out after ", "*** Test killed with "}

func (t testRun) failedWithin(title string) bool {
	for test, action := range t.actions {
		if action == "fail" && within(test, title) {
			return true
		}
	}
	return false
}

func within(test, title string) bool {
	return test == title || strings.HasPrefix(test, title+"/")
}

// testError is what a case reported with Error or Fatal, in the run's order.
type testError struct{ test, text string }

// labGitError opens an error of the fake HQ lab (internal/tools/lab_git_test.go): the run and the
// case's recording differ.
const labGitError = "lab git: "

var labGitErrorLine = regexp.MustCompile(`^\S+\.go:\d+: ` + regexp.QuoteMeta(labGitError))

// failure is what failed the case: its first assertion, or the panic that ended it. missed is true
// when the lab's recording failed it first: what a case asserts after that tells nothing about the
// mutation.
func (t testRun) failure(title string) (text string, missed bool) {
	var broken []string
	for _, e := range t.errors {
		if !within(e.test, title) {
			continue
		}
		if labGitErrorLine.MatchString(e.text) {
			broken, text = append(broken, e.test), cmp.Or(text, e.text)
			continue
		}
		if !slices.ContainsFunc(broken, func(b string) bool { return within(e.test, b) || within(b, e.test) }) {
			return e.text, false
		}
	}
	if len(broken) > 0 {
		return text, true
	}
	return panicLine.FindString(t.output), false
}

var panicLine = regexp.MustCompile(`(?m)^panic: .*$`)

// compilerError is the first compiler error the run printed, after ": ", or "".
func (t testRun) compilerError() string {
	if found := compilerLine.FindStringSubmatch(t.output); found != nil {
		return ": " + found[1]
	}
	return ""
}

var compilerLine = regexp.MustCompile(`(?m)^(?:[^\s:]*/)?([^\s/:]+\.go:\d+:\d+: .*)$`)

// runTail is a failed replay's last lines, said before the problems, which follow every tail where a red gate is read.
func runTail(where string, run testRun) string {
	return fmt.Sprintf("check-witness: the run of %s ended:\n%s\n", where, run.tail(15))
}

func (t testRun) tail(lines int) string {
	all := strings.Split(strings.TrimRight(t.output, "\n"), "\n")
	return strings.Join(all[max(0, len(all)-lines):], "\n")
}

// goTest runs one package's selected tests; with a cache directory, a mutated run's builds go
// there instead of the shared cache; a timeout of 0 leaves go test's default.
func (r runner) goTest(ctx context.Context, pkg, pattern, overlay, cache string, timeout time.Duration) (testRun, error) {
	// CI vets every package on main; a replay reads only its case's verdict.
	args := []string{"test", "-vet=off", "-count=1", "-json", "-run", pattern}
	if r.short {
		args = append(args, "-short")
	}
	if timeout > 0 {
		args = append(args, "-timeout", timeout.String())
	}
	if overlay != "" {
		// A mutant's build is read once and thrown away: without inlining it costs a third less.
		args = append(args, "-overlay", overlay, "-gcflags=-l")
	}
	cmd := exec.CommandContext(ctx, "go", append(args, pkg)...) //nolint:gosec // argv, no shell
	cmd.Dir, cmd.Env = r.root, r.env
	if len(r.cacheProg) > 0 && cache != "" {
		argv := make([]string, 0, len(r.cacheProg)+1)
		for _, arg := range append(slices.Clone(r.cacheProg), cache) {
			argv = append(argv, quoteArg(arg))
		}
		cmd.Env = append(slices.Clone(r.env), "GOCACHEPROG="+strings.Join(argv, " "))
	}
	started := time.Now()
	out, err := cmd.Output()
	wall := time.Since(started)
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		return testRun{}, fmt.Errorf("go test %s: %w", pkg, err)
	}
	run := testRun{actions: map[string]string{}, wall: wall}
	var text strings.Builder
	scanner := bufio.NewScanner(bytes.NewReader(out))
	scanner.Buffer(make([]byte, 1024*1024), 64*1024*1024)
	for scanner.Scan() {
		var event testEvent
		if json.Unmarshal(scanner.Bytes(), &event) != nil {
			text.Write(scanner.Bytes())
			text.WriteByte('\n')
			continue
		}
		text.WriteString(event.Output)
		if event.OutputType == "error" {
			run.errors = append(run.errors, testError{event.Test, strings.TrimSpace(event.Output)})
		}
		if event.Test != "" && (event.Action == "pass" || event.Action == "fail" || event.Action == "skip") {
			run.actions[event.Test] = event.Action
		}
	}
	if err := scanner.Err(); err != nil {
		return testRun{}, fmt.Errorf("go test %s output: %w", pkg, err)
	}
	run.output = text.String()
	run.hung = slices.ContainsFunc(timedOut, func(line string) bool { return strings.Contains(run.output, line) })
	return run, nil
}

// replay applies each witness to its owner in the working tree's build and
// requires the witnessed case, passing unmutated, to fail with the package
// built. A mutated run compiles the package with its other cases' bodies cut
// (otherCasesCut). A Go owner in the case's own package is mutated through
// -overlay, so the tree is never touched; any other owner is rewritten in the replay's
// copy of the tree and the case runs there, since a case that reads it from
// disk (a repository scan) never sees an overlay (WR-SCAN, WR-COPY).
func (r runner) replay(ctx context.Context, items []replayItem) (problems, notes []string, err error) {
	scratch, err := os.MkdirTemp("", "check-witness-")
	if err != nil {
		return nil, nil, fmt.Errorf("replay scratch: %w", err)
	}
	defer os.RemoveAll(scratch)
	// -overlay names a file by the path the go command resolves.
	if scratch, err = filepath.EvalSymlinks(scratch); err != nil {
		return nil, nil, fmt.Errorf("replay scratch: %w", err)
	}
	patterns := map[string][]string{}
	for _, item := range items {
		pkg := "./" + path.Dir(item.file)
		pattern := runPattern(item.title)
		if !slices.Contains(patterns[pkg], pattern) {
			patterns[pkg] = append(patterns[pkg], pattern)
		}
	}
	unmutated := map[string]testRun{}
	for _, pkg := range sortedKeys(patterns) {
		if unmutated[pkg], err = r.goTest(ctx, pkg, strings.Join(patterns[pkg], "|"), "", "", 0); err != nil {
			return nil, nil, err
		}
	}
	results, wait := r.replayAll(ctx, scratch, items, unmutated)
	defer wait()
	for _, result := range results {
		got := <-result
		if got.err != nil {
			return nil, nil, got.err
		}
		fmt.Fprint(os.Stderr, got.said)
		if got.problem != "" {
			problems = append(problems, got.problem)
		}
		if got.note != "" {
			notes = append(notes, got.note)
		}
	}
	return problems, notes, nil
}

// replayed is one witness's verdict: its problem, its note or neither, and what it says on stderr.
type replayed struct {
	problem, note, said string
	err                 error
}

// replayAll replays the items on r.wide workers and answers each item's result in the items' order.
// A worker keeps its overlay, caches and copy of the tree in a directory of its own (WR-WIDE). wait
// stops the workers and returns when none runs.
func (r runner) replayAll(ctx context.Context, scratch string, items []replayItem, unmutated map[string]testRun) (results []chan replayed, wait func()) {
	ctx, cancel := context.WithCancel(ctx)
	results = make([]chan replayed, len(items))
	next := make(chan int, len(items))
	for i := range items {
		results[i] = make(chan replayed, 1)
		next <- i
	}
	close(next)
	var workers sync.WaitGroup
	// A replay holds it to read; one that runs alone holds it to write.
	var alone sync.RWMutex
	for n := range min(max(1, r.wide), len(items)) {
		own := filepath.Join(scratch, fmt.Sprintf("worker-%d", n))
		workers.Go(func() {
			made := os.MkdirAll(own, 0o700)
			for i := range next {
				if made != nil {
					results[i] <- replayed{err: fmt.Errorf("replay scratch: %w", made)}
					continue
				}
				results[i] <- r.replayItem(ctx, own, items[i], unmutated["./"+path.Dir(items[i].file)], &alone)
			}
		})
	}
	return results, func() { cancel(); workers.Wait() }
}

// replayItem replays one witness in scratch, which no other replay uses meanwhile.
func (r runner) replayItem(ctx context.Context, scratch string, item replayItem, unmutated testRun, alone *sync.RWMutex) replayed {
	where := fmt.Sprintf("%s:%d: %s witness %q", item.file, item.line, item.title, item.text)
	switch unmutated.actions[item.title] {
	case "pass":
	case "skip":
		why := "the case skips"
		if r.short {
			why += " under -short"
		}
		return replayed{note: where + " not replayed: " + why + "."}
	case "":
		return replayed{
			problem: where + ": the unmutated run does not run the case" + unmutated.compilerError() + ".",
			said:    runTail(where, unmutated),
		}
	default:
		return replayed{problem: where + ": the case fails without the mutation."}
	}
	pkg, bound := "./"+path.Dir(item.file), r.bound(unmutated.wall)
	alone.RLock()
	run, err := r.mutated(ctx, scratch, pkg, item, bound)
	alone.RUnlock()
	if err == nil && run.hung && r.wide > 1 {
		// The bound comes from a run that had the machine to itself.
		alone.Lock()
		run, err = r.mutated(ctx, scratch, pkg, item, bound)
		alone.Unlock()
	}
	if err != nil {
		return replayed{err: err}
	}
	if run.hung {
		return replayed{problem: fmt.Sprintf(
			"%s is not witnessed: the mutation hangs the test binary past %s, which is no assertion.",
			where, bound.Round(time.Millisecond))}
	}
	if run.failedWithin(item.title) {
		failure, missed := run.failure(item.title)
		if missed {
			return replayed{problem: fmt.Sprintf(
				"%s is not witnessed: the lab's git recording failed the case before any assertion of it did (%s=live replays it on real git): %s",
				where, labGitEnv, failure)}
		}
		return replayed{said: fmt.Sprintf("check-witness: replayed red: %s by %s\n", where, cmp.Or(failure, "no message"))}
	}
	return replayed{
		problem: fmt.Sprintf(
			"%s is not witnessed: the mutation does not fail the case (a build error does not count)%s.", where, run.compilerError()),
		said: runTail(where, run),
	}
}

// freeCores is how many replays run at once: the processors the machine's load of the last minute
// leaves free, at least one. It is all of them on Linux, where a container reads its host's load.
func freeCores(ctx context.Context) int {
	out, err := exec.CommandContext(ctx, "sysctl", "-n", "vm.loadavg").Output()
	fields := strings.Fields(strings.Trim(string(out), "{} \n"))
	if err != nil || len(fields) == 0 {
		return runtime.NumCPU()
	}
	load, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return runtime.NumCPU()
	}
	return max(1, runtime.NumCPU()-int(load+0.5))
}

func (r runner) mutated(ctx context.Context, scratch, pkg string, item replayItem, bound time.Duration) (testRun, error) {
	cache, err := os.MkdirTemp(scratch, "cache-")
	if err != nil {
		return testRun{}, fmt.Errorf("replay cache: %w", err)
	}
	defer os.RemoveAll(cache)
	owner := filepath.Join(r.root, filepath.FromSlash(item.witness.owner))
	original, err := os.ReadFile(owner)
	if err != nil {
		return testRun{}, fmt.Errorf("replay owner: %w", err)
	}
	changed := bytes.Replace(original, []byte(item.witness.old), []byte(item.witness.next), 1)
	if strings.HasSuffix(owner, ".go") && path.Dir(item.witness.owner) == path.Dir(item.file) {
		overlay, err := r.overlay(scratch, item, map[string][]byte{owner: changed})
		if err != nil {
			return testRun{}, err
		}
		return r.goTest(ctx, pkg, runPattern(item.title), overlay, cache, bound)
	}
	tree, err := r.tree(scratch)
	if err != nil {
		return testRun{}, err
	}
	copied := filepath.Join(tree, filepath.FromSlash(item.witness.owner))
	info, err := os.Stat(copied)
	if err != nil {
		return testRun{}, fmt.Errorf("replay owner: %w", err)
	}
	if err := os.WriteFile(copied, changed, info.Mode().Perm()); err != nil {
		return testRun{}, fmt.Errorf("replay mutate owner: %w", err)
	}
	copyRunner := runner{root: tree, env: r.env, short: r.short, cacheProg: r.cacheProg, bound: r.bound}
	overlay, err := copyRunner.overlay(scratch, item, map[string][]byte{})
	if err != nil {
		return testRun{}, err
	}
	run, runErr := copyRunner.goTest(ctx, pkg, runPattern(item.title), overlay, cache, bound)
	if err := os.WriteFile(copied, original, info.Mode().Perm()); err != nil {
		return testRun{}, fmt.Errorf("replay restore %s: %w", item.witness.owner, err)
	}
	return run, runErr
}

// overlay writes the -overlay file of one mutated run: the given sources, by absolute path, and
// the case's package with its other cases cut.
func (r runner) overlay(scratch string, item replayItem, sources map[string][]byte) (string, error) {
	top, _, _ := strings.Cut(item.title, "/")
	cut, err := otherCasesCut(filepath.Join(r.root, filepath.FromSlash(path.Dir(item.file))), top)
	if err != nil {
		return "", fmt.Errorf("replay overlay: %w", err)
	}
	maps.Copy(sources, cut)
	replace := map[string]string{}
	for i, name := range sortedKeys(sources) {
		replace[name] = filepath.Join(scratch, fmt.Sprintf("overlay-%d.go", i))
		if err := os.WriteFile(replace[name], sources[name], 0o600); err != nil {
			return "", fmt.Errorf("replay overlay: %w", err)
		}
	}
	spec, err := json.Marshal(map[string]map[string]string{"Replace": replace})
	if err != nil {
		return "", fmt.Errorf("replay overlay: %w", err)
	}
	file := filepath.Join(scratch, "overlay.json")
	if err := os.WriteFile(file, spec, 0o600); err != nil {
		return "", fmt.Errorf("replay overlay: %w", err)
	}
	return file, nil
}

var testName = regexp.MustCompile(`\bTest\w+`)

// otherCasesCut returns dir's test files with every top-level case but top returning at once, each
// by its absolute path. The compiler drops what follows, and a mutated run of internal/tools, which
// holds over two thousand cases, compiles in half the time; the case under replay, the helpers and
// the line numbers stay. A case another function names, in code or in a string, stays whole: the
// replayed one may run it.
func otherCasesCut(dir, top string) (map[string][]byte, error) {
	names, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	sources, parsed, named := map[string][]byte{}, map[string]*ast.File{}, map[string]int{}
	for _, name := range names {
		src, err := os.ReadFile(name)
		if err != nil {
			return nil, err
		}
		file, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		sources[name], parsed[name] = src, file
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.Ident:
				named[n.Name]++
			case *ast.BasicLit:
				// A case runs another in a process of its own by "-test.run=^TestX$".
				for _, name := range testName.FindAllString(n.Value, -1) {
					named[name]++
				}
			}
			return true
		})
	}
	for name, file := range parsed {
		src, from := sources[name], 0
		var out []byte
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil || !isTestFunc(fn) || fn.Name.Name == top || named[fn.Name.Name] > 1 {
				continue
			}
			at := fset.Position(fn.Body.Lbrace).Offset + 1
			out = append(append(out, src[from:at]...), " if true { return };"...)
			from = at
		}
		if from == 0 {
			delete(sources, name)
			continue
		}
		sources[name] = append(out, src[from:]...)
	}
	return sources, nil
}

// tree is a worker's copy of the working tree, made at its first owner
// rewritten on disk and reused by its later ones: a replay never writes the
// checkout, so an edit saved while it runs is never lost (WR-COPY). The copy
// takes every file but the repository's own .git, which it points at for the
// scans that ask git which files are tracked, and links each node_modules,
// which nothing mutates.
func (r runner) tree(scratch string) (string, error) {
	tree := filepath.Join(scratch, "tree")
	if _, err := os.Stat(tree); err == nil {
		return tree, nil
	}
	started := time.Now()
	files, err := copyTree(r.root, tree)
	if err != nil {
		return "", fmt.Errorf("replay copy of the tree: %w", err)
	}
	fmt.Fprintf(os.Stderr, "check-witness: copied the tree for the on-disk witnesses: %d files in %s\n",
		files, time.Since(started).Round(time.Millisecond))
	return tree, nil
}

func copyTree(root, tree string) (int, error) {
	files := 0
	err := filepath.WalkDir(root, func(src string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, src)
		if err != nil {
			return err
		}
		dst := filepath.Join(tree, rel)
		switch {
		case rel == ".git":
			if d.IsDir() {
				return writeGitPointer(src, dst, filepath.SkipDir)
			}
			gitDir, err := gitDirOf(root, src)
			if err != nil {
				return err
			}
			return writeGitPointer(gitDir, dst, nil)
		case d.IsDir() && d.Name() == "node_modules":
			if err := os.Symlink(src, dst); err != nil {
				return err
			}
			return filepath.SkipDir
		case d.IsDir():
			return os.MkdirAll(dst, 0o755)
		case d.Type()&os.ModeSymlink != 0:
			target, err := os.Readlink(src)
			if err != nil {
				return err
			}
			return os.Symlink(target, dst)
		case !d.Type().IsRegular():
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		body, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		files++
		// The copy is the replay's own: writable whatever the checkout's mode.
		return os.WriteFile(dst, body, info.Mode().Perm()|0o200)
	})
	return files, err
}

// gitDirOf reads the gitdir a worktree's .git file names.
func gitDirOf(root, dotGit string) (string, error) {
	body, err := os.ReadFile(dotGit)
	if err != nil {
		return "", err
	}
	dir, ok := strings.CutPrefix(strings.TrimSpace(string(body)), "gitdir: ")
	if !ok {
		return "", fmt.Errorf("%s names no gitdir", dotGit)
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(root, dir)
	}
	return dir, nil
}

func writeGitPointer(gitDir, dst string, then error) error {
	if err := os.WriteFile(dst, []byte("gitdir: "+gitDir+"\n"), 0o600); err != nil {
		return err
	}
	return then
}

// repo reads revisions through git.
type repo struct{ root string }

// here is the repository of the working directory.
func here(ctx context.Context) (repo, error) {
	top, err := exec.CommandContext(ctx, "git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return repo{}, fmt.Errorf("repository root: %w", err)
	}
	return repo{root: strings.TrimSpace(string(top))}, nil
}

// command is git with argv in the repository; no shell parses it.
func (g repo) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = g.root
	return cmd
}

func (g repo) git(ctx context.Context, args ...string) (string, error) {
	cmd := g.command(ctx, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// blobs reads `<rev>:<path>` specs (`:<path>` is the index) in one process;
// missing specs are absent from the result.
func (g repo) blobs(ctx context.Context, specs []string) (map[string][]byte, error) {
	found := map[string][]byte{}
	if len(specs) == 0 {
		return found, nil
	}
	cmd := g.command(ctx, "cat-file", "--batch")
	cmd.Stdin = strings.NewReader(strings.Join(specs, "\n") + "\n")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git cat-file: %w", err)
	}
	for _, spec := range specs {
		end := bytes.IndexByte(out, '\n')
		if end < 0 {
			return nil, fmt.Errorf("git cat-file: truncated output at %s", spec)
		}
		answer := string(out[:end])
		out = out[end+1:]
		// A path may hold spaces, so the answer for a missing one is matched whole.
		if answer == spec+" missing" {
			continue
		}
		header := strings.Fields(answer)
		if len(header) != 3 {
			return nil, fmt.Errorf("git cat-file: %q for %s", answer, spec)
		}
		size, err := strconv.Atoi(header[2])
		if err != nil || size+1 > len(out) {
			return nil, fmt.Errorf("git cat-file: bad header %q", header)
		}
		found[spec] = out[:size]
		out = out[size+1:]
	}
	return found, nil
}

func (g repo) changed(ctx context.Context, args ...string) ([]string, error) {
	out, err := g.git(ctx, append([]string{"diff", "--name-only", "--no-renames", "-z"}, args...)...)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(strings.Split(out, "\x00"), func(s string) bool { return s == "" }), nil
}

// unitKeys reads the tracked sentence lists from the range's head revision.
func (g repo) unitKeys(ctx context.Context, head string) (map[string]bool, error) {
	out, err := g.git(ctx, "ls-tree", "-r", "--name-only", "-z", head)
	if err != nil {
		return nil, fmt.Errorf("list unit files: %w", err)
	}
	var files, specs []string
	for file := range strings.SplitSeq(out, "\x00") {
		if strings.HasSuffix(file, "_SENTENCES.md") {
			files = append(files, file)
			specs = append(specs, head+":"+file)
		}
	}
	blobs, err := g.blobs(ctx, specs)
	if err != nil {
		return nil, fmt.Errorf("read unit files: %w", err)
	}
	lists := make(map[string][]byte, len(files))
	for _, file := range files {
		data, ok := blobs[head+":"+file]
		if !ok {
			return nil, fmt.Errorf("read unit file %s at %s: missing blob", file, head)
		}
		lists[file] = data
	}
	keys := map[string]bool{}
	for _, id := range unit.ReadIDs(lists) {
		keys[unit.IDKey(id.ID)] = true
	}
	return keys, nil
}

func isTestFile(file string) bool { return strings.HasSuffix(file, "_test.go") }

// sides parses the touched test files at both revisions (prefixes like "HEAD:" or ":").
func (g repo) sides(ctx context.Context, files []string, basePrefix, headPrefix string) (base, head map[string]testFile, err error) {
	var specs []string
	for _, file := range files {
		if isTestFile(file) {
			if basePrefix != "" {
				specs = append(specs, basePrefix+file)
			}
			specs = append(specs, headPrefix+file)
		}
	}
	sources, err := g.blobs(ctx, specs)
	if err != nil {
		return nil, nil, err
	}
	parse := func(prefix string) (map[string]testFile, error) {
		parsed := map[string]testFile{}
		for _, file := range files {
			src, ok := sources[prefix+file]
			if prefix == "" || !ok || !isTestFile(file) {
				continue
			}
			f, err := collectCases(file, src)
			if err != nil {
				return nil, err
			}
			parsed[file] = f
		}
		return parsed, nil
	}
	if base, err = parse(basePrefix); err != nil {
		return nil, nil, err
	}
	if head, err = parse(headPrefix); err != nil {
		return nil, nil, err
	}
	return base, head, nil
}

// readOwners reads at head every owner that check asks for, in one git process: all owners
// of the touched tests, and the touched owners of the others.
func (g repo) readOwners(ctx context.Context, head string, in input) (func(string) ([]byte, bool), error) {
	specs := map[string]bool{}
	for _, group := range []struct {
		files map[string]testFile
		all   bool
	}{{in.head, true}, {in.witnessed, false}} {
		for _, file := range group.files {
			for _, c := range file.cases {
				for _, text := range c.own {
					if w, ok := parseWitness(text); ok && w.local() && (group.all || in.touched[w.owner]) {
						specs[head+":"+w.owner] = true
					}
				}
			}
		}
	}
	found, err := g.blobs(ctx, sortedKeys(specs))
	if err != nil {
		return nil, err
	}
	return func(owner string) ([]byte, bool) {
		src, ok := found[head+":"+owner]
		return src, ok
	}, nil
}

// span reads a range: base is the merge base of the given base and head; vias are the
// revisions inside it that earlier pushes ended on.
func (g repo) span(ctx context.Context, baseRef, headRef string, vias ...string) (input, string, error) {
	headOut, err := g.git(ctx, "rev-parse", "--verify", headRef+"^{commit}")
	if err != nil {
		return input{}, "", err
	}
	head := strings.TrimSpace(headOut)
	baseOut, err := g.git(ctx, "merge-base", baseRef, head)
	if err != nil {
		return input{}, "", err
	}
	base := strings.TrimSpace(baseOut)
	files, err := g.changed(ctx, base, head)
	if err != nil {
		return input{}, "", err
	}
	in := input{touched: map[string]bool{}, drops: true}
	for _, file := range files {
		in.touched[file] = true
	}
	if in.base, in.head, err = g.sides(ctx, files, base+":", head+":"); err != nil {
		return input{}, "", err
	}
	if in.witnessed, err = g.witnessedElsewhere(ctx, head, in); err != nil {
		return input{}, "", err
	}
	if in.owner, err = g.readOwners(ctx, head, in); err != nil {
		return input{}, "", err
	}
	if in.commits, err = g.commits(ctx, base, head); err != nil {
		return input{}, "", err
	}
	in.viaHead = map[string]testFile{}
	for _, via := range vias {
		changed, err := g.changed(ctx, base, via)
		if err != nil {
			return input{}, "", fmt.Errorf("via %s: %w", via, err)
		}
		atVia, atHead, err := g.sides(ctx, changed, via+":", head+":")
		if err != nil {
			return input{}, "", fmt.Errorf("via %s: %w", via, err)
		}
		in.vias = append(in.vias, atVia)
		maps.Copy(in.viaHead, atHead)
		maps.DeleteFunc(in.viaHead, func(file string, _ testFile) bool { return in.touched[file] })
	}
	return in, head, nil
}

// witnessedElsewhere parses the untouched test files at head with a witness line that names a
// touched owner. The line is matched as collectCases reads it, which then finds its case.
func (g repo) witnessedElsewhere(ctx context.Context, head string, in input) (map[string]testFile, error) {
	cmd := g.command(ctx, "grep", "-azF", "--no-color", "--no-column", "--no-line-number", "-e", "witness: ", head, "--", "*_test.go")
	out, err := cmd.Output()
	var exitErr *exec.ExitError
	if err != nil && (!errors.As(err, &exitErr) || exitErr.ExitCode() != 1) {
		return nil, fmt.Errorf("git grep witnesses: %w", err)
	}
	specs := map[string]bool{}
	for len(out) > 0 {
		spec, tail, ok := bytes.Cut(out, []byte{0})
		if !ok {
			return nil, errors.New("git grep witnesses: missing file name")
		}
		line, rest, _ := bytes.Cut(tail, []byte{'\n'})
		out = rest
		file := strings.TrimPrefix(string(spec), head+":")
		if in.touched[file] || specs[string(spec)] {
			continue
		}
		comment, ok := strings.CutPrefix(strings.TrimSpace(strings.ReplaceAll(string(line), "\r", "")), "//")
		if !ok {
			continue
		}
		text, ok := strings.CutPrefix(strings.TrimLeft(comment, " \t"), "witness: ")
		if w, valid := parseWitness(text); ok && valid && in.touched[w.owner] {
			specs[string(spec)] = true
		}
	}
	sources, err := g.blobs(ctx, sortedKeys(specs))
	if err != nil {
		return nil, err
	}
	files := map[string]testFile{}
	for spec, src := range sources {
		file := strings.TrimPrefix(spec, head+":")
		parsed, err := collectCases(file, src)
		if err != nil {
			return nil, err
		}
		for _, c := range parsed.cases {
			for _, text := range c.own {
				if w, ok := parseWitness(text); ok && in.touched[w.owner] {
					files[file] = parsed
				}
			}
		}
	}
	return files, nil
}

func (g repo) commits(ctx context.Context, base, head string) ([]commit, error) {
	// Whole message lines, not git's trailer block: zcp commits follow their
	// Drops-test lines with a paragraph saying why.
	out, err := g.git(ctx, "log", "--format=%x1e%H%n%B", base+".."+head)
	if err != nil {
		return nil, err
	}
	var commits []commit
	for _, entry := range strings.Split(out, "\x1e")[1:] {
		lines := strings.Split(strings.TrimRight(entry, "\n"), "\n")
		c := commit{sha: lines[0]}
		for _, line := range lines[1:] {
			if strings.HasPrefix(line, "Drops-test: ") || strings.HasPrefix(line, "Drops-test-file: ") {
				c.trailers = append(c.trailers, strings.TrimRight(line, " \t\r"))
			}
		}
		for _, line := range c.trailers {
			value, ok := strings.CutPrefix(line, "Drops-test: ")
			if !ok {
				continue
			}
			if strings.HasSuffix(value, " — reworded") && c.added == nil {
				if c.added, c.removed, err = g.changedCaseWitnesses(ctx, c.sha); err != nil {
					return nil, err
				}
			}
			if !c.legacy {
				c.legacy = g.command(ctx, "merge-base", "--is-ancestor", c.sha, bareDropsCutoff).Run() == nil
			}
		}
		commits = append(commits, c)
	}
	return commits, nil
}

// changedCaseWitnesses collects witnesses on added cases and witnesses by
// title on removed cases, using the commit's parent for the latter.
func (g repo) changedCaseWitnesses(ctx context.Context, sha string) (map[string]bool, map[string][]string, error) {
	out, err := g.git(ctx, "diff-tree", "--root", "--no-commit-id", "-r", "--name-only", "--no-renames", "-z", sha)
	if err != nil {
		return nil, nil, err
	}
	files := strings.Split(out, "\x00")
	parent, current, err := g.sides(ctx, files, sha+"^:", sha+":")
	if err != nil {
		return nil, nil, err
	}
	before := titles(parent)
	added := map[string]bool{}
	for _, f := range current {
		for _, c := range f.cases {
			if !c.suite && !before[c.title] {
				for _, w := range c.witnesses {
					added[w] = true
				}
			}
		}
	}
	after := titles(current)
	removed := map[string][]string{}
	for _, f := range parent {
		for _, c := range f.cases {
			if !after[c.title] {
				removed[c.title] = append(removed[c.title], c.witnesses...)
			}
		}
	}
	return added, removed, nil
}

// replayable refuses a replay whose files differ from the pushed revision:
// the replay builds the working tree.
func (g repo) replayable(ctx context.Context, head string, items []replayItem) error {
	paths := make([]string, 0, 2*len(items))
	for _, item := range items {
		paths = append(paths, item.file, item.witness.owner)
	}
	if out, err := g.git(ctx, append([]string{"diff", "--name-only", head, "--"}, paths...)...); err != nil || out != "" {
		if err != nil {
			return err
		}
		return fmt.Errorf("witness replay builds the working tree, which differs from %.12s in: %s",
			head, strings.Join(strings.Fields(out), " "))
	}
	return nil
}

const usage = "usage: check-witness --base <rev> [--head <rev>] [--via <rev>]... [--compile] [--replay] [--units]\n" +
	"       check-witness replay <test file>[:<line of a witness comment>] [<test file>[:<line>]]"

// labGitEnv chooses the fake HQ lab's git (internal/tools/lab_git_test.go).
const labGitEnv = "ZCP_LAB_GIT"

// replay runs the items' cases under their mutations in the repository's working tree; short runs
// them with -short.
func (g repo) replay(ctx context.Context, items []replayItem, short bool) (problems, notes []string, err error) {
	if len(items) == 0 {
		return nil, nil, nil
	}
	// Read before the replay's own runs load the machine.
	wide := freeCores(ctx)
	local, err := g.git(ctx, "rev-parse", "--local-env-vars")
	if err != nil {
		return nil, nil, err
	}
	// Tests create their own repositories; a hook's GIT_DIR would point them at ours.
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains(strings.Fields(local), name)
	})
	// A case under a mutation never writes its recording.
	if os.Getenv(labGitEnv) == "record" {
		env = append(env, labGitEnv+"=replay")
	}
	cacheProg, err := mutantCache(ctx, env)
	if err != nil {
		return nil, nil, err
	}
	return runner{root: g.root, env: env, short: short, cacheProg: cacheProg, bound: hungBound, wide: wide}.replay(ctx, items)
}

// replayFiles replays the witness comments at the given lines of each named test file, or all of them
// where it gives none, read with their owners from disk (WR-FILE, WR-ONE). Files are relative to the
// repository's root; caught counts the witnesses whose mutation failed the case.
func (g repo) replayFiles(ctx context.Context, files map[string][]int) (caught int, problems []string, err error) {
	in := input{head: map[string]testFile{}, owner: func(owner string) ([]byte, bool) {
		src, err := os.ReadFile(filepath.Join(g.root, filepath.FromSlash(owner)))
		return src, err == nil
	}}
	for _, file := range sortedKeys(files) {
		if !isTestFile(file) {
			return 0, nil, fmt.Errorf("%s is not a _test.go file", file)
		}
		src, err := os.ReadFile(filepath.Join(g.root, filepath.FromSlash(file)))
		if err != nil {
			return 0, nil, fmt.Errorf("test file: %w", err)
		}
		parsed, err := collectCases(file, src)
		if err != nil {
			return 0, nil, err
		}
		if lines := files[file]; len(lines) > 0 {
			if parsed, err = parsed.only(file, lines); err != nil {
				return 0, nil, err
			}
		}
		in.head[file] = parsed
		if parsed.live {
			problems = append(problems, file+": not replayed: a plain go test never runs a file behind the build tag "+strings.Join(liveTags, " or ")+".")
		} else if len(parsed.witnessLines()) == 0 {
			problems = append(problems, file+": no case has a witness line.")
		}
	}
	items := slices.DeleteFunc(newWitnesses(in), func(item replayItem) bool { return in.witnessProblem(item.text) != "" })
	// The files are their own base: only their witness lines are judged.
	in.base = in.head
	problems = append(problems, check(in)...)
	unbuilt, items, err := unbuildable(ctx, g.root, items)
	problems = append(problems, unbuilt...)
	if err != nil {
		return 0, problems, err
	}
	missed, skipped, err := g.replay(ctx, items, false)
	return len(items) - len(missed) - len(skipped), slices.Concat(problems, missed, skipped), err
}

var lineSuffix = regexp.MustCompile(`:(\d+)$`)

// runReplay is the replay command: the named files, relative to the working directory, or one witness
// comment of each by its line.
func runReplay(ctx context.Context, g repo, args []string) (int, error) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return 2, errors.New(usage)
	}
	files := map[string][]int{}
	for _, arg := range args {
		var selected []int
		if at := lineSuffix.FindStringSubmatchIndex(arg); at != nil {
			line, err := strconv.Atoi(arg[at[2]:at[3]])
			if err != nil {
				return 1, fmt.Errorf("line of %s: %w", arg, err)
			}
			selected, arg = []int{line}, arg[:at[0]]
		}
		abs, err := filepath.Abs(arg)
		if err != nil {
			return 1, fmt.Errorf("test file %s: %w", arg, err)
		}
		// Git prints its root with symlinks resolved.
		if abs, err = filepath.EvalSymlinks(abs); err != nil {
			return 1, fmt.Errorf("test file %s: %w", arg, err)
		}
		file, err := filepath.Rel(g.root, abs)
		if err != nil || !filepath.IsLocal(file) {
			return 1, fmt.Errorf("test file %s is outside the repository %s", arg, g.root)
		}
		file = filepath.ToSlash(file)
		lines, named := files[file]
		if named && (len(lines) == 0) != (len(selected) == 0) {
			return 1, fmt.Errorf("%s is named with a line and without one: keep one form", file)
		}
		files[file] = append(lines, selected...)
	}
	caught, problems, err := g.replayFiles(ctx, files)
	for _, line := range problems {
		fmt.Fprintln(os.Stderr, line)
	}
	if err != nil {
		return 1, err
	}
	fmt.Fprintf(os.Stderr, "check-witness: %d witnesses caught, %d problems\n", caught, len(problems))
	if len(problems) > 0 {
		return 1, nil
	}
	return 0, nil
}

// run reads ctx, cancelled on SIGINT or SIGTERM, so an in-place mutation is restored before exit.
func run(ctx context.Context) (int, error) {
	if len(os.Args) > 1 && os.Args[1] == "replay" {
		g, err := here(ctx)
		if err != nil {
			return 1, err
		}
		return runReplay(ctx, g, os.Args[2:])
	}
	baseRef := flag.String("base", "", "check the range from the merge base of this revision to --head")
	headRef := flag.String("head", "HEAD", "the range's last revision")
	doCompile := flag.Bool("compile", false, "require new witnesses' mutations to compile, without running a test")
	doReplay := flag.Bool("replay", false, "replay new witnesses of short tests")
	doUnits := flag.Bool("units", false, "require new untagged cases to map to a unit ID")
	var vias []string
	flag.Func("via", "a revision inside the range an earlier push ended on; a case it held needs a drop trailer too (repeatable)",
		func(rev string) error { vias = append(vias, rev); return nil })
	flag.Parse()
	if flag.NArg() != 0 || *baseRef == "" {
		return 2, errors.New(usage)
	}
	g, err := here(ctx)
	if err != nil {
		return 1, err
	}
	in, head, err := g.span(ctx, *baseRef, *headRef, vias...)
	if err != nil {
		return 1, err
	}
	if *doUnits {
		if in.unitKeys, err = g.unitKeys(ctx, head); err != nil {
			return 1, fmt.Errorf("unit admission: %w", err)
		}
	}
	problems := check(in)
	// What is known is said even when a later step cannot run.
	defer func() {
		for _, problem := range problems {
			fmt.Fprintln(os.Stderr, problem)
		}
	}()
	var items []replayItem
	if *doCompile || *doReplay {
		// One that does not apply is a problem already.
		items = slices.DeleteFunc(newWitnesses(in), func(item replayItem) bool { return in.witnessProblem(item.text) != "" })
		if err := g.replayable(ctx, head, items); err != nil {
			return 1, err
		}
		var unbuilt []string
		if unbuilt, items, err = unbuildable(ctx, g.root, items); err != nil {
			return 1, err
		}
		problems = append(problems, unbuilt...)
	}
	if *doReplay {
		missed, notes, err := g.replay(ctx, items, true)
		if err != nil {
			return 1, err
		}
		problems = append(problems, missed...)
		for _, note := range notes {
			fmt.Fprintln(os.Stderr, "check-witness: "+note)
		}
	}
	if len(problems) > 0 {
		return 1, nil
	}
	fmt.Fprintf(os.Stderr, "check-witness: %d touched test files; added cases carry witnesses that apply.\n", len(in.head))
	return 0, nil
}

// mutantCache is the GOCACHEPROG argv prefix that keeps mutated builds out of the shared cache:
// this program, serving that cache read-only. With the cache off there is nothing to keep clean.
func mutantCache(ctx context.Context, env []string) ([]string, error) {
	cmd := exec.CommandContext(ctx, "go", "env", "GOCACHE")
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go env GOCACHE: %w", err)
	}
	shared := strings.TrimSpace(string(out))
	if shared == "" || shared == "off" {
		return nil, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("replay cache program: %w", err)
	}
	return []string{exe, cacheProgFlag, shared}, nil
}

// cacheProgFlag makes this program the GOCACHEPROG of one mutated run (serveCache).
const cacheProgFlag = "--cacheprog"

// cacheRequest and cacheResponse are the GOCACHEPROG protocol's messages (cmd/go/internal/cacheprog),
// whose names are the go command's.
//
//nolint:tagliatelle // the go command's wire names
type cacheRequest struct {
	ID       int64  `json:"ID"`
	Command  string `json:"Command"`
	ActionID []byte `json:"ActionID"`
	OutputID []byte `json:"OutputID"`
	BodySize int64  `json:"BodySize"`
}

//nolint:tagliatelle // the go command's wire names
type cacheResponse struct {
	ID            int64      `json:"ID"`
	Err           string     `json:"Err,omitempty"`
	KnownCommands []string   `json:"KnownCommands,omitempty"`
	Miss          bool       `json:"Miss,omitempty"`
	OutputID      []byte     `json:"OutputID,omitempty"`
	Size          int64      `json:"Size,omitempty"`
	Time          *time.Time `json:"Time,omitempty"`
	DiskPath      string     `json:"DiskPath,omitempty"`
}

type cacheEntry struct {
	output []byte
	size   int64
	at     time.Time
	path   string
}

// serveCache is the build cache of one mutated run: it reads the shared cache (the go command's
// own directory format) and keeps every put in own, which the replay removes when the run ends.
// A mutant's packages (about 100 MB per replay of internal/tools) never enter the cache every
// later build reads, while everything the mutation leaves alone still comes from it.
func serveCache(shared, own string, in io.Reader, out io.Writer) error {
	w := bufio.NewWriter(out)
	enc := json.NewEncoder(w)
	reply := func(res cacheResponse) error {
		if err := enc.Encode(res); err != nil {
			return err
		}
		return w.Flush()
	}
	if err := reply(cacheResponse{KnownCommands: []string{"get", "put", "close"}}); err != nil {
		return err
	}
	puts := map[string]cacheEntry{}
	lines := bufio.NewReaderSize(in, 1<<20)
	// The go command writes each request as a JSON line and a put's body as one base64 JSON string
	// line after it; blank lines separate them.
	next := func() ([]byte, error) {
		for {
			line, err := lines.ReadBytes('\n')
			if line = bytes.TrimSpace(line); len(line) > 0 || err != nil {
				return line, err
			}
		}
	}
	for {
		var req cacheRequest
		line, err := next()
		if len(line) == 0 && errors.Is(err, io.EOF) {
			return nil
		}
		if err := json.Unmarshal(line, &req); err != nil {
			return fmt.Errorf("cache request: %w", err)
		}
		res := cacheResponse{ID: req.ID}
		switch req.Command {
		case "get":
			entry, ok := puts[hex.EncodeToString(req.ActionID)]
			if !ok {
				entry, ok = sharedEntry(shared, req.ActionID)
			}
			if !ok {
				res.Miss = true
				break
			}
			res.OutputID, res.Size, res.Time, res.DiskPath = entry.output, entry.size, &entry.at, entry.path
		case "put":
			var body []byte
			if req.BodySize > 0 {
				line, _ := next()
				if len(line) < 2 || line[0] != '"' || line[len(line)-1] != '"' {
					return fmt.Errorf("cache put body: not a JSON string")
				}
				body = make([]byte, base64.StdEncoding.DecodedLen(len(line)-2))
				n, err := base64.StdEncoding.Decode(body, line[1:len(line)-1])
				if err != nil {
					return fmt.Errorf("cache put body: %w", err)
				}
				body = body[:n]
			}
			if int64(len(body)) != req.BodySize {
				res.Err = fmt.Sprintf("put body is %d bytes, want %d", len(body), req.BodySize)
				break
			}
			file := filepath.Join(own, hex.EncodeToString(req.OutputID)+"-d")
			if err := os.WriteFile(file, body, 0o600); err != nil {
				res.Err = err.Error()
				break
			}
			puts[hex.EncodeToString(req.ActionID)] = cacheEntry{req.OutputID, req.BodySize, time.Now(), file}
			res.DiskPath = file
		case "close":
			return reply(res)
		default:
			res.Err = "unknown command " + req.Command
		}
		if err := reply(res); err != nil {
			return err
		}
	}
}

// sharedEntry reads an action's entry in the go command's cache directory: the index file
// "<dir>/<aa>/<action>-a" holds "v1 <action> <output> <size> <unixnano>", the output is
// "<dir>/<oo>/<output>-d". Anything else, or an output trimmed meanwhile, is a miss.
func sharedEntry(dir string, action []byte) (cacheEntry, bool) {
	id := hex.EncodeToString(action)
	if len(id) < 2 {
		return cacheEntry{}, false
	}
	data, err := os.ReadFile(filepath.Join(dir, id[:2], id+"-a"))
	if err != nil {
		return cacheEntry{}, false
	}
	fields := strings.Fields(string(data))
	if len(fields) != 5 || fields[0] != "v1" || fields[1] != id || len(fields[2]) < 2 {
		return cacheEntry{}, false
	}
	output, err := hex.DecodeString(fields[2])
	size, sizeErr := strconv.ParseInt(fields[3], 10, 64)
	nano, nanoErr := strconv.ParseInt(fields[4], 10, 64)
	if err != nil || sizeErr != nil || nanoErr != nil {
		return cacheEntry{}, false
	}
	file := filepath.Join(dir, fields[2][:2], fields[2]+"-d")
	if info, err := os.Stat(file); err != nil || info.Size() != size {
		return cacheEntry{}, false
	}
	return cacheEntry{output, size, time.Unix(0, nano), file}, true
}

// quoteArg quotes one GOCACHEPROG field for the go command's split (no escapes inside quotes).
func quoteArg(s string) string {
	if !strings.Contains(s, "'") {
		return "'" + s + "'"
	}
	return "\"" + s + "\""
}

func main() {
	if len(os.Args) == 4 && os.Args[1] == cacheProgFlag {
		if err := serveCache(os.Args[2], os.Args[3], os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "check-witness: "+err.Error())
			os.Exit(1)
		}
		os.Exit(0)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code, err := run(ctx)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "check-witness: "+err.Error())
	}
	os.Exit(code)
}
