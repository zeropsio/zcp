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
	head=$(git -C "$tree" rev-parse -q --verify HEAD || git -C "$tree" hash-object -t tree /dev/null) || exit 1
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

// besideVolume names what only /var/www holds when it has no repository and the
// code volume at $volume has one: by that repository, each file whose content
// neither a commit nor the volume's own copy has, then what git ignores. A new file
// is printed as an ignored one, so a generated name goes (builtPaths).
// diff-files, unlike diff, never writes the volume's index.
const besideVolume = `
	GIT_DIR=$(git -C "$volume" rev-parse --absolute-git-dir) || exit 1
	export GIT_DIR GIT_WORK_TREE="$tree" GIT_OPTIONAL_LOCKS=0
	at=${GIT_CONFIG_COUNT:-0}
	export GIT_CONFIG_COUNT=$((at + 2)) "GIT_CONFIG_KEY_$at=core.excludesFile" "GIT_CONFIG_VALUE_$at=$volume/.gitignore"
	export "GIT_CONFIG_KEY_$((at + 1))=core.quotePath" "GIT_CONFIG_VALUE_$((at + 1))=false"
	new=$(git -C "$tree" ls-files --others --exclude-standard) || exit 1
	edited=$(git -C "$tree" diff-files --name-only --diff-filter=d) || exit 1
	plain() { case "$entry" in *\\*) at=$entry;; '"'*) at=${entry#?} at=${at%?};; *) at=$entry;; esac; }
	only() {
		printf '%s\n' "$2" | sed -n '/\/"\{0,1\}$/p' | sed "s|^|$1|"
		files=$(printf '%s\n' "$2" | sed '/\/"\{0,1\}$/d' | while IFS= read -r entry; do
			plain
			[ -z "$entry" ] || [ -L "$tree/$at" ] || printf '%s\n' "$entry"
		done)
		[ -n "$files" ] || return 0
		ids=$(printf '%s\n' "$files" | git -C "$tree" hash-object --stdin-paths) || exit 1
		held=$(git -C "$tree" rev-list --objects --all --reflog) || exit 1
		printf '%s\n' "$held" '@@ ids' "$ids" '@@ files' "$files" | awk '
			/^@@ (ids|files)$/ {part = $2; next}
			part == "" {held[$1] = 1; next}
			part == "ids" {known[++count] = $1 in held; next}
			!known[++at]' | while IFS= read -r entry; do
			plain
			[ -f "$volume/$at" ] && cmp -s "$tree/$at" "$volume/$at" || printf '%s%s\n' "$1" "$entry"
		done
	}
	only '` + ignoredMark + `' "$new"
	only '?? ' "$edited"
	common=$GIT_DIR
	set --
	for tree in "$volume"; do ` + treeConfig + `; done
	for tree in "$work"; do`

// redeployLosesCommand is the release guard's walk (checkoutOnlyHere) without
// what a self-deploy carries along: the changed files of the repository's own
// checkout and what .git holds. With a code volume mounted at volume, the
// deploy source stands there and outlives the redeploy, and /var/www goes
// whole: its repository is read as a release reads a lease's, changed files,
// stashes and unsaved commits too, then the volume's checkouts outside the
// volume. Without a repository in /var/www the volume's reads it
// (besideVolume).
func redeployLosesCommand(volume string) string {
	if volume == "" {
		return noLineEndWarnings + "{ [ -e " + shellQuote(LeaseWorkDir+"/.git") + " ] || { echo " + shellQuote(LeaseWorkDir+" is no git repository, so nothing tells a person's file from a generated one. It holds:") +
			` "$(ls -A ` + shellQuote(LeaseWorkDir) + ` | head -n 20 | tr '\n' ' ')" ` + shellQuote("Run `git init -q -b main "+LeaseWorkDir+"` there and start the dev server again: git's ignored files are then named before anything redeploys. Outside a Mate, zerops_workflow action=git-push-setup brings a repository with a remote back instead") + " >&2; exit 1; }; } && " +
			eachCheckout(shellQuote(LeaseWorkDir), deployLeavesOut+listCrewFolder+checkoutOnlyHere)
	}
	body := "\ncase \"$tree/\" in " + shellQuote(volume+"/") + "*) continue;; esac" + listCrewFolder + checkoutOnlyHere
	return noLineEndWarnings + "if [ -e " + shellQuote(LeaseWorkDir+"/.git") + " ]; then " + leaseCheckoutFilesCommand() + " && " +
		leaseGitRead + shellQuote(LeaseWorkDir) + " stash list --format=" + shellQuote("%gd: %gs (pop it, commit, push)") + " && " +
		leaseUnsavedCommits("log --format="+shellQuote("commit %h %s (push its branch)")+" -n "+strconv.Itoa(leaseGuardFileLimit)) + " && " +
		eachCheckout(shellQuote(LeaseWorkDir), body) +
		"; elif [ -n \"$(ls -A " + shellQuote(LeaseWorkDir+"/.crew") + " 2>/dev/null)\" ]; then echo " +
		shellQuote(LeaseWorkDir+"/.crew holds copies whose repository, "+LeaseWorkDir+"/.git, is gone, so git cannot say what only they hold. Copy out what a person needs, delete "+LeaseWorkDir+"/.crew and start the dev server again") + " >&2; exit 1; elif [ -e " + shellQuote(volume+"/.git") + " ]; then (work=" + shellQuote(LeaseWorkDir) + " volume=" + shellQuote(volume) + "; tree=$work" +
		besideVolume + checkoutOnlyHere + "\ndone); fi && " +
		"{ [ ! -e " + shellQuote(volume+"/.git") + " ] || {" + eachCheckout(shellQuote(volume), body) + "; }; }"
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
