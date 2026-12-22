package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/testexec"
)

// runInstallScript runs the repository's install.sh under root, with a curl that only records it ran.
func runInstallScript(t *testing.T, root string) (string, bool) {
	t.Helper()
	bin := t.TempDir()
	ran := filepath.Join(bin, "curl-ran")
	fake := "#!/bin/sh\ntouch " + ran + "\nexit 1\n"
	if err := testexec.WriteFile(filepath.Join(bin, "curl"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	// A script that goes on past its guard retries the download; the bound ends it as a failure, not a hang.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "../../install.sh")
	cmd.WaitDelay = time.Second
	cmd.Env = append(os.Environ(), "ZCP_INSTALL_ROOT="+root, "PATH="+bin+":/usr/bin:/bin", "HOME="+t.TempDir())
	out, _ := cmd.CombinedOutput()
	_, err := os.Stat(ran)
	return string(out), err == nil
}

// A script cut short anywhere, inside its last line too, as a dropped download leaves it, runs nothing.
// witness: install.sh | { main "$@"; } → main "$@"
// witness: install.sh | main() { → { true; }; {
func TestInstall_InstallCut_RunsNothing(t *testing.T) {
	script, err := os.ReadFile("../../install.sh")
	if err != nil {
		t.Fatal(err)
	}
	const call = "{ main \"$@\"; }\n"
	whole := strings.TrimSuffix(string(script), call)
	if whole == string(script) {
		t.Fatal("install.sh does not end by calling main")
	}
	parts := []string{whole[:len(whole)/2], whole[:len(whole)*3/4], whole}
	for i := 1; i < strings.Index(call, "}"); i++ {
		parts = append(parts, whole+call[:i])
	}
	bin, home := t.TempDir(), t.TempDir()
	ran := filepath.Join(bin, "ran")
	for _, tool := range []string{"curl", "cp", "mkdir", "uname"} {
		if err := testexec.WriteFile(filepath.Join(bin, tool), []byte("#!/bin/sh\ntouch "+ran+"\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, part := range parts {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		cmd := exec.CommandContext(ctx, "sh")
		cmd.Stdin = strings.NewReader(part)
		cmd.WaitDelay = time.Second
		cmd.Env = append(os.Environ(), "ZCP_INSTALL_ROOT="+t.TempDir(), "PATH="+bin+":/usr/bin:/bin", "HOME="+home)
		out, _ := cmd.CombinedOutput()
		cancel()
		if _, err := os.Stat(ran); err == nil {
			t.Fatalf("the first %d bytes of install.sh ran a command: %s", len(part), out)
		}
	}
}

// witness: install.sh | if [ -e "${root}/var/lib/mate-loader/state.json" ]; then → if false; then
func TestInstall_InstallLoaderBorn_KeepsZcp(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "var", "lib", "mate-loader", "state.json")
	if err := os.MkdirAll(filepath.Dir(state), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(state, []byte(`{"schema":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	out, downloaded := runInstallScript(t, root)
	if downloaded || !strings.Contains(out, "release loader updates zcp") {
		t.Fatalf("downloaded %v, output %q: a loader-born container's zcp must be kept", downloaded, out)
	}
}
