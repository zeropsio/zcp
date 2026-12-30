package ops

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/zeropsio/zcp/internal/ops/git"
)

// workContentArgs bounds the paths of one command: a container's shell takes
// one argument of at most 128 KiB, and ssh hands it the command as one.
const workContentArgs = 60 << 10

// workContent prints what w's paths, commits and stashes hold right now, for
// the discard mark alone (discardMark): a file saved again, or one more commit,
// changes it, also where the list of names stays the same.
func workContent(ctx context.Context, ssh git.SSHExecutor, host string, w unsavedWork) (string, error) {
	var commands []string
	if w.unpushed > 0 {
		commands = append(commands, leaseUnsavedCommits("rev-list"))
		commands = append(commands, unsavedTags)
	}
	if len(w.stashes) > 0 {
		commands = append(commands, leaseGitRead+shellQuote(LeaseWorkDir)+" stash list --format=%H")
	}
	if slices.ContainsFunc(w.files, func(line string) bool { return !strings.HasPrefix(line, "?? ") }) {
		commands = append(commands, eachCheckout(shellQuote(LeaseWorkDir), stagedContent))
	}
	commands = append(commands, contentCommands(w.changedPaths(), changedContent)...)
	commands = append(commands, contentCommands(w.ignoredPaths(), ignoredContent)...)
	var content strings.Builder
	for _, command := range commands {
		out, err := ssh.ExecSSH(ctx, host, command)
		if err != nil {
			return "", fmt.Errorf("read what the unsaved work contains: %w", err)
		}
		content.Write(out)
	}
	return content.String(), nil
}

// unsavedTags prints what each tag's name points at: an annotated tag is an
// object of its own, so its text can change where its commit stays.
const unsavedTags = leaseGitRead + "'" + LeaseWorkDir + "' for-each-ref --format='%(objectname) %(refname)' refs/tags"

// stagedContent prints what the index of the checkout at $tree holds beyond its
// commit, each file by its hash: a staged version can differ from the file on
// disk, or outlive it.
const stagedContent = `
GIT_OPTIONAL_LOCKS=0 git -C "$tree" diff --cached --raw --no-abbrev --no-renames --no-ext-diff || exit 1`

// changedPaths are the files and folders w's status lines name, each from
// LeaseWorkDir or absolute. A line that names none is part of the mark as it
// reads.
func (w unsavedWork) changedPaths() []string {
	var paths []string
	for _, line := range w.files {
		if len(line) < 4 || line[2] != ' ' {
			continue
		}
		old, renamed, isRename := strings.Cut(line[3:], " -> ")
		old = statusPath(old)
		paths = append(paths, old)
		if !isRename {
			continue
		}
		renamed = statusPath(renamed)
		if !path.IsAbs(old) {
			paths = append(paths, renamed)
			continue
		}
		// In a linked worktree only the old name carries the worktree's path:
		// the new one stands under one of the folders above it.
		for dir := path.Dir(old); dir != "/"; dir = path.Dir(dir) {
			paths = append(paths, dir+"/"+renamed)
		}
	}
	return paths
}

func (w unsavedWork) ignoredPaths() []string {
	paths := make([]string, 0, len(w.ignored))
	for _, entry := range w.ignored {
		paths = append(paths, statusPath(entry))
	}
	return paths
}

// statusPath is a path as git status prints it, without the quotes it puts
// around one with a space or a control character; in a linked worktree they
// follow the worktree's own path.
func statusPath(printed string) string {
	if at := strings.IndexByte(printed, '"'); at >= 0 && (at == 0 || printed[at-1] == '/') {
		if plain, err := strconv.Unquote(printed[at:]); err == nil {
			printed = printed[:at] + plain
		}
	}
	if !path.IsAbs(printed) {
		return "./" + printed
	}
	return printed
}

// contentCommands run read over paths, each command within workContentArgs.
func contentCommands(paths []string, read string) []string {
	var commands []string
	var args strings.Builder
	closeCommand := func() {
		if args.Len() > 0 {
			commands = append(commands, "cd "+shellQuote(LeaseWorkDir)+" || exit 1\nset --"+args.String()+"\n"+contentStat+read)
			args.Reset()
		}
	}
	for _, p := range paths {
		quoted := " " + shellQuote(p)
		if args.Len()+len(quoted) > workContentArgs {
			closeCommand()
		}
		args.WriteString(quoted)
	}
	closeCommand()
	return commands
}

// contentStat defines stamp, which prints the size, the time of the last write
// and the name of each file it is given, and inside, the same of every file
// under a folder; installed packages are nobody's work.
const contentStat = `if stat -c %s / >/dev/null 2>&1; then
	stamp() { stat -c '%s %y %n' -- "$@"; }
	inside() { find "$1" -name node_modules -prune -o ! -type d -exec stat -c '%s %y %n' -- {} +; }
else
	stamp() { stat -f '%z %Fm %N' -- "$@"; }
	inside() { find "$1" -name node_modules -prune -o ! -type d -exec stat -f '%z %Fm %N' -- {} +; }
fi
folder() { listed=$(inside "$1") || exit 1; printf '%s\n' "$listed" | LC_ALL=C sort; }
`

// changedContent prints each path's content: git's hash of a file, where a
// symlink points, the files of an untracked folder by size and time.
const changedContent = `for p do
	shift
	if [ -L "$p" ]; then printf '%s -> %s\n' "$p" "$(readlink "$p")"
	elif [ -d "$p" ]; then folder "$p"
	elif [ -f "$p" ] && [ -r "$p" ]; then set -- "$@" "$p"
	elif [ -e "$p" ]; then stamp "$p" || exit 1
	else printf 'gone %s\n' "$p"; fi
done
[ $# = 0 ] || git hash-object --no-filters -- "$@"`

// ignoredContent prints size and time alone: what git ignores is often a
// database or an upload too big to read for a mark.
const ignoredContent = `for p do
	if [ -d "$p" ] && [ ! -L "$p" ]; then folder "$p"
	elif [ -e "$p" ] || [ -L "$p" ]; then stamp "$p" || exit 1
	else printf 'gone %s\n' "$p"; fi
done`
