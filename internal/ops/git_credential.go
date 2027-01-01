package ops

import (
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/ops/git"
)

// gitCredentialHelperShell is the inline git credential helper that replaced
// the ephemeral-.netrc pattern (spec-git-delivery-target §4). It answers the
// credential protocol's "get" action by emitting username/password from the
// INVOKING session's $GIT_TOKEN at request time.
//
// Why session env is the right read surface: GIT_TOKEN's single validated
// home is the push source's service-scope SECRET env; every ZCP git
// operation runs in a FRESH SSH session, and fresh sessions see a rotated
// env value within seconds of the platform write — no restart, no file read
// (live-verified on eval-zcp 2026-06-10, alpine/bun runtime). The secret
// travels helper-stdout → git over an anonymous pipe: never in argv, never
// on disk, no residue to clean up (the trap-based ~/.netrc cleanup this
// replaces failed open on SIGKILL/transport drop).
//
// "store"/"erase" actions fall through silently — there is nothing to
// persist; the platform env IS the store.
const gitCredentialHelperShell = `!f() { test "$1" = get && { echo username=oauth2; echo "password=$GIT_TOKEN"; }; }; f`

// hqCredentialHelperShell is the helper persisted for a remote on the Mate's
// HQ. Only the Mate's shell, which runs git on the same repository through
// the mount, answers with it: it asks `zcp hq git-credential`, which answers
// HQ's host with the Mate's project key as it is now, handing it git's
// request on stdin; this helper is stored under HQ's scope only, so it never
// asks for another host. A dev service holds no zcp and no credential: its
// git reaches HQ only through a relayed call (`zcp git <host>`, RelayedSSH),
// whose empty helper clears this one. Without zcp it answers nothing at all,
// never an empty password, so git goes on to its next helper.
const hqCredentialHelperShell = `!f() { test "$1" = get || return 0; command -v zcp >/dev/null 2>&1 && zcp hq git-credential get; }; f`

// HQGitHelper is the helper a Mate container's own git config holds for its
// HQ (hqURL): hqCredentialHelperShell under HQ's scope, the key its
// credential.<scope>.helper entry, so a clone of an HQ repository anywhere in
// the Mate's shell — outside the dev copy, whose checkout carries the same
// helper — answers HQ with the Mate's key as it is at each call; it stores no
// key. ok is false when hqURL is not https or its host can be no scope.
func HQGitHelper(hqURL string) (key, helper string, ok bool) {
	scope, helper, ok := persistedHelperScope(hqURL, hqURL, "", hqCredentialHelperShell)
	if !ok || helper == "" {
		return "", "", false
	}
	return "credential.https://" + scope + ".helper", helper, true
}

// hqCredentialHelperShellInline is git-push-setup's helper for one git
// invocation against a remote on HQ: the user `mate` with the session's
// GIT_TOKEN, the token git-push-setup was given. A Mate never runs
// git-push-setup — its pairs are wired relay-only.
const hqCredentialHelperShellInline = `!f() { test "$1" = get && { echo username=mate; echo "password=$GIT_TOKEN"; }; }; f`

// gitCredentialHelperArgs returns the `-c` git arguments that make ONE git
// invocation authenticate via the session-env helper. The leading empty
// `credential.helper=` RESETS any configured helper list so a stale or
// foreign helper can never answer ahead of the inline one — the
// per-invocation analog of the old single-purpose .netrc file.
func gitCredentialHelperArgs() string {
	return "-c credential.helper= -c credential.helper=" + shellQuote(gitCredentialHelperShell)
}

// hqCredentialHelperArgs is gitCredentialHelperArgs for a remote on the
// Mate's HQ, whose git reads the user `mate`.
func hqCredentialHelperArgs() string {
	return "-c credential.helper= -c credential.helper=" + shellQuote(hqCredentialHelperShellInline)
}

// gitCredentialHelperArgsFor is the per-invocation helper for remoteURL: HQ's
// when the remote is on the Mate's HQ (hqURL, "" on a container that
// names none), the session-env helper otherwise.
func gitCredentialHelperArgsFor(remoteURL, hqURL string) string {
	if IsHQRemote(remoteURL, hqURL) {
		return hqCredentialHelperArgs()
	}
	return gitCredentialHelperArgs()
}

// BuildGitAuthedLsRemoteCommand builds the single authenticated remote-ref
// read: `git ls-remote <url> <ref>` via the session-env credential helper,
// emitting the bare SHA (or nothing). Shared by the launch push-proof so
// tools/ carries no inline auth duplicates (the 2026-05-28 audit-ordered
// consolidation). `|| true` keeps git-state problems (no token, unreachable
// remote) flowing as EMPTY OUTPUT — state evidence — while SSH/exec
// failures still surface as transport errors to the caller.
//
// ref is the tracked ref (GF-7, docs/spec-workflows.md §12.6) — the caller
// resolves it from ServiceMeta.TrackedRef (falling back to "main") rather
// than passing the symbolic "HEAD" ref, so the compare is against the
// SPECIFIC branch a target consumes, not whatever the remote happens to
// consider its default branch.
func BuildGitAuthedLsRemoteCommand(remoteURL, ref string) string {
	return fmt.Sprintf(
		"GIT_TERMINAL_PROMPT=0 git %s ls-remote %s %s 2>/dev/null | head -1 | cut -f1 || true",
		gitCredentialHelperArgs(), shellQuote(remoteURL), shellQuote(ref),
	)
}

// BuildGitSessionAuthProbeCommand builds the post-write verification probe: an
// authenticated remote-HEAD read WITHOUT the inline candidate token — it
// authenticates from the SESSION's $GIT_TOKEN,
// proving the whole chain (platform env store → fresh-SSH-session env →
// helper → remote) end-to-end before git-push-setup stamps `configured`.
// Fails loud (no `|| true`): a non-zero exit IS the signal the env value
// has not propagated yet (caller retries within the ~5-10s zembed window)
// or the write landed wrong.
//
// Against a remote on the Mate's HQ it runs under HQ's bounds (hqGit), so a
// delivery's proof fails fast like its every other step.
func BuildGitSessionAuthProbeCommand(remoteURL, hqURL string) string {
	if IsHQRemote(remoteURL, hqURL) {
		return hqGit(hqCredentialHelperArgs() + " ls-remote " + shellQuote(remoteURL) + " HEAD")
	}
	return fmt.Sprintf(
		"GIT_TERMINAL_PROMPT=0 git %s ls-remote %s HEAD",
		gitCredentialHelperArgsFor(remoteURL, hqURL), shellQuote(remoteURL),
	)
}

// BuildGitReconstructCommand rebuilds a missing /var/www/.git from the
// recorded remote (spec-git-delivery-target §5 / gate blocker
// git-state-missing): init on main + identity (set-if-absent, from the
// supplied identity — F3: pass a GitHub-derived identity when available so
// a reconstructed repo lands human-attributed from the first init, or
// ops.DeployGitIdentity for the robot fallback when no derivation ran) +
// origin + persistent credential helper, then an authenticated fetch of
// the remote HEAD and a MIXED reset onto it — the index aligns to the
// remote tree while the WORKING TREE is never touched, so nothing on the
// container can be lost. When the artifact tree matches the pushed code
// (the normal case after a CI build), `git status` comes out clean; any
// genuine divergence stays visible as uncommitted changes for the caller
// to report honestly.
//
// Guarded by `test ! -d .git` — on a present repo the `if` condition is
// false and the whole command no-ops (a bare `if...then...fi` with no
// `else` exits 0 on a false condition; nothing extra is needed), so
// callers may run it idempotently after a presence check without a
// TOCTOU window.
// Auth: the SESSION env credential helper — reconstruction only runs for
// pairs whose GIT_TOKEN service secret already exists.
func BuildGitReconstructCommand(workingDir, remoteURL, hqURL string, identity GitIdentity) string {
	quoted := shellQuote(remoteURL)
	return fmt.Sprintf(
		`cd %s && if test ! -d .git; then git init -q -b main && %s && { %s || :; } && git remote add origin %s && %s && GIT_TERMINAL_PROMPT=0 git %s fetch -q origin HEAD && git update-ref refs/heads/main FETCH_HEAD && git reset -q FETCH_HEAD; fi`,
		shellQuote(workingDir),
		gitIdentityEnsureFragmentFor(identity),
		git.SecretHookCommand(),
		quoted,
		gitCredentialHelperConfigFragment(remoteURL, hqURL),
		gitCredentialHelperArgsFor(remoteURL, hqURL),
	)
}

// SelfBuildTarget reports whether a delivery's build target IS its push
// source — the single predicate that owns ".git ships in the artifact"
// (spec-git-delivery-target §5). ZCP's own ssh deploys derive `zcli push
// -g` from it, and the emitted GitHub Actions workflow template must
// mirror it: a CI build of the push source without -g replaces the
// container with an artifact carrying no /var/www/.git, destroying the
// origin + history the launch gate reads (the prod.txt T2 wipe spiral).
// Cross-builds (pair dev→stage) correctly stay git-less — ZCP never
// reads git state from a build-only target.
func SelfBuildTarget(pushSource, buildTarget string) bool {
	return pushSource != "" && pushSource == buildTarget
}

// gitCredentialHelperConfigFragment returns the shell fragment that
// persists the helper into the repo's .git/config, url-scoped to the
// remote's host (`credential.https://<host>.helper` — a GLOBAL helper
// would answer for ANY https host, including an untrusted second remote;
// url-scoping is parity with the retired .netrc `machine <host>` line).
//
// Persisting the helper serves git invocations OUTSIDE ZCP's own commands
// (manual `ssh <host> git push`, the Mate's own shell on the mount, user
// tooling) — ZCP's own operations carry the helper per-invocation via
// gitCredentialHelperArgs and do not depend on this config state. Because
// the helper lives in .git/config, it rides the `-g` artifact into
// replacement containers exactly like the deploy identity does.
//
// The helper's text depends on the host: a remote on the Mate's HQ (hqURL,
// "" on a container that names none) gets the helper that also answers
// the Mate's shell (hqCredentialHelperShell); every other host answers
// GIT_TOKEN only. Every scope carries the remote's port when it is not 443
// (scopeWithPort). A remote whose host cannot be a scope (an IPv6
// literal, a name with an underscore, metacharacters) gets no helper at all:
// parseGitHost's github.com default is never a scope, since a helper stored
// there would answer github.com with this remote's token.
//
// ~/.netrc is never touched: its entries for other hosts are a person's
// (docs/spec-workflows.md §8 DR-13). It is the no-op `:` when the remote's
// host is no scope to write the helper under.
func gitCredentialHelperConfigFragment(remoteURL, hqURL string) string {
	scope, helper, ok := persistedHelperScope(remoteURL, hqURL, gitCredentialHelperShell, hqCredentialHelperShell)
	if !ok {
		return ":"
	}
	return fmt.Sprintf("git config %s %s",
		shellQuote("credential.https://"+scope+".helper"),
		shellQuote(helper),
	)
}

// persistedHelperScope is the scope a helper persisted for remoteURL is
// stored under, and which of the caller's two helpers it is: hq under HQ's
// scope (hqCredentialScope) for a remote on the Mate's HQ, plain under the
// remote's host otherwise — either with the remote's port when it names one
// other than 443 (scopeWithPort); ok is false when that host can be no scope
// (gitCredentialScopeHost). A dev service's checkout and a lease's pass their
// own pair, so both are scoped by this one rule.
func persistedHelperScope(remoteURL, hqURL, plain, hq string) (scope, helper string, ok bool) {
	scope, ok = gitCredentialScopeHost(remoteURL)
	if !ok {
		return "", "", false
	}
	if hqScope, onHQ := hqCredentialScope(remoteURL, hqURL, scope); onHQ {
		return hqScope, hq, true
	}
	return scopeWithPort(remoteURL, scope), plain, true
}

// scopeWithPort is host, the scope host an https remoteURL resolved to, with
// the remote's port when it names one other than 443: git matches a scope's
// port exactly (live, git 2.50: a helper under `https://host` is never asked
// for `https://host:8443`, and one under `https://host:8443` never for the
// default port). Any other remote keeps host alone.
func scopeWithPort(remoteURL, host string) string {
	remote, err := url.Parse(remoteURL)
	if err != nil || !strings.EqualFold(remote.Scheme, httpsScheme) || !strings.EqualFold(remote.Hostname(), host) {
		return host
	}
	if port := httpsPort(remote); port != defaultHTTPSPort {
		return host + ":" + port
	}
	return host
}

// IsHQRemote reports whether remoteURL is a repository on the Mate's HQ:
// https, on HQ's own host and port. hqURL is HQ's address, "" when this
// container names none.
func IsHQRemote(remoteURL, hqURL string) bool {
	if hqURL == "" {
		return false
	}
	remote, err := url.Parse(remoteURL)
	if err != nil || !strings.EqualFold(remote.Scheme, httpsScheme) {
		return false
	}
	hq, err := url.Parse(hqURL)
	if err != nil || !strings.EqualFold(hq.Scheme, httpsScheme) || hq.Hostname() == "" {
		return false
	}
	return strings.EqualFold(remote.Hostname(), hq.Hostname()) && httpsPort(remote) == httpsPort(hq)
}

// hqCredentialScope is the scope HQ's helper is stored under — HQ's host,
// with its port when it names one other than 443, since git matches a
// scope's port exactly — and whether remoteURL is on the Mate's HQ at all.
// host is the scope host the remote already resolved to: the helper that
// falls back to `zcp hq git-credential` is written only when it and HQ's
// address name the same host.
func hqCredentialScope(remoteURL, hqURL, host string) (string, bool) {
	if !IsHQRemote(remoteURL, hqURL) {
		return "", false
	}
	remote, err := url.Parse(remoteURL)
	if err != nil || !strings.EqualFold(remote.Hostname(), host) {
		return "", false
	}
	return scopeWithPort(remoteURL, host), true
}

// The persisted helper's scope is always https (credential.https://…); a
// remote over any other scheme gets the plain helper.
const (
	httpsScheme      = "https"
	defaultHTTPSPort = "443"
)

// httpsPort is the port an https URL connects to.
func httpsPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	return defaultHTTPSPort
}

// gitCredentialScopeHost is the host a persisted helper is stored under, and
// whether the remote has one: parseGitHost's answer only when it is the
// remote's own host rather than its default.
func gitCredentialScopeHost(remoteURL string) (string, bool) {
	host := parseGitHost(remoteURL)
	if host != defaultGitHost {
		return host, true
	}
	if u, err := url.Parse(remoteURL); err == nil && strings.Contains(remoteURL, "://") {
		return host, strings.EqualFold(u.Hostname(), defaultGitHost)
	}
	return host, strings.HasPrefix(strings.ToLower(remoteURL), defaultGitHost+"/")
}

// BuildGitTagListCommand lists the remote's version tags (authenticated —
// works for private repos too) for the release act's next-version
// suggestion. Output: one `<sha>\trefs/tags/vX.Y.Z` line per tag.
func BuildGitTagListCommand(remoteURL string) string {
	return fmt.Sprintf(
		"GIT_TERMINAL_PROMPT=0 git %s ls-remote --tags %s 'v*' || true",
		gitCredentialHelperArgs(), shellQuote(remoteURL),
	)
}

// GitTagPushUnchanged reports whether output, a BuildGitTagPushCommand's,
// says the remote held the tag already. It reads the tag's own line: a push
// can send other tags too (push.followTags).
func GitTagPushUnchanged(output, version string) bool {
	return strings.Contains("\n"+output, "\n=\trefs/tags/"+version+":")
}

// gitTagNotMade is said by a BuildGitTagPushCommand whose git tag failed.
const gitTagNotMade = "zcp: git did not make the tag"

// gitTagNotSent start the lines git ends with before it sends a tag, and
// ssh's before it reaches the host.
var gitTagNotSent = []string{
	gitTagNotMade, "fatal: Authentication failed", "fatal: could not read Username", "fatal: could not read Password",
	"fatal: unable to access", "fatal: Could not read from remote repository", "fatal: repository '",
	"ssh: connect to host", "ssh: Could not resolve hostname",
}

// GitTagPushRefused reports whether output, a failed tag push's, says that
// the remote refused version or was never sent it. Any other failure leaves
// open whether the remote took the tag.
func GitTagPushRefused(output, version string) bool {
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "!") && strings.Contains(line, "rejected]") &&
			(strings.Contains(line, "refs/tags/"+version+":") || strings.Contains(line, " "+version+" -> ")) {
			return true
		}
		if slices.ContainsFunc(gitTagNotSent, func(said string) bool { return strings.HasPrefix(line, said) }) {
			return true
		}
	}
	return false
}

// BuildGitTagReadCommand reads version's tag at the remote, for GitTagCommit.
func BuildGitTagReadCommand(workingDir, remote, version string) string {
	ref := "refs/tags/" + version
	return fmt.Sprintf(
		"cd %s && GIT_TERMINAL_PROMPT=0 git %s ls-remote --tags %s %s %s",
		shellQuote(workingDir), gitCredentialHelperArgs(), shellQuote(remote), shellQuote(ref), shellQuote(ref+"^{}"),
	)
}

// GitTagCommit is the commit that version's tag names in listed, the output
// of git ls-remote, or "" where the remote has no such tag.
func GitTagCommit(listed, version string) string {
	commit := ""
	for line := range strings.SplitSeq(listed, "\n") {
		switch sha, ref, _ := strings.Cut(strings.TrimSpace(line), "\t"); ref {
		case "refs/tags/" + version + "^{}":
			return sha
		case "refs/tags/" + version:
			commit = sha
		}
	}
	return commit
}

// BuildGitTagPushCommand creates an annotated release tag on commit and
// pushes it (spec-git-delivery-target §7). commit is the pushed HEAD the
// caller verified (the P-LP-11 read), so the tag names exactly the state the
// production pipeline will build, also when HEAD moves meanwhile. Auth via the session-env credential helper.
//
// remote is a remote's name or an address. A local tag that already names
// commit, which a release refused at its push leaves behind, is pushed as it
// is; a tag of another commit fails the command (gitTagNotMade).
func BuildGitTagPushCommand(workingDir, remote, version, commit string) string {
	qv := shellQuote(version)
	return fmt.Sprintf(
		"cd %s && { test \"$(git rev-parse -q --verify %s)\" = %s || git tag -a %s -m %s %s || { echo %s; false; }; } && GIT_TERMINAL_PROMPT=0 git %s push --porcelain --no-follow-tags %s %s",
		shellQuote(workingDir), shellQuote("refs/tags/"+version+"^{commit}"), shellQuote(commit), qv, shellQuote("release "+version), shellQuote(commit), shellQuote(gitTagNotMade), gitCredentialHelperArgs(), shellQuote(remote), shellQuote("refs/tags/"+version+":refs/tags/"+version),
	)
}
