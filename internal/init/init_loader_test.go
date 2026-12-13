package init_test

import (
	"os"
	"strings"
	"testing"

	zcpinit "github.com/zeropsio/zcp/internal/init"
	"github.com/zeropsio/zcp/internal/mate"
)

// witness: internal/init/init_mate.go | 	if loaderOwns() { → 	if false {
func TestRun_InitLoader_EnvOnlyNoUnit(t *testing.T) {
	rig := newMateRig(t)
	rig.installBundle(t)
	t.Cleanup(zcpinit.SetLoaderOwns(func() bool { return true }))
	// The mask: today's unit name points at /dev/null.
	if err := os.Symlink(os.DevNull, rig.unitPath); err != nil {
		t.Fatal(err)
	}
	if err := zcpinit.Run(rig.baseDir, containerInfo()); err != nil {
		t.Fatalf("Run(): %v", err)
	}
	if _, err := os.Stat(mate.EnvFilePath()); err != nil {
		t.Errorf("the Mate's environment was not written: %v", err)
	}
	for _, c := range rig.commands {
		if line := strings.Join(c, " "); strings.Contains(line, "zerops@mate") || strings.Contains(line, "zsc unit") {
			t.Errorf("init touched today's server unit: %s", line)
		}
	}
}
