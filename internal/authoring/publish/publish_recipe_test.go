package publish

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// witness: internal/authoring/publish/publish_recipe.go | runGit(appDir, "reset", "-q") → runGit(appDir, "status", "-s")
// witness: internal/topology/not_committed.go | "**/.env", → "**/none",
// witness: internal/topology/not_committed.go | "**/id_rsa", → "**/none",
// witness: internal/topology/not_committed.go | "-G" + PrivateKeyHead → "-Gnone"
// witness: internal/topology/not_committed.go | InstalledIgnore + "/**" } → InstalledIgnore + "/none" }
func TestStageAppSource_RPSecret_TheSourceGoesWithoutItsSecrets(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, file := range []string{".env", ".env.example", "api/.env", "api/.env.local", "api/.env.test.local", "api/main.ts", "id_rsa", "node_modules/x/index.js", "web/node_modules/y/.env", "dist/a.js"} {
		path := filepath.Join(dir, file)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(file), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, head := range map[string]string{"web.pem": "-----BEGIN " + "PRIVATE KEY-----", "ca.pem": "-----BEGIN CERTIFICATE-----", ".gitignore": "dist/\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(head), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", ".env", "node_modules/x/index.js"}} {
		if err := runGit(dir, args...); err != nil {
			t.Fatal(err)
		}
	}

	if err := stageAppSource(dir); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), "git", "ls-files")
	cmd.Dir = dir
	staged, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := string(staged); got != ".env.example\n.gitignore\napi/main.ts\nca.pem\n" {
		t.Errorf("the push takes %q, want the source, .gitignore, .env.example and the certificate alone", got)
	}
}

// witness: internal/topology/not_committed.go | --diff-filter=A" → --diff-filter=ACDMR"
// witness: internal/topology/not_committed.go | move := "-M" → move := "-M100%"
// witness: internal/topology/not_committed.go | []string{"-M100%", "--"}, named → []string{"-M", "--"}, named
func TestStageAppSource_RPSecretGone_TrackedFilesArePushedAsTheMaintainerLeftThem(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	put := func(files map[string]string) {
		t.Helper()
		for name, body := range files {
			path := filepath.Join(dir, name)
			if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(body), 0o644)); err != nil {
				t.Fatal(err)
			}
		}
	}
	const env = "A=1\nB=2\nC=3\nD=4\n"
	chain := strings.Repeat("the chain both keys carry\n", 40)
	put(map[string]string{"server.key": "old\n" + chain, "tls.key": "x\n", ".env": env, "main.ts": "1"})
	for _, args := range [][]string{{"init", "-q"}, {"add", "-f", "."}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "with its keys"}} {
		if err := runGit(dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(os.Remove(filepath.Join(dir, "server.key")), os.Remove(filepath.Join(dir, ".env"))); err != nil {
		t.Fatal(err)
	}
	put(map[string]string{"conf/server.key": "new\n" + chain, "tls.key": "moved to a variable\n", "conf/.env": env + "E=5\n", "main.ts": "2"})
	if err := stageAppSource(dir); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "git", "diff", "--cached", "--no-renames", "--name-status")
	cmd.Dir = dir
	if staged, err := cmd.Output(); err != nil || string(staged) != "D\t.env\nA\tconf/.env\nM\tmain.ts\nD\tserver.key\nM\ttls.key\n" {
		t.Errorf("the push changes %q (%v), want each tracked file's change and no new key", staged, err)
	}
}

// TestRepoNameForPublish asserts the pure naming helper that drives
// multi-repo recipe publish. Default (empty) suffix preserves the
// {slug}-app backward-compatible name so existing single-codebase
// recipes keep resolving to their original GitHub repo. Explicit
// suffixes allow dual-runtime / separate-worker recipes to land
// each codebase in its own repo (nestjs-showcase-api, -worker, ...).
func TestRepoNameForPublish(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		slug   string
		suffix string
		want   string
	}{
		{"default suffix preserves backward compat", "laravel-minimal", "", "laravel-minimal-app"},
		{"explicit app suffix equals default", "laravel-minimal", "app", "laravel-minimal-app"},
		{"api suffix for dual-runtime backend", "nestjs-showcase", "api", "nestjs-showcase-api"},
		{"worker suffix for separate worker", "nestjs-showcase", "worker", "nestjs-showcase-worker"},
		{"frontend suffix", "svelte-showcase", "app", "svelte-showcase-app"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := repoNameForPublish(tt.slug, tt.suffix)
			if got != tt.want {
				t.Errorf("repoNameForPublish(%q, %q) = %q, want %q", tt.slug, tt.suffix, got, tt.want)
			}
		})
	}
}
