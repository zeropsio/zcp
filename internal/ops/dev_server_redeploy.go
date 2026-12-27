package ops

import (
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
// a folder that is another repository, and each new or edited file
// .deployignore names.
const deployLeavesOut = `
if [ -d "$tree/.git" ]; then
	new=$(GIT_OPTIONAL_LOCKS=0 git -C "$tree" -c core.quotePath=false ls-files --others --exclude-standard) || exit 1
	printf '%s\n' "$new" | sed -n 's|/$||p' | while IFS= read -r entry; do
		printf '%s\n' "$@" | grep -qxF -- "worktree $tree/$entry" || printf '?? %s/\n' "$tree/$entry"
	done
	if [ -f "$tree/.deployignore" ]; then
		edited=$(GIT_OPTIONAL_LOCKS=0 git -C "$tree" -c core.quotePath=false diff --no-ext-diff --name-only --diff-filter=d HEAD) || exit 1
		left=$(GIT_OPTIONAL_LOCKS=0 git -C "$tree" -c core.quotePath=false ls-files --cached --others --ignored --exclude-from="$tree/.deployignore") || exit 1
		{ printf '%s\n' "$new" "$edited" '@@ left' "$left"; } | awk '$0 == "@@ left" {left = 1; next} !left {own[$0] = 1; next} $0 != "" && $0 in own {print "` + ignoredMark + `" $0}'
		` + treeConfig + `
	fi;
fi`

// redeployLosesCommand is the release guard's walk (checkoutOnlyHere) without
// what a self-deploy carries along: the changed files of /var/www itself and
// what .git holds. A folder without a repository gets the one its deploy would
// make first (buildSSHCommand).
func redeployLosesCommand() string {
	return "{ " + GitEnsureRepoHeadCommand(LeaseWorkDir) + "; } >/dev/null && " + eachCheckout(shellQuote(LeaseWorkDir), deployLeavesOut+checkoutOnlyHere)
}

// RedeployLoses names the files a self-deploy of hostname from /var/www would
// lose, those of the repository's other checkouts there among them, a path in
// /var/www without that prefix. An error is no answer.
func RedeployLoses(ctx context.Context, ssh SSHDeployer, hostname string) ([]string, error) {
	readCtx, cancel := context.WithTimeout(ctx, redeployLosesTimeout)
	defer cancel()
	out, err := ssh.ExecSSH(readCtx, hostname, redeployLosesCommand())
	if err != nil {
		return nil, fmt.Errorf("read what a redeploy of %s would lose (each checkout `git worktree list` names in %s): %w", hostname, LeaseWorkDir, onlyDiagnostics(err))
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
