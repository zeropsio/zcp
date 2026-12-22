package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/testexec"
)

// fakeCurl serves the file of $CURL_SRC named by the URL's last segment (exit 22 when it lacks one) and
// records each address asked for in $CURL_ASKED.
const fakeCurl = `#!/bin/sh
out=
while [ $# -gt 0 ]; do
  case $1 in --output) out=$2; shift ;; -*) ;; *) url=$1 ;; esac
  shift
done
name=${url##*/}
echo "$url" >> "$CURL_ASKED"
[ -f "$CURL_SRC/$name" ] || exit 22
cp "$CURL_SRC/$name" "$out"
`

// fakeZstd decodes a file that starts with "ZST:" to the rest of it and fails on any other: the test needs
// no zstd of the machine's.
const fakeZstd = `#!/bin/sh
out=
while [ $# -gt 0 ]; do
  case $1 in -o) out=$2; shift ;; -*) ;; *) in=$1 ;; esac
  shift
done
[ "$(head -c 4 "$in")" = "ZST:" ] || exit 1
tail -c +5 "$in" > "$out"
`

// installFrom runs install.sh with args under root, with the fake curl over src and the fake zstd; it returns
// the installed zcp and the addresses curl was asked for.
func installFrom(t *testing.T, root, src string, args ...string) (string, []string) {
	t.Helper()
	bin, home := t.TempDir(), t.TempDir()
	asked := filepath.Join(bin, "asked")
	if err := testexec.WriteFile(filepath.Join(bin, "curl"), []byte(fakeCurl), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := testexec.WriteFile(filepath.Join(bin, "zstd"), []byte(fakeZstd), 0o755); err != nil {
		t.Fatal(err)
	}
	// a non-root id: as root install.sh writes /usr/local/bin/zcp, the developer's own
	if err := testexec.WriteFile(filepath.Join(bin, "id"), []byte("#!/bin/sh\necho 1000\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "../../install.sh")
	cmd.Args = append(cmd.Args, args...)
	cmd.WaitDelay = time.Second
	cmd.Env = append(os.Environ(), "ZCP_INSTALL_ROOT="+root, "PATH="+bin+":/usr/bin:/bin", "HOME="+home,
		"CURL_SRC="+src, "CURL_ASKED="+asked)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("install.sh: %v: %s", err, out)
	}
	got, err := os.ReadFile(filepath.Join(home, ".local", "bin", "zcp"))
	if err != nil {
		t.Fatal(err)
	}
	urls, _ := os.ReadFile(asked)
	return string(got), strings.Fields(string(urls))
}

// installAsset is the binary install.sh downloads on this machine: darwin's by its arch, else linux amd64.
func installAsset() string {
	const darwin = "darwin"
	switch {
	case runtime.GOOS == darwin && runtime.GOARCH == "arm64":
		return "zcp-darwin-arm64"
	case runtime.GOOS == darwin:
		return "zcp-darwin-amd64"
	}
	return "zcp-linux-amd64"
}

// latestURL is the address of the newest release's binary for this machine.
func latestURL() string {
	return "https://get.zerops.io/zcp/releases/latest/download/" + installAsset()
}

// With zstd at hand the release's .zst is downloaded and decoded; the plain binary is not fetched.
// witness: install.sh | if [ "$got" = 0 ] && command -v zstd >/dev/null 2>&1; then → if false; then
func TestInstall_InstallPacked_DecodedNotPlain(t *testing.T) {
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, installAsset()), []byte("plain zcp"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, installAsset()+".zst"), []byte("ZST:packed zcp"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, asked := installFrom(t, t.TempDir(), src)
	if got != "packed zcp" || strings.Join(asked, ",") != latestURL()+".zst" {
		t.Fatalf("installed %q, asked %v", got, asked)
	}
}

// A .zst that does not decode leaves the plain binary to download.
// witness: install.sh | while [ "$got" = 0 ]; do → while false; do
func TestInstall_InstallPackedFallback_FailsToPlain(t *testing.T) {
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, installAsset()), []byte("plain zcp"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, installAsset()+".zst"), []byte("not zstd"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, asked := installFrom(t, t.TempDir(), src)
	if got != "plain zcp" || strings.Join(asked, ",") != latestURL()+".zst,"+latestURL() {
		t.Fatalf("installed %q, asked %v", got, asked)
	}
}
