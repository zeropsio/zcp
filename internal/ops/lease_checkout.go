package ops

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops/git"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

func verifyFetchedCommit(commit string) string {
	return "test \"$(git rev-parse --verify 'FETCH_HEAD^{commit}')\" = " + shellQuote(commit)
}

// ReadLeaseStartRef asks the origin for the exact branch the agent wants.
// An empty successful answer is an unpublished branch.
func ReadLeaseStartRef(ctx context.Context, id hq.Identity, remote, ref string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, leaseReadTimeout)
	defer cancel()
	var out, failure bytes.Buffer
	if hq.RunGit(ctx, id, []string{"ls-remote", "--refs", remote, ref}, nil, &out, &failure) != 0 {
		return "", remoteRefError(failure.String(), remote)
	}
	return parseRemoteRef(out.String(), ref)
}

// remoteRefError is why git read no ref at remote, in the words of its fatal line.
func remoteRefError(output, remote string) error {
	for line := range strings.SplitSeq(output, "\n") {
		why, fatal := strings.CutPrefix(strings.TrimSpace(line), "fatal: ")
		if !fatal {
			continue
		}
		if strings.HasPrefix(why, "repository '"+remote) && strings.HasSuffix(why, "' not found") {
			return errNoHQRepository
		}
		return fmt.Errorf("git ended with %q", strings.TrimPrefix(why, "unable to access '"+remote+"/': "))
	}
	return errors.New("HQ Git did not answer the branch ref")
}

func parseRemoteRef(out, ref string) (string, error) {
	fields := strings.Fields(out)
	if len(fields) == 0 {
		return "", nil
	}
	if len(fields) != 2 || fields[1] != ref || !topology.IsCommitID(fields[0]) {
		return "", errors.New("branch remote ref answered an invalid value")
	}
	return fields[0], nil
}

// LeaseWorkDir is where a leased container keeps its code: the checkout an
// acquire puts on the lease's branch, where its supervisor runs and where
// `zcp git` on its alias runs git.
const LeaseWorkDir = "/var/www"

// leaseDefaultBranch is the branch an empty branch means, and the one a new
// branch is cut from (DP-6).
const leaseDefaultBranch = defaultBranch

// leaseGuardFileLimit is how many unsaved files a refused release names.
const leaseGuardFileLimit = 20

// leaseSSHUnreachableExit is the exit status ssh itself gives when it cannot
// reach or enter the host (a remote command's own status is never 255 here).
const leaseSSHUnreachableExit = 255

// leaseBranchRe is the branches a lease takes: a conservative subset of git's
// ref names that cannot be read as an option and carries nothing a shell or a
// ref-format rule treats specially.
var leaseBranchRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)

// leasePoolNameRe is the shape of a pool's service hostname; it is also what
// keeps a pool name from naming a path outside the lease directory.
var leasePoolNameRe = regexp.MustCompile(`^[a-z0-9]{1,40}$`)

// leaseBaseMarker opens the line a checkout answers the main commit it cut a
// new branch from with.
const leaseBaseMarker = "@@zcp-lease base "

// leaseFromMissingMarker opens the line a checkout fails with when the branch
// it was to cut a new branch from is not on origin; leaseFromMissingExit is
// its exit status.
const (
	leaseFromMissingMarker = "the base branch is not on origin: "
	leaseFromMissingExit   = 5
)

// branchNameOK is whether branch is in leaseBranchRe's subset and git takes
// it as a branch name.
func branchNameOK(branch string) bool {
	return leaseBranchRe.MatchString(branch) && !strings.Contains(branch, "..") && !strings.Contains(branch, "//") &&
		!strings.HasSuffix(branch, "/") && !strings.HasSuffix(branch, ".") && !strings.HasSuffix(branch, ".lock")
}

func validateLeaseBranch(branch string) error {
	if !branchNameOK(branch) {
		return platform.NewPlatformError(platform.ErrInvalidParameter,
			"The branch name is not one a lease takes",
			"Use letters, digits and . _ / - only, starting with a letter or digit (e.g. feature/login)")
	}
	return nil
}

// validateLeaseRepo checks a clone URL and returns it as given, only trimmed
// of surrounding space: git clones exactly that address, and a server that
// serves `…/repo.git` may not answer `…/repo` (DP-18), so the canonical form
// (topology.CanonicalRepoURL) is for identity only. Only https URLs without
// userinfo are taken: the credential reaches git through the session-env
// helper, never through the URL (DP-6), plain http would send it in clear, and
// a value that is not a URL could be read by git as an option or a transport.
// A query or a fragment (`?private_token=…`) is refused as userinfo is: the
// URL is kept verbatim in .git/config, zcp's records, the ssh command line and
// a failed checkout's message (review R4-9).
func validateLeaseRepo(raw string) (string, error) {
	bad := platform.NewPlatformError(platform.ErrInvalidParameter,
		"repo is not a clone URL a lease takes",
		"Pass an https://host/owner/repo URL with no credentials, query or fragment in it; the pool's GIT_TOKEN authenticates the clone")
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "https://") {
		return "", bad
	}
	if strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) || strings.ContainsAny(raw, "?#") {
		return "", bad
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil {
		return "", bad
	}
	return raw, nil
}

// poolRepository is the repository a pool's leases are of, as its pair's
// ServiceMeta records it (the stand-up or the HQ wiring writes it; the one
// store, read through LeaseDeps.PoolRepository): the clone URL as recorded,
// and whether it was recorded wired in the Mate's HQ — an HQ repository,
// whose host is never the person's token's (DP-6), even once the Mate links
// to another HQ (D8). It carries no credential; compare it through
// topology.SameRepoURL, never as a string.
type poolRepository struct {
	Repo string
	HQ   bool
}

// poolRepository is the pool's recorded repository; the zero value when none
// is recorded or zcp has no reader of it.
func (d LeaseDeps) poolRepository(pool string) poolRepository {
	if d.PoolRepository == nil || !leasePoolNameRe.MatchString(pool) {
		return poolRepository{}
	}
	repo, onHQ := d.PoolRepository(pool)
	return poolRepository{Repo: strings.TrimSpace(repo), HQ: onHQ}
}

// resolveLeaseRepo is the clone URL an acquire clones, as it was given: the
// acquire's own, else the pool's recorded repository.
func resolveLeaseRepo(d LeaseDeps, pool, repo string) (string, error) {
	if strings.TrimSpace(repo) != "" {
		return validateLeaseRepo(repo)
	}
	have := d.poolRepository(pool).Repo
	if have == "" {
		return "", platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("acquire needs repo: pool '%s' has no repository recorded", pool),
			"Pass the clone URL as repo (https://host/owner/repo). A pool's repository is the one its stand-up records: zerops_standup records it for a pool that has none")
	}
	return validateLeaseRepo(have)
}

// leaseCheckoutCommand is the git script that puts workDir on branch of repo.
// It runs in the leased container over ssh. The credential is never composed
// into it: fetch authenticates through leaseCredentialHelperShell inline, which
// reads $GIT_TOKEN at request time (the pool's own env reaches its
// containers) and answers nothing without it, so a missing token reads as
// git's "terminal prompts disabled", not as a rejected empty password. repo
// and branch are shell-quoted; the caller has validated both.
//
// An existing origin/<branch> is checked out tracking it; a branch that does
// not exist yet is cut without tracking it (a push of the new branch must not
// target main) — from base, the main commit its group's other leases were cut
// from, or from origin/main when base is no commit id (DP-17) — and the
// command answers the commit it cut from on a leaseBaseMarker line
// (checkoutBase). A base origin does not have fails the command naming it:
// the branch is never cut from another commit than its group's. Files the
// image left that the branch does not track are removed; ignored files stay
// (never clean -x). Before any of it the checkout settles a clone zcp started
// while the container was warm (leaseWarmCheckoutSteps, DP-32): it takes a
// finished one of repo, so the fetch and the checkout move only what changed,
// and removes any other. For an https origin the repository keeps the same helper
// (leaseCredentialHelperConfig), so the agent's own push authenticates the
// same way. hqURL is the Mate's HQ, "" on a container not linked to one: a
// repository on it is fetched blobless (leaseFetchStep) with no helper of the
// command's own, as the command runs relayed (LeaseDeps.HQGit): the session's
// helper answers HQ with the Mate's project key, and nothing in the
// container holds a credential for HQ. It keeps only a helper that answers
// nothing and names `zcp git` to a plain caller (leaseHQHintHelperConfig).
// It is the checkout of the pool's own recorded repository: the pool's
// GIT_TOKEN answers its host (leaseTokenScope).
func leaseCheckoutCommand(workDir, repo, branch, base, hqURL string) string {
	return leaseCheckoutStartCommand(workDir, repo, branch, base, "", hqURL, leaseHelperScope(repo), leaseRecord{})
}

func leaseCheckoutStartCommand(workDir, repo, branch, base, from, hqURL, tokenScope string, rec leaseRecord) string {
	head, cut, noWork := leaseCheckoutSteps(workDir, repo, branch, base, from, hqURL, tokenScope, rec, false)
	return strings.Join(slices.Concat(head, cut, noWork), " && ")
}

// leaseCheckoutSteps are a checkout command's steps in three runs: head
// enters the work dir and takes its flock; cut settles a warm clone, fetches
// and puts the work dir on the branch — every step that changes work, stopped
// before overwriting an ignored file or a secret (keepOwn); noWork
// are the steps after the cut that change none: the git identity, the ignore
// lines (leaseIgnoreCommand), the hook for private keys (git.KeyHookCommand),
// the credential helpers and the stable number. from is the branch a branch new to
// origin is cut from instead of main when base is no commit id ("" for main).
// A from origin does not have fails the command naming it (exit
// leaseFromMissingExit), whatever the branch: nothing is cut from another
// commit instead. A branch origin has is tracked as it is there, and a base
// commit wins over from: from never rewrites a branch (DP-6). from is
// shell-quoted; the caller has validated it. tokenScope is the one host the
// pool's GIT_TOKEN answers for (leaseTokenScope).
func leaseCheckoutSteps(workDir, repo, branch, base, from, hqURL, tokenScope string, rec leaseRecord, refuseNewCut bool) (head, cut, noWork []string) {
	q := shellQuote
	base = cmp.Or(rec.StartHead, base)
	cutFrom := "origin/" + leaseDefaultBranch
	if from != "" {
		cutFrom = q("origin/" + from)
	}
	baseCheck := ""
	if topology.IsCommitID(base) {
		cutFrom = q(base)
		baseCheck = "{ git rev-parse -q --verify " + q(base+"^{commit}") + " >/dev/null || { echo " +
			q("the branch's base commit "+base+" is not on origin") + " >&2; exit 3; }; } && "
	}
	baseReport := "printf '" + leaseBaseMarker + "%s\\n' \"$(git rev-parse " + cutFrom + ")\""
	own := keepOwn(cutFrom)
	newBranch := baseCheck + own + " && git checkout -q -f -B " + q(branch) + " --no-track " + cutFrom + " && " + baseReport
	if rec.Start != nil && rec.Start.Base != nil {
		ref := fmt.Sprintf("refs/changes/%d/versions/%d/head", rec.Start.Base.Number, rec.Start.Base.Version)
		// Keep the verified head among known remote objects so the release
		// guard counts only the agent's own unpushed commits.
		kept := fmt.Sprintf("refs/remotes/"+gitKeptRemote+"/%d/%d", rec.Start.Base.Number, rec.Start.Base.Version)
		newBranch = "{ GIT_TERMINAL_PROMPT=0 git fetch -q --no-tags --no-recurse-submodules --filter=blob:none origin " + q(ref+":"+kept) +
			" || exit " + strconv.Itoa(leaseStartFetchExit) + "; } && " +
			"{ " + verifyFetchedCommit(rec.StartHead) + " || exit " + strconv.Itoa(leaseStartHeadMismatchExit) + "; } && " + newBranch
	}
	if len(rec.Combine) != 0 {
		// The named branch is the completion marker used by resume. Publish it
		// locally only after every merge made it into the detached checkout.
		commits := make([]string, 0, 1+len(rec.Combine))
		commits = append(commits, cutFrom)
		for _, src := range rec.Combine {
			commits = append(commits, q(src.Head))
		}
		own = keepOwn(commits...)
		newBranch = combineLeaseBranch(baseCheck+own+" && git checkout -q -f --detach "+cutFrom+" && "+baseReport, rec.Combine) +
			" && git checkout -q -B " + q(branch) + " --no-track HEAD"
	}
	if refuseNewCut {
		newBranch = "exit " + strconv.Itoa(leaseStartUnverifiedExit)
	}
	lockWarm, settleWarm := leaseWarmCheckoutSteps(repo)
	head = []string{"cd " + q(workDir), leaseWarmGoStop, lockWarm}
	cut = []string{
		// A copy with no commit of its own, or a warm clone, holds what the image
		// left, never the agent's files.
		"{ mine=; [ -f .git/" + leaseWarmStateFile + " ] || ! git rev-parse -q --verify HEAD >/dev/null 2>&1 || mine=1; }",
		settleWarm,
		"{ [ -d .git ] || git init -q; }",
		"{ git remote add origin " + q(repo) + " 2>/dev/null || git remote set-url origin " + q(repo) + "; }",
		leaseFetchStep(repo, hqURL, tokenScope),
	}
	if from != "" {
		cut = append(cut, "{ git rev-parse --verify -q "+q("refs/remotes/origin/"+from)+" >/dev/null || { echo "+
			q(leaseFromMissingMarker+from)+" >&2; exit "+strconv.Itoa(leaseFromMissingExit)+"; }; }")
	}
	cut = append(cut,
		leaseClearInstalled,
		"if git rev-parse --verify -q "+q("refs/remotes/origin/"+branch)+" >/dev/null; then "+
			keepOwn(q("origin/"+branch))+" && git checkout -q -f -B "+q(branch)+" --track "+q("origin/"+branch)+"; else "+newBranch+"; fi",
		"git clean -fd -q",
	)
	// The branch is in place once cut ends: a step after it that fails (a
	// stale .git/config.lock) never refuses the lease, it answers
	// leaseUnsetMarker naming what it left unset (leaseUnsetNote).
	unsetOnFail := func(step, what string) string {
		return "{ " + step + " || echo " + q(leaseUnsetMarker+what) + "; }"
	}
	// A fresh pool container carries no git identity; the agent's first
	// commit needs one (set-if-absent, never over the image's).
	noWork = []string{unsetOnFail(gitIdentityEnsureFragment(), "the git identity (user.name, user.email)")}
	noWork = append(noWork, unsetOnFail(leaseIgnoreCommand(), "the rule that keeps a .env out of commits (.git/info/exclude)"),
		unsetOnFail(git.KeyHookCommand(), "the hook that keeps private keys out of commits"))
	if persist := leaseCredentialHelperConfig(repo, hqURL, tokenScope); persist != "" {
		noWork = append(noWork, unsetOnFail(persist, "the credential helper git fetches and pushes with"))
	}
	if hint := leaseHQHintHelperConfig(repo, hqURL); hint != "" {
		noWork = append(noWork, unsetOnFail(hint, "the helper that says how to reach HQ outside `zcp git`"))
	}
	// The container's stable number, which its preview port follows; only
	// the container knows it (leaseSlotMarker).
	noWork = append(noWork, `printf '`+leaseSlotMarker+`%s\n' "${ZEROPS_StableNumber:-}"`)
	return head, cut, noWork
}

// keepOwn ends a checkout before it changes a file of an agent's copy when a
// switch to one of commits would overwrite an ignored file or an untracked secret.
func keepOwn(commits ...string) string {
	ignored := "for target in " + strings.Join(commits, " ") + "; do " +
		git.OwnIgnoredRead("HEAD", `"$target"`, "") + " || exit 1; done"
	return "{ [ -z \"$mine\" ] || { own=$(" + git.OwnSecretsRead("", commits...) + " && " + ignored + ") || exit 1; " +
		"[ -z \"$own\" ] || { printf '%s\\n' \"$own\" >&2; exit " + strconv.Itoa(leaseOwnFileExit) + "; }; }; }"
}

// leaseIgnoreCommand adds what no commit of a start takes (hq.Ignores) to the
// copy's own exclude file, once each. git then leaves such a file out of an
// `add -A`, whatever the repository's .gitignore lacks; a tracked one, one the
// .gitignore takes back and one added with -f stay as git treats them.
func leaseIgnoreCommand() string {
	lines := make([]string, 0, 4)
	for _, line := range hq.Ignores() {
		lines = append(lines, shellQuote(line))
	}
	return `( x="$(git rev-parse --git-path info/exclude)" && mkdir -p "${x%/*}" && for p in ` + strings.Join(lines, " ") +
		`; do grep -qxF -- "$p" "$x" 2>/dev/null || printf '\n%s\n' "$p" >>"$x" || exit 1; done )`
}

// combineLeaseBranch verifies all source heads before cutting. Each sibling
// builds the same merge sequence from the group's main commit.
func combineLeaseBranch(cut string, sources []leaseStartHead) string {
	verify, merges := make([]string, 0, len(sources)), make([]string, 0, len(sources))
	for _, src := range sources {
		verify = append(verify, "{ test \"$(git rev-parse --verify "+shellQuote("refs/remotes/origin/"+src.Branch+"^{commit}")+")\" = "+shellQuote(src.Head)+
			" || exit "+strconv.Itoa(leaseCombineMovedExit)+"; }")
		identity := " GIT_AUTHOR_NAME=" + shellQuote(DeployGitIdentity.Name) + " GIT_COMMITTER_NAME=" + shellQuote(DeployGitIdentity.Name) +
			" GIT_AUTHOR_EMAIL=" + shellQuote(DeployGitIdentity.Email) + " GIT_COMMITTER_EMAIL=" + shellQuote(DeployGitIdentity.Email)
		merges = append(merges, "{ stamp=$(git show -s --format=%cI "+shellQuote(src.Head)+") && GIT_AUTHOR_DATE=\"$stamp\" GIT_COMMITTER_DATE=\"$stamp\""+identity+
			" git -c core.hooksPath=/dev/null -c commit.gpgsign=false merge --no-edit --no-ff -m "+shellQuote("Combine "+src.Branch)+" "+shellQuote(src.Head)+
			" || exit "+strconv.Itoa(leaseCombineFailedExit)+"; }")
	}
	return strings.Join(slices.Concat(verify, []string{cut}, merges), " && ")
}

// leaseResumedMarker is the line a resumed checkout answers when the branch was
// cut in the container already (leaseResumeCommandFrom); leaseUnfinishedExit
// is the status it exits with when the container holds work it cannot tell
// from an unfinished checkout's.
const (
	leaseResumedMarker         = "@@zcp-lease resumed"
	leaseUnfinishedExit        = 7
	leaseStartHeadMismatchExit = 9
	leaseStartUnverifiedExit   = 10
	leaseCombineMovedExit      = 11
	leaseCombineFailedExit     = 12
	leaseStartFetchExit        = 13
	leaseOwnFileExit           = 14
)

// ownFileRefusal refuses a checkout that would write over the files of the
// copy alias that out names.
func ownFileRefusal(alias, branch, out string) *platform.PlatformError {
	files := git.ParseOwnSecrets(out)
	return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		fmt.Sprintf("Lease %s holds its own %s, and a checkout of branch %s would write another version over it, so zcp stopped before it", alias, strings.Join(files, ", "), branch),
		topology.KeepOutFiles(alias, LeaseWorkDir, files)+", then acquire the same branch again")
}

// leaseUnsetMarker opens the line a checkout answers for each step after the
// cut that failed (leaseCheckoutSteps' noWork), naming what it left unset.
const leaseUnsetMarker = "@@zcp-lease unset "

// checkoutUnset is what a checkout's answer says it left unset, in order.
func checkoutUnset(out string) []string {
	var unset []string
	for line := range strings.SplitSeq(out, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), leaseUnsetMarker); ok {
			unset = append(unset, v)
		}
	}
	return unset
}

// leaseUnsetNote is what a lease says when its checkout put the branch in
// place but left part of the work dir's git config unset; "" when nothing.
func leaseUnsetNote(unset []string) string {
	if len(unset) == 0 {
		return ""
	}
	return "the branch is checked out, but zcp could not set " + strings.Join(unset, " and ") + " in " + LeaseWorkDir +
		"'s git config (a stale .git/config.lock, or a read-only config): commits or pushes may fail until it is set; " +
		"acquiring the same branch again sets it without touching the work"
}

// leaseResumeCommandFrom is the checkout of a lease zcp already holds, whose
// checkout may have been cut short (zcp stopped mid-checkout): one script that
// decides under the work dir's flock (leaseWarmCheckoutSteps), so nothing
// changes between the look and the act.
//   - refs/heads/<branch> exists: the cut happened. Only the steps that change
//     no work run, wherever HEAD is (the agent may be rebasing, bisecting or
//     on another branch); the answer is leaseResumedMarker and, when origin
//     lacks the branch, the base it was cut from as the merge base of the
//     branch and origin/main (leaseBaseMarker), and whether the copy's
//     install ended well (leaseInstalledRead).
//   - a warm clone zcp started is still unsettled, or the work dir has no
//     local branch, stash or change (no .git, or a bare `git init`): nothing of
//     the agent's is there, so the whole checkout runs.
//   - anything else, a git read that fails included: exit
//     leaseUnfinishedExit, nothing changed.
//
// Nothing here ever forces a checkout over a branch HEAD is on.
func leaseResumeCommandFrom(workDir, repo, branch, base, from, hqURL, tokenScope string, rec leaseRecord, refuseNewCut bool) string {
	q := shellQuote
	head, cut, noWork := leaseCheckoutSteps(workDir, repo, branch, base, from, hqURL, tokenScope, rec, refuseNewCut)
	ref := q("refs/heads/" + branch)
	readBase := "b=$(git merge-base " + ref + " " + q("refs/remotes/origin/"+leaseDefaultBranch) + " 2>/dev/null)"
	if rec.StartHead != "" {
		readBase = "b=" + q(rec.StartHead)
	}
	cutBase := "{ git rev-parse -q --verify " + q("refs/remotes/origin/"+branch) + " >/dev/null || " +
		"{ " + readBase + " && " +
		"printf '" + leaseBaseMarker + "%s\\n' \"$b\"; } || :; }"
	resumed := slices.Concat([]string{"echo " + q(leaseResumedMarker), cutBase, leaseInstalledRead(branch)}, noWork)
	// A read that fails (a corrupt index, a lock) is never read as empty:
	// each $(...) is checked on its own, so a failure leaves the work dir
	// undecided and the script refuses (leaseUnfinishedExit).
	nothingOfTheAgents := "{ [ -f .git/" + leaseWarmStateFile + " ] || [ ! -e .git ] || " +
		"{ r=$(git for-each-ref refs/heads refs/stash) && s=$(git" + gitChangedFiles + ") && [ -z \"$r$s\" ]; }; }"
	return strings.Join(head, " && ") + " && if git rev-parse -q --verify " + ref + " >/dev/null 2>&1; then " +
		strings.Join(resumed, " && ") + "; elif " + nothingOfTheAgents + "; then " +
		strings.Join(slices.Concat(cut, noWork), " && ") + "; else echo " +
		q("the work dir holds a checkout zcp cannot tell from the agent's work, and branch "+branch+" was never cut in it") +
		" >&2; exit " + strconv.Itoa(leaseUnfinishedExit) + "; fi"
}

// leaseFetchStep is the checkout's fetch of origin: with the lease's own
// helper alone for a repository outside HQ (leaseCredentialHelperShell), and
// with none of its own for one on the Mate's HQ (hqURL), which a relayed
// session's helper answers — a `-c credential.helper=` would clear it.
// A repository on HQ is fetched blobless with the default refspec, as the
// Mate's dev checkout is (hq_base_branch.go): every branch's commits and
// trees, so merge-base, rebase and log are whole, and file contents only as
// git needs them — HEAD's at the checkout, older ones on demand through the
// relay a `zcp git <alias>` runs in (git records origin as the promisor
// remote, so later fetches keep the filter). A narrowed refspec would save
// about 1.6 % and break a new branch's cut, `from` and the release guard's
// count (followup-lease §1.4).
func leaseFetchStep(repo, hqURL, tokenScope string) string {
	if IsHQRemote(repo, hqURL) {
		return "GIT_TERMINAL_PROMPT=0 git fetch -q --prune --filter=blob:none origin"
	}
	return "GIT_TERMINAL_PROMPT=0 git " + leaseInlineHelperArgs(leaseCredentialHelperShell(tokenScope)) + " fetch -q --prune origin"
}

// leaseCredentialHelperShell is the helper a lease authenticates with outside
// the Mate's HQ — inline at the checkout's fetch and a warm clone's, and kept
// in the repository for its origin's host: it answers a get with the invoking
// session's $GIT_TOKEN (the pool's secret reaches every ssh session in its
// containers), so the agent's own push over the alias needs no credential
// typed or stored; the config holds only this script. The pool's GIT_TOKEN is
// the person's token for one git host, so the helper reads the host= git asks
// for and answers only scope — that host, with its port when not 443
// (leaseTokenScope) — and nothing for any other host, nor without GIT_TOKEN
// (git run through the mount on the zcp side), never an empty password, so git
// goes on to its next helper (review R4-2). "" when scope is no host it can
// match: no helper at all. The reset at release takes it away with /var/www.
// The helper reads git's request to its end and matches its host= — the
// host, with its port when the URL names one — against scope, letter case
// aside (hostCasePattern).
func leaseCredentialHelperShell(scope string) string {
	pattern, ok := hostCasePattern(scope)
	if !ok {
		return ""
	}
	return `!f() { test "$1" = get || return 0; test -n "$` + GitTokenEnvKey + `" || return 0; h=; ` +
		`while IFS= read -r l; do case $l in host=*) h=${l#host=};; esac; done; ` +
		`case $h in ` + pattern + `) ;; *) return 0;; esac; ` +
		`echo username=oauth2; echo "password=$` + GitTokenEnvKey + `"; }; f`
}

// hostCasePattern is a shell case pattern matching scope — a host, lowercase
// or not, with an optional :port — in any letter case, as git passes the host
// the URL names: each letter as a bracket pair of its two cases, digits, dots,
// hyphens and the port's colon as they are; a scope without a port also
// matches its explicit :443. false for an empty scope or one holding anything
// else, which no pattern is built from.
func hostCasePattern(scope string) (string, bool) {
	if scope == "" {
		return "", false
	}
	var b strings.Builder
	for _, r := range strings.ToLower(scope) {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteString("[" + string(r) + strings.ToUpper(string(r)) + "]")
		case r >= '0' && r <= '9', r == '.', r == '-', r == ':':
			b.WriteRune(r)
		default:
			return "", false
		}
	}
	pattern := b.String()
	if !strings.Contains(scope, ":") {
		pattern += "|" + pattern + ":" + defaultHTTPSPort
	}
	return pattern, true
}

// leaseInlineHelperArgs are the `-c` arguments that hand one git call helper
// alone: the reset drops every helper configured before it; without a helper
// git asks none.
func leaseInlineHelperArgs(helper string) string {
	if helper == "" {
		return "-c credential.helper="
	}
	return "-c credential.helper= -c credential.helper=" + shellQuote(helper)
}

// leaseHelperScope is the scope a lease's helper answers for remoteURL: its
// host, lowercase, with its port when it names one other than 443
// (scopeWithPort); "" for a remote that is not https or whose host can be no
// scope (gitCredentialScopeHost).
func leaseHelperScope(remoteURL string) string {
	if !strings.HasPrefix(strings.ToLower(remoteURL), httpsScheme+"://") {
		return ""
	}
	host, ok := gitCredentialScopeHost(remoteURL)
	if !ok {
		return ""
	}
	return strings.ToLower(scopeWithPort(remoteURL, host))
}

// leaseCredentialHelperConfig is the git command that persists the lease's
// helper for an https repo outside the Mate's HQ (hqURL), scoped by the rule
// a dev service's checkout is (persistedHelperScope); "" for a repository on
// HQ — whose git the agent runs relayed, `zcp git <alias>`, so the container
// keeps no credential for it (leaseHQHintHelperConfig) — any other repo, a host that can be no scope, or a
// repository on another host than tokenScope, which its helper would never
// answer.
func leaseCredentialHelperConfig(repo, hqURL, tokenScope string) string {
	if !strings.HasPrefix(repo, httpsScheme+"://") || IsHQRemote(repo, hqURL) {
		return ""
	}
	scope, _, ok := persistedHelperScope(repo, hqURL, "", "")
	if !ok || !strings.EqualFold(scope, tokenScope) {
		return ""
	}
	helper := leaseCredentialHelperShell(tokenScope)
	if helper == "" {
		return ""
	}
	return "git config --replace-all " + shellQuote("credential.https://"+scope+".helper") + " " + shellQuote(helper)
}

// leaseHQHintMessage is what a git outside zcp's relayed session in a lease
// of an HQ repository prints when it asks HQ for a credential — a fetch, a
// push, or the lazy fetch of an old file's contents the blobless checkout
// (leaseFetchStep) left on HQ.
const leaseHQHintMessage = "zcp: this repository is on the Mate's HQ and this git ran outside zcp, so it has no credential for HQ: " +
	"run it as zcp git <alias> <git args> from the Mate. Old file contents (log -p, blame, show <old>:<file>, a diff with an old commit) " +
	"come from HQ on demand, so a tool reading them outside zcp git fails here"

// leaseHQHintHelperConfig is the git command that persists, for a repository
// on the Mate's HQ alone, a credential helper scoped to HQ's host that answers
// nothing, says why (leaseHQHintMessage) and answers quit=1, so git stops
// there and never prompts, a terminal under `ssh -t` included: a plain ssh git or a tool in the
// container that needs HQ — an old blob of the blobless checkout above all —
// then fails naming `zcp git` rather than with git's bare "could not read
// Username". A relayed session clears every persisted helper before its own
// (credential.helper= first: buildRelayedScriptCommand, `zcp git`'s argv), so
// only plain callers ever reach it. An empty value goes first: it resets the
// helpers git read before the checkout's own — the Mate's global HQ helper
// (HQGitHelper) above all, which would otherwise answer the Mate's shell on
// the mount ahead of the hint. "" for any other repository.
func leaseHQHintHelperConfig(repo, hqURL string) string {
	key, helper, ok := leaseHQHint(repo, hqURL)
	if !ok {
		return ""
	}
	return "git config --replace-all " + shellQuote(key) + " '' && git config --add " + shellQuote(key) + " " + shellQuote(helper)
}

// leaseHQHint is the hint helper's config key and value for a repository on
// the Mate's HQ (leaseHQHintHelperConfig); ok is false for any other.
func leaseHQHint(repo, hqURL string) (key, helper string, ok bool) {
	scope := leaseHelperScope(repo)
	if scope == "" || !IsHQRemote(repo, hqURL) {
		return "", "", false
	}
	return "credential.https://" + scope + ".helper",
		`!f() { [ "$1" = get ] || return 0; echo ` + shellQuote(leaseHQHintMessage) + ` >&2; echo quit=1; }; f`, true
}

// RefreshLeaseHQHints writes the hint, its reset first, into every HQ lease
// checkout mounted under mountBase, as an acquire writes it now
// (leaseHQHintHelperConfig): a lease taken before the reset existed holds the
// hint alone, and once the Mate's global HQ helper is written (HQGitHelper)
// that helper would answer plain git on the mount ahead of the hint. A lease
// whose mount holds no checkout is skipped; it answers the aliases written.
func RefreshLeaseHQHints(ctx context.Context, stateDir, mountBase, hqURL string) ([]string, error) {
	leases, err := LeaseBranches(stateDir)
	if err != nil {
		return nil, err
	}
	var written []string
	for _, lease := range leases {
		key, helper, ok := leaseHQHint(lease.Repo, hqURL)
		if !ok {
			continue
		}
		gitDir := filepath.Join(mountBase, lease.Alias, ".git")
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		reset := exec.CommandContext(cctx, "git", "--git-dir", gitDir, "config", "--replace-all", key, "")
		err := reset.Run()
		if err == nil {
			err = exec.CommandContext(cctx, "git", "--git-dir", gitDir, "config", "--add", key, helper).Run()
		}
		cancel()
		if err != nil {
			continue // not mounted, or no checkout there
		}
		written = append(written, lease.Alias)
	}
	return written, nil
}

// The pool's GIT_TOKEN is the person's token for one git host, and the
// repository an acquire names may be on any (a URL from a README, an issue or
// a page): so it answers one scope (leaseTokenScope), and an acquire naming
// a repository on another host fetches without it (review R4-2).

// poolTokenScopePath is zcp's record of the scope a pool's GIT_TOKEN answers
// when its recorded repository names none outside the Mate's HQ
// (.zcp/state/leases/pools/<pool>.token-scope.json, mode 0600).
func poolTokenScopePath(stateDir, pool string) string {
	return filepath.Join(leaseDir(stateDir), "pools", pool+".token-scope.json")
}

// poolTokenScope is that record: a host, with its port when not 443, never a
// credential.
type poolTokenScope struct {
	Scope string `json:"scope"`
}

// readPoolTokenScope is the scope zcp recorded for the pool's GIT_TOKEN, ""
// when it recorded none (or the record names nothing a helper matches).
func readPoolTokenScope(stateDir, pool string) string {
	if stateDir == "" || !leasePoolNameRe.MatchString(pool) {
		return ""
	}
	raw, err := os.ReadFile(poolTokenScopePath(stateDir, pool))
	if err != nil {
		return ""
	}
	var rec poolTokenScope
	if json.Unmarshal(raw, &rec) != nil {
		return ""
	}
	if _, ok := hostCasePattern(rec.Scope); !ok {
		return ""
	}
	return rec.Scope
}

// storePoolTokenScope records scope as the one the pool's GIT_TOKEN answers,
// atomically with mode 0600.
func storePoolTokenScope(stateDir, pool, scope string) error {
	if stateDir == "" || !leasePoolNameRe.MatchString(pool) {
		return errors.New("no state directory or an unusable pool name")
	}
	path := poolTokenScopePath(stateDir, pool)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	data, err := json.Marshal(poolTokenScope{Scope: scope})
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	if err := atomicWriteFile(path, data); err != nil {
		return fmt.Errorf("token scope of %s: %w", pool, err)
	}
	return nil
}

// leaseTokenScope is the one scope the pool's GIT_TOKEN answers, and whether
// repo binds it: the host of the pool's recorded repository when that is
// outside the Mate's HQ (DP-5); else the scope zcp recorded when it bound the
// token; else — no repository outside HQ and nothing bound yet, as in a Mate
// whose pools are of HQ repositories — repo's own host, which binds it once
// its checkout worked (bind true). "" when none applies (repo "" or on HQ):
// no GIT_TOKEN helper at all.
func leaseTokenScope(d LeaseDeps, pool, repo string) (scope string, bind bool) {
	hqURL := d.hqAddress()
	def := d.poolRepository(pool)
	if def.Repo != "" && !def.HQ && !IsHQRemote(def.Repo, hqURL) {
		return leaseHelperScope(def.Repo), false
	}
	if recorded := readPoolTokenScope(d.StateDir, pool); recorded != "" {
		return recorded, false
	}
	if repo == "" || IsHQRemote(repo, hqURL) || def.HQ && topology.SameRepoURL(def.Repo, repo) {
		return "", false
	}
	scope = leaseHelperScope(repo)
	return scope, scope != ""
}

// hqAddress is the address of the HQ this container presents itself to, read now; ""
// when there is none.
func (d LeaseDeps) hqAddress() string {
	if d.HQAddress == nil {
		return ""
	}
	return d.HQAddress()
}

// leaseCheckedOut is what a checkout answers: the main commit it cut a new
// branch from ("" when it tracked the branch origin has), the container's
// stable number (0 when its session had none), and what it did with a clone
// zcp started while the container was warm (checkoutWarm: used, discarded, ""
// for none), and whether a resumed checkout found the branch cut already
// (leaseResumeCommandFrom), so it changed no work, and what of the git config
// it left unset (leaseUnsetMarker).
type leaseCheckedOut struct {
	base         string
	stableNumber int
	warm         string
	resumed      bool
	unset        []string
	// uninstalled is why a resumed copy needs its install again.
	uninstalled string
}

// checkoutLease puts the leased container's /var/www on the branch, a new one
// cut from base (leaseCheckoutCommand), and returns the main commit it cut a
// new branch from and the container's stable number. A failure carries the
// ssh error (git's stderr rides in it) and classifies auth failures so the
// credential contract reaches the agent.
func checkoutLease(ctx context.Context, d LeaseDeps, rec leaseRecord, repo, branch, base, from string) (leaseCheckedOut, error) {
	return runLeaseCheckout(ctx, d, rec, repo, branch, func(hqURL, tokenScope string) string {
		return leaseCheckoutStartCommand(LeaseWorkDir, repo, branch, base, from, hqURL, tokenScope, rec)
	})
}

// resumeLeaseCheckout is checkoutLease of a lease zcp already holds
// (leaseResumeCommandFrom): resumed when the branch was cut in it already and
// only the steps that change no work ran; a container holding work zcp cannot
// tell from an unfinished checkout's is refused, nothing changed.
func resumeLeaseCheckout(ctx context.Context, d LeaseDeps, rec leaseRecord, repo, branch, base, from string) (leaseCheckedOut, error) {
	var startErr error
	if rec.Base == "" && rec.Start != nil && rec.Start.Base != nil {
		if rec.HQ == nil {
			startErr = leaseStartUnavailable("This lease's repository is outside this Mate's HQ.")
		} else {
			startErr = verifyLeaseStart(d.StartSource, rec.HQ.AppID, rec.HQ.Repo, rec.Start.Base, rec.StartHead)
		}
	}
	got, err := runLeaseCheckout(ctx, d, rec, repo, branch, func(hqURL, tokenScope string) string {
		return leaseResumeCommandFrom(LeaseWorkDir, repo, branch, base, from, hqURL, tokenScope, rec, startErr != nil)
	})
	if startErr != nil && exitStatus(err) == leaseStartUnverifiedExit {
		return got, abandonLease(ctx, d, rec, startErr)
	}
	return got, err
}

// runLeaseCheckout runs the checkout script (script of the Mate's HQ address
// and the pool token's scope) in rec's container and reads its answer.
func runLeaseCheckout(ctx context.Context, d LeaseDeps, rec leaseRecord, repo, branch string, script func(hqURL, tokenScope string) string) (leaseCheckedOut, error) {
	hqURL := d.hqAddress()
	tokenScope, bind := leaseTokenScope(d, rec.PoolHostname, repo)
	onHQ := IsHQRemote(repo, hqURL)
	out, err := d.gitSSH(onHQ).ExecSSH(ctx, rec.alias(), script(hqURL, tokenScope))
	if err == nil {
		if bind {
			_ = storePoolTokenScope(d.StateDir, rec.PoolHostname, tokenScope)
		}
		cut, _ := checkoutBase(string(out))
		return leaseCheckedOut{base: cut, stableNumber: checkoutSlot(string(out)), warm: checkoutWarm(string(out)),
			resumed: strings.Contains(string(out), leaseResumedMarker), unset: checkoutUnset(string(out)), uninstalled: checkoutUninstalled(string(out))}, nil
	}
	if exitStatus(err) == leaseUnfinishedExit {
		pe := platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("zcp's lease %s of branch %s is still reserved, but the branch was never cut in it and its %s holds a checkout zcp cannot tell from work (zcp stopped mid-checkout, or a failed checkout's hand-back was refused); zcp keeps one lease per repository, branch and pool, so nothing was changed", rec.alias(), branch, LeaseWorkDir),
			fmt.Sprintf("Release it, then acquire again: zerops_lease action=release lease=%s — its guard names the work and a discard mark. Use the mark only for files left by the unfinished checkout", rec.alias()))
		pe.Cause = err
		return leaseCheckedOut{}, pe
	}
	switch exitStatus(err) {
	case leaseOwnFileExit:
		said := ""
		var kept *platform.SSHExecError
		if errors.As(err, &kept) {
			said = kept.Output
		}
		return leaseCheckedOut{}, ownFileRefusal(rec.alias(), branch, said)
	case leaseStartHeadMismatchExit:
		return leaseCheckedOut{}, LeaseBaseMoved()
	case leaseStartFetchExit:
		var failed *platform.SSHExecError
		if errors.As(err, &failed) && strings.Contains(failed.Output, "couldn't find remote ref") {
			return leaseCheckedOut{}, LeaseBaseMoved()
		}
		return leaseCheckedOut{}, leaseStartUnavailable("HQ Git did not answer with the kept Accepted version.")
	case leaseCombineMovedExit:
		return leaseCheckedOut{}, platform.NewPlatformError(platform.ErrInvalidParameter,
			"One of the changes' working heads moved before the combination, so nothing was combined.", "Read the changes again, then acquire with combine.")
	case leaseCombineFailedExit:
		pe := platform.NewPlatformError(platform.ErrSSHDeployFailed,
			"Git could not merge the named changes together, so no combined branch was created.", "Read Git's error before trying the combination again.")
		pe.Cause = err
		return leaseCheckedOut{}, pe
	}
	code, suggestion := classifyCheckoutFailure(err, onHQ)
	tokenCode := code == platform.ErrGitTokenMissing || code == platform.ErrGitTokenInvalid
	if repoScope := leaseHelperScope(repo); tokenCode && repoScope != "" && !strings.EqualFold(repoScope, tokenScope) {
		code, suggestion = platform.ErrPrerequisiteMissing, foreignHostSuggestion(repoScope, tokenScope)
	}
	pe := platform.NewPlatformError(code,
		fmt.Sprintf("Git could not check out branch %s of %s in %s of the lease %s", branch, repo, LeaseWorkDir, rec.alias()), suggestion)
	pe.Cause = err
	return leaseCheckedOut{}, pe
}

// leaseSlotMarker opens the line a checkout answers the container's stable
// number on (ZEROPS_StableNumber, empty when the session has none).
const leaseSlotMarker = "@@zcp-lease slot "

// checkoutSlot is the stable number a checkout's answer names, 0 when it
// names none.
func checkoutSlot(out string) int {
	for line := range strings.SplitSeq(out, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line)+" ", leaseSlotMarker); ok {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

// checkoutBase is the commit a checkout's answer says it cut a new branch
// from, false when it says none (it tracked the branch origin has).
func checkoutBase(out string) (string, bool) {
	for line := range strings.SplitSeq(out, "\n") {
		if base, ok := strings.CutPrefix(strings.TrimSpace(line), leaseBaseMarker); ok && topology.IsCommitID(base) {
			return base, true
		}
	}
	return "", false
}

// classifyCheckoutFailure maps git's stderr (and ssh's exit status) to an error
// code and what to do about it. onHQ: the repository is on the Mate's HQ,
// whose git zcp answers with the Mate's project key, no user's token
// (hqLeaseCredentialSuggestion).
func classifyCheckoutFailure(err error, onHQ bool) (code, suggestion string) {
	var sshErr *platform.SSHExecError
	out := ""
	if errors.As(err, &sshErr) {
		out = strings.ToLower(sshErr.Output)
	}
	switch {
	case onHQ && topology.HQNotNow(out):
		return platform.ErrSSHDeployFailed,
			"HQ does not serve the repository for now: nothing is wrong with its address, the branch or the credential. Wait a minute, then make the same call again"
	case containsAny(out, "could not read username", "could not read password", "terminal prompts disabled"):
		if onHQ {
			return platform.ErrPrerequisiteMissing, hqLeaseCredentialSuggestion("git asked for a credential and nothing answered it: that git ran outside zcp's relayed session (a plain ssh or git), which stores no credential in the container")
		}
		return platform.ErrGitTokenMissing,
			"git asked for a credential and the container's session had none: the pool's GIT_TOKEN secret is not set (or is empty). Private repositories need it"
	case containsAny(out, "authentication failed", "invalid username or password", "invalid credentials",
		"permission denied", "error: 401", "error: 403", "password authentication was removed"):
		if onHQ {
			return platform.ErrPrerequisiteMissing, hqLeaseCredentialSuggestion("HQ refused the Mate's project key zcp presented: the Mate is not linked to HQ, or HQ no longer admits it (the Mate's /mate/setup.json says why)")
		}
		return platform.ErrGitTokenInvalid,
			"The remote refused the pool's GIT_TOKEN (bad, expired or without access to this repository)"
	}
	if strings.Contains(out, "while it was warm") {
		return platform.ErrSSHDeployFailed,
			"A clone zcp started in the container while it was warm would not stop or could not be removed, so nothing was checked out on top of it. The container went back with a reset, which takes the clone away: acquire again"
	}
	if why, ok := leaseNotAnswering(err); ok && why == leaseProcessLimitWhy {
		return platform.ErrSSHDeployFailed,
			"The container is not answering: " + why + ". Tell the person rather than wait on it or retry in a loop: it does not recover by itself while what fills it runs"
	}
	if exitStatus(err) == leaseSSHUnreachableExit {
		return platform.ErrSSHDeployFailed,
			"The container did not answer ssh. Check that the pool's sshIsolation admits this service and that zerops_lease action=status shows the alias installed"
	}
	if strings.Contains(out, leaseFromMissingMarker) {
		return platform.ErrInvalidParameter,
			"The branch named as from is not on origin, so nothing was cut from it and the container went back. Pass a branch origin has (git ls-remote --heads origin over ssh in any lease lists them), or leave from out to cut the branch from main"
	}
	if strings.Contains(out, "base commit") && strings.Contains(out, "is not on origin") {
		return platform.ErrSSHDeployFailed,
			"The branch is new to origin, and its other leases were cut from a main commit origin no longer has (main was rewritten since). Push the branch from one of them (git push -u origin <branch>), then acquire again: a branch origin has is checked out as it is there"
	}
	return platform.ErrSSHDeployFailed,
		"Check the repo URL and that the container can reach the git host"
}

// foreignHostSuggestion is what a checkout says when git asked for a
// credential for repoScope, a host the pool's GIT_TOKEN is not for: the token
// answers tokenScope alone ("" for none), so git asked without it. It is no
// missing token, and the person's token is never sent to a host an acquire
// names.
func foreignHostSuggestion(repoScope, tokenScope string) string {
	bound := "the pool's GIT_TOKEN answers no host outside HQ yet"
	if tokenScope != "" {
		bound = "the pool's GIT_TOKEN is the person's token for " + tokenScope + " (the host of the pool's repository, or of its first lease outside HQ) and answers no other host"
	}
	return "The repository on " + repoScope + " asked for a credential, and " + bound +
		", so git asked without it. Check that the repo URL is the one the person meant; a private repository on " + repoScope +
		" is leased from a pool whose recorded repository is there. Never ask for the token's value or make one up"
}

// hqLeaseCredentialSuggestion is what a lease of a repository on the Mate's
// HQ says when its git reached HQ without the Mate's project key, or HQ
// refused it (why). zcp answers HQ's git over its own relayed session alone
// (LeaseDeps.HQGit, `zcp git <alias>`); the pool stores no credential for it,
// and it is no user's token to ask for.
func hqLeaseCredentialSuggestion(why string) string {
	return "The repository is on this Mate's HQ, whose git zcp answers with this Mate's project key over its own ssh session, and " + why +
		". Run git against it through zcp: zcp git <alias> <git args>. Once the Mate is linked again, try again. " +
		"It is no user's token, so never ask for one or make one up"
}

// gitCredentialRefused reports whether err is git asking for a credential the
// session had none of, or the remote refusing the one it presented — the
// failures classifyCheckoutFailure names as credential ones.
func gitCredentialRefused(err error) bool {
	var sshErr *platform.SSHExecError
	if !errors.As(err, &sshErr) {
		return false
	}
	return containsAny(strings.ToLower(sshErr.Output),
		"could not read username", "could not read password", "terminal prompts disabled",
		"authentication failed", "invalid username or password", "invalid credentials",
		"error: 401", "error: 403")
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// exitStatus is the exit status ssh ended with behind err, -1 when err has
// none (platform.SSHExitCode, the one reader of it).
func exitStatus(err error) int {
	return platform.SSHExitCode(err)
}

// abandonLease hands a container whose checkout failed straight back: unmount,
// release with reset — or delete it when it cannot be reset (DP-15) — and drop
// the record and its alias stanza. The refusal's message and suggestion both
// say where the container went (handBackOutcome); one that could not be
// handed back stays reserved and recorded.
func abandonLease(ctx context.Context, d LeaseDeps, rec leaseRecord, cause error) error {
	// The caller's context may be what ended the checkout; the container must
	// still go back.
	view, err := releaseAndDetach(context.WithoutCancel(ctx), d, rec, rec.alias())
	what, next := handBackOutcome(rec, view, err)
	var pe *platform.PlatformError
	if !errors.As(cause, &pe) {
		return fmt.Errorf("%w (%s; %s)", cause, what, next)
	}
	out := *pe
	out.Message += "; " + what
	out.Suggestion = strings.TrimSuffix(strings.TrimSpace(pe.Suggestion), ".")
	if out.Suggestion != "" {
		out.Suggestion += ". "
	}
	out.Suggestion += next
	return &out
}

// leaseGoneNext is what to do once a hand-back left no lease.
const leaseGoneNext = "This lease is gone; acquire again for another"

// handBackOutcome says where a failed checkout's container went — released,
// deleted because it could not be reset, removed or kept warm (DP-27), gone
// already, gone with its record left behind, or still reserved —
// once for the message (what) and once as what to do (next), so the two never
// disagree.
func handBackOutcome(rec leaseRecord, view LeaseView, err error) (what, next string) {
	alias := rec.alias()
	var stays *recordStaysError
	switch {
	case errors.As(err, &stays):
		return fmt.Sprintf("the container is no longer this lease's (%s), but the record of %s stays: %v", stays.state, alias, stays.err),
			"Drop the record before acquiring again: " + stays.call()
	case err != nil:
		return fmt.Sprintf("handing the container back failed (%v), so %s stays reserved and its record is kept", err, alias),
			"Release it before acquiring again: " + rec.releaseCall()
	case view.containerDeleted:
		return "the container could not be reset (the platform created it for the pool's minContainers, so it has no primary snapshot), so it was deleted, and the lease was removed",
			leaseGoneNext + ". " + unresettableAdvice
	case view.containerRemoved && view.fullPoolMax > 0:
		return fmt.Sprintf("the container and the lease were removed (the pool is full at its maximum of %d containers, so a container kept warm would lose its preview route; the pool's next acquire creates one)", view.fullPoolMax),
			leaseGoneNext
	case view.containerRemoved:
		return "the container and the lease were removed (the pool already had its warm container, or the container ran an outdated version)",
			leaseGoneNext
	case view.keptWarm:
		return "the container was released with a reset and kept as the pool's warm container, and the lease was removed",
			leaseGoneNext
	case view.State == LeaseStateLost:
		return "the orchestrator no longer held the container for this lease, so nothing was left to hand back and the record was dropped",
			leaseGoneNext
	}
	if view.resetConfirmed {
		return "the container was released with a reset, and the lease was removed", leaseGoneNext
	}
	return "the container was released, and the lease was removed", leaseGoneNext
}

// unsavedWork is what only a container's checkouts hold, so a release would
// lose it: the one answer every release reads (inspectUnsavedWork).
type unsavedWork struct {
	files    []string // git status --porcelain lines
	listed   []string // generated entries to search for private env files on return
	ignored  []string // paths git ignores that nothing writes again (madeAgain)
	stashes  []string // "stash@{0}: <what git says of it>"
	unpushed int      // commits on no remote branch, from any local branch or HEAD
}

func (w unsavedWork) any() bool {
	return w.view().Any()
}

// describe names the work as a refused release does (describeUnsaved).
func (w unsavedWork) describe(listed ...string) string {
	commits, stashes := listed, w.stashes[:min(len(w.stashes), leaseGuardFileLimit)]
	if i := slices.IndexFunc(listed, func(s string) bool { return strings.HasPrefix(s, "stash@{") }); i >= 0 {
		commits = listed[:i]
	}
	text := describeUnsaved(w.view(), leaseGuardFileLimit, commits...)
	if len(stashes) > 0 {
		text += " (" + strings.Join(stashes, "; ") + ")"
	}
	return text
}

// unsavedOf is what the status read's two parts, the guard's own reads, found.
func unsavedOf(checkouts string, unpushed int) *topology.LeaseUnsaved {
	w := parseUnsavedWork(checkouts)
	w.unpushed = unpushed
	return w.view()
}

// view is the work as the wire carries it: an ignored path is a file with git's
// mark for it, a stash is a commit on no remote branch, and both are also
// counted apart.
func (w unsavedWork) view() *topology.LeaseUnsaved {
	files := slices.Clone(w.files[:min(len(w.files), leaseGuardFileLimit)])
	for _, name := range w.ignored[:min(len(w.ignored), leaseGuardFileLimit)] {
		files = append(files, ignoredMark+name)
	}
	return &topology.LeaseUnsaved{
		Files: files, FileCount: len(w.files) + len(w.ignored), Ignored: len(w.ignored),
		UnpushedCommits: w.unpushed + len(w.stashes), Stashes: len(w.stashes),
	}
}

// describeUnsaved names unsaved work as a refused release does: its changed
// files and the first ignored of its ignored ones by name, and how many stashes
// and unpushed commits (the listed ones named) there are.
func describeUnsaved(u *topology.LeaseUnsaved, ignored int, listed ...string) string {
	var parts []string
	if count := u.ChangedFiles(); count > 0 {
		shown := slices.DeleteFunc(slices.Clone(u.Files), func(line string) bool { return strings.HasPrefix(line, ignoredMark) })
		more := ""
		if count > len(shown) {
			more = fmt.Sprintf(", first %d shown", len(shown))
		}
		parts = append(parts, fmt.Sprintf("%d uncommitted or untracked file(s) (%s%s)", count, strings.Join(shown, ", "), more))
	}
	if n := u.Commits(); n > 0 {
		commits := fmt.Sprintf("%d commit(s) on no remote branch", n)
		if len(listed) > 0 {
			commits += " (" + strings.Join(listed, "; ") + ")"
		}
		parts = append(parts, commits)
	}
	if only := describeOnlyHere(u, ignored); only != "" {
		parts = append(parts, only)
	}
	return strings.Join(parts, " and ")
}

// leaseGitRead starts a git call that only reads a lease's checkout (DP-4):
// GIT_OPTIONAL_LOCKS=0 keeps `git status` from refreshing .git/index and
// writing it back — a new inode and mtime in the person's checkout, same
// bytes (live, 2026-10-23) — so a read writes nothing there.
const leaseGitRead = "GIT_OPTIONAL_LOCKS=0 git -C "

// gitChangedFiles lists a checkout's changed and new files, also where its git
// config hides the new ones.
const gitChangedFiles = " status --porcelain --untracked-files=normal"

// gitKeptRemote is the refs/remotes folder an Accepted version's head is kept
// under; no remote has its name, so a fetch --prune of origin leaves it.
const gitKeptRemote = "zcp-kept"

// gitSavedRefs names, for rev-list and log, the commits that outlive a copy:
// what origin's branches reach and the Accepted versions HQ holds.
const gitSavedRefs = "--remotes=origin --remotes=" + gitKeptRemote

// leaseCheckoutFilesCommand reads the uncommitted and untracked files git does
// not ignore in the container's /var/www alone, one `git status --porcelain`
// line each (parseUnsavedFiles).
func leaseCheckoutFilesCommand() string {
	return leaseGitRead + shellQuote(LeaseWorkDir) + gitChangedFiles
}

// leaseHeadsCommand prints the commit every checkout of the container's
// repository stands on (eachCheckout), none for one with no commit yet.
func leaseHeadsCommand() string {
	return eachCheckout(shellQuote(LeaseWorkDir), `
GIT_OPTIONAL_LOCKS=0 git -C "$tree" rev-parse -q --verify HEAD || [ "$?" -eq 1 ] || exit 1`)
}

// leaseUnsavedCommits runs git's listing (rev-list, log) over the commits a
// reset of the container would take: what every local branch, every tag and
// every checkout's HEAD reach, and no saved ref does (gitSavedRefs).
func leaseUnsavedCommits(listing string) string {
	return "heads=$(" + leaseHeadsCommand() + ") && " + leaseGitRead + shellQuote(LeaseWorkDir) + " " + listing + " --branches --tags $heads --not " + gitSavedRefs
}

// leaseUnpushedCommand is the guard's second read: how many commits only the
// container holds (leaseUnsavedCommits, parseUnpushedCount).
func leaseUnpushedCommand() string {
	return leaseUnsavedCommits("rev-list --count")
}

// parseUnsavedFiles reads leaseCheckoutFilesCommand's answer: one file per
// non-empty line.
func parseUnsavedFiles(out string) []string {
	var files []string
	for line := range strings.SplitSeq(out, "\n") {
		if line = strings.TrimRight(line, "\r "); line != "" {
			files = append(files, line)
		}
	}
	return files
}

// parseUnpushedCount reads leaseUnpushedCommand's answer: the count is its
// last field.
func parseUnpushedCount(out string) (int, error) {
	fields := strings.Fields(out)
	if len(fields) == 0 {
		return 0, errors.New("git rev-list answered nothing")
	}
	n, err := strconv.Atoi(fields[len(fields)-1])
	if err != nil || n < 0 {
		return 0, fmt.Errorf("git rev-list answered %q", strings.TrimSpace(out))
	}
	return n, nil
}

// readCheckoutFiles reads the status lines that command lists in the checkout.
func readCheckoutFiles(ctx context.Context, ssh SSHDeployer, alias, command string) ([]string, error) {
	out, err := ssh.ExecSSH(ctx, alias, command)
	if err != nil {
		return nil, fmt.Errorf("git status: %w", err)
	}
	return parseUnsavedFiles(string(out)), nil
}

// readUnsavedWork reads local files and the count against cached tracking refs.
// The count is diagnostic until the release guard compares with origin.
func readUnsavedWork(ctx context.Context, ssh git.SSHExecutor, alias string) (unsavedWork, error) {
	var w unsavedWork
	out, err := ssh.ExecSSH(ctx, alias, leaseUnsavedFilesCommand())
	if err != nil {
		return w, fmt.Errorf("git status: %w", onlyDiagnostics(err))
	}
	w = parseUnsavedWork(string(out))
	out, err = ssh.ExecSSH(ctx, alias, leaseUnpushedCommand())
	if err != nil {
		return w, fmt.Errorf("git rev-list: %w", err)
	}
	if w.unpushed, err = parseUnpushedCount(string(out)); err != nil {
		return w, err
	}
	return w, nil
}

// leaseGuardResult is what the release guard learned about the container.
type leaseGuardResult struct {
	keep    keptCopy
	keepErr error
	// kept is the save of the copy's ignored files, nil for none.
	kept *savedCopy
	// note is said to the agent on a release that went ahead unchecked.
	note string
	// lost: ssh could not reach the container, and the orchestrator says it
	// is no longer this lease's — why — so nothing was checked and nothing is
	// released (releaseGuarded drops the record as lost).
	lost string
	// woken: the release started the parked lease's container to check it
	// (wakeParkedForGuard, DP-28).
	woken bool
}

// A tracking ref can outlive the branch that held the last remote copy.
// Only a fresh comparison can answer whether a reset would lose commits.
func inspectUnsavedWork(ctx context.Context, d LeaseDeps, rec leaseRecord) (leaseGuardResult, unsavedWork, error) {
	guard, w, err := inspectLeaseRelease(ctx, d, rec)
	if err != nil || guard.lost != "" {
		if err != nil && w.any() {
			err = withNote(err, "before the read failed, git reported "+w.describe())
		}
		return guard, w, err
	}
	// Commits that main already holds, for example from a squash merge, are
	// not counted.
	onHQ := IsHQRemote(rec.Repo, d.hqAddress())
	if w, err = compareWithOrigin(ctx, d, rec, w, onHQ); err != nil || w.unpushed == 0 {
		return guard, w, err
	}
	held, err := mainHoldsUnpushed(ctx, d, rec.alias(), onHQ)
	if err != nil {
		return guard, w, leaseCompareRefusal(rec.alias(), w, "compare their change with origin's main", err, onHQ)
	}
	if held {
		guard.note = joinNotes(guard.note, fmt.Sprintf("its %d commit(s) are on no branch of origin, but origin's main already holds what they change — merged as a squash — so releasing loses nothing", w.unpushed))
		w.unpushed = 0
	}
	return guard, w, nil
}

// leaseGuardFetchCommand brings the checkout's remote-tracking refs up to
// origin's branches — nothing else in the checkout moves — authenticating
// through the helper the lease's checkout persisted (DP-6), or, for a
// repository on the Mate's HQ, through the relayed session it runs in. Where a
// tag alone holds commits, origin's own tags come under gitKeptRemote, read
// anew each time: a tag origin has is saved. A tag of anybody else's stays out of
// the checkout, where it would change the discard mark. Both fetches name what
// they write and take no mapping of the checkout's configuration (--refmap=),
// which could move or delete a tag before its commits are counted.
func leaseGuardFetchCommand() string {
	g := leaseGitRead + shellQuote(LeaseWorkDir)
	// An unborn checkout may have no origin yet. Other branches and detached
	// worktrees can still hold commits.
	return "tips=$(" + g + " rev-list -1 --all) && " +
		`{ [ -z "$tips" ] || GIT_TERMINAL_PROMPT=0 ` + g + " fetch -q --prune origin --no-tags --refmap= " + shellQuote("+refs/heads/*:refs/remotes/origin/*") + "; } && " +
		// A tag origin has dropped since the last read saves nothing.
		"known=$(" + g + " for-each-ref --format='delete %(refname)' refs/remotes/" + gitKeptRemote + "/tags) && " +
		`{ [ -z "$known" ] || printf '%s\n' "$known" | ` + g + " update-ref --stdin; } && " +
		"tagged=$(" + g + " rev-list -1 --tags --not --branches " + gitSavedRefs + ") && " +
		`{ [ -z "$tagged" ] || GIT_TERMINAL_PROMPT=0 ` + g + ` fetch -q --prune --no-tags --refmap= origin ` + shellQuote("+refs/tags/*:refs/remotes/"+gitKeptRemote+"/tags/*") + "; }"
}

// leaseMainHoldsMark is the last line leaseMainHoldsCommand prints where
// origin's main already holds every unpushed commit's change.
const leaseMainHoldsMark = "main-holds-them"

// leaseMainHoldsCommand asks whether origin's main already holds what the
// container's unpushed commits change: for each branch, tag and checkout's
// HEAD that reaches a commit no saved ref does, every file its change from the
// merge base with main touches must stand in main with that change
// (mainHoldsFile). A change merged as a squash or a rebase keeps its content,
// not its commits, so counted by commit it reads as work a release would lose,
// and HQ's merge pass — which releases through this guard — could never
// release it. A tip with no history in common with main reads as not held. It
// reads only: its files are temporary, and nothing in /var/www moves. A step
// that could not run — above all git dying (128) on an old file's contents a
// blobless checkout could not fetch — ends it with leaseMainHoldsFailedExit and
// git's own stderr, never as "not held".
func leaseMainHoldsCommand() string {
	g := leaseGitRead + shellQuote(LeaseWorkDir)
	fail := "exit " + strconv.Itoa(leaseMainHoldsFailedExit)
	return "main=refs/remotes/origin/main; " +
		g + " rev-parse -q --verify \"$main\" >/dev/null 2>&1 || main=refs/remotes/origin/master; " +
		g + " rev-parse -q --verify \"$main\" >/dev/null 2>&1 || exit 0; " +
		"tmp=$(mktemp -d) || " + fail + "; trap 'rm -rf \"$tmp\"' EXIT; " +
		// The tips: a listing that fails ends the compare as not run, never
		// as "held" over no tips.
		"copies=$(" + leaseHeadsCommand() + ") || " + fail + "; " +
		"tips=$(" + g + " rev-list --no-walk --branches --tags $copies) || " + fail + "; " +
		"unsaved=$(" + g + " rev-list --branches --tags $copies --not " + gitSavedRefs + ") || " + fail + "; " +
		// A commit in both lists is a tip that is not saved.
		"for tip in $(printf '%s\\n%s\\n' \"$tips\" \"$unsaved\" | sort | uniq -d); do " +
		"mb=$(" + g + " merge-base \"$main\" \"$tip\"); case $? in 0) ;; 1) exit 0;; *) " + fail + ";; esac; " +
		g + " -c core.quotePath=false diff-tree -r -M --no-abbrev \"$mb\" \"$tip\" > \"$tmp/change\" || " + fail + "; " +
		mainHoldsFile(g, fail) +
		"done; echo " + leaseMainHoldsMark
}

// mainHoldsFile is leaseMainHoldsCommand's loop over the files of one change,
// git's raw lines in $tmp/change. Main holds a file it has as the tip does, or
// one the change adds nothing to when merged into main's version. A patch that
// applies in reverse proves less: the same lines may stand elsewhere in the
// file. A removed file must be gone from main, a moved one from its old path.
// Anything else ends the compare as not held.
func mainHoldsFile(g, fail string) string {
	inMain := func(path string) string {
		return g + " ls-tree --full-tree \"$main\" -- \"" + path + "\""
	}
	blob := func(oid, name string) string {
		return g + " cat-file blob \"" + oid + "\" > \"$tmp/" + name + "\" || " + fail + "; "
	}
	return "while IFS='\t' read -r change path moved; do " +
		// Git quotes a name with a special character, and main is not asked by it.
		"case $path$moved in *'\"'*) exit 0;; esac; " +
		"set -- $change; om=${1#:} nm=$2 oo=$3 no=$4 how=$5; " +
		"case $how in R*) at=$(" + inMain("$path") + ") || " + fail + "; [ -z \"$at\" ] || exit 0; path=$moved;; esac; " +
		"at=$(" + inMain("$path") + ") || " + fail + "; " +
		"case $how in D) [ -z \"$at\" ] || exit 0; continue;; esac; " +
		"[ -n \"$at\" ] || exit 0; set -- $at; mm=$1 mo=$3; " +
		"[ \"$mm $mo\" != \"$nm $no\" ] || continue; " +
		"case $om/$nm/$mm in 100*/100*/100*) ;; *) exit 0;; esac; " +
		"[ \"$mm\" = \"$nm\" ] || [ \"$om\" = \"$nm\" ] || exit 0; " +
		"[ \"$oo\" != \"$no\" ] || continue; " +
		blob("$mo", "main") + blob("$oo", "base") + blob("$no", "tip") +
		"git merge-file -p -q \"$tmp/main\" \"$tmp/base\" \"$tmp/tip\" > \"$tmp/merged\" 2>/dev/null && cmp -s \"$tmp/merged\" \"$tmp/main\" || exit 0; " +
		"done < \"$tmp/change\"; "
}

// leaseMainHoldsFailedExit is leaseMainHoldsCommand's exit status when a step
// of the compare could not run.
const leaseMainHoldsFailedExit = 3

// mainHoldsUnpushed runs leaseMainHoldsCommand in the lease's container
// through ssh — relayed for a repository on the Mate's HQ (LeaseDeps.gitSSH),
// whose blobless checkout fetches the contents the compare reads through it: true only where it printed its mark, false where it
// answered "not held", and an error carrying git's or ssh's own words where
// the compare could not run.
func mainHoldsUnpushed(ctx context.Context, d LeaseDeps, alias string, onHQ bool) (bool, error) {
	out, err := d.gitSSH(onHQ).ExecSSH(ctx, alias, leaseMainHoldsCommand())
	if err != nil {
		return false, err
	}
	fields := strings.Fields(string(out))
	return len(fields) > 0 && fields[len(fields)-1] == leaseMainHoldsMark, nil
}

// A push or deletion from a different checkout leaves the local count stale.
// A failed fetch or recount cannot establish which commits origin holds.
func compareWithOrigin(ctx context.Context, d LeaseDeps, rec leaseRecord, w unsavedWork, onHQ bool) (unsavedWork, error) {
	alias := rec.alias()
	if _, err := d.gitSSH(onHQ).ExecSSH(ctx, alias, leaseGuardFetchCommand()); err != nil {
		return w, leaseCompareRefusal(alias, w, "fetch origin's branches", err, onHQ)
	}
	out, err := d.SSH.ExecSSH(ctx, alias, leaseUnpushedCommand())
	if err != nil {
		return w, leaseCompareRefusal(alias, w, "count them again after fetching origin", err, onHQ)
	}
	n, err := parseUnpushedCount(string(out))
	if err != nil {
		return w, leaseCompareRefusal(alias, w, "count them again after fetching origin", err, onHQ)
	}
	w.unpushed = n
	return w, nil
}

// A failed comparison leaves the commits' status unknown. The refusal
// identifies the credential that failed without asking for a token. When
// files or stashes are unsaved too, it names them, since force discards them.
func leaseCompareRefusal(alias string, w unsavedWork, step string, err error, onHQ bool) error {
	local := w
	local.unpushed = 0
	suggestion := "zcp could not " + step + " (" + sshFailureText(err) + "). Look at the cause. If they are not on origin, save them: " + saveWorkHint(onHQ, "the container")
	switch {
	case gitCredentialRefused(err) && onHQ:
		_, suggestion = classifyCheckoutFailure(err, onHQ)
	case gitCredentialRefused(err):
		suggestion = "The repository's host did not take the pool's GIT_TOKEN when zcp tried to " + step + " (" + sshFailureText(err) +
			"), so zcp could not tell whether origin has them; the person's token is never asked for here. Push them from the container if they are not on origin."
	}
	message := fmt.Sprintf("Lease %s is not released: zcp could not compare its commits with origin, so it cannot tell whether they are saved", alias)
	if w.unpushed > 0 {
		message = fmt.Sprintf("Lease %s has %d commit(s) its checkout does not see on origin, and zcp could not compare them with origin, so it cannot tell whether they are saved; nothing was released", alias, w.unpushed)
	}
	if !local.any() {
		suggestion = strings.TrimSuffix(suggestion, ".") + ". Once origin answers, release it again without force"
	} else {
		message += "; it also holds work that releasing would lose: " + local.describe()
		suggestion = keepWorkHint(local.view(), onHQ, "the container", alias) + ". " + suggestion
	}
	pe := platform.NewPlatformError(platform.ErrPrerequisiteMissing, message, suggestion)
	pe.Cause = err
	return pe
}

// inspectLeaseRelease reads what the checkout itself says it holds, before
// inspectUnsavedWork compares it with origin.
func inspectLeaseRelease(ctx context.Context, d LeaseDeps, rec leaseRecord) (leaseGuardResult, unsavedWork, error) {
	if d.SSH == nil {
		return leaseGuardResult{}, unsavedWork{}, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("Lease %s could not be checked for unsaved work — this zcp has no ssh to the container — so it was not released", rec.alias()),
			"Release it from a zcp in the project, which reaches the container over ssh")
	}
	w, err := readUnsavedWork(ctx, d.SSH, rec.alias())
	if err != nil {
		if why, ok := leaseNotAnswering(err); ok && why == leaseProcessLimitWhy {
			pe := leaseNotAnsweringError(rec.alias(), why, "zcp could not check it for unsaved work and did not release it", err)
			return leaseGuardResult{}, w, pe
		}
		if exitStatus(err) == leaseSSHUnreachableExit {
			guard, err := unreachableGuard(ctx, d, rec, err)
			return guard, w, err
		}
		pe := platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("Lease %s could not be checked for unsaved work, so it was not released", rec.alias()),
			"Look at the container's git state (git -C /var/www status)")
		pe.Cause = err
		return leaseGuardResult{}, w, pe
	}
	return leaseGuardResult{}, w, nil
}

// unreachableGuard decides a release whose container ssh could not reach.
// ssh's 255 does not say the container is gone — an alias that does not
// resolve, a refused connection and a timeout all read the same — so the
// orchestrator decides (readLeaseOwnership): only a container that is no
// longer this lease's — a pool that is gone or being deleted holds none
// (DP-20) — is released unchecked (as lost); the release then says what
// became of it. One still this lease's may hold work and is refused, and so is
// one zcp cannot verify or ask about.
func unreachableGuard(ctx context.Context, d LeaseDeps, rec leaseRecord, sshErr error) (leaseGuardResult, error) {
	v := readLeaseOwnership(ctx, d, rec)
	if v.own.lost() {
		return leaseGuardResult{
			lost: v.why,
			note: "zcp could not reach the container over ssh and the orchestrator no longer holds it for this lease, so it was not checked for unsaved work",
		}, nil
	}
	state := "is still reserved"
	if v.own == leaseUnverified {
		state = "may still be reserved (the orchestrator did not answer: " + errorNote(v.err) + ")"
	}
	pe := platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		fmt.Sprintf("Lease %s could not be reached over ssh to check for unsaved work and %s, so it was not released", rec.alias(), state),
		"zerops_lease action=status shows whether its alias and mount are in place")
	pe.Cause = sshErr
	return leaseGuardResult{}, pe
}

// poolDeletionState names what a pool service's status says of its deletion:
// "is being deleted" (DELETING), "no longer exists" (DELETED), "" for any
// status of a pool that is still there. Either way out, its orchestrator
// holds nothing of a lease any more.
func poolDeletionState(status platform.ServiceStatus) string {
	switch {
	case platform.ServiceDeleting(status):
		return "is being deleted"
	case platform.ServiceDeleted(status):
		return "no longer exists"
	}
	return ""
}

// leasePoolGoneWhy reads the record's pool by id (the service search lags)
// and says why it holds nothing of the lease any more — the read no longer
// finds it, or it is deleted or being deleted — or "" when it is still there
// or the read failed otherwise.
func leasePoolGoneWhy(ctx context.Context, d LeaseDeps, rec leaseRecord) string {
	svc, err := d.Client.GetService(ctx, rec.PoolServiceID)
	if err != nil {
		if IsServiceGone(err) {
			return "the pool service no longer exists"
		}
		return ""
	}
	if state := poolDeletionState(svc.Status); state != "" {
		return fmt.Sprintf("the pool service %s (status %s)", state, svc.Status)
	}
	return ""
}

// unsavedWorkRefusal refuses the release, naming the work and how to save it.
func unsavedWorkRefusal(alias string, w unsavedWork, onHQ bool, commits ...string) error {
	return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		fmt.Sprintf("Lease %s holds work that releasing would lose: %s. Nothing was released", alias, w.describe(commits...)),
		keepWorkHint(w.view(), onHQ, "the container", alias))
}

// keepWorkHint is how to keep what u names, held in where: a commit and a push
// for changed files and commits (saveWorkHint), and what a commit does not
// take on its own, a stash and an ignored file.
func keepWorkHint(u *topology.LeaseUnsaved, onHQ bool, where, alias string) string {
	var hints []string
	if u.ChangedFiles() > 0 || u.Commits() > 0 {
		hints = append(hints, saveWorkHint(onHQ, where))
	}
	if u.Stashes > 0 {
		hints = append(hints, "A stash is on no branch: commit what is needed of it (`git stash apply`), then drop it (`git stash drop`)")
	}
	if u.Ignored > 0 {
		hints = append(hints, "No commit takes what git ignores: "+topology.IgnoredWaysOut+". "+topology.KeepOut(alias)+". An env file never goes into git: set the values the app needs with zerops_env")
	}
	return strings.Join(hints, ". ")
}

// saveWorkHint is how to keep a lease's unsaved work: commit and push it from
// where ("the container", or each of several). onHQ: the lease's repository
// is on the Mate's HQ, which takes a push only on a branch of the agent's own,
// so the push it names keeps HQ's rule.
func saveWorkHint(onHQ bool, where string) string {
	if onHQ {
		return "Commit it on a branch of your own in " + where + " and push that branch through zcp — `git checkout -b <branch>` first if you are on `main`, then `zcp git <alias> push -u origin <branch>`, as a plain `git push` there holds no credential for HQ; HQ refuses a push of `main`, of a branch another Mate's open change holds, and any force push (zcp does not commit for you)"
	}
	return "Commit and push it from " + where + " (zcp does not commit for you)"
}

// ReadEditHead reads the root checkout's actual commit, branch and worktree.
// An unborn branch has no commit and a detached checkout has no branch; a
// failed status is not a clean checkout. A new file that no commit takes
// (git.UncommittedCommand) is no work of it.
func ReadEditHead(ctx context.Context, ssh SSHDeployer, alias, root string) (string, string, bool, error) {
	return readHead(ctx, ssh, alias, editHeadScript(root, git.UncommittedCommand(shellQuote(root))))
}

func readHead(ctx context.Context, ssh SSHDeployer, alias, script string) (string, string, bool, error) {
	out, err := ssh.ExecSSH(ctx, alias, script)
	if err != nil {
		return "", "", false, fmt.Errorf("read checkout: %w", err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 3 {
		return "", "", false, errInvalidEditHead
	}
	return parseEditHead(lines)
}

// The release guard has already fetched origin. If the settled commit is
// still missing, the copy stays.
func checkoutSettled(ctx context.Context, d LeaseDeps, rec leaseRecord, branch, settled string) (bool, error) {
	alias := rec.alias()
	head, checkedOut, dirty, err := readHead(ctx, d.SSH, alias, editHeadScript(LeaseWorkDir, leaseGitRead+shellQuote(LeaseWorkDir)+gitChangedFiles))
	if err != nil || dirty || checkedOut != branch || head == "" {
		return false, err
	}
	if head == settled {
		return true, nil
	}
	out, err := d.SSH.ExecSSH(ctx, alias, settledHoldsScript(LeaseWorkDir, head, settled))
	if err != nil {
		return false, fmt.Errorf("compare the checkout with the settled head: %w", err)
	}
	switch strings.TrimSpace(string(out)) {
	case "settled-holds":
		return true, nil
	case "settled-lacks", "settled-missing":
		return false, nil
	}
	return false, errors.New("checkout answered no comparison with the settled head")
}

// settledHoldsScript prints settled-holds where settled is head or one of
// its descendants in root, settled-lacks where it is not, and
// settled-missing where root lacks settled's commit.
func settledHoldsScript(root, head, settled string) string {
	git := leaseGitRead + shellQuote(root)
	return git + " cat-file -e " + shellQuote(settled+"^{commit}") + " 2>/dev/null || { printf 'settled-missing\n'; exit 0; }; " +
		git + " merge-base --is-ancestor " + shellQuote(head) + " " + shellQuote(settled) + "; zcp_rc=$?; " +
		`case "$zcp_rc" in 0) printf 'settled-holds\n' ;; 1) printf 'settled-lacks\n' ;; *) exit "$zcp_rc" ;; esac`
}

// errInvalidEditHead is a checkout's answer that is no head, branch and status.
var errInvalidEditHead = errors.New("checkout answered an invalid head, branch or status")

// editHeadScript prints root's head, branch and worktree state on three lines;
// changed is the command that prints a line for each changed file.
func editHeadScript(root, changed string) string {
	git := leaseGitRead + shellQuote(root)
	return "zcp_head=$(" + git + " rev-parse -q --verify " + shellQuote("HEAD^{commit}") + "); zcp_head_rc=$?; " +
		`if [ "$zcp_head_rc" -gt 1 ]; then exit "$zcp_head_rc"; fi; ` +
		"zcp_branch=$(" + git + " symbolic-ref -q --short HEAD); zcp_branch_rc=$?; " +
		`if [ "$zcp_branch_rc" -gt 1 ]; then exit "$zcp_branch_rc"; fi; ` +
		"zcp_work_status=$(" + changed + ") && " +
		`printf 'checkout-head:%s\ncheckout-branch:%s\n' "$zcp_head" "$zcp_branch" && ` +
		`if [ -n "$zcp_work_status" ]; then printf 'checkout-dirty\n'; else printf 'checkout-clean\n'; fi`
}

// parseEditHead reads editHeadScript's three lines.
func parseEditHead(lines []string) (string, string, bool, error) {
	invalid := errInvalidEditHead
	head, hasHead := strings.CutPrefix(lines[0], "checkout-head:")
	branch, hasBranch := strings.CutPrefix(lines[1], "checkout-branch:")
	if !hasHead || !hasBranch || (head != "" && !topology.IsCommitID(head)) || (head == "" && branch == "") || (lines[2] != "checkout-clean" && lines[2] != "checkout-dirty") {
		return "", "", false, invalid
	}
	return head, branch, lines[2] == "checkout-dirty", nil
}

// GitRelay runs git with args for alias's checkout as `zcp git <alias>`
// does, answering its origin with the Mate's credential (docs/spec-mate.md
// §6.8), and returns git's standard output.
type GitRelay func(ctx context.Context, alias string, args ...string) ([]byte, error)

// ZcpGitRelay is GitRelay through this zcp's own `zcp git`.
func ZcpGitRelay(ctx context.Context, alias string, args ...string) ([]byte, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("find zcp: %w", err)
	}
	out, err := exec.CommandContext(ctx, executable, append([]string{"git", alias}, args...)...).Output()
	if err != nil {
		return nil, fmt.Errorf("zcp git %s: %w", alias, err)
	}
	return out, nil
}

// ReadPushedHead is the commit branch points at on the origin of alias's
// checkout, read through relay (nil: ZcpGitRelay) as ReadBranchRef reads it;
// "" for a branch never pushed there.
func ReadPushedHead(ctx context.Context, relay GitRelay, alias, branch string) (string, error) {
	if relay == nil {
		relay = ZcpGitRelay
	}
	name := "refs/heads/" + branch
	out, err := relay(ctx, alias, "ls-remote", "origin", name)
	if err != nil {
		return "", fmt.Errorf("branch remote ref was not read: %w", err)
	}
	return parseRemoteRef(string(out), name)
}

// ReadBranchRef compares this checkout to the branch's current origin ref,
// read through relay (nil: ZcpGitRelay), the same credential relay as a
// person's git command; the read does not fetch or change the checkout's
// remote-tracking refs.
func ReadBranchRef(ctx context.Context, ssh SSHDeployer, relay GitRelay, alias, root, branch, head string) (topology.BranchRef, error) {
	ref := topology.BranchRef{Head: head}
	if !topology.IsCommitID(head) {
		return ref, errors.New("checkout head was not read")
	}
	remote, err := ReadPushedHead(ctx, relay, alias, branch)
	if err != nil || remote == "" {
		return ref, err
	}
	ref.Published = true
	if remote == head {
		return ref, nil
	}
	if ssh == nil {
		return ref, errors.New("checkout history was not read")
	}
	// Old Git ignores GIT_NO_LAZY_FETCH. Its rev-list --missing=print
	// disables lazy fetching even in a partial clone; use that for old
	// partial clones while full clones can compare normally.
	script := "if git --no-lazy-fetch --version >/dev/null 2>&1; then zcp_nolazy=--no-lazy-fetch; else zcp_nolazy=; fi; " +
		"zcp_git() { GIT_OPTIONAL_LOCKS=0 git $zcp_nolazy -C " + shellQuote(root) + ` "$@"; }; ` +
		`if [ -z "$zcp_nolazy" ]; then ` +
		"zcp_git config --get-regexp " + shellQuote(`^extensions\.partialclone$|^remote\..*\.(promisor|partialclonefilter)$`) + " >/dev/null; zcp_config_rc=$?; " +
		`if [ "$zcp_config_rc" -eq 0 ]; then ` +
		"zcp_remote_tip=$(zcp_git rev-list --missing=print -1 " + shellQuote(remote) + ` 2>/dev/null) || { printf 'missing\n'; exit; }; ` +
		`if [ "$zcp_remote_tip" != ` + shellQuote(remote) + ` ]; then printf 'missing\n'; exit; fi; ` +
		"zcp_counts=$(zcp_git rev-list --missing=print --left-right --count " + shellQuote(head+"..."+remote) + `) || exit $?; ` +
		`case "$zcp_counts" in *\?*) printf 'missing\n';; *) printf '%s\n' "$zcp_counts";; esac; exit; fi; ` +
		`if [ "$zcp_config_rc" -ne 1 ]; then exit "$zcp_config_rc"; fi; fi; ` +
		"if ! zcp_git cat-file -e " + shellQuote(remote+"^{commit}") + " 2>/dev/null; then printf 'missing\n'; " +
		"elif zcp_git merge-base --is-ancestor " + shellQuote(remote) + " " + shellQuote(head) + "; then printf 'ahead '; " +
		"zcp_git rev-list --count " + shellQuote(remote+".."+head) + "; else " +
		"zcp_git rev-list --left-right --count " + shellQuote(head+"..."+remote) + "; fi"
	out, err := ssh.ExecSSH(ctx, alias, script)
	if err != nil {
		return ref, fmt.Errorf("checkout history was not read: %w", err)
	}
	fields := strings.Fields(string(out))
	if len(fields) == 1 && fields[0] == "missing" {
		ref.HistoryUnknown = true
		return ref, nil
	}
	if len(fields) != 2 {
		return ref, errors.New("checkout history answered an invalid value")
	}
	if fields[0] == "ahead" {
		ref.Ahead, err = strconv.Atoi(fields[1])
	} else {
		ref.Ahead, err = strconv.Atoi(fields[0])
		if err == nil {
			ref.Behind, err = strconv.Atoi(fields[1])
		}
	}
	if err != nil || ref.Ahead < 0 || ref.Behind < 0 {
		return ref, errors.New("checkout history answered invalid counts")
	}
	return ref, nil
}
