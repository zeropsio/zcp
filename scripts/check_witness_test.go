package main

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// non-parallel: the git seam cases share one fixture repository and move its
// HEAD and index; the replay cases share one fixture module.

var fixtures string

func TestMain(m *testing.M) {
	// A mutated run starts this binary as its GOCACHEPROG; it records the puts it kept.
	if len(os.Args) == 4 && os.Args[1] == cacheProgFlag {
		err := serveCache(os.Args[2], os.Args[3], os.Stdin, os.Stdout)
		if record := os.Getenv("CHECK_WITNESS_TEST_PUTS"); record != "" {
			entries, _ := os.ReadDir(os.Args[3])
			_ = os.WriteFile(record, []byte(strconv.Itoa(len(entries))), 0o600)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	dir, err := os.MkdirTemp("", "check-witness-test-")
	if err == nil {
		// go resolves a module's files through symlinks (macOS's /var is /private/var), and an
		// overlay names a file by the path go resolves: a symlinked fixture is never mutated.
		dir, err = filepath.EvalSymlinks(dir)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fixtures = dir
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func parsed(t *testing.T, sources map[string]string) map[string]testFile {
	t.Helper()
	files := map[string]testFile{}
	for file, src := range sources {
		f, err := collectCases(file, []byte(src))
		if err != nil {
			t.Fatal(err)
		}
		files[file] = f
	}
	return files
}

func owners(sources map[string]string) func(string) ([]byte, bool) {
	return func(owner string) ([]byte, bool) {
		src, ok := sources[owner]
		return []byte(src), ok
	}
}

func problemWith(problems []string, text string) bool {
	return slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, text) })
}

const ownerSource = "package calc\n\nfunc Double(n int) int { return n * 2 }\n"

// witness: scripts/check-witness.go | if !c.suite && len(c.witnesses) == 0 && !before[c.title] { → if false {
func TestCheck_AddedCaseWithoutWitness_Fails(t *testing.T) {
	base := "package calc\n\nimport \"testing\"\n\nfunc TestOld(t *testing.T) {}\n"
	head := base + "\nfunc TestNew(t *testing.T) {}\n"
	problems := check(input{
		base:  parsed(t, map[string]string{"calc/calc_test.go": base}),
		head:  parsed(t, map[string]string{"calc/calc_test.go": head}),
		owner: owners(map[string]string{"calc/calc.go": ownerSource}),
	})
	if !problemWith(problems, "calc/calc_test.go:7: added case TestNew has no") || problemWith(problems, "added case TestOld") {
		t.Fatalf("want only TestNew reported as an added case without a witness, got %q", problems)
	}
}

// witness: scripts/check-witness.go | if strings.HasPrefix(text, "witness: ") { → if pos.Column == 1 && strings.HasPrefix(text, "witness: ") {
func TestCheck_WRPlacement_UnclaimedWitnessNamesItsLine(t *testing.T) {
	const file = "calc/calc_test.go"
	const src = `package calc
import "testing"
// witness: calc/calc.go | return n * 2 → return n * 3
func TestDouble(t *testing.T) {
	%s
	// witness: calc/calc.go | n * 2 → n + n
	%s
}
`
	for _, tt := range []struct {
		before, after string
		wantProblems  int
	}{
		{"_ = []int{", "1, 2}", 1},
		{"name := \"one\"", "t.Run(name, func(t *testing.T) {})", 1},
		{"", "t.Run(\"one\", func(t *testing.T) {})", 0},
	} {
		head := parsed(t, map[string]string{file: fmt.Sprintf(src, tt.before, tt.after)})
		problems := check(input{base: head, head: head, owner: owners(map[string]string{"calc/calc.go": ownerSource})})
		if len(problems) != tt.wantProblems || (len(problems) > 0 && !problemWith(problems, file+":6:")) {
			t.Errorf("witness above %q: want %d problems on line 6, got %q", tt.after, tt.wantProblems, problems)
		}
	}
}

// witness: scripts/check-witness.go | if count != 1 { → if count < 1 {
func TestCheck_WitnessOldTextTwiceInOwner_Fails(t *testing.T) {
	head := "package calc\n\nimport \"testing\"\n\n// witness: calc/calc.go | return 1 → return 2\nfunc TestOne(t *testing.T) {}\n"
	problems := check(input{
		base:  map[string]testFile{},
		head:  parsed(t, map[string]string{"calc/calc_test.go": head}),
		owner: owners(map[string]string{"calc/calc.go": "package calc\n\nfunc A() int { return 1 }\nfunc B() int { return 1 }\n"}),
	})
	if !problemWith(problems, "old text occurs 2 times in calc/calc.go, not exactly once") {
		t.Fatalf("want the twice-occurring old text refused, got %q", problems)
	}
}

// witness: scripts/check-witness.go | if nonOwnerPath.MatchString(w.owner) { → if false {
func TestCheck_WitnessOwnerIsTestFile_Fails(t *testing.T) {
	head := "package calc\n\nimport \"testing\"\n\n// witness: calc/other_test.go | want := 2 → want := 3\nfunc TestOne(t *testing.T) {}\n"
	problems := check(input{
		base:  map[string]testFile{},
		head:  parsed(t, map[string]string{"calc/calc_test.go": head}),
		owner: owners(map[string]string{"calc/other_test.go": "package calc\n\nvar _ = func() int { want := 2; return want }\n"}),
	})
	if !problemWith(problems, "names calc/other_test.go, a test, fixture or recording path, as its owner") {
		t.Fatalf("want a test-file owner refused, got %q", problems)
	}
}

// witness: scripts/check-witness.go | checkFile(file, in.witnessed[file], false) → checkFile(file, testFile{}, false)
func TestCheck_RangeOwnerEditRemovesWitnessedText_Fails(t *testing.T) {
	untouched := "package calc\n\nimport \"testing\"\n\n// witness: calc/calc.go | return n * 2 → return n * 3\nfunc TestDouble(t *testing.T) {}\n"
	problems := check(input{
		base:      map[string]testFile{},
		head:      map[string]testFile{},
		witnessed: parsed(t, map[string]string{"calc/calc_test.go": untouched}),
		touched:   map[string]bool{"calc/calc.go": true},
		owner:     owners(map[string]string{"calc/calc.go": "package calc\n\nfunc Double(n int) int { return n + n }\n"}),
		drops:     true,
	})
	if !problemWith(problems, "calc/calc_test.go:6: witness \"calc/calc.go | return n * 2 → return n * 3\" old text occurs 0 times") {
		t.Fatalf("want the untouched test's witness refused after its owner edit, got %q", problems)
	}
}

// witness: scripts/check-witness.go | approved := deleted → approved := false
func TestCheck_DeletedFileWithDropsTestFile_PassesWithoutTitleTrailers(t *testing.T) {
	base := "package calc\n\nimport \"testing\"\n\n// witness: calc/calc.go | return n * 2 → return n * 3\nfunc TestDouble(t *testing.T) {\n\tt.Run(\"one\", func(t *testing.T) {})\n}\n"
	problems := check(input{
		base:    parsed(t, map[string]string{"calc/calc_test.go": base}),
		head:    map[string]testFile{},
		touched: map[string]bool{"calc/calc_test.go": true},
		owner:   owners(map[string]string{"calc/calc.go": ownerSource}),
		drops:   true,
		commits: []commit{{sha: "c1", trailers: []string{"Drops-test-file: calc/calc_test.go"}}},
	})
	if len(problems) != 0 {
		t.Fatalf("want the file deletion to approve TestDouble and TestDouble/one, got %q", problems)
	}
}

// witness: scripts/check-witness.go | headCount > baseCount { → false {
func TestCheck_RenameOntoAnotherPackagesTitle_FailsRatchet(t *testing.T) {
	// Go names are per package: the renamed case takes a name another touched package had, so it is not "added".
	problems := check(input{
		base: parsed(t, map[string]string{
			"calc/calc_test.go": "package calc\n\nimport \"testing\"\n\n// witness: calc/calc.go | return n * 2 → return n * 3\nfunc TestDouble(t *testing.T) {}\n",
			"word/word_test.go": "package word\n\nimport \"testing\"\n\n// witness: word/word.go | \"a\" → \"b\"\nfunc TestTwice(t *testing.T) {}\n",
		}),
		head: parsed(t, map[string]string{
			"calc/calc_test.go": "package calc\n\nimport \"testing\"\n\nfunc TestTwice(t *testing.T) {}\n",
			"word/word_test.go": "package word\n",
		}),
		touched: map[string]bool{"calc/calc_test.go": true, "word/word_test.go": true},
		owner:   owners(map[string]string{"calc/calc.go": ownerSource, "word/word.go": "package word\n\nvar A = \"a\"\n"}),
		drops:   true,
		commits: []commit{{sha: "c1", trailers: []string{"Drops-test: TestDouble — dead"}}},
	})
	if !slices.Equal(problems, []string{"Cases without a witness grew from 0 at the base to 1 in the touched test files; witness each case."}) {
		t.Fatalf("want the ratchet alone to refuse the unwitnessed rename, got %q", problems)
	}
}

// witness: scripts/check-witness.go | for _, w := range c.removed[title] { → for w := range c.added {
func TestCheck_RewordedDropWithoutSameWitnessCase_Fails(t *testing.T) {
	// A witness shared with the range base does not prove a rewording if
	// the case had a different witness immediately before the rename.
	problems := check(input{
		base:    parsed(t, map[string]string{"calc/calc_test.go": "package calc\n\nimport \"testing\"\n\n// witness: calc/calc.go | func Double → func Twice\nfunc TestDouble(t *testing.T) {}\n"}),
		head:    parsed(t, map[string]string{"calc/calc_test.go": "package calc\n\nimport \"testing\"\n\n// witness: calc/calc.go | func Double → func Twice\nfunc TestDouble_Doubles(t *testing.T) {}\n"}),
		touched: map[string]bool{"calc/calc_test.go": true},
		owner:   owners(map[string]string{"calc/calc.go": ownerSource}),
		drops:   true,
		commits: []commit{{sha: "c0ffee0123456789", trailers: []string{"Drops-test: TestDouble — reworded"},
			added:   map[string]bool{"calc/calc.go | func Double → func Twice": true},
			removed: map[string][]string{"TestDouble": {"calc/calc.go | return n * 2 → return n * 3"}}}},
	})
	if !problemWith(problems, "Drops-test: TestDouble — reworded needs commit c0ffee012345 to add a case carrying the dropped case's witness line.") {
		t.Fatalf("want the reworded drop refused, got %q", problems)
	}
}

// fixtureModule writes the replay module once: a table-driven test of a Go
// owner and a test of a file read at run time.
func fixtureModule(t *testing.T) string {
	t.Helper()
	root := filepath.Join(fixtures, "module")
	files := map[string]string{
		"go.mod":         "module fixture\n\ngo 1.25\n",
		"calc/label.txt": "zcp",
		"scan/scan.go":   "package scan\n\nconst Name = \"zcp\"\n",
		"calc/calc.go":   "package calc\n\nimport \"os\"\n\nfunc Double(n int) int { return n * 2 }\n\nfunc Label() string {\n\tb, _ := os.ReadFile(\"label.txt\")\n\treturn string(b)\n}\n",
		"calc/calc_test.go": "package calc\n\nimport (\n\t\"os\"\n\t\"strings\"\n\t\"testing\"\n)\n\nfunc TestDouble(t *testing.T) {\n" +
			"\tfor _, tt := range []struct {\n\t\tname     string\n\t\tin, want int\n\t}{{\"one\", 1, 2}, {\"two\", 2, 4}} {\n" +
			"\t\tt.Run(tt.name, func(t *testing.T) {\n\t\t\tif got := Double(tt.in); got != tt.want {\n\t\t\t\tt.Fatalf(\"Double(%d) = %d\", tt.in, got)\n\t\t\t}\n\t\t})\n\t}\n}\n\n" +
			"func TestLabel(t *testing.T) {\n\tif got := Label(); got != \"zcp\" {\n\t\tt.Fatal(got)\n\t}\n}\n\n" +
			"func TestScan(t *testing.T) {\n\tb, _ := os.ReadFile(\"../scan/scan.go\")\n\tif !strings.Contains(string(b), `\"zcp\"`) {\n\t\tt.Fatal(string(b))\n\t}\n}\n",
	}
	for file, src := range files {
		target := filepath.Join(root, file)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func replayOne(t *testing.T, title, text string) (string, []string) {
	t.Helper()
	root := fixtureModule(t)
	w, ok := parseWitness(text)
	if !ok {
		t.Fatalf("bad witness %q", text)
	}
	problems, notes, err := runner{root: root, env: os.Environ(), bound: hungBound}.replay(t.Context(),
		[]replayItem{{file: "calc/calc_test.go", title: title, text: text, line: 5, witness: w}})
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 0 {
		t.Fatalf("want the case replayed, got notes %q", notes)
	}
	return root, problems
}

// witness: scripts/check-witness.go | if run.failedWithin(item.title) { → if strings.Contains(run.output, "FAIL") {
func TestReplay_MutationBreaksBuild_NotWitnessed(t *testing.T) {
	_, problems := replayOne(t, "TestDouble", `calc/calc.go | return n * 2 → return n * "2"`)
	if !problemWith(problems, "TestDouble witness \"calc/calc.go | return n * 2 → return n * \\\"2\\\"\" is not witnessed") {
		t.Fatalf("want a build-breaking mutation reported as not witnessed, got %q", problems)
	}
}

// witness: scripts/check-witness.go | if failure := compilers[dir](path.Base(owner), changed); failure != nil { → if failure := compilers[dir](path.Base(owner), changed); failure == nil {
func TestUnbuildable_WRBuild_NamesTheCompilersErrorAndKeepsTheRest(t *testing.T) {
	root := fixtureModule(t)
	items := make([]replayItem, 0, 5)
	for _, text := range []string{`calc/calc.go | return n * 2 → return "2"`, "calc/calc.go | return n * 2 → return n * 3", "calc/label.txt | zcp → mcp", "calc/calc.go | package calc → package calc; import _ \"os\"", `scan/scan.go | "zcp" → zcp`} {
		w, _ := parseWitness(text)
		items = append(items, replayItem{file: "calc/calc_test.go", title: "TestDouble", text: text, line: 5, witness: w})
	}
	problems, kept, err := unbuildable(t.Context(), root, items)
	if err != nil {
		t.Fatal(err)
	}
	want := `calc/calc_test.go:5: TestDouble witness "calc/calc.go | return n * 2 → return \"2\"" is not witnessed: the mutation does not compile: calc.go:5:33: cannot use "2" (untyped string constant) as int value in return statement`
	if !slices.Equal(problems, []string{want}) || len(kept) != 4 {
		t.Fatalf("want %q and the four mutations left to the replay kept, got %q and %+v", want, problems, kept)
	}
}

// witness: scripts/check-witness.go | return len(items) - len(missed) - len(skipped), slices.Concat → return len(items) - len(skipped), slices.Concat
func TestReplayFiles_WRFile_CaughtUncompiledAndStaleWitnessesOfAnUncommittedFile(t *testing.T) {
	root := fixtureModule(t)
	write(t, root, "calc/calc_test.go", `package calc

import "testing"

// witness: calc/calc.go | return n * 2 → return n * 3
func TestCaught(t *testing.T) {
	if Double(1) != 2 {
		t.Fatal()
	}
}

// witness: calc/calc.go | return n * 2 → return "2"
func TestUncompiled(t *testing.T) {}

// witness: calc/calc.go | return n * 9 → return n
func TestStale(t *testing.T) {}

// witness: calc/calc.go | return n * 2 → return n * 4
func TestMissed(t *testing.T) {}
`)
	caught, problems, err := repo{root: root}.replayFiles(t.Context(), map[string][]int{"calc/calc_test.go": nil})
	if err != nil {
		t.Fatal(err)
	}
	if caught != 1 || len(problems) != 3 ||
		!strings.Contains(problems[0], "return n * 9 → return n\" old text occurs 0 times in calc/calc.go") ||
		!strings.Contains(problems[1], "TestUncompiled witness") || !strings.Contains(problems[1], "the mutation does not compile: calc.go:5:33: ") ||
		!strings.Contains(problems[2], "TestMissed witness") || !strings.Contains(problems[2], "the mutation does not fail the case") {
		t.Fatalf("want one caught, then the stale, the uncompiled and the missed one named, got %d and %q", caught, problems)
	}
}

// witness: scripts/check-witness.go | if slices.Contains(lines, line) { → if len(lines) > 0 {
// witness: scripts/check-witness.go | if !found[line] { → if false {
func TestReplayFiles_WROne_OnlyTheNamedWitnessCommentIsCheckedAndReplayed(t *testing.T) {
	root := fixtureModule(t)
	write(t, root, "calc/calc_test.go", `package calc

import "testing"

// witness: calc/calc.go | return n * 2 → return n * 3
// witness: calc/calc.go | n * 2 → n + n
func TestTwo(t *testing.T) {
	if Double(1) != 2 {
		t.Fatal("wrong double")
	}
}

// witness: calc/calc.go | return n * 9 → return n
func TestStale(t *testing.T) {}
`)
	for _, tt := range []struct {
		line, caught  int
		problem, fail string
	}{
		{line: 5, caught: 1},
		{line: 6, problem: "n * 2 → n + n\" is not witnessed: the mutation does not fail the case"},
		{line: 7, fail: "calc/calc_test.go:7 holds no witness comment of a case"},
	} {
		caught, problems, err := repo{root: root}.replayFiles(t.Context(), map[string][]int{"calc/calc_test.go": {tt.line}})
		if tt.fail != "" {
			if err == nil || !strings.Contains(err.Error(), tt.fail) {
				t.Errorf("line %d: want the error %q, got %v", tt.line, tt.fail, err)
			}
			continue
		}
		if err != nil || caught != tt.caught || (tt.problem == "") != (len(problems) == 0) || len(problems) > 1 || !strings.Contains(strings.Join(problems, ""), tt.problem) {
			t.Errorf("line %d: want %d caught and the problem %q, got %d, %q, %v", tt.line, tt.caught, tt.problem, caught, problems, err)
		}
	}
}

// witness: scripts/check-witness.go | pattern := runPattern(item.title) → pattern := runPattern(strings.Split(item.title, "/")[0])
func TestReplayFiles_WRSubtest_CleanRunSkipsUnselectedSiblings(t *testing.T) {
	root := fixtureModule(t)
	const file = "calc/calc_test.go"
	write(t, root, file, `package calc
import "testing"
func TestDouble(t *testing.T) {
	if !t.Run("oneX", func(t *testing.T) { t.Fatal("unselected sibling") }) {
		return
	}
	// witness: calc/calc.go | return n * 2 → return n * 3
	t.Run("one.", func(t *testing.T) {
		if Double(1) != 2 { t.Fatal("wrong double") }
	})
	// witness: calc/calc.go | return n * 2 → return n * 4
	t.Run("two", func(t *testing.T) {
		if Double(2) != 4 { t.Fatal("wrong double") }
	})
}
`)
	for _, lines := range [][]int{{7}, {7, 11}} {
		caught, problems, err := repo{root: root}.replayFiles(t.Context(), map[string][]int{file: lines})
		if err != nil || len(problems) != 0 || caught != len(lines) {
			t.Errorf("lines %v: got %d caught, %q, %v", lines, caught, problems, err)
		}
	}
}

// witness: scripts/check-witness.go | if named && (len(lines) == 0) → if named && false && (len(lines) == 0)
// witness: scripts/check-witness.go | selected, arg = []int{line}, arg[:at[0]] → _, arg = line, arg[:at[0]]
func TestRunReplay_WRLine_AnInvalidLineNeverReplaysTheWholeFile(t *testing.T) {
	root := fixtureModule(t)
	write(t, root, "calc/calc_test.go", `package calc

import "testing"

// witness: calc/calc.go | return n * 2 → return n * 3
func TestTwo(t *testing.T) {
	if Double(1) != 2 {
		t.Fatal("wrong double")
	}
}
`)
	file := filepath.Join(root, "calc/calc_test.go")
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{file + ":0"}, "calc/calc_test.go:0 holds no witness comment"},
		{[]string{file + ":6", file}, "named with a line and without one"},
		{[]string{file, file + ":5"}, "named with a line and without one"},
	} {
		if code, err := runReplay(t.Context(), repo{root: root}, tt.args); code != 1 || err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%q: want exit 1 and the error %q, got %d, %v", tt.args, tt.want, code, err)
		}
	}
}

// witness: scripts/check-witness.go | slices.Concat(problems, missed, skipped) → slices.Concat(problems, missed)
// witness: scripts/check-witness.go | g.replay(ctx, items, false) → g.replay(ctx, items, true)
func TestReplayFiles_WRSkip_ASkippedCaseIsAProblemAndAShortSkipIsReplayed(t *testing.T) {
	root := fixtureModule(t)
	write(t, root, "calc/calc_test.go", `package calc

import "testing"

// witness: calc/calc.go | return n * 2 → return n * 3
func TestSkips(t *testing.T) { t.Skip() }

// witness: calc/calc.go | return n * 2 → return n * 4
func TestLong(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	if Double(1) != 2 {
		t.Fatal("wrong double")
	}
}
`)
	caught, problems, err := repo{root: root}.replayFiles(t.Context(), map[string][]int{"calc/calc_test.go": nil})
	if err != nil || caught != 1 || len(problems) != 1 || !strings.Contains(problems[0], "TestSkips") || !strings.HasSuffix(problems[0], "not replayed: the case skips.") {
		t.Fatalf("want TestLong caught and TestSkips a problem, got %d, %q, %v", caught, problems, err)
	}
}

// witness: scripts/check-witness.go | func(b string) bool { return within(e.test, b) || within(b, e.test) } → func(b string) bool { return false }
// witness: scripts/check-witness.go | if labGitErrorLine.MatchString(e.text) { → if false {
func TestFailure_WRGit_WhatFollowsAnUnrecordedGitStepIsNoAssertion(t *testing.T) {
	const unrecorded, asserted = "lab_git_test.go:678: lab git: no recorded answer for git show", "a_test.go:9: want the entry"
	for _, tt := range []struct {
		name   string
		errors []testError
		text   string
		missed bool
	}{
		{"asserted", []testError{{"TestA/x", asserted}}, asserted, false},
		{"git alone", []testError{{"TestA/x", unrecorded}}, unrecorded, true},
		{"git, then its case", []testError{{"TestA/x", unrecorded}, {"TestA/x", asserted}}, unrecorded, true},
		{"git of the parent, then its subtest", []testError{{"TestA", unrecorded}, {"TestA/x", asserted}}, unrecorded, true},
		{"asserted, then git", []testError{{"TestA/x", asserted}, {"TestA/x", unrecorded}}, asserted, false},
		{"git of a sibling", []testError{{"TestA/x", unrecorded}, {"TestA/y", asserted}}, asserted, false},
		{"another case", []testError{{"TestAb", unrecorded}, {"TestA", asserted}}, asserted, false},
	} {
		if text, missed := (testRun{errors: tt.errors}).failure("TestA"); text != tt.text || missed != tt.missed {
			t.Errorf("%s: got %q, %t, want %q, %t", tt.name, text, missed, tt.text, tt.missed)
		}
	}
	lab, err := os.ReadFile("../internal/tools/lab_git_test.go")
	if err != nil || !strings.Contains(string(lab), `Errorf("`+labGitError+"no recorded answer for") {
		t.Fatalf("want the lab to open its errors with %q, %v", labGitError, err)
	}
}

// witness: scripts/check-witness.go | return strings.Join(parts, "/") → return strings.Join(parts, "/") + "/^$"
func TestReplay_TableDrivenFunctionWitness_RedThroughSubtest(t *testing.T) {
	if _, problems := replayOne(t, "TestDouble", "calc/calc.go | return n * 2 → return n * 3"); len(problems) != 0 {
		t.Fatalf("want TestDouble replayed red through its table rows, got %q", problems)
	}
}

// witness: scripts/check-witness.go | if err := os.WriteFile(copied, original, info.Mode().Perm()); err != nil { → if err := error(nil); err != nil {
func TestReplay_RuntimeReadOwner_RestoredByteIdentical(t *testing.T) {
	// The second item's mutation leaves TestLabel green: it reads red only if
	// the first left its mutant in the replay's copy of label.txt.
	root := fixtureModule(t)
	items := make([]replayItem, 0, 2)
	for _, text := range []string{"calc/label.txt | zcp → mcp", `scan/scan.go | "zcp" → "mcp"`} {
		w, _ := parseWitness(text)
		items = append(items, replayItem{file: "calc/calc_test.go", title: "TestLabel", text: text, line: 5, witness: w})
	}
	problems, _, err := runner{root: root, env: os.Environ(), bound: hungBound}.replay(t.Context(), items)
	if err != nil {
		t.Fatal(err)
	}
	label, err := os.ReadFile(filepath.Join(root, "calc/label.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) != 1 || !problemWith(problems, `scan/scan.go | \"zcp\" → \"mcp\"" is not witnessed`) || string(label) != "zcp" {
		t.Fatalf("want label.txt restored in the copy before the next item and the checkout untouched, got %q and %q", problems, label)
	}
}

// witness: scripts/check-witness.go | if strings.HasSuffix(owner, ".go") && path.Dir(item.witness.owner) == path.Dir(item.file) { → if strings.HasSuffix(owner, ".go") {
func TestReplay_WRScan_GoOwnerOutsideTheCasePackageIsRewrittenOnDisk(t *testing.T) {
	root, problems := replayOne(t, "TestScan", `scan/scan.go | "zcp" → "mcp"`)
	src, err := os.ReadFile(filepath.Join(root, "scan/scan.go"))
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) != 0 || !strings.Contains(string(src), `"zcp"`) {
		t.Fatalf("want TestScan replayed red through scan.go on disk and scan.go restored, got %q and %q", problems, src)
	}
}

// witness: scripts/check-witness.go | if run.hung { → if false {
func TestReplay_WRHung_LoopingMutantNotWitnessedAtItsBound(t *testing.T) {
	// A one-second bound stands in for hungBound, so a looping mutant ends in a second.
	second := func(time.Duration) time.Duration { return time.Second }
	for _, tt := range []struct{ name, witness, problem string }{
		{"loops", "calc/calc.go | return n * 2 → for {}", "calc/calc_test.go:5: TestDouble witness \"calc/calc.go | return n * 2 → for {}\" is not witnessed: the mutation hangs the test binary past 1s, which is no assertion."},
		{"wrong", "calc/calc.go | return n * 2 → return n * 3", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := fixtureModule(t)
			w, ok := parseWitness(tt.witness)
			if !ok {
				t.Fatalf("bad witness %q", tt.witness)
			}
			problems, _, err := runner{root: root, env: os.Environ(), bound: second}.replay(t.Context(),
				[]replayItem{{file: "calc/calc_test.go", title: "TestDouble", text: tt.witness, line: 5, witness: w}})
			want := []string{}
			if tt.problem != "" {
				want = []string{tt.problem}
			}
			if err != nil || !slices.Equal(problems, want) {
				t.Fatalf("want %q replayed with problems %q, got %q, %v", tt.witness, want, problems, err)
			}
		})
	}
}

// witness: scripts/check-witness.go | for n := range min(max(1, r.wide), len(items)) { → for n := range min(1, len(items)) {
// witness: scripts/check-witness.go | own := filepath.Join(scratch, fmt.Sprintf("worker-%d", n)) → own := filepath.Join(scratch, fmt.Sprintf("worker-%d", n*0))
func TestReplay_WRWide_SideBySideEachInItsOwnCopyAnsweredInOrder(t *testing.T) {
	root := fixtureModule(t)
	items := make([]replayItem, 0, 8)
	want := []string{}
	for i := range 8 {
		title, text := "TestLabel", "calc/label.txt | zcp → mcp"
		if i%2 == 1 {
			title, text = "TestScan", "calc/label.txt | zcp → mcp"
			want = append(want, fmt.Sprintf("calc/calc_test.go:%d: TestScan witness %q is not witnessed: the mutation does not fail the case (a build error does not count).", i+1, text))
		}
		w, _ := parseWitness(text)
		items = append(items, replayItem{file: "calc/calc_test.go", title: title, text: text, line: i + 1, witness: w})
	}
	// Each replay asks for its bound as it starts: the first four wait for each other.
	var started sync.WaitGroup
	started.Add(4)
	var asked atomic.Int32
	together := make(chan struct{})
	late, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	go func() { started.Wait(); close(together) }()
	bound := func(time.Duration) time.Duration {
		if asked.Add(1) <= 4 {
			started.Done()
		}
		select {
		case <-together:
		case <-late.Done():
			t.Error("want four replays side by side")
		}
		return time.Minute
	}
	problems, _, err := runner{root: root, env: os.Environ(), bound: bound, wide: 4}.replay(t.Context(), items)
	if err != nil || !slices.Equal(problems, want) {
		t.Fatalf("want the four survivors in their order %q, got %q, %v", want, problems, err)
	}
}

// witness: scripts/check-witness.go | if err == nil && run.hung && r.wide > 1 { → if false {
func TestReplay_WRAlone_AHangBesideOthersIsReplayedAlone(t *testing.T) {
	root := fixtureModule(t)
	once := filepath.Join(root, "calc/once")
	t.Cleanup(func() { _ = os.Remove(once) })
	// The mutant hangs in its first run and answers wrong in its second.
	text := "calc/calc.go | return n * 2 → if _, err := os.Stat(\"once\"); err != nil { os.WriteFile(\"once\", nil, 0o600); for {} }; return n * 3"
	w, ok := parseWitness(text)
	if !ok {
		t.Fatalf("bad witness %q", text)
	}
	three := func(time.Duration) time.Duration { return 3 * time.Second }
	problems, _, err := runner{root: root, env: os.Environ(), bound: three, wide: 2}.replay(t.Context(),
		[]replayItem{{file: "calc/calc_test.go", title: "TestDouble", text: text, line: 5, witness: w}})
	if err != nil || len(problems) != 0 {
		t.Fatalf("want the second run's red to be the verdict, got %q, %v", problems, err)
	}
}

// witness: scripts/check-witness.go | return 5*unmutated + 10*time.Second → return 10 * time.Second
func TestReplay_WRBound_FiveTimesUnmutatedPlusTenSeconds(t *testing.T) {
	for _, tt := range []struct{ unmutated, want time.Duration }{
		{0, 10 * time.Second},
		{time.Second, 15 * time.Second},
		{20 * time.Second, 110 * time.Second},
	} {
		if got := hungBound(tt.unmutated); got != tt.want {
			t.Errorf("hungBound(%s) = %s, want %s", tt.unmutated, got, tt.want)
		}
	}
}

// witness: scripts/check-witness.go | if len(r.cacheProg) > 0 && cache != "" { → if false && cache != "" {
func TestReplay_WRCache_MutantBuildsIntoItsOwnCache(t *testing.T) {
	root := fixtureModule(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	puts := filepath.Join(t.TempDir(), "puts")
	env := append(os.Environ(), "CHECK_WITNESS_TEST_PUTS="+puts)
	cacheProg, err := mutantCache(t.Context(), env)
	if err != nil || cacheProg == nil {
		t.Fatalf("want a cache program over the shared cache, got %q, %v", cacheProg, err)
	}
	cacheProg[0] = exe
	text := "calc/calc.go | return n * 2 → return n * 3"
	w, _ := parseWitness(text)
	run, err := runner{root: root, env: env, cacheProg: cacheProg}.mutated(t.Context(), t.TempDir(), "./calc",
		replayItem{file: "calc/calc_test.go", title: "TestDouble", text: text, line: 5, witness: w}, 0)
	if err != nil || !run.failedWithin("TestDouble") {
		t.Fatalf("want the mutant red, got %v:\n%s", err, run.tail(15))
	}
	kept, err := os.ReadFile(puts)
	if n, _ := strconv.Atoi(string(kept)); err != nil || n == 0 {
		t.Fatalf("want the mutant's package kept in the run's own cache, got %q, %v", kept, err)
	}
}

// fixtureRepo is one repository with a root commit; each seam case starts
// its own branch there.
func fixtureRepo(t *testing.T, branch string) repo {
	t.Helper()
	g := repo{root: filepath.Join(fixtures, "repo")}
	run := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = g.root
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if _, err := os.Stat(filepath.Join(g.root, ".git")); err != nil {
		if err := os.MkdirAll(filepath.Join(g.root, "calc"), 0o755); err != nil {
			t.Fatal(err)
		}
		write(t, g.root, "calc/calc.go", ownerSource)
		write(t, g.root, "calc/calc_test.go", "package calc\n\nimport \"testing\"\n\n// witness: calc/calc.go | return n * 2 → return n * 3\nfunc TestDouble(t *testing.T) {}\n")
		run("init", "-q", "-b", "root")
		run("add", ".")
		run("commit", "-q", "-m", "root")
	}
	// A forced checkout resets the index and tree a previous case left behind.
	run("checkout", "-q", "-f", "-B", branch, "root")
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	return g
}

func write(t *testing.T, root, file, src string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, file), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
}

func gitIn(t *testing.T, g repo, args ...string) {
	t.Helper()
	full := append([]string{"-c", "user.name=t", "-c", "user.email=t@t"}, args...)
	if _, err := g.git(t.Context(), full...); err != nil {
		t.Fatal(err)
	}
}

// witness: scripts/check-witness.go | out, err := g.git(ctx, "log", "--format=%x1e%H%n%B", base+".."+head) → out, err := g.git(ctx, "log", "--format=%x1e%H%n%(trailers)", base+".."+head)
func TestSpan_DropsLineBeforeWhyParagraph_Approves(t *testing.T) {
	g := fixtureRepo(t, "span")
	write(t, g.root, "calc/calc_test.go", "package calc\n")
	gitIn(t, g, "commit", "-q", "-am", "test: drop TestDouble\n\nDrops-test: TestDouble — dead\n\nWhy: Double has no caller left.")
	in, _, err := g.span(t.Context(), "root", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if problems := check(in); len(problems) != 0 {
		t.Fatalf("want the classed Drops-test line to approve TestDouble, got %q", problems)
	}
}

// witness: scripts/check-witness.go | maps.Copy(dropped, titles(via)) → _ = via
func TestSpan_WGPush_CaseAPushAddedThenADroppedPushLostNeedsATrailer(t *testing.T) {
	g := fixtureRepo(t, "via")
	write(t, g.root, "calc/calc_test.go", "package calc\n\nimport \"testing\"\n\n// witness: calc/calc.go | return n * 2 → return n * 3\nfunc TestDouble(t *testing.T) {}\n\n// witness: calc/calc.go | n * 2 → n / 2\nfunc TestHalf(t *testing.T) {}\n")
	gitIn(t, g, "commit", "-q", "-am", "test: add TestHalf")
	gitIn(t, g, "tag", "-f", "pushed")
	gitIn(t, g, "checkout", "-q", "root", "--", "calc/calc_test.go")
	gitIn(t, g, "commit", "-q", "-am", "test: lose TestHalf")
	// Neither end of the range holds TestHalf; the push that ended on "pushed" did.
	in, _, err := g.span(t.Context(), "root", "HEAD", "pushed")
	if err != nil {
		t.Fatal(err)
	}
	if problems := check(in); !problemWith(problems, "Dropped test TestHalf needs Drops-test") {
		t.Fatalf("want TestHalf's drop refused, got %q", problems)
	}
	gitIn(t, g, "commit", "-q", "--allow-empty", "-m", "test: approve dropping TestHalf\n\nDrops-test: TestHalf — dead")
	if in, _, err = g.span(t.Context(), "root", "HEAD", "pushed"); err != nil {
		t.Fatal(err)
	}
	if problems := check(in); len(problems) != 0 {
		t.Fatalf("want a later trailer to approve the drop, got %q", problems)
	}
}

// witness: scripts/check-witness.go | ok && valid && in.touched[w.owner] { → ok && valid && !in.touched[w.owner] {
func TestSpan_WGOwner_UntouchedTestIsHeldToTheOwnerTheRangeEdited(t *testing.T) {
	g := fixtureRepo(t, "owner")
	write(t, g.root, "calc/calc_test.go", "package calc\n\nimport \"testing\"\n\n//\twitness: calc/calc.go | return n * 2 → return n * 3\nfunc TestDouble(t *testing.T) {}\n")
	gitIn(t, g, "commit", "-q", "-am", "test: a tab before the witness")
	gitIn(t, g, "tag", "-f", "tabbed")
	write(t, g.root, "calc/calc.go", "package calc\n\nfunc Double(n int) int { return n + n }\n")
	gitIn(t, g, "commit", "-q", "-am", "feat: add instead")
	in, _, err := g.span(t.Context(), "tabbed", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if problems := check(in); len(problems) != 1 || !problemWith(problems, "old text occurs 0 times in calc/calc.go") {
		t.Fatalf("want the untouched test's stale witness refused, got %q", problems)
	}
}

// witness: scripts/check-witness.go | ok && w.local() && ( → ok && (
// witness: scripts/check-witness.go | if answer == spec+" missing" { → if strings.HasSuffix(answer, " missing") && len(strings.Fields(answer)) == 2 {
func TestSpan_WGNoOwner_EachUnreadableOwnerIsNamedAndTheRestIsJudged(t *testing.T) {
	g := fixtureRepo(t, "noowner")
	write(t, g.root, "calc/calc_test.go", "package calc\n\nimport \"testing\"\n\n// witness: ../calc.go | a → b\n// witness: see calc.go | a → b\n// witness: calc/calc.go | return n * 9 → return n\nfunc TestDouble(t *testing.T) {}\n")
	gitIn(t, g, "commit", "-q", "-am", "test: owners that are not there")
	in, _, err := g.span(t.Context(), "root", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	problems := check(in)
	for _, want := range []string{"inside the repository", "names a missing owner see calc.go", "old text occurs 0 times in calc/calc.go"} {
		if !problemWith(problems, want) {
			t.Errorf("want a problem with %q, got %q", want, problems)
		}
	}
}

// witness: scripts/check-witness.go | old[proof{text, c.body}] = true → old[proof{text, f.cases[len(f.cases)-1].body}] = true
func TestNewWitnesses_WRBody_ChangedOrMovedUnderAnUnchangedWitness(t *testing.T) {
	const line = "// witness: calc/calc.go | return n * 2 → return n * 3\n"
	file := func(cases string) map[string]testFile {
		return parsed(t, map[string]string{"calc/calc_test.go": "package calc\n\nimport \"testing\"\n\n" + cases})
	}
	const same, asserts, empty = "func TestSame(t *testing.T) { check(t, 1) }\n\n", "func TestDouble(t *testing.T) { check(t, 2) }\n\n", "func TestDouble(t *testing.T) {}\n\n"
	for _, tt := range []struct{ name, base, head, want string }{
		{"assertion removed", line + same + line + asserts, line + same + line + empty, "TestDouble"},
		{"witness moved to another case", line + same + asserts, same + line + asserts, "TestDouble"},
		{"case renamed", line + asserts, line + strings.Replace(asserts, "TestDouble", "TestTwice", 1), ""},
		{"other case edited", line + same + asserts, line + same + empty, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			items := newWitnesses(input{base: file(tt.base), head: file(tt.head)})
			got := make([]string, 0, len(items))
			for _, item := range items {
				got = append(got, item.title)
			}
			if strings.Join(got, " ") != tt.want {
				t.Errorf("to replay: %q, want %q", got, tt.want)
			}
		})
	}
}

// witness: scripts/check-witness.go | if f.live { → if false {
// witness: scripts/check-witness.go | case *constraint.NotExpr: → case *constraint.NotExpr: return mentionsTag(e.X, tag)
func TestNewWitnesses_E2ETaggedFile_StaticCheckOnly(t *testing.T) {
	witnessed := "\n\nimport \"testing\"\n\n// witness: calc/calc.go | return n * 2 → return n * 3\nfunc TestDouble(t *testing.T) {}\n"
	items := newWitnesses(input{
		base: map[string]testFile{},
		head: parsed(t, map[string]string{
			"e2e/calc_test.go":   "//go:build e2e\n\npackage e2e" + witnessed,
			"api/calc_test.go":   "//go:build api\n\npackage api" + witnessed,
			"short/calc_test.go": "//go:build !api\n\npackage short" + witnessed,
			"calc/calc_test.go":  "package calc" + witnessed,
		}),
	})
	replayed := make([]string, 0, len(items))
	for _, item := range items {
		replayed = append(replayed, item.file)
	}
	slices.Sort(replayed)
	if !slices.Equal(replayed, []string{"calc/calc_test.go", "short/calc_test.go"}) {
		t.Fatalf("want only the short tests' witnesses replayed (a negated tag is one), got %+v", items)
	}
}

// witness: scripts/check-witness.go | copied := filepath.Join(tree, filepath.FromSlash(item.witness.owner)) → copied := owner
func TestReplay_WRCopy_OnDiskOwnerRewrittenInACopyNeverTheCheckout(t *testing.T) {
	root := fixtureModule(t)
	owner := filepath.Join(root, "calc/label.txt")
	// A checkout the replay cannot write: a rewrite of it fails the replay.
	if err := os.Chmod(owner, 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(owner, 0o600) })
	w, _ := parseWitness("calc/label.txt | zcp → mcp")
	problems, _, err := runner{root: root, env: os.Environ(), bound: hungBound}.replay(t.Context(),
		[]replayItem{{file: "calc/calc_test.go", title: "TestLabel", text: "calc/label.txt | zcp → mcp", line: 5, witness: w}})
	if err != nil || len(problems) != 0 {
		t.Fatalf("want TestLabel replayed red in the copy, got %v and %q", err, problems)
	}
}

// witness: scripts/check-witness.go | named[name]++ → _ = name
func TestReplay_WRCut_OtherCasesReturnAtOnceUnlessNamed(t *testing.T) {
	dir := t.TempDir()
	const head = "package p\n\nimport \"testing\"\n\n"
	write(t, dir, "a_test.go", head+"func TestKept(t *testing.T) { TestCalled(t) }\n\nfunc TestOther(t *testing.T) {\n\tt.Log(1)\n}\n\nfunc helper() {}\n")
	write(t, dir, "b_test.go", head+"func TestCalled(t *testing.T) { helper() }\n\nconst run = \"-test.run=^TestChild$\"\n\nfunc TestChild(t *testing.T) { helper() }\n")
	got, err := otherCasesCut(dir, "TestKept")
	want := map[string][]byte{filepath.Join(dir, "a_test.go"): []byte(head +
		"func TestKept(t *testing.T) { TestCalled(t) }\n\nfunc TestOther(t *testing.T) { if true { return };\n\tt.Log(1)\n}\n\nfunc helper() {}\n")}
	if err != nil || !maps.EqualFunc(got, want, slices.Equal[[]byte]) {
		t.Fatalf("want only TestOther cut, got %q, %v", got, err)
	}
}
