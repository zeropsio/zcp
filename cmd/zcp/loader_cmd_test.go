package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/zeropsio/zcp/internal/loader"
	"github.com/zeropsio/zcp/internal/mate"
)

// witness: cmd/zcp/loader_cmd.go | a.values["--request"] → a.values["--id"]
func TestLoaderMateUpdate_LcmdRequestId_CallersID(t *testing.T) {
	t.Parallel()
	req, _, _, err := loaderMateUpdate([]string{"--json", "--request", "7f3c-browser"})
	if err != nil {
		t.Fatal(err)
	}
	if req.ID != "7f3c-browser" || req.Kind != loader.KindUpdate {
		t.Fatalf("got %+v, want update 7f3c-browser", req)
	}
}

// witness: cmd/zcp/loader_cmd.go | return loader.Request{}, a, true, nil → return loader.Request{}, a, false, nil
func TestLoaderMateUpdate_LcmdAutomatic_WakeOnly(t *testing.T) {
	t.Parallel()
	req, _, wakeOnly, err := loaderMateUpdate([]string{"--automatic", "--json"})
	if err != nil || !wakeOnly || req.ID != "" {
		t.Fatalf("got %+v wakeOnly=%v err=%v, want a wake and no request", req, wakeOnly, err)
	}
}

// witness: cmd/zcp/loader_cmd.go | 		targets[component] = newestOr(v) → 		targets[component+"s"] = newestOr(v)
func TestLoaderMateUpdate_LcmdTargets_OnlyNamed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		args []string
		want map[string]string
	}{
		{[]string{"--targets", "zcp=newest"}, map[string]string{"zcp": ""}},
		{[]string{"--targets", "mate=v0.16.701"}, map[string]string{"mate": "0.16.701"}},
		{[]string{"--targets", "mate,zcp=9.430.0"}, map[string]string{"mate": "", "zcp": "9.430.0"}},
		{nil, map[string]string{"mate": "", "zcp": ""}},
	}
	for _, c := range cases {
		req, _, _, err := loaderMateUpdate(c.args)
		if err != nil || !reflect.DeepEqual(req.Targets, c.want) {
			t.Errorf("%v: targets %v err %v, want %v", c.args, req.Targets, err, c.want)
		}
	}
}

// witness: cmd/zcp/loader_cmd.go | []string{"--request", "--targets"}) → []string{"--request", "--mate", "--zcp"})
func TestLoaderMateUpdate_LcmdArgv_WhatZ3Sends(t *testing.T) {
	t.Parallel()
	req, a, _, err := loaderMateUpdate([]string{"--request", "7f3c-browser", "--targets", "mate,zcp", "--json"})
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"id":"7f3c-browser","kind":"update","targets":{"mate":"","zcp":""}}`
	if string(body) != want || !a.flags["--json"] {
		t.Fatalf("request %s (json %v), want %s", body, a.flags["--json"], want)
	}
}

// writeDevZCP is a dev zcp binary: a script that answers version as zcp does.
func writeDevZCP(t *testing.T, version string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "zcp-dev")
	script := "#!/bin/sh\necho 'zcp " + version + " (abc123, today)'\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// witness: cmd/zcp/loader_cmd.go | 	return loader.BareVersion(fields[1]), nil → 	return loader.BareVersion(fields[0]), nil
func TestLoaderZCPUpdate_LcmdDevZcp_FileIsDev(t *testing.T) {
	t.Parallel()
	bin := writeDevZCP(t, "v9.427.0-dev.3")
	dev, _, err := loaderZCPUpdate([]string{"--wait", bin})
	want := map[string]loader.Artifact{"zcp": {Path: bin, Version: "9.427.0-dev.3"}}
	if err != nil || dev.Kind != loader.KindDev || !reflect.DeepEqual(dev.Artifacts, want) {
		t.Fatalf("file: got %+v err %v, want a dev request with artifacts %v", dev, err, want)
	}
	rel, _, err := loaderZCPUpdate([]string{"v9.427.0"})
	if err != nil || rel.Kind != loader.KindUpdate || rel.Targets["zcp"] != "9.427.0" {
		t.Fatalf("release: got %+v err %v, want an update of zcp to the bare 9.427.0", rel, err)
	}
}

// witness: cmd/zcp/loader_cmd.go | 	return pkg.Version, nil → 	return "x" + pkg.Version, nil
func TestLoaderMateUpdate_LcmdDevMate_TarballVersion(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "package"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "package", "package.json"), []byte(`{"name":"zerops-mate","version":"0.16.702-dev.1"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	tgz := filepath.Join(dir, "mate.tgz")
	if out, err := exec.CommandContext(t.Context(), "tar", "-czf", tgz, "-C", dir, "package").CombinedOutput(); err != nil {
		t.Fatalf("tar: %v %s", err, out)
	}
	req, _, _, err := loaderMateUpdate([]string{tgz})
	want := map[string]loader.Artifact{"mate": {Path: tgz, Version: "0.16.702-dev.1"}}
	if err != nil || req.Kind != loader.KindDev || !reflect.DeepEqual(req.Artifacts, want) {
		t.Fatalf("got %+v err %v, want a dev request with artifacts %v", req, err, want)
	}
}

// witness: cmd/zcp/loader_cmd.go | 	up := err == nil && st.Serving != nil && *st.Serving != "" → 	up := err == nil && st.Committed[loader.ComponentMate].Version != "" && st.Phase != loader.PhaseStarting
func TestLoaderStage_LcmdStage_UpFromLoader(t *testing.T) {
	t.Parallel()
	committed := map[string]loader.Committed{"mate": {Version: "0.99.5"}}
	v := "0.99.5"
	serving := loader.State{Phase: loader.PhaseIdle, Committed: committed, Serving: &v}
	if s, _ := loaderStage(true, serving, nil, "not-linked", "stopped"); s == mate.StageInstalling {
		t.Errorf("a serving Mate behind the drained server's \"stopped\" reads %s", s)
	}
	if s, _ := loaderStage(true, serving, nil, "linked", ""); s != mate.StageMate {
		t.Errorf("linked: got %s, want mate", s)
	}
	held := loader.State{Phase: loader.PhaseIdle, Committed: committed}
	if s, _ := loaderStage(true, held, nil, "linked", ""); s == mate.StageMate {
		t.Errorf("committed but serving null (hold-local, a crash): got %s, want not up", s)
	}
}

// witness: cmd/zcp/loader_cmd.go | 	return committed, false → 	return "", false
func TestLoaderMateStatus_LcmdLatest_FromAvailable(t *testing.T) {
	t.Parallel()
	committed := map[string]loader.Committed{"mate": {Version: "0.99.5"}, "zcp": {Version: "9.901.0"}}
	idle := loaderMateStatus(mateStatusResult{}, loader.State{Phase: loader.PhaseIdle, Committed: committed}, nil)
	if idle.Latest != "0.99.5" || idle.UpdateAvailable || idle.ZCP.Latest != "9.901.0" || idle.ZCP.Behind {
		t.Errorf("nothing offered: got latest %q available %v, zcp %+v; want the committed pair, nothing available", idle.Latest, idle.UpdateAvailable, idle.ZCP)
	}
	offered := loaderMateStatus(mateStatusResult{}, loader.State{Phase: loader.PhaseIdle, Committed: committed, Available: map[string]string{"mate": "0.99.6", "zcp": "9.901.0"}}, nil)
	if offered.Latest != "0.99.6" || !offered.UpdateAvailable || offered.ZCP.Behind {
		t.Errorf("mate offered: got latest %q available %v, zcp %+v; want 0.99.6 available, zcp current", offered.Latest, offered.UpdateAvailable, offered.ZCP)
	}
}

// witness: cmd/zcp/mate.go | return loaderMateUpdateRun(args, usage) → return loaderMateUpdateRun(nil, usage)
// In a crossed container `zcp mate update [--wait] <tarball>` hands the loader its whole line, so the
// tarball becomes a dev request, never an update of the newest (loader-rows, env-5 row 5).
func TestRunMateUpdate_LcmdCrossedTarball_ReachesLoader(t *testing.T) {
	tgz := filepath.Join(t.TempDir(), "mate.tgz")
	if err := os.WriteFile(tgz, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	crossed, run := loaderCrossed, loaderMateUpdateRun
	t.Cleanup(func() { loaderCrossed, loaderMateUpdateRun = crossed, run })
	var got []string
	loaderCrossed = func() bool { return true }
	loaderMateUpdateRun = func(args []string, _ string) int { got = args; return 0 }
	for _, line := range [][]string{{tgz}, {"--wait", tgz}} {
		got = nil
		if code := runMateUpdate(line); code != 0 || !reflect.DeepEqual(got, line) {
			t.Errorf("runMateUpdate(%q): code %d, the loader got %q", line, code, got)
		}
	}
}

// R-ID: review 12-14 (Astra 4: an operator's --force reaches the drain)
// witness: cmd/zcp/loader_cmd.go | 	req.Force = a.flags["--force"] → 	req.Force = false
func TestLoaderMateUpdate_LcmdForce_Carried(t *testing.T) {
	t.Parallel()
	req, _, _, err := loaderMateUpdate([]string{"--force", "--json"})
	if err != nil || !req.Force || req.Kind != loader.KindUpdate {
		t.Fatalf("got %+v err %v, want a forced update", req, err)
	}
	if _, _, _, err := loaderMateUpdate([]string{"--automatic", "--force"}); err == nil {
		t.Fatal("--automatic --force accepted: the loader's own run decides")
	}
}
