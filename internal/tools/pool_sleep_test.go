package tools

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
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

// witness: internal/tools/preview_sleep.go | u.saw(f.used[pool], usedMark) → u.saw(time.Time{}, usedMark)
// witness: internal/tools/preview_sleep.go | u.saw(f.turn.At, usedTurn) → u.saw(time.Time{}, usedTurn)
// witness: internal/tools/preview_sleep.go | case f.turn.Running: → case false:
// witness: internal/tools/preview_sleep.go | case !f.turns: → case false:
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
		_, verdicts := sweepDecide(at, sweepFacts{pools: pools, used: tc.used, turn: tc.turn, turns: !tc.noTurn,
			requested: tc.requested, processes: tc.processes})
		var sleep []string
		for _, v := range verdicts {
			if v.held == poolSleeps {
				sleep = append(sleep, v.pool)
			}
		}
		if !slices.Equal(sleep, tc.want) {
			t.Errorf("%s: sleeps %v, want %v", tc.name, sleep, tc.want)
		}
	}
}

// witness: internal/tools/preview_sleep.go | pools = append(pools, poolVerdict{pool: pool, held: held}) → _, _ = pool, held
// witness: internal/tools/preview_sleep.go | u.saw(f.used[pool], usedMark) → u.saw(f.used[pool], usedRequest)
// witness: internal/tools/preview_sleep.go | v.held = poolProcessRuns → v.held = poolUsed
func TestPoolSweep_PSWhy_EachRunningPoolsVerdictSaysWhy(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return at.Add(-d) }
	pools := map[string]platform.ServiceStack{"apipool": {ID: "apipool-id", Name: "apipool"}, "mailpool": {ID: "mailpool-id", Name: "mailpool"},
		"searchpool": {ID: "searchpool-id", Name: "searchpool"}, "webpool": {ID: "webpool-id", Name: "webpool"}}
	used := map[string]time.Time{"apipool": ago(20 * time.Minute), "mailpool": ago(2 * time.Hour), "searchpool": ago(2 * time.Hour), "webpool": ago(2 * time.Hour)}
	type why struct {
		held poolHold
		by   useFact
	}
	every := func(w why) map[string]why {
		return map[string]why{"apipool": w, "mailpool": w, "searchpool": w, "webpool": w, "cartpool": {held: poolNoPart}}
	}
	for _, tc := range []struct {
		name      string
		turn      hq.MateTurn
		noTurn    bool
		requested map[string]time.Time
		processes []platform.Process
		want      map[string]why
	}{
		{name: "each pool names what last used it, and a pool no part records is not judged",
			turn: hq.MateTurn{At: ago(3 * time.Hour)}, requested: map[string]time.Time{"webpool": ago(10 * time.Minute)},
			processes: []platform.Process{{ActionName: "stack.build", Status: platform.ProcessStatusRunning, ServiceStacks: []platform.ServiceStackRef{{ID: "mailpool-id"}}}},
			want: map[string]why{"apipool": {poolUsed, usedMark}, "mailpool": {poolProcessRuns, usedMark}, "searchpool": {poolSleeps, usedMark},
				"webpool": {poolUsed, usedRequest}, "cartpool": {held: poolNoPart}}},
		{name: "a turn that changed within the hour is what holds a quiet pool",
			turn: hq.MateTurn{At: ago(30 * time.Minute)},
			want: map[string]why{"apipool": {poolUsed, usedMark}, "mailpool": {poolUsed, usedTurn}, "searchpool": {poolUsed, usedTurn},
				"webpool": {poolUsed, usedTurn}, "cartpool": {held: poolNoPart}}},
		{name: "a running turn holds every pool", turn: hq.MateTurn{Running: true, At: ago(3 * time.Hour)}},
		{name: "a state file without turn holds every pool", noTurn: true},
	} {
		_, verdicts := sweepDecide(at, sweepFacts{pools: pools, used: used, strays: map[string]poolHold{"cartpool": poolNoPart}, turn: tc.turn, turns: !tc.noTurn,
			requested: tc.requested, processes: tc.processes})
		got := map[string]why{}
		for _, v := range verdicts {
			got[v.pool] = why{v.held, v.by}
			if v.held == poolTurnRuns || v.held == poolNoTurn || v.held == poolNoPart {
				got[v.pool] = why{held: v.held}
			}
		}
		want := tc.want
		switch {
		case tc.noTurn:
			want = every(why{held: poolNoTurn})
		case tc.turn.Running:
			want = every(why{held: poolTurnRuns})
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: verdicts %v, want %v", tc.name, got, want)
		}
	}
}

// witness: internal/tools/preview_sleep.go | if _, part := running[svc.Name]; !part && svc.IsLive() && topology.IsPoolType( → if _, part := running[svc.Name]; !part && svc.IsLive() && !topology.IsPoolType(
// witness: internal/tools/preview_sleep.go | if _, part := running[svc.Name]; !part && svc.IsLive() && → if _, part := running[svc.Name]; !part &&
func TestPoolSweep_PSStray_ARunningPoolNoPartRecordsIsReadAsNotAPart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	classic := runsTestPair("shop", "", "shopstage")
	classic.Hostname = "shoppool"
	pool := runsTestPair("api", "apipool", "apistage")
	pool.DevPool.ServiceID = "apipool-id"
	for _, meta := range []*workflow.ServiceMeta{pool, classic} {
		if err := workflow.WriteServiceMeta(dir, meta); err != nil {
			t.Fatal(err)
		}
	}
	service := func(name, typ, status string) platform.ServiceStack {
		return platform.ServiceStack{ID: name + "-id", Name: name, Status: platform.ReadServiceStatus(status), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: typ}}
	}
	services := []platform.ServiceStack{
		service("apipool", "swarm@1", "ACTIVE"), service("shoppool", "swarm@1", "ACTIVE"),
		service("cartpool", "swarm-vm@1", "ACTIVE"), service("spentpool", "swarm@1", "STOPPED"),
		service("cartdev", "go@1.22", "ACTIVE"), service("apistage", "nodejs@24", "ACTIVE"),
	}
	running, _, strays, err := readSweepPools(devGitDeps{stateDir: dir}, services)
	if err != nil {
		t.Fatal(err)
	}
	if parts := slices.Sorted(maps.Keys(running)); !slices.Equal(parts, []string{"apipool"}) || !maps.Equal(strays, map[string]poolHold{"shoppool": poolNoPart, "cartpool": poolNoPart}) {
		t.Errorf("got part pools %v and skipped pools %v, want [apipool] and [shoppool cartpool]", parts, strays)
	}
}

// witness: internal/tools/preview_sleep.go | part.poolID == "" || services[i].ID != part.poolID → part.poolID == ""
// witness: internal/tools/preview_sleep.go | part.poolID == "" || services[i].ID != part.poolID → part.poolID != "" && services[i].ID != part.poolID
// witness: internal/tools/mate_runs.go | part.pool, part.poolID = meta.Hostname, meta.DevPool.ServiceID → part.pool = meta.Hostname
func TestPoolSweep_PSRecreated_AServiceMadeAgainIsNotThePairsPool(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, recorded, typ string
		want                poolHold
	}{
		{"the pool the pair records", "apipool-id", "swarm@1", poolSleeps},
		{"another pool under its name", "earlier-id", "swarm@1", poolNoPart},
		{"a pair that records no ID", "", "swarm@1", poolMissingID},
		{"a worker under the same name", "", "go@1.22", poolMissingID},
	} {
		dir := t.TempDir()
		pair := runsTestPair("api", "apipool", "apistage")
		pair.DevPool.ServiceID = tc.recorded
		if err := workflow.WriteServiceMeta(dir, pair); err != nil {
			t.Fatal(err)
		}
		services := []platform.ServiceStack{{ID: "apipool-id", Name: "apipool", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: tc.typ}}}
		running, used, strays, err := readSweepPools(devGitDeps{stateDir: dir}, services)
		if err != nil {
			t.Fatal(err)
		}
		at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		_, verdicts := sweepDecide(at, sweepFacts{pools: running, used: used, strays: strays, turns: true})
		if len(verdicts) != 1 || verdicts[0].held != tc.want {
			t.Errorf("%s: got verdicts %v, want one with hold %v", tc.name, verdicts, tc.want)
			continue
		}
		if line := verdicts[0].line(); tc.want == poolMissingID && (!strings.Contains(line, "apipool") || !strings.Contains(line, "no pool ID")) {
			t.Errorf("%s: %q should name the service and report the missing pool ID", tc.name, line)
		}
	}
}

// witness: internal/tools/mate_runs.go | run.State, run.Address = sleep, servedAddress(lease.DevServers) → run.State = sleep
// witness: internal/tools/mate_runs.go | run.State, run.Address = sleep, servedAddress(lease.DevServers) → _, run.Address = sleep, servedAddress(lease.DevServers)
// witness: internal/tools/mate_runs.go | sleep[part.pool] = mate.RunUnknown → sleep[part.pool] = mate.RunAsleep
// witness: internal/tools/mate_runs.go | sleep[part.pool] = mate.RunAsleep → sleep[part.pool] = mate.RunRunning
// witness: internal/tools/mate_runs.go | sleep[part.pool] = mate.RunWaking → sleep[part.pool] = mate.RunAsleep
func TestMateRuns_PSRuns_ASleepingPoolsLeasesRunAsleep(t *testing.T) {
	t.Parallel()
	web := runsTestPair("app", "webpool", "webstage")
	served := []topology.DevServerState{{Name: "web", Port: 4003, URL: "https://webpool-a001-4003.prg1.zerops.app", Status: "running"}}
	copies := &mate.CopyStatus{Leases: []mate.LeaseCopyStatus{
		{Alias: "webpool-3", Pool: "webpool", Branch: "feature/cart", State: mate.CopyParked, DevServers: &served},
	}}
	pool := func(status string) platform.ServiceStack {
		svc := runsTestService("webpool", 4003, "v-pool")
		svc.Status = platform.ReadServiceStatus(status)
		return svc
	}
	start := platform.Process{ID: "start", ActionName: "stack.start", Status: platform.ProcessStatusRunning,
		ServiceStacks: []platform.ServiceStackRef{{ID: "webpool-id"}}}
	for _, tc := range []struct {
		name string
		read mateRunsRead
		want string
	}{
		{"a stopped pool", mateRunsRead{services: []platform.ServiceStack{pool("STOPPED")}},
			`[{"slot":"dev","repo":"app","part":"webstage","setup":"app","host":"webpool-3","branch":"feature/cart","commit":null,"address":"https://webpool-a001-4003.prg1.zerops.app","state":"asleep","serviceId":"webpool-id","listeners":[{"server":"web","port":4003,"state":"asleep"}]}]`},
		{"a pool a start runs on", mateRunsRead{services: []platform.ServiceStack{pool("STOPPED")}, processes: []platform.Process{start}},
			`[{"slot":"dev","repo":"app","part":"webstage","setup":"app","host":"webpool-3","branch":"feature/cart","commit":null,"address":"https://webpool-a001-4003.prg1.zerops.app","state":"waking","serviceId":"webpool-id","listeners":[{"server":"web","port":4003,"state":"waking"}]}]`},
		{"a pool on its way down", mateRunsRead{services: []platform.ServiceStack{pool("STOPPING")}},
			`[{"slot":"dev","repo":"app","part":"webstage","setup":"app","host":"webpool-3","branch":"feature/cart","commit":null,"address":"https://webpool-a001-4003.prg1.zerops.app","state":"unknown","serviceId":"webpool-id","listeners":[{"server":"web","port":4003,"state":"unknown"}]}]`},
		{"a running pool", mateRunsRead{services: []platform.ServiceStack{pool("ACTIVE")}},
			`[{"slot":"dev","repo":"app","part":"webstage","setup":"app","host":"webpool-3","branch":"feature/cart","commit":null,"state":"asleep","serviceId":"webpool-id","listeners":[{"server":"web","port":4003,"state":"asleep"}]}]`},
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

// witness: internal/tools/preview_sleep.go | facts.changes = nil → facts.building = nil
func TestPoolSweep_PSIndependent_OnlyTheMissingEvidenceHoldsSleep(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	rt := linkedTestRuntime(t, "")
	if err := os.WriteFile(rt.HQ.StatePath, []byte(`{"wake":[],"turn":{"running":false,"at":"2026-12-10T10:00:00Z"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	named := hqIdentity(rt).State.Named()
	services := make([]platform.ServiceStack, 0, 3)
	services = append(services, runsTestService("apic15", 3000, "v1"))
	for _, repo := range []string{"api", "mail"} {
		pair := runsTestPair(repo, repo+"pool", repo+"stage")
		pair.DevPool.ServiceID = pair.Hostname + "-id"
		if err := workflow.WriteServiceMeta(dir, pair); err != nil {
			t.Fatal(err)
		}
		services = append(services, runsTestService(pair.Hostname, 3000, "v1"))
	}
	if err := os.MkdirAll(filepath.Join(dir, "pools"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("mailpool.used", filepath.Join(dir, "pools", "mailpool.used")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, failed string
		judge        bool
	}{
		{"HQ unavailable", "", true},
		{"preview identification", "GetServiceEnv", true},
		{"services", "ListServicesDirect", false},
		{"processes", "GetProjectProcessesDirect", false},
		{"access log", "log read", false},
	} {
		client := platform.NewMock().WithServices(services).WithProject(&platform.Project{SubdomainHost: runsTestSubdomainHost}).
			WithServiceEnv("apic15-id", []platform.ServiceEnvVar{{Key: topology.PreviewMarkKey, Content: runsTestMark("apistage", topology.PreviewChanged).Encode()}}).
			WithLogAccess(&platform.LogAccess{})
		logs := platform.NewMockLogFetcher()
		if tc.failed == "log read" {
			logs.WithError(errors.New("log unavailable"))
		} else if tc.failed != "" {
			client.WithError(tc.failed, errors.New("unavailable"))
		}
		facts, lines, ok := readSweep(t.Context(), devGitDeps{stateDir: dir, rt: rt, client: client, logFetcher: logs}, at, named)
		if ok != tc.judge || len(lines) == 0 {
			t.Errorf("%s gave a sweep decision %t and %d reports", tc.name, ok, len(lines))
			continue
		}
		if ok {
			stop, pools := sweepDecide(at, facts)
			if len(stop) != 0 || len(pools) != 2 || pools[0].pool != "apipool" || pools[0].held != poolSleeps || pools[1].held != poolUnreadMark {
				t.Errorf("%s stops previews %v with pool verdicts %v, want only apipool asleep", tc.name, stop, pools)
			}
		}
	}
}
