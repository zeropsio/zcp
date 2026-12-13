package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runInstallScript runs the repository's install.sh under root, with a curl that only records it ran.
func runInstallScript(t *testing.T, root string) (string, bool) {
	t.Helper()
	bin := t.TempDir()
	ran := filepath.Join(bin, "curl-ran")
	fake := "#!/bin/sh\ntouch " + ran + "\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "curl"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "sh", "../../install.sh")
	cmd.Env = append(os.Environ(), "ZCP_INSTALL_ROOT="+root, "PATH="+bin+":/usr/bin:/bin", "HOME="+t.TempDir())
	out, _ := cmd.CombinedOutput()
	_, err := os.Stat(ran)
	return string(out), err == nil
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
	if downloaded || !strings.Contains(out, "release loader owns") {
		t.Fatalf("downloaded %v, output %q: a loader-born container's zcp must be kept", downloaded, out)
	}
}
