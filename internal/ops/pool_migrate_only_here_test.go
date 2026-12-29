package ops

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// onlyHereRepo is a pushed project with what an install, a build, a run and a
// person left in it, in its own checkout and in a linked one.
func onlyHereRepo(t *testing.T) (root, linked string) {
	t.Helper()
	base := censusBase(t)
	root, linked = censusCleanRepo(t, base), filepath.Join(base, "linked")
	censusWrite(t, filepath.Join(root, ".gitignore"), "node_modules/\ndist/\n.next/\n*.log\n.env*\nuploads/\nFotky*/\n*.db\n.crew/\n")
	for _, tracked := range []string{"package.json", "český.txt", "my file.txt"} {
		censusWrite(t, filepath.Join(root, tracked), "{}\n")
	}
	censusGit(t, root, "add", "-A")
	censusGit(t, root, "commit", "-q", "-m", "a project")
	censusGit(t, root, "push", "-q")
	censusGit(t, root, "worktree", "add", "-q", "--detach", linked)
	for _, tree := range []string{root, linked} {
		for _, made := range []string{"node_modules/x/index.js", "dist/main.js", ".next/build", "run.log"} {
			censusWrite(t, filepath.Join(tree, made), "x\n")
		}
	}
	censusWrite(t, filepath.Join(root, ".crew/ada-app.run.log"), "x\n")
	return root, linked
}

// witness: internal/ops/pool_migrate_census.go | 	for _, path := range w.ignored { → 	for _, path := range w.ignored[:0] {
// witness: internal/ops/pool_migrate_census.go | code == "" || code == " M " → code == ""
// witness: internal/ops/pool_migrate_census.go | named := slices.Concat(p.modified[in], → named := slices.Concat(p.staged[in], p.modified[in],
// witness: internal/ops/pool_migrate_census.go | path = bare → _ = bare
// witness: internal/ops/lease_only_here.go | -c core.quotePath=false` + gitChangedFiles → ` + gitChangedFiles
// witness: internal/ops/pool_migrate_census.go | listCrewFolder+checkoutOnlyHere → checkoutOnlyHere
// witness: internal/ops/pool_migrate_census.go | || echo 'zcp-census-error the ignored files' → || :
func TestPoolMigrateCensus_PCOnlyHere_ADatabaseIsNoGeneratedFile(t *testing.T) {
	t.Parallel()
	t.Run("made files alone", func(t *testing.T) {
		t.Parallel()
		root, linked := onlyHereRepo(t)
		c, _ := readCensus(t, root)
		if !c.Clean {
			t.Errorf("unclean by files an install, a build or a run makes again: %+v", c.Trees)
		}
		for _, path := range []string{root, linked} {
			if tree := censusTree(t, c, path); tree.OnlyHere != nil || !slices.Contains(censusPaths(tree.Ignored), "node_modules/") {
				t.Errorf("%s: only here %v, ignored %v", path, censusPaths(tree.OnlyHere), censusPaths(tree.Ignored))
			}
		}
	})
	t.Run("a person's files", func(t *testing.T) {
		t.Parallel()
		root, linked := onlyHereRepo(t)
		censusWrite(t, filepath.Join(root, "data/app.db"), "x")
		censusWrite(t, filepath.Join(root, ".env.local"), "OWN=1\n")
		censusWrite(t, filepath.Join(root, "scratch.txt"), "x\n")
		censusGit(t, root, "update-index", "--assume-unchanged", "lib.txt")
		censusAppend(t, filepath.Join(root, "lib.txt"), "mine\n")
		censusAppend(t, filepath.Join(root, "app.txt"), "mine\n")
		censusAppend(t, filepath.Join(root, "package.json"), "staged\n")
		censusGit(t, root, "add", "package.json")
		censusGit(t, root, "update-index", "--skip-worktree", "package.json")
		censusAppend(t, filepath.Join(root, "package.json"), "later\n")
		censusWrite(t, filepath.Join(root, "Fotky klientů/a.png"), "x")
		censusWrite(t, filepath.Join(linked, "uploads/a.png"), "x")
		for _, named := range []string{"app.txt", "český.txt", "my file.txt"} {
			censusAppend(t, filepath.Join(linked, named), "mine\n")
		}
		c, _ := readCensus(t, root)
		if c.Clean {
			t.Error("a repository that holds a database git ignores read clean")
		}
		for path, want := range map[string][]string{root: {"lib.txt", "package.json", "Fotky klientů/", "data/app.db"}, linked: {"uploads/"}} {
			tree := censusTree(t, c, path)
			if got := censusPaths(tree.OnlyHere); !slices.Equal(got, want) {
				t.Errorf("%s: only here = %q, want %q", path, got, want)
			}
			if ignored := censusPaths(tree.Ignored); slices.ContainsFunc(want, func(held string) bool { return slices.Contains(ignored, held) }) {
				t.Errorf("%s: %q are among the files made again too", path, ignored)
			}
		}
		if got := c.Trees[0].EnvFiles; !slices.Equal(got, []string{".env.local"}) {
			t.Errorf("env files = %q", got)
		}
	})
	t.Run("a folder that cannot be read", func(t *testing.T) {
		t.Parallel()
		root, _ := onlyHereRepo(t)
		closed := filepath.Join(root, ".crew")
		if err := os.Chmod(closed, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(closed, 0o755) })
		if _, err := ReadPoolMigrateCensus(context.Background(), &censusLocalSSH{}, "appdev", root); err == nil || !strings.Contains(err.Error(), ".crew") {
			t.Errorf("a census that could not look into .crew answered %v, want an error naming it", err)
		}
	})
}

// witness: internal/ops/pool_migrate_census.go | `(^"?|/)\.env(\..*)?"?$` → `(^|/)\.env(\..*)?$`
func TestPoolMigrateCensus_PCEnvName_AQuotedFolderHidesNoEnvFile(t *testing.T) {
	t.Parallel()
	root, _ := onlyHereRepo(t)
	censusWrite(t, filepath.Join(root, "česky", ".env"), "OWN=1\n")
	censusWrite(t, filepath.Join(root, `a"b`, ".env"), "OWN=1\n")
	c, _ := readCensus(t, root)
	if got := c.Trees[0].EnvFiles; len(got) != 2 || !slices.Contains(got, "česky/.env") || !slices.Contains(got, `"a\"b/.env"`) {
		t.Errorf("env files = %q, want both", got)
	}
	if held := c.Trees[0].OnlyHere; held != nil {
		t.Errorf("only here = %q, want the env files named once", held.Paths)
	}
}
