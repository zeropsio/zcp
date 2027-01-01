package ops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/platform"
)

// `zcp git <host> <git args…>` runs one git command inside the dev service
// host, over ssh, in that service's checkout — never in the zcp container
// and never on its sshfs mount of the service. Two git clients on one .git,
// one of them on the mount, misread and break the repository, and git run
// on the mount executes the dev service's hooks and config commands in the
// zcp container. The boundary is that git runs over ssh in that service;
// the argument rules and the environment scrub below are guardrails.

// SSHStdioRunner is the side of an SSH deployer that runs a remote command
// with the caller's own stdin, stdout and stderr wired to the session and no
// deadline of its own, returning the exit code ssh ended with; a nil stdin
// is the null device. It is an interface of its own, so every SSHDeployer
// fake stays as it is. platform.SystemSSHDeployer implements it.
type SSHStdioRunner interface {
	ExecSSHStdio(ctx context.Context, hostname, command string, stdin io.Reader, stdout, stderr io.Writer) (int, error)
}

var _ SSHStdioRunner = (*platform.SystemSSHDeployer)(nil)

const gitPull = "pull"

// BrokeredGitArgs is the git argv of one `zcp git` call, checked by
// ParseBrokeredGitArgs: the leading options it accepts, the subcommand, and
// everything after the subcommand as given.
type BrokeredGitArgs struct {
	// Config is each leading `-c <key=value>`, in order.
	Config []string
	// Dir is the leading `-C <dir>`, cleaned: an absolute path strictly below
	// /tmp/ (a dev-side worktree) or /var/www/ (a repository inside the
	// checkout, or a builder's copy, which is read only); "" for none.
	Dir string
	// Subcommand is the first argument that is no leading option.
	Subcommand string
	// Rest is everything after the subcommand — the subcommand's own.
	Rest []string
}

// Argv is git's arguments of the call.
func (args BrokeredGitArgs) Argv() []string {
	argv := make([]string, 0, 3+2*len(args.Config)+1+len(args.Rest))
	argv = append(argv, args.locks()...)
	if args.Dir != "" {
		argv = append(argv, "-C", args.Dir)
	}
	for _, c := range args.Config {
		argv = append(argv, "-c", c)
	}
	return args.appendCommand(argv)
}

// A merge, pull or rebase runs as git's own, its arguments as given; what it
// replaced of the person's is kept (keptFiles). The command-scoped alias runs in
// the worktree root with the same -C, config and credential helper as the
// command.
func (args BrokeredGitArgs) appendCommand(argv []string) []string {
	var body string
	switch args.Subcommand {
	case "merge", "rebase":
		body = keptFiles("git " + args.Subcommand + ` "$@"`)
	case gitPull:
		body = keptPull
	default:
		return append(append(argv, args.Subcommand), args.Rest...)
	}
	argv = append(argv, "-c", "alias.safe-"+args.Subcommand+"=!kept() {\n"+body+"\n}; kept", "safe-"+args.Subcommand)
	return append(argv, args.Rest...)
}

// keptFiles is the shell that runs move, a git command that rewrites the
// checkout in the shell's directory and has the shell's arguments, so that no
// file git replaced is gone after it, whatever way git took. Before it the files
// git does not track get a second name, a hard link: git replaces a file by a
// new one, so the old content stays under that name. After it each is compared
// with its place: one that stands is let go, one whose place is empty is put
// back unless git stopped in the middle, and one something else replaced stays
// in the repository's own folder under zcp-kept, and is named. What a call that
// was cut left behind, the next one finishes first.
//
// Every loose file is kept. A folder git tracks nothing in, like node_modules,
// may hold so many that it is kept only when a commit between the tips names a
// path in it, at it or above it, or when the tips cannot be told.
//
// A program that writes into a file, not over it, writes into both names: this
// holds for what git replaces.
func keptFiles(move string) string {
	// $0 is where the links go; the arguments are git's names of what it does
	// not track. A running app's file may go between the listing and its link.
	link := `put() { [ $# -gt 0 ] || return 0; mkdir -p "$0/$was" || exit 1
cp -al "$@" "$0/$was/" 2>/dev/null || cp -a "$@" "$0/$was/" 2>/dev/null || [ -z "$(find "$@" ! -type d -exec sh -c ` + ShellQuote(
		`for f do [ "$0/$f" -ef "$f" ] || [ -L "$0/$f" ] || cmp -s "$0/$f" "$f" || { [ ! -e "$f" ] && [ ! -L "$f" ]; } || echo "$f"; done`) + ` "$0" {} + 2>/dev/null)" ] || exit 1; }
first=1; was=; for f do [ -z "$first" ] || { set --; first=; }
f=${f%/}; case $f in (*/*) in=${f%/*};; (*) in=.;; esac
[ "$in" = "$was" ] || { put "$@"; set --; was=$in; }
set -- "$@" "./$f"; done; put "$@"`
	// It runs among the links; $0 is the checkout.
	compare := `for f do f=${f#./}; at=$0/$f
if [ -L "$f" ]; then [ -L "$at" ] && [ "$(readlink "$f")" = "$(readlink "$at")" ] && continue
elif [ ! -L "$at" ]; then [ "$f" -ef "$at" ] && continue; [ -f "$f" ] && [ -f "$at" ] && cmp -s "$f" "$at" && continue; fi
case $f in (*/*) in=${f%/*};; (*) in=.;; esac
if [ -z "$ZCP_BUSY" ] && [ ! -e "$at" ] && [ ! -L "$at" ] && mkdir -p "$0/$in" 2>/dev/null && mv "$f" "$at" 2>/dev/null; then continue; fi
mkdir -p "$ZCP_KEPT/$in" && mv "$f" "$ZCP_KEPT/$f"; done`
	// The listings are read by line: a newline in a name stands as \001 there.
	lines, names := `LC_ALL=C tr '\n\0' '\001\n'`, `LC_ALL=C tr '\001\n' '\n\0'`
	untracked := `git ls-files -o -z --directory`
	chosen := `LC_ALL=C awk -v all="$all" ` + ShellQuote(`FILENAME != "-" { f = tolower($0); at[f]; while (match(f, /\/[^\/]*$/)) { f = substr(f, 1, RSTART-1); over[f] }; next }
all == "" && /\/$/ { f = tolower(substr($0, 1, length($0)-1)); hit = f in over; do if (f in at) hit = 1; while (match(f, /\/[^\/]*$/) && (f = substr(f, 1, RSTART-1)) != ""); if (!hit) next }
{ print }`) + ` "$links/named" -`
	linked := ` | xargs -0 -n 500 sh -c ` + ShellQuote(link) + " "
	return `unset GIT_DIR GIT_WORK_TREE; export ZCP_TOP=$(pwd -P); gd=$(cd "$(git rev-parse --git-dir)" && pwd -P) || exit 1; kept=$gd/zcp-kept
finish() { export ZCP_KEPT="$kept/${1##*.}" ZCP_BUSY=; for f in MERGE_HEAD rebase-merge rebase-apply; do [ ! -e "$gd/$f" ] || ZCP_BUSY=1; done
[ ! -d "$1/files" ] || (cd "$1/files" && find . ! -type d -exec sh -c ` + ShellQuote(compare) + ` "$ZCP_TOP" {} +)
[ ! -d "$ZCP_KEPT" ] || { echo "Git took the place of files it did not track. What stands there now is the repository's, and an app reads that at its next start:"
(cd "$ZCP_KEPT" && find . ! -type d | sed 's|^\./|  |')
echo "The ones that stood there are kept in $ZCP_KEPT until somebody takes them. To put one back: cp -p '$ZCP_KEPT/<file>' '$ZCP_TOP/<file>'. Git tracks that path now, so do not commit a secret there."; } >&2
rm -rf "$1"; rmdir "$kept" 2>/dev/null; }
for old in "$kept"/.links.*; do p=$(cat "$old/pid" 2>/dev/null); [ ! -d "$old" ] || [ -e "$gd/index.lock" ] || { [ -n "$p" ] && [ "$p" != $$ ] && kill -0 "$p" 2>/dev/null; } || finish "$old"; done
all=
case "$* $(git config --get-regexp '^(pull\.(twohead|octopus)|branch\..*\.mergeoptions)$')" in (*subtree*) all=1;; esac
tips=$(for a in "$@" HEAD @{upstream} MERGE_HEAD; do case $a in (-) a=@{-1};; (--*=*) a=${a#*=};; esac; git rev-parse -q --verify "$a^{commit}" 2>/dev/null; done
grep -v not-for-merge "$gd/FETCH_HEAD" 2>/dev/null | cut -f1; cat "$gd"/rebase-*/onto "$gd"/rebase-*/orig-head 2>/dev/null)
base=; case " $* " in (*" --root "*) ;; (*) base=$(git merge-base --octopus --all $tips 2>/dev/null | sed 's/^/^/');; esac
keep() { (umask 077; mkdir -p "$kept") && links=$(mktemp -d "$kept/.links.XXXXXX") && echo $$ > "$links/pid" && mkdir "$links/files" || return 1
if [ -n "$all" ]; then : > "$links/named"; else git rev-list $tips $base > "$links/commits" && git diff-tree --stdin -r -m --root --no-commit-id --name-only -z < "$links/commits" | ` + lines + ` > "$links/named"; fi || return 1
` + untracked + ` > "$links/list" && ` + lines + ` < "$links/list" | ` + chosen + ` | ` + names + linked + `"$links/files" || return 1
[ ! -f .gitmodules ] || ZCP_LINKS=$links/files git submodule --quiet foreach --recursive ` + ShellQuote(untracked+linked+`"$ZCP_LINKS$(pwd -P | sed "s|^$(printf %s "$ZCP_TOP" | sed 's/[].[*^$\\|]/\\&/g')||")"`) + `; }
keep || { [ -z "$links" ] || rm -rf "$links"; echo "The files git does not track could not be kept in $kept, so nothing moved." >&2; exit 1; }
after() { code=$?; trap '' HUP INT TERM; finish "$links"; exit $code; }
trap after EXIT; trap 'exit 129' HUP; trap 'exit 130' INT; trap 'exit 143' TERM
` + move + `; exit $?`
}

// keptPull is the shell of a pull. git starts the parts of a pull by name from
// its exec path, here a folder whose one file runs those that move the checkout
// between keeping and comparing (keptFiles), when what was fetched is known.
// Where that folder cannot run, the whole pull runs so, every file kept. Into a
// checkout without a commit git itself writes over nothing.
//
// git before 2.35 writes a branch checked out in another worktree, and every git
// prunes one. That worktree's files did not move with it, so its branch is put
// back after the pull unless somebody moved it from there.
var keptPull = func() string {
	parts := "#!/bin/sh\nPATH=$ZCP_GIT_PATH; unset GIT_EXEC_PATH; case $1 in (merge|rebase|submodule) ;; (*) exec git \"$@\";; esac\n" + keptFiles(`git "$@"`)
	return `top=$(pwd -P); trees=$(git worktree list --porcelain); parts=$(mktemp -d /tmp/zcp-pull.XXXXXX 2>/dev/null)
after() { code=$?; trap '' HUP INT TERM; [ -z "$parts" ] || rm -rf "$parts"; tree=; was=
while IFS= read -r l; do case $l in ("worktree "*) tree=${l#worktree };; ("HEAD "*) was=${l#HEAD };; ("branch "*) b=${l#branch }
now=$(git rev-parse -q --verify "$b"); [ "$tree" != "$top" ] && [ "$now" != "$was" ] && [ -d "$tree" ] && [ -n "${was##0000000*}" ] || continue
[ -z "$now" ] || [ "$(git -C "$tree" log -g -1 --format=%H HEAD --)" != "$now" ] || continue
git update-ref "$b" "$was" && code=1 && echo "${b#refs/heads/} is checked out at $tree, so this pull left it where it was. Pull it in that folder." >&2;; esac; done <<END
$trees
END
exit $code; }
trap after EXIT; trap 'exit 129' HUP; trap 'exit 130' INT; trap 'exit 143' TERM
export ZCP_GIT_PATH="$PATH"
if [ -n "$parts" ] && printf '%s\n' ` + ShellQuote(parts) + ` > "$parts/git" && chmod +x "$parts/git" && "$parts/git" --version > /dev/null 2>&1
then GIT_EXEC_PATH=$parts git pull "$@"; else (` + strings.Replace(keptFiles(`git pull "$@"`), "all=\n", "all=1\n", 1) + `); fi; exit $?`
}()

// brokeredGitDirRoot is a tree a `-C` may name beside DevRepoRoot's: dev-side
// worktrees live below it, and the checkout itself is reached without -C.
const brokeredGitDirRoot = "/tmp/"

// brokeredGitCrewRoot holds the copies the Mate's builders work in, one
// folder each. The Mate reads their state there and changes nothing.
const brokeredGitCrewRoot = DevRepoRoot + "/.crew/"

// brokeredGitCrewReads are the git subcommands that only read, whatever
// follows them but --output, which writes a file.
var brokeredGitCrewReads = []string{
	"blame", "cat-file", "describe", "diff", "diff-files", "diff-index", "diff-tree", "for-each-ref", "log", "ls-files", "ls-tree",
	"merge-base", "name-rev", "rev-list", "rev-parse", "shortlog", "show", "show-ref", "status",
}

// locks is git's option that keeps a read of a copy its builder works in from
// taking that copy's locks; none for any other call.
func (args BrokeredGitArgs) locks() []string {
	if args.readsCrew() {
		return []string{"--no-optional-locks"}
	}
	return nil
}

// OtherCheckout is whether the call's -C names a checkout of its own, a
// worktree or a builder's copy. A folder below /var/www is the host's own.
func (args BrokeredGitArgs) OtherCheckout() bool {
	return strings.HasPrefix(args.Dir, brokeredGitDirRoot) || args.readsCrew()
}

func (args BrokeredGitArgs) readsCrew() bool {
	return strings.HasPrefix(args.Dir, brokeredGitCrewRoot)
}

// checkCrewRead refuses a call in a builder's copy that may write there. -c
// is refused with it: a config can name a program git runs.
func (args BrokeredGitArgs) checkCrewRead() error {
	reads := slices.Contains(brokeredGitCrewReads, args.Subcommand) ||
		args.Subcommand == "branch" && slices.Equal(args.Rest, []string{"--show-current"})
	// git takes any unambiguous start of --output.
	writes := slices.ContainsFunc(args.Rest, func(arg string) bool {
		return strings.HasPrefix(arg, "--ou") && arg != "--ours"
	})
	if !args.readsCrew() || reads && !writes && len(args.Config) == 0 {
		return nil
	}
	return fmt.Errorf("a builder's copy (%s) is only read: %s, and branch --show-current, with no -c and no --output; its builder makes the changes there", args.Dir, strings.Join(brokeredGitCrewReads, ", "))
}

// ParseBrokeredGitArgs checks the git argv of a `zcp git` call. Before the
// subcommand only `-c <key=value>` and a single `-C <dir>` are accepted, the
// dir cleaned and strictly below /tmp/ or /var/www/, a builder's copy only for
// a reading subcommand (checkCrewRead); every other leading option
// (--git-dir, --work-tree, --exec-path, …) is refused, and so is a call with
// no subcommand. What follows the subcommand is the subcommand's and is not
// read.
func ParseBrokeredGitArgs(args []string) (BrokeredGitArgs, error) {
	var parsed BrokeredGitArgs
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-c":
			if i+1 >= len(args) || args[i+1] == "" {
				return BrokeredGitArgs{}, errors.New("-c needs a <key>=<value> after it")
			}
			i++
			parsed.Config = append(parsed.Config, args[i])
		case arg == "-C":
			if i+1 >= len(args) {
				return BrokeredGitArgs{}, errors.New("-C needs a directory under /tmp/ or " + DevRepoRoot + "/ after it")
			}
			if parsed.Dir != "" {
				return BrokeredGitArgs{}, errors.New("-C may be given once")
			}
			i++
			dir, err := brokeredGitDir(args[i])
			if err != nil {
				return BrokeredGitArgs{}, err
			}
			parsed.Dir = dir
		case strings.HasPrefix(arg, "-"):
			return BrokeredGitArgs{}, fmt.Errorf("%q is refused before the subcommand: only -c <key>=<value> and -C <dir under /tmp/ or %s/> are accepted there", arg, DevRepoRoot)
		case arg == "":
			return BrokeredGitArgs{}, errors.New("no git subcommand given")
		default:
			parsed.Subcommand = arg
			if rest := args[i+1:]; len(rest) > 0 {
				parsed.Rest = rest
			}
			return parsed, parsed.checkCrewRead()
		}
	}
	return BrokeredGitArgs{}, errors.New("no git subcommand given")
}

// brokeredGitDir is dir cleaned, when it is an absolute path strictly below
// /tmp/ — a dev-side worktree — or below /var/www/, and refuses anything else:
// /var/www, the copies' own folder, /, /tmp itself, a relative path, or one that climbs out with "..".
func brokeredGitDir(dir string) (string, error) {
	clean := path.Clean(dir)
	if !path.IsAbs(dir) || (!strings.HasPrefix(clean, brokeredGitDirRoot) && (!strings.HasPrefix(clean, DevRepoRoot+"/") || clean+"/" == brokeredGitCrewRoot)) {
		return "", fmt.Errorf("-C %q is refused: only an absolute path below %s (a worktree of the checkout) or %s/ (a repository inside it, or a builder's copy, only read) is accepted; the checkout itself is reached without -C", dir, brokeredGitDirRoot, DevRepoRoot)
	}
	return clean, nil
}

// brokeredGitScrubbedEnv are the variables the remote command unsets before
// git runs: tracing that would print git's traffic (credentials included),
// TLS checks turned off or pointed elsewhere, askpass prompters, overrides of
// which repository, executable, ssh or proxy command git uses, config read
// from elsewhere or injected through the environment, and curl's proxies.
// A guardrail, not the boundary: the dev service's shell startup runs before
// the command.
const brokeredGitScrubbedEnv = "" +
	"GIT_TRACE GIT_TRACE_PACKET GIT_TRACE_PACK_ACCESS GIT_TRACE_PACKFILE " +
	"GIT_TRACE_PERFORMANCE GIT_TRACE_SETUP GIT_TRACE_SHALLOW GIT_TRACE_REFS " +
	"GIT_TRACE_FSMONITOR GIT_TRACE_CURL GIT_TRACE_CURL_NO_DATA " +
	"GIT_TRACE2 GIT_TRACE2_EVENT GIT_TRACE2_PERF GIT_TRACE2_BRIEF " +
	"GIT_TRACE2_EVENT_NESTING GIT_TRACE2_CONFIG_PARAMS GIT_TRACE2_ENV_VARS " +
	"GIT_CURL_VERBOSE GIT_TRACE_REDACT " +
	"GIT_SSL_NO_VERIFY GIT_SSL_CAINFO GIT_SSL_CAPATH GIT_SSL_CERT " +
	"GIT_SSL_KEY GIT_SSL_CERT_PASSWORD_PROTECTED GIT_SSL_VERSION GIT_SSL_CIPHER_LIST " +
	"GIT_ASKPASS SSH_ASKPASS SSH_ASKPASS_REQUIRE " +
	"GIT_EXEC_PATH GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_COMMON_DIR " +
	"GIT_OBJECT_DIRECTORY GIT_ALTERNATE_OBJECT_DIRECTORIES " +
	"GIT_SSH GIT_SSH_COMMAND GIT_PROXY_COMMAND " +
	"GIT_CONFIG_GLOBAL GIT_CONFIG_SYSTEM GIT_CONFIG_PARAMETERS GIT_CONFIG_COUNT " +
	"http_proxy HTTP_PROXY https_proxy HTTPS_PROXY ALL_PROXY all_proxy NO_PROXY no_proxy"

// BuildBrokeredGitCommand is the remote command of a `zcp git` call: a
// script that moves its shell into a scope of its own (ownScopeStep: a hook
// runs the repository's checks), unsets the scrubbed variables, changes into dir — the checkout
// — and execs git with terminal prompts off, each argument through
// ShellQuote, so every byte the caller gave reaches git as data. sshd hands
// the command to the service user's login shell (bash on one image, busybox
// ash on alpine), so the script runs under /bin/sh, ShellQuoted whole as its
// one -c argument: the login shell only splits those three words.
func BuildBrokeredGitCommand(dir string, args BrokeredGitArgs) string {
	var b strings.Builder
	b.WriteString(ownScopeStep(ownScopeGit))
	b.WriteString("unset ")
	b.WriteString(brokeredGitScrubbedEnv)
	b.WriteString("; cd ")
	b.WriteString(ShellQuote(dir))
	b.WriteString(" && GIT_TERMINAL_PROMPT=0 exec git")
	for _, a := range args.Argv() {
		b.WriteByte(' ')
		b.WriteString(ShellQuote(a))
	}
	return "/bin/sh -c " + ShellQuote(b.String())
}

// sshTransportExit is the exit code ssh itself ends with when it fails —
// cannot connect, cannot authenticate, loses the connection.
const sshTransportExit = 255

// RunBrokeredGit runs git with args in host's checkout at dir over ssh, the
// caller's stdout and stderr passed through, and returns git's exit code.
// The caller's stdin reaches ssh only when the argv makes git read it
// (BrokeredGitReadsStdin, the rule a relayed call forwards by); any other
// call hands ssh none, so its remote reads nothing and a caller reading its
// stdin on — a loop over hosts — keeps it. When no git verdict came back —
// ssh ended with its own 255, could not run, or ctx stopped it — it returns
// an error saying so, with exit code 255 (or -1 when ssh did not end by
// itself). A stopped call's remote git may still be running; whatever lock
// it holds clears when it finishes.
func RunBrokeredGit(ctx context.Context, ssh SSHStdioRunner, host, dir string, args BrokeredGitArgs, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if !BrokeredGitReadsStdin(args) {
		stdin = nil
	}
	exit, err := ssh.ExecSSHStdio(ctx, host, BuildBrokeredGitCommand(dir, args), stdin, stdout, stderr)
	if err != nil {
		return exit, fmt.Errorf("run git over ssh: %w", err)
	}
	if exit == sshTransportExit {
		return exit, fmt.Errorf("ssh to %s failed (%w): the message above is ssh's own, not git's answer", host, platform.ExitStatusError(exit))
	}
	return exit, nil
}
