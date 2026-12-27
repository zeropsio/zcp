package ops

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
)

// workDirSSH runs a command in dir as if dir were /var/www, its answer too.
type workDirSSH struct {
	*localCheckoutSSH
}

func (s workDirSSH) ExecSSH(ctx context.Context, host, command string) ([]byte, error) {
	out, err := s.localCheckoutSSH.ExecSSH(ctx, host, strings.ReplaceAll(command, LeaseWorkDir, s.dir))
	return []byte(strings.ReplaceAll(string(out), s.dir, LeaseWorkDir)), err
}

// TestRedeployLoses_LPRedeploy_NamesWhatNoDeployCarries: run by a real shell in
// real checkouts.
// witness: internal/ops/dev_server_redeploy.go | deployLeavesOut+checkoutOnlyHere) → deployLeavesOut)
// witness: internal/ops/dev_server_redeploy.go | grep -qxF -- "worktree $tree/$entry" → false
// witness: internal/ops/dev_server_redeploy.go | sed -n 's|/$||p' → sed -n 's|/$||w /dev/null'
// witness: internal/ops/dev_server_redeploy.go | "$new" "$edited" '@@ left' → "$new" '@@ left'
// witness: internal/ops/dev_server_redeploy.go | "$new" "$edited" '@@ left' → "$edited" '@@ left'
// witness: internal/ops/dev_server_redeploy.go | && $0 in own → && 1
// witness: internal/ops/dev_server_redeploy.go | "{ " + GitEnsureRepoHeadCommand(LeaseWorkDir) + "; } >/dev/null && " + eachCheckout → eachCheckout
// witness: internal/ops/dev_server_redeploy.go | strings.HasPrefix(line, " M ") && !strings.HasPrefix(line, " M /") → false
func TestRedeployLoses_LPRedeploy_NamesWhatNoDeployCarries(t *testing.T) {
	_, _, work := guardFixture(t)
	work, err := filepath.EvalSymlinks(work)
	if err != nil {
		t.Fatal(err)
	}
	ssh := workDirSSH{&localCheckoutSSH{dir: work, path: withFakeSupervisor(t, gnuStatPath(t), 0)}}
	check := func(when string, want ...string) {
		t.Helper()
		if lost, err := RedeployLoses(t.Context(), ssh, "appdev"); err != nil || !slices.Equal(lost, want) {
			t.Errorf("%s: a redeploy loses %q, %v, want %q", when, lost, err, want)
		}
	}

	putIn(t, work, ".git/info/exclude", ".crew/\nnode_modules/\nuploads/\n*.db\n")
	putIn(t, work, "node_modules/a/index.js", "x")
	putIn(t, work, "stashed.txt", "x")
	gitIn(t, work, "add", "stashed.txt")
	gitIn(t, work, "stash", "-q")
	putIn(t, work, "draft.md", "x")
	putIn(t, work, "one", "edited")
	gitIn(t, work, "update-index", "--assume-unchanged", "two")
	putIn(t, work, "two", "edited")
	for _, name := range []string{".crew/ada", ".crew/bob", "side"} {
		gitIn(t, work, "worktree", "add", "-q", "--detach", filepath.Join(work, name))
	}
	putIn(t, work, ".crew/ada/node_modules/a/index.js", "x")
	check("a deploy carries it all")

	putIn(t, work, ".deployignore", "one\nthree\nnotes/\nlocal/\nnode_modules/\n")
	putIn(t, work, "zerops.yaml", "zerops:\n  - setup: dev\n    build:\n      cache: local\n")
	putIn(t, work, "local/made.txt", "x")
	putIn(t, work, "notes/a.txt", "x")
	putIn(t, work, "uploads/me.png", "x")
	putIn(t, work, "dev.db", "x")
	putIn(t, work, "other/app.js", "x")
	gitIn(t, filepath.Join(work, "other"), "init", "-q")
	putIn(t, work, ".crew/bob/draft.md", "x")
	putIn(t, work, ".crew/bob/uploads/me.png", "x")
	putIn(t, work, "side/one", "edited")
	check("only the container holds it", "other/", ".crew/bob/draft.md", "side/one", "notes/a.txt", "one", "dev.db", "uploads/", ".crew/bob/uploads/")

	bare, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	putIn(t, bare, ".gitignore", "uploads/\n")
	putIn(t, bare, ".deployignore", "note.md\n")
	putIn(t, bare, "note.md", "x")
	putIn(t, bare, "app.js", "x")
	putIn(t, bare, "uploads/me.png", "x")
	if lost, err := RedeployLoses(t.Context(), workDirSSH{&localCheckoutSSH{dir: bare, path: ssh.path}}, "appdev"); err != nil || !slices.Equal(lost, []string{"note.md", "uploads/"}) {
		t.Errorf("a folder without a repository: a redeploy loses %q, %v, want note.md and uploads/", lost, err)
	}

	putIn(t, work, ".crew/ada/.git", "gitdir: /nowhere\n")
	var failed *platform.SSHExecError
	if lost, err := RedeployLoses(t.Context(), ssh, "appdev"); !errors.As(err, &failed) || !strings.Contains(failed.Output, "/nowhere") {
		t.Errorf("a checkout git cannot read = %q, %v, want an error that says why", lost, err)
	}
}
