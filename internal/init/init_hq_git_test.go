package init

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/testexec"
)

// INIT-HQ-GIT — A Mate's configuration gives its own git config the helper
// that asks zcp for HQ's credential, once however often it runs, so git in
// the Mate's shell reaches an HQ repository outside the dev copy too — a
// customer's go-live cloned an HQ repository into /tmp and was asked for a
// password (2026-12-13).
// witness: internal/init/init_hq_git.go | "--file", path, "--replace-all", key, helper) → "--file", path, "--add", key, helper)
func TestWriteHQGitHelper_InitHQGit_CloneOutsideTheDevCopyAnswered(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	gitconfig := filepath.Join(dir, ".gitconfig")
	// zcp answers HQ's host as zcp hq git-credential does, with the key it
	// reads at the call.
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	fake := "#!/bin/sh\ncat >/dev/null\necho username=mate\necho password=the-mates-key\n"
	if err := testexec.WriteFile(filepath.Join(bin, "zcp"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := writeHQGitHelper(gitconfig, "https://hq.example.invalid"); err != nil {
			t.Fatalf("writeHQGitHelper: %v", err)
		}
	}
	all, err := exec.CommandContext(t.Context(), "git", "config", "--file", gitconfig, "--get-all", "credential.https://hq.example.invalid.helper").Output()
	if err != nil || strings.Count(strings.TrimSpace(string(all)), "\n") != 0 {
		t.Fatalf("helpers after two runs = %q, %v; want exactly one", all, err)
	}

	fill := exec.CommandContext(t.Context(), "git", "credential", "fill")
	fill.Dir = dir // no repository: no checkout's config helps
	fill.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=" + dir, "GIT_CONFIG_GLOBAL=" + gitconfig, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0"}
	fill.Stdin = strings.NewReader("protocol=https\nhost=hq.example.invalid\npath=git/o/a/group.git\n\n")
	out, err := fill.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "password=the-mates-key") {
		t.Fatalf("git credential fill for HQ outside any checkout = %q, %v; want the Mate's key", out, err)
	}

	if err := writeHQGitHelper(filepath.Join(dir, "other"), "http://hq.example.invalid"); err != nil {
		t.Fatalf("writeHQGitHelper(http): %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "other")); !os.IsNotExist(err) {
		t.Errorf("an origin that is not https wrote a git config: %v", err)
	}
}
