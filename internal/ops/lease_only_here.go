package ops

import (
	"cmp"
	"context"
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
	ignoredMark = topology.IgnoredMark
	stashMark   = "@@ stash "
	treeMark    = "@@ tree "
	codeMark    = "@@ code "
	yamlMark    = "@@ yaml "
	foundMark   = "@@ found"
)

// ignoredNamesShown is how many of a copy's ignored files a list of copies
// names.
const ignoredNamesShown = 3

// The lists below hold what every project makes again, never one framework's
// folder: an entry they miss keeps its copy, and the project's zerops.yaml
// names it (builtPaths).

// toolNames are what an install or a tool writes wherever it stands, under a
// name no person gives a folder of their own. Here and in the lists below a
// folder ends in a slash: a file's name never covers a folder, nor the reverse.
var toolNames = []string{
	"node_modules/", ".venv/", "__pycache__/",
	".next/", ".nuxt/", ".output/", ".svelte-kit/", ".astro/", ".vite/", ".turbo/", ".cache/",
	".angular/", ".gradle/", ".nx/cache/", ".nx/workspace-data/", ".parcel-cache/", ".pytest_cache/", ".mypy_cache/", ".ruff_cache/",
	".nyc_output/", ".eslintcache", ".DS_Store", "next-env.d.ts",
	".pnp.cjs", ".pnp.loader.mjs",
	".tanstack/tmp/", ".tanstack/start/build/", ".vite-hooks/_/h",
}

// toolSuffixes end the files a compiler writes.
var toolSuffixes = []string{".pyc", ".tsbuildinfo"}

// projectPaths are what an install, a build or a run writes right beneath a
// project's own folder. Elsewhere the same word may be a person's folder
// (uploads/build).
var projectPaths = []string{
	"vendor/", "venv/", "deps/", "dist/", "build/", "out/", "bin/", "obj/", "target/", "_build/", "coverage/",
	"public/build/", "public/hot", "storage/framework/", "storage/logs/", "bootstrap/cache/", "var/cache/", "tmp/cache/", "tmp/pids/",
	".yarn/cache/", ".yarn/unplugged/", ".yarn/install-state.gz", ".yarn/build-state.yml",
}

// topLogs are the log folders a run writes at a checkout's top, beside its
// *.log files. A log anywhere else may be a person's upload.
var topLogs = []string{"log/", "logs/"}

// manifests are the tracked files that make their folder a project's own.
var manifests = []string{
	"package.json", "deno.json", "composer.json", "go.mod", "Cargo.toml", "pyproject.toml", "requirements.txt",
	"Gemfile", "mix.exs", "pom.xml", "build.gradle", "build.gradle.kts", "*.csproj",
}

// LeaseCheckoutHolds is checkoutHolds for a lease zcp holds.
func LeaseCheckoutHolds(ctx context.Context, d LeaseDeps, alias, path string) ([]string, error) {
	if _, err := loadLeaseRecord(d.StateDir, alias); err != nil {
		return nil, err
	}
	return checkoutHolds(ctx, d.SSH, alias, path)
}

// ServiceCheckoutHolds is LeaseCheckoutHolds for a dev service, which has no
// lease.
func ServiceCheckoutHolds(ctx context.Context, d LeaseDeps, hostname, path string) ([]string, error) {
	if err := platform.ValidateHostname(hostname); err != nil {
		return nil, err
	}
	return checkoutHolds(ctx, d.SSH, hostname, path)
}

// checkoutHolds is `zcp lease holds` (DP-35): the files only the linked
// checkout at path on host holds, as the release guard names them. Its commits
// and stashes are the repository's, which outlives it. An error is no answer.
// The repository's own checkout is refused: it holds commits and stashes too.
func checkoutHolds(ctx context.Context, ssh SSHDeployer, host, path string) ([]string, error) {
	if path = strings.TrimRight(path, "/"); path == LeaseWorkDir {
		return nil, platform.NewPlatformError(platform.ErrInvalidParameter,
			path+" is the repository's own checkout, whose commits and stashes this read does not name",
			"Name a linked checkout; a lease's own checkout goes by its release, which says what only it holds")
	}
	only := "\n[ \"$tree\" = " + shellQuote(path) + " ] || continue\necho " + shellQuote(foundMark) + checkoutOnlyHere
	out, err := ssh.ExecSSH(ctx, host, eachCheckout(shellQuote(LeaseWorkDir), only))
	if err != nil {
		return nil, fmt.Errorf("read what only %s in %s holds: %w", path, host, onlyDiagnostics(err))
	}
	read, found := strings.CutPrefix(string(out), foundMark+"\n")
	if !found {
		return nil, platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("%s in %s is no linked checkout of the repository in %s, so what only it holds is not known", path, host, LeaseWorkDir),
			"Name the path as `git worktree list` prints it")
	}
	w := parseUnsavedWork(read)
	return slices.Concat(w.files, w.ignored), nil
}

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
// linked worktree under its own path, the changed files git is told not to look
// for (assume-unchanged, skip-worktree; read from a copy of the index without
// those marks), and what git ignores there with its
// projects' folders beneath the top (manifests) and its zerops.yaml. Five ignored entries are not printed: a symlink, an
// empty folder, a linked worktree of the same repository, an env file whose
// every line stands elsewhere (envStandsElsewhere), and a file in .vite-hooks/_
// with the content Vite+ writes there. A folder that holds such a worktree,
// .tanstack, its start and .vite-hooks/_ are printed as what stands in them.
var checkoutOnlyHere = `
gitdir=$(GIT_OPTIONAL_LOCKS=0 git -C "$tree" rev-parse --absolute-git-dir) || exit 1
shown=
if [ "$gitdir" != "$common" ]; then
	shown=$tree
	files=$(GIT_OPTIONAL_LOCKS=0 git -C "$tree" -c core.quotePath=false` + gitChangedFiles + `) || exit 1
	[ -z "$files" ] || printf '%s\n' "$files" | tree="$tree" awk '{print substr($0, 1, 3) ENVIRON["tree"] "/" substr($0, 4)}'
fi
nl='
'
flagged=$(GIT_OPTIONAL_LOCKS=0 git -C "$tree" -c core.quotePath=false ls-files -v) || exit 1
flagged=$(printf '%s\n' "$flagged" | LC_ALL=C sed -n 's/^[a-zS] //p')
if [ -n "$flagged" ]; then
	index=$(mktemp) && cp "$gitdir/index" "$index" || exit 1
	bare() { GIT_INDEX_FILE=$index GIT_OPTIONAL_LOCKS=0 git -C "$tree" -c core.quotePath=false -c core.ignoreStat=false "$@"; }
	edited=$(bare ls-files -z | bare update-index -z --no-assume-unchanged --stdin && bare ls-files -z | bare update-index -z --no-skip-worktree --stdin && bare diff --no-ext-diff --name-only --diff-filter=d)
	told=$?
	rm -f "$index"
	[ "$told" = 0 ] || exit 1
	printf '%s\n' "$edited" | while IFS= read -r entry; do
		case "$nl$flagged$nl" in *"$nl$entry$nl"*) printf ' M %s\n' "${shown:+$shown/}$entry";; esac
	done
fi
ignored=$(GIT_OPTIONAL_LOCKS=0 git -C "$tree" -c core.quotePath=false status --porcelain --untracked-files=all --ignored=matching) || exit 1
ignored=$(printf '%s\n' "$ignored" | sed -n 's/^!! //p')
[ -n "$ignored" ] || continue
worktrees=$(printf '%s\n' "$@" | sed -n 's/^worktree //p')
code=$(GIT_OPTIONAL_LOCKS=0 git -C "$tree" -c core.quotePath=false ls-files -- ` + manifestSpecs() + `) || exit 1
` + envStandsElsewhere + `
hook='#!/usr/bin/env sh
. "$(dirname "$0")/h"'
inside() {
	[ -r "$at" ] && [ -x "$at" ] || { echo "$at cannot be opened" >&2; exit 1; }
	for child in "$at"/* "$at"/.[!.]* "$at"/..?*; do
		[ -e "$child" ] || [ -L "$child" ] || continue
		slash=/
		[ -d "$child" ] || slash=
		own "${child#"$tree"/}$slash" || exit 1
	done
	exit 0
}
own() (
	entry=$1
	case "$entry" in *\\*) ;; '"'*'"') entry=${entry#?} entry=${entry%?};; esac
	at=$tree/${entry%/}
	case "$nl$worktrees$nl" in
		*"$nl$at$nl"*)
			[ "$(GIT_OPTIONAL_LOCKS=0 git -C "$at" rev-parse --path-format=absolute --show-toplevel --git-common-dir)" != "$at$nl$common" ] || exit 0;;
		*"$nl$at/"*) inside;;
	esac
	[ ! -L "$at" ] || exit 0
	if [ -d "$at" ] && names=$(ls -A "$at" 2>/dev/null) && [ -z "$names" ]; then exit 0; fi
	case "$at" in
		*/.env | */.env.*) ! elsewhere "$at" || exit 0;;
		*/.tanstack | */.tanstack/start | */.vite-hooks/_) [ ! -d "$at" ] || inside;;
		*/.vite-hooks/_/.gitignore) [ "$(cat "$at" 2>/dev/null)" != '*' ] || exit 0;;
		*/.vite-hooks/_/*) [ ! -f "$at" ] || [ "$(cat "$at" 2>/dev/null)" != "$hook" ] || exit 0;;
	esac
	printf '!! %s\n' "$1"
)
printf '` + treeMark + `%s\n' "$shown"
` + projectFolders + `
printf '%s\n' "$ignored" | while IFS= read -r entry; do own "$entry" || exit 1; done || exit 1
` + treeConfig

// projectFolders prints the folders beneath the checkout's top that hold a
// manifest of $code (madeAgain).
const projectFolders = `printf '%s\n' "$code" | sed -n 's|/[^/]*$|/|p' | sort -u | sed 's/^/` + codeMark + `/'`

// treeConfig prints the zerops.yaml of the checkout at $tree (builtPaths).
const treeConfig = `for config in zerops.yaml zerops.yml; do
	[ -f "$tree/$config" ] || continue
	sed 's/^/` + yamlMark + `/' "$tree/$config" || exit 1
	echo
	break
done`

// manifestSpecs are git's pathspecs of manifests, for a shell.
func manifestSpecs() string {
	specs := make([]string, 0, len(manifests))
	for _, name := range manifests {
		specs = append(specs, shellQuote(":(glob)**/"+name))
	}
	return strings.Join(specs, " ")
}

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
	var entries, projects, config []string
	closeTree := func() {
		built, cached := builtPaths(strings.Join(config, "\n"))
		for _, entry := range entries {
			if madeAgain(entry, projects, built, cached) {
				if tree != "" {
					entry = tree + "/" + entry
				}
				w.listed = append(w.listed, entry)
				continue
			}
			if tree != "" {
				entry = tree + "/" + entry
			}
			w.ignored = append(w.ignored, entry)
		}
		entries, projects, config = nil, nil, nil
	}
	seen := map[string]bool{}
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimRight(line, "\r ")
		if next, ok := strings.CutPrefix(line+" ", treeMark); ok {
			closeTree()
			tree = strings.TrimSuffix(next, " ")
		} else if folder, ok := strings.CutPrefix(line, codeMark); ok {
			projects = append(projects, folder)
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
// entry again. projects are the folders beneath the checkout's top that hold a
// project, each ending in a slash; built and cached are builtPaths. In doubt
// it says no.
func madeAgain(entry string, projects, built, cached []string) bool {
	p := strings.Trim(entry, `"`)
	bare := strings.TrimSuffix(p, "/")
	if slices.Contains(built, bare) || writes(topLogs, p) || (!strings.Contains(p, "/") && strings.HasSuffix(p, ".log")) ||
		(!isEnvFile(bare) && slices.ContainsFunc(cached, func(named string) bool { return strings.HasPrefix(bare+"/", named+"/") })) ||
		slices.ContainsFunc(toolSuffixes, func(suffix string) bool { return strings.HasSuffix(p, suffix) }) {
		return true
	}
	for at := 0; at < len(p); {
		if writes(toolNames, p[at:]) {
			return true
		}
		next := strings.Index(p[at:], "/")
		if next < 0 {
			break
		}
		at += next + 1
	}
	return slices.ContainsFunc(append([]string{""}, projects...), func(project string) bool {
		inside, ok := strings.CutPrefix(p, project)
		return ok && writes(projectPaths, inside)
	})
}

// writes reports whether one of names is p, or a folder p is or stands in.
func writes(names []string, p string) bool {
	return slices.ContainsFunc(names, func(name string) bool {
		return p == name || (strings.HasSuffix(name, "/") && strings.HasPrefix(p, name))
	})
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
		parts = append(parts, what+joinAnd(u.IgnoredNames(shown)))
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
func builtPaths(body string) (built, cached []string) {
	doc, err := ParseZeropsYmlContent([]byte(body), "")
	if err != nil {
		return nil, nil
	}
	for _, setup := range doc.Zerops {
		cached = append(cached, namedPaths(yamlStrings(setup.Build.Cache))...)
		names := setup.DeployFilesList()
		for _, command := range yamlStrings(setup.Build.BuildCommands) {
			for _, file := range writtenTo.FindAllStringSubmatch(command, -1) {
				names = append(names, file[1])
			}
		}
		built = append(built, namedPaths(names)...)
	}
	return built, cached
}

// namedPaths are names as git prints a path beneath the checkout's top.
func namedPaths(names []string) []string {
	var paths []string
	for _, named := range names {
		named, _, _ = strings.Cut(named, "~")
		if named = path.Clean(strings.TrimRight(named, "/*")); named != "." && !path.IsAbs(named) && !isEnvFile(named) {
			paths = append(paths, named)
		}
	}
	return paths
}
