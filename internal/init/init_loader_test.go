package init_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	zcpinit "github.com/zeropsio/zcp/internal/init"
	"github.com/zeropsio/zcp/internal/mate"
)

// crossedStore is a release loader's directory whose state.json carries enabled (nil: absent).
func crossedStore(t *testing.T, enabled *bool) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "inbox"), 0o755); err != nil {
		t.Fatal(err)
	}
	st := map[string]any{"schema": 1, "phase": "idle"}
	if enabled != nil {
		st["enabled"] = *enabled
	}
	body, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "state.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(zcpinit.SetLoaderStore(dir))
	return dir
}

// inboxKinds lists the kinds of the requests in dir's inbox in the order the loader takes them: by mtime.
func inboxKinds(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "inbox", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	arrived := func(f string) time.Time {
		fi, err := os.Stat(f)
		if err != nil {
			t.Fatal(err)
		}
		return fi.ModTime()
	}
	slices.SortFunc(files, func(a, b string) int { return arrived(a).Compare(arrived(b)) })
	kinds := make([]string, 0, len(files))
	for _, f := range files {
		var r struct {
			Kind string `json:"kind"`
		}
		body, err := os.ReadFile(f)
		if err != nil || json.Unmarshal(body, &r) != nil {
			t.Fatalf("request %s: %v", f, err)
		}
		kinds = append(kinds, r.Kind)
	}
	return kinds
}

// witness: internal/init/init_mate.go | 	if loaderOwned { → 	if false {
func TestRun_InitLoader_EnvOnlyNoUnit(t *testing.T) {
	rig := newMateRig(t)
	rig.installBundle(t)
	crossedStore(t, nil)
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

// witness: internal/init/init_mate.go | 			return loaderSwitch(false) → 			return nil
func TestRun_InitLoaderOff_OffRequest(t *testing.T) {
	rig := newMateRig(t)
	rig.installBundle(t)
	dir := crossedStore(t, nil)
	info := containerInfo()
	info.MateEnabled = false
	if err := zcpinit.Run(rig.baseDir, info); err != nil {
		t.Fatalf("Run(): %v", err)
	}
	if kinds := inboxKinds(t, dir); len(kinds) != 1 || kinds[0] != "off" {
		t.Fatalf("requests %v, want one off: ZCP_MATE_ENABLED=false must stop a crossed container's Mate", kinds)
	}
}

// witness: internal/init/init_mate.go | 		return loaderSwitch(true) → 		return nil
func TestRun_InitLoaderOn_TheLastInitDecides(t *testing.T) {
	// The loader is inside a run, so state.json does not change between the inits.
	for _, tt := range []struct {
		name    string
		enabled bool
		inits   []bool
		want    []string
	}{
		{"on again while the off waits", true, []bool{false, true}, []string{"off", "on"}},
		{"off again while the on waits", false, []bool{true, false}, []string{"on", "off"}},
		{"on for a Mate held off", false, []bool{true}, []string{"on"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rig := newMateRig(t)
			rig.installBundle(t)
			dir := crossedStore(t, &tt.enabled)
			for _, enabled := range tt.inits {
				info := containerInfo()
				info.MateEnabled = enabled
				if err := zcpinit.Run(rig.baseDir, info); err != nil {
					t.Fatalf("Run(): %v", err)
				}
			}
			if kinds := inboxKinds(t, dir); !slices.Equal(kinds, tt.want) {
				t.Fatalf("requests %v, want %v", kinds, tt.want)
			}
		})
	}
}

// witness: internal/init/init.go | 		reconcile := func(_ string, rt runtime.Info) error { return reconcileMateAs(rt, owned, o.loaderBorn) } → 		reconcile := func(_ string, rt runtime.Info) error { return reconcileMateAs(rt, loaderOwns(), o.loaderBorn) }
func TestRun_InitLoaderBorn_NoTodayUnitNoRequest(t *testing.T) {
	rig := newMateRig(t)
	dir := t.TempDir() // the loader just installed: its first run has not written state.json yet
	if err := os.MkdirAll(filepath.Join(dir, "inbox"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(zcpinit.SetLoaderStore(dir))
	if err := zcpinit.Run(rig.baseDir, containerInfo(), zcpinit.WithLoaderBorn()); err != nil {
		t.Fatalf("Run(): %v", err)
	}
	if _, err := os.Stat(mate.EnvFilePath()); err != nil {
		t.Errorf("the Mate's environment was not written: %v", err)
	}
	for _, c := range rig.commands {
		if line := strings.Join(c, " "); strings.Contains(line, "zerops@mate") || strings.Contains(line, "zsc unit") {
			t.Errorf("init on a loader-born container touched today's server unit: %s", line)
		}
	}
	if kinds := inboxKinds(t, dir); len(kinds) != 0 {
		t.Errorf("requests %v: a loader just installed is on from its first run", kinds)
	}
}

// witness: internal/init/init_mate.go | 		if loaderBorn { → 		if false {
func TestRun_InitLoaderBornRan_NoRequest(t *testing.T) {
	rig := newMateRig(t)
	dir := crossedStore(t, nil)
	if err := zcpinit.Run(rig.baseDir, containerInfo(), zcpinit.WithLoaderBorn()); err != nil {
		t.Fatalf("Run(): %v", err)
	}
	if kinds := inboxKinds(t, dir); len(kinds) != 0 {
		t.Errorf("requests %v: a loader just installed is on from its first run", kinds)
	}
}

// R-ID: review 12-13 (a failed birth repeats at the next start)
// witness: internal/init/init.go | rt.InContainer && !o.loaderBirthFailed && (rt.MateEnabled → rt.InContainer && (rt.MateEnabled
func TestRun_InitLoaderBirthFailed_NoTodayUnit(t *testing.T) {
	rig := newMateRig(t)
	rig.installBundle(t)
	t.Cleanup(zcpinit.SetLoaderStore(t.TempDir()))
	if err := zcpinit.Run(rig.baseDir, containerInfo(), zcpinit.WithLoaderBirthFailed()); err != nil {
		t.Fatalf("Run(): %v", err)
	}
	for _, c := range rig.commands {
		if line := strings.Join(c, " "); strings.Contains(line, "zerops@mate") || strings.Contains(line, "zsc unit") {
			t.Errorf("init after a failed birth made today's server unit, so the next start cannot birth: %s", line)
		}
	}
}
