// Tests for: ops/git/secret_rule.go — what a commit on a dev service takes, run
// by a real git in the repository the setup makes.
package ops

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/ops/git"
	"github.com/zeropsio/zcp/internal/testexec"
)

const (
	keyFile         = "-----BEGIN " + "RSA PRIVATE KEY-----\nx\n"
	certificateFile = "-----BEGIN CERTIFICATE-----\nx\n"
)

// devServiceWithSecrets is a repository InitServiceGit made over an app that
// holds secret files and no .gitignore.
func devServiceWithSecrets(t *testing.T) (dir string, ssh *localCheckoutSSH) {
	t.Helper()
	dir = t.TempDir()
	for name, body := range map[string]string{
		".env": "KEY=1", "api/.env.local": "KEY=1", "api/.env.test.local": "KEY=1", ".env.production": "KEY=1", ".env.example": "KEY=",
		"certs/server.key": "x", "certs/server.pem": keyFile, "certs/[ca] 1.key": keyFile, "certs/ca.pem": certificateFile,
		"node_modules/x/index.js": "x", "main.ts": "x",
	} {
		putIn(t, dir, name, body)
	}
	ssh = &localCheckoutSSH{dir: dir}
	if err := InitServiceGit(t.Context(), ssh, "appdev"); err != nil {
		t.Fatal(err)
	}
	return dir, ssh
}

// commitIn runs `git commit` in dir and returns what it said, and whether it made one.
func commitIn(t *testing.T, dir string, args ...string) (said string, made bool) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"commit", "-m", "work"}, args...)...) //nolint:gosec // a test's own arguments
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	return string(out), err == nil
}

func wantInHead(t *testing.T, dir, when string, want ...string) {
	t.Helper()
	if got := strings.Split(gitIn(t, dir, "ls-tree", "-r", "--name-only", "HEAD"), "\n"); !slices.Equal(got, want) {
		t.Errorf("%s: the commit holds %q, want %q", when, got, want)
	}
}

func wantFile(t *testing.T, dir, name, want string) {
	t.Helper()
	if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
		t.Errorf("%s on disk = %q (%v), want %q", name, got, err, want)
	}
}

// gitSum is the cksum of text, as zcp's hook names it.
func gitSum(t *testing.T, text string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "cksum")
	cmd.Stdin = strings.NewReader(text)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// serviceWithCommit is a repository InitServiceGit made, main.ts committed.
func serviceWithCommit(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := InitServiceGit(t.Context(), &localCheckoutSSH{dir: dir}, "appdev"); err != nil {
		t.Fatal(err)
	}
	putIn(t, dir, "main.ts", "1")
	gitIn(t, dir, "add", "main.ts")
	gitIn(t, dir, "commit", "-qm", "first")
	return dir
}

// witness: internal/ops/git_identity.go | gitHeadEnsureFragment(), git.SecretHookCommand(), → gitHeadEnsureFragment(), "true"+git.SecretHookCommand()[:0],
// witness: internal/topology/not_committed.go | "**/server.key", → "**/server.keys",
// witness: internal/topology/not_committed.go | "-G" + PrivateKeyHead → "-Gnone"
// witness: internal/ops/git/secret_rule.go | said="$said${said:+, }$file" → :
// witness: internal/topology/not_committed.go | "**/.env/**" → "**/none/**"
// witness: internal/ops/git/secret_rule.go | case ", $said, " in *", $file, "*) → case none in *", $file, "*)
func TestInitServiceGit_SRDev_TheFirstCommitLeavesSecretFilesOut(t *testing.T) {
	t.Parallel()
	dir, _ := devServiceWithSecrets(t)
	if err := os.RemoveAll(filepath.Join(dir, "node_modules")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../.env", filepath.Join(dir, "api", ".env")); err != nil {
		t.Fatal(err)
	}
	putIn(t, dir, "web/.env/one", "1")
	putIn(t, dir, "web/.env/two", "2")
	gitIn(t, dir, "add", "-A")
	said, made := commitIn(t, dir)
	if !made {
		t.Fatalf("no commit: %s", said)
	}
	wantInHead(t, dir, "add -A", ".env.example", ".env.production", "certs/ca.pem", "main.ts")
	for _, part := range []string{": .env (an env file)", "api/.env.local (an env file)", "api/.env (an env file)", "certs/server.pem (a private key)", "certs/[ca] 1.key (a private key)", "web/.env/ (an env folder)", "name it in .gitignore; a deploy of the working tree then no longer carries it", "git add -f <file> && git commit --no-verify"} {
		if strings.Count(said, part) != 1 {
			t.Errorf("the commit says %q, want %q once", said, part)
		}
	}
	wantFile(t, dir, ".env", "KEY=1")
	wantFile(t, dir, "certs/server.pem", keyFile)
}

// witness: internal/ops/git/secret_rule.go | git update-index --force-remove --stdin → git reset -q
// witness: internal/topology/not_committed.go | --diff-filter=A" → --diff-filter=AM"
// witness: internal/topology/not_committed.go | move := "-M" → move := "-M100%"
// witness: internal/topology/not_committed.go | []string{"-M100%", "--"}, named → []string{"-M", "--"}, named
// witness: internal/topology/not_committed.go | "-M100%", "--text" → "-M", "--text"
func TestSecretHook_SRWays_EveryWayOfCommittingLeavesThemOut(t *testing.T) {
	t.Parallel()
	dir := serviceWithCommit(t)
	commit := func(in, when string, want []string, args ...string) {
		t.Helper()
		if said, made := commitIn(t, in, args...); !made {
			t.Fatalf("%s: no commit: %s", when, said)
		}
		wantInHead(t, in, when, want...)
	}
	stage := func(in, main string) {
		t.Helper()
		putIn(t, in, "main.ts", main)
		putIn(t, in, ".env", "KEY=1")
		gitIn(t, in, "add", "main.ts", ".env")
	}
	stage(dir, "2")
	putIn(t, dir, "main.ts", "3")
	commit(dir, "commit -a", []string{"main.ts"}, "-a")
	stage(dir, "4")
	commit(dir, "commit by path", []string{"main.ts"}, "main.ts", ".env")
	stage(dir, "5")
	commit(dir, "amend", []string{"main.ts"}, "--amend")
	tree := filepath.Join(t.TempDir(), "tree")
	gitIn(t, dir, "worktree", "add", "-q", "-b", "side", tree)
	stage(tree, "6")
	commit(tree, "worktree", []string{"main.ts"})
	wantFile(t, tree, ".env", "KEY=1")
	stage(dir, "7")
	commit(dir, "--no-verify", []string{".env", "main.ts"}, "--no-verify")
	putIn(t, dir, ".env", "KEY=2")
	commit(dir, "tracked", []string{".env", "main.ts"}, "-a")
	if got := gitIn(t, dir, "show", "HEAD:.env"); got != "KEY=2" {
		t.Errorf("the tracked .env is committed as %q, want its change", got)
	}
	const lines = "A=1\nB=2\nC=3\nD=4\n"
	chain := strings.Repeat("the chain both keys carry\n", 40)
	putIn(t, dir, ".env", lines)
	putIn(t, dir, "server.key", "old\n"+chain)
	putIn(t, dir, "web.pem", keyFile+chain)
	gitIn(t, dir, "add", "-A")
	commit(dir, "both tracked", []string{".env", "main.ts", "server.key", "web.pem"}, "--no-verify")
	putIn(t, dir, "conf/x", "x")
	gitIn(t, dir, "mv", ".env", "conf/.env")
	putIn(t, dir, "conf/.env", lines+"E=5\n")
	gitIn(t, dir, "mv", "web.pem", "conf/web.pem")
	gitIn(t, dir, "rm", "-q", "server.key")
	putIn(t, dir, "conf/server.key", "new\n"+chain)
	gitIn(t, dir, "add", "-A")
	commit(dir, "moved, and a key replaced elsewhere", []string{"conf/.env", "conf/web.pem", "conf/x", "main.ts"})
	gitIn(t, dir, "rm", "-q", "conf/web.pem")
	putIn(t, dir, "new.pem", keyFile+"another\n"+chain)
	gitIn(t, dir, "add", "new.pem")
	commit(dir, "a key by its head replaced", []string{"conf/.env", "conf/x", "main.ts"})
}

// witness: internal/ops/git/secret_rule.go | lost="$lost${lost:+, }$file" → :
// witness: internal/ops/git/secret_rule.go | disk=$(git hash-object -- "$file" 2>/dev/null) → git diff --quiet -- "$file" && disk=$staged
func TestSecretHook_SRStaged_ContentOnlyTheIndexHoldsIsNotLost(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, file string
		after      func(dir string)
	}{
		{"changed on disk", ".env", func(dir string) { putIn(t, dir, ".env", "KEY=2") }},
		{"gone from disk", ".env", func(dir string) {
			if err := os.Remove(filepath.Join(dir, ".env")); err != nil {
				t.Fatal(err)
			}
		}},
		{"a change git is told not to see", ".env", func(dir string) {
			gitIn(t, dir, "update-index", "--assume-unchanged", ".env")
			putIn(t, dir, ".env", "KEY=2")
		}},
		{"a file git is told to skip", ".env", func(dir string) {
			gitIn(t, dir, "update-index", "--skip-worktree", ".env")
			putIn(t, dir, ".env", "KEY=2")
		}},
		{"a folder with a quote in its name", "a\"b/.env", func(dir string) { putIn(t, dir, "a\"b/.env", "KEY=2") }},
	} {
		dir := serviceWithCommit(t)
		putIn(t, dir, tt.file, "KEY=1")
		putIn(t, dir, "main.ts", "2")
		gitIn(t, dir, "add", "-A")
		tt.after(dir)
		staged := gitIn(t, dir, "ls-files", "-sv")
		if said, made := commitIn(t, dir); made || !strings.Contains(said, "zcp made no commit: ") || !strings.Contains(said, ".gitignore") {
			t.Errorf("%s: made = %v, says %q, want a refusal with its ways on", tt.name, made, said)
		}
		if got := gitIn(t, dir, "ls-files", "-sv"); got != staged {
			t.Errorf("%s: the index holds %q, want %q as before", tt.name, got, staged)
		}
		gitIn(t, dir, "update-index", "--force-remove", tt.file)
		if said, made := commitIn(t, dir); !made {
			t.Errorf("%s: after the way the refusal names: %s", tt.name, said)
		}
	}
}

// witness: internal/ops/git/secret_rule.go | out=1 → exit 0
// witness: internal/ops/git/secret_rule.go | [ -z "$out" ] || printf → false && printf
func TestSecretHook_SRSaved_AFileSavedWhileTheHookRunsKeepsWhatIsStaged(t *testing.T) {
	dir := serviceWithCommit(t)
	putIn(t, dir, "conf d/.env", "KEY=1")
	putIn(t, dir, "main.ts", "2")
	gitIn(t, dir, "add", "-A")
	staged := gitIn(t, dir, "ls-files", "-s")
	count, err := exec.LookPath("wc")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	// The hook counts after its first look at the disk.
	if err := testexec.WriteFile(filepath.Join(bin, "wc"), []byte("#!/bin/sh\nprintf KEY=2 >'conf d/.env'\nexec "+count+" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if said, made := commitIn(t, dir); made || !strings.Contains(said, "zcp made no commit: conf d/.env ") {
		t.Errorf("made = %v, says %q, want a refusal", made, said)
	}
	if got := gitIn(t, dir, "ls-files", "-s"); got != staged {
		t.Errorf("the index holds %q, want %q as before", got, staged)
	}
	wantFile(t, dir, "conf d/.env", "KEY=2")
}

// witness: internal/ops/git/secret_rule.go | "$all" | wc -l)" -ne → "$all" | wc -l)" -ge
func TestSecretHook_SRNothing_ACommitOfSecretFilesAloneIsRefused(t *testing.T) {
	t.Parallel()
	dir := serviceWithCommit(t)
	head := gitIn(t, dir, "rev-parse", "HEAD")
	putIn(t, dir, ".env", "KEY=1")
	gitIn(t, dir, "add", ".env")
	staged := gitIn(t, dir, "ls-files", "-s")
	said, made := commitIn(t, dir)
	if made || gitIn(t, dir, "ls-files", "-s") != staged || gitIn(t, dir, "rev-parse", "HEAD") != head || !strings.Contains(said, "no commit was made") || !strings.Contains(said, ".env (an env file)") {
		t.Errorf("made = %v, says %q, want a refusal that names .env", made, said)
	}
	wantFile(t, dir, ".env", "KEY=1")
}

// witness: internal/ops/git/secret_rule.go | for side in MERGE_HEAD CHERRY_PICK_HEAD → for side in NO_HEAD
// witness: internal/ops/git/secret_rule.go | "$side" -- "$file" 2>/dev/null)" ] → "$side" 2>/dev/null)" ]
func TestSecretHook_SRMerge_AFileTheOtherSideHoldsStays(t *testing.T) {
	t.Parallel()
	for _, way := range []string{"merge", "cherry-pick"} {
		dir := serviceWithCommit(t)
		gitIn(t, dir, "checkout", "-q", "-b", "other")
		putIn(t, dir, "main.ts", "other")
		putIn(t, dir, ".env", "THEIRS=1")
		gitIn(t, dir, "add", "-A")
		gitIn(t, dir, "commit", "-qm", "with its .env", "--no-verify")
		gitIn(t, dir, "checkout", "-q", "main")
		putIn(t, dir, "main.ts", "ours")
		gitIn(t, dir, "commit", "-qam", "ours")
		if err := exec.CommandContext(t.Context(), "git", "-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", way, "other").Run(); err == nil {
			t.Fatalf("%s: want a conflict", way)
		}
		putIn(t, dir, "main.ts", "both")
		putIn(t, dir, "id_rsa", keyFile)
		gitIn(t, dir, "add", "-A")
		if said, made := commitIn(t, dir); !made || !strings.Contains(said, "id_rsa (a private key)") {
			t.Fatalf("%s: made = %v: %s", way, made, said)
		}
		wantInHead(t, dir, way, ".env", "main.ts")
		wantFile(t, dir, ".env", "THEIRS=1")
	}
}

// witness: internal/ops/git/secret_rule.go | [ -z "$(git config core.hooksPath)" ] || exit 0; h= → h=
// witness: internal/ops/git/secret_rule.go | # husky 4 → # Husky 4
// witness: internal/ops/git/secret_rule.go | [ -n "$is" ] && [ "$is" != "$s" ] && → [ "$is" != "$s" ] ||
// witness: internal/ops/git/secret_rule.go | && [ "$is" = "$(sed 1,2d "$h" | cksum)" ] → && [ -n "$is" ]
func TestSecretHookCommand_SROwnHook_APersonsHookStays(t *testing.T) {
	t.Parallel()
	const own = "#!/bin/sh\necho own >&2\n"
	hook := filepath.Join(".git", "hooks", "pre-commit")
	wire := func(dir string) {
		t.Helper()
		if err := InitServiceGit(t.Context(), &localCheckoutSSH{dir: dir}, "appdev"); err != nil {
			t.Fatal(err)
		}
	}
	started := func() string {
		dir := t.TempDir()
		gitIn(t, dir, "init", "-q", "-b", "main")
		return dir
	}

	theirs := started()
	putIn(t, theirs, hook, own)
	wire(theirs)
	wantFile(t, theirs, hook, own)

	husky := started()
	gitIn(t, husky, "config", "core.hooksPath", ".husky")
	putIn(t, husky, ".husky/commit-msg", own)
	wire(husky)
	if _, err := os.Stat(filepath.Join(husky, ".husky", "pre-commit")); err == nil {
		t.Error("a hook was added to the person's .husky")
	}
	if got := gitIn(t, husky, "config", "core.hooksPath"); got != ".husky" {
		t.Errorf("core.hooksPath = %q, want the person's .husky", got)
	}

	ours := started()
	wire(ours)
	written, err := os.ReadFile(filepath.Join(ours, hook))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(written), "# husky") {
		t.Error("husky 4 skips the hook, since it writes its own only over one that holds \"# husky\"")
	}
	// Another zcp release's hook, whose sum holds until a person edits it.
	older := "#!/bin/sh\n# zcp " + strings.TrimSpace(gitSum(t, ":\n")) + "\n:\n"
	for _, edited := range []string{string(written) + "echo mine\n", older + "echo mine\n"} {
		putIn(t, ours, hook, edited)
		wire(ours)
		wantFile(t, ours, hook, edited)
	}
	putIn(t, ours, hook, older)
	wire(ours)
	wantFile(t, ours, hook, string(written))
}

// witness: internal/ops/git/secret_rule.go | sort -u -k 5) || pass sort → sort -u -k 5) || exit 1
func TestSecretHook_SRFails_ACommitItCannotCheckGoesOn(t *testing.T) {
	dir := serviceWithCommit(t)
	bin := t.TempDir()
	if err := testexec.WriteFile(filepath.Join(bin, "sort"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	putIn(t, dir, ".env", "KEY=1")
	gitIn(t, dir, "add", ".env")
	if said, made := commitIn(t, dir); !made || !strings.Contains(said, "it goes on as it is: sort failed") {
		t.Errorf("made = %v, says %q, want the commit made and the failure said", made, said)
	}
}

// witness: internal/ops/git/secret_rule.go | --porcelain --untracked-files=all) → --porcelain)
// witness: internal/ops/git/secret_rule.go | if (/ / && !/^"/) → if (0)
// witness: internal/ops/git/secret_rule.go | ! grep -qs -e → grep -qs -e
// witness: internal/ops/git/secret_rule.go | /^[?][?] / && substr → substr
// witness: internal/ops/lease_checkout.go | git.UncommittedCommand(shellQuote(root)) → leaseGitRead+shellQuote(root)+gitChangedFiles
// witness: internal/ops/lease_checkout.go | leaseGitRead+shellQuote(LeaseWorkDir)+gitChangedFiles)) → git.UncommittedCommand(shellQuote(LeaseWorkDir))))
func TestUncommittedCommand_SRDone_AFileNoCommitTakesIsNoWorkToCommit(t *testing.T) {
	t.Parallel()
	dir := serviceWithCommit(t)
	read := func(when, want string) {
		t.Helper()
		out, err := (&localCheckoutSSH{dir: dir}).ExecSSH(t.Context(), "appdev", git.UncommittedCommand("'"+LeaseWorkDir+"'"))
		if got := strings.TrimSpace(string(out)); err != nil || got != want {
			t.Errorf("%s: to commit are %q (%v), want %q", when, got, err, want)
		}
	}
	read("a clean checkout", "")
	putIn(t, dir, ".env", "KEY=1")
	putIn(t, dir, "key one.pem", keyFile)
	putIn(t, dir, "local/.env", "KEY=1")
	for n := range 4000 {
		putIn(t, dir, "venv/.env/lib/a-module-of-an-installed-package-"+strconv.Itoa(n), "")
	}
	read("secret files alone", "")
	ssh := &localCheckoutSSH{dir: dir}
	if _, _, dirty, err := ReadEditHead(t.Context(), ssh, "appdev", LeaseWorkDir); err != nil || dirty {
		t.Errorf("dirty = %v (%v), want secret files alone to be no work", dirty, err)
	}
	if gone, err := checkoutSettled(t.Context(), LeaseDeps{SSH: ssh}, leaseRecord{}, "main", gitIn(t, dir, "rev-parse", "HEAD")); err != nil || gone {
		t.Error("the release of a copy goes on over an untracked .env, which it deletes")
	}
	putIn(t, dir, "ca.pem", certificateFile)
	read("a certificate too", "?? ca.pem")
	gitIn(t, dir, "add", "-f", ".env")
	gitIn(t, dir, "commit", "-qm", "with its .env", "--no-verify")
	gitIn(t, dir, "rm", "-q", "--cached", ".env")
	read("a .env taken out of Git", "D  .env\n?? ca.pem")
	if err := os.Remove(filepath.Join(dir, ".git", "HEAD")); err != nil {
		t.Fatal(err)
	}
	if out, err := (&localCheckoutSSH{dir: dir}).ExecSSH(t.Context(), "appdev", git.UncommittedCommand("'"+LeaseWorkDir+"'")); err == nil {
		t.Errorf("a checkout git cannot read answers %q, want an error", out)
	}
}

// witness: internal/ops/deploy_ssh.go | gitEnsure, pushKeyRead, → gitEnsure, "printf '.env\\n' >>.git/info/exclude",
func TestBuildSSHCommand_SRDeploy_TheAppKeepsItsEnv(t *testing.T) {
	t.Parallel()
	archived := filepath.Join(t.TempDir(), "archived")
	r := newPushRig(t, "GIT_INDEX_FILE='"+archived+".index' git add -A && GIT_INDEX_FILE='"+archived+".index' git ls-files >'"+archived+"'\necho 'Deploying service'\n")
	for _, name := range []string{".env", "id_rsa", "main.ts", "dist/a.js"} {
		putIn(t, r.dir, name, "x")
	}
	putIn(t, r.dir, ".gitignore", "dist/\n")
	if out, code := r.run(t.Context(), buildSSHCommand("svc-1", r.dir, "", true, "", r.pushDir)); code != 0 {
		t.Fatalf("push = exit %d: %s", code, out)
	}
	got, err := os.ReadFile(archived)
	if want := ".env\n.gitignore\nid_rsa\nmain.ts\n"; err != nil || string(got) != want {
		t.Errorf("the self-deploy carries %q (%v), want %q", got, err, want)
	}
	pre, err := git.ReadSelfDeployPreflight(t.Context(), git.SSHRunner{Executor: &localCheckoutSSH{dir: r.dir}, Hostname: "appdev"}, LeaseWorkDir)
	if err != nil || pre.NotCarried.Count != 1 {
		t.Errorf("the pre-flight names %+v (%v) as not carried, want dist/a.js alone", pre.NotCarried, err)
	}
	mustRunGit(t, r.dir, r.env, "add", "-A")
	mustRunGit(t, r.dir, r.env, "commit", "-qm", "work")
	if got := mustOutputGit(t, r.dir, r.env, "ls-files"); got != ".gitignore\nmain.ts\n" {
		t.Errorf("after the deploy a commit takes %q, want no secret file", got)
	}
}

// witness: internal/ops/hq_main_sync.go | [ -z "$own$lost" ] && git checkout → git checkout
// witness: internal/ops/git/own_secrets.go | git ls-files -o -z -- " + names → git ls-files -o -- " + names
func TestMainSync_SRInTheWay_AnUntrackedEnvIsNotOverwritten(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		file    string
		ignored bool
	}{{".env", false}, {".env", true}, {`"a\b"/.env`, false}, {`"a\b"/.env`, true}} {
		pair := baseLabOn(t, func(t *testing.T, dir string) {
			t.Helper()
			hqSeed(t, dir)
			putOwn(t, dir, tt.file, "HQ=1\n")
			commitAll(t, dir, "landed with its .env")
		}, func(t *testing.T, dir string) {
			t.Helper()
			zcpSeedMain(t, dir)
			runGit(t, dir, "checkout", "-q", "main")
			putOwn(t, dir, tt.file, "OWN=1\n")
			if tt.ignored {
				writeLabFile(t, filepath.Join(dir, ".gitignore"), ".env\n")
			}
		})
		runShell(t, GitEnsureRepoHeadCommand(pair))
		out, err := exec.CommandContext(t.Context(), "sh", "-c", BuildMainSyncCommand(pair, runGit(t, pair, "remote", "get-url", "origin"))).CombinedOutput() //nolint:gosec // zcp's own command over test paths
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		if state, _ := MainSync(string(out)); state != MainSeedInTheWay {
			t.Errorf("%s, ignored %v: MainSync = %q, want %q: %s", tt.file, tt.ignored, state, MainSeedInTheWay, out)
		}
		if named := git.ParseOwnSecrets(string(out)); !slices.Equal(named, []string{tt.file}) {
			t.Errorf("%s, ignored %v: names %q", tt.file, tt.ignored, named)
		}
		assertLabFiles(t, pair, map[string]string{tt.file: "OWN=1\n"})
	}
}

// witness: internal/ops/git/secret_rule.go | [ "$sum" = "$(git config zcp.secretsNamed)" ] → false
// witness: internal/ops/git/secret_rule.go | mark(secretTrackedMark) + → mark("") +
func TestSecretFiles_SRNamed_EachSetIsNamedOnce(t *testing.T) {
	t.Parallel()
	dir, ssh := devServiceWithSecrets(t)
	gitIn(t, dir, "add", "-f", ".env")
	gitIn(t, dir, "commit", "-qm", "with its .env", "--no-verify")
	read := func() git.SecretFiles {
		t.Helper()
		out, err := ssh.ExecSSH(context.Background(), "appdev", git.SecretFilesCommand(LeaseWorkDir))
		if err != nil {
			t.Fatal(err)
		}
		return git.ParseSecretFiles(string(out))
	}
	first := read()
	if !slices.Equal(first.Tracked, []string{".env"}) || first.Taken != nil || !slices.Equal(first.Open, []string{".env.production"}) {
		t.Errorf("named %+v, want .env tracked and .env.production", first)
	}
	if again := read(); again.Tracked != nil || again.Taken != nil || again.Open != nil {
		t.Errorf("the same files are named again: %+v", again)
	}
	putIn(t, dir, "api/.env.production", "KEY=1")
	if more := read(); !slices.Equal(more.Open, []string{".env.production", "api/.env.production"}) {
		t.Errorf("after a new file named %+v, want both .env.production", more)
	}
	gitIn(t, dir, "config", "core.hooksPath", ".husky")
	if own := read(); len(own.Taken) != 5 || !slices.Contains(own.Taken, "certs/server.pem") || slices.Contains(own.Taken, "certs/ca.pem") {
		t.Errorf("in a repository with hooks of its own named %+v, want the secret files a commit takes", own)
	}
}

// witness: internal/ops/deploy_ssh.go | if preflight.HasCrew && → if false && preflight.HasCrew &&
// witness: internal/ops/dev_server_redeploy.go | return crewRunFiles.MatchString( → return false && crewRunFiles.MatchString(
// witness: internal/ops/dev_server_redeploy.go | strings.HasPrefix(name, ".crew/") → strings.HasPrefix(name, ".crews/")
func TestDeploySSH_SRRequested_ARequestedOneNamesWhatACrewCopyLoses(t *testing.T) {
	_, _, work := guardFixture(t)
	work, err := filepath.EvalSymlinks(work)
	if err != nil {
		t.Fatal(err)
	}
	putIn(t, work, ".git/info/exclude", ".crew/\nnode_modules/\n*.db\n")
	gitIn(t, work, "worktree", "add", "-q", "--detach", filepath.Join(work, ".crew/ada"))
	putIn(t, work, ".git/info/exclude", ".crew/\nnode_modules/\n*.db\n*.log\n*.pid\n")
	putIn(t, work, ".crew/ada-api.run.log", "x")
	putIn(t, work, ".crew/ada/data.db", "x")
	putIn(t, work, ".crew/ada/node_modules/a/index.js", "x")
	ssh := workDirSSH{&localCheckoutSSH{dir: work, path: withFakeSupervisor(t, gnuStatPath(t), 0)}}
	head, err := readWorkingTreeHead(t.Context(), git.SSHRunner{Executor: ssh, Hostname: "appdev"}, LeaseWorkDir, DeployClassSelf, "appdev", "appdev")
	if err != nil {
		t.Fatal(err)
	}
	if said := strings.Join(head.warnings, "\n"); !strings.Contains(said, ": .crew/ada/data.db. ") {
		t.Errorf("the deploy says %q, want data.db of ada's copy and nothing an install makes", said)
	}
}
