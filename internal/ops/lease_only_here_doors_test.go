package ops

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// lockPath leaves path one nobody may read, for the length of the test.
func lockPath(t *testing.T, path string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o755) })
}

// madeHooks puts into at the folder Vite+ makes for git's hooks.
func madeHooks(t *testing.T, at string) {
	t.Helper()
	putIn(t, at, ".vite-hooks/_/.gitignore", "*")
	putIn(t, at, ".vite-hooks/_/h", "#!/usr/bin/env sh\nexit 0\n")
	putIn(t, at, ".vite-hooks/_/pre-commit", "#!/usr/bin/env sh\n. \"$(dirname \"$0\")/h\"")
	putIn(t, at, ".vite-hooks/_/pre-push", "#!/usr/bin/env sh\n. \"$(dirname \"$0\")/h\"\n")
}

// ordinaryCopy puts into at what installs, builds and runs leave behind.
func ordinaryCopy(t *testing.T, at string) {
	t.Helper()
	putIn(t, at, "node_modules/a/index.js", "x")
	putIn(t, at, "apps/web/node_modules/b/index.js", "x")
	putIn(t, at, "site/index.html", "x")
	putIn(t, at, ".env", "# database\nDB_HOST=db\n\nexport APP_DB_PASSWORD=\"generated-by-zerops\"")
	putIn(t, at, "server.log", "x")
	putIn(t, at, "logs/today.txt", "x")
	putIn(t, at, ".yarn/install-state.gz", "x")
	putIn(t, at, ".tanstack/tmp/routes.ts", "x")
	putIn(t, at, ".tanstack/start/build/client-dist/index.js", "x")
	putIn(t, at, "my app/.tanstack/tmp/routes.ts", "x")
	madeHooks(t, at)
	putIn(t, at, "public/hot", "x")
	gitIn(t, at, "update-index", "--skip-worktree", "app.txt")
	gitIn(t, at, "update-index", "--assume-unchanged", "link")
	gitIn(t, at, "update-index", "--skip-worktree", `say "hi".txt`)
	if err := os.Remove(filepath.Join(at, `say "hi".txt`)); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(at, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(at, "node_modules"), filepath.Join(at, "uploads")); err != nil {
		t.Fatal(err)
	}
}

// TestLeaseRelease_LPOnlyHereDoors_EveryReleaseReadsEveryCheckout: run by a
// real shell in real checkouts, the guard every release passes and the read a
// full pool takes a copy by answer the same of each copy, its work standing in
// the main checkout or in a linked one.
// witness: internal/ops/lease_only_here.go | stash list --format= → stash list -n 0 --format=
// witness: internal/ops/lease_only_here.go | --untracked-files=all --ignored=matching → --untracked-files=all
// witness: internal/ops/lease_only_here.go | ! elsewhere "$at" || exit 0 → exit 0
// witness: internal/ops/lease_only_here.go | -- ':(glob)*env*' → -- ':(glob)*none*'
// witness: internal/ops/lease_only_here.go | [ ! -L "$at" ] || exit 0 → :
// witness: internal/ops/lease_only_here.go | --show-toplevel --git-common-dir)" != "$at$nl$common" ] → --git-common-dir)" != "$common" ]
// witness: internal/ops/lease_only_here.go | [ -z "$names" ]; then exit 0 → [ -z "$names" ]; then :
// witness: internal/ops/lease_only_here.go | if (key in ENVIRON && ENVIRON[key] == value) next → for (k in ENVIRON) if (ENVIRON[k] == value) next
// witness: internal/ops/inventory_git.go | [ ! -d "$at" ] || [ -x "$at" ] || { echo "$at cannot be opened" >&2; exit 1; } → :
// witness: internal/ops/lease_checkout.go | onlyDiagnostics(err) → err
// witness: internal/ops/lease_checkout.go |  --untracked-files=normal" → "
// witness: internal/ops/lease_only_here.go | s/^[a-zS] //p → s/^[a-z] //p
// witness: internal/ops/lease_only_here.go | -z --no-assume-unchanged --stdin → -z --assume-unchanged --stdin
// witness: internal/ops/lease_only_here.go | --name-only --diff-filter=d) → --name-only)
// witness: internal/ops/lease_activity.go | diagnosticLines(r.status) → r.status
// witness: internal/ops/lease_only_here.go | ".tanstack/tmp/", → ".tanstack/",
// witness: internal/ops/lease_only_here.go | ".tanstack/start/build/", → ".tanstack/start/none/",
// witness: internal/ops/lease_only_here.go | ".vite-hooks/_/h", → ".vite-hooks/_/",
// witness: internal/ops/lease_only_here.go | */.tanstack | */.tanstack/start | */.vite-hooks/_) → */.vite-hooks/_)
// witness: internal/ops/lease_only_here.go | [ "$(cat "$at" 2>/dev/null)" != "$hook" ] || exit 0 → exit 0
// witness: internal/ops/lease_only_here.go | [ "$(cat "$at" 2>/dev/null)" != '*' ] || exit 0 → :
// witness: internal/ops/lease_only_here.go | entry=${entry#?} entry=${entry%?} → :
func TestLeaseRelease_LPOnlyHereDoors_EveryReleaseReadsEveryCheckout(t *testing.T) {
	t.Setenv("APP_DB_PASSWORD", "generated-by-zerops")
	for _, tt := range []struct {
		name    string
		arrange func(t *testing.T, at string)
		holds   string // what the refusal names; "" = the copy goes
		unread  bool   // the copy stays because it could not be read
	}{
		{name: "an ordinary copy", arrange: ordinaryCopy},
		{name: "a stash", arrange: func(t *testing.T, at string) {
			t.Helper()
			putIn(t, at, "app.txt", "half done")
			gitIn(t, at, "stash", "push", "-q")
		}, holds: "a git stash"},
		{name: "an uploads folder", arrange: func(t *testing.T, at string) {
			t.Helper()
			ordinaryCopy(t, at)
			if err := os.Remove(filepath.Join(at, "uploads")); err != nil {
				t.Fatal(err)
			}
			putIn(t, at, "uploads/me.png", "x")
		}, holds: "1 file or folder git ignores: %suploads/"},
		{name: "a new file git is set not to show", arrange: func(t *testing.T, at string) {
			t.Helper()
			gitIn(t, at, "config", "status.showUntrackedFiles", "no")
			putIn(t, at, "draft.md", "x")
		}, holds: "1 uncommitted or untracked file(s) (?? %sdraft.md)"},
		{name: "an edit git is told not to look for", arrange: func(t *testing.T, at string) {
			t.Helper()
			gitIn(t, at, "update-index", "--assume-unchanged", ".env.example")
			gitIn(t, at, "update-index", "--skip-worktree", `say "hi".txt`)
			putIn(t, at, ".env.example", "DB_HOST=mine\n")
			putIn(t, at, `say "hi".txt`, "mine")
		}, holds: `2 uncommitted or untracked file(s) ( M %s.env.example,  M %s"say \"hi\".txt")`},
		{name: "a database file", arrange: func(t *testing.T, at string) { t.Helper(); putIn(t, at, "dev.db", "x") }, holds: "1 file or folder git ignores: %sdev.db"},
		{name: "an env file with a value of its own", arrange: func(t *testing.T, at string) {
			t.Helper()
			putIn(t, at, ".env", "DB_HOST=db\nSTRIPE_KEY=typed-by-hand\n")
		}, holds: "1 file or folder git ignores: %s.env"},
		{name: "an env file that names a known value anew", arrange: func(t *testing.T, at string) {
			t.Helper()
			putIn(t, at, ".env", "REPORTS_KEY=generated-by-zerops\n")
		}, holds: "1 file or folder git ignores: %s.env"},
		{name: "an env file that empties a variable", arrange: func(t *testing.T, at string) {
			t.Helper()
			putIn(t, at, ".env", "MAIL_KEY=\n")
		}, holds: "1 file or folder git ignores: %s.env"},
		{name: "an uploaded log", arrange: func(t *testing.T, at string) { t.Helper(); putIn(t, at, "files/diagnostic.log", "x") }, holds: "1 file or folder git ignores: %sfiles/diagnostic.log"},
		{name: "a hook of a person's own beside the made ones", arrange: func(t *testing.T, at string) {
			t.Helper()
			madeHooks(t, at)
			putIn(t, at, ".vite-hooks/mine", "x")
		}, holds: "1 file or folder git ignores: %s.vite-hooks/mine"},
		{name: "a hook of a person's own among the made ones", arrange: func(t *testing.T, at string) {
			t.Helper()
			madeHooks(t, at)
			putIn(t, at, ".vite-hooks/_/mine", "x")
		}, holds: "1 file or folder git ignores: %s.vite-hooks/_/mine"},
		{name: "a made hook a person wrote into", arrange: func(t *testing.T, at string) {
			t.Helper()
			madeHooks(t, at)
			putIn(t, at, ".vite-hooks/_/pre-commit", "#!/usr/bin/env sh\n. \"$(dirname \"$0\")/h\"\nmine\n")
		}, holds: "1 file or folder git ignores: %s.vite-hooks/_/pre-commit"},
		{name: "a person's file beside a router's made ones", arrange: func(t *testing.T, at string) {
			t.Helper()
			ordinaryCopy(t, at)
			putIn(t, at, ".tanstack/notes.md", "x")
		}, holds: "1 file or folder git ignores: %s.tanstack/notes.md"},
		{name: "an env file nobody may read", arrange: func(t *testing.T, at string) {
			t.Helper()
			putIn(t, at, ".env", "DB_HOST=db\n")
			lockPath(t, filepath.Join(at, ".env"))
		}, holds: "1 file or folder git ignores: %s.env"},
		{name: "a checkout nobody may read", arrange: func(t *testing.T, at string) {
			t.Helper()
			lockPath(t, at)
		}, unread: true},
	} {
		for _, linked := range []bool{false, true} {
			where := "main checkout"
			if linked {
				where = "linked checkout"
			}
			t.Run(tt.name+", "+where, func(t *testing.T) {
				_, rec, work := guardFixture(t)
				work, err := filepath.EvalSymlinks(work)
				if err != nil {
					t.Fatal(err)
				}
				writeAt(t, filepath.Join(work, ".git", "info", "exclude"), "node_modules/\nuploads\n*.db\n/site/\n.env\n.crew/\n*.log\nlogs/\n.yarn/*\n/public/hot\n/empty/\n.tanstack\n.vite-hooks/*\n", time.Now())
				putIn(t, work, "zerops.yaml", "zerops:\n  - setup: app\n    build:\n      deployFiles: ./site/~\n")
				putIn(t, work, ".env.example", "# database\nDB_HOST=db\nDB_PASSWORD=\n")
				putIn(t, work, `say "hi".txt`, "hi")
				if err := os.Symlink("app.txt", filepath.Join(work, "link")); err != nil {
					t.Fatal(err)
				}
				gitIn(t, work, "add", "-A")
				gitIn(t, work, "commit", "-q", "-m", "env example")
				gitIn(t, work, "push", "-q", "origin", "HEAD")
				at, prefix := work, ""
				if linked {
					at = filepath.Join(work, ".crew", "crew1-menu")
					prefix = at + "/"
					gitIn(t, work, "worktree", "add", "-q", "--detach", at)
				}
				tt.arrange(t, at)

				ssh := &localCheckoutSSH{dir: work, path: withFakeSupervisor(t, gnuStatPath(t), 0)}
				deps := newLeaseFixture(t).deps
				deps.SSH = activityCheckout{ssh, t.Context()}
				_, err = guardLeaseRelease(context.Background(), deps, rec)
				facts := readLeaseFacts(context.Background(), deps, rec)
				status := facts.unsaved

				holds := strings.ReplaceAll(tt.holds, "%s", prefix)
				switch {
				case tt.unread:
					if err == nil || status != nil {
						t.Errorf("guard = %v, status read %+v, want neither read", err, status)
					}
					if linked && (!strings.Contains(facts.activity.Note, at) || strings.Contains(facts.activity.Note, "@@ ")) {
						t.Errorf("status note %q, want the reason to name %s and nothing read before it", facts.activity.Note, at)
					}
					var failed *platform.SSHExecError
					if !errors.As(err, &failed) || !strings.Contains(failed.Output, at) || strings.Contains(failed.Output, "@@ ") {
						t.Errorf("guard = %+v, want the reason to name %s and nothing read before it", failed, at)
					}
				case holds == "":
					if err != nil || status == nil || status.Any() {
						t.Errorf("guard = %v, status read %+v, want the copy free to go", err, status)
					}
				default:
					if err == nil || !namesAlone(err, holds) {
						t.Errorf("guard = %v, want it to name %q alone", err, holds)
					}
					if status == nil || describeUnsaved(status, leaseGuardFileLimit) != holds {
						t.Errorf("status read %+v, want %q", status, holds)
					}
				}
				if err != nil && strings.Contains(err.Error(), "typed-by-hand") {
					t.Errorf("the refusal tells an env file's content: %v", err)
				}
			})
		}
	}
	t.Run("a file beside the crew's worktrees", crewLanesGoAlone)
}

// TestLeaseRelease_LPMadeAgain_OnlyWhatAProgramMakesGoes is the whole rule for
// what git ignores, one kind a row. A path that answers wrong belongs to one of
// these kinds; a framework's own folder is declared, not added to a list.
// witness: internal/ops/lease_only_here.go | (!strings.Contains(p, "/") && strings.HasSuffix(p, ".log")) → strings.HasSuffix(p, ".log")
// witness: internal/ops/lease_only_here.go | writes(topLogs, p) || → writes(topLogs, p) || strings.Contains(p, "/logs/") ||
// witness: internal/ops/lease_only_here.go | return ok && writes(projectPaths, inside) → return ok && (writes(projectPaths, inside) || writes(projectPaths, path.Base(bare)+"/"))
// witness: internal/ops/lease_only_here.go | projects = append(projects, folder) → _ = folder
// witness: internal/ops/lease_only_here.go | if slices.Contains(built, bare) || → if
// witness: internal/ops/lease_only_here.go | ".pnp.cjs", → ".yarn/", ".pnp.cjs",
// witness: internal/ops/lease_only_here.go | ".nx/cache/", ".nx/workspace-data/", → ".nx/",
// witness: internal/ops/lease_only_here.go | strings.HasPrefix(bare+"/", named+"/") → bare == named
// witness: internal/ops/lease_only_here.go | return p == name || (strings.HasSuffix(name, "/") && strings.HasPrefix(p, name)) → return strings.HasPrefix(p+"/", strings.TrimSuffix(name, "/")+"/")
// witness: internal/ops/lease_only_here.go | built = append(built, namedPaths(names)...) → cached = append(cached, namedPaths(names)...)
func TestLeaseRelease_LPMadeAgain_OnlyWhatAProgramMakesGoes(t *testing.T) {
	const goes, stays = true, false
	deps, rec, work := guardFixture(t)
	putIn(t, work, "apps/api/package.json", "{}")
	putIn(t, work, "apps/shop/composer.json", "{}")
	putIn(t, work, "zerops.yaml", "zerops:\n  - setup: app\n    build:\n      cache: [node_modules, .generated]\n      deployFiles: [apps/api/.server/~, public, package.json]\n")
	gitIn(t, work, "add", "-A")
	gitIn(t, work, "commit", "-q", "-m", "two projects")
	gitIn(t, work, "push", "-q", "origin", "HEAD")
	deps.SSH = &localCheckoutSSH{dir: work}
	for _, row := range []struct {
		kind  string
		goes  bool
		paths []string // a folder ends in a slash
	}{
		{"an installed package", goes, []string{"node_modules/", "apps/api/node_modules/", "vendor/", "apps/shop/vendor/", ".venv/"}},
		{"build output beneath its project", goes, []string{"dist/", "apps/api/dist/", "apps/api/build/index.js", "apps/shop/public/build/", "app.tsbuildinfo"}},
		{"the same word in another folder", stays, []string{"uploads/build/", "uploads/out/", "media/vendor/", "apps/dist/"}},
		{"a tool's cache", goes, []string{".cache/", ".yarn/cache/", ".yarn/install-state.gz", "apps/api/.next/", "apps/api/.turbo/", ".nx/cache/", ".nx/workspace-data/", "src/__pycache__/"}},
		{"a log at its maker's place", goes, []string{"server.log", "log/", "logs/", "logs/app/today.txt", "storage/logs/laravel.log", "apps/shop/storage/logs/laravel.log"}},
		{"a log elsewhere", stays, []string{"uploads/logs/diagnostic.log", "apps/api/server.log", "apps/api/logs/", "uploads/import.log"}},
		{"a person's folder or file", stays, []string{"uploads/", "storage/app/", "public/uploads/", "data/", "dev.db", "notes.txt"}},
		{"a person's folder under a made file's name", stays, []string{"public/hot/", "public/hot/portrait.jpg", "apps/shop/public/hot/", ".yarn/install-state.gz/", "photos/.eslintcache/", "photos/next-env.d.ts/", "photos.tsbuildinfo/", "holiday.log/"}},
		{"a file under a made folder's name", stays, []string{"build", "bin", "log", "photos/.cache"}},
		{"a file a tool writes", goes, []string{"public/hot", "apps/shop/public/hot", ".eslintcache", "apps/api/next-env.d.ts", ".pnp.cjs"}},
		{"a person's file beside a tool's", stays, []string{".yarn/", ".yarn/patches/fix.patch", ".nx/", ".nx/plugins/deploy.js"}},
		{"a framework's folder not declared", stays, []string{".framework/", "apps/api/.framework/", "apps/shop/.generated/"}},
		{"the same declared in zerops.yaml", goes, []string{".generated/", ".generated/types/", ".generated/a.txt", "apps/api/.server/"}},
	} {
		for _, name := range row.paths {
			t.Run(row.kind+", "+name, func(t *testing.T) {
				writeAt(t, filepath.Join(work, ".git", "info", "exclude"), "/"+name+"\n", time.Now())
				file := name
				if strings.HasSuffix(name, "/") {
					file += "a.txt"
				}
				putIn(t, work, file, "x")
				_, err := guardLeaseRelease(context.Background(), deps, rec)
				if row.goes && err != nil {
					t.Errorf("guard = %v, want the copy to go", err)
				}
				if !row.goes && (err == nil || !strings.HasSuffix(err.Error(), "git ignores: "+name+". Nothing was released")) {
					t.Errorf("guard = %v, want it to name %s", err, name)
				}
				gitIn(t, work, "clean", "-ffdxq")
			})
		}
	}
}

// TestLeaseCheckoutHolds_LPLaneHolds_OneFolderAnswersForItself: the Mate asks
// for one linked checkout before it deletes the folder.
// witness: internal/ops/lease_only_here.go | ] || continue\necho " → ] || true\necho "
// witness: internal/ops/lease_only_here.go | if !found { → if !found && false {
// witness: internal/ops/lease_only_here.go | path == LeaseWorkDir { → false {
// witness: internal/ops/lease_only_here.go | return checkoutHolds(ctx, d.SSH, hostname, path) → return LeaseCheckoutHolds(ctx, d, hostname, path)
func TestLeaseCheckoutHolds_LPLaneHolds_OneFolderAnswersForItself(t *testing.T) {
	deps, rec, work := guardFixture(t)
	work, err := filepath.EvalSymlinks(work)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeLeaseRecord(deps.StateDir, rec); err != nil {
		t.Fatal(err)
	}
	writeAt(t, filepath.Join(work, ".git", "info", "exclude"), ".crew/\nnode_modules/\nuploads/\n", time.Now())
	lane := func(name string) string { return filepath.Join(work, ".crew", name) }
	for _, name := range []string{"clean", "used", "locked"} {
		gitIn(t, work, "worktree", "add", "-q", "--detach", lane(name))
		putIn(t, lane(name), "node_modules/a/index.js", "x")
	}
	putIn(t, work, "uploads/main.png", "x")
	putIn(t, lane("used"), "uploads/me.png", "x")
	putIn(t, lane("used"), "draft.md", "x")
	for _, tt := range []struct {
		name, path string
		want       []string
		fails      string
	}{
		{name: "nothing of its own", path: lane("clean") + "/"},
		{name: "a new file and uploads", path: lane("used"), want: []string{"?? " + lane("used") + "/draft.md", lane("used") + "/uploads/"}},
		{name: "a folder git does not know", path: lane("gone"), fails: "is not known"},
		{name: "the repository's own checkout", path: LeaseWorkDir, fails: "the repository's own checkout"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, ask := range []struct {
				host  string
				holds func(context.Context, LeaseDeps, string, string) ([]string, error)
			}{{rec.alias(), LeaseCheckoutHolds}, {"appdev", ServiceCheckoutHolds}} {
				got, err := ask.holds(context.Background(), deps, ask.host, tt.path)
				if (err != nil) != (tt.fails != "") || (err != nil && !strings.Contains(err.Error(), tt.fails)) || !slices.Equal(got, tt.want) {
					t.Errorf("%s holds = %q, %v, want %q, error %q", ask.host, got, err, tt.want, tt.fails)
				}
			}
		})
	}
	t.Run("a folder nobody may read", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads everything")
		}
		if err := os.Chmod(lane("locked"), 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(lane("locked"), 0o755) })
		if got, err := LeaseCheckoutHolds(context.Background(), deps, rec.alias(), lane("locked")); err == nil {
			t.Errorf("holds = %q, want an error: the folder was not read", got)
		}
	})
}

// TestKeepWorkHint_LPKeepOut_AnIgnoredFileNeverGoesToGit
// witness: internal/ops/lease_checkout.go | ". "+topology.KeepOut(alias)+". An env → ". Add it with git add -f. An env
func TestKeepWorkHint_LPKeepOut_AnIgnoredFileNeverGoesToGit(t *testing.T) {
	t.Parallel()
	if !strings.Contains(topology.KeepOut("devpool-3"), "without a leading /var/www/") {
		t.Error("the words send cp to a linked checkout's path on the copy's container, which zcp's has not")
	}
	hint := keepWorkHint(&topology.LeaseUnsaved{Files: []string{"!! dev.db"}, FileCount: 1, Ignored: 1}, true, "the container", "devpool-3")
	if strings.Contains(hint, "git add") || !strings.Contains(hint, "/var/www/kept-files/devpool-3/") || !strings.Contains(hint, topology.IgnoredWaysOut) {
		t.Errorf("hint = %q, want both ways out, the folder that outlives the copy and no git", hint)
	}
}

// crewLanesGoAlone: a clean linked worktree in .crew/ goes, and so does the
// folder once it is empty; what else stands there is named alone.
func crewLanesGoAlone(t *testing.T) {
	t.Helper()
	deps, rec, work := guardFixture(t)
	work, err := filepath.EvalSymlinks(work)
	if err != nil {
		t.Fatal(err)
	}
	writeAt(t, filepath.Join(work, ".git", "info", "exclude"), ".crew/\n", time.Now())
	gitIn(t, work, "worktree", "add", "-q", "--detach", filepath.Join(work, ".crew", "crew1-menu"))
	deps.SSH = &localCheckoutSSH{dir: work}
	if _, err := guardLeaseRelease(context.Background(), deps, rec); err != nil {
		t.Errorf("guard = %v, want a clean lane to go", err)
	}
	putIn(t, work, ".crew/notes.md", "x")
	if _, err := guardLeaseRelease(context.Background(), deps, rec); err == nil || !strings.HasSuffix(err.Error(), "git ignores: .crew/notes.md. Nothing was released") {
		t.Errorf("guard = %v, want .crew/notes.md alone", err)
	}
	if err := os.Remove(filepath.Join(work, ".crew/notes.md")); err != nil {
		t.Fatal(err)
	}
	lane := filepath.Join(work, ".crew", "crew1-menu")
	putIn(t, lane, "dev.db", "x")
	if err := os.Remove(filepath.Join(lane, ".git")); err != nil {
		t.Fatal(err)
	}
	if _, err := guardLeaseRelease(context.Background(), deps, rec); err == nil || !strings.HasSuffix(err.Error(), "git ignores: .crew/crew1-menu/. Nothing was released") {
		t.Errorf("guard = %v, want the folder of the worktree that lost its .git", err)
	}
	if err := os.RemoveAll(lane); err != nil {
		t.Fatal(err)
	}
	gitIn(t, work, "worktree", "prune")
	if _, err := guardLeaseRelease(context.Background(), deps, rec); err != nil {
		t.Errorf("guard = %v, want the empty .crew/ to go", err)
	}
}

// namesAlone is whether a release's refusal names the work holds and no other;
// a stash is named with the line git lists it by.
func namesAlone(err error, holds string) bool {
	_, named, _ := strings.Cut(err.Error(), "would lose: ")
	named, whole := strings.CutSuffix(named, ". Nothing was released")
	if stash, ok := strings.CutPrefix(named, holds+" (stash@{0}: "); ok {
		return whole && strings.Count(stash, ";") == 0
	}
	return whole && named == holds
}

func putIn(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o755); err != nil {
		t.Fatal(err)
	}
	writeAt(t, filepath.Join(dir, name), content, time.Now())
}
