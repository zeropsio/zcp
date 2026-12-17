package ops

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/ops/checks.go | if len(*file.Checks) > MaxChecks { → if false {
// witness: internal/ops/checks.go | c.TimeoutSeconds = defaultCheckTimeout → c.TimeoutSeconds = 0
func TestParseChecks_CKParse_ADeclarationIsReadWhole(t *testing.T) {
	t.Parallel()
	nine := `{"checks":[` + strings.Repeat(`{"name":"x","part":"apidev","command":"true"},`, 8) + `{"name":"y","part":"apidev","command":"true"}]}`
	for _, tc := range []struct {
		name, body, want string
		checks           []Check
	}{
		{name: "absent"},
		{name: "defaults", body: `{"checks":[{"name":"unit","part":"apidev","command":"go test ./..."}]}`,
			checks: []Check{{Name: "unit", Part: "apidev", Command: "go test ./...", Cwd: ".", TimeoutSeconds: 600}}},
		{name: "stated", body: `{"checks":[{"name":"lint","part":"webdev","command":"npm run lint","cwd":"web/","timeoutSeconds":90}]}`,
			checks: []Check{{Name: "lint", Part: "webdev", Command: "npm run lint", Cwd: "web", TimeoutSeconds: 90}}},
		{name: "not JSON", body: "checks: []", want: "is not a checks declaration"},
		{name: "unknown field", body: `{"checks":[{"name":"a","part":"p","command":"c","shell":"bash"}]}`, want: "is not a checks declaration"},
		{name: "no list", body: `{}`, want: `names no "checks" list`},
		{name: "nine", body: nine, want: "declares 9 checks, at most 8"},
		{name: "repeated name", body: `{"checks":[{"name":"a","part":"p","command":"c"},{"name":"a","part":"p","command":"d"}]}`, want: `repeats the name "a"`},
		{name: "long name", body: `{"checks":[{"name":"` + strings.Repeat("n", 41) + `","part":"p","command":"c"}]}`, want: "40"},
		{name: "two lines", body: `{"checks":[{"name":"a","part":"p","command":"a\nb"}]}`, want: "one line"},
		{name: "no command", body: `{"checks":[{"name":"a","part":"p","command":""}]}`, want: "command"},
		{name: "no part", body: `{"checks":[{"name":"a","command":"c"}]}`, want: "part"},
		{name: "outside", body: `{"checks":[{"name":"a","part":"p","command":"c","cwd":"../x"}]}`, want: "cwd"},
		{name: "too short", body: `{"checks":[{"name":"a","part":"p","command":"c","timeoutSeconds":5}]}`, want: "30"},
		{name: "too long", body: `{"checks":[{"name":"a","part":"p","command":"c","timeoutSeconds":3600}]}`, want: "1800"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			checks, err := ParseChecks(tc.body)
			if tc.want == "" {
				if err != nil || len(checks) != len(tc.checks) {
					t.Fatalf("ParseChecks = %+v, %v; want %+v", checks, err, tc.checks)
				}
				for i := range checks {
					if checks[i] != tc.checks[i] {
						t.Errorf("check %d = %+v, want %+v", i, checks[i], tc.checks[i])
					}
				}
				return
			}
			var declared *ChecksDeclarationError
			if !errors.As(err, &declared) || !strings.Contains(err.Error(), tc.want) || !strings.HasPrefix(err.Error(), ChecksPath+": ") {
				t.Errorf("ParseChecks(%s) error = %v, want a declaration error naming %q", tc.name, err, tc.want)
			}
		})
	}
}

// checkFixture is a lease fixture whose pool records testRepo and whose ssh
// answers a check run with answer.
func checkFixture(t *testing.T, answer string) (*leaseFixture, *leaseSSH) {
	t.Helper()
	fx := newLeaseFixture(t)
	fx.swarm.acquired = acquiredAs(4)
	fx.deps.PoolRepository = func(string) (string, bool) { return testRepo, false }
	ssh := &leaseSSH{fn: func(_, command string) ([]byte, error) {
		if strings.Contains(command, checkExitMarker) {
			return []byte(answer), nil
		}
		return nil, nil
	}}
	fx.deps.SSH = ssh
	return fx, ssh
}

const (
	checkTestHead = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	checkTestMain = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// witness: internal/ops/check_run.go | _, _ = rp.api.Release(relCtx, got.Container.ID, got.Lease.Secret(), true) → _, _ = rp.api.Release(relCtx, got.Container.ID, got.Lease.Secret(), false)
// witness: internal/ops/check_run.go | "git -c user.name=zcp -c user.email=zcp@check.invalid merge -q --no-edit "+q(source.Main)) → "true")
func TestRunPoolCheck_CKOwnContainer_RunsTheJoinedSourceAndGivesTheContainerBack(t *testing.T) {
	t.Parallel()
	fx, ssh := checkFixture(t, checkExitMarker+"0\nok\n")
	check := Check{Name: "unit", Part: testPoolHost, Command: "make test", Cwd: "api", TimeoutSeconds: 120}
	run, err := RunPoolCheck(context.Background(), fx.deps, testPoolHost, CheckSource{Head: checkTestHead, Main: checkTestMain}, check)
	if err != nil || !run.Passed || run.Reason != "" {
		t.Fatalf("RunPoolCheck = %+v, %v; want a pass", run, err)
	}
	if len(fx.swarm.acquireReqs) != 1 || len(fx.swarm.releases) != 1 || fx.swarm.releases[0] != (fakeRelease{id: "c-abc", lease: testLease, reset: true}) {
		t.Errorf("acquires %+v, releases %+v; want one container taken and given back reset", fx.swarm.acquireReqs, fx.swarm.releases)
	}
	if len(ssh.calls) != 2 {
		t.Fatalf("ssh calls = %+v, want the checkout and the run", ssh.calls)
	}
	checkout, command := ssh.calls[0].command, ssh.calls[1].command
	for _, want := range []string{"checkout -q -f --detach '" + checkTestHead + "'", "merge -q --no-edit '" + checkTestMain + "'", "'" + testRepo + "'"} {
		if !strings.Contains(checkout, want) {
			t.Errorf("checkout %q lacks %q", checkout, want)
		}
	}
	for _, want := range []string{"cd '/var/www/api'", "timeout -k 10 120 sh -c 'make test'"} {
		if !strings.Contains(command, want) {
			t.Errorf("run %q lacks %q", command, want)
		}
	}
	if ssh.calls[0].hostname != nodeHostname(4) || ssh.calls[1].hostname != nodeHostname(4) {
		t.Errorf("ssh hosts = %+v, want the taken container", ssh.calls)
	}
	if entries, _ := os.ReadDir(filepath.Join(fx.stateDir, "leases")); len(entries) != 0 {
		t.Errorf("a check left lease records %v", entries)
	}
}

// witness: internal/ops/check_run.go | case status == checkTimeoutExit || status == checkKilledExit: → case false:
// witness: internal/ops/check_run.go | return string([]rune(reason)[:checkReasonMax-1]) + "…" → return reason
func TestRunPoolCheck_CKVerdict_AFailureSaysItsLastLine(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 400)
	for _, tc := range []struct {
		name, answer, reason string
		timedOut             bool
	}{
		{name: "last line", answer: checkExitMarker + "1\nrunning\nFAIL: marker file present\n\n", reason: "FAIL: marker file present"},
		{name: "silent", answer: checkExitMarker + "2\n", reason: "exited with status 2"},
		{name: "timed out", answer: checkExitMarker + "124\nstill going\n", reason: "timed out after 30 s", timedOut: true},
		{name: "long", answer: checkExitMarker + "1\n" + long + "\n", reason: strings.Repeat("x", 299) + "…"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fx, _ := checkFixture(t, tc.answer)
			run, err := RunPoolCheck(context.Background(), fx.deps, testPoolHost, CheckSource{Head: checkTestHead}, Check{Name: "a", Part: testPoolHost, Command: "c", Cwd: ".", TimeoutSeconds: 30})
			if err != nil || run.Passed || run.Reason != tc.reason || run.TimedOut != tc.timedOut {
				t.Errorf("RunPoolCheck = %+v, %v; want failed with %q", run, err, tc.reason)
			}
			if run.Output == "" && tc.name != "silent" {
				t.Errorf("output = %q, want the command's", run.Output)
			}
		})
	}
}

// witness: internal/ops/check_run.go | return "", status == checkNotFoundExit || status == checkNotExecutableExit → return "", false
// witness: internal/ops/check_run.go | "can't spawn worker thread", "Resource temporarily unavailable", "EAGAIN", "fork: retry", "Cannot allocate memory", → "fork: retry",
func TestRunPoolCheck_CKEnvironment_AMissingToolSaysThePoolsImage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, answer, line string
	}{
		{name: "not found, silent", answer: checkExitMarker + "127\n"},
		{name: "not found", answer: checkExitMarker + "127\nsh: 1: oxlint: not found\n", line: "sh: 1: oxlint: not found"},
		{name: "module", answer: checkExitMarker + "1\nError: Cannot find module 'vitest'\n    at Module._resolve\n", line: "Error: Cannot find module 'vitest'"},
		{name: "threads", answer: checkExitMarker + "101\nthread 'main' panicked: can't spawn worker thread: Resource temporarily unavailable (os error 11)\nnote: run with RUST_BACKTRACE=1\n",
			line: "thread 'main' panicked: can't spawn worker thread: Resource temporarily unavailable (os error 11)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fx, _ := checkFixture(t, tc.answer)
			run, err := RunPoolCheck(context.Background(), fx.deps, testPoolHost, CheckSource{Head: checkTestHead}, Check{Name: "a", Part: testPoolHost, Command: "c", Cwd: ".", TimeoutSeconds: 30})
			if err != nil || run.Passed || !strings.HasPrefix(run.Reason, checkEnvironmentPrefix) || !strings.Contains(run.Reason, tc.line) {
				t.Errorf("RunPoolCheck = %+v, %v; want the environment's reason with %q", run, err, tc.line)
			}
		})
	}
	// A failing assertion stays the code's.
	if got := CheckReason("FAIL: marker file present\n", 1); got != "FAIL: marker file present" {
		t.Errorf("CheckReason = %q, want the code's own line", got)
	}
}

// witness: internal/ops/check_run.go | return ownScopeStep(ownScopeCheck) + threadDefaultsStep() + "{ cd " → return "{ cd "
// witness: internal/ops/service_run.go | b.WriteString(threadDefaultsStep()) → b.WriteString("")
func TestRunPoolCheck_CKScope_ACheckRunsInItsOwnScopeSizedToTheContainer(t *testing.T) {
	t.Parallel()
	check := checkRunCommand(Check{Name: "a", Part: testPoolHost, Command: "c", Cwd: ".", TimeoutSeconds: 30})
	if !strings.HasPrefix(check, ownScopeStep(ownScopeCheck)+threadDefaultsStep()) {
		t.Errorf("check script does not start in its own scope sized to the container:\n%s", check)
	}
	bin := t.TempDir()
	writeFakeSudo(t, bin, filepath.Join(t.TempDir(), "sudo-args"), 1)
	if err := os.WriteFile(filepath.Join(bin, "nproc"), []byte("#!/bin/sh\necho 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	probe := []string{"/bin/sh", "-c", "echo $RAYON_NUM_THREADS $OMP_NUM_THREADS"}
	if out, _, code := runScoped(t, BuildServiceRunCommand(t.TempDir(), probe), bin, ""); code != 0 || strings.TrimSpace(out) != "2 2" {
		t.Errorf("zcp run sees %q (exit %d), want the container's 2 CPUs for both pools", out, code)
	}
	if out, _, _ := runScoped(t, BuildServiceRunCommand(t.TempDir(), probe), bin, "", "RAYON_NUM_THREADS=1"); strings.TrimSpace(out) != "1 2" {
		t.Errorf("zcp run sees %q, want the repository's own RAYON_NUM_THREADS kept", out)
	}
}

// witness: internal/ops/check_run.go | return CheckRun{}, fmt.Errorf("%s: %w", pool, ErrNoCheckContainer) → return CheckRun{}, fmt.Errorf("%s: %w", pool, err)
func TestRunPoolCheck_CKNoContainer_AnswersTheSentinelAndReleasesNothing(t *testing.T) {
	t.Parallel()
	fx, ssh := checkFixture(t, "")
	fx.swarm.acquireErr = &platform.SwarmError{Status: 409, Reason: platform.SwarmReasonAllReserved}
	_, err := RunPoolCheck(context.Background(), fx.deps, testPoolHost, CheckSource{Head: checkTestHead}, Check{Name: "a", Part: testPoolHost, Command: "c", Cwd: ".", TimeoutSeconds: 30})
	if !errors.Is(err, ErrNoCheckContainer) || len(fx.swarm.releases) != 0 || len(ssh.calls) != 0 {
		t.Errorf("err = %v, releases %+v, ssh %+v; want ErrNoCheckContainer and nothing run or released", err, fx.swarm.releases, ssh.calls)
	}
}
