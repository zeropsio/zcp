package ops

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// redeployLosesTimeout bounds RedeployLoses' one walk of a dev service's
// checkouts.
const redeployLosesTimeout = time.Minute

// gitStatusCode leads a `git status --porcelain` line.
var gitStatusCode = regexp.MustCompile(`^[ MADRCUT?]{2} `)

// deployLeavesOut prints, for the repository's own checkout at $tree, what git
// does not ignore and a self-deploy (zcli's git archive) still leaves behind:
// a folder that is another repository, and each new or edited file that
// .deployignore names or .gitattributes marks export-ignore, itself or a folder
// above it. A new file is printed as an ignored one, so a generated name goes
// (builtPaths); an edited one never does.
const deployLeavesOut = `
if [ -d "$tree/.git" ]; then
	new=$(GIT_OPTIONAL_LOCKS=0 git -C "$tree" -c core.quotePath=false ls-files --others --exclude-standard) || exit 1
	printf '%s\n' "$new" | sed -n 's|/$||p' | while IFS= read -r entry; do
		printf '%s\n' "$@" | grep -qxF -- "worktree $tree/$entry" || printf '?? %s/\n' "$tree/$entry"
	done
	head=$(git -C "$tree" rev-parse -q --verify HEAD || git -C "$tree" hash-object -t tree /dev/null) || exit 1
	edited=$(GIT_OPTIONAL_LOCKS=0 git -C "$tree" -c core.quotePath=false diff --no-ext-diff --name-only --diff-filter=d "$head") || exit 1
	left=
	if [ -f "$tree/.deployignore" ]; then
		left=$(GIT_OPTIONAL_LOCKS=0 git -C "$tree" -c core.quotePath=false ls-files --cached --others --ignored --exclude-from="$tree/.deployignore") || exit 1
	fi
	marked=$(printf '%s\n' "$new" "$edited" | awk '
		{while ($0 != "") {if (!seen[$0]++) print; if (!sub("/[^/]*$", "")) break}}' |
		git -C "$tree" -c core.quotePath=false check-attr --stdin export-ignore) || exit 1
	printf '%s\n' "$new" '@@ edited' "$edited" '@@ left' "$left" '@@ marked' "$marked" | tree="$tree" awk '
		/^@@ (edited|left|marked)$/ {part = $2; next}
		$0 == "" || (part == "" && /\/$/) {next}
		part == "" || part == "edited" {own[++count] = $0; mark[count] = part == "" ? "` + ignoredMark + `" : "?? " ENVIRON["tree"] "/"; next}
		part == "left" {gone[$0] = 1; next}
		sub(/: export-ignore: set$/, "") {gone[$0] = 1}
		END {
			for (i = 1; i <= count; i++) {
				path = own[i]
				while (!(path in gone) && sub("/[^/]*$", "", path)) {}
				if (path in gone) print mark[i] own[i]
			}
		}'
	` + treeConfig + `
fi`

// redeployLosesCommand is the release guard's walk (checkoutOnlyHere) without
// what a self-deploy carries along: the changed files of the repository's own
// checkout and what .git holds. volume, when not empty, is the code volume the
// repository stands on, whose checkouts outlive the redeploy.
func redeployLosesCommand(volume string) string {
	root, lasting := LeaseWorkDir, ""
	if volume != "" {
		root, lasting = volume, "\ncase \"$tree/\" in "+shellQuote(volume+"/")+"*) continue;; esac"
	}
	return "{ [ -e " + shellQuote(root+"/.git") + " ] || { echo " + shellQuote(root+" is no git repository, so nothing tells a person's file from a generated one. Make it one (zerops_workflow action=git-push-setup brings back one with a remote, else git init and a .gitignore), then start the dev server again") + " >&2; exit 1; }; } && " +
		eachCheckout(shellQuote(root), lasting+deployLeavesOut+checkoutOnlyHere)
}

// RedeployLoses names the files a self-deploy of hostname would lose, those of
// the repository's other checkouts there among them, a path in /var/www without
// that prefix. The repository stands in /var/www, or on the code volume mounted
// at volume. An error is no answer.
func RedeployLoses(ctx context.Context, ssh SSHDeployer, hostname, volume string) ([]string, error) {
	readCtx, cancel := context.WithTimeout(ctx, redeployLosesTimeout)
	defer cancel()
	out, err := ssh.ExecSSH(readCtx, hostname, redeployLosesCommand(volume))
	if err != nil {
		return nil, fmt.Errorf("read what a redeploy of %s would lose (each checkout `git worktree list` names in %s): %w", hostname, cmp.Or(volume, LeaseWorkDir), onlyDiagnostics(err))
	}
	w := parseUnsavedWork(string(out))
	// An edit git is told not to look for travels; checkoutOnlyHere names the
	// repository's own checkout without its path.
	lost := slices.DeleteFunc(w.files, func(line string) bool {
		return strings.HasPrefix(line, " M ") && !strings.HasPrefix(line, " M /")
	})
	lost = append(lost, w.ignored...)
	for i, line := range lost {
		lost[i] = strings.TrimPrefix(gitStatusCode.ReplaceAllString(line, ""), LeaseWorkDir+"/")
	}
	return lost, nil
}
