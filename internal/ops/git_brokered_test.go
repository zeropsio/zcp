package ops

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/testexec"
)

// fakeGitBody is a stand-in for git on PATH: it prints the directory it runs
// in, then each argument it was given between markers, then its environment
// — what the remote shell handed git.
const fakeGitBody = "#!/bin/sh\nprintf 'pwd=%s\\n' \"$(pwd -P)\"\nfor a; do printf '<%s>\\n' \"$a\"; done\necho '--env--'\nenv\n"

// runBuiltCommand runs a command BuildBrokeredGitCommand built in a local sh,
// as sshd runs it in the dev service, with the fake git first on PATH and env
// added to the environment; it returns what the fake git printed.
func runBuiltCommand(t *testing.T, command string, env ...string) string {
	t.Helper()
	bin := t.TempDir()
	if err := testexec.WriteFile(filepath.Join(bin, "git"), []byte(fakeGitBody), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "sh", "-c", command)
	cmd.Env = append(append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH")), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sh -c %q: %v\n%s", command, err, out)
	}
	return string(out)
}

// binShScript is the script a remote command hands /bin/sh: it checks that a
// POSIX shell — the login shell sshd runs it in — reads command as exactly
// three words, /bin/sh, -c and one script, and returns the script. The words
// come from the shell's own split (set --), not from re-parsing here.
func binShScript(t *testing.T, command string) string {
	t.Helper()
	if !strings.HasPrefix(command, "/bin/sh -c '") || !strings.HasSuffix(command, "'") {
		t.Fatalf("remote command = %q, want /bin/sh -c '<script>'", command)
	}
	out, err := exec.CommandContext(t.Context(), "sh", "-c", "set -- "+command+"; printf '%s\\0' \"$@\"").Output() //nolint:gosec // splits a command this test built, checked above to be one quoted word
	if err != nil {
		t.Fatalf("split %q in sh: %v", command, err)
	}
	words := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	if len(words) != 3 || words[0] != "/bin/sh" || words[1] != "-c" {
		t.Fatalf("remote command %q splits into %q, want exactly /bin/sh -c <script>", command, words)
	}
	return words[2]
}

// TestBuildBrokeredGitCommand_RunsUnderBinShWhateverTheLoginShell: sshd runs
// the remote command in the service user's login shell — bash on one image,
// busybox ash on alpine — so the command is pinned to one POSIX sh: the login
// shell only splits `/bin/sh -c '<script>'`, the whole script ShellQuoted as
// one argument, and every line of the script runs under /bin/sh.
func TestBuildBrokeredGitCommand_RunsUnderBinShWhateverTheLoginShell(t *testing.T) {
	t.Parallel()
	command := BuildBrokeredGitCommand("/var/www", BrokeredGitArgs{Subcommand: "commit", Rest: []string{"-m", "it's"}})
	if !strings.HasPrefix(command, "/bin/sh -c ") {
		t.Fatalf("remote command = %q, want it to start with /bin/sh -c", command)
	}
	script := binShScript(t, command)
	if command != "/bin/sh -c "+ShellQuote(script) {
		t.Errorf("remote command = %q, want /bin/sh -c and the whole script as one ShellQuoted argument", command)
	}
	if !strings.HasPrefix(strings.TrimPrefix(script, ownScopeStep(ownScopeGit)), "unset ") {
		t.Errorf("script = %q, want it to unset the scrubbed variables first, once in its own scope", script)
	}
	if want := `cd '/var/www' && GIT_TERMINAL_PROMPT=0 exec git 'commit' '-m' 'it'\''s'`; !strings.HasSuffix(script, want) {
		t.Errorf("script = %q\nwant it to end with %q", script, want)
	}
}

// TestBuildBrokeredGitCommand_QuotesEveryArgument_RunsInCheckout: the remote
// command changes into the checkout's directory and hands git every argument
// exactly as given — spaces, quotes, `$`, `;`, newlines and backslashes
// reach git as data, never as shell syntax — each through ShellQuote.
func TestBuildBrokeredGitCommand_QuotesEveryArgument_RunsInCheckout(t *testing.T) {
	t.Parallel()
	t.Run("literal shape", func(t *testing.T) {
		t.Parallel()
		got := BuildBrokeredGitCommand("/var/www", BrokeredGitArgs{
			Subcommand: "commit",
			Rest:       []string{"-m", "it's $HOME; rm -rf /"},
		})
		want := `cd '/var/www' && GIT_TERMINAL_PROMPT=0 exec git 'commit' '-m' 'it'\''s $HOME; rm -rf /'`
		if script := binShScript(t, got); !strings.HasSuffix(script, want) {
			t.Errorf("script = %q\nwant it to end with %q", script, want)
		}
		withOptions := BuildBrokeredGitCommand("/var/www/ws", BrokeredGitArgs{
			Config:     []string{"user.name=A B"},
			Dir:        "/tmp/wt-b",
			Subcommand: "log",
			Rest:       []string{"-1"},
		})
		wantOptions := `cd '/var/www/ws' && GIT_TERMINAL_PROMPT=0 exec git '-C' '/tmp/wt-b' '-c' 'user.name=A B' 'log' '-1'`
		if script := binShScript(t, withOptions); !strings.HasSuffix(script, wantOptions) {
			t.Errorf("script = %q\nwant it to end with %q", script, wantOptions)
		}
	})

	t.Run("argv round trip through a shell", func(t *testing.T) {
		t.Parallel()
		checkout := t.TempDir()
		rest := []string{
			"-m", "it's $HOME; echo pwned",
			"a b",
			`back\slash "double"`,
			"line one\nline two",
			"$(touch /tmp/zcp-git-pwned)",
			"`id`",
			"-",
		}
		out := runBuiltCommand(t, BuildBrokeredGitCommand(checkout, BrokeredGitArgs{
			Config:     []string{"core.pager=less -R"},
			Subcommand: "commit",
			Rest:       rest,
		}))
		realCheckout, err := filepath.EvalSymlinks(checkout)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "pwd="+realCheckout+"\n") {
			t.Errorf("git ran in the wrong directory, want %s:\n%s", realCheckout, out)
		}
		var got []string
		argvOut, _, _ := strings.Cut(out, "--env--")
		for line := range strings.SplitSeq(argvOut, "<") {
			if i := strings.LastIndex(line, ">\n"); i >= 0 {
				got = append(got, line[:i])
			}
		}
		want := append([]string{"-c", "core.pager=less -R", "commit"}, rest...)
		if !slices.Equal(got, want) {
			t.Errorf("git argv = %q\nwant      %q", got, want)
		}
	})
}

// witness: internal/ops/git_brokered.go | if [ -n "$own$lost" ]; then → if false; then
func TestBrokeredGit_GBFastForward_AnIgnoredSecretStaysInTheCheckout(t *testing.T) {
	t.Parallel()
	origin, heads := ownEnvOrigin(t)
	for name, tt := range map[string]struct {
		call          string
		relay         bool
		body, advance string
	}{
		"merge":            {"merge --ff-only origin/one", false, "LOCAL=1\n", ""},
		"explicit pull":    {"pull --ff-only origin one", true, "LOCAL=1\n", ""},
		"upstream pull":    {"pull --ff-only", false, "LOCAL=1\n", ""},
		"identical file":   {"merge --ff-only origin/one", true, "PUSHED=1\n", "one"},
		"unrelated change": {"pull --ff-only origin plain", false, "LOCAL=1\n", "plain"},
		"merge's options":  {"pull --ff-only --autostash --no-stat --no-commit --no-log --rebase=false origin plain", false, "LOCAL=1\n", "plain"},
		"they guard too":   {"pull --ff-only --autostash origin one", true, "LOCAL=1\n", ""},
		"a rebase asked":   {"pull --ff-only --rebase origin plain", false, "LOCAL=1\n", "plain"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			gitIn(t, dir, "clone", "-q", "-b", "main", origin, ".")
			before := gitIn(t, dir, "rev-parse", "HEAD")
			args, err := ParseBrokeredGitArgs(strings.Fields(tt.call))
			if err != nil {
				t.Fatal(err)
			}
			if args.Subcommand == "pull" {
				gitIn(t, dir, "branch", "--set-upstream-to=origin/one")
				gitIn(t, dir, "update-ref", "refs/remotes/origin/one", before)
			}
			putOwn(t, dir, ".env", tt.body)
			command := BuildBrokeredGitCommand(dir, args)
			if tt.relay {
				nonce, err := relayNonce()
				if err != nil {
					t.Fatal(err)
				}
				command = buildRelayedGitCommand(dir, args, nonce, false, "file")
			}
			out, err := exec.CommandContext(t.Context(), "sh", "-c", command).CombinedOutput()
			want := before
			if tt.advance != "" {
				want = heads[tt.advance]
				if err != nil {
					t.Errorf("%s failed: %v\n%s", tt.call, err, out)
				}
			} else if err == nil || !strings.Contains(string(out), ".env") || strings.Contains(string(out), tt.body) {
				t.Errorf("%s = %v, %q, want a refusal naming only the path", tt.call, err, out)
			}
			if got := gitIn(t, dir, "rev-parse", "HEAD"); got != want {
				t.Errorf("HEAD = %s, want %s", got, want)
			}
			assertLabFiles(t, dir, map[string]string{".env": tt.body})
		})
	}
}

// A fast-forward pull asked to recurse, by an option or the checkout's own
// settings, leaves each submodule on the commit the new revision names.
//
// witness: internal/ops/git_brokered.go | return append(argv, args.Rest...) → return append(argv, gitPositionals(args.Rest, "")...)
func TestBrokeredGit_GBSubmodule_AFastForwardPullMovesItsSubmodules(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sub, app, seed := filepath.Join(root, "sub"), filepath.Join(root, "app.git"), filepath.Join(root, "seed")
	for _, dir := range []string{sub, app, seed} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(dir, file, body string) string {
		putOwn(t, dir, file, body)
		gitIn(t, dir, "add", "-A")
		gitIn(t, dir, "commit", "-q", "-m", body)
		return gitIn(t, dir, "rev-parse", "HEAD")
	}
	gitIn(t, sub, "init", "-q", "-b", "main")
	old := commit(sub, "code.txt", "old")
	gitIn(t, app, "init", "-q", "--bare", "-b", "main")
	gitIn(t, seed, "init", "-q", "-b", "main")
	gitIn(t, seed, "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", sub, "sub")
	commit(seed, "app.txt", "old")
	gitIn(t, seed, "push", "-q", app, "main")
	for name, tt := range map[string]struct {
		options, setting string
		moves            bool
	}{
		"asked":              {"--recurse-submodules", "", true},
		"asked on demand":    {"--recurse-submodules=on-demand", "false", true},
		"=on":                {"--recurse-submodules=on", "", true},
		"in capitals":        {"--recurse-submodules=ON", "", true},
		"=1":                 {"--recurse-submodules=1", "", true},
		"=5":                 {"--recurse-submodules=5", "", true},
		"=no":                {"--recurse-submodules=no", "true", false},
		"=off":               {"--recurse-submodules=off", "true", false},
		"=0":                 {"--recurse-submodules=0", "true", false},
		"a log's length":     {"--log=5 --recurse-submodules", "", true},
		"the checkout's way": {"", "true", true},
		"turned off":         {"--recurse-submodules --no-recurse-submodules", "true", false},
		"not asked":          {"", "", false},
	} {
		dir := filepath.Join(root, strings.ReplaceAll(name, "'", ""))
		gitIn(t, root, "-c", "protocol.file.allow=always", "clone", "-q", "--recurse-submodules", app, dir)
		if tt.setting != "" {
			gitIn(t, dir, "config", "submodule.recurse", tt.setting)
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			args, err := ParseBrokeredGitArgs(strings.Fields("-c protocol.file.allow=always pull --ff-only " + tt.options + " origin main"))
			if err != nil {
				t.Fatal(err)
			}
			want := old
			if tt.moves {
				want = gitIn(t, sub, "rev-parse", "HEAD")
			}
			out, err := exec.CommandContext(t.Context(), "sh", "-c", BuildBrokeredGitCommand(dir, args)).CombinedOutput() //nolint:gosec // the broker's command over test paths
			if err != nil {
				t.Fatalf("pull: %v\n%s", err, out)
			}
			if got, head := gitIn(t, dir, "rev-parse", "HEAD"), gitIn(t, seed, "rev-parse", "HEAD"); got != head {
				t.Errorf("HEAD = %s, want %s", got, head)
			}
			if got := gitIn(t, filepath.Join(dir, "sub"), "rev-parse", "HEAD"); got != want {
				t.Errorf("the submodule is at %s, want %s\n%s", got, want, out)
			}
		})
	}
	// The subtests run once this body ends: every clone is behind by then.
	commit(sub, "code.txt", "new")
	gitIn(t, filepath.Join(seed, "sub"), "pull", "-q", "origin", "main")
	commit(seed, "app.txt", "new")
	gitIn(t, seed, "push", "-q", app, "main")
}

// witness: internal/ops/git_brokered.go | git.OwnIgnoredRead(`"$at"`, `"$tip"`, `"$parted"`) → git.OwnIgnoredRead(`"$at"`, `"$at"`, `"$parted"`)
func TestBrokeredGit_GBIgnored_AnIgnoredFileStaysInTheCheckout(t *testing.T) {
	t.Parallel()
	origin, heads := ownEnvOrigin(t)
	for name, tt := range map[string]struct {
		call, file, body, advance string
	}{
		"merge":          {"merge --ff-only origin/one", "one.txt", "mine", ""},
		"pull":           {"pull --ff-only origin one", "one.txt", "mine", ""},
		"identical file": {"merge --ff-only origin/one", "one.txt", "one", "one"},
		"another file":   {"pull --ff-only origin one", "notes.txt", "mine", "one"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			gitIn(t, dir, "clone", "-q", "-b", "main", origin, ".")
			want := gitIn(t, dir, "rev-parse", "HEAD")
			putOwn(t, dir, ".git/info/exclude", tt.file+"\n")
			putOwn(t, dir, tt.file, tt.body)
			args, err := ParseBrokeredGitArgs(strings.Fields(tt.call))
			if err != nil {
				t.Fatal(err)
			}
			out, err := exec.CommandContext(t.Context(), "sh", "-c", BuildBrokeredGitCommand(dir, args)).CombinedOutput() //nolint:gosec // the broker's command over test paths
			if tt.advance != "" {
				want = heads[tt.advance]
				if err != nil {
					t.Errorf("%s failed: %v\n%s", tt.call, err, out)
				}
			} else if err == nil || strings.Count(string(out), tt.file) != 1 {
				t.Errorf("%s = %v, %q, want a refusal naming %s once", tt.call, err, out, tt.file)
			}
			if got := gitIn(t, dir, "rev-parse", "HEAD"); got != want {
				t.Errorf("HEAD = %s, want %s", got, want)
			}
			assertLabFiles(t, dir, map[string]string{tt.file: tt.body})
		})
	}
}

// Both sides hold commits of their own: git takes no fast-forward.
//
// witness: internal/ops/git_brokered.go | (*) kept=$at; parted=$none; → (*) kept=$(git merge-base "$at" "$tip"); parted=$kept;
// witness: internal/ops/git_brokered.go | || kept=$none; parted=$kept;; → || kept=$none; parted=$none;;
// witness: internal/ops/git_brokered.go | git config pull.rebase); → git config pull.none);
// witness: internal/ops/git_brokered.go | for c in $replays; → for c in $none;
// witness: internal/ops/git_brokered.go | "mFsX", "--message", → "mFsX",
// witness: internal/ops/git_brokered.go | strings.HasPrefix(l, a) → l == a
// witness: internal/ops/git_brokered.go | a[:1+strings.IndexAny(a[1:]+"s", "sXoSj")] → a
// witness: internal/ops/git_brokered.go | named := gitPositionals(args.Rest, "mFsX", → named := gitPositionals(args.Rest, "",
func TestBrokeredGit_GBDiverged_ARebaseAndAMergeStopAtAnIgnoredFile(t *testing.T) {
	t.Parallel()
	origin, _ := ownEnvOrigin(t)
	for name, tt := range map[string]struct {
		call, config string
		file         string
		stops        bool
	}{
		"rebase, a secret":           {"pull --rebase origin one", "", ".env", true},
		"rebase, a file":             {"pull --rebase origin one", "", "one.txt", true},
		"rebase, in short":           {"pull -qr origin one", "", "README", true},
		"rebase, by value":           {"pull --rebase=merges origin one", "", "README", true},
		"rebase, by settings":        {"pull origin one", "pull.rebase=true", "README", true},
		"merge pull, a secret":       {"pull --no-rebase origin one", "", ".env", true},
		"merge pull, a file":         {"pull --no-rebase --no-edit origin one", "", "one.txt", true},
		"merge, a secret":            {"merge --no-edit origin/one", "", ".env", true},
		"merge, a file":              {"merge -s ort -X ours -qm joined origin/one", "", "one.txt", true},
		"merge, no common history":   {"merge --allow-unrelated-histories -qm joined origin/apart", "", "one.txt", true},
		"merge, unchanged there":     {"merge -s ort -X ours -qm joined origin/one", "", "README", false},
		"merge pull, by value":       {"pull --rebase=false --no-edit origin one", "pull.rebase=true", "README", false},
		"merge, beside the other's":  {"merge --no-edit origin/one", "", "notes.txt", false},
		"rebase, beside the other's": {"pull --rebase origin one", "", "notes.txt", false},
		"rebase, held for a while":   {"pull --rebase origin one", "", "draft.txt", true},
		"merge, held for a while":    {"merge --no-edit origin/one", "", "draft.txt", false},
		"merge, a long message":      {"merge --message joined origin/one", "", "one.txt", true},
		"merge, a short start":       {"merge --mess joined --no-edit origin/one", "", "notes.txt", false},
		"merge pull, -X ours":        {"pull --no-rebase --no-edit -Xours origin one", "", "README", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			gitIn(t, dir, "clone", "-q", "-b", "main", origin, ".")
			gitIn(t, dir, "config", "user.name", "t")
			gitIn(t, dir, "config", "user.email", "t@example.com")
			if key, value, ok := strings.Cut(tt.config, "="); ok {
				gitIn(t, dir, "config", key, value)
			}
			apart := gitIn(t, dir, "commit-tree", "-m", "apart", "origin/one^{tree}")
			gitIn(t, dir, "update-ref", "refs/remotes/origin/apart", apart)
			// This side stopped tracking README, which the other left as it was.
			gitIn(t, dir, "rm", "-q", "README")
			putOwn(t, dir, "here.txt", "here")
			putOwn(t, dir, "draft.txt", "draft")
			gitIn(t, dir, "add", "here.txt", "draft.txt")
			gitIn(t, dir, "commit", "-q", "-m", "here")
			gitIn(t, dir, "rm", "-q", "draft.txt")
			gitIn(t, dir, "commit", "-q", "-m", "no draft")
			before := gitIn(t, dir, "rev-parse", "HEAD")
			putOwn(t, dir, ".git/info/exclude", tt.file+"\n")
			putOwn(t, dir, tt.file, "mine")
			args, err := ParseBrokeredGitArgs(strings.Fields(tt.call))
			if err != nil {
				t.Fatal(err)
			}
			out, err := exec.CommandContext(t.Context(), "sh", "-c", BuildBrokeredGitCommand(dir, args)).CombinedOutput() //nolint:gosec // the broker's command over test paths
			head := gitIn(t, dir, "rev-parse", "HEAD")
			switch {
			case tt.stops && (err == nil || head != before || !strings.Contains(string(out), "\n"+tt.file+"\n")):
				t.Errorf("%s = %v at %s, %q, want it stopped at %s naming %s", tt.call, err, head, out, before, tt.file)
			case !tt.stops && (err != nil || head == before || gitIn(t, dir, "show", "HEAD:one.txt") != "one"):
				t.Errorf("%s = %v at %s, %q, want both sides", tt.call, err, head, out)
			}
			assertLabFiles(t, dir, map[string]string{tt.file: "mine"})
		})
	}
}

// witness: internal/ops/git_brokered.go | elsewhereGuard + `git "$@" → elsewhereGuard + `git "$@" --tags
func TestBrokeredGit_GBFetch_APullKeepsItsOwnFetchOptions(t *testing.T) {
	t.Parallel()
	origin, _ := ownEnvOrigin(t)
	dir := t.TempDir()
	gitIn(t, dir, "clone", "-q", "-b", "main", origin, ".")
	gitIn(t, dir, "config", "fetch.prune", "true")
	gitIn(t, dir, "update-ref", "refs/remotes/origin/gone", "HEAD")
	gitIn(t, origin, "tag", "v9", "one")
	args, err := ParseBrokeredGitArgs(strings.Fields("pull --ff-only --no-tags --no-prune"))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(t.Context(), "sh", "-c", BuildBrokeredGitCommand(dir, args)).CombinedOutput(); err != nil { //nolint:gosec // the broker's command over test paths
		t.Fatalf("pull: %v: %s", err, out)
	}
	if got := gitIn(t, dir, "for-each-ref", "--format=%(refname)", "refs/tags", "refs/remotes/origin/gone"); got != "refs/remotes/origin/gone" {
		t.Errorf("after the pull the checkout holds %q, want the branch's name and no tag", got)
	}
}

// git before 2.35 writes a branch checked out in another worktree, and every
// git prunes one.
//
// witness: internal/ops/git_brokered.go | ($to|refs/$to|refs/heads/$to) → (none)
func TestBrokeredGit_GBWorktree_APullLeavesABranchCheckedOutElsewhere(t *testing.T) {
	t.Parallel()
	origin, heads := ownEnvOrigin(t)
	gitIn(t, origin, "branch", "topic", "one")
	dir := t.TempDir()
	gitIn(t, dir, "clone", "-q", "-b", "main", origin, ".")
	other := filepath.Join(t.TempDir(), "other")
	gitIn(t, dir, "worktree", "add", "-q", "-b", "topic", other, "origin/main")
	before := gitIn(t, other, "rev-parse", "HEAD")
	for _, call := range []string{
		"pull --ff-only origin topic:topic",
		"pull --ff-only origin main +refs/heads/topic:refs/heads/topic",
		"pull --prune --ff-only origin main refs/heads/gone*:refs/heads/t*",
	} {
		args, err := ParseBrokeredGitArgs(strings.Fields(call))
		if err != nil {
			t.Fatal(err)
		}
		out, err := exec.CommandContext(t.Context(), "sh", "-c", BuildBrokeredGitCommand(dir, args)).CombinedOutput() //nolint:gosec // the broker's command over test paths
		if err == nil || !strings.Contains(string(out), "topic is checked out at") || !strings.Contains(string(out), filepath.Base(other)+", and a pull") {
			t.Errorf("%s = %v, %q, want a refusal naming the other worktree", call, err, out)
		}
		if got := gitIn(t, other, "rev-parse", "HEAD"); got != before || before == heads["one"] {
			t.Errorf("%s: the other worktree's branch went from %s to %s", call, before, got)
		}
	}
	if got := gitIn(t, other, "status", "--porcelain"); got != "" {
		t.Errorf("the other worktree holds changes nobody made: %q", got)
	}
}

// A branch moves on once the pull's first fetch is served.
//
// witness: internal/ops/git_brokered.go | elsewhereGuard + `git "$@" || → elsewhereGuard + `git "$@" && git "$@" ||
func TestBrokeredGit_GBOnce_ACommitPushedMeanwhileIsNotMergedUnread(t *testing.T) {
	t.Parallel()
	origin, heads := ownEnvOrigin(t)
	for name, call := range map[string]string{
		"fast-forward": "pull --ff-only origin live",
		"rebase":       "pull --rebase origin live",
	} {
		dir, own := t.TempDir(), t.TempDir()
		gitIn(t, own, "clone", "-q", "--bare", origin, ".")
		gitIn(t, own, "branch", "live", "plain")
		gitIn(t, dir, "clone", "-q", "-b", "main", own, ".")
		putOwn(t, dir, ".env", "MINE=1\n")
		putOwn(t, own, "serve", "#!/bin/sh\ngit-upload-pack \"$@\"; r=$?; git -C "+ShellQuote(own)+" branch -f live one; exit $r\n")
		if err := os.Chmod(filepath.Join(own, "serve"), 0o755); err != nil {
			t.Fatal(err)
		}
		gitIn(t, dir, "config", "remote.origin.uploadpack", filepath.Join(own, "serve"))
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			args, err := ParseBrokeredGitArgs(strings.Fields(call))
			if err != nil {
				t.Fatal(err)
			}
			out, err := exec.CommandContext(t.Context(), "sh", "-c", BuildBrokeredGitCommand(dir, args)).CombinedOutput() //nolint:gosec // the broker's command over test paths
			if got := gitIn(t, dir, "rev-parse", "HEAD"); err != nil || got != heads["plain"] {
				t.Errorf("%s = %v at %s, %q, want it at %s", call, err, got, out, heads["plain"])
			}
			assertLabFiles(t, dir, map[string]string{".env": "MINE=1\n"})
		})
	}
}

// The app's own submodule and one inside it start tracking a file the person
// keeps ignored there.
//
// witness: internal/ops/git_brokered.go | (submodule) export → (none) export
// witness: internal/ops/git_brokered.go | (checkout) kept=$at; parted=$none; → (checkout) kept=$at; parted=$tip;
// witness: internal/ops/git_brokered.go | set -- -c submodule.recurse=false "$@" → set -- "$@"
func TestBrokeredGit_GBModuleOwn_AnIgnoredFileOfASubmoduleStays(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct{ call, in string }{
		"a submodule":                   {"pull --ff-only --recurse-submodules origin main", "sub"},
		"a submodule inside another":    {"pull --ff-only --recurse-submodules origin main", "sub/deep"},
		"a submodule, by a merge":       {"pull --no-rebase --recurse-submodules origin main", "sub"},
		"a submodule, rebasing":         {"pull --rebase --recurse-submodules origin main", "sub"},
		"a submodule inside, rebasing":  {"pull --rebase --recurse-submodules origin main", "sub/deep"},
		"a submodule, the checkout set": {"pull --ff-only origin main", "sub"},
		"inside, set by the call":       {"-c submodule.recurse=true pull --ff-only origin main", "sub/deep"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			at := func(p string) string { return filepath.Join(root, p) }
			allow := []string{"-c", "protocol.file.allow=always"}
			save := func(dir string) {
				gitIn(t, dir, "add", "-A")
				gitIn(t, dir, "commit", "-q", "-m", "save")
			}
			for _, repo := range []string{"deep", "sub", "app"} {
				if err := os.Mkdir(at(repo), 0o755); err != nil {
					t.Fatal(err)
				}
				gitIn(t, at(repo), "init", "-q", "-b", "main")
				putOwn(t, at(repo), "code.txt", "old")
			}
			save(at("deep"))
			gitIn(t, at("sub"), append(allow, "submodule", "--quiet", "add", at("deep"), "deep")...)
			save(at("sub"))
			gitIn(t, at("app"), append(allow, "submodule", "--quiet", "add", at("sub"), "sub")...)
			save(at("app"))
			gitIn(t, root, append(allow, "clone", "-q", "--recurse-submodules", at("app"), "copy")...)
			dir, module := at("copy"), at("copy/"+tt.in)
			gitIn(t, dir, "config", "submodule.recurse", "true")
			exclude := gitIn(t, module, "rev-parse", "--path-format=absolute", "--git-path", "info/exclude")
			if err := os.WriteFile(exclude, []byte("upload.txt\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			putOwn(t, module, "upload.txt", "mine")
			for _, repo := range []string{"deep", "sub", "app"} {
				inner := map[string]string{"sub": "deep", "app": "sub"}[repo]
				if inner != "" {
					gitIn(t, at(repo+"/"+inner), append(allow, "pull", "-q", "origin", "main")...)
				}
				if repo == filepath.Base(tt.in) {
					putOwn(t, at(repo), "upload.txt", "theirs")
				}
				putOwn(t, at(repo), "code.txt", "new")
				save(at(repo))
			}
			args, err := ParseBrokeredGitArgs(strings.Fields("-c protocol.file.allow=always " + tt.call))
			if err != nil {
				t.Fatal(err)
			}
			command := BuildBrokeredGitCommand(dir, args)
			out, err := exec.CommandContext(t.Context(), "sh", "-c", command).CombinedOutput()
			if err == nil || !strings.Contains(string(out), "\n"+tt.in+"/upload.txt\n") {
				t.Errorf("%s = %v, %q, want it stopped naming %s/upload.txt", tt.call, err, out, tt.in)
			}
			assertLabFiles(t, module, map[string]string{"upload.txt": "mine"})
			if err := os.Rename(filepath.Join(module, "upload.txt"), at("kept")); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.CommandContext(t.Context(), "sh", "-c", command).CombinedOutput(); err != nil {
				t.Fatalf("%s again = %v, %q", tt.call, err, out)
			}
			assertLabFiles(t, module, map[string]string{"upload.txt": "theirs", "code.txt": "new"})
		})
	}
}

// The check before a move runs whatever the call and the machine say, or
// nothing moves. main brings "one.txt", which the person keeps ignored.
//
// witness: internal/ops/git_brokered.go | mktemp -d /tmp/zcp-pull.XXXXXX → mktemp -d
// witness: internal/ops/git_brokered.go | "$watch/git" --exec-path > /dev/null || → true ||
// witness: internal/ops/git_brokered.go | [ -z "$dry" ] || exit 0; → case " $* " in (*' --dry-run '*) exit 0;; esac;
// witness: internal/ops/git_brokered.go | [ "$now" = "$was" ] || → true ||
// witness: internal/ops/git_brokered.go | if ref == "FETCH_HEAD" { → if ref == "" {
// witness: internal/ops/git_brokered.go | len(args.Rest) == 1 && slices.Contains([]string{"--abort", "--continue", "--quit", "--help", "-h"}, args.Rest[0]) → slices.Contains(args.Rest, "--abort")
func TestBrokeredGit_GBSure_NothingMovesUnchecked(t *testing.T) {
	t.Parallel()
	origin, heads := ownEnvOrigin(t)
	real := func(name string) string {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		return ShellQuote(path)
	}
	for name, tt := range map[string]struct {
		call        []string
		first, tool string
		script      string
		want        string
	}{
		"a temporary folder with a colon": {[]string{"pull", "--ff-only", "origin", "one"}, "", "mktemp",
			`[ $# -gt 1 ] && exec ` + real("mktemp") + ` "$@"; mkdir -p "$TMPDIR/x" && echo "$TMPDIR/x"`, "\none.txt\n"},
		"a check that cannot start":     {[]string{"pull", "--ff-only", "origin", "one"}, "", "chmod", "exit 0", "nothing was pulled"},
		"a dry run only in a value":     {[]string{"pull", "--ff-only", "--server-option=x --dry-run y", "origin", "one"}, "", "", "", "\none.txt\n"},
		"a fetch meanwhile":             {[]string{"pull", "--ff-only", "origin", "plain"}, "", "awk", real("awk") + ` "$@"; case "$*" in (*FETCH_HEAD*) git fetch -q origin one;; esac`, "Run the pull again"},
		"a merge of two fetched":        {[]string{"merge", "--no-edit", "FETCH_HEAD"}, "plain one", "", "", "\none.txt\n"},
		"a merge whose message says so": {[]string{"merge", "-m", "--abort", "origin/one"}, "", "", "", "\none.txt\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir, tools := t.TempDir(), t.TempDir()
			gitIn(t, dir, "clone", "-q", "-b", "main", origin, ".")
			putOwn(t, dir, ".git/info/exclude", "one.txt\n")
			putOwn(t, dir, "one.txt", "mine")
			if tt.first != "" {
				gitIn(t, dir, append([]string{"fetch", "-q", "origin"}, strings.Fields(tt.first)...)...)
			}
			if tt.tool != "" {
				putOwn(t, tools, tt.tool, "#!/bin/sh\n"+tt.script+"\n")
				if err := os.Chmod(filepath.Join(tools, tt.tool), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			args, err := ParseBrokeredGitArgs(tt.call)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "sh", "-c", BuildBrokeredGitCommand(dir, args)) //nolint:gosec // the broker's command over test paths
			cmd.Env = append(os.Environ(), "PATH="+tools+":"+os.Getenv("PATH"), "TMPDIR="+filepath.Join(tools, "a:b"),
				"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
			out, err := cmd.CombinedOutput()
			if tt.want != "" && (err == nil || !strings.Contains(string(out), tt.want)) {
				t.Errorf("%v = %v, %q, want it stopped saying %q", tt.call, err, out, tt.want)
			}
			if got := gitIn(t, dir, "rev-parse", "HEAD"); tt.want == "" && got != heads["plain"] {
				t.Errorf("%v = %v, %q at %s, want what was checked", tt.call, err, out, got)
			}
			assertLabFiles(t, dir, map[string]string{"one.txt": "mine"})
		})
	}
}

// A pull that appends merges what was fetched before it, and its check reads
// that too.
//
// witness: internal/ops/git_brokered.go | '$2 == "" {print $1}' → '$2 == "" {last=$1} END {print last}'
func TestBrokeredGit_GBAppend_APullMergesTheEarlierFetchToo(t *testing.T) {
	t.Parallel()
	origin, heads := ownEnvOrigin(t)
	for name, tt := range map[string]struct {
		call, first, own string
		want             []string
	}{
		"both merged":             {"pull --append --no-rebase --no-edit origin one", "plain", "", []string{"plain", "one"}},
		"in short":                {"pull -qa --no-rebase --no-edit origin one", "plain", "", []string{"plain", "one"}},
		"nothing fetched before":  {"pull --append --ff-only origin one", "", "", []string{"one"}},
		"a file the earlier took": {"pull --append --no-rebase --no-edit origin one", "plain", "plain.txt", nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			gitIn(t, dir, "clone", "-q", "-b", "main", origin, ".")
			gitIn(t, dir, "config", "user.name", "t")
			gitIn(t, dir, "config", "user.email", "t@example.com")
			if tt.first != "" {
				gitIn(t, dir, "fetch", "-q", "origin", tt.first)
			}
			if tt.own != "" {
				putOwn(t, dir, ".git/info/exclude", tt.own+"\n")
				putOwn(t, dir, tt.own, "mine")
			}
			args, err := ParseBrokeredGitArgs(strings.Fields(tt.call))
			if err != nil {
				t.Fatal(err)
			}
			out, err := exec.CommandContext(t.Context(), "sh", "-c", BuildBrokeredGitCommand(dir, args)).CombinedOutput() //nolint:gosec // the broker's command over test paths
			if stopped := err != nil; stopped != (tt.own != "") {
				t.Fatalf("%s = %v: %s", tt.call, err, out)
			}
			for _, branch := range tt.want {
				if got := gitIn(t, dir, "merge-base", "HEAD", heads[branch]); got != heads[branch] {
					t.Errorf("%s left %s out: %s", tt.call, branch, out)
				}
			}
			if tt.own != "" {
				assertLabFiles(t, dir, map[string]string{tt.own: "mine"})
			}
		})
	}
}

// TestBuildBrokeredGitCommand_ScrubsTraceAndAskpassEnv: before git runs, the
// remote command unsets every variable that would trace git's traffic, turn
// TLS checks off, prompt through an askpass program, point git at another
// repository, executable, ssh or proxy command, or load config from elsewhere,
// and runs git with terminal prompts off.
func TestBuildBrokeredGitCommand_ScrubsTraceAndAskpassEnv(t *testing.T) {
	t.Parallel()
	scrubbed := []string{
		"GIT_TRACE", "GIT_TRACE_PACKET", "GIT_TRACE_PACK_ACCESS", "GIT_TRACE_PERFORMANCE",
		"GIT_TRACE_SETUP", "GIT_TRACE_CURL", "GIT_TRACE_CURL_NO_DATA", "GIT_TRACE2",
		"GIT_TRACE2_EVENT", "GIT_TRACE2_PERF", "GIT_CURL_VERBOSE", "GIT_TRACE_REDACT",
		"GIT_SSL_NO_VERIFY", "GIT_SSL_CAINFO", "GIT_SSL_CAPATH",
		"GIT_ASKPASS", "SSH_ASKPASS",
		"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT",
		"GIT_EXEC_PATH", "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE",
		"GIT_SSH", "GIT_SSH_COMMAND", "GIT_PROXY_COMMAND",
		"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM",
		"http_proxy", "https_proxy", "HTTPS_PROXY", "ALL_PROXY", "all_proxy",
	}
	env := make([]string, 0, len(scrubbed)+1)
	for _, name := range scrubbed {
		env = append(env, name+"=planted-"+name)
	}
	env = append(env, "GIT_TERMINAL_PROMPT=1")
	command := BuildBrokeredGitCommand(t.TempDir(), BrokeredGitArgs{Subcommand: "status"})
	if script := binShScript(t, command); !strings.HasPrefix(strings.TrimPrefix(script, ownScopeStep(ownScopeGit)), "unset ") {
		t.Errorf("script = %q, want it to start by unsetting the scrubbed variables, once in its own scope", script)
	}
	out := runBuiltCommand(t, command, env...)
	_, gitEnv, ran := strings.Cut(out, "--env--")
	if !ran {
		t.Fatalf("git never ran; the command printed %q", out)
	}
	for _, name := range scrubbed {
		if strings.Contains(gitEnv, "\n"+name+"=") {
			t.Errorf("git saw %s; want it unset before git runs", name)
		}
	}
	if !strings.Contains(gitEnv, "\nGIT_TERMINAL_PROMPT=0\n") {
		t.Errorf("git env lacks GIT_TERMINAL_PROMPT=0:\n%s", gitEnv)
	}
}

// TestParseBrokeredGitArgs_RefusesWorktreeOverrides: before the subcommand,
// only `-c <key=value>` and `-C <dir>` with the cleaned dir an absolute path
// strictly below /tmp/ or /var/www/ are accepted; any other leading option, a -C anywhere
// else, and a call with no subcommand are refused. Everything after the
// subcommand is the subcommand's, passed as given.
func TestParseBrokeredGitArgs_RefusesWorktreeOverrides(t *testing.T) {
	t.Parallel()
	refused := [][]string{
		{"-C", "/", "status"},
		{"-C", "/var/www", "status"},
		{"-C", "/tmp", "status"},
		{"-C", "/tmp/", "status"},
		{"-C", "/tmp/../var/www", "status"},
		{"-C", "/tmp/wt-b/../../var/www", "status"},
		{"-C", "tmp/wt-b", "status"},
		{"-C", "wt-b", "status"},
		{"-C", "", "status"},
		{"-C"},
		{"-c"},
		{"-c", "", "status"},
		{"--git-dir=/var/www/.git", "status"},
		{"--git-dir", "/var/www/.git", "status"},
		{"--work-tree=/var/www", "status"},
		{"--work-tree", "/var/www", "status"},
		{"--exec-path=/tmp/x", "status"},
		{"--namespace=x", "status"},
		{"-p", "log"},
		{"--version"},
		{"--config-env=core.sshCommand=X", "fetch"},
		{"-C/tmp/wt-b", "status"},
		{},
		{""},
		{"-C", "/tmp/wt-b"},
		{"-c", "user.name=x"},
	}
	for _, args := range refused {
		if got, err := ParseBrokeredGitArgs(args); err == nil {
			t.Errorf("ParseBrokeredGitArgs(%q) = %+v, want refused", args, got)
		}
	}

	accepted := []struct {
		args []string
		want BrokeredGitArgs
	}{
		{[]string{"status"}, BrokeredGitArgs{Subcommand: "status"}},
		{[]string{"-C", "/tmp/wt-b", "log", "-1"}, BrokeredGitArgs{Dir: "/tmp/wt-b", Subcommand: "log", Rest: []string{"-1"}}},
		{[]string{"-C", "/var/www/api", "pull", "--rebase"}, BrokeredGitArgs{Dir: "/var/www/api", Subcommand: "pull", Rest: []string{"--rebase"}}},
		{[]string{"-C", "/tmp/wt-b/", "status"}, BrokeredGitArgs{Dir: "/tmp/wt-b", Subcommand: "status"}},
		{[]string{"-c", "user.name=x", "commit", "-F", "-"}, BrokeredGitArgs{Config: []string{"user.name=x"}, Subcommand: "commit", Rest: []string{"-F", "-"}}},
		{[]string{"worktree", "add", "--detach", "/tmp/wt-tracer", "HEAD"}, BrokeredGitArgs{Subcommand: "worktree", Rest: []string{"add", "--detach", "/tmp/wt-tracer", "HEAD"}}},
		{[]string{"log", "-C", "/", "--git-dir=x"}, BrokeredGitArgs{Subcommand: "log", Rest: []string{"-C", "/", "--git-dir=x"}}},
	}
	for _, tt := range accepted {
		got, err := ParseBrokeredGitArgs(tt.args)
		if err != nil {
			t.Errorf("ParseBrokeredGitArgs(%q) refused: %v", tt.args, err)
			continue
		}
		if got.Dir != tt.want.Dir || got.Subcommand != tt.want.Subcommand ||
			!slices.Equal(got.Config, tt.want.Config) || !slices.Equal(got.Rest, tt.want.Rest) {
			t.Errorf("ParseBrokeredGitArgs(%q) = %+v, want %+v", tt.args, got, tt.want)
		}
	}
}

// GB-CREWREAD — `zcp git <host> -C /var/www/.crew/<builder>` runs reading subcommands only, with no config, no --output and no lock on the builder's copy. Breaks: the Mate cannot see what its builder has made, or changes the copy under the builder's hands.
// witness: internal/ops/git_brokered.go | return parsed, parsed.checkCrewRead() → return parsed, nil
// witness: internal/ops/git_brokered.go | return []string{"--no-optional-locks"} → return []string{"--no-pager"}
// witness: internal/ops/git_brokered_relay.go | 	argv = append(argv, args.locks()...) → 	argv = append(argv, args.Config...)
func TestParseBrokeredGitArgs_GBCrewRead_ABuildersCopyIsOnlyRead(t *testing.T) {
	t.Parallel()
	const dir = "/var/www/.crew/ada"
	for _, call := range [][]string{{"status", "--short"}, {"log", "-1", "--oneline"}, {"diff", "origin/main"}, {"branch", "--show-current"}} {
		got, err := ParseBrokeredGitArgs(append([]string{"-C", dir}, call...))
		if want := append([]string{"--no-optional-locks", "-C", dir}, call...); err != nil || !slices.Equal(got.Argv(), want) {
			t.Errorf("%q = %q, %v, want %q", call, got.Argv(), err, want)
		}
		if relayed := buildRelayedGitCommand(dir, got, "n0nce", false, "https"); !strings.Contains(relayed, "--no-optional-locks") {
			t.Errorf("%q relayed = %q, want no optional locks", call, relayed)
		}
	}
	for _, call := range [][]string{
		{"-C", dir, "commit", "-m", "x"}, {"-C", dir, "checkout", "main"}, {"-C", dir, "branch", "-v", "next"},
		{"-C", dir, "diff", "--output=/tmp/x"}, {"-C", dir, "log", "--outp", "/tmp/x"},
		{"-C", dir, "-c", "core.fsmonitor=x", "status"}, {"-c", "core.fsmonitor=x", "-C", dir, "status"},
		{"-C", dir + "/../..", "status"}, {"-C", "/var/www/.crew", "status"},
	} {
		if got, err := ParseBrokeredGitArgs(call); err == nil {
			t.Errorf("%q = %+v, want refused", call, got)
		}
	}
}
