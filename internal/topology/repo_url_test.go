package topology

import "testing"

func TestCanonicalRepoURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		in, want string
	}{
		// THE bug: a trailing ".git" makes Zerops buildFromGit clone-preflight
		// reject the import (terminal FAILED in ~0.3s, no build logs). The
		// canonical form drops it.
		{"https with .git", "https://github.com/owner/repo.git", "https://github.com/owner/repo"},
		{"https no suffix", "https://github.com/owner/repo", "https://github.com/owner/repo"},
		{"https trailing slash", "https://github.com/owner/repo/", "https://github.com/owner/repo"},
		{"https .git/ combo", "https://github.com/owner/repo.git/", "https://github.com/owner/repo"},
		{"surrounding whitespace", "  https://github.com/owner/repo.git\n", "https://github.com/owner/repo"},
		{"scp ssh form with .git", "git@github.com:owner/repo.git", "git@github.com:owner/repo"},
		{"gitlab subgroup .git", "https://gitlab.com/grp/sub/repo.git", "https://gitlab.com/grp/sub/repo"},
		{"empty", "", ""},
		// Host/scheme/case/auth are repo IDENTITY-irrelevant suffix only —
		// never rewritten. A repo literally named "...git" (no dot) keeps it.
		{"no dot-git not stripped", "https://github.com/owner/mygit", "https://github.com/owner/mygit"},
		{"case preserved", "https://GitHub.com/Owner/Repo.git", "https://GitHub.com/Owner/Repo"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := CanonicalRepoURL(tt.in); got != tt.want {
				t.Errorf("CanonicalRepoURL(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// TestCanonicalRepoURL_Idempotent pins that canonicalizing twice equals
// canonicalizing once — required so emit sites and the gate/cache compare
// sites can apply it freely without double-strip surprises.
func TestRedactRepoURLCredentials(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, in, want string
	}{
		{"pat user+token", "https://octocat:ghp_abcd1234@github.com/owner/repo.git", "https://***@github.com/owner/repo.git"},
		{"token as user only", "https://ghp_abcd1234@github.com/owner/repo", "https://***@github.com/owner/repo"},
		{"http embedded", "http://user:tok@github.com/owner/repo", "http://***@github.com/owner/repo"},
		{"clean https unchanged", "https://github.com/owner/repo.git", "https://github.com/owner/repo.git"},
		{"scp-form unchanged (host login, not secret)", "git@github.com:owner/repo.git", "git@github.com:owner/repo.git"},
		{"ssh user and token", "ssh://user:token@github.com/owner/repo", "ssh://user:***@github.com/owner/repo"},
		{"ssh login kept (a username, not a secret)", "ssh://git@github.com/owner/repo", "ssh://git@github.com/owner/repo"},
		{"git+https token-as-user masked", "git+https://ghp_x@github.com/o/r", "git+https://***@github.com/o/r"},
		{"git+ssh with port", "git+ssh://user:token@host:2222/owner/repo", "git+ssh://user:***@host:2222/owner/repo"},
		{"unparseable still masked", "https://user:token@github.com/owner/%zz", "https://***@github.com/owner/%zz"},
		{"@ in the path only unchanged", "https://github.com/owner/repo@v1", "https://github.com/owner/repo@v1"},
		{"empty unchanged", "", ""},
		{"garbage unchanged", "not a url", "not a url"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := RedactRepoURLCredentials(tt.in); got != tt.want {
				t.Errorf("RedactRepoURLCredentials(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestCanonicalRepoURL_Idempotent(t *testing.T) {
	t.Parallel()
	for _, in := range []string{
		"https://github.com/owner/repo.git",
		"https://github.com/owner/repo.git/",
		"git@github.com:owner/repo.git",
		"https://github.com/owner/repo",
		"",
	} {
		once := CanonicalRepoURL(in)
		if twice := CanonicalRepoURL(once); twice != once {
			t.Errorf("not idempotent for %q: once=%q twice=%q", in, once, twice)
		}
	}
}

// witness: internal/topology/repo_url.go | return "https://" + host + "/" + path → return remote
func TestSameRepoURL_RUSSH_OnePushDestination(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		a, b string
		want bool
	}{
		{"scp", "git@github.com:owner/app.git", "https://GITHUB.COM/Owner/App/", true},
		{"ssh with subgroup", "https://gitlab.com/group/sub/app", "ssh://git@gitlab.com/group/sub/app.git/", true},
		{"ssh alias", "git+ssh://git@github.com/owner/app", "git@github.com:owner/app", true},
		{"another host", "git@github.com:owner/app", "https://gitlab.com/owner/app", false},
		{"another path", "git@gitlab.com:group/sub/app", "https://gitlab.com/group/app", false},
		{"another login", "ssh://other@github.com/owner/app", "https://github.com/owner/app", false},
		{"custom port", "ssh://git@github.com:2222/owner/app", "https://github.com/owner/app", false},
		{"unknown host", "git@host.test:owner/app", "https://host.test/owner/app", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := SameRepoURL(tt.a, tt.b); got != tt.want {
				t.Errorf("SameRepoURL(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
			}
		})
	}
}

// Two addresses name the same repository regardless of the case of its host,
// owner and name, a trailing ".git" or a trailing slash.
func TestSameRepoURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		a, b string
		want bool
	}{
		{"identical", "https://github.com/acme/app", "https://github.com/acme/app", true},
		{"case of host, owner and name", "https://GitHub.com/Acme/App", "https://github.com/acme/app", true},
		{"trailing .git and slash", "https://github.com/acme/app.git/", "https://github.com/acme/app", true},
		{"another repository", "https://github.com/acme/app", "https://github.com/acme/api", false},
		{"another owner", "https://github.com/acme/app", "https://github.com/other/app", false},
		{"another host", "https://github.com/acme/app", "https://gitlab.com/acme/app", false},
		{"empty", "", "https://github.com/acme/app", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := SameRepoURL(tt.a, tt.b); got != tt.want {
				t.Errorf("SameRepoURL(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
			}
		})
	}
}
