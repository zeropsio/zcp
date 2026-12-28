package git

import (
	"strings"

	"github.com/zeropsio/zcp/internal/topology"
)

// secretHookMark opens the second line of zcp's pre-commit hook, before the
// cksum of the lines after it. A hook without a mark, or whose sum differs, is
// a person's.
const (
	secretHookMark = "# zcp "
	// keyHookMark is the mark in a lease's copy, which a dev service's hook
	// never replaces.
	keyHookMark = "# zcp-lease "
)

// secretHook is the pre-commit hook below its mark, for new files that hold
// secrets (topology.NewSecretFiles). It changes the index alone, a refusal leaves
// that as it was too, and a commit it cannot check goes on. A file that the other
// side of a merge, a cherry-pick, a revert or a rebase holds is no new one.
func secretHook(env bool) string {
	diffs := make([]string, 0, 5)
	for _, diff := range topology.NewSecretFiles(env) {
		diffs = append(diffs, "new "+shellQuoteAll(diff))
	}
	return `# Leaves new files that hold secrets out of a commit. The installer of
# husky 4 writes its hook over one that names it, and skips any other.
pass() {
	echo "zcp could not leave secret files out of this commit, so it goes on as it is: $1 failed" >&2
	exit 0
}
new() {
	git -c core.quotePath=false ` + topology.NewSecretDiff + ` --raw --no-abbrev "$@"
}
files=$(` + strings.Join(diffs, " && ") + `) || pass 'git diff'
files=$(printf '%s\n' "$files" | sort -u -k 5) || pass sort
sides=
for side in MERGE_HEAD CHERRY_PICK_HEAD REVERT_HEAD^ REBASE_HEAD; do
	! git rev-parse -q --verify "$side" >/dev/null 2>&1 || sides="$sides $side"
done
left=
said=
while IFS= read -r entry; do
	file=${entry#*	}
	[ -n "$file" ] || continue
	for side in $sides; do
		[ -z "$(git ls-tree --name-only "$side" -- "$file" 2>/dev/null)" ] || continue 2
	done
	left="$left$entry
"
	case "/$file" in
	*/.env/*)
		file="/$file"
		file="${file%%/.env/*}/.env/ (an env folder)"
		file=${file#/}
		;;
	*/.env | */.env.*) file="$file (an env file)" ;;
	*) file="$file (a private key)" ;;
	esac
	case ", $said, " in *", $file, "*) ;; *) said="$said${said:+, }$file" ;; esac
done <<EOF || pass 'the read of their names'
$files
EOF
[ -n "$left" ] || exit 0
ways="To commit it on purpose: git add -f <file> && git commit --no-verify. To keep it out for good, name it in .gitignore; a deploy of the working tree then no longer carries it"
refuse_lost() {
	[ "$(printf '%s' "$left" | cut -f 2- | git hash-object --stdin-paths 2>/dev/null)" != "$(printf '%s' "$left" | cut -d ' ' -f 4)" ] || return 0
	lost=
	while IFS=' ' read -r _ _ _ staged file; do
		file=${file#A?}
		if [ -h "$file" ]; then
			disk=$(printf '%s' "$(readlink "$file")" | git hash-object --stdin)
		else
			disk=$(git hash-object -- "$file" 2>/dev/null)
		fi
		[ -z "$file" ] || [ "$disk" = "$staged" ] || lost="$lost${lost:+, }$file"
	done <<EOF
$left
EOF
	[ -n "$lost" ] || return 0
	[ -z "$out" ] || printf '%s' "$left" | sed 's/^:[0-9]* \([0-9]*\) [0-9]* \([0-9a-f]*\) A/\1 \2 0/' | git update-index --index-info
	echo "zcp made no commit: $lost may hold a secret, and zcp did not find what is staged of it on the disk, so leaving it out could lose that. To go on without it: git update-index --force-remove <file>. $ways" >&2
	exit 1
}
out=
refuse_lost
said="zcp left out of this commit what may hold a secret: $said. It stays on disk as it was. $ways"
if ! git rev-parse -q --verify MERGE_HEAD >/dev/null; then
	all=$(git diff --cached --no-ext-diff --no-renames --raw) || pass 'git diff'
	[ "$(printf '%s\n' "$all" | wc -l)" -ne "$(printf '%s' "$left" | wc -l)" ] || {
		echo "$said. Nothing else is staged, so no commit was made" >&2
		exit 1
	}
fi
printf '%s' "$left" | cut -f 2- | git update-index --force-remove --stdin || pass 'git update-index'
out=1
refuse_lost # An editor may have saved the file since the first look.
echo "$said" >&2`
}

// SecretHookCommand writes the hook that leaves new secret files out of a commit
// (secretHook) in the repository of the shell's directory. A repository with a
// core.hooksPath or a pre-commit hook of its own stays as it is.
func SecretHookCommand() string { return writeHook(secretHookMark, secretHookMark, secretHook(true)) }

// KeyHookCommand is SecretHookCommand for private keys alone, for a lease's
// copy, whose own ignore lines keep the env files out.
func KeyHookCommand() string {
	return writeHook(keyHookMark, `# zcp[-a-z]* `, secretHook(false))
}

// writeHook writes hook under mark, over none or an unedited one whose mark
// matches the pattern own.
func writeHook(mark, own, hook string) string {
	return `( [ -z "$(git config core.hooksPath)" ] || exit 0; h="$(git rev-parse --git-path hooks/pre-commit)" || exit 1; b=` + shellQuote(hook) + `; ` +
		`s="$(printf '%s\n' "$b" | cksum)"; if [ -e "$h" ] || [ -L "$h" ]; then ` +
		`is="$(sed -n '2s/^` + own + `//p' "$h")"; [ ! -L "$h" ] && [ -n "$is" ] && [ "$is" != "$s" ] && [ "$is" = "$(sed 1,2d "$h" | cksum)" ] || exit 0; fi; ` +
		`mkdir -p "${h%/*}" && printf '#!/bin/sh\n` + mark + `%s\n%s\n' "$s" "$b" >"$h.$$" && chmod +x "$h.$$" && mv -f "$h.$$" "$h" )`
}

// NewSecretFilesCommand prints the untracked files that no commit takes
// (secretHook) in the checkout at dir, a word of the shell.
func NewSecretFilesCommand(dir string) string {
	list := "GIT_OPTIONAL_LOCKS=0 git -C " + dir + " -c core.quotePath=false ls-files -o --exclude-standard -- "
	return "{ " + list + shellQuoteAll(topology.SecretPathspecs("glob")) + "; " + list + shellQuoteAll(strings.Fields(topology.PrivateKeyFiles)) +
		" | while IFS= read -r p; do ! grep -qs -e " + shellQuote(topology.PrivateKeyHead) + " -- " + dir + `/"$p" || printf '%s\n' "$p"; done; } | sort -u`
}

const (
	secretTrackedMark = "ZCP_SECRET:TRACKED:"
	secretTakenMark   = "ZCP_SECRET:TAKEN:"
	secretOpenMark    = "ZCP_SECRET:OPEN:"
)

// SecretFiles are the files of a repository an agent is told of by name.
type SecretFiles struct {
	// Tracked hold secrets by their name, and git tracks them.
	Tracked []string
	// Taken are untracked secret files that a commit takes, since the repository
	// runs hooks of its own.
	Taken []string
	// Open are untracked production env files, which an `add -A` takes.
	Open []string
}

// SecretFilesCommand writes the hook in dir's repository (SecretHookCommand)
// and prints the files to name, once for each set of them.
func SecretFilesCommand(dir string) string {
	mark := func(prefix string) string { return " | sed 's|^|" + prefix + "|'; " }
	return "cd " + shellQuote(dir) + " && " + SecretHookCommand() + " && { said=$(" +
		"git -c core.quotePath=false ls-files -- " + shellQuoteAll(topology.SecretPathspecs("glob")) + mark(secretTrackedMark) +
		`{ [ -z "$(git config core.hooksPath)" ] && grep -qs '^` + secretHookMark + `' "$(git rev-parse --git-path hooks/pre-commit)"; } || ` + NewSecretFilesCommand(".") + mark(secretTakenMark) +
		"git -c core.quotePath=false ls-files -o --exclude-standard -- ':(glob)**/.env.production'" + mark(secretOpenMark) + "); " +
		`sum=$(printf '%s' "$said" | cksum); [ -z "$said" ] || [ "$sum" = "$(git config zcp.secretsNamed)" ] || { git config zcp.secretsNamed "$sum"; printf '%s\n' "$said"; }; }`
}

// ParseSecretFiles reads SecretFilesCommand's output.
func ParseSecretFiles(out string) SecretFiles {
	var f SecretFiles
	for line := range strings.Lines(out) {
		line = strings.TrimRight(line, "\r\n")
		if p, ok := strings.CutPrefix(line, secretTrackedMark); ok {
			f.Tracked = append(f.Tracked, p)
		} else if p, ok := strings.CutPrefix(line, secretTakenMark); ok {
			f.Taken = append(f.Taken, p)
		} else if p, ok := strings.CutPrefix(line, secretOpenMark); ok {
			f.Open = append(f.Open, p)
		}
	}
	return f
}

// UncommittedCommand prints the `git status --porcelain` lines of the checkout at
// dir, a word of the shell, without the untracked files that no commit takes
// (secretHook): an agent told to commit those would never be done. Each file has
// its own line, as a folder's name would hide that it holds nothing else.
func UncommittedCommand(dir string) string {
	return "{ s=$(GIT_OPTIONAL_LOCKS=0 git -C " + dir + " -c core.quotePath=false status --porcelain --untracked-files=all) && " +
		"{ " + NewSecretFilesCommand(dir) + `; echo; printf '%s\n' "$s"; } | awk 'told { if ($0 != "" && !(/^[?][?] / && substr($0, 4) in out)) print; next } $0 == "" { told = 1; next } ` +
		`{ if (/ / && !/^"/) $0 = "\"" $0 "\""; out[$0] }'; }`
}

func shellQuoteAll(words []string) string {
	quoted := make([]string, len(words))
	for i, word := range words {
		quoted[i] = shellQuote(word)
	}
	return strings.Join(quoted, " ")
}
