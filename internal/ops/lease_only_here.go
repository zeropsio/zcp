package ops

import (
	"cmp"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// The marks of leaseUnsavedFilesCommand's lines that are no
// `git status --porcelain` line. ignoredMark is git's own, for a path it
// ignores.
const (
	ignoredMark = "!! "
	stashMark   = "@@ stash "
	treeMark    = "@@ tree "
	yamlMark    = "@@ yaml "
)

// ignoredNamesShown is how many of a copy's ignored files a list of copies
// names.
const ignoredNamesShown = 3

// madeNames are the files and folders an install, a build or a tool writes
// again wherever they stand.
var madeNames = []string{
	"node_modules", "vendor", ".venv", "venv", "deps", "__pycache__",
	"dist", "build", "out", "bin", "obj", "target", "_build",
	".next", ".nuxt", ".output", ".svelte-kit", ".astro", ".vite", ".turbo", ".cache",
	".angular", ".gradle", ".parcel-cache", ".pytest_cache", ".mypy_cache", ".ruff_cache",
	"coverage", ".nyc_output", ".eslintcache", ".DS_Store", "next-env.d.ts",
	".yarn", ".pnp.cjs", ".pnp.loader.mjs", "log", "logs",
}

// madeFolders are the folders a framework fills again inside one that also
// holds a person's files.
var madeFolders = []string{"storage/framework", "bootstrap/cache", "var/cache", "tmp/cache", "tmp/pids", "public/hot"}

// madeSuffixes end the files a compiler writes again. A .log file is a run's
// at a checkout's top alone: below, a person may have put it there.
var madeSuffixes = []string{".pyc", ".tsbuildinfo"}

// leaseUnsavedFilesCommand is the guard's first read of the container
// (parseUnsavedWork): leaseCheckoutFilesCommand, the repository's stashes, then
// every checkout's own lines (checkoutOnlyHere). The release guard and the
// status read (leaseActivityCommand) both run it, so they agree on what only
// the copy holds.
func leaseUnsavedFilesCommand() string {
	return leaseCheckoutFilesCommand() + " && " +
		leaseGitRead + shellQuote(LeaseWorkDir) + " stash list --format=" + shellQuote(stashMark+"%gd: %gs") + " && " +
		eachCheckout(shellQuote(LeaseWorkDir), checkoutOnlyHere)
}

// checkoutOnlyHere prints, for the checkout at $tree, the changed files of a
// linked worktree under its own path, and what git ignores there with the
// checkout's zerops.yaml. Four ignored entries are not printed: a symlink, an
// empty folder, a linked worktree of the same repository, and an env file whose
// every line stands elsewhere (envStandsElsewhere). A folder that holds such a worktree is
// printed as what stands in it beside the worktree.
const checkoutOnlyHere = `
gitdir=$(GIT_OPTIONAL_LOCKS=0 git -C "$tree" rev-parse --absolute-git-dir) || exit 1
shown=
if [ "$gitdir" != "$common" ]; then
	shown=$tree
	files=$(GIT_OPTIONAL_LOCKS=0 git -C "$tree" status --porcelain) || exit 1
	[ -z "$files" ] || printf '%s\n' "$files" | tree="$tree" awk '{print substr($0, 1, 3) ENVIRON["tree"] "/" substr($0, 4)}'
fi
ignored=$(GIT_OPTIONAL_LOCKS=0 git -C "$tree" -c core.quotePath=false status --porcelain --untracked-files=all --ignored=matching) || exit 1
ignored=$(printf '%s\n' "$ignored" | sed -n 's/^!! //p')
[ -n "$ignored" ] || continue
nl='
'
worktrees=$(printf '%s\n' "$@" | sed -n 's/^worktree //p')
` + envStandsElsewhere + `
own() (
	at=$tree/${1%/}
	case "$nl$worktrees$nl" in
		*"$nl$at$nl"*)
			[ "$(GIT_OPTIONAL_LOCKS=0 git -C "$at" rev-parse --path-format=absolute --show-toplevel --git-common-dir)" != "$at$nl$common" ] || exit 0;;
		*"$nl$at/"*)
			[ -r "$at" ] && [ -x "$at" ] || { echo "$at cannot be opened" >&2; exit 1; }
			for child in "$at"/* "$at"/.[!.]* "$at"/..?*; do
				[ -e "$child" ] || [ -L "$child" ] || continue
				own "${child#"$tree"/}" || exit 1
			done
			exit 0;;
	esac
	[ ! -L "$at" ] || exit 0
	if [ -d "$at" ] && names=$(ls -A "$at" 2>/dev/null) && [ -z "$names" ]; then exit 0; fi
	case "${at##*/}" in .env | .env.*) ! elsewhere "$at" || exit 0;; esac
	printf '!! %s\n' "$1"
)
printf '` + treeMark + `%s\n' "$shown"
printf '%s\n' "$ignored" | while IFS= read -r entry; do own "$entry" || exit 1; done || exit 1
for config in zerops.yaml zerops.yml; do
	[ -f "$tree/$config" ] || continue
	sed 's/^/` + yamlMark + `/' "$tree/$config" || exit 1
	echo
	break
done`

// envStandsElsewhere defines elsewhere, which succeeds for an env file that
// holds nothing of its own: each line is empty, stands in a tracked env file
// beside it, or sets a variable the container's environment has to its value
// there: the same value under another name is a mapping only the file holds. It prints
// nothing of the file, and a file it cannot read holds something.
const envStandsElsewhere = `
elsewhere() {
	{ GIT_OPTIONAL_LOCKS=0 git -C "${1%/*}" grep -h '' -- ':(glob)*env*'; echo '@@ copy'; cat "$1" && printf '\n@@ end\n'; } 2>/dev/null | awk '
		{ sub(/\r$/, ""); sub(/^[ \t]+/, ""); sub(/[ \t]+$/, "") }
		!copy && $0 == "@@ copy" { copy = 1; next }
		!copy { known[$0] = 1; next }
		$0 == "@@ end" { whole = 1; next }
		$0 == "" || $0 in known { next }
		{
			sub(/^export[ \t]+/, "")
			if (match($0, /^[A-Za-z_][A-Za-z0-9_]*=/)) {
				key = substr($0, 1, RLENGTH - 1); value = substr($0, RLENGTH + 1)
				if (value ~ /^".*"$/ || value ~ /^\047.*\047$/) value = substr(value, 2, length(value) - 2)
				if (key in ENVIRON && ENVIRON[key] == value) next
			}
			own = 1
		}
		END { exit own || !whole }'
}
`

// onlyDiagnostics is err without the lines leaseUnsavedFilesCommand answered
// before it failed: they bury the reason and carry zerops.yaml's content.
func onlyDiagnostics(err error) error {
	var failed *platform.SSHExecError
	if !errors.As(err, &failed) {
		return err
	}
	said := *failed
	said.Output = diagnosticLines(failed.Output)
	return &said
}

func diagnosticLines(out string) string {
	return strings.Join(slices.DeleteFunc(strings.Split(out, "\n"), func(line string) bool {
		return strings.HasPrefix(line, ignoredMark) || strings.HasPrefix(line, "@@ ")
	}), "\n")
}

// parseUnsavedWork reads leaseUnsavedFilesCommand's answer. A line it does not
// know counts as a file: git's word about a folder it could not open is one.
func parseUnsavedWork(out string) unsavedWork {
	var w unsavedWork
	var tree string
	var entries, config []string
	closeTree := func() {
		built := builtPaths(strings.Join(config, "\n"))
		for _, entry := range entries {
			if madeAgain(entry, built) {
				continue
			}
			if tree != "" {
				entry = tree + "/" + entry
			}
			w.ignored = append(w.ignored, entry)
		}
		entries, config = nil, nil
	}
	seen := map[string]bool{}
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimRight(line, "\r ")
		if next, ok := strings.CutPrefix(line+" ", treeMark); ok {
			closeTree()
			tree = strings.TrimSuffix(next, " ")
		} else if body, ok := strings.CutPrefix(line, yamlMark); ok {
			config = append(config, body)
		} else if stash, ok := strings.CutPrefix(line, stashMark); ok {
			w.stashes = append(w.stashes, stash)
		} else if entry, ok := strings.CutPrefix(line, ignoredMark); ok {
			entries = append(entries, entry)
		} else if line != "" && line != strings.TrimSpace(yamlMark) && !seen[line] {
			seen[line] = true
			w.files = append(w.files, line)
		}
	}
	closeTree()
	return w
}

// isEnvFile: what an env file holds is read line by line (envStandsElsewhere),
// also where a build command writes one.
func isEnvFile(p string) bool {
	base := path.Base(p)
	return base == ".env" || strings.HasPrefix(base, ".env.")
}

// madeAgain reports whether an install, a build or a tool writes the ignored
// entry again.
func madeAgain(entry string, built []string) bool {
	p := strings.TrimSuffix(strings.Trim(entry, `"`), "/")
	return slices.Contains(built, p) ||
		!strings.Contains(p, "/") && strings.HasSuffix(p, ".log") ||
		slices.ContainsFunc(strings.Split(p, "/"), func(name string) bool { return slices.Contains(madeNames, name) }) ||
		slices.ContainsFunc(madeFolders, func(folder string) bool { return strings.Contains("/"+p+"/", "/"+folder+"/") }) ||
		slices.ContainsFunc(madeSuffixes, func(suffix string) bool { return strings.HasSuffix(p, suffix) })
}

// describeOnlyHere names the stashes and the ignored files of u, the first
// shown of them by name; "" for none.
func describeOnlyHere(u *topology.LeaseUnsaved, shown int) string {
	var parts []string
	switch u.Stashes {
	case 0:
	case 1:
		parts = append(parts, "a git stash")
	default:
		parts = append(parts, fmt.Sprintf("%d git stashes", u.Stashes))
	}
	if u.Ignored > 0 {
		what := "1 file or folder git ignores: "
		if u.Ignored > 1 {
			what = fmt.Sprintf("%d files or folders git ignores: ", u.Ignored)
		}
		var names []string
		for _, line := range u.Files {
			if name, ok := strings.CutPrefix(line, ignoredMark); ok && len(names) < shown {
				names = append(names, name)
			}
		}
		if more := u.Ignored - len(names); more > 0 {
			names = append(names, fmt.Sprintf("%d more", more))
		}
		parts = append(parts, what+joinAnd(names))
	}
	return joinAnd(parts)
}

// briefUnsaved is u as a list of copies says it: counts, the caller's words for
// its changed files and commits, then what describeOnlyHere names.
func briefUnsaved(counts string, u *topology.LeaseUnsaved) string {
	parts := slices.DeleteFunc([]string{counts, describeOnlyHere(u, ignoredNamesShown)}, func(p string) bool { return p == "" })
	return cmp.Or(strings.Join(parts, ", "), "nothing unsaved")
}

// writtenTo finds the file a shell command writes its output to, as the
// config.js zcp's own advice has a build write.
var writtenTo = regexp.MustCompile(`>\s*["']?([\w./-]+)`)

// builtPaths are the paths any setup of zerops.yaml's body keeps as build
// cache, deploys as build output or writes in a build command, never the whole
// checkout. A body that does not parse names none.
func builtPaths(body string) []string {
	doc, err := ParseZeropsYmlContent([]byte(body), "")
	if err != nil {
		return nil
	}
	var paths []string
	for _, setup := range doc.Zerops {
		names := append(yamlStrings(setup.Build.Cache), setup.DeployFilesList()...)
		for _, command := range yamlStrings(setup.Build.BuildCommands) {
			for _, file := range writtenTo.FindAllStringSubmatch(command, -1) {
				names = append(names, file[1])
			}
		}
		for _, named := range names {
			named, _, _ = strings.Cut(named, "~")
			if named = path.Clean(strings.TrimRight(named, "/*")); named != "." && !path.IsAbs(named) && !isEnvFile(named) {
				paths = append(paths, named)
			}
		}
	}
	return paths
}
