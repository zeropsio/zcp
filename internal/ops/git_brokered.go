package ops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/ops/git"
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

// A merge or pull runs as git's own, its arguments as given, behind a check
// that stops it before it writes over a file git does not bring back. The
// command-scoped alias runs in the worktree root with the same -C, config and
// credential helper as the command.
func (args BrokeredGitArgs) appendCommand(argv []string) []string {
	body := ""
	switch args.Subcommand {
	case "merge":
		body = args.guardedMerge()
	case gitPull:
		body = args.watchedPull()
	}
	if body == "" {
		return append(append(argv, args.Subcommand), args.Rest...)
	}
	argv = append(argv, "-c", "alias.safe-"+args.Subcommand+"=!guarded() { "+body+" \"$@\"; }; guarded", "safe-"+args.Subcommand)
	return append(argv, args.Rest...)
}

// guardedMerge is the shell that checks the commits a merge names, then
// starts it; "" for a call that needs no check.
func (args BrokeredGitArgs) guardedMerge() string {
	// Each of them stands alone; among others it is a value, as a message is.
	if len(args.Rest) == 1 && slices.Contains([]string{"--abort", "--continue", "--quit", "--help", "-h"}, args.Rest[0]) {
		return ""
	}
	named := gitPositionals(args.Rest, "mFsX", "--message", "--file", "--strategy", "--strategy-option", "--into-name", "--cleanup")
	if len(named) == 0 {
		named = []string{"@{upstream}"}
	}
	refs := make([]string, 0, len(named))
	for _, ref := range named {
		if ref == "-" {
			ref = "@{-1}"
		}
		if ref == "FETCH_HEAD" {
			refs = append(refs, "$("+fetched+")")
			continue
		}
		refs = append(refs, ShellQuote(ref))
	}
	return "how=; " + ownFilesGuard(strings.Join(refs, " ")) + "git merge"
}

// watchedPull is the shell that starts a pull whose own git commands are
// watched; "" for a call that needs no check. git starts each part of a pull
// by its name from its exec path, here a folder whose one file is the watch:
// it checks the commits the pull's fetch brought before the pull reads them,
// and in a submodule the commit before git moves to it. A second fetch for
// the check would let a push that lands between the two through unread.
// What the pull then moves to must be what was checked: another fetch here
// may have written FETCH_HEAD meanwhile. In a submodule each move is its own,
// so git visits the next level through the check too.
func (args BrokeredGitArgs) watchedPull() string {
	if slices.Contains(args.Rest, "--help") || slices.Contains(args.Rest, "-h") {
		return ""
	}
	how := `how=$(git config "branch.$(git symbolic-ref -q --short HEAD).rebase" || git config pull.rebase); `
	for _, a := range args.Rest {
		value, valued := strings.CutPrefix(a, "--rebase=")
		switch {
		case a == "--no-rebase":
			how = "how=; "
		case valued:
			how = "how=" + ShellQuote(value) + "; "
		// -r may stand among other letters, before one that takes a value.
		case strings.HasPrefix(a, "--reb"), !strings.HasPrefix(a, "--") && strings.HasPrefix(a, "-") &&
			strings.Contains(a[:1+strings.IndexAny(a[1:]+"s", "sXoSj")], "r"):
			how = "how=true; "
		}
	}
	watch := `PATH=$ZCP_GIT_PATH; unset GIT_EXEC_PATH; case $ZCP_GIT_IN$1 in ` +
		`(fetch) ` + elsewhereGuard + `git "$@" || exit $?; [ -z "$dry" ] || exit 0; in=; ` + how +
		`refs=$(` + fetched + `) && printf '%s\n' "$refs" > "$ZCP_GIT_WATCH/checked" || exit 1; ` + ownFilesGuard("$refs") + `exit 0;; ` +
		`(merge|rebase) was=$(cat "$ZCP_GIT_WATCH/checked") || exit 1; if [ "$1" = merge ]; then now=$(` + fetched + `) || exit 1; else now=; for a do [ "$now" != --onto ] || { now=$a; break; }; now=$a; done; fi; ` +
		`[ "$now" = "$was" ] || { echo 'Another fetch ran here during this pull, and what it brought is not checked. Run the pull again.' >&2; exit 1; };; ` +
		`(submodule) export ZCP_GIT_IN="$(pwd -P)/ ";; ` +
		`(*' checkout'|*' merge'|*' rebase') in=$(pwd -P)/; in=${in#"${ZCP_GIT_IN% }"}; for refs; do :; done; ` +
		`case $1 in (checkout) how=checkout;; (merge) how=;; (*) how=true;; esac; ` + ownFilesGuard(`"$refs"`) + `set -- -c submodule.recurse=false "$@";; esac; ` +
		`[ -z "$ZCP_GIT_IN" ] || [ "$1" = --exec-path ] || export GIT_EXEC_PATH="$ZCP_GIT_WATCH"; exec git "$@"`
	// git splits its exec path at a colon, and runs its own git where the
	// check can't run, so the folder's place is fixed and the check tried.
	return `watch=$(mktemp -d /tmp/zcp-pull.XXXXXX) || exit 1; trap 'rm -rf "$watch"' EXIT; trap 'exit 129' HUP; trap 'exit 130' INT; trap 'exit 143' TERM; ` +
		`printf '%s\n' '#!/bin/sh' ` + ShellQuote(watch) + ` > "$watch/git" && chmod +x "$watch/git" || exit 1; ` +
		`ZCP_GIT_PATH=$PATH ZCP_GIT_IN= "$watch/git" --exec-path > /dev/null || { echo 'The check that runs before a pull cannot start in /tmp, so nothing was pulled.' >&2; exit 1; }; ` +
		`ZCP_GIT_PATH=$PATH ZCP_GIT_WATCH=$watch ZCP_GIT_IN= git --exec-path="$watch" pull`
}

// fetched is the shell that prints the commits the last fetch brought to merge.
const fetched = `file=$(git rev-parse --git-path FETCH_HEAD) && awk -F '\t' '$2 == "" {print $1}' "$file"`

// elsewhereGuard is the shell that reads the arguments of a pull's fetch. It
// takes away the option by which a pull lets its fetch write over a branch
// that is checked out, which the pull makes good in this folder alone, and
// stops a fetch that would write or prune one checked out in a worktree: git
// before 2.35 looks at this folder's only, and no git when it prunes. $dry is
// set for a dry run.
const elsewhereGuard = `dry=; repo=; for a do shift; case $a in (--update-head-ok) continue;; (--dry-run) dry=1;; (-*) ;; ` +
	`(*) if [ -z "$repo" ]; then repo=1; else case $a in (*:?*) to=${a##*:}; for b in $(git worktree list --porcelain | sed -n 's/^branch //p'); do ` +
	`case $b in ($to|refs/$to|refs/heads/$to) echo "${b#refs/heads/} is checked out at $(git worktree list --porcelain | awk -v b="$b" '/^worktree /{w=substr($0,10)} $0 == "branch " b {print w; exit}'), and a pull writes no branch that is checked out. Pull it in that folder." >&2; exit 1;; esac; done;; esac; fi;; esac; ` +
	`set -- "$@" "$a"; done; `

// ownFilesGuard is the shell that stops a move to each of refs, words of the
// shell, where git would write over a file it does not bring back. $how says
// the move: a rebase, as git's pull.rebase does, a checkout, or "" for a
// merge. $in is the folder its files' names are told from. A merge leaves a
// file as it stands where the other side did not change it since the two
// parted. A rebase first writes the other side's every file, then what each
// of this side's commits changed, a file a later one took away again among
// them.
func ownFilesGuard(refs string) string {
	return `none=$(git hash-object -t tree /dev/null) && at=$(git rev-parse -q --verify HEAD || echo "$none") || exit 1; ` +
		`for ref in ` + refs + `; do tip=$(git rev-parse --verify --end-of-options "$ref^{commit}") || exit 1; ` +
		`replays=; case $how in (''|false|False|[Nn]o|[Oo]ff|0) kept=$(git merge-base "$at" "$tip" 2>/dev/null) || kept=$none; parted=$kept;; (checkout) kept=$at; parted=$none;; ` +
		`(*) kept=$at; parted=$none; [ "$at" = "$none" ] || replays=$(git rev-list "$tip..$at") || exit 1;; esac; ` +
		`own=$(` + git.OwnSecretsRead("$kept", "$tip") + `) && lost=$(` + git.OwnIgnoredRead(`"$at"`, `"$tip"`, `"$parted"`) + `) || exit 1; ` +
		`lost=$lost$(for c in $replays; do parted=$(git rev-parse -q --verify "$c^" || echo "$none"); echo; ` + git.OwnIgnoredRead(`"$at"`, `"$c"`, `"$parted"`) + ` || exit 1; done) || exit 1; ` +
		`if [ -n "$own$lost" ]; then printf '%s\n' 'Move these local files outside the checkout before retrying: git would write over them.' >&2; ` +
		`printf '%s\n' "$own" "$lost" | sed -n 's/^[^:]*://p' | sort -u | while IFS= read -r f; do printf '%s%s\n' "$in" "$f"; done >&2; exit 1; fi; done; `
}

// gitPositionals are the arguments of a git subcommand that are neither
// options nor an option's value: short names the one-letter options that take
// one, long the others. A one-letter option's value may be attached, and git
// takes the start of a long name.
func gitPositionals(rest []string, short string, long ...string) []string {
	var found []string
	for i := 0; i < len(rest); i++ {
		a := rest[i]
		switch {
		case a == "--":
			return append(found, rest[i+1:]...)
		case a == "-" || !strings.HasPrefix(a, "-"):
			found = append(found, a)
		case strings.HasPrefix(a, "--"):
			if slices.ContainsFunc(long, func(l string) bool { return strings.HasPrefix(l, a) }) {
				i++
			}
		// -S and -j take only an attached value.
		case strings.IndexAny(a, short) == len(a)-1 && !strings.ContainsAny(a, "Sj"):
			i++
		}
	}
	return found
}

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
