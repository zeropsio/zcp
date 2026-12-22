package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/testexec"
)

// hostRoot is a container's root whose Zerops host keeps a zcp, and a release's plain binary for the fake curl.
func hostRoot(t *testing.T) (root, src string) {
	t.Helper()
	root, src = t.TempDir(), t.TempDir()
	host := filepath.Join(root, "opt", "zerops", "bin", "zcp")
	if err := os.MkdirAll(filepath.Dir(host), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := testexec.WriteFile(host, []byte("host zcp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, installAsset()), []byte("plain zcp"), 0o644); err != nil {
		t.Fatal(err)
	}
	return root, src
}

// The host's zcp is copied and nothing is downloaded.
// witness: install.sh | cp "$host" "$tmp_path" && got=1 → :
func TestInstall_InstallHost_CopiedNotDownloaded(t *testing.T) {
	root, src := hostRoot(t)
	got, asked := installFrom(t, root, src)
	if got != "host zcp" || len(asked) != 0 {
		t.Fatalf("installed %q, asked %v", got, asked)
	}
}

// A named version is downloaded, never the host's.
// witness: install.sh | if [ $# -eq 0 ] && [ -x "$host" ]; then → if [ -x "$host" ]; then
func TestInstall_InstallHostNamed_Downloaded(t *testing.T) {
	root, src := hostRoot(t)
	got, asked := installFrom(t, root, src, "v0.1.0")
	named := "https://get.zerops.io/zcp/releases/download/v0.1.0/" + installAsset()
	if got != "plain zcp" || strings.Join(asked, ",") != named+".zst,"+named {
		t.Fatalf("installed %q, asked %v", got, asked)
	}
}
