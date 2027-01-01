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

// A fast-forward pull asked to recurse, by an option or the checkout's own
// settings, leaves each submodule on the commit the new revision names.
//
// witness: internal/ops/git_brokered.go | keptFiles(`git "$@"`) → keptFiles(`[ "$1" = submodule ] || git "$@"`)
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

// git before 2.35 writes a branch checked out in another worktree, and every
// git prunes one.
//
// witness: internal/ops/git_brokered.go | [ "$now" != "$was" ] && [ -d → false && [ -d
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
		if err == nil || !strings.Contains(string(out), "topic is checked out at") || !strings.Contains(string(out), filepath.Base(other)+", so this pull left it") {
			t.Errorf("%s = %v, %q, want the other worktree named", call, err, out)
		}
		if got := gitIn(t, other, "rev-parse", "HEAD"); got != before || before == heads["one"] {
			t.Errorf("%s: the other worktree's branch went from %s to %s", call, before, got)
		}
	}
	if got := gitIn(t, other, "status", "--porcelain"); got != "" {
		t.Errorf("the other worktree holds changes nobody made: %q", got)
	}
}

// The app's own submodule and one inside it start tracking a file the person
// keeps ignored there.
//
// witness: internal/ops/git_brokered.go | [ ! -f .gitmodules ] → [ -f .gitmodules ]
func TestBrokeredGit_GBModuleOwn_AFileASubmoduleReplacedIsKept(t *testing.T) {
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
			if err != nil {
				t.Fatalf("%s = %v, %q", tt.call, err, out)
			}
			assertKeptFile(t, dir, tt.in+"/upload.txt", "mine", string(out))
			assertLabFiles(t, module, map[string]string{"upload.txt": "theirs", "code.txt": "new"})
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
