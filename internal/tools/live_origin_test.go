package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

// witness: internal/tools/workflow_export_probe.go | return topology.RepoURLWithoutCredential(strings.TrimSpace(string(out))), nil → return strings.TrimSpace(string(out)), nil
func TestReadGitRemoteURL_LONOCRED_ReadsTheOriginWithoutItsCredential(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, live, want string
	}{
		{"https token with a user", "https://x-access-token:FAKE_TOKEN@github.com/acme/app.git\n", "https://github.com/acme/app.git"},
		{"ssh password", "ssh://git:FAKE_TOKEN@github.com/acme/app.git\n", "ssh://git@github.com/acme/app.git"},
		{"no credential", "https://github.com/acme/app.git\n", "https://github.com/acme/app.git"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := readGitRemoteURL(context.Background(), catSSH{yaml: tt.live}, "appdev")
			if err != nil {
				t.Fatalf("readGitRemoteURL: %v", err)
			}
			if got != tt.want {
				t.Errorf("readGitRemoteURL = %q, want %q", got, tt.want)
			}
		})
	}
}

// pushCommand is the git push stub ran, "" when none ran.
func pushCommand(ssh *stubSSHWithCommands) string {
	for _, cmd := range ssh.commands {
		if strings.Contains(cmd, " push --no-follow-tags -u origin ") {
			return cmd
		}
	}
	return ""
}

// gitPushFromAppdev runs a git-push of appdev, recorded with remote, from a
// checkout whose origin is origin, and returns the result's text and the
// stub that saw its commands.
func gitPushFromAppdev(t *testing.T, recorded, origin, inputRemote string) (string, *stubSSHWithCommands) {
	t.Helper()
	stateDir := t.TempDir()
	setupDeployedService(t, stateDir, "appdev", "")
	markGitPushConfigured(t, stateDir, "appdev")
	if err := workflow.UpdateServiceMeta(stateDir, "appdev", func(m *workflow.ServiceMeta) error {
		m.RemoteURL = recorded
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ssh := &stubSSHWithCommands{tokenOutput: []byte("1"), pushOutput: []byte("ok"), originOutput: []byte(origin)}
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	RegisterDeploySSH(srv, platform.NewMock(), okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{}, stateDir, testDeployEngine(t), nil, DevsupSource{})
	args := map[string]any{"targetService": "appdev", "strategy": "git-push"}
	if inputRemote != "" {
		args["remoteUrl"] = inputRemote
	}
	result := callTool(t, srv, "zerops_deploy", args)
	text := getTextContent(t, result)
	if result.IsError {
		t.Fatalf("git-push failed: %s", text)
	}
	return text, ssh
}

// witness: internal/tools/deploy_git_push.go | if origin != "" && topology.SameRepoURL(origin, remote) { → if origin != "" && origin == remote {
// witness: internal/tools/deploy_git_push.go | if err != nil || needsKey(origin, remote) { → if err != nil {
func TestGitPush_LOKEEP_OriginOfTheSameRepositoryIsLeftAsItIs(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, origin, wantSet string
	}{
		{"the same repository with a credential", "https://x-access-token:GOOD_TOKEN@github.com/acme/app.git\n", ""},
		{"the same repository without one", "https://github.com/acme/app\n", ""},
		{"another repository with a credential", "https://x-access-token:GOOD_TOKEN@github.com/acme/other.git\n", "set-url origin 'https://github.com/acme/app'"},
		{"the same repository over ssh", "git@github.com:acme/app.git\n", "set-url origin 'https://github.com/acme/app'"},
		{"the same repository over an ssh address", "ssh://git@github.com/acme/app\n", "set-url origin 'https://github.com/acme/app'"},
		{"no origin", "", "set-url origin 'https://github.com/acme/app'"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, ssh := gitPushFromAppdev(t, "https://github.com/acme/app", tt.origin, "")
			push := pushCommand(ssh)
			if push == "" {
				t.Fatalf("no push ran: %q", ssh.commands)
			}
			if tt.wantSet == "" && strings.Contains(push, "set-url") {
				t.Errorf("the push rewrites an origin of the same repository: %s", push)
			}
			if tt.wantSet != "" && !strings.Contains(push, tt.wantSet) {
				t.Errorf("the push does not set origin to the address (%s): %s", tt.wantSet, push)
			}
			if strings.Contains(push, "GOOD_TOKEN") {
				t.Errorf("the push names the origin's credential: %s", push)
			}
		})
	}
}

// witness: internal/tools/deploy_git_push.go | return topology.RepoURLWithoutCredential(inputRemote) → return inputRemote
func TestGitPush_LOPASSED_APassedRemoteIsPushedAndSaidWithoutItsCredential(t *testing.T) {
	t.Parallel()
	text, ssh := gitPushFromAppdev(t, "https://github.com/acme/app", "", "https://x-access-token:FAKE_TOKEN@github.com/acme/app")
	if strings.Contains(text, "FAKE_TOKEN") {
		t.Errorf("the result carries the credential: %s", text)
	}
	if !strings.Contains(text, "Code pushed from appdev to https://github.com/acme/app") {
		t.Errorf("the result does not say the address without its credential: %s", text)
	}
	if push := pushCommand(ssh); strings.Contains(push, "FAKE_TOKEN") || !strings.Contains(push, "set-url origin 'https://github.com/acme/app'") {
		t.Errorf("the push does not set origin to the address without its credential: %s", push)
	}
}

// witness: internal/tools/launch_source_control_gate.go | checkoutRemoteFor(ctx, ssh, pushHostname, exportRepoRoot, remoteURL) → remoteURL
func TestPushProof_LOPROOF_ReadsThroughAnOriginOfTheRecordedRepository(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, origin, want string
	}{
		{"the same repository with a credential", "https://x-access-token:GOOD_TOKEN@github.com/acme/app.git\n", " ls-remote 'origin' 'main'"},
		{"another repository", "https://x-access-token:GOOD_TOKEN@github.com/acme/other.git\n", " ls-remote 'https://github.com/acme/app' 'main'"},
		{"no origin", "", " ls-remote 'https://github.com/acme/app' 'main'"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ssh := &containerSSHStub{dispatch: func(cmd string) ([]byte, error) {
				if strings.Contains(cmd, "git remote get-url origin") {
					return []byte(tt.origin), nil
				}
				return []byte("ok"), nil
			}}
			if _, err := readLaunchPushProofContainer(context.Background(), ssh, "appdev", "https://github.com/acme/app", "main"); err != nil {
				t.Fatalf("readLaunchPushProofContainer: %v", err)
			}
			var ls string
			for _, cmd := range ssh.commands {
				if strings.Contains(cmd, " ls-remote ") {
					ls = cmd
				}
			}
			if !strings.Contains(ls, tt.want) {
				t.Errorf("the push proof's ls-remote lacks %q: %q", tt.want, ls)
			}
		})
	}
}
