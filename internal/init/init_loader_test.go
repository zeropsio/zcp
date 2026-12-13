package init_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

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

// inboxKinds lists the kinds of the requests in dir's inbox.
func inboxKinds(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "inbox", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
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
	dir := crossedStore(t, nil)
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
	if kinds := inboxKinds(t, dir); len(kinds) != 0 {
		t.Errorf("requests %v for a Mate already on", kinds)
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

// witness: internal/init/init_mate.go | 	if err == nil && (st.Enabled == nil || *st.Enabled) == enabled { → 	if err == nil && st.Schema > 0 {
func TestRun_InitLoaderOn_OnRequestOnlyWhenOff(t *testing.T) {
	rig := newMateRig(t)
	rig.installBundle(t)
	off := false
	dir := crossedStore(t, &off)
	if err := zcpinit.Run(rig.baseDir, containerInfo()); err != nil {
		t.Fatalf("Run(): %v", err)
	}
	if kinds := inboxKinds(t, dir); len(kinds) != 1 || kinds[0] != "on" {
		t.Fatalf("requests %v, want one on for a Mate the loader holds off", kinds)
	}
}

// witness: internal/init/init.go | 		reconcile := func(_ string, rt runtime.Info) error { return reconcileMateAs(rt, owned) } → 		reconcile := func(_ string, rt runtime.Info) error { return reconcileMateAs(rt, loaderOwns()) }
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
