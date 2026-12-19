// Tests for: PrefoldRelease, the staged version's fold of the Mate's records before its restart.
//
// NOT parallel — every path here is derived from HOME (see runtime.HomeDir).
package mate_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/testexec"
)

// fakePrefoldBin lays down a staged version whose entry point runs script.
func fakePrefoldBin(t *testing.T, version, script string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake entry point is a shell script")
	}
	bin := filepath.Join(mate.VersionDir(version), "node_modules", ".bin", mate.BinName)
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(bin), err)
	}
	if err := testexec.WriteFile(bin, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatalf("write bin: %v", err)
	}
}

// TestPrefoldRelease_PREFOLDRUN_NiceBaseDirHeapCapped: the staged bundle runs `prefold --base-dir
// <BaseDir>` at nice 19 with its heap capped, and its last line is the report.
// witness: internal/mate/mate.go | exec.CommandContext(ctx, "nice", "-n", "19", bin, "prefold", "--base-dir", BaseDir()) → exec.CommandContext(ctx, bin, "prefold", "--base-dir", BaseDir())
func TestPrefoldRelease_PREFOLDRUN_NiceBaseDirHeapCapped(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	fakePrefoldBin(t, "0.16.600", `echo "a log line"
echo "nice=$(ps -o ni= -p $$ | tr -d ' ') args=$* node=$NODE_OPTIONS"
`)

	report, err := mate.PrefoldRelease(context.Background(), "0.16.600")

	want := "nice=19 args=prefold --base-dir " + mate.BaseDir() + " node=--max-old-space-size=256"
	if err != nil || report != want {
		t.Fatalf("PrefoldRelease() = %q, %v; want %q", report, err, want)
	}
}

// TestPrefoldRelease_PREFOLDFAIL_ErrorNamesVersionAndLastLine: a bundle whose prefold fails (an
// older one has no such command) is an error naming the version and what it said last.
// witness: internal/mate/mate.go | 		return "", fmt.Errorf("prefold %s: %w: %s", version, err, last) → 		return last, nil
func TestPrefoldRelease_PREFOLDFAIL_ErrorNamesVersionAndLastLine(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	fakePrefoldBin(t, "0.16.500", "echo 'Unknown subcommand: prefold' >&2; exit 1\n")

	report, err := mate.PrefoldRelease(context.Background(), "0.16.500")

	if err == nil || !strings.Contains(err.Error(), "prefold 0.16.500") || !strings.Contains(err.Error(), "Unknown subcommand: prefold") || report != "" {
		t.Fatalf("PrefoldRelease() = %q, %v; want an error naming 0.16.500 and the command's last line", report, err)
	}
}
