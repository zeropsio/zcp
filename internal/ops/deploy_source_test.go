package ops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// witness: internal/ops/deploy_source.go | case errors.As(err, &exit) && exit.ExitCode() == 1: → case errors.As(err, &exit) && exit.ExitCode() == 2:
func TestMergeTree_PWJoined_AHeadOfItsOwnHistoryOntoAnEmptyMainIsItsOwnTree(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		mainFile   bool // main's tree holds a file
		related    bool // head branches from main
		wantJoined bool
		wantErr    string
	}{
		{name: "own history onto HQ's empty main", wantJoined: true},
		{name: "branched from HQ's empty main", related: true, wantJoined: true},
		{name: "own history onto a written main", mainFile: true, wantErr: "unrelated histories"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			git := func(args ...string) string {
				return runGit(t, dir, append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
			}
			git("init", "-q", "-b", "main")
			if tc.mainFile {
				if err := os.WriteFile(filepath.Join(dir, "main.txt"), []byte("main\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				git("add", "main.txt")
			}
			git("commit", "-q", "--allow-empty", "-m", "Initial commit")
			if tc.related {
				git("checkout", "-q", "-b", "change")
			} else {
				git("checkout", "-q", "--orphan", "change")
				git("rm", "-rq", "--cached", "--ignore-unmatch", ".")
			}
			if err := os.WriteFile(filepath.Join(dir, "zerops.yaml"), []byte("zerops: []\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			git("add", "zerops.yaml")
			git("commit", "-q", "-m", "The app")
			want := git("rev-parse", "change^{tree}")

			g := sourceGit{dir: dir, env: append(os.Environ(), "LC_ALL=C")}
			tree, err := g.mergeTree(t.Context(), "main", "change")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("merge onto a written main: tree %q, error %v; want git's words %q", tree, err, tc.wantErr)
				}
				return
			}
			if err != nil || tree != want {
				t.Fatalf("merge: tree %q, error %v; want the head's own tree %q", tree, err, want)
			}
		})
	}
}
