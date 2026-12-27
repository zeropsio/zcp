package ops

import (
	"context"
	"errors"
	"os"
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
// witness: internal/ops/dev_server_redeploy.go | part == "left" {gone[$0] = 1; next} → part == "left" {next}
// witness: internal/ops/dev_server_redeploy.go | sub(/: export-ignore: set$/, "") {gone[$0] = 1} → #
// witness: internal/ops/dev_server_redeploy.go | while (!(path in gone) && sub("/[^/]*$", "", path)) {} → #
// witness: internal/ops/dev_server_redeploy.go | part == "" || part == "edited" { → part == "" {
// witness: internal/ops/dev_server_redeploy.go | if (path in gone) print → print
// witness: internal/ops/dev_server_redeploy.go |  || git -C "$tree" hash-object -t tree /dev/null) → )
// witness: internal/ops/dev_server_redeploy.go | "{ [ -e " + → "{ : || [ -e " +
// witness: internal/ops/dev_server_redeploy.go | *) continue;; esac → *) ;; esac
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
		if lost, err := RedeployLoses(t.Context(), ssh, "appdev", ""); err != nil || !slices.Equal(lost, want) {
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
	putIn(t, work, ".gitattributes", "docs export-ignore\n")
	putIn(t, work, "docs/in/plan.md", "x")
	putIn(t, work, "local/made.txt", "x")
	putIn(t, work, "notes/a.txt", "x")
	putIn(t, work, "uploads/me.png", "x")
	putIn(t, work, "dev.db", "x")
	putIn(t, work, "other/app.js", "x")
	gitIn(t, filepath.Join(work, "other"), "init", "-q")
	putIn(t, work, ".crew/bob/draft.md", "x")
	putIn(t, work, ".crew/bob/uploads/me.png", "x")
	putIn(t, work, "side/one", "edited")
	check("only the container holds it", "other/", "one", ".crew/bob/draft.md", "side/one", "docs/in/plan.md", "notes/a.txt", "dev.db", "uploads/", ".crew/bob/uploads/")

	fresh, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	first := workDirSSH{&localCheckoutSSH{dir: fresh, path: ssh.path}}
	putIn(t, fresh, ".gitignore", "uploads/\n")
	putIn(t, fresh, ".deployignore", "note.md\n")
	putIn(t, fresh, "note.md", "x")
	putIn(t, fresh, "uploads/me.png", "x")
	var failed *platform.SSHExecError
	if lost, err := RedeployLoses(t.Context(), first, "appdev", ""); !errors.As(err, &failed) || !strings.Contains(failed.Output, "is no git repository") {
		t.Errorf("a folder without a repository = %q, %v, want an error that says so", lost, err)
	}
	if _, err := os.Stat(filepath.Join(fresh, ".git")); !os.IsNotExist(err) {
		t.Errorf("the read made a repository there (%v): git-push-setup would no longer bring the real one back", err)
	}
	gitIn(t, fresh, "init", "-q")
	if lost, err := RedeployLoses(t.Context(), first, "appdev", ""); err != nil || !slices.Equal(lost, []string{"note.md", "uploads/"}) {
		t.Errorf("a repository without a commit: a redeploy loses %q, %v, want note.md and uploads/", lost, err)
	}

	volume := filepath.Join(fresh, "ws")
	gitIn(t, fresh, "clone", "-q", work, volume)
	putIn(t, volume, "dev.db", "x")
	putIn(t, volume, ".git/info/exclude", "*.db\n")
	gitIn(t, volume, "worktree", "add", "-q", "--detach", filepath.Join(volume, "side"))
	putIn(t, volume, "side/draft.md", "x")
	gitIn(t, volume, "worktree", "add", "-q", "--detach", filepath.Join(fresh, ".crew/ada"))
	putIn(t, fresh, ".crew/ada/dev.db", "x")
	if lost, err := RedeployLoses(t.Context(), first, "appdev", LeaseWorkDir+"/ws"); err != nil || !slices.Equal(lost, []string{".crew/ada/dev.db"}) {
		t.Errorf("a repository on a code volume: a redeploy loses %q, %v, want .crew/ada/dev.db alone", lost, err)
	}

	putIn(t, work, ".crew/ada/.git", "gitdir: /nowhere\n")
	if lost, err := RedeployLoses(t.Context(), ssh, "appdev", ""); !errors.As(err, &failed) || !strings.Contains(failed.Output, "/nowhere") {
		t.Errorf("a checkout git cannot read = %q, %v, want an error that says why", lost, err)
	}
}
