package ops

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/ops/git"
)

// redeployLosesTimeout bounds RedeployLoses' one walk of a dev service's
// checkouts.
const redeployLosesTimeout = time.Minute

// gitStatusCode leads a `git status --porcelain` line.
var gitStatusCode = regexp.MustCompile(`^[ MADRCUT?]{2} `)

// folderAbove is awk's above: the folder of a path as git prints it, "" at the
// top. git quotes a path only when it escapes something in it.
const folderAbove = `
		function above(path,   quoted) {
			quoted = path ~ /^"/
			if (!sub("/[^/]*$", "", path)) return ""
			if (!quoted) return path
			return path ~ /\\/ ? path "\"" : substr(path, 2)
		}`

// headOrEmpty is what $tree has checked out, the empty tree before a first commit.
const headOrEmpty = `$(git -C "$tree" rev-parse -q --verify HEAD || git -C "$tree" hash-object -t tree /dev/null)`

// deployLeavesOut prints, for the repository's own checkout at $tree, what git
// does not ignore and a self-deploy (zcli's git archive) still leaves behind:
// a folder that is another repository, and each new or edited file that
// .deployignore names or .gitattributes marks export-ignore, itself or a folder
// above it. A new file is printed as an ignored one, so a generated name goes
// (builtPaths); an edited one never does.
const deployLeavesOut = `
if [ -d "$tree/.git" ]; then
	new=$(GIT_OPTIONAL_LOCKS=0 git -C "$tree" -c core.quotePath=false ls-files --others --exclude-standard) || exit 1
	printf '%s\n' "$new" | sed -n 's|/\("\{0,1\}\)$|\1|p' | while IFS= read -r entry; do
		printf '%s\n' "$@" | grep -qxF -- "worktree $tree/$entry" || printf '?? %s/\n' "$tree/$entry"
	done
	head=` + headOrEmpty + ` || exit 1
	edited=$(GIT_OPTIONAL_LOCKS=0 git -C "$tree" -c core.quotePath=false diff --no-ext-diff --name-only --diff-filter=d "$head") || exit 1
	left=
	if [ -f "$tree/.deployignore" ]; then
		left=$(GIT_OPTIONAL_LOCKS=0 git -C "$tree" -c core.quotePath=false ls-files --cached --others --ignored --exclude-from="$tree/.deployignore") || exit 1
	fi
	marked=$(printf '%s\n' "$new" "$edited" | awk '` + folderAbove + `
		{while ($0 != "") {if (!seen[$0]++) print; $0 = above($0)}}' |
		git -C "$tree" -c core.quotePath=false check-attr --stdin export-ignore) || exit 1
	printf '%s\n' "$new" '@@ edited' "$edited" '@@ left' "$left" '@@ marked' "$marked" | tree="$tree" awk '` + folderAbove + `
		/^@@ (edited|left|marked)$/ {part = $2; next}
		$0 == "" || (part == "" && /\/"?$/) {next}
		part == "" || part == "edited" {own[++count] = $0; mark[count] = part == "" ? "` + ignoredMark + `" : "?? " ENVIRON["tree"] "/"; next}
		part == "left" {gone[$0] = 1; next}
		sub(/: export-ignore: set$/, "") {gone[$0] = 1}
		END {
			for (i = 1; i <= count; i++) {
				path = own[i]
				while (path != "" && !(path in gone)) path = above(path)
				if (path != "") print mark[i] own[i]
			}
		}'
	` + treeConfig + `
fi`

// noLineEndWarnings keeps git's word about a file's line ends out of the answer,
// where a line zcp does not know counts as a file.
const noLineEndWarnings = `at=${GIT_CONFIG_COUNT:-0} && export GIT_CONFIG_COUNT=$((at + 1)) "GIT_CONFIG_KEY_$at=core.safecrlf" "GIT_CONFIG_VALUE_$at=false" && `

// listCrewFolder makes checkoutOnlyHere name what stands in .crew/ one by one,
// as it does for a folder that holds a linked worktree.
const listCrewFolder = "\nset -- \"$@\" \"worktree $tree/.crew/-\""

// crewRunFiles are the log and the pid the Mate writes beside a crew copy whose
// app it runs without the supervisor (z3 CrewApp.ts, appLogPath, appPidPath).
var crewRunFiles = regexp.MustCompile(`^\.crew/[^/]+-[^/]+\.run\.(log|pid)$`)

// besideVolume names what only /var/www ($tree) holds beside the code volume
// at $volume: each new or edited file, stash and unsaved commit the volume's
// repository does not hold (a file by its content, in a commit or the volume's
// own copy), so a deployed copy of that repository names nothing. A
// /var/www without a repository is read by the volume's, what it ignores too.
// Files are printed as ignored ones, so a generated name goes (builtPaths).
// diff-index, unlike diff, never writes the index.
var besideVolume = `
	nl='
'
	export GIT_OPTIONAL_LOCKS=0
	count=${GIT_CONFIG_COUNT:-0}
	export GIT_CONFIG_COUNT=$((count + 1)) "GIT_CONFIG_KEY_$count=core.quotePath" "GIT_CONFIG_VALUE_$count=false"
	store= held= lists= from=$tree
	if [ -e "$volume/.git" ]; then
		from=$volume
		store=$(git -C "$volume" rev-parse --absolute-git-dir) || exit 1
		held=$(git -C "$volume" rev-list --objects --all --reflog) || exit 1
		lists=$(git -C "$volume" worktree list --porcelain) || exit 1
	fi
	common=$store own=
	if [ -e "$tree/.git" ]; then
		common=
		own=$(git -C "$tree" rev-parse --path-format=absolute --git-common-dir) || exit 1
		lists=$lists$nl$(git -C "$tree" worktree list --porcelain) || exit 1
	fi
	trees=$(printf '%s\n' "$lists" | sed -n 's/^worktree //p' | while IFS= read -r at; do
		at_common=$(git -C "$at" rev-parse --path-format=absolute --git-common-dir 2>/dev/null) || continue
		[ "$at_common" != "$store" ] && [ "$at_common" != "$own" ] || printf '%s\n' "$at"
	done)
	if [ -z "$own" ]; then
		export GIT_DIR="$store" GIT_WORK_TREE="$tree" GIT_CONFIG_COUNT=$((count + 2)) "GIT_CONFIG_KEY_$((count + 1))=core.excludesFile" "GIT_CONFIG_VALUE_$((count + 1))=$volume/.gitignore"
	fi
	head=` + headOrEmpty + ` || exit 1
	[ -n "$common" ] || held=$held$nl$(git -C "$tree" ls-tree -r "$head" | awk '{print $3}') || exit 1
	new=$(git -C "$tree" ls-files --others --exclude-standard -- . ":(exclude,top,literal)${volume#"$tree"/}") || exit 1
	edited=$(git -C "$tree" diff-index --name-only --no-renames --diff-filter=d "$head") || exit 1
	plain() { case "$entry" in *\\*) at=$entry;; '"'*) at=${entry#?} at=${at%?};; *) at=$entry;; esac; }
	folder() { case "$entry" in */ | */'"') ;; *) [ -d "$tree/$at" ];; esac; }
	unheld() { { printf '%s\n' "$held" '@@ lines'; cat; } | awk '$0 == "@@ lines" {lines = 1; next} !lines {held[$1] = 1; next} NF && !($1 in held) {sub(/^[^ ]* /, ""); print}'; }
	only() {
		printf '%s\n' "$1" | while IFS= read -r entry; do
			plain
			[ -n "$entry" ] && folder || continue
			case "$nl$trees$nl" in *"$nl$tree/${at%/}$nl"*) ;; *) printf '` + ignoredMark + `%s\n' "$entry";; esac
		done
		files=$(printf '%s\n' "$1" | while IFS= read -r entry; do
			plain
			[ -z "$entry" ] || [ -L "$tree/$at" ] || folder || printf '%s\n' "$entry"
		done)
		[ -n "$files" ] || return 0
		ids=$(printf '%s\n' "$files" | git -C "$tree" hash-object --stdin-paths) || exit 1
		printf '%s\n' "$ids" '@@ files' "$files" | awk '$0 == "@@ files" {files = 1; next} !files {id[++ids] = $0; next} {print id[++at] " " $0}' | unheld | while IFS= read -r entry; do
			plain
			[ -f "$volume/$at" ] && cmp -s "$tree/$at" "$volume/$at" || printf '` + ignoredMark + `%s\n' "$entry"
		done
	}
	only "$new$nl$edited"
	if [ -z "$common" ]; then
		staged=$(git -C "$tree" diff-index --cached --no-renames --diff-filter=AMT "$head") || exit 1
		printf '%s\n' "$staged" | awk -F '\t' 'NF {split($1, was, " "); print was[4] " " was[4] " " $2}' | unheld | while IFS=' ' read -r id entry; do
			plain
			git -C "$tree" cat-file blob "$id" 2>/dev/null | cmp -s - "$volume/$at" || printf '?? %s\n' "$entry"
		done
		stashes=$(git -C "$tree" stash list --format='%H %gd: %gs (pop it, commit, push)') || exit 1
		commits=$(` + leaseUnsavedCommits("log --format="+shellQuote("%H commit %h %s (push its branch)")) + `) || exit 1
		printf '%s\n' "$stashes" "$commits" | unheld | sed ` + strconv.Itoa(leaseGuardFileLimit) + `q
	fi
	code=$(for at in "$tree" "$from"; do git -C "$at" ls-files -- ` + manifestSpecs() + ` || exit 1; done) || exit 1
	` + projectFolders + `
	for tree in "$from"; do ` + treeConfig + `; done
	[ -n "$common" ] || exit 0
	IFS=$nl
	set -f
	set -- $lists
	set +f
	unset IFS
	for tree in "$work"; do`

// redeployLosesCommand is the release guard's walk (checkoutOnlyHere) without
// what a self-deploy carries along: the changed files of the repository's own
// checkout and what .git holds. With a code volume mounted at volume, the
// deploy source stands there and outlives the redeploy, and /var/www goes
// whole: what the volume does not hold of it is named (besideVolume), then what
// its repository's and the volume's checkouts outside the volume hold.
func redeployLosesCommand(volume string) string {
	if volume == "" {
		return noLineEndWarnings + "{ [ -e " + shellQuote(LeaseWorkDir+"/.git") + " ] || { echo " + shellQuote(LeaseWorkDir+" is no git repository, so nothing tells a person's file from a generated one. It holds:") +
			` "$(ls -A ` + shellQuote(LeaseWorkDir) + ` | head -n 20 | tr '\n' ' ')" ` + shellQuote("Run `git init -q -b main "+LeaseWorkDir+"` there and start the dev server again: git's ignored files are then named before anything redeploys. Outside a Mate, zerops_workflow action=git-push-setup brings a repository with a remote back instead") + " >&2; exit 1; }; } && " +
			eachCheckout(shellQuote(LeaseWorkDir), deployLeavesOut+listCrewFolder+checkoutOnlyHere)
	}
	repo, source := shellQuote(LeaseWorkDir+"/.git"), shellQuote(volume+"/.git")
	body := "\ncase \"$tree/\" in " + shellQuote(volume+"/") + "*) continue;; esac" + listCrewFolder + " " + shellQuote("worktree "+volume) + checkoutOnlyHere
	return noLineEndWarnings + "if [ ! -e " + repo + " ] && [ -n \"$(ls -A " + shellQuote(LeaseWorkDir+"/.crew") + " 2>/dev/null)\" ]; then echo " +
		shellQuote(LeaseWorkDir+"/.crew holds copies whose repository, "+LeaseWorkDir+"/.git, is gone, so git cannot say what only they hold. Copy out what a person needs, delete "+LeaseWorkDir+"/.crew and call again") + " >&2; exit 1; elif [ -e " + repo + " ] || [ -e " + source + " ]; then (work=" + shellQuote(LeaseWorkDir) + " volume=" + shellQuote(volume) + "; tree=$work" +
		besideVolume + checkoutOnlyHere + "\ndone); elif [ -n \"$(find " + shellQuote(LeaseWorkDir) + " -path " + shellQuote(volume) + " -prune -o ! -type d -print | head -n 1)\" ]; then echo " +
		shellQuote("neither "+LeaseWorkDir+" nor the code volume at "+volume+" holds a git repository, so nothing tells a person's file from a generated one. "+LeaseWorkDir+" holds:") + ` "$(ls -A ` + shellQuote(LeaseWorkDir) + ` | head -n 20 | tr '\n' ' ')" ` +
		shellQuote("Copy out what a person needs, delete the rest there and call again") + " >&2; exit 1; fi && " +
		"{ [ ! -e " + repo + " ] || {" + eachCheckout(shellQuote(LeaseWorkDir), body) + "; }; } && " +
		"{ [ ! -e " + source + " ] || {" + eachCheckout(shellQuote(volume), body) + "; }; }"
}

// RedeployLoses names the files a self-deploy of hostname would lose, those of
// the repository's other checkouts there among them, a path in /var/www without
// that prefix. volume is where its code volume is mounted, if it has one. An
// error is no answer.
func RedeployLoses(ctx context.Context, ssh SSHDeployer, hostname, volume string) ([]string, error) {
	w, err := readRedeployLoses(ctx, ssh, hostname, volume)
	if err != nil {
		return nil, err
	}
	// An edit git is told not to look for travels; checkoutOnlyHere names the
	// repository's own checkout without its path.
	lost := slices.DeleteFunc(w.files, func(line string) bool {
		return volume == "" && strings.HasPrefix(line, " M ") && !strings.HasPrefix(line, " M /")
	})
	lost = append(lost, w.ignored...)
	for i, line := range lost {
		lost[i] = strings.TrimPrefix(gitStatusCode.ReplaceAllString(line, ""), LeaseWorkDir+"/")
	}
	mount := strings.TrimPrefix(volume, LeaseWorkDir+"/") + "/"
	return slices.DeleteFunc(lost, func(file string) bool {
		return volume != "" && strings.HasPrefix(file, mount)
	}), nil
}

// crewLoses names the files git ignores in the crew copies of hostname, which
// neither the crew save nor a self-deploy carries.
func crewLoses(ctx context.Context, ssh git.SSHExecutor, hostname string) ([]string, error) {
	w, err := readRedeployLoses(ctx, ssh, hostname, "")
	var lost []string
	for _, entry := range w.ignored {
		if name := strings.TrimPrefix(gitStatusCode.ReplaceAllString(entry, ""), LeaseWorkDir+"/"); strings.HasPrefix(name, ".crew/") {
			lost = append(lost, name)
		}
	}
	return lost, err
}

// readRedeployLoses is the walk both reads take their files from.
func readRedeployLoses(ctx context.Context, ssh git.SSHExecutor, hostname, volume string) (unsavedWork, error) {
	readCtx, cancel := context.WithTimeout(ctx, redeployLosesTimeout)
	defer cancel()
	out, err := ssh.ExecSSH(readCtx, hostname, redeployLosesCommand(volume))
	if err != nil {
		return unsavedWork{}, fmt.Errorf("read what a redeploy of %s would lose (each checkout `git worktree list` names in %s): %w", hostname, cmp.Or(volume, LeaseWorkDir), onlyDiagnostics(err))
	}
	w := parseUnsavedWork(string(out))
	w.ignored = slices.DeleteFunc(w.ignored, func(entry string) bool {
		return crewRunFiles.MatchString(strings.TrimPrefix(entry, LeaseWorkDir+"/"))
	})
	return w, nil
}
