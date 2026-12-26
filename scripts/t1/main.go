// Command t1 is zcp's T1: it runs every unit case, and only those, and exits non-zero when one is
// red or when a unit id does not name exactly one case.
// scripts/gate calls it; run it from anywhere in a worktree:
//
//	go run ./scripts/t1
//	go run ./scripts/t1 -ids    maps the ids to their cases and runs none (.githooks/commit-msg)
//
// A unit id is a line of a tracked *_SENTENCES.md that starts with the id and " — " (optionally
// after "- "). Its case is the one top-level Test function in a tracked *_test.go without a
// //go:build line whose second "_"-separated name segment equals the id without its hyphens,
// compared case-insensitively (SV-READY names TestStandupVerdict_SVReady_…). Every id is mapped
// before anything runs; one go test command per package selects its cases and reuses cached package
// results.
// It prints the go commands' CPU (user + sys, the test binaries included) and the wall time; neither is a
// verdict, since on a shared machine both measure the machine. Everything goes to stderr. A red run ends
// with one line per failed case and its first assertion.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/zeropsio/zcp/scripts/t1/unit"
)

type event struct {
	Action  string `json:"Action"`  //nolint:tagliatelle // go test -json wire format
	Package string `json:"Package"` //nolint:tagliatelle // go test -json wire format
	Test    string `json:"Test"`    //nolint:tagliatelle // go test -json wire format
	Output  string `json:"Output"`  //nolint:tagliatelle // go test -json wire format
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "t1:", err)
		os.Exit(1)
	}
}

func run() error {
	idsOnly := flag.Bool("ids", false, "map the unit ids to their cases and run none")
	flag.Parse()
	root, err := gitOut("", "rev-parse", "--show-toplevel")
	if err != nil {
		return fmt.Errorf("find worktree: %w", err)
	}
	root = strings.TrimSpace(root)

	lists, err := readFiles(root, "*_SENTENCES.md")
	if err != nil {
		return fmt.Errorf("read unit lists: %w", err)
	}
	tests, err := readFiles(root, "*_test.go")
	if err != nil {
		return fmt.Errorf("read unit cases: %w", err)
	}
	ids := unit.ReadIDs(lists)
	byKey := unit.ReadCases(tests)

	var cases []unit.Case
	var unmapped []string
	for _, u := range ids {
		found := byKey[unit.IDKey(u.ID)]
		switch len(found) {
		case 1:
			cases = append(cases, found[0])
		case 0:
			unmapped = append(unmapped, fmt.Sprintf("%s (%s): no case", u.ID, u.List))
		default:
			names := make([]string, 0, len(found))
			for _, c := range found {
				names = append(names, c.Dir+"."+c.Name)
			}
			unmapped = append(unmapped, fmt.Sprintf("%s (%s): %d cases: %s", u.ID, u.List, len(found), strings.Join(names, ", ")))
		}
	}
	if len(unmapped) > 0 {
		for _, m := range unmapped {
			fmt.Fprintln(os.Stderr, "T1 unit id without exactly one case:", m)
		}
		return fmt.Errorf("%d of %d unit ids do not name exactly one case; no test ran", len(unmapped), len(ids))
	}
	if len(cases) == 0 {
		return fmt.Errorf("no unit ids in any tracked *_SENTENCES.md")
	}
	if *idsOnly {
		fmt.Fprintf(os.Stderr, "T1: %d unit ids name one case each.\n", len(cases))
		return nil
	}

	return runCases(root, cases)
}

// runCases runs each package's cases in a go test command of its own. One command over several
// packages compiles a second copy of a listed package's test build whenever another listed package
// imports it: cmd/go makes that test build wait for the package's own build (Go issue 44624) and
// hashes the wait into its cache key, so the copy (about 110 MB for internal/tools, once per change)
// is one that go vet, the lint and a single-package go test never read.
func runCases(root string, cases []unit.Case) error {
	byDir := map[string][]string{}
	for _, c := range cases {
		byDir["./"+c.Dir] = append(byDir["./"+c.Dir], regexp.QuoteMeta(c.Name))
	}
	dirs := make([]string, 0, len(byDir))
	for d := range byDir {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)

	// The repository scans list the tracked files with git, which go test's
	// cache does not see; a digest of the list in their environment does, so
	// a file added to the repository reruns them.
	tracked, err := gitOut(root, "ls-files", "-z")
	if err != nil {
		return err
	}
	digest := sha256.Sum256([]byte(tracked))
	// the fake HQ lab replays its recorded git; a case without one fails
	env := append(os.Environ(), "ZCP_LAB_GIT=replay", "ZCP_TRACKED_FILES="+hex.EncodeToString(digest[:]))

	started := time.Now()
	// Commands running side by side do not share a build in progress: without this one, each compiles
	// the changed packages the others are compiling too (internal/ops eight times for one change). Its
	// failure is left to the package's own go test, which names it.
	shared := exec.CommandContext(context.Background(), "go", append([]string{"list", "-export"}, dirs...)...) //nolint:gosec // argv, no shell
	shared.Dir, shared.Env = root, env
	_ = shared.Run()
	var cpu time.Duration
	if shared.ProcessState != nil {
		cpu = shared.ProcessState.UserTime() + shared.ProcessState.SystemTime()
	}
	runs := make([]packageRun, len(dirs))
	slots := make(chan struct{}, runtime.NumCPU())
	var wg sync.WaitGroup
	for i, dir := range dirs {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			runs[i] = goTest(root, env, dir, byDir[dir])
		})
	}
	wg.Wait()
	wall := time.Since(started)

	output := map[string]*bytes.Buffer{} // package + "\x00" + test → its output
	var failed, reasons, runErrs []string
	passed := 0
	cachedPackages := 0
	for i, r := range runs {
		cpu += r.cpu
		if r.err != nil {
			runErrs = append(runErrs, fmt.Sprintf("go test %s: %v", dirs[i], r.err))
		}
		sc := bufio.NewScanner(bytes.NewReader(r.stdout))
		sc.Buffer(make([]byte, 0, 1<<16), 1<<24)
		for sc.Scan() {
			var e event
			if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
				fmt.Fprintln(os.Stderr, sc.Text())
				continue
			}
			key := e.Package + "\x00" + e.Test
			switch e.Action {
			case "build-output":
				fmt.Fprint(os.Stderr, e.Output)
				// Every package that imports the broken one reports the same line.
				if reason := "build: " + strings.TrimSpace(e.Output); compilerError.MatchString(e.Output) && !slices.Contains(reasons, reason) {
					reasons = append(reasons, reason)
				}
			case "output":
				if e.Test == "" && strings.HasPrefix(e.Output, "ok  \t"+e.Package+"\t(cached)") {
					cachedPackages++
				}
				if output[key] == nil {
					output[key] = &bytes.Buffer{}
				}
				output[key].WriteString(e.Output)
			case "pass", "fail":
				if e.Test != "" && e.Action == "pass" && !strings.Contains(e.Test, "/") {
					passed++
				}
				if e.Action == "fail" {
					if b := output[key]; b != nil {
						fmt.Fprint(os.Stderr, b.String())
					}
					name := e.Package + " " + e.Test
					if e.Test == "" {
						name = "package " + e.Package
					}
					// A package and a parent case fail with the case that says why.
					if reason := reasonOf(output[key]); reason != "" {
						reasons = append(reasons, name+": "+reason)
					} else {
						failed = append(failed, name)
					}
				}
			}
		}
		if err := sc.Err(); err != nil {
			return fmt.Errorf("read go test %s output: %w", dirs[i], err)
		}
	}

	fmt.Fprintf(os.Stderr, "T1 cache hits: %d of %d packages\n", cachedPackages, len(dirs))
	fmt.Fprintf(os.Stderr, "T1: %d cases, CPU (user + sys) %.1fs, wall %.1fs\n", len(cases), cpu.Seconds(), wall.Seconds())
	var red []string
	failed = append(failed, reasons...)
	for _, f := range failed {
		fmt.Fprintln(os.Stderr, "T1 FAIL:", f)
	}
	if len(failed) > 0 {
		red = append(red, fmt.Sprintf("%d failed", len(failed)))
	}
	if len(runErrs) > 0 && len(failed) == 0 {
		red = append(red, runErrs...)
	}
	if passed != len(cases) && len(failed) == 0 {
		red = append(red, fmt.Sprintf("%d of %d cases passed", passed, len(cases)))
	}
	if len(red) > 0 {
		return fmt.Errorf("red: %s", strings.Join(red, "; "))
	}
	return nil
}

var (
	reasonStart   = regexp.MustCompile(`^\s*[^\s:]+_test\.go:\d+: |^panic: |^knowledge corpus not synced`)
	endOfReason   = regexp.MustCompile(`^(---|===|FAIL|[^\s:]+_test\.go:\d+: )`)
	compilerError = regexp.MustCompile(`^\S+\.go:\d+:\d+: `)
)

// reasonOf is the first line that says why and the last one, each with its next two lines, on one line, or "".
// A case logs its steps in the same form, so the first alone may be a step that passed.
func reasonOf(out *bytes.Buffer) string {
	if out == nil {
		return ""
	}
	var reasons []string
	lines := strings.Split(out.String(), "\n")
	for i, line := range lines {
		if !reasonStart.MatchString(line) {
			continue
		}
		said := []string{strings.TrimSpace(line)}
		for _, next := range lines[i+1 : min(i+3, len(lines))] {
			if next = strings.TrimSpace(next); next == "" || endOfReason.MatchString(next) {
				break
			}
			said = append(said, next)
		}
		reasons = append(reasons, strings.Join(said, " "))
	}
	if len(reasons) > 2 {
		reasons = []string{reasons[0], reasons[len(reasons)-1]}
	}
	return strings.Join(reasons, " ... ")
}

// packageRun is one package's go test -json run: its stdout, its CPU (user + sys, test binary
// included) and why it did not exit 0.
type packageRun struct {
	stdout []byte
	cpu    time.Duration
	err    error
}

// goTest runs the named cases of one package; it takes one package by construction (runCases).
func goTest(root string, env []string, dir string, names []string) packageRun {
	// CI vets every package on main.
	args := []string{"test", "-vet=off", "-json", "-run", "^(" + strings.Join(names, "|") + ")$", dir}
	cmd := exec.CommandContext(context.Background(), "go", args...)
	cmd.Dir, cmd.Env, cmd.Stderr = root, env, os.Stderr
	out, err := cmd.Output()
	r := packageRun{stdout: out, err: err}
	if cmd.ProcessState != nil {
		r.cpu = cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()
	}
	return r
}

func gitFiles(root, pattern string) ([]string, error) {
	out, err := gitOut(root, "ls-files", "-z", "--", pattern)
	if err != nil {
		return nil, fmt.Errorf("git ls-files %s: %w", pattern, err)
	}
	var files []string
	for f := range strings.SplitSeq(out, "\x00") {
		if f != "" {
			files = append(files, f)
		}
	}
	return files, nil
}

func readFiles(root, pattern string) (map[string][]byte, error) {
	files, err := gitFiles(root, pattern)
	if err != nil {
		return nil, fmt.Errorf("find %s: %w", pattern, err)
	}
	contents := make(map[string][]byte, len(files))
	for _, f := range files {
		data, err := os.ReadFile(path.Join(root, f))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", f, err)
		}
		contents[f] = data
	}
	return contents, nil
}

func gitOut(dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(context.Background(), "git", args...)
	cmd.Dir = dir
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return string(out), nil
}
