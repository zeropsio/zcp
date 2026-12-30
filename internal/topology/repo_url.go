package topology

import (
	"net/url"
	"strings"
)

// RedactRepoURLCredentials masks the credential in a repository address zcp
// has not cleaned — an agent's input — before it is echoed into an
// agent-facing payload, a blocker message or a warning: an ssh address keeps
// its login and masks a password as `user:***`, every other scheme's whole
// userinfo becomes `***` (repoURLCredential). An address a URL parser refuses
// is masked too; a form without `://` is returned unchanged.
func RedactRepoURLCredentials(remote string) string {
	scheme, login, host, ok := repoURLCredential(remote)
	if !ok {
		return remote
	}
	mask := "***"
	if IsSSHScheme(scheme) {
		mask = login + ":***"
	}
	return scheme + "://" + mask + "@" + host
}

// RepoURLWithoutCredential is remote with its credential dropped by the rule
// of repoURLCredential: an ssh address keeps its login and loses its password,
// every other loses its whole userinfo. An address without a credential is
// returned as it is, so a caller tells a dropped credential by inequality.
// Every repository address zcp keeps or emits — a pair record's RemoteURL, a
// live origin it reads, the remote a push names — is this form: a tool result
// reaches every reader of a Mate's conversation (docs/spec-mate.md §1.0), and
// zcp authenticates git with the credential helper, never with the address.
func RepoURLWithoutCredential(remote string) string {
	scheme, login, host, ok := repoURLCredential(remote)
	if !ok {
		return remote
	}
	if IsSSHScheme(scheme) {
		return scheme + "://" + login + "@" + host
	}
	return scheme + "://" + host
}

// repoURLCredential finds the credential in a repository address's userinfo.
// An ssh address (IsSSHScheme) carries one only as a password — a lone user
// (`ssh://git@host/…`) is a login — while in every other scheme the whole
// userinfo is one, since there a lone user is a token as often as a name: a
// live `git remote get-url origin` can carry a full PAT the user pasted. It
// reads the address's shape and never parses it, so an address a URL parser
// refuses is read too. A form without `://` (scp-style git@host:owner/repo, a
// path) carries a host login, not a secret. ok is false when there is no
// credential; login is the ssh login kept, host what follows the userinfo.
func repoURLCredential(remote string) (scheme, login, host string, ok bool) {
	scheme, rest, hasScheme := strings.Cut(strings.TrimSpace(remote), "://")
	if !hasScheme {
		return "", "", "", false
	}
	authority := rest
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		authority = rest[:end]
	}
	at := strings.LastIndex(authority, "@")
	if at < 0 {
		return "", "", "", false
	}
	if IsSSHScheme(scheme) {
		user, _, secret := strings.Cut(authority[:at], ":")
		if !secret {
			return "", "", "", false
		}
		login = user
	}
	return scheme, login, rest[at+1:], true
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

// IsSSHRepoURL is whether git reaches remote over ssh, so with a key: by its
// scheme, or by the scp form that has none (git@host:owner/repo).
func IsSSHRepoURL(remote string) bool {
	remote = strings.TrimSpace(remote)
	if scheme, _, ok := strings.Cut(remote, "://"); ok {
		return IsSSHScheme(scheme)
	}
	return strings.HasPrefix(remote, "git@")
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

// publicGitHosts are the hosts an import's buildFromGit can clone from
// without a credential.
var publicGitHosts = map[string]bool{"github.com": true, "gitlab.com": true}

// IsPublicGitHost reports a repository URL on a public git host.
func IsPublicGitHost(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	return publicGitHosts[strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")]
}

// SameRepoURL compares canonical addresses without regard to case. On known
// public hosts, the git login over SSH uses the same repository path as HTTPS.
func SameRepoURL(a, b string) bool {
	a = repoComparisonURL(a)
	return a != "" && strings.EqualFold(a, repoComparisonURL(b))
}

func repoComparisonURL(remote string) string {
	remote = CanonicalRepoURL(remote)
	address, separator := remote, ":"
	if scheme, rest, ok := strings.Cut(remote, "://"); ok {
		if !IsSSHScheme(scheme) {
			return remote
		}
		address, separator = rest, "/"
	}
	address, ok := strings.CutPrefix(address, "git@")
	if !ok {
		return remote
	}
	host, path, _ := strings.Cut(address, separator)
	if !publicGitHosts[strings.ToLower(host)] || path == "" || strings.HasPrefix(path, "/") || strings.ContainsAny(path, "?#") {
		return remote
	}
	return "https://" + host + "/" + path
}
