package ops

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// assertKeptFile fails unless the file git replaced in dir is kept once under
// zcp-kept with the person's content, out names it, and no second name of a
// file is left.
func assertKeptFile(t *testing.T, dir, file, body, out string) {
	t.Helper()
	kept, err := filepath.Glob(filepath.Join(dir, ".git/zcp-kept/*", strings.NewReplacer("\\", "\\\\", "[", "\\[").Replace(file)))
	if err != nil || len(kept) != 1 {
		t.Fatalf("%s is kept as %q, %v, want it once\n%s", file, kept, err, out)
	}
	if got, err := os.ReadFile(kept[0]); err != nil || string(got) != body {
		t.Errorf("%s holds %q, %v, want %q", kept[0], got, err, body)
	}
	folder := strings.TrimSuffix(kept[0], "/"+file)
	if want := "\n  " + file + "\n"; strings.Count(out, want) != 1 || !strings.Contains(out, "are kept in "+folder+" until") {
		t.Errorf("the call says %q, want %s named once and its folder", out, file)
	}
	assertNoLinks(t, dir)
}

func assertNoLinks(t *testing.T, dir string) {
	t.Helper()
	if left, err := filepath.Glob(filepath.Join(dir, ".git/zcp-kept/.links.*")); err != nil || len(left) != 0 {
		t.Errorf("second names are left: %q, %v", left, err)
	}
}

// runKept runs a call through the broker in dir.
func runKept(t *testing.T, dir string, env []string, call ...string) (string, error) {
	t.Helper()
	args, err := ParseBrokeredGitArgs(call)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "sh", "-c", BuildBrokeredGitCommand(dir, args)) //nolint:gosec // the broker's command over test paths
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// keptEnv names a person to git, with the tools of the test first.
func keptEnv(tools string) []string {
	return append(os.Environ(), "PATH="+tools+":"+os.Getenv("PATH"), "TMPDIR="+tools,
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
}

// copyOfUp is a person's clone of an origin "up", after setup ran beside them.
func copyOfUp(t *testing.T, setup string) (root, dir string) {
	t.Helper()
	root = t.TempDir()
	sh := exec.CommandContext(t.Context(), "sh", "-ec", `git init -q -b main up; cd up; mkdir app; for n in 1 2 3 4; do echo "$n" > app/$n; done; git add .; git commit -qm base; cd ..; git clone -q up copy; `+setup) //nolint:gosec // a test's own script
	sh.Dir, sh.Env = root, keptEnv(t.TempDir())
	if out, err := sh.CombinedOutput(); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	return root, filepath.Join(root, "copy")
}

// Whatever way git writes over a file it does not track, the person's content
// is in its place after the call, or kept and named.
//
// witness: internal/ops/git_brokered.go | case "merge", "rebase": → case "none":
// witness: internal/ops/git_brokered.go | (merge|rebase|submodule) ;; → (none) ;;
// witness: internal/ops/git_brokered.go | if (f in at) hit = 1; → ;
// witness: internal/ops/git_brokered.go | hit = f in over; → hit = 0;
// witness: internal/ops/git_brokered.go | "all=1\n", 1) → "all=\n", 1)
// witness: internal/ops/git_brokered.go | (*subtree*) all=1;; → (none) ;;
// witness: internal/ops/git_brokered.go | grep -v not-for-merge "$gd/FETCH_HEAD" 2>/dev/null | cut -f1; →
// witness: internal/ops/git_brokered.go | "$parts/git" --version > /dev/null 2>&1 → true
// witness: internal/ops/git_brokered.go | && mv "$f" "$at" 2>/dev/null; then → && false; then
// witness: internal/ops/git_brokered.go | tr '\n\0' '\001\n' → tr '\0' '\n'
func TestBrokeredGit_GBKept_NothingOfThePersonsIsGone(t *testing.T) {
	t.Parallel()
	ours := func(file string) string {
		return `cd copy; echo '/` + file + `' >> .git/info/exclude; mkdir -p "$(dirname '` + file + `')"; echo mine > '` + file + `'; cd ..; `
	}
	theirs := func(file string) string {
		return `cd up; mkdir -p "$(dirname '` + file + `')"; echo theirs > '` + file + `'; git add -A; git commit -qm theirs; cd ..; `
	}
	const here = `cd copy; echo here > here; git add here; git commit -qm here; cd ..; `
	const fetched = `git -C copy fetch -q origin; `
	// Our side tracked .env once and ignores it now; theirs moved on without it.
	const tookAway = `cd copy; echo a > .env; git add .env; git commit -qm a; git rm -q .env; git commit -qm b; cd ..; `
	const moved = `cd copy; git mv app web; git commit -qm mv; cd ..; `
	both := ours(".env") + theirs(".env")
	for name, tt := range map[string]struct {
		setup, call, file string
		// kept: git wrote its own there; else the file stands in its place.
		kept, stops bool
	}{
		"merge, fast-forward":    {setup: both + fetched, call: "merge --ff-only origin/main", file: ".env", kept: true},
		"pull, fast-forward":     {setup: both, call: "pull --ff-only origin main", file: ".env", kept: true},
		"pull, by the settings":  {setup: both, call: "pull", file: ".env", kept: true},
		"merge, both sides":      {setup: both + here + fetched, call: "merge --no-edit -s ort -Xours origin/main", file: ".env", kept: true},
		"pull, merging":          {setup: both + here, call: "pull --no-rebase --no-edit origin main", file: ".env", kept: true},
		"rebase":                 {setup: both + here + fetched, call: "rebase origin/main", file: ".env", kept: true},
		"pull, rebasing":         {setup: both + here, call: "pull -qr origin main", file: ".env", kept: true},
		"merge, no history":      {setup: both + fetched + `cd copy; git checkout -q --orphan z; git commit -qm z; cd ..; `, call: "merge --allow-unrelated-histories -Xours --no-edit origin/main", file: ".env", kept: true},
		"merge's stop":           {setup: ours(".env") + theirs(".env") + `cd up; echo up > app/1; git commit -qam up; cd ../copy; echo our > app/1; git commit -qam our; cd ..; `, call: "pull --no-rebase origin main", file: ".env", kept: true, stops: true},
		"the same content":       {setup: ours(".env") + `cd up; echo mine > .env; git add .env; git commit -qm e; cd ..; `, call: "pull --ff-only origin main", file: ".env"},
		"beside what comes":      {setup: ours("notes") + theirs(".env"), call: "pull --ff-only origin main", file: "notes"},
		"not ignored":            {setup: theirs("x") + `echo mine > copy/x; `, call: "pull --ff-only origin main", file: "x", stops: true},
		"held once, rebasing":    {setup: tookAway + ours(".env") + theirs("x"), call: "pull --rebase origin main", file: ".env"},
		"rebase set, no value":   {setup: tookAway + ours(".env") + theirs("x") + `printf '[pull]\n\trebase\n' >> copy/.git/config; `, call: "pull origin main", file: ".env"},
		"folder moved here":      {setup: moved + ours("web/.env") + theirs("app/.env"), call: "pull --no-rebase --no-edit origin main", file: "web/.env", kept: true, stops: true},
		"folder moved, settings": {setup: moved + ours("web/.env") + theirs("app/.env") + `git -C copy config merge.directoryRenames true; `, call: "pull --no-rebase --no-edit origin main", file: "web/.env", kept: true},
		"two heads fetched":      {setup: theirs("x") + ours("data/.env") + `git -C up checkout -qb two main~1; ` + theirs("data/.env") + `git -C copy fetch -q origin main two; `, call: "merge --no-edit FETCH_HEAD", file: "data/.env", kept: true},
		"in an ignored folder":   {setup: ours("data/deep/.env") + theirs("data/deep/.env"), call: "pull --ff-only origin main", file: "data/deep/.env", kept: true},
		"a file for a folder":    {setup: ours("data/.env") + `echo '/data' >> copy/.git/info/exclude; ` + theirs("data"), call: "pull --ff-only origin main", file: "data/.env", kept: true},
		"a file for one above":   {setup: ours("app/gen/.env") + `cd up; git rm -qr app; cd ..; ` + theirs("app"), call: "pull --ff-only origin main", file: "app/gen/.env", kept: true},
		"a subtree":              {setup: `git init -q -b main lib; cd lib; mkdir gen; echo theirs > gen/.env; git add .; git commit -qm lib; cd ../copy; mkdir -p vendor/lib; echo x > vendor/lib/x; git add .; git commit -qm vendor; cd ..; ` + ours("vendor/lib/gen/.env"), call: "pull --no-rebase --no-edit --allow-unrelated-histories -X subtree=vendor/lib ../lib main", file: "vendor/lib/gen/.env", kept: true},
		"a name with signs":      {setup: ours("a \"b\\c%s\n.env") + theirs("a \"b\\c%s\n.env"), call: "pull --ff-only origin main", file: "a \"b\\c%s\n.env", kept: true},
		"no commit yet":          {setup: theirs(".env") + `rm -rf copy; git init -q -b main copy; git -C copy remote add origin ../up; ` + ours(".env"), call: "pull origin main", file: ".env", stops: true},
		"parts that cannot run":  {setup: both + "touch noexec; ", call: "pull --ff-only origin main", file: ".env", kept: true},
		"a pull that appends":    {setup: theirs("x") + ours("data/.env") + `git -C copy fetch -q origin main; git -C up checkout -qb two main~1; ` + theirs("data/.env"), call: "pull --append --no-rebase --no-edit origin two", file: "data/.env", kept: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if strings.Contains(tt.file, "\n") {
				// A pattern of .git/info/exclude is one line.
				tt.setup = strings.ReplaceAll(tt.setup, "echo '/"+tt.file+"'", "echo '/a*'")
			}
			root, dir := copyOfUp(t, tt.setup)
			tools := t.TempDir()
			if _, err := os.Stat(filepath.Join(root, "noexec")); err == nil {
				putOwn(t, tools, "chmod", "#!/bin/sh\nexit 0\n")
				if err := os.Chmod(filepath.Join(tools, "chmod"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			out, err := runKept(t, dir, keptEnv(tools), strings.Fields(tt.call)...)
			if strings.Contains(out, "would lose untracked files") {
				// git before 2.35 stops there by itself.
				tt.kept, tt.stops = false, true
			}
			if (err != nil) != tt.stops {
				t.Errorf("%s = %v, %s, want it to stop: %v", tt.call, err, out, tt.stops)
			}
			if tt.kept {
				assertKeptFile(t, dir, tt.file, "mine\n", out)
				return
			}
			assertLabFiles(t, dir, map[string]string{tt.file: "mine\n"})
			if _, err := os.Stat(filepath.Join(dir, ".git/zcp-kept")); !os.IsNotExist(err) {
				t.Errorf("a folder of kept files stands with nothing replaced: %v\n%s", err, out)
			}
		})
	}
}

// A call killed before it compared leaves second names; the next call finishes
// with them before it makes its own, and keeps them while that call still runs.
//
// witness: internal/ops/git_brokered.go | || finish "$old"; done → || :; done
// witness: internal/ops/git_brokered.go | kill -0 "$p" 2>/dev/null; } → false; }
func TestBrokeredGit_GBCut_TheNextCallFinishesWhatACutOneLeft(t *testing.T) {
	t.Parallel()
	_, dir := copyOfUp(t, `cd copy; echo .env >> .git/info/exclude; echo mine > .env; chmod 600 .env; cd ../up; echo theirs > .env; git add .env; git commit -qm env; cd ..; git -C copy fetch -q origin; `)
	// The hook ends the shell git runs under, as a container's end does.
	putOwn(t, dir, ".git/hooks/post-merge", "#!/bin/sh\nkill -9 $(ps -o ppid= -p $PPID)\n")
	if err := os.Chmod(filepath.Join(dir, ".git/hooks/post-merge"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := keptEnv(t.TempDir())
	out, err := runKept(t, dir, env, "merge", "--ff-only", "origin/main")
	if err == nil || strings.Contains(out, "\nGit took the place") {
		t.Fatalf("the cut merge = %v, %s", err, out)
	}
	assertLabFiles(t, dir, map[string]string{".env": "theirs\n"})
	left, err := filepath.Glob(filepath.Join(dir, ".git/zcp-kept/.links.*/pid"))
	if err != nil || len(left) != 1 {
		t.Fatalf("the cut merge left %q, %v", left, err)
	}
	dead, err := os.ReadFile(left[0])
	if err != nil {
		t.Fatal(err)
	}
	// This test's own process stands for a call that still runs.
	putOwn(t, filepath.Dir(left[0]), "pid", strings.TrimSpace(gitIn(t, dir, "-c", "alias.pid=!echo $PPID", "pid")))
	running := exec.CommandContext(t.Context(), "sleep", "60")
	if err := running.Start(); err != nil {
		t.Fatal(err)
	}
	putOwn(t, filepath.Dir(left[0]), "pid", fmt.Sprint(running.Process.Pid))
	if out, err := runKept(t, dir, env, "merge", "--ff-only", "origin/main"); err != nil || strings.Contains(out, "\nGit took the place") {
		t.Errorf("beside a call that runs: %v, %s", err, out)
	}
	_ = running.Process.Kill()
	_ = running.Wait()
	putOwn(t, filepath.Dir(left[0]), "pid", string(dead))
	out, err = runKept(t, dir, env, "merge", "--ff-only", "origin/main")
	if err != nil {
		t.Errorf("the next merge: %v, %s", err, out)
	}
	assertKeptFile(t, dir, ".env", "mine\n", out)
	kept, _ := filepath.Glob(filepath.Join(dir, ".git/zcp-kept/*/.env"))
	for path, want := range map[string]os.FileMode{kept[0]: 0o600, filepath.Join(dir, ".git/zcp-kept"): 0o700} {
		if at, err := os.Stat(path); err != nil || at.Mode().Perm() != want {
			t.Errorf("%s has rights %v, %v, want %v", path, at.Mode().Perm(), err, want)
		}
	}
}

// A folder git tracks nothing in is kept only when a commit that comes names a
// path in it: linking a node_modules costs seconds on every pull.
//
// witness: internal/ops/git_brokered.go | if (!hit) next → ;
func TestBrokeredGit_GBFew_AFolderNoCommitNamesCostsNothing(t *testing.T) {
	t.Parallel()
	_, dir := copyOfUp(t, `cd copy; echo node_modules >> .git/info/exclude; echo .env >> .git/info/exclude; mkdir -p node_modules/p; echo mine > node_modules/p/x; echo mine > .env; cd ../up; echo x > x; git add x; git commit -qm x; cd ..; `)
	putOwn(t, dir, ".git/hooks/post-merge", "#!/bin/sh\ncd .git/zcp-kept/.links.*/files && find . -type f > ../../../linked\n")
	if err := os.Chmod(filepath.Join(dir, ".git/hooks/post-merge"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := runKept(t, dir, keptEnv(t.TempDir()), "pull", "--ff-only", "origin", "main"); err != nil {
		t.Fatalf("pull: %v, %s", err, out)
	}
	assertLabFiles(t, dir, map[string]string{".git/linked": "./.env\n", "node_modules/p/x": "mine\n"})
	assertNoLinks(t, dir)
}
