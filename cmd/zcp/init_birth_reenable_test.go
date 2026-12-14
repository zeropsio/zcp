package main

import (
	"os"
	"testing"

	"github.com/zeropsio/zcp/internal/crossing"
	"github.com/zeropsio/zcp/internal/loader"
	"github.com/zeropsio/zcp/internal/mate"
)

// R-ID: review 12-14 (a Mate turned off and on again keeps only today's Mate versions: a birth, not a Mate stranded on a missing last-good)
// witness: cmd/zcp/init_birth.go | 		mate.UnitFilePath, → 		mate.UnitFilePath, mate.VersionsDir(),
func TestTodayPaths_LcrossReenable_IsUnborn(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := os.MkdirAll(mate.VersionDir("0.16.700"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !crossing.Unborn(loader.Store{Dir: t.TempDir()}, todayPaths()...) {
		t.Fatal("a container that keeps only today's Mate versions is not born again")
	}
}
