// Tests for: ops/lease_checkout.go — an automatic release at a settled head
// reads each copy of the branch (checkoutSettled).

package ops

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

// shellCheckoutSSH runs each command in dir the way ssh hands it to the
// container's shell, /var/www standing for dir.
type shellCheckoutSSH struct{ dir string }

func (s shellCheckoutSSH) ExecSSH(ctx context.Context, host, command string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "sh", "-c", strings.ReplaceAll(command, shellQuote(LeaseWorkDir), shellQuote(s.dir))) //nolint:gosec // G204: the commands under test, in a temp checkout
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, &platform.SSHExecError{Hostname: host, Output: string(out), Err: err}
	}
	return out, nil
}

func (s shellCheckoutSSH) ExecSSHStdin(ctx context.Context, host, command string, _ []byte) ([]byte, error) {
	return s.ExecSSH(ctx, host, command)
}

func (s shellCheckoutSSH) ExecSSHBackground(ctx context.Context, host, command string, _ time.Duration) ([]byte, error) {
	return s.ExecSSH(ctx, host, command)
}

// pushOn puts one more commit on origin's branch from a clone of its own and
// returns it: a commit made in another copy of the branch.
func pushOn(t *testing.T, origin, branch, file string) string {
	t.Helper()
	work := t.TempDir()
	gitIn(t, work, "clone", "-q", "-b", branch, origin, ".")
	commitFile(t, work, file)
	gitIn(t, work, "push", "-q", "origin", branch)
	return gitIn(t, work, "rev-parse", "HEAD")
}

// commitFile commits a new file named file in work.
func commitFile(t *testing.T, work, file string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(work, file), []byte(file), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, work, "add", "-A")
	gitIn(t, work, "commit", "-q", "-m", file)
}

// witness: internal/ops/lease_checkout.go | holds, known, err := settledHolds(ctx, d.SSH, alias, head, settled) → holds, known, err := false, true, error(nil)
// witness: internal/ops/lease_checkout.go | if err != nil || dirty || checkedOut != branch || head == "" { → if err != nil || dirty && false || checkedOut != branch || head == "" {
func TestLeaseRelease_LPSettledBehind_ACopyTheSettledHeadHoldsIsSettled(t *testing.T) {
	t.Parallel()
	requireGit(t)
	for _, tc := range []struct {
		name    string
		arrange func(t *testing.T, origin, work string) (settled string)
		want    bool
	}{
		{"at the settled head", func(t *testing.T, _, work string) string {
			t.Helper()
			return gitIn(t, work, "rev-parse", "HEAD")
		}, true},
		{"behind it, another copy having moved the branch on", func(t *testing.T, origin, _ string) string {
			t.Helper()
			return pushOn(t, origin, "feat", "worker.txt")
		}, true},
		{"past it, with a commit of its own", func(t *testing.T, _, work string) string {
			t.Helper()
			settled := gitIn(t, work, "rev-parse", "HEAD")
			commitFile(t, work, "later.txt")
			gitIn(t, work, "push", "-q", "origin", "feat")
			return settled
		}, false},
		{"beside it, on a history the settled head does not hold", func(t *testing.T, origin, work string) string {
			t.Helper()
			settled := pushOn(t, origin, "feat", "worker.txt")
			commitFile(t, work, "own.txt")
			return settled
		}, false},
		{"behind a head origin holds on no branch", func(t *testing.T, _, _ string) string {
			t.Helper()
			return "0123456789abcdef0123456789abcdef01234567"
		}, false},
		{"behind it with a file of its own", func(t *testing.T, origin, work string) string {
			t.Helper()
			if err := os.WriteFile(filepath.Join(work, "notes.txt"), []byte("n"), 0o644); err != nil {
				t.Fatal(err)
			}
			return pushOn(t, origin, "feat", "worker.txt")
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			origin, _, _ := originWithBranches(t)
			work := t.TempDir()
			runCheckout(t, work, origin, "feat")
			settled := tc.arrange(t, origin, work)
			rec := leaseRecord{PoolHostname: testPoolHost, ContainerNumber: 1, Repo: origin, Branch: "feat"}
			got, err := checkoutSettled(context.Background(), LeaseDeps{SSH: shellCheckoutSSH{dir: work}}, rec, "feat", settled)
			if err != nil {
				t.Fatalf("checkoutSettled: %v", err)
			}
			if got != tc.want {
				t.Errorf("settled = %t, want %t", got, tc.want)
			}
		})
	}
}
