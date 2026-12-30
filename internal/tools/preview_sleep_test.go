package tools

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
)

type sweepBuildClient struct {
	*platform.Mock
	afterHQ func()
	mu      sync.Mutex
	stopped []string
}

func (c *sweepBuildClient) GetProjectProcessesDirect(ctx context.Context, project string) ([]platform.Process, error) {
	c.afterHQ()
	return c.Mock.GetProjectProcessesDirect(ctx, project)
}

func (c *sweepBuildClient) StopService(_ context.Context, id string) (*platform.Process, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopped = append(c.stopped, id)
	return nil, nil //nolint:nilnil // the platform names no process to wait for
}

// witness: internal/tools/preview_pass.go | return held[r.number] → return held[r.number + 1]
func TestPreviewSweep_MRSweepHold_ABuildTakesItsPreviewsAfterTheSweepReadsHQ(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir, file := t.TempDir(), mateStateTestFile(t)
		file.name(`"wake":[]`)
		rt := runtime.Info{ProjectID: "project", HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: "project",
			Key: "test-key", StatePath: file.path, HTTP: hqtest.StateHQ(hqtest.DraftState("code"), nil)}}
		mock := platform.NewMock().WithProject(&platform.Project{ID: "project", SubdomainHost: "a001"}).WithLogAccess(&platform.LogAccess{})
		services := make([]platform.ServiceStack, 0, 2)
		for _, number := range []int{7, 8} {
			svc := runsTestService(fmt.Sprintf("apic%d", number), 3000, "v1")
			svc.ProjectID = rt.ProjectID
			services = append(services, svc)
			mark := topology.PreviewMark{Number: number, Part: "apistage", Role: topology.PreviewChanged, App: "app"}
			mock.WithServiceEnv(svc.ID, []platform.ServiceEnvVar{{Key: topology.PreviewMarkKey, Content: mark.Encode()}})
		}
		client := &sweepBuildClient{Mock: mock.WithServices(services), afterHQ: func() {
			release, err := ops.HoldPreview(dir, 7, "build-1", time.Now().Add(previewBuildHold))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(release)
		}}
		d := devGitDeps{client: client, logFetcher: platform.NewMockLogFetcher(), stateDir: dir, rt: rt}
		if lines := sleepSweep(t.Context(), d, time.Now(), file.named(), func() {}); len(lines) != 0 {
			t.Fatal(lines)
		}
		slices.Sort(client.stopped)
		if !slices.Equal(client.stopped, []string{"apic8-id"}) {
			t.Fatalf("sweep stopped %v, want only [apic8-id]", client.stopped)
		}
	})
}

// witness: internal/tools/preview_sleep.go | !f.building[change] && at.Sub(u.at) >= sleepAfter { → !f.building[change] && at.Sub(u.at) > sleepAfter {
// witness: internal/tools/preview_sleep.go | u.saw(f.requested[svc.Name], usedRequest) → u.saw(f.requested[""], usedRequest)
// witness: internal/tools/preview_sleep.go | u.saw(activity[svc.ID].ended, usedProcess) → u.saw(time.Time{}, usedProcess)
// witness: internal/tools/preview_sleep.go | u.running = u.running || activity[svc.ID].running → u.running = u.running || false
// witness: internal/tools/preview_sleep.go | u.saw(f.cut, usedLogCut) → u.saw(time.Time{}, usedLogCut)
// witness: internal/tools/preview_sleep.go | if !u.running && !f.building[change] && → if !u.running && !false &&
// witness: internal/tools/preview_sleep.go | if f.wake { → if true {
func TestPreviewSweep_MRSleep_AChangeUnusedForAnHourSleeps(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return at.Add(-d) }
	stamp := func(d time.Duration) *string { s := ago(d).Format(time.RFC3339Nano); return &s }
	c15, c16 := previewChange(15), previewChange(16)
	changes := map[previewChange][]platform.ServiceStack{
		c15: {{ID: "apic15-id", Name: "apic15"}, {ID: "webc15-id", Name: "webc15"}},
		c16: {{ID: "apic16-id", Name: "apic16"}},
	}
	quietSince := map[string]time.Time{"apic15": ago(time.Hour), "webc15": ago(2 * time.Hour), "apic16": ago(3 * time.Hour)}
	on := func(id string) []platform.ServiceStackRef { return []platform.ServiceStackRef{{ID: id}} }
	for _, tc := range []struct {
		name      string
		requested map[string]time.Time
		processes []platform.Process
		building  []previewChange
		cut       time.Time
		noWake    bool
		stop      []previewChange
	}{
		{name: "the last line to any of a change's previews an hour before stops it, whatever zcp kept",
			requested: quietSince, stop: []previewChange{c15, c16}},
		{name: "a line to any of its previews within the hour keeps that change alone",
			requested: map[string]time.Time{"apic15": ago(2 * time.Hour), "webc15": ago(59 * time.Minute)}, stop: []previewChange{c16}},
		{name: "a process that ended on any of its previews within the hour keeps it: a wake's start, a build's deploy",
			requested: quietSince, stop: []previewChange{c16},
			processes: []platform.Process{{ActionName: "stack.start", Status: platform.ProcessStatusFinished, Finished: stamp(10 * time.Minute), ServiceStacks: on("webc15-id")},
				{ActionName: "stack.build", Status: platform.ProcessStatusFinished, Finished: stamp(90 * time.Minute), ServiceStacks: on("apic16-id")}}},
		{name: "a process running on any of its previews keeps it",
			requested: quietSince, stop: []previewChange{c15},
			processes: []platform.Process{{ActionName: "stack.build", Status: platform.ProcessStatusRunning, ServiceStacks: on("apic16-id")}}},
		{name: "a build of it queued or building keeps it",
			requested: quietSince, building: []previewChange{c15}, stop: []previewChange{c16}},
		{name: "a log read cut at its most lines within the hour keeps every change it may not have reached",
			cut: ago(20 * time.Minute)},
		{name: "nothing within the hour stops each change",
			stop: []previewChange{c15, c16}},
		{name: "a state file without wake stops none",
			noWake: true},
	} {
		building := map[previewChange]bool{}
		for _, change := range tc.building {
			building[change] = true
		}
		stop, _ := sweepDecide(at, sweepFacts{wake: !tc.noWake, changes: changes, building: building,
			requested: tc.requested, cut: tc.cut, processes: tc.processes})
		if !slices.Equal(stop, tc.stop) {
			t.Errorf("%s: stops %v, want %v", tc.name, stop, tc.stop)
		}
	}
}

// witness: internal/tools/preview_sleep.go | func sweepAsksBuilds(f sweepFacts) bool { return f.wake && len(f.changes) > 0 } → func sweepAsksBuilds(f sweepFacts) bool { return true }
// witness: internal/tools/preview_sleep.go | func sweepAsksBuilds(f sweepFacts) bool { return f.wake && len(f.changes) > 0 } → func sweepAsksBuilds(f sweepFacts) bool { return f.wake }
// witness: internal/tools/preview_sleep.go | func sweepAsksBuilds(f sweepFacts) bool { return f.wake && len(f.changes) > 0 } → func sweepAsksBuilds(f sweepFacts) bool { return len(f.changes) > 0 }
func TestPreviewSweep_MRSweepRead_ASweepWithNothingToStopAsksHQNothing(t *testing.T) {
	t.Parallel()
	running := map[previewChange][]platform.ServiceStack{previewChange(15): {{ID: "apic15-id", Name: "apic15"}}}
	for _, tc := range []struct {
		name  string
		facts sweepFacts
		asks  bool
	}{
		{"a running preview of a Mate that relays wakes", sweepFacts{wake: true, changes: running}, true},
		{"no running preview", sweepFacts{wake: true, changes: map[previewChange][]platform.ServiceStack{}}, false},
		{"a state file without wake", sweepFacts{changes: running}, false},
	} {
		if asks := sweepAsksBuilds(tc.facts); asks != tc.asks {
			t.Errorf("%s: asks HQ %t, want %t", tc.name, asks, tc.asks)
		}
	}
}

// witness: internal/tools/preview_sleep.go | if i < 0 || !allDigits(label[i+1:]) { → if true {
// witness: internal/tools/preview_sleep.go | return host, ok && host != "" && !strings.ContainsFunc → return host, host != "" && !strings.ContainsFunc
// witness: internal/tools/preview_sleep.go | return host, ok && host != "" && !strings.ContainsFunc(host, func(r rune) bool { return (r < 'a' || r > 'z') && (r < '0' || r > '9') }) → return host, ok && host != ""
// witness: internal/tools/preview_sleep.go | sub, _, _ := strings.Cut(subdomainHost, ".") → sub := subdomainHost
func TestPreviewSweep_MRRequested_AQuotedHostNamesItsPreview(t *testing.T) {
	t.Parallel()
	lines := []string{
		`10.0.0.1 - - [10/Dec/2026:10:00:00 +0000] "GET /cart HTTP/1.1" 200 512 "-" "Mozilla/5.0" "apic15-a001-3000.prg1.zerops.app" 0.012`,
		`10.0.0.2 - - [10/Dec/2026:10:00:01 +0000] "GET / HTTP/1.1" 200 64 "-" "curl/8.5.0" "webc15-a001.prg1.zerops.app" 0.003`,
		`10.0.0.3 - - [10/Dec/2026:10:00:02 +0000] "GET /a.js HTTP/1.1" 200 64 "https://dbc15-a001-5432.prg1.zerops.app/page" "Mozilla/5.0" "shop.example.com" 0.002`,
		`10.0.0.4 - - [10/Dec/2026:10:00:03 +0000] "GET / HTTP/1.1" 502 150 "-" "Mozilla/5.0" "apic16-a014-3000.prg1.zerops.app" 0.001`,
		`10.0.0.5 - - [10/Dec/2026:10:00:04 +0000] "GET / HTTP/1.1" 200 64 "-" "Mozilla/5.0" "apic17-a001-web.prg1.zerops.app" 0.001`,
		`10.0.0.6 - - [10/Dec/2026:10:00:05 +0000] "GET / HTTP/1.1" 200 64 "-" "Mozilla/5.0" "app-8080.example.org" 0.001`,
	}
	for _, subdomainHost := range []string{"a001", "a001.prg1.zerops.app"} {
		got := slices.Sorted(maps.Keys(previewRequestedHosts(lines, subdomainHost)))
		if want := []string{"apic15", "webc15"}; !slices.Equal(got, want) {
			t.Errorf("subdomain host %q: requested %v, want %v: a quoted host of this project's subdomain host, with or without a port, never a referer's or another project's", subdomainHost, got, want)
		}
	}
}

// witness: internal/tools/preview_sleep.go | next := now.Truncate(sweepEvery).Add(sweepEvery) → next := now.Truncate(sweepEvery)
// witness: internal/tools/preview_sleep.go | next := now.Truncate(sweepEvery).Add(sweepEvery) → next := now.Round(sweepEvery).Add(sweepEvery)
// witness: internal/tools/preview_sleep.go | next := now.Truncate(sweepEvery).Add(sweepEvery) → next := now.Truncate(time.Hour).Add(sweepEvery)
// witness: internal/tools/preview_sleep.go | for next.Before(started.Add(sweepAfterStart)) { → for next.Before(started) {
// witness: internal/tools/preview_sleep.go | for next.Before(started.Add(sweepAfterStart)) { → for !next.After(started.Add(sweepAfterStart)) {
func TestPreviewSweep_MRSweepAt_TheSweepRunsOnTheHalfHours(t *testing.T) {
	t.Parallel()
	day := func(h, m, s int) time.Time { return time.Date(2026, 12, 10, h, m, s, 0, time.UTC) }
	prague := time.FixedZone("CET", 3600)
	for _, tc := range []struct {
		name    string
		now     time.Time
		started time.Time
		want    time.Time
	}{
		{"a start early in an hour sweeps at its :30", day(16, 2, 13), day(16, 2, 13), day(16, 30, 0)},
		{"a start in the second half hour sweeps at the next hour", day(19, 42, 0), day(19, 42, 0), day(20, 0, 0)},
		{"a start ten seconds before a half hour skips it, past the boot's lease mounts", day(21, 59, 50), day(21, 59, 50), day(22, 30, 0)},
		{"a start five minutes before a half hour sweeps at it", day(16, 25, 0), day(16, 25, 0), day(16, 30, 0)},
		{"a start just under five minutes before a half hour skips it", day(16, 25, 1), day(16, 25, 1), day(17, 0, 0)},
		{"a start on a half hour sweeps at the next, never at its start", day(20, 30, 0), day(20, 30, 0), day(21, 0, 0)},
		{"a start before midnight sweeps at the next day's first hour", day(23, 45, 0), day(23, 45, 0), time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)},
		{"after its first sweep it sweeps at the next half hour", day(22, 30, 0), day(21, 59, 50), day(23, 0, 0)},
		{"a clock in another zone sweeps on UTC's half hours", time.Date(2026, 12, 10, 21, 4, 0, 0, prague), day(20, 4, 0), day(20, 30, 0)},
	} {
		if got := nextSweepAt(tc.now, tc.started); !got.Equal(tc.want) {
			t.Errorf("%s: next sweep at %s, want %s", tc.name, got.UTC().Format(time.RFC3339), tc.want.UTC().Format(time.RFC3339))
		}
	}
}

// witness: internal/tools/preview_sleep.go | if i == 0 && len(entries) >= platform.LogLimitMax { → if i == 0 {
// witness: internal/tools/preview_sleep.go | if i == 0 && len(entries) >= platform.LogLimitMax { → if i >= 0 && len(entries) >= platform.LogLimitMax {
// witness: internal/tools/preview_sleep.go | requested[host] = at → requested[host] = cut
// witness: internal/tools/preview_sleep.go | return err == nil && status < 500 && → return err == nil && status < 600 &&
// witness: internal/tools/preview_sleep.go | return err == nil && status < 500 && → return err == nil && status < 300 &&
// witness: internal/tools/preview_sleep.go | agent := strings.ToLower(quoted[5]) → agent := quoted[5]
// witness: internal/tools/preview_sleep.go | agent := strings.ToLower(quoted[5]) → agent := strings.ToLower(quoted[3])
func TestPreviewSweep_MRLastRequest_EachPreviewsNewestLine(t *testing.T) {
	t.Parallel()
	first := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)
	const browser = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	line := func(at time.Time, host string, status int, agent string) platform.LogEntry {
		return platform.LogEntry{Timestamp: at.Format(time.RFC3339Nano),
			Message: fmt.Sprintf(`http 10.0.0.1 - 10.0.0.2 - [10/Dec/2026:11:00:00 +0000] "GET / HTTP/1.1" %d 64 "https://webc15-a001.prg1.zerops.app/" "%s" "%s.prg1.zerops.app" "-" 0.001`, status, agent, host)}
	}
	whole := []platform.LogEntry{
		line(first, "apic15-a001-3000", 200, browser),
		line(first.Add(10*time.Minute), "webc15-a001", 200, browser),
		line(first.Add(25*time.Minute+500*time.Millisecond), "apic15-a001-3000", 304, browser),
		line(first.Add(30*time.Minute), "webc15-a001", 502, browser),
		line(first.Add(40*time.Minute), "apic15-a001-3000", 200, "meta-webindexer/1.1 (+https://developers.facebook.com/docs/sharing/webmasters/crawler)"),
		line(first.Add(45*time.Minute), "webc15-a001", 200, "Mozilla/5.0 (compatible; Yahoo! Slurp)"),
	}
	cut := make([]platform.LogEntry, 0, platform.LogLimitMax)
	for i := range platform.LogLimitMax {
		cut = append(cut, line(first.Add(time.Duration(i)*time.Second), "webc15-a001", 200, browser))
	}
	for _, tc := range []struct {
		name      string
		entries   []platform.LogEntry
		requested map[string]time.Time
		cut       time.Time
	}{
		{"a whole read gives each preview its newest line served to someone, never a 502 or a crawler's, and no cut", whole,
			map[string]time.Time{"apic15": first.Add(25*time.Minute + 500*time.Millisecond), "webc15": first.Add(10 * time.Minute)}, time.Time{}},
		{"a read of its most lines gives its oldest line as the cut", cut,
			map[string]time.Time{"webc15": first.Add((platform.LogLimitMax - 1) * time.Second)}, first},
	} {
		requested, at := previewRequestedAt(tc.entries, "a001.prg1.zerops.app")
		if !maps.EqualFunc(requested, tc.requested, time.Time.Equal) || !at.Equal(tc.cut) {
			t.Errorf("%s: requested %v and cut %v, want %v and %v", tc.name, requested, at, tc.requested, tc.cut)
		}
	}
}

// witness: internal/tools/preview_sleep.go | running := ops.IsProcessLive(process.Status) → running := process.Status == platform.ProcessStatusRunning
// witness: internal/tools/preview_sleep.go | serviceActivity{running: a.running || running, → serviceActivity{running: running,
// witness: internal/tools/preview_sleep.go | ended: later(a.ended, ended)} → ended: ended}
func TestPreviewSweep_MRActivity_AServicesNewestProcess(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	stamp := func(d time.Duration) *string { s := at.Add(-d).Format(time.RFC3339Nano); return &s }
	on := func(ids ...string) []platform.ServiceStackRef {
		refs := make([]platform.ServiceStackRef, 0, len(ids))
		for _, id := range ids {
			refs = append(refs, platform.ServiceStackRef{ID: id})
		}
		return refs
	}
	processes := []platform.Process{
		{ActionName: "stack.build", Status: platform.ProcessStatusPending, ServiceStacks: on("apic15-id")},
		{ActionName: "stack.build", Status: platform.ProcessStatusRunning, ServiceStacks: on("webc15-id")},
		{ActionName: "stack.start", Status: platform.ProcessStatusFinished, Finished: stamp(5 * time.Minute), ServiceStacks: on("webpool-id")},
		{ActionName: "stack.start", Status: platform.ProcessStatusFinished, Finished: stamp(20 * time.Minute), ServiceStacks: on("webc15-id", "apic15-id")},
		{ActionName: "stack.stop", Status: platform.ProcessStatusFinished, Finished: stamp(3 * time.Hour), ServiceStacks: on("webpool-id")},
		{ActionName: "stack.build", Status: platform.ProcessStatusFailed, Finished: stamp(4 * time.Hour), ServiceStacks: on("webc15-id")},
	}
	want := map[string]serviceActivity{
		"apic15-id":  {running: true, ended: at.Add(-20 * time.Minute)},
		"webc15-id":  {running: true, ended: at.Add(-20 * time.Minute)},
		"webpool-id": {ended: at.Add(-5 * time.Minute)},
	}
	got := serviceActivities(processes)
	if !maps.EqualFunc(got, want, func(a, b serviceActivity) bool { return a.running == b.running && a.ended.Equal(b.ended) }) {
		t.Errorf("activities %v, want %v: busy while any process on it is not settled, last active when its newest finished one ended", got, want)
	}
}
