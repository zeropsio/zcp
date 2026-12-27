package ops

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// workDirSSH runs a command in dir as if dir were /var/www, its answer too.
type workDirSSH struct {
	*localCheckoutSSH
}

func (s workDirSSH) ExecSSH(ctx context.Context, host, command string) ([]byte, error) {
	out, err := s.localCheckoutSSH.ExecSSH(ctx, host, strings.ReplaceAll(command, LeaseWorkDir, s.dir))
	return []byte(strings.ReplaceAll(string(out), s.dir, LeaseWorkDir)), err
}

// TestCrewCopiesHolding_LPCrewRedeploy_NamesWhatItWouldLose: run by a real shell in
// real checkouts, a crew copy with nothing of its own is not named, and one
// git cannot read is.
// witness: internal/ops/dev_server_migrate.go | case len(files) > 0: → case len(files) > 99:
// witness: internal/ops/dev_server_migrate.go | if len(unread) > 0 { → if len(unread) > 99 {
func TestCrewCopiesHolding_LPCrewRedeploy_NamesWhatItWouldLose(t *testing.T) {
	_, _, work := guardFixture(t)
	work, err := filepath.EvalSymlinks(work)
	if err != nil {
		t.Fatal(err)
	}
	ssh := workDirSSH{&localCheckoutSSH{dir: work, path: withFakeSupervisor(t, gnuStatPath(t), 0)}}
	if held, err := CrewCopiesHolding(t.Context(), ssh, "appdev"); err != nil || len(held) != 0 {
		t.Fatalf("without a crew = %q, %v, want none", held, err)
	}
	gitIn(t, work, "config", "status.showUntrackedFiles", "no")
	putIn(t, work, ".git/info/exclude", ".crew/\nnode_modules/\nuploads/\n")
	for _, name := range []string{"ada", "bob", "cid", "dan"} {
		gitIn(t, work, "worktree", "add", "-q", "--detach", filepath.Join(work, ".crew", name))
	}
	putIn(t, work, ".crew/ada/uploads/me.png", "x")
	putIn(t, work, ".crew/bob/draft.md", "x")
	putIn(t, work, ".crew/cid/node_modules/a/index.js", "x")
	putIn(t, work, ".crew/dan/.git", "gitdir: /nowhere\n")
	putIn(t, work, ".crew/eve/uploads/me.png", "x")
	putIn(t, work, ".crew/notes.txt", "x")
	if err := os.MkdirAll(filepath.Join(work, ".crew", "fay"), 0o755); err != nil {
		t.Fatal(err)
	}
	check := func(want ...string) {
		t.Helper()
		if held, err := CrewCopiesHolding(t.Context(), ssh, "appdev"); err != nil || !slices.Equal(held, want) {
			t.Errorf("crew copies = %q, %v, want %q", held, err, want)
		}
	}
	check(".crew/dan (git cannot read it)", ".crew/eve (git cannot read it)")
	for _, name := range []string{"dan", "eve"} {
		if err := os.RemoveAll(filepath.Join(work, ".crew", name)); err != nil {
			t.Fatal(err)
		}
	}
	check(".crew/ada (uploads/)", ".crew/bob (?? draft.md)")
}
