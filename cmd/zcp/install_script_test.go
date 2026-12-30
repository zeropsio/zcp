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

// Only a system a release has a binary for gets one; any other keeps the zcp it has.
//
// witness: install.sh | "Linux x86_64") target="linux-amd64" ;; → "Linux "*) target="linux-amd64" ;;
func TestInstall_InstallArch_OnlyWhatAReleaseHas(t *testing.T) {
	for system, want := range map[string]string{
		"Linux x86_64":         "zcp-linux-amd64",
		"Darwin x86_64":        "zcp-darwin-amd64",
		"Darwin arm64":         "zcp-darwin-arm64",
		"Linux aarch64":        "",
		"Linux armv7l":         "",
		"Linux i386":           "",
		"Linux i686":           "",
		"FreeBSD amd64":        "",
		"MINGW64_NT-10 x86_64": "",
	} {
		t.Run(system, func(t *testing.T) {
			bin, home := t.TempDir(), t.TempDir()
			asked := filepath.Join(bin, "asked")
			for tool, script := range map[string]string{
				"uname": "#!/bin/sh\necho '" + system + "'\n",
				"id":    "#!/bin/sh\necho 1000\n",
				"zstd":  "#!/bin/sh\nexit 1\n",
				"curl":  fakeCurl,
			} {
				if err := testexec.WriteFile(filepath.Join(bin, tool), []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			installed := filepath.Join(home, ".local", "bin", "zcp")
			if err := os.MkdirAll(filepath.Dir(installed), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(installed, []byte("old zcp"), 0o644); err != nil {
				t.Fatal(err)
			}
			src := t.TempDir()
			for _, asset := range []string{"zcp-linux-amd64", "zcp-darwin-amd64", "zcp-darwin-arm64"} {
				if err := os.WriteFile(filepath.Join(src, asset), []byte(asset), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "sh", "../../install.sh")
			cmd.WaitDelay = time.Second
			cmd.Env = append(os.Environ(), "ZCP_INSTALL_ROOT="+t.TempDir(), "PATH="+bin+":/usr/bin:/bin", "HOME="+home,
				"CURL_SRC="+src, "CURL_ASKED="+asked)
			out, err := cmd.CombinedOutput()
			got, readErr := os.ReadFile(installed)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if want != "" {
				if err != nil || string(got) != want {
					t.Fatalf("installed %q, %v, want %q: %s", got, err, want, out)
				}
				return
			}
			if _, statErr := os.Stat(asked); err == nil || statErr == nil || string(got) != "old zcp" || !strings.Contains(string(out), "no binary for "+system) {
				t.Fatalf("installed %q, exit %v, want the old zcp kept and %q named: %s", got, err, system, out)
			}
		})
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
