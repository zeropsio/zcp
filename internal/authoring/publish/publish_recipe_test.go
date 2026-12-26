package publish

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// witness: internal/authoring/publish/publish_recipe.go | runGit(appDir, "reset", "-q") → runGit(appDir, "status", "-s")
// witness: internal/authoring/publish/publish_recipe.go | ":(exclude,glob)**/.env", → ":(exclude,glob)**/none",
func TestStageAppSource_RPSecret_TheSourceGoesWithoutItsSecrets(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, file := range []string{".env", ".env.example", "api/.env", "api/.env.local", "api/.env.test.local", "api/main.ts", "node_modules/x/index.js"} {
		path := filepath.Join(dir, file)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(file), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", ".env"}} {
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
	if got := string(staged); got != ".env.example\napi/main.ts\n" {
		t.Errorf("the push takes %q, want the source and .env.example alone", got)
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
