package main

import (
	"os"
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

// witness: cmd/zcp/loader_cmd.go | if len(targets) == 0 { → if len(targets) < 2 {
func TestLoaderMateUpdate_LcmdTargets_OnlyNamed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		args []string
		want map[string]string
	}{
		{[]string{"--zcp", "newest"}, map[string]string{"zcp": ""}},
		{[]string{"--mate", "0.16.701"}, map[string]string{"mate": "0.16.701"}},
		{nil, map[string]string{"mate": "", "zcp": ""}},
	}
	for _, c := range cases {
		req, _, _, err := loaderMateUpdate(c.args)
		if err != nil || !reflect.DeepEqual(req.Targets, c.want) {
			t.Errorf("%v: targets %v err %v, want %v", c.args, req.Targets, err, c.want)
		}
	}
}

// witness: cmd/zcp/loader_cmd.go | case update.IsRelease(a.positional[0]): → case update.IsRelease(a.positional[0]) || isFile(a.positional[0]):
func TestLoaderZCPUpdate_LcmdDevZcp_FileIsDev(t *testing.T) {
	t.Parallel()
	bin := filepath.Join(t.TempDir(), "zcp-9.427.0-dev.3")
	if err := os.WriteFile(bin, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	dev, _, err := loaderZCPUpdate([]string{"--wait", bin})
	if err != nil || dev.Kind != loader.KindDev || dev.Dev["zcp"] != bin {
		t.Fatalf("file: got %+v err %v, want a dev request for %s", dev, err, bin)
	}
	rel, _, err := loaderZCPUpdate([]string{"v9.427.0"})
	if err != nil || rel.Kind != loader.KindUpdate || rel.Targets["zcp"] != "v9.427.0" {
		t.Fatalf("release: got %+v err %v, want an update of zcp to v9.427.0", rel, err)
	}
}

// witness: cmd/zcp/loader_cmd.go | 		s.Phase, s.FailedVersion = mate.PhaseRolledBack, "zcp "+o.Version → 		s.Phase, s.FailedVersion = mate.PhaseRolledBack, o.Version
func TestLoaderUpdaterStatus_LcmdStatus_FromProjection(t *testing.T) {
	t.Parallel()
	committed := map[string]loader.Committed{"mate": {Version: "0.16.700"}, "zcp": {Version: "9.427.0"}}
	failedZCP := []loader.Receipt{{ID: "a", Done: true, Outcomes: map[string]loader.Outcome{"zcp": {State: loader.OutcomeFailed, Version: "9.428.0"}}}}
	cases := []struct {
		name  string
		st    loader.State
		phase string
		extra string
	}{
		{"in flight", loader.State{Committed: committed, Phase: loader.PhaseGo}, mate.PhaseUpdating, ""},
		{"waiting", loader.State{Committed: committed, Phase: loader.PhaseIdle, Waiting: map[string]string{"mate": "drain: a turn is running"}}, mate.PhasePostponed, "drain: a turn is running"},
		{"zcp failed", loader.State{Committed: committed, Phase: loader.PhaseIdle, Receipts: failedZCP}, mate.PhaseRolledBack, "zcp 9.428.0"},
		{"idle", loader.State{Committed: committed, Phase: loader.PhaseIdle}, mate.PhaseIdle, ""},
	}
	for _, c := range cases {
		s := loaderUpdaterStatus(c.st)
		if s == nil || s.Phase != c.phase || s.PostponedWhy+s.FailedVersion != c.extra || s.ZCPVersion != "9.427.0" {
			t.Errorf("%s: got %+v, want phase %s with %q", c.name, s, c.phase, c.extra)
		}
	}
}
