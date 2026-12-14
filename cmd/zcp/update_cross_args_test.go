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
// witness: cmd/zcp/update_cross.go | 	case len(a.positional) == 1 && !update.IsRelease(a.positional[0]) && !hasMagic(a.positional[0], "\x7fELF"): → 	case false:
func TestCheckLegacyUpdateArgs_BadLine_StartsNothing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bin, readme := filepath.Join(dir, "zcp"), filepath.Join(dir, "README.md")
	if err := os.WriteFile(bin, []byte("\x7fELF\x02\x01"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(readme, []byte("# readme"), 0o644); err != nil {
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
		{[]string{readme}, 2, true},
		{[]string{"v9.1.0"}, 0, false},
		{nil, 0, false},
	} {
		if code, done := checkLegacyUpdateArgs(c.args); code != c.code || done != c.done {
			t.Errorf("%q: code %d done %v, want %d %v", c.args, code, done, c.code, c.done)
		}
	}
}

// R-ID: review 12-14 (a request id the loader's inbox refuses fails before the crossing starts)
// witness: cmd/zcp/update_cross.go | 	case a.values["--request"] != "" && strings.ContainsAny(a.values["--request"], "/."): → 	case false:
func TestCheckLegacyUpdateArgs_BadRequestID_StartsNothing(t *testing.T) {
	t.Parallel()
	if code, done := checkLegacyUpdateArgs([]string{"--request", "bad.id"}); code != 2 || !done {
		t.Fatalf("code %d done %v, want 2 true", code, done)
	}
	if code, done := checkLegacyUpdateArgs([]string{"--request", "r-1"}); code != 0 || done {
		t.Fatalf("code %d done %v for a valid id, want 0 false", code, done)
	}
}

// R-ID: review 12-14 (zcp mate fuse --help prints its usage and starts nothing)
// witness: cmd/zcp/update_cross.go | 	if fuseHelp := slices.ContainsFunc(args, isHelpArg); fuseHelp { → 	if fuseHelp := false; fuseHelp {
func TestRunMateFuse_Help_StartsNothing(t *testing.T) {
	was := loaderCrossed
	loaderCrossed = func() bool { return true }
	t.Cleanup(func() { loaderCrossed = was })
	if code := runMateFuse([]string{"--help"}); code != 0 {
		t.Fatalf("code %d, want 0 from the usage alone", code)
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
	dir := t.TempDir()
	tgz, readme := filepath.Join(dir, "mate.tgz"), filepath.Join(dir, "README.md")
	if err := os.WriteFile(tgz, []byte("\x1f\x8b\x08"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(readme, []byte("# readme"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--wait", tgz}, {tgz}} {
		if code := runMateUpdate(args); code == 2 {
			t.Errorf("%q: code 2, the tarball was read as an unknown argument", args)
		}
	}
	if code := runMateUpdate([]string{readme}); code != 2 {
		t.Errorf("README.md: code %d, want 2: a file that is no tarball is no command line", code)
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
