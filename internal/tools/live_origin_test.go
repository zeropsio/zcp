package tools

import (
	"context"
	"testing"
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
