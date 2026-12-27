// Command e2e-live runs every live test (e2e/, tag e2e) once in Zerops projects it creates for the
// run and deletes afterwards. docs/spec-testing-architecture.md §3a says what it needs:
//
//	go run ./scripts/e2e-live                   the whole run, about an hour
//	go run ./scripts/e2e-live -run 'Box|Scale'  only the tests the pattern names
//	go run ./scripts/e2e-live -keep             leaves the projects up, to look into a red test
//	go run ./scripts/e2e-live -down <dir>       deletes what a killed or kept run left, from its output directory
//
// It exits 0 when every test passed, by itself or on one of two repeats, and nothing was left behind.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	recipeTest = "TestBootstrapRecipeRoute_AuthoredSlug_LiveURL" // needs a project of its own with no service but zcp
	repeats    = 2

	passed, failed, skipped = "PASS", "FAIL", "SKIP"
)

// updateTests need the go command, which a zcp container lacks.
var updateTests = []string{"TestE2E_AsyncUpdate", "TestE2E_AsyncUpdate_NoUpdate"}

func main() {
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e-live:", err)
		os.Exit(1)
	}
	configPath := flag.String("config", filepath.Join(home, ".zerops-dev", "e2e-live.env"), "file with the run's settings")
	pattern := flag.String("run", "", "run only the tests this pattern names")
	keep := flag.Bool("keep", false, "leave the projects up, to look into a red test; -down deletes them")
	down := flag.String("down", "", "delete what the run with this output directory left, and stop")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	ok, err := run(ctx, *configPath, *pattern, *down, *keep)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e-live:", err)
	}
	if err != nil || !ok {
		os.Exit(1)
	}
}

func run(ctx context.Context, configPath, pattern, downDir string, keep bool) (ok bool, err error) {
	cfg, err := readConfig(configPath)
	if err != nil {
		return false, err
	}
	l, err := newLab(cfg, downDir) //nolint:contextcheck // the clients it opens take none
	if err != nil {
		return false, err
	}
	defer l.close()
	if downDir != "" {
		return true, l.down(ctx)
	}
	fmt.Println("output:", l.dir)
	defer func() {
		if keep {
			fmt.Printf("kept; delete with: go run ./scripts/e2e-live -down %s\n", l.dir)
			return
		}
		if e := l.down(ctx); e != nil {
			ok, err = false, errors.Join(err, fmt.Errorf("left behind (go run ./scripts/e2e-live -down %s): %w", l.dir, e))
		}
	}()

	binary := filepath.Join(l.dir, "e2e-test")
	build := exec.CommandContext(ctx, "go", "test", "-c", "-tags", "e2e", "-o", binary, "./e2e/")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	if out, e := build.CombinedOutput(); e != nil {
		return false, fmt.Errorf("build the tests: %w\n%s", e, out)
	}
	if e := l.up(ctx, binary); e != nil {
		return false, e
	}
	return l.runTests(ctx, pattern)
}

// verdict is one test's outcome over its runs.
type verdict struct {
	name, state string
	took        string
	runs        int
	log         string
	red         string // the log of a first red run that a repeat passed
}

var resultLine = regexp.MustCompile(`(?m)^--- (PASS|FAIL|SKIP): (\S+) \(([^)]*)\)`)

func verdicts(log []byte, file string) []verdict {
	found := resultLine.FindAllSubmatch(log, -1)
	out := make([]verdict, 0, len(found))
	for _, m := range found {
		out = append(out, verdict{name: string(m[2]), state: string(m[1]), took: string(m[3]), runs: 1, log: file})
	}
	return out
}

func (l *lab) runTests(ctx context.Context, pattern string) (bool, error) {
	args := []string{"-test.skip", "^(" + recipeTest + "|" + strings.Join(updateTests, "|") + ")$"}
	if pattern != "" {
		args = append(args, "-test.run", pattern)
	}
	wants := func(test string) bool {
		matched, err := regexp.MatchString(pattern, test)
		return err == nil && matched
	}

	recipe := make(chan []verdict, 1)
	recipeErr := make(chan error, 1)
	go func() {
		var v []verdict
		var err error
		if wants(recipeTest) {
			v, err = l.inContainer(ctx, "recipe", "recipe", "-test.run", "^"+recipeTest+"$")
		}
		recipe <- v
		recipeErr <- err
	}()
	all, err := l.inContainer(ctx, "live", "main", args...)
	all = append(all, <-recipe...)
	err = errors.Join(err, <-recipeErr)
	updates := slices.DeleteFunc(slices.Clone(updateTests), func(test string) bool { return !wants(test) })
	if err == nil && len(updates) > 0 {
		// Last: a run's start deletes the test services of its project.
		var v []verdict
		v, err = l.onLaptop(ctx, updates...)
		all = append(all, v...)
	}

	for i := range all {
		for n := 1; n <= repeats && all[i].state == failed && ctx.Err() == nil; n++ {
			again, e := l.repeat(ctx, all[i].name, n)
			if e != nil {
				err = errors.Join(err, e)
				break
			}
			all[i].runs++
			if again.state == passed {
				all[i].state, all[i].red = passed, all[i].log
			}
			all[i].log = again.log
		}
	}
	return l.report(all) && err == nil, err
}

func (l *lab) repeat(ctx context.Context, test string, n int) (verdict, error) {
	name := fmt.Sprintf("%s-%d", test, n)
	var v []verdict
	var err error
	switch {
	case slices.Contains(updateTests, test):
		v, err = l.onLaptop(ctx, test)
	case test == recipeTest:
		v, err = l.inContainer(ctx, "recipe", name, "-test.run", "^"+test+"$")
	default:
		v, err = l.inContainer(ctx, "live", name, "-test.run", "^"+test+"$")
	}
	for _, x := range v {
		if x.name == test {
			return x, err
		}
	}
	return verdict{}, errors.Join(err, fmt.Errorf("the repeat of %s gave no result", test))
}

// report prints one line per test and why the red ones failed.
func (l *lab) report(all []verdict) bool {
	count := map[string]int{}
	for _, v := range all {
		count[v.state]++
		note := ""
		if v.runs > 1 {
			note = fmt.Sprintf("  (run %d times)", v.runs)
		}
		fmt.Printf("%s  %-60s %s%s\n", v.state, v.name, v.took, note)
	}
	for _, v := range all {
		if v.red != "" {
			v.state, v.log = failed, v.red
			fmt.Printf("\nred before it passed: %s, %s\n%s", v.name, v.log, why(v))
		} else if v.state != passed {
			fmt.Printf("\n%s %s, %s\n%s", v.state, v.name, v.log, why(v))
		}
	}
	fmt.Printf("\n%d passed, %d failed, %d skipped; logs in %s\n", count[passed], count[failed], count[skipped], l.dir)
	return len(all) > 0 && count[failed] == 0 && count[skipped] == 0
}

var assertion = regexp.MustCompile(`^\s+\w+_test\.go:\d+: `)

// why returns the last assertions of the test in its log.
func why(v verdict) string {
	log, err := os.ReadFile(v.log)
	if err != nil {
		return err.Error() + "\n"
	}
	_, part, _ := bytes.Cut(log, []byte("=== RUN   "+v.name+"\n"))
	if i := bytes.Index(part, []byte("--- "+v.state+": "+v.name+" ")); i >= 0 {
		part = part[:i]
	}
	var lines []string
	for line := range strings.Lines(string(part)) {
		if assertion.MatchString(line) {
			lines = append(lines, "  "+strings.TrimSpace(line[:min(len(line), 600)])+"\n")
		}
	}
	return strings.Join(lines[max(0, len(lines)-5):], "")
}

// wait polls until done says yes, the time is up or ctx ends.
func wait(ctx context.Context, what string, limit, every time.Duration, done func() (bool, error)) error {
	deadline := time.Now().Add(limit)
	for {
		ok, err := done()
		if ok {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.Join(fmt.Errorf("%s: not within %s", what, limit), err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: %w", what, ctx.Err())
		case <-time.After(every):
		}
	}
}
