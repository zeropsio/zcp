// Tests for: ops/lease_checkout.go — what the release guard counts as saved,
// read in a real checkout (DP-4).

package ops

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/state/leases"
)

// localCheckoutSSH runs the guard's commands in a real checkout the way ssh
// hands them to the container's shell, with /var/www standing for dir, and
// answers as SystemSSHDeployer does: stdout and stderr together, a failure as
// an *SSHExecError carrying them. path, when set, goes first on PATH.
type localCheckoutSSH struct {
	dir      string
	path     string
	commands []string
}

func (s *localCheckoutSSH) ExecSSH(ctx context.Context, host, command string) ([]byte, error) {
	s.commands = append(s.commands, command)
	local := strings.ReplaceAll(command, shellQuote(LeaseWorkDir), shellQuote(s.dir))
	shell := "sh"
	if dash, err := exec.LookPath("dash"); err == nil {
		shell = dash // Reads as an Alpine container's login shell does, which bash as sh does not.
	}
	cmd := exec.CommandContext(ctx, shell, "-c", local)
	env := []string{"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null"}
	for _, kv := range os.Environ() {
		switch {
		case strings.HasPrefix(kv, "GIT_"):
		case s.path != "" && strings.HasPrefix(kv, "PATH="):
			env = append(env, "PATH="+s.path+string(os.PathListSeparator)+strings.TrimPrefix(kv, "PATH="))
		default:
			env = append(env, kv)
		}
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, &platform.SSHExecError{Hostname: host, Output: string(out), Err: err}
	}
	return out, nil
}

// ExecSSHStdin answers one command as ExecSSH does; the input is not read.
func (s *localCheckoutSSH) ExecSSHStdin(ctx context.Context, host, command string, _ []byte) ([]byte, error) {
	return s.ExecSSH(ctx, host, command)
}

// guardFixture is a real checkout of a change that starts on version 1 of
// change 7: three commits HQ keeps under the version's own ref and no branch of
// origin holds.
func guardFixture(t *testing.T) (LeaseDeps, leases.Record, string) {
	t.Helper()
	origin, _, _ := originWithBranches(t)
	author := filepath.Join(t.TempDir(), "author")
	gitIn(t, filepath.Dir(author), "clone", "-q", origin, author)
	for _, name := range []string{"one", "two", "three"} {
		guardCommit(t, author, name)
	}
	gitIn(t, author, "push", "-q", "origin", "HEAD:refs/changes/7/versions/1/head")

	work := filepath.Join(t.TempDir(), "work")
	gitIn(t, filepath.Dir(work), "clone", "-q", origin, work)
	gitIn(t, work, "fetch", "-q", "origin", "refs/changes/7/versions/1/head:refs/remotes/zcp-kept/7/1")
	gitIn(t, work, "checkout", "-q", "-B", "next", "--no-track", "refs/remotes/zcp-kept/7/1")
	fx := newLeaseFixture(t)
	fx.deps.SSH = &localCheckoutSSH{dir: work}
	rec := leases.Record{PoolHostname: testPoolHost, PoolServiceID: "svc-pool", ContainerID: "c-abc", ContainerNumber: 3, ContainerHostname: nodeHostname(3)}
	return fx.deps, rec, work
}

func guardCommit(t *testing.T, tree, name string) {
	t.Helper()
	guardFile(t, tree, name)
	gitIn(t, tree, "add", "-A")
	gitIn(t, tree, "commit", "-q", "-m", name)
}

func guardFile(t *testing.T, tree, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(tree, name), []byte(name+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// witness: internal/ops/lease_checkout.go | "--remotes=origin --remotes=" + gitKeptRemote → "--remotes=origin"
// witness: internal/ops/inventory_git.go | return " ({ " + list → return "({ " + list
func TestLeaseReleaseGuard_LPGuardAccepted_TheVersionIsNoWorkOfTheCopy(t *testing.T) {
	t.Parallel()
	deps, rec, work := guardFixture(t)
	if _, err := guardLeaseRelease(context.Background(), deps, rec); err != nil {
		t.Errorf("a copy that holds the Accepted version alone: %v, want released", err)
	}
	read, err := readInventoryGit(context.Background(), localShell{}, "devpool-3", work)
	if err != nil {
		t.Fatal(err)
	}
	if len(read.checkouts) != 1 || read.checkouts[0].unpushed != 0 {
		t.Errorf("inventory checkouts = %+v, want none of the version's commits counted", read.checkouts)
	}

	guardCommit(t, work, "own")
	_, err = guardLeaseRelease(context.Background(), deps, rec)
	if err == nil || !strings.Contains(err.Error(), "holds work that releasing would lose: 1 commit(s)") {
		t.Errorf("one own commit on the version: %v, want a refusal naming 1 commit", err)
	}
	listed, err := deps.SSH.ExecSSH(context.Background(), "devpool-3", leaseUnpushedListCommand())
	if lines := parseUnsavedFiles(string(listed)); err != nil || len(lines) != 1 || !strings.HasSuffix(lines[0], " own") {
		t.Errorf("listed commits = %q (%v), want the own one alone", listed, err)
	}
}

// witness: internal/ops/lease_only_here.go | shellQuote(stashMark+"%gd: %gs") + " && " + → shellQuote(stashMark+"%gd: %gs") + " || " +
// witness: internal/ops/lease_checkout.go | "copies=$(" + leaseHeadsCommand() + ") → "copies=$(true)
func TestLeaseReleaseGuard_LPGuardWorktrees_WorkElsewhereOnTheContainerIsRead(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		arrange func(t *testing.T, tree string)
		want    string // "" = released
	}{
		{"a clean worktree on the version", func(*testing.T, string) {}, ""},
		{"a changed file", func(t *testing.T, tree string) { t.Helper(); guardFile(t, tree, "draft.txt") }, "%s/draft.txt"},
		{"a commit on no branch", func(t *testing.T, tree string) { t.Helper(); guardCommit(t, tree, "detached") }, "1 commit(s)"},
		{"a worktree whose folder is gone", func(t *testing.T, tree string) {
			t.Helper()
			if err := os.RemoveAll(tree); err != nil {
				t.Fatal(err)
			}
		}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			deps, rec, work := guardFixture(t)
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			tree := filepath.Join(root, "side copy")
			gitIn(t, work, "worktree", "add", "-q", "--detach", tree)
			tt.arrange(t, tree)

			_, err = guardLeaseRelease(context.Background(), deps, rec)
			want := strings.ReplaceAll(tt.want, "%s", tree)
			if (want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), want) {
				t.Errorf("guard = %v, want %q", err, want)
			}
		})
	}
}

// witness: internal/ops/lease_sync.go | files, err := readCheckoutFiles(ctx, d.SSH, alias) → w, err := readUnsavedWork(ctx, d.SSH, alias); files := w.files
func TestLeaseSync_LPGuardSync_AnotherWorktreesFilesHoldNoSyncBack(t *testing.T) {
	t.Parallel()
	deps, rec, work := guardFixture(t)
	tree := filepath.Join(t.TempDir(), "side")
	gitIn(t, work, "worktree", "add", "-q", "--detach", tree)
	guardFile(t, tree, "draft.txt")
	if err := checkSyncSource(context.Background(), deps, rec); err != nil {
		t.Errorf("a clean copy beside a changed worktree: %v, want synced", err)
	}
	guardFile(t, work, "own.txt")
	if err := checkSyncSource(context.Background(), deps, rec); err == nil {
		t.Error("a copy with an uncommitted file is synced, want it refused")
	}
}
