package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/zeropsio/zcp/internal/crossing"
	"github.com/zeropsio/zcp/internal/loader"
	"github.com/zeropsio/zcp/internal/mate"
)

// R-ID: review 12-14 (a help request or a line the loader would refuse starts no crossing in an uncrossed Mate container)
// witness: cmd/zcp/update_cross.go | 	case len(a.positional) == 1 && !update.IsRelease(a.positional[0]) && !isFile(a.positional[0]): → 	case false:
func TestCheckLegacyUpdateArgs_BadLine_StartsNothing(t *testing.T) {
	t.Parallel()
	bin := filepath.Join(t.TempDir(), "zcp")
	if err := os.WriteFile(bin, []byte("zcp"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		args []string
		code int
		done bool
	}{
		{[]string{"--help"}, 0, true},
		{[]string{"--bogus"}, 2, true},
		{[]string{"v9.1.0", "v9.2.0"}, 2, true},
		{[]string{"--wait", filepath.Join(t.TempDir(), "absent")}, 2, true},
		{[]string{"--wait", bin}, 0, false},
		{[]string{"v9.1.0"}, 0, false},
		{nil, 0, false},
	} {
		if code, done := checkLegacyUpdateArgs(c.args); code != c.code || done != c.done {
			t.Errorf("%q: code %d done %v, want %d %v", c.args, code, done, c.code, c.done)
		}
	}
}

// R-ID: review 12-14 (conflicting flags fail before the crossing starts, as before the cut)
// witness: cmd/zcp/mate.go | 	if flags["--force"] && flags["--automatic"] { → 	if false {
func TestRunMateUpdate_AutomaticForce_RefusedFirst(t *testing.T) {
	if code := runMateUpdate([]string{"--automatic", "--force"}); code != 2 {
		t.Fatalf("code %d, want 2: the conflict refused before anything starts", code)
	}
}

// R-ID: review 12-14 (a dev Mate tarball, with or without --wait, is a known command line before the crossing)
// witness: cmd/zcp/mate.go | 		args = nil → 		_ = args
func TestRunMateUpdate_DevTarball_NotUnknown(t *testing.T) {
	tgz := filepath.Join(t.TempDir(), "mate.tgz")
	if err := os.WriteFile(tgz, []byte("tgz"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--wait", tgz}, {tgz}} {
		if code := runMateUpdate(args); code == 2 {
			t.Errorf("%q: code 2, the tarball was read as an unknown argument", args)
		}
	}
}

// R-ID: review 12-14 (a Mate turned off and on again keeps only today's Mate versions: a birth, not a Mate stranded on a missing last-good)
// witness: cmd/zcp/init_birth.go | 		mate.UnitFilePath, → 		mate.UnitFilePath, mate.VersionsDir(),
func TestTodayPaths_ReenabledMate_IsUnborn(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := os.MkdirAll(mate.VersionDir("0.16.700"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !crossing.Unborn(loader.Store{Dir: t.TempDir()}, todayPaths()...) {
		t.Fatal("a container that keeps only today's Mate versions is not born again")
	}
}
