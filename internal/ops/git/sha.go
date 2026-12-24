package git

import (
	"context"
	"errors"
	"regexp"
	"strings"
)

// ResolveSHA resolves sha to a full commit hash via `git rev-parse --verify
// <sha>^{commit}`, rooted at dir. The ^{commit} suffix rejects a sha that
// names a tree/blob/tag rather than a commit — the only object
// ExtractCommitToTemp can materialize.
func ResolveSHA(ctx context.Context, r Runner, dir, sha string) (string, error) {
	script := "git rev-parse --verify " + shellQuote(sha+"^{commit}")
	out, stderr, err := r.Run(ctx, dir, script)
	if err != nil {
		return "", wrapErr("resolve sha "+sha, err, stderr)
	}
	resolved := strings.TrimSpace(out)
	// rev-parse prints warnings (e.g. "refname … is ambiguous") on the same
	// combined stream over SSH; accept nothing but a full commit hash so a
	// warning never becomes part of a tag name or --version-name.
	if !fullSHA.MatchString(resolved) {
		return "", wrapErr("resolve sha "+sha, errNotACommitHash, out)
	}
	return resolved, nil
}

// fullSHA is the only shape ResolveSHA hands back: 7–40 lowercase hex chars (git prints 40; fixtures may abbreviate).
var fullSHA = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

var errNotACommitHash = errors.New("git rev-parse did not print a single full commit hash")

// HeadStatus reads the SOURCE's current HEAD sha, the branch HEAD is on ("" on
// none: detached) and whether its working tree is dirty, via one combined
// `git rev-parse --verify HEAD`, `git symbolic-ref`, `git status --porcelain
// | head -c1` round trip, rooted at dir. Used by a working-tree deploy (no
// explicit sha) to record what was actually shipped and name its app version
// (docs/spec-workflows.md §4.9, §12.6 GF-10) — read-only, never touches the
// push itself. ok=false with no error when dir has no repo or no reachable
// HEAD yet (a fresh/unborn repo) — not itself a failure, just nothing to
// record.
func HeadStatus(ctx context.Context, r Runner, dir string) (sha, branch string, dirty, ok bool, err error) {
	script := `git rev-parse --verify HEAD && printf '` + headBranchMarker + `%s\n' "$(git symbolic-ref -q --short HEAD)" && GIT_OPTIONAL_LOCKS=0 git status --porcelain | head -c1`
	out, _, runErr := r.Run(ctx, dir, script)
	if runErr != nil {
		return "", "", false, false, nil //nolint:nilerr // no repo/no HEAD yet is not a failure
	}
	head, rest, _ := strings.Cut(out, "\n")
	if line, after, found := strings.Cut(rest, "\n"); strings.HasPrefix(line, headBranchMarker) {
		branch = strings.TrimSpace(strings.TrimPrefix(line, headBranchMarker))
		if found {
			rest = after
		} else {
			rest = ""
		}
	}
	return strings.TrimSpace(head), branch, rest != "", true, nil
}

// headBranchMarker heads HeadStatus's branch line.
const headBranchMarker = "ZCP:BRANCH:"

// repoStateExpr is a shell expression (no trailing newline on stdout) that
// classifies the CURRENT repo state of the directory it runs in, assuming
// a reachable HEAD already exists there: "merging" (.git/MERGE_HEAD
// present), "rebasing" (.git/rebase-merge or .git/rebase-apply present),
// "detached" (HEAD is not on a branch), "dirty" (a clean working tree
// would otherwise be reported, but `git status --porcelain` is non-empty),
// or "clean". The status runs with GIT_OPTIONAL_LOCKS=0: it reads a checkout
// that is someone else's working tree, and a plain status refreshes and
// rewrites .git/index (TestStatusProbes_NeverRewriteTheIndex). Shared between ReadHeadAndState (the envelope's live repo
// block, one round trip) and the self-deploy preflight script (folded
// into ITS single round trip) — one classification, two call sites.
const repoStateExpr = `if [ -f .git/MERGE_HEAD ]; then
  printf merging
elif [ -d .git/rebase-merge ] || [ -d .git/rebase-apply ]; then
  printf rebasing
elif ! git symbolic-ref -q HEAD >/dev/null 2>&1; then
  printf detached
elif [ -n "$(GIT_OPTIONAL_LOCKS=0 git status --porcelain | head -c1)" ]; then
  printf dirty
else
  printf clean
fi`

// repoStatusScript reads HEAD's sha and repoStateExpr's classification in
// one round trip. Kept separate from ResolveSHA (whose single-sha output
// shape other callers — deploy-from-commit's sha resolve — depend on).
const repoStatusScript = `HEAD_SHA=$(git rev-parse --verify 'HEAD^{commit}' 2>/dev/null)
if [ -z "$HEAD_SHA" ]; then
  exit 1
fi
echo "$HEAD_SHA"
echo "STATE:$(` + repoStateExpr + `)"`

// ReadHeadAndState reads dir's HEAD sha and repo state
// (clean/dirty/merging/rebasing/detached) in one round trip, for
// ops.ReadRepoStatus (the envelope's live repo block, docs/spec-
// workflows.md §8 GLC-7 / GF-12). ok is false with no error when dir has
// no repo or no reachable HEAD yet — same non-fatal-absence contract as
// HeadStatus.
func ReadHeadAndState(ctx context.Context, r Runner, dir string) (sha, state string, ok bool, err error) {
	out, _, runErr := r.Run(ctx, dir, repoStatusScript)
	if runErr != nil {
		return "", "", false, nil //nolint:nilerr // no repo/no HEAD yet is not a failure — see doc-comment
	}
	head, rest, _ := strings.Cut(out, "\n")
	state = strings.TrimPrefix(strings.TrimSpace(rest), "STATE:")
	return strings.TrimSpace(head), state, true, nil
}

// ReadFileAtCommit reads path's content AT sha via `git show <sha>:./<path>`,
// path being in dir, whichever folder of the repository dir is: the folder
// ExtractCommitToTemp extracts. Used to validate a deploy-from-commit's zerops.yaml
// against exactly what will ship, never the working tree/SSHFS mount —
// which may differ from the commit (docs/spec-workflows.md §4.9). A
// missing file at the commit surfaces as the underlying git failure
// (typically exit 128, "fatal: path '<path>' does not exist in '<sha>'");
// callers translate that into a deploy-specific message.
func ReadFileAtCommit(ctx context.Context, r Runner, dir, sha, path string) (string, error) {
	script := "git show " + shellQuote(sha+":./"+path)
	out, stderr, err := r.Run(ctx, dir, script)
	if err != nil {
		return "", wrapErr("read "+path+" at "+sha, err, stderr)
	}
	return out, nil
}

// ExtractCommitToTemp materializes sha's tree into tmpDir: `git archive`
// writes it to <tmpDir>.tar, tar extracts that into tmpDir, and the tar file
// is removed either way. Through a file, not a pipe: a pipe reports tar's
// exit, and tar exits 0 on empty input, so a git that failed (a blobless
// checkout whose lazy fetch was refused) extracted nothing and "succeeded";
// now git's exit and words are the error's. tmpDir MUST be
// outside dir's working tree — create it with MkTempDir. This sidesteps
// zcli's own `--workspace-state all` default archiver, which fails when
// dir's .git is a gitdir: pointer file (a known trap, not this slice's to
// fix): pushing from a plain extracted directory with --no-git never
// touches dir's .git at all.
func ExtractCommitToTemp(ctx context.Context, r Runner, dir, sha, tmpDir string) error {
	archive := shellQuote(tmpDir + ".tar")
	script := "git archive --format=tar -o " + archive + " " + shellQuote(sha) +
		" && tar -xf " + archive + " -C " + shellQuote(tmpDir) + "; rc=$?; rm -f " + archive + "; exit $rc"
	_, stderr, err := r.Run(ctx, dir, script)
	if err != nil {
		return wrapErr("extract commit "+sha, err, stderr)
	}
	return nil
}
