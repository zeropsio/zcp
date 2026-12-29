package ops

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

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
// witness: internal/ops/dev_server_redeploy.go | deployLeavesOut+listCrewFolder+checkoutOnlyHere) → deployLeavesOut)
// witness: internal/ops/dev_server_redeploy.go | grep -qxF -- "worktree $tree/$entry" → false
// witness: internal/ops/dev_server_redeploy.go | '?? %s/\n' "$tree/$entry" → ” ""
// witness: internal/ops/dev_server_redeploy.go | s|/\("\{0,1\}\)$|\1|p → s|/$||p
// witness: internal/ops/dev_server_redeploy.go | =core.safecrlf → =core.other
// witness: internal/ops/dev_server_redeploy.go | "if [ ! -e " + repo → "if false && [ ! -e " + repo
// witness: internal/ops/dev_server_redeploy.go | %H %gd: %gs (pop → %H (pop
// witness: internal/ops/dev_server_redeploy.go | "%H commit %h %s (push its branch)" → "%H"
// witness: internal/ops/dev_server_redeploy.go | volume == "" && strings.HasPrefix(line → strings.HasPrefix(line
// witness: internal/ops/dev_server_redeploy.go | part == "left" {gone[$0] = 1; next} → part == "left" {next}
// witness: internal/ops/dev_server_redeploy.go | sub(/: export-ignore: set$/, "") {gone[$0] = 1} → #
// witness: internal/ops/dev_server_redeploy.go | !(path in gone)) path = above(path) → !(path in gone)) path = ""
// witness: internal/ops/dev_server_redeploy.go | path "\"" : substr(path, 2) → path : substr(path, 2)
// witness: internal/ops/dev_server_redeploy.go | : substr(path, 2) → : path
// witness: internal/ops/dev_server_redeploy.go | strings.HasPrefix(file, mount) → strings.HasPrefix(file, mount+"#")
// witness: internal/ops/dev_server_redeploy.go | volume != "" && strings → strings
// witness: internal/ops/dev_server_redeploy.go | deployLeavesOut+listCrewFolder → deployLeavesOut
// witness: internal/ops/dev_server_redeploy.go | crewRunFiles.MatchString(strings.TrimPrefix(entry, LeaseWorkDir+"/")) → false
// witness: internal/ops/dev_server_redeploy.go | [^/]+-[^/]+\.run → [^/]+\.run
// witness: internal/ops/dev_server_redeploy.go | part == "" || part == "edited" { → part == "" {
// witness: internal/ops/dev_server_redeploy.go | if (path != "") print → print
// witness: internal/ops/dev_server_redeploy.go |  || git -C "$tree" hash-object -t tree /dev/null) → )
// witness: internal/ops/dev_server_redeploy.go | "{ [ -e " + → "{ : || [ -e " +
// witness: internal/ops/dev_server_redeploy.go | *) continue;; esac → *) ;; esac
// witness: internal/ops/dev_server_redeploy.go | volume == "" && strings.HasPrefix(line, " M ") → false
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
	putIn(t, work, "lines.txt", "a\n")
	gitIn(t, work, "add", "lines.txt")
	gitIn(t, work, "commit", "-q", "-m", "lines", "lines.txt")
	gitIn(t, work, "config", "core.autocrlf", "input")
	putIn(t, work, "lines.txt", "b\r\n")
	check("a deploy carries it all")

	putIn(t, work, ".deployignore", "one\nthree\nnotes/\nlocal/\nnode_modules/\n")
	putIn(t, work, "zerops.yaml", "zerops:\n  - setup: dev\n    build:\n      cache: local\n")
	putIn(t, work, ".gitattributes", "docs export-ignore\n")
	putIn(t, work, "docs/in/plan.md", "x")
	putIn(t, work, `docs/say "hi".md`, "x")
	putIn(t, work, `a "b"/c "d".md`, "x")
	putIn(t, work, "local/made.txt", "x")
	putIn(t, work, "notes/a.txt", "x")
	putIn(t, work, "uploads/me.png", "x")
	putIn(t, work, "dev.db", "x")
	putIn(t, work, "other/app.js", "x")
	gitIn(t, filepath.Join(work, "other"), "init", "-q")
	putIn(t, work, `an "app"/app.js`, "x")
	gitIn(t, filepath.Join(work, `an "app"`), "init", "-q")
	putIn(t, work, ".crew/plan.run.log", "x")
	putIn(t, work, ".crew/bob/draft.md", "x")
	putIn(t, work, ".crew/bob/uploads/me.png", "x")
	putIn(t, work, "side/one", "edited")
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	gitIn(t, work, "worktree", "add", "-q", "--detach", filepath.Join(outside, "out"))
	putIn(t, outside, "out/one", "edited")
	check("only the container holds it", `"an \"app\""/`, "other/", "one", ".crew/bob/draft.md", "side/one", outside+"/out/one", "docs/in/plan.md", `"docs/say \"hi\".md"`, "notes/a.txt", ".crew/plan.run.log", "dev.db", "uploads/", ".crew/bob/uploads/")

	fresh, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	first := workDirSSH{&localCheckoutSSH{dir: fresh, path: ssh.path}}
	putIn(t, fresh, ".gitignore", "uploads/\n.crew/\n")
	putIn(t, fresh, ".crew/team-ada.run.log", "x")
	putIn(t, fresh, ".crew/team-ada.run.pid", "1")
	putIn(t, fresh, ".deployignore", "note.md\n")
	putIn(t, fresh, "note.md", "x")
	putIn(t, fresh, "uploads/me.png", "x")
	var failed *platform.SSHExecError
	if lost, err := RedeployLoses(t.Context(), first, "appdev", ""); !errors.As(err, &failed) || !strings.Contains(failed.Output, "It holds: .crew .deployignore .gitignore note.md uploads ") {
		t.Errorf("a folder without a repository = %q, %v, want an error that names what stands there", lost, err)
	}
	if _, err := os.Stat(filepath.Join(fresh, ".git")); !os.IsNotExist(err) {
		t.Errorf("the read made a repository there (%v): git-push-setup would no longer bring the real one back", err)
	}
	gitIn(t, fresh, "init", "-q", "-b", "main")
	if lost, err := RedeployLoses(t.Context(), first, "appdev", ""); err != nil || !slices.Equal(lost, []string{"note.md", "uploads/"}) {
		t.Errorf("a repository without a commit: a redeploy loses %q, %v, want note.md and uploads/", lost, err)
	}

	putIn(t, fresh, "note.md", "mine")
	volume := filepath.Join(fresh, "ws")
	gitIn(t, fresh, "clone", "-q", work, volume)
	putIn(t, volume, "dev.db", "x")
	putIn(t, volume, ".git/info/exclude", "*.db\n")
	putIn(t, fresh, ".gitignore", "ws/\n.crew/\nuploads/\n*.db\n")
	gitIn(t, fresh, "commit", "-q", "--allow-empty", "-m", "base")
	for from, name := range map[string]string{volume: "lane", fresh: ".crew/bob"} {
		gitIn(t, from, "worktree", "add", "-q", "--detach", filepath.Join(fresh, name))
	}
	gitIn(t, volume, "worktree", "add", "-q", "--detach", filepath.Join(volume, "side"))
	putIn(t, volume, "side/draft.md", "x")
	putIn(t, fresh, "lane/dev.db", "x")
	putIn(t, fresh, ".crew/bob/.gitignore", "*.db\n")
	putIn(t, fresh, ".crew/bob/dev.db", "x")
	putIn(t, fresh, "told", "x")
	gitIn(t, fresh, "add", "told")
	gitIn(t, fresh, "commit", "-q", "-m", "told")
	gitIn(t, fresh, "update-index", "--assume-unchanged", "told")
	putIn(t, fresh, "told", "edited")
	putIn(t, fresh, "later", "x")
	gitIn(t, fresh, "add", "later")
	gitIn(t, fresh, "stash", "push", "-q", "-m", "later", "--", "later")
	lost, err := RedeployLoses(t.Context(), first, "appdev", LeaseWorkDir+"/ws")
	for i, name := range lost {
		lost[i] = regexp.MustCompile("^commit [0-9a-f]+").ReplaceAllString(name, "commit")
	}
	if want := []string{"stash@{0}: On main: later (pop it, commit, push)", "commit told (push its branch)", "commit base (push its branch)", "told", ".crew/bob/.gitignore", ".deployignore", ".gitignore", "note.md", "uploads/", ".crew/bob/dev.db", "lane/dev.db"}; err != nil || !slices.Equal(lost, want) {
		t.Errorf("beside a code volume: a redeploy loses %q, %v, want %q", lost, err, want)
	}

	if err := os.Rename(filepath.Join(fresh, ".git"), filepath.Join(fresh, "gone")); err != nil {
		t.Fatal(err)
	}
	if lost, err := RedeployLoses(t.Context(), first, "appdev", LeaseWorkDir+"/ws"); !errors.As(err, &failed) || !strings.Contains(failed.Output, ".crew holds copies whose repository") {
		t.Errorf("crew copies whose repository is gone = %q, %v, want an error that says so", lost, err)
	}

	putIn(t, work, ".crew/ada/.git", "gitdir: /nowhere\n")
	// git 2.56 names the .git file, older git the folder it points at.
	if lost, err := RedeployLoses(t.Context(), ssh, "appdev", ""); !errors.As(err, &failed) || !strings.Contains(failed.Output, "/nowhere") && !strings.Contains(failed.Output, ".crew/ada/.git") {
		t.Errorf("a checkout git cannot read = %q, %v, want an error that says why", lost, err)
	}
}

// TestRedeployLoses_LPBesideVolume_AFolderWithoutARepositoryIsReadByTheVolumes:
// run by a real shell beside a real checkout.
// witness: internal/ops/dev_server_redeploy.go | || [ -e " + source + " ]; then → || false; then
// witness: internal/ops/dev_server_redeploy.go | --objects --all --reflog → --objects --all
// witness: internal/ops/dev_server_redeploy.go | [ -f "$volume/$at" ] && cmp -s → [ -f "$volume/$at" ] && false && cmp -s
// witness: internal/ops/dev_server_redeploy.go | =core.quotePath → =core.other
// witness: internal/ops/dev_server_redeploy.go | from=$volume → from=$tree
// witness: internal/ops/dev_server_redeploy.go | edited=$(git -C "$tree" diff-index → edited=$(git -C "$tree" diff
// witness: internal/ops/dev_server_redeploy.go | || [ -L "$tree/$at" ] || → ||
// witness: internal/ops/dev_server_redeploy.go | only "$new$nl$edited" → only "$new"
// witness: internal/ops/dev_server_redeploy.go | [ "$at_common" != "$store" ] && → :;
func TestRedeployLoses_LPBesideVolume_AFolderWithoutARepositoryIsReadByTheVolumes(t *testing.T) {
	_, _, work := guardFixture(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ssh := workDirSSH{&localCheckoutSSH{dir: dir, path: withFakeSupervisor(t, gnuStatPath(t), 0)}}
	volume := filepath.Join(dir, "ws")
	gitIn(t, dir, "clone", "-q", work, volume)
	tracked, err := os.ReadFile(filepath.Join(volume, "one"))
	if err != nil {
		t.Fatal(err)
	}
	putIn(t, volume, ".gitignore", "node_modules/\nuploads/\n.env\n")
	putIn(t, volume, "zerops.yaml", "zerops:\n  - setup: dev\n    run:\n      base: nodejs@22\n    build:\n      buildCommands: [node build.js > public/made.js]\n")
	gitIn(t, volume, "add", ".gitignore", "zerops.yaml")
	gitIn(t, volume, "commit", "-q", "-m", "ignores")
	putIn(t, volume, "undone.md", "committed, then reset")
	gitIn(t, volume, "add", "undone.md")
	gitIn(t, volume, "commit", "-q", "-m", "undone")
	gitIn(t, volume, "reset", "-q", "--hard", "HEAD~1")
	putIn(t, volume, "both.txt", "in both")
	gitInput(t, volume, "in no commit", "hash-object", "-w", "--stdin")
	gitIn(t, volume, "worktree", "add", "-q", "--detach", filepath.Join(dir, "lane"))
	putIn(t, dir, "lane/draft.md", "x")
	gitIn(t, volume, "worktree", "add", "-q", "--detach", filepath.Join(dir, "retaken"))
	if err := os.RemoveAll(filepath.Join(dir, "retaken")); err != nil {
		t.Fatal(err)
	}
	gitIn(t, dir, "clone", "-q", work, "retaken")
	for name, body := range map[string]string{
		"one": string(tracked), "both.txt": "in both", "undone.md": "committed, then reset", "čaj.md": "mine", "zerops.yaml": "older, and edited here", "note.md": "mine", "public/made.js": "x",
		"node_modules/a/index.js": "x", "say \"hi\".md": "mine", "staged once": "in no commit", ".env": "KEY=1", "public/uploads/me.png": "x",
	} {
		putIn(t, dir, name, body)
	}
	if err := os.Symlink("/nowhere", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	index := gitIn(t, volume, "ls-files", "-s", "-v", "--debug")
	lost, err := RedeployLoses(t.Context(), ssh, "appdev", LeaseWorkDir+"/ws")
	slices.Sort(lost)
	want := []string{`"say \"hi\".md"`, ".env", "lane/draft.md", "note.md", "public/uploads/", "retaken/", "staged once", "zerops.yaml", "čaj.md"}
	if err != nil || !slices.Equal(lost, want) {
		t.Errorf("a redeploy loses %q, %v, want %q", lost, err, want)
	}
	if now := gitIn(t, volume, "ls-files", "-s", "-v", "--debug"); now != index {
		t.Errorf("the read wrote the volume's index: %s, was %s", now, index)
	}
}

// losesBesideVolume is what RedeployLoses names of dir as /var/www with its
// code volume at mount, sorted, a commit without its id.
func losesBesideVolume(t *testing.T, dir, mount string) ([]string, error) {
	t.Helper()
	ssh := workDirSSH{&localCheckoutSSH{dir: dir, path: withFakeSupervisor(t, gnuStatPath(t), 0)}}
	lost, err := RedeployLoses(t.Context(), ssh, "appdev", LeaseWorkDir+"/"+mount)
	for i, name := range lost {
		lost[i] = regexp.MustCompile("^commit [0-9a-f]+").ReplaceAllString(name, "commit")
	}
	slices.Sort(lost)
	return lost, err
}

// TestRedeployLoses_LPDeployedCopy_WhatTheVolumeHoldsIsNotNamed: a self-deploy
// from the code volume leaves a copy of its repository in /var/www.
// witness: internal/ops/dev_server_redeploy.go | "$commits" | unheld | sed → "$commits" | sed "s/^[^ ]* //" | sed
// witness: internal/ops/dev_server_redeploy.go | | cmp -s - "$volume/$at" → | false
// witness: internal/ops/dev_server_redeploy.go | --cached --no-renames --diff-filter=AMT → --cached --no-renames --diff-filter=T
// witness: internal/ops/dev_server_redeploy.go | only "$new$nl$edited" → only "$new"
func TestRedeployLoses_LPDeployedCopy_WhatTheVolumeHoldsIsNotNamed(t *testing.T) {
	_, _, work := guardFixture(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	volume := filepath.Join(dir, "ws")
	gitIn(t, dir, "clone", "-q", work, volume)
	putIn(t, volume, "app.js", "first")
	gitIn(t, volume, "add", "app.js")
	gitIn(t, volume, "commit", "-q", "-m", "only on the volume")
	putIn(t, volume, "one", "put aside")
	gitIn(t, volume, "stash", "-q")
	putIn(t, volume, "one", "changed, in no commit")
	putIn(t, volume, "new.md", "new, in no commit")
	putIn(t, volume, "staged.md", "staged, in no commit")
	gitIn(t, volume, "add", "staged.md")
	if err := os.CopyFS(dir, os.DirFS(volume)); err != nil {
		t.Fatal(err)
	}
	if lost, err := losesBesideVolume(t, dir, "ws"); err != nil || len(lost) != 0 {
		t.Errorf("a deployed copy of the volume = %q, %v, want nothing", lost, err)
	}

	gitIn(t, dir, "commit", "-q", "-m", "made here", "staged.md")
	putIn(t, dir, "one", "put aside here")
	gitIn(t, dir, "stash", "push", "-q", "-m", "here", "--", "one")
	putIn(t, dir, "app.js", "edited here")
	putIn(t, dir, "index.md", "only the index has it")
	gitIn(t, dir, "add", "index.md")
	if err := os.Remove(filepath.Join(dir, "index.md")); err != nil {
		t.Fatal(err)
	}
	index := gitIn(t, dir, "ls-files", "-s", "-v", "--debug")
	want := []string{"app.js", "commit made here (push its branch)", "index.md", "stash@{0}: On next: here (pop it, commit, push)"}
	if lost, err := losesBesideVolume(t, dir, "ws"); err != nil || !slices.Equal(lost, want) {
		t.Errorf("work made in the deployed copy = %q, %v, want %q", lost, err, want)
	}
	if now := gitIn(t, dir, "ls-files", "-s", "-v", "--debug"); now != index {
		t.Errorf("the read wrote the copy's index: %s, was %s", now, index)
	}
}

// TestRedeployLoses_LPNestedMount_OnlyWhatStandsOutsideTheMountIsNamed: the
// code volume stands two folders deep.
// witness: internal/ops/dev_server_redeploy.go | -- . ":(exclude,top,literal)${volume#"$tree"/}" → -- .
// witness: internal/ops/dev_server_redeploy.go | ` + projectFolders + ` → :
// witness: internal/ops/dev_server_redeploy.go | for at in "$tree" "$from"; do → for at in "$tree"; do
// witness: internal/ops/dev_server_redeploy.go | held=$held$nl$(git -C "$tree" ls-tree -r "$head" | awk '{print $3}') → :
// witness: internal/ops/dev_server_redeploy.go | " " + shellQuote("worktree "+volume) + checkoutOnlyHere → checkoutOnlyHere
// witness: internal/ops/dev_server_redeploy.go | -prune -o ! -type d -print → -prune -o -type l -print
func TestRedeployLoses_LPNestedMount_OnlyWhatStandsOutsideTheMountIsNamed(t *testing.T) {
	_, _, work := guardFixture(t)
	for _, own := range []bool{false, true} {
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		check := func(when string, want ...string) {
			t.Helper()
			if lost, err := losesBesideVolume(t, dir, "code/ws"); err != nil || !slices.Equal(lost, want) {
				t.Errorf("%s, a repository in /var/www %t: a redeploy loses %q, %v, want %q", when, own, lost, err, want)
			}
		}
		volume := filepath.Join(dir, "code/ws")
		putIn(t, volume, "app.db", "x")
		if own {
			gitIn(t, dir, "clone", "-q", work, filepath.Join(dir, "clone"))
			if err := os.Rename(filepath.Join(dir, "clone/.git"), filepath.Join(dir, ".git")); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(filepath.Join(dir, "clone")); err != nil {
				t.Fatal(err)
			}
			gitIn(t, dir, "checkout", "-q", "--", "one")
			if err := errors.Join(os.Chtimes(filepath.Join(dir, "one"), time.Time{}, time.Unix(1, 0)), os.Chmod(filepath.Join(volume, "app.db"), 0)); err != nil {
				t.Fatal(err)
			}
			check("a volume without a repository")
		} else if lost, err := losesBesideVolume(t, dir, "code/ws"); err != nil || len(lost) != 0 {
			t.Errorf("nothing but the mount = %q, %v, want nothing", lost, err)
		}
		if err := os.Remove(filepath.Join(volume, "app.db")); err != nil {
			t.Fatal(err)
		}
		gitIn(t, dir, "clone", "-q", work, volume)
		putIn(t, volume, "pkg/package.json", "{}")
		gitIn(t, volume, "add", "pkg")
		gitIn(t, volume, "commit", "-q", "-m", "pkg")
		putIn(t, volume, "draft.md", "x")
		check("a clean start")
		putIn(t, dir, "pkg/package.json", "{}")
		putIn(t, dir, "pkg/dist/main.js", "built")
		check("a build")
		putIn(t, dir, "code/uploads/me.png", "x")
		putIn(t, dir, "app.db", "x")
		check("work beside the mount", "app.db", "code/uploads/me.png")
		putIn(t, volume, ".gitignore", "code/\n")
		if own {
			putIn(t, dir, ".gitignore", "code/\n")
		}
		check("an ignored folder above the mount", "app.db", "code/uploads/")
	}

	dir := t.TempDir()
	putIn(t, dir, "code/ws/app.js", "x")
	putIn(t, dir, "local.db", "x")
	var failed *platform.SSHExecError
	if lost, err := losesBesideVolume(t, dir, "code/ws"); !errors.As(err, &failed) || !strings.Contains(failed.Output, "holds: code local.db ") {
		t.Errorf("a file no repository can judge = %q, %v, want an error that names it", lost, err)
	}
}
