package tools

import (
	"encoding/json"
	"maps"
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

// witness: internal/tools/preview_sleep.go | if !turn.Running && turn.At.Before(from) { → if turn.At.Before(from) {
// witness: internal/tools/preview_sleep.go | if !turn.Running && turn.At.Before(from) { → if !turn.Running {
// witness: internal/tools/preview_sleep.go | return busy → return nil
func TestPoolSweep_PSHeld_ATurnInTheWindowHoldsEveryPool(t *testing.T) {
	t.Parallel()
	from := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	pools := map[string][]string{"apipool": {"apipool"}, "webpool": {"webpool"}}
	busy := map[string]bool{"webpool": true}
	for _, tc := range []struct {
		name string
		turn hq.MateTurn
		want []string
	}{
		{"a turn runs", hq.MateTurn{Running: true, At: from.Add(-3 * time.Hour)}, []string{"apipool", "webpool"}},
		{"a turn ended in the window", hq.MateTurn{At: from.Add(10 * time.Minute)}, []string{"apipool", "webpool"}},
		{"the last turn ended before the window", hq.MateTurn{At: from.Add(-time.Minute)}, []string{"webpool"}},
	} {
		held := poolsHeld(pools, busy, tc.turn, from)
		got := slices.Sorted(maps.Keys(maps.Collect(func(yield func(string, bool) bool) {
			for pool, on := range held {
				if on && !yield(pool, on) {
					return
				}
			}
		})))
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: held %v, want %v", tc.name, got, tc.want)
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
