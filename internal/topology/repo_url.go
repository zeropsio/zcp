package topology

import (
	"net/url"
	"strings"
)

// RedactRepoURLCredentials masks the credential in a repository address's
// userinfo before the address is echoed into any agent-facing payload: an
// ssh address (IsSSHScheme) keeps its login and masks a password as
// `user:***` — a lone user (`ssh://git@host/…`) is a login, kept — and
// every other scheme's whole userinfo becomes `***`, since there a lone
// user is a token as often as a name: a live `git remote get-url origin`
// can carry a full PAT the user pasted, and ZCP never reflects that secret
// back into a response, a blocker message or a drift warning. It reads the
// address's shape and never parses it, so an address a URL parser refuses is
// masked too. A form without `://` (scp-style git@host:owner/repo, a path)
// carries a host login, not a secret, and is returned unchanged. Single
// owner: every echo site routes through here.
func RedactRepoURLCredentials(remote string) string {
	trimmed := strings.TrimSpace(remote)
	scheme, rest, ok := strings.Cut(trimmed, "://")
	if !ok {
		return remote
	}
	authority := rest
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		authority = rest[:end]
	}
	at := strings.LastIndex(authority, "@")
	if at < 0 {
		return remote
	}
	mask := "***"
	if IsSSHScheme(scheme) {
		user, _, secret := strings.Cut(authority[:at], ":")
		if !secret {
			return remote
		}
		mask = user + ":***"
	}
	return scheme + "://" + mask + "@" + rest[at+1:]
}

// IsSSHScheme is whether scheme is git's ssh, in any case (ssh, git+ssh,
// ssh+git): the only schemes whose lone user is a login, never a secret.
func IsSSHScheme(scheme string) bool {
	for _, ssh := range []string{"ssh", "git+ssh", "ssh+git"} {
		if strings.EqualFold(scheme, ssh) {
			return true
		}
	}
	return false
}

// RepoURLWithoutCredential is u with its credential dropped, the rule
// RedactRepoURLCredentials masks by: an ssh address keeps its login and loses
// its password, any other loses its whole userinfo. had is whether u carried
// a credential, so an address with had false is used as it is.
func RepoURLWithoutCredential(u *url.URL) (clean string, had bool) {
	if u.User == nil {
		return u.String(), false
	}
	_, hasPassword := u.User.Password()
	if IsSSHScheme(u.Scheme) && !hasPassword {
		return u.String(), false
	}
	stripped := *u
	stripped.User = nil
	if IsSSHScheme(u.Scheme) {
		stripped.User = url.User(u.User.Username())
	}
	return stripped.String(), true
}

// CanonicalRepoURL normalizes a git repository URL to the form Zerops'
// `buildFromGit` clone-preflight accepts: no surrounding whitespace, no
// trailing slash, no trailing ".git" suffix.
//
// Why this matters: a trailing ".git" — the conventional git clone-URL form
// (https://github.com/owner/repo.git) that `git remote get-url origin` and
// most "copy clone URL" buttons hand out — makes the platform's clone-preflight
// REJECT the import. The build reaches terminal FAILED in ~0.3s with no build
// container and no logs; the same URL without ".git" builds cleanly. ZCP owns
// what it writes into `buildFromGit`, so it must emit the canonical form.
//
// Scope is deliberately narrow suffix canonicalization for repo IDENTITY:
// trim space, one trailing slash, one trailing ".git", then a trailing slash
// again (covers the ".git/" combo). Host, scheme, auth, path case, and the
// scp-form (git@host:owner/repo) are preserved untouched — never rewritten.
//
// Idempotent: CanonicalRepoURL(CanonicalRepoURL(x)) == CanonicalRepoURL(x),
// so emit sites and identity-comparison sites can apply it freely.
func CanonicalRepoURL(remote string) string {
	remote = strings.TrimSpace(remote)
	remote = strings.TrimSuffix(remote, "/")
	remote = strings.TrimSuffix(remote, ".git")
	remote = strings.TrimSuffix(remote, "/")
	return remote
}

// RepoIdentity is a repository's address as an identity any reader may see —
// a lease's repository on the envelope among them (docs/spec-mate.md §2.8a.3):
// its canonical form (CanonicalRepoURL) with no userinfo, query or fragment,
// so no credential rides it whatever the address held. "" for an address that
// is no URL with a scheme and a host.
func RepoIdentity(remote string) string {
	u, err := url.Parse(strings.TrimSpace(remote))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	u.User, u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = nil, "", false, "", ""
	return CanonicalRepoURL(u.String())
}

// SameRepoURL reports whether two addresses name the same repository: equal
// in canonical form (CanonicalRepoURL) but for case, which hosts like GitHub
// ignore in the host, owner and name.
func SameRepoURL(a, b string) bool {
	a = CanonicalRepoURL(a)
	return a != "" && strings.EqualFold(a, CanonicalRepoURL(b))
}
