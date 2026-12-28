// Tests for: ops/lease_checkout.go — a branch new to origin is cut from the
// group's base commit, and the checkout answers the commit it cut from
// (docs/spec-workflows.md §8 DP-6, DP-17).
package ops

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/state/leases"
)

// runCheckoutFrom runs the composed command with base in workDir the way ssh
// would hand it to the container's shell, and returns its output and error.
func runCheckoutFrom(t *testing.T, workDir, repo, branch, base string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "sh", "-c", leaseCheckoutCommand(workDir, repo, branch, base, "")) //nolint:gosec // running the composed command is the test
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// advanceMain puts one more commit on origin's main and returns it.
func advanceMain(t *testing.T, origin string) string {
	t.Helper()
	work := t.TempDir()
	gitIn(t, work, "clone", "-q", "-b", "main", origin, ".")
	if err := os.WriteFile(filepath.Join(work, "later.txt"), []byte("l"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, work, "add", "-A")
	gitIn(t, work, "commit", "-q", "-m", "later")
	gitIn(t, work, "push", "-q", "origin", "main")
	return gitIn(t, work, "rev-parse", "HEAD")
}

// TestLeaseCheckout_NewBranch_CutFromTheGroupsBase: a branch new to origin is
// cut from the base the group recorded, even after main moved on; without a
// base it is cut from origin/main. Either way the checkout answers the commit
// it cut from, and a branch already on origin is tracked and answers none.
func TestLeaseCheckout_NewBranch_CutFromTheGroupsBase(t *testing.T) {
	t.Parallel()
	origin, mainSHA, featSHA := originWithBranches(t)
	laterSHA := advanceMain(t, origin)

	fromBase := imageLeftovers(t)
	out, err := runCheckoutFrom(t, fromBase, origin, "brand-new", mainSHA)
	if err != nil {
		t.Fatalf("checkout from the base: %v\n%s", err, out)
	}
	if got := gitIn(t, fromBase, "rev-parse", "HEAD"); got != mainSHA {
		t.Errorf("HEAD = %s, want the group's base %s (main has moved on to %s)", got, mainSHA, laterSHA)
	}
	if base, ok := checkoutBase(out); !ok || base != mainSHA {
		t.Errorf("answered base = %q (%v), want %s:\n%s", base, ok, mainSHA, out)
	}

	fromMain := imageLeftovers(t)
	out, err = runCheckoutFrom(t, fromMain, origin, "brand-new", "")
	if err != nil {
		t.Fatalf("checkout without a base: %v\n%s", err, out)
	}
	if got := gitIn(t, fromMain, "rev-parse", "HEAD"); got != laterSHA {
		t.Errorf("HEAD = %s, want origin/main %s", got, laterSHA)
	}
	if base, ok := checkoutBase(out); !ok || base != laterSHA {
		t.Errorf("answered base = %q (%v), want origin/main %s:\n%s", base, ok, laterSHA, out)
	}

	tracked := imageLeftovers(t)
	out, err = runCheckoutFrom(t, tracked, origin, "feat", mainSHA)
	if err != nil {
		t.Fatalf("checkout of a branch on origin: %v\n%s", err, out)
	}
	if got := gitIn(t, tracked, "rev-parse", "HEAD"); got != featSHA {
		t.Errorf("HEAD = %s, want origin/feat %s (a branch on origin is tracked, whatever the base)", got, featSHA)
	}
	if base, ok := checkoutBase(out); ok {
		t.Errorf("a tracked branch answered base %q", base)
	}
}

// A base origin does not have (main was rewritten since) fails the checkout,
// saying so, rather than cutting the branch from another commit than the
// group's.
func TestLeaseCheckout_BaseNotOnOrigin_FailsNamingIt(t *testing.T) {
	t.Parallel()
	origin, _, _ := originWithBranches(t)
	const gone = "0123456789abcdef0123456789abcdef01234567"
	out, err := runCheckoutFrom(t, imageLeftovers(t), origin, "brand-new", gone)
	if err == nil {
		t.Fatalf("a checkout from a base origin lacks succeeded:\n%s", out)
	}
	if !strings.Contains(out, gone) {
		t.Errorf("output does not name the base:\n%s", out)
	}
}

// The base reaches the command only as a full commit id, shell-quoted.
func TestLeaseCheckoutCommand_BaseIsACommitID(t *testing.T) {
	t.Parallel()
	const base = "9f8e7d6c5b4a39281706f5e4d3c2b1a098765432"
	cmd := leaseCheckoutCommand("/var/www", "https://github.com/acme/app", "feat", base, "")
	if !strings.Contains(cmd, shellQuote(base)) {
		t.Errorf("command does not carry the quoted base:\n%s", cmd)
	}
	if strings.Contains(cmd, "--no-track origin/main") {
		t.Errorf("a command with a base still cuts from origin/main:\n%s", cmd)
	}
	if got := leaseCheckoutCommand("/var/www", "https://github.com/acme/app", "feat", "main; touch x", ""); strings.Contains(got, "touch x") {
		t.Errorf("a base that is no commit id reached the command:\n%s", got)
	}
}

// TestLeaseCheckout_AnswersTheContainersStableNumber: a lease's preview port
// follows its container's stable number, which only the container knows
// (ZEROPS_StableNumber in its sessions' env), so the checkout answers it on a
// line of its own — tracked branch or new — for the record to keep; a session
// without one answers an empty number.
func TestLeaseCheckout_AnswersTheContainersStableNumber(t *testing.T) {
	t.Parallel()
	origin, _, _ := originWithBranches(t)
	tests := []struct {
		name, branch, env, want string
	}{
		{name: "a branch origin has", branch: "feat", env: "ZEROPS_StableNumber=2", want: "@@zcp-lease slot 2\n"},
		{name: "a branch new to origin", branch: "brand-new", env: "ZEROPS_StableNumber=7", want: "@@zcp-lease slot 7\n"},
		{name: "a session without a stable number", branch: "feat", want: "@@zcp-lease slot \n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cmd := exec.CommandContext(context.Background(), "sh", "-c", leaseCheckoutCommand(imageLeftovers(t), origin, tt.branch, "", "")) //nolint:gosec // running the composed command is the test
			cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "ZEROPS_StableNumber=")
			if tt.env != "" {
				cmd.Env = append(cmd.Env, tt.env)
			}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("checkout: %v\n%s", err, out)
			}
			if !strings.Contains(string(out), tt.want) {
				t.Errorf("answer %q lacks %q", out, tt.want)
			}
		})
	}
}

// witness: internal/ops/lease_checkout.go | git for-each-ref refs/heads refs/stash → git for-each-ref refs/heads
func TestLeaseCheckout_LPResumeStash_AStashIsTheAgentsWork(t *testing.T) {
	t.Parallel()
	origin, _, _ := originWithBranches(t)
	work := t.TempDir()
	runCheckout(t, work, origin, "feat")
	gitIn(t, work, "checkout", "-q", "--detach")
	gitIn(t, work, "branch", "-q", "-D", "feat")
	guardFile(t, work, "half-done.txt")
	gitIn(t, work, "stash", "push", "-q", "--include-untracked")

	cmd := exec.CommandContext(t.Context(), "sh", "-c", leaseResumeCommandFrom(work, origin, "other", "", "", "", "", leases.Record{}, false)) //nolint:gosec // zcp's own command over test paths
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	if out, err := cmd.CombinedOutput(); exitStatus(err) != leaseUnfinishedExit {
		t.Errorf("resume = %v, want exit %d with nothing changed: %s", err, leaseUnfinishedExit, out)
	}
	if got := gitIn(t, work, "stash", "list"); !strings.Contains(got, "stash@{0}") {
		t.Errorf("stash list = %q, want the stash kept", got)
	}
}

// witness: internal/ops/lease_checkout.go | unsetOnFail(leaseIgnoreCommand(), → unsetOnFail("true",
// witness: internal/hq/checkout.go | []string{topology.InstalledIgnore}, topology.EnvFiles...) → []string{topology.InstalledIgnore}, topology.EnvFiles[:1]...)
// witness: internal/ops/lease_checkout.go | git.KeyHookCommand() → "true"+git.KeyHookCommand()[:0]
// witness: internal/ops/git/secret_rule.go | secretHook(false) → secretHook(true)
// witness: internal/ops/git/secret_rule.go | keyHookMark = "# zcp-lease " → keyHookMark = "# zcp "
func TestLeaseCheckout_LPSecret_AddAllTakesNoSecretFile(t *testing.T) {
	t.Parallel()
	origin, _, _ := originWithBranches(t)
	run := func(command string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "sh", "-c", command)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	write := func(dir, file, body string) {
		t.Helper()
		path := filepath.Join(dir, file)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(body), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	staged := func(dir, want string) {
		t.Helper()
		gitIn(t, dir, "add", "-A")
		if got := strings.Join(strings.Fields(gitIn(t, dir, "diff", "--cached", "--name-only")), " "); got != want {
			t.Errorf("add -A staged %q, want %q", got, want)
		}
	}
	fill := func(dir string) {
		for _, file := range []string{".env", "api/.env", "api/.env.local", "api/.env.test.local", "node_modules/x/index.js", ".env.example", "api/main.ts"} {
			write(dir, file, "KEY=1")
		}
	}
	resume := func(dir, branch string) {
		run(leaseResumeCommandFrom(dir, origin, branch, "", "", "", "", leases.Record{}, false))
	}

	fresh := imageLeftovers(t)
	runCheckout(t, fresh, origin, "brand-new")
	fill(fresh)
	staged(fresh, ".env.example api/main.ts")
	resume(fresh, "brand-new")
	exclude, err := os.ReadFile(filepath.Join(fresh, ".git", "info", "exclude"))
	if err != nil || strings.Count(string(exclude), "**/.env\n") != 1 {
		t.Errorf("a copy acquired again holds %q (%v), want each line once", exclude, err)
	}
	gitIn(t, fresh, "add", "-f", ".env")
	gitIn(t, fresh, "commit", "-qm", "on purpose")
	write(fresh, ".env", "KEY=2")
	staged(fresh, ".env")

	// A copy an older zcp cut has no such line until its next acquire.
	held := imageLeftovers(t)
	runCheckout(t, held, origin, "held")
	if err := os.Remove(filepath.Join(held, ".git", "info", "exclude")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(held, ".git", "hooks", "pre-commit")); err != nil {
		t.Fatal(err)
	}
	resume(held, "held")
	fill(held)
	staged(held, ".env.example api/main.ts")

	write(held, "api/server.key", "x")
	write(held, "api/web.pem", keyFile)
	write(held, "api/ca.pem", certificateFile)
	gitIn(t, held, "add", "-A")
	if said, made := commitIn(t, held); !made || !strings.Contains(said, "api/server.key (a private key), api/web.pem (a private key)") {
		t.Errorf("made = %v, says %q, want a commit without the keys", made, said)
	}
	if got := strings.Join(strings.Fields(gitIn(t, held, "diff", "--name-only", "HEAD~1", "HEAD")), " "); got != ".env.example api/ca.pem api/main.ts" {
		t.Errorf("the commit took %q", got)
	}
	run(GitEnsureRepoHeadCommand(held)) // as each deploy from the copy does
	gitIn(t, held, "add", "-f", ".env")
	if said, made := commitIn(t, held); !made {
		t.Errorf("after a deploy an env file added on purpose gets no commit: %s", said)
	}
}
