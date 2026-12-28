// Tests for: ops/deploy.go — Git/command helper tests.
package ops

import (
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/ops/git"
)

func containsSubstring(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(s) > 0 && contains(s, sub))
}

func contains(s, sub string) bool {
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestBuildSSHCommand_GitGuard(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		serviceID  string
		workDir    string
		includeGit bool
		wantParts  []string
		wantAbsent []string
	}{
		{
			name:      "basic command with split init/identity-ensure and no auto-commit",
			serviceID: "svc-123",
			workDir:   "/var/www",
			wantParts: []string{
				// gitInit only fires when .git/ is missing (cold path /
				// migration). Identity ensure is top-level and set-if-
				// absent — runs always, but never stomps a value already
				// there — so a pre-existing .git/ from a buildFromGit
				// clone (B13) still gets a canonical identity filled when
				// none exists (P1). The HEAD guarantee follows, so zcli's
				// archiver always has a commit to diff against (P2) —
				// there is no `git add` / `git commit` in this command at
				// all; the dirty tree ships via zcli's own ephemeral
				// stash-archive.
				"(test -d .git || git init -q -b main)",
				`(test -n "$(git config user.email)" || git config user.email 'agent@zerops.io') && (test -n "$(git config user.name)" || git config user.name 'Zerops Agent')`,
				`(git rev-parse -q --verify HEAD >/dev/null || git update-ref HEAD "$(git -c user.email='agent@zerops.io' -c user.name='Zerops Agent' commit-tree "$(git mktree </dev/null)" -m 'zcp init')")`,
				"zcli push --service-id svc-123",
			},
			wantAbsent: []string{
				"rm -rf .git",
				"git remote",
				".gitignore",
				// Identity ensure nested inside the gitInit OR branch
				// reverts the B13 fix — the buildFromGit case (.git/
				// exists from upstream clone, but no identity) would
				// short-circuit and fail with `fatal: unable to
				// auto-detect email address`.
				"(git init -q -b main && git config user.email",
				// P2: never stage or commit on a direct deploy.
				"git add -A",
				"git commit -q -m 'deploy'",
			},
		},
		{
			name:      "with different region",
			serviceID: "svc-789",
			workDir:   "/var/www",
			wantParts: []string{
				"zcli push --service-id svc-789",
				"(test -d .git || git init -q -b main)",
				"git config user.email 'agent@zerops.io'",
			},
		},
		{
			name:       "with includeGit flag",
			serviceID:  "svc-123",
			workDir:    "/var/www",
			includeGit: true,
			wantParts: []string{
				"zcli push --service-id svc-123 -g",
			},
		},
		{
			name:      "uses hardcoded deploy identity regardless of auth info",
			serviceID: "svc-100",
			workDir:   "/var/www",
			wantParts: []string{
				"git config user.email 'agent@zerops.io'",
				"git config user.name 'Zerops Agent'",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cmd := buildSSHCommand(tt.serviceID, tt.workDir, "", tt.includeGit, "", "/tmp/zcp-push-test")

			for _, part := range tt.wantParts {
				if !contains(cmd, part) {
					t.Errorf("command missing %q\ngot: %s", part, cmd)
				}
			}
			outside := strings.Replace(cmd, git.SecretHookCommand(), "", 1)
			for _, absent := range tt.wantAbsent {
				if contains(outside, absent) {
					t.Errorf("command should NOT contain %q\ngot: %s", absent, cmd)
				}
			}
		})
	}
}

func TestBuildSSHCommand_FreshInit_BranchMain(t *testing.T) {
	t.Parallel()

	cmd := buildSSHCommand("svc-1", "/var/www", "", false, "", "/tmp/zcp-push-test")

	if !contains(cmd, "git init -q -b main") {
		t.Errorf("fresh init must use -b main\ngot: %s", cmd)
	}
}

// TestBuildSSHCommand_NoAutoCommit_HeadGuardPresent is the P2 shape pin:
// no `git add` / `git commit` anywhere in the emitted command (a direct
// deploy is an artifact operation — it must never mint a user-visible
// commit), the HEAD-guard fragment is present so zcli's archiver always
// has a commit to diff against, and the guard's marker commit carries the
// robot identity inline via `-c` (never persisted config, regardless of
// what the identity-ensure fragment did or didn't write).
func TestBuildSSHCommand_NoAutoCommit_HeadGuardPresent(t *testing.T) {
	t.Parallel()

	cmd := buildSSHCommand("svc-1", "/var/www", "", false, "", "/tmp/zcp-push-test")

	deploys := strings.Replace(cmd, git.SecretHookCommand(), "", 1) // its words name `git commit`
	for _, forbidden := range []string{"git add -A", "git add ", "-m 'deploy'", "git commit"} {
		if contains(deploys, forbidden) {
			t.Errorf("command must NOT contain %q — direct deploy never commits\ngot: %s", forbidden, cmd)
		}
	}
	for _, want := range []string{
		"git rev-parse -q --verify HEAD",
		"git update-ref HEAD",
		"commit-tree",
		"git mktree </dev/null",
		"-c user.email='agent@zerops.io' -c user.name='Zerops Agent'",
		"-m 'zcp init'",
	} {
		if !contains(cmd, want) {
			t.Errorf("command missing HEAD-guard fragment piece %q\ngot: %s", want, cmd)
		}
	}
}

func TestBuildSSHCommand_PreservesRemoteAndGitignore(t *testing.T) {
	t.Parallel()

	cmd := buildSSHCommand("svc-1", "/var/www", "", false, "", "/tmp/zcp-push-test")

	outside := strings.Replace(cmd, git.SecretHookCommand(), "", 1) // its words name .gitignore
	unwanted := []string{"git remote", ".gitignore"}
	for _, s := range unwanted {
		if contains(outside, s) {
			t.Errorf("command must NOT contain %q\ngot: %s", s, cmd)
		}
	}
}

// TestBuildSSHCommand_TokenNeverPersists pins guide 0.9 / A6: a self-deploy
// must not leave the Mate's Zerops key behind in the app container's zcli
// config, where the app's own dependencies run. `zcli login` writes the token
// to ~/.config/zcli — so there is none; the one `zcli push` gets the key
// through its environment (zcli reads ZEROPS_TOKEN), read from the push
// call's stdin and never written into the command, whatever it holds.
func TestBuildSSHCommand_TokenNeverPersists(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		authInfo   auth.Info
		setup      string
		includeGit bool
		wantParts  []string
	}{
		{
			name:      "plain push",
			authInfo:  testAuthInfo(),
			wantParts: []string{" && " + pushKeyRead + " && ", "zcli push --service-id svc-1"},
		},
		{
			name:       "push with setup and .git",
			authInfo:   testAuthInfo(),
			setup:      "prod",
			includeGit: true,
			wantParts:  []string{" && " + pushKeyRead + " && ", "zcli push --service-id svc-1 --setup 'prod' -g"},
		},
		{
			name:      "token with a shell metacharacter stays quoted",
			authInfo:  auth.Info{Key: func() string { return "tok'en; rm -rf /" }},
			wantParts: []string{" && " + pushKeyRead + " && ", "zcli push --service-id svc-1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cmd := buildSSHCommand("svc-1", "/var/www", tt.setup, tt.includeGit, "", "/tmp/zcp-push-test")

			if contains(cmd, "zcli login") {
				t.Errorf("command must NOT log zcli in on the remote host (the token would persist)\ngot: %s", cmd)
			}
			if contains(cmd, tt.authInfo.Key()) {
				t.Errorf("command carries the token %q\ngot: %s", tt.authInfo.Key(), cmd)
			}
			if got := string(pushKeyInput(tt.authInfo)); got != tt.authInfo.Key()+"\n" {
				t.Errorf("push stdin = %q, want the token %q as one line", got, tt.authInfo.Key())
			}
			for _, want := range tt.wantParts {
				if !contains(cmd, want) {
					t.Errorf("command missing %q\ngot: %s", want, cmd)
				}
			}
		})
	}
}
