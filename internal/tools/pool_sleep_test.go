package tools

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// witness: internal/tools/pool_wake.go | return turn.Running && (previous == nil || !previous.Running || !previous.At.Equal(turn.At)) → return turn.Running && (previous == nil || !previous.Running)
// witness: internal/tools/pool_wake.go | return turn.Running && (previous == nil || !previous.Running || !previous.At.Equal(turn.At)) → return previous == nil || !previous.Running || !previous.At.Equal(turn.At)
// witness: internal/tools/pool_wake.go | return turn.Running && (previous == nil || !previous.Running || !previous.At.Equal(turn.At)) → return turn.Running && (!previous.Running || !previous.At.Equal(turn.At))
func TestPoolWake_PSTurn_ATurnStartingWakesThePools(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	idle, running := hq.MateTurn{At: at}, hq.MateTurn{Running: true, At: at}
	again := hq.MateTurn{Running: true, At: at.Add(time.Minute)}
	for _, tc := range []struct {
		name     string
		previous *hq.MateTurn
		turn     hq.MateTurn
		want     bool
	}{
		{"a turn starts", &idle, running, true},
		{"a turn runs at the first read", nil, running, true},
		{"a turn ended and another started between two reads", &running, again, true},
		{"the same turn still runs", &running, running, false},
		{"the turn ended", &running, idle, false},
		{"no turn at the first read", nil, idle, false},
	} {
		if got := turnStarted(tc.previous, tc.turn); got != tc.want {
			t.Errorf("%s: started = %t, want %t", tc.name, got, tc.want)
		}
	}
}

// witness: internal/tools/preview_sleep.go | f.used[pool], f.turn.At) { → time.Time{}, f.turn.At) {
// witness: internal/tools/preview_sleep.go | f.used[pool], f.turn.At) { → f.used[pool], time.Time{}) {
// witness: internal/tools/preview_sleep.go | f.turn.Running, f.used[pool] → false, f.used[pool]
// witness: internal/tools/preview_sleep.go | if f.turns { → if true {
func TestPoolSweep_PSHeld_APoolUnusedForAnHourSleeps(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return at.Add(-d) }
	woke := ago(5 * time.Minute).Format(time.RFC3339Nano)
	pools := map[string]platform.ServiceStack{"apipool": {ID: "apipool-id", Name: "apipool"}, "webpool": {ID: "webpool-id", Name: "webpool"}}
	quiet := map[string]time.Time{"apipool": ago(2 * time.Hour), "webpool": ago(time.Hour)}
	for _, tc := range []struct {
		name      string
		used      map[string]time.Time
		turn      hq.MateTurn
		noTurn    bool
		requested map[string]time.Time
		processes []platform.Process
		want      []string
	}{
		{name: "pools whose last use and turn are an hour before sleep, whatever zcp kept",
			used: quiet, turn: hq.MateTurn{At: ago(time.Hour)}, want: []string{"apipool", "webpool"}},
		{name: "a use within the hour keeps that pool alone",
			used: map[string]time.Time{"apipool": ago(2 * time.Hour), "webpool": ago(30 * time.Minute)}, turn: hq.MateTurn{At: ago(3 * time.Hour)}, want: []string{"apipool"}},
		{name: "a turn that ended within the hour keeps every pool",
			used: quiet, turn: hq.MateTurn{At: ago(30 * time.Minute)}},
		{name: "a running turn keeps every pool, however long ago it started",
			used: quiet, turn: hq.MateTurn{Running: true, At: ago(3 * time.Hour)}},
		{name: "a pool just woken keeps up: its start ended within the hour",
			used: quiet, turn: hq.MateTurn{At: ago(3 * time.Hour)}, want: []string{"apipool"},
			processes: []platform.Process{{ActionName: "stack.start", Status: platform.ProcessStatusFinished, Finished: &woke, ServiceStacks: []platform.ServiceStackRef{{ID: "webpool-id"}}}}},
		{name: "a line naming a pool within the hour keeps it",
			used: quiet, turn: hq.MateTurn{At: ago(3 * time.Hour)}, requested: map[string]time.Time{"apipool": ago(time.Minute)}, want: []string{"webpool"}},
		{name: "a state file without turn sleeps no pool",
			used: quiet, noTurn: true},
	} {
		_, sleep := sweepDecide(at, sweepFacts{pools: pools, used: tc.used, turn: tc.turn, turns: !tc.noTurn,
			requested: tc.requested, processes: tc.processes})
		if !slices.Equal(sleep, tc.want) {
			t.Errorf("%s: sleeps %v, want %v", tc.name, sleep, tc.want)
		}
	}
}

// witness: internal/tools/mate_runs.go | run.State, run.Address = sleep, servedAddress(lease.DevServers) → run.State = sleep
// witness: internal/tools/mate_runs.go | run.State, run.Address = sleep, servedAddress(lease.DevServers) → run.Address, _ = servedAddress(lease.DevServers), sleep
// witness: internal/tools/mate_runs.go | sleep[part.pool] = mate.RunAsleep → sleep[part.pool] = mate.RunRunning
// witness: internal/tools/mate_runs.go | sleep[part.pool] = mate.RunWaking → sleep[part.pool] = mate.RunAsleep
func TestMateRuns_PSRuns_ASleepingPoolsLeasesRunAsleep(t *testing.T) {
	t.Parallel()
	web := runsTestPair("app", "webpool", "webstage")
	served := []topology.DevServerState{{Name: "web", Port: 4003, URL: "https://webpool-1df2-4003.prg1.zerops.app", Status: "running"}}
	copies := &mate.CopyStatus{Leases: []mate.LeaseCopyStatus{
		{Alias: "webpool-3", Pool: "webpool", Branch: "feature/cart", State: mate.CopyParked, DevServers: &served},
	}}
	pool := func(status string) platform.ServiceStack {
		svc := runsTestService("webpool", 4003, "v-pool")
		svc.Status = status
		return svc
	}
	start := platform.Process{ID: "start", ActionName: "stack.start", Status: platform.ProcessStatusRunning,
		ServiceStacks: []platform.ServiceStackRef{{ID: "webpool-id"}}}
	for _, tc := range []struct {
		name string
		read mateRunsRead
		want string
	}{
		{"a stopped pool", mateRunsRead{services: []platform.ServiceStack{pool(platform.ServiceStatusStopped)}},
			`[{"slot":"dev","repo":"app","part":"webstage","host":"webpool-3","branch":"feature/cart","commit":null,"address":"https://webpool-1df2-4003.prg1.zerops.app","state":"asleep"}]`},
		{"a pool a start runs on", mateRunsRead{services: []platform.ServiceStack{pool(platform.ServiceStatusStopped)}, processes: []platform.Process{start}},
			`[{"slot":"dev","repo":"app","part":"webstage","host":"webpool-3","branch":"feature/cart","commit":null,"address":"https://webpool-1df2-4003.prg1.zerops.app","state":"waking"}]`},
		{"a running pool", mateRunsRead{services: []platform.ServiceStack{pool(platform.ServiceStatusActive)}},
			`[{"slot":"dev","repo":"app","part":"webstage","host":"webpool-3","branch":"feature/cart","commit":null,"state":"asleep"}]`},
	} {
		tc.read.metas, tc.read.copies = []*workflow.ServiceMeta{web}, copies
		tc.read.failed, tc.read.unread = map[string]bool{}, map[string]bool{}
		got := mateRunsOf(tc.read, nil)
		if !reflect.DeepEqual(runsJSON(t, got), runsJSON(t, json.RawMessage(tc.want))) {
			raw, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			t.Errorf("%s: runs = %s\nwant %s", tc.name, raw, tc.want)
		}
	}
}
