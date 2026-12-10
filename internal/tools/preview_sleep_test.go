package tools

import (
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
)

// witness: internal/tools/preview_sleep.go | return !held && at.Sub(since) >= sleepAfter → return !held && at.Sub(since) > sleepAfter
// witness: internal/tools/preview_sleep.go | since = later(since, f.requested[svc.Name]) → since = later(since, f.requested[""])
// witness: internal/tools/preview_sleep.go | since = later(since, activity[svc.ID].ended) → since = later(since, time.Time{})
// witness: internal/tools/preview_sleep.go | held = held || activity[svc.ID].running → held = held || false
// witness: internal/tools/preview_sleep.go | since := f.cut → since := time.Time{}
// witness: internal/tools/preview_sleep.go | if sleeps(services, f.building[change]) { → if sleeps(services, false) {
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

// witness: internal/tools/preview_sleep.go | if i < 0 || !allDigits(label[i+1:]) { → if true {
// witness: internal/tools/preview_sleep.go | return host, ok && host != "" && !strings.ContainsFunc → return host, host != "" && !strings.ContainsFunc
// witness: internal/tools/preview_sleep.go | return host, ok && host != "" && !strings.ContainsFunc(host, func(r rune) bool { return (r < 'a' || r > 'z') && (r < '0' || r > '9') }) → return host, ok && host != ""
// witness: internal/tools/preview_sleep.go | sub, _, _ := strings.Cut(subdomainHost, ".") → sub := subdomainHost
func TestPreviewSweep_MRRequested_AQuotedHostNamesItsPreview(t *testing.T) {
	t.Parallel()
	lines := []string{
		`10.0.0.1 - - [10/Dec/2026:10:00:00 +0000] "GET /cart HTTP/1.1" 200 512 "-" "Mozilla/5.0" "apic15-1df2-3000.prg1.zerops.app" 0.012`,
		`10.0.0.2 - - [10/Dec/2026:10:00:01 +0000] "GET / HTTP/1.1" 200 64 "-" "curl/8.5.0" "webc15-1df2.prg1.zerops.app" 0.003`,
		`10.0.0.3 - - [10/Dec/2026:10:00:02 +0000] "GET /a.js HTTP/1.1" 200 64 "https://dbc15-1df2-5432.prg1.zerops.app/page" "Mozilla/5.0" "shop.example.com" 0.002`,
		`10.0.0.4 - - [10/Dec/2026:10:00:03 +0000] "GET / HTTP/1.1" 502 150 "-" "Mozilla/5.0" "apic16-9ab3-3000.prg1.zerops.app" 0.001`,
		`10.0.0.5 - - [10/Dec/2026:10:00:04 +0000] "GET / HTTP/1.1" 200 64 "-" "Mozilla/5.0" "apic17-1df2-web.prg1.zerops.app" 0.001`,
		`10.0.0.6 - - [10/Dec/2026:10:00:05 +0000] "GET / HTTP/1.1" 200 64 "-" "Mozilla/5.0" "app-8080.example.org" 0.001`,
	}
	for _, subdomainHost := range []string{"1df2", "1df2.prg1.zerops.app"} {
		got := slices.Sorted(maps.Keys(previewRequestedHosts(lines, subdomainHost)))
		if want := []string{"apic15", "webc15"}; !slices.Equal(got, want) {
			t.Errorf("subdomain host %q: requested %v, want %v: a quoted host of this project's subdomain host, with or without a port, never a referer's or another project's", subdomainHost, got, want)
		}
	}
}

// witness: internal/tools/preview_sleep.go | return now.Truncate(sweepEvery).Add(sweepEvery) → return now.Truncate(sweepEvery)
// witness: internal/tools/preview_sleep.go | return now.Truncate(sweepEvery).Add(sweepEvery) → return now.Round(sweepEvery).Add(sweepEvery)
// witness: internal/tools/preview_sleep.go | return now.Truncate(sweepEvery).Add(sweepEvery) → return now.Truncate(time.Hour).Add(sweepEvery)
func TestPreviewSweep_MRSweepAt_TheSweepRunsOnTheHalfHours(t *testing.T) {
	t.Parallel()
	day := func(h, m, s int) time.Time { return time.Date(2026, 12, 10, h, m, s, 0, time.UTC) }
	prague := time.FixedZone("CET", 3600)
	for _, tc := range []struct {
		name string
		now  time.Time
		want time.Time
	}{
		{"a start early in an hour sweeps at its :30", day(16, 2, 13), day(16, 30, 0)},
		{"a start late in a half hour sweeps at the next hour", day(16, 56, 40), day(17, 0, 0)},
		{"a start in the second half hour sweeps at the next hour", day(19, 42, 0), day(20, 0, 0)},
		{"a start on a half hour sweeps at the next, never at its start", day(20, 30, 0), day(21, 0, 0)},
		{"a start before midnight sweeps at the next day's first hour", day(23, 45, 0), time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)},
		{"a clock in another zone sweeps on UTC's half hours", time.Date(2026, 12, 10, 21, 4, 0, 0, prague), day(20, 30, 0)},
	} {
		if got := nextSweepAt(tc.now); !got.Equal(tc.want) {
			t.Errorf("%s: next sweep at %s, want %s", tc.name, got.UTC().Format(time.RFC3339), tc.want.UTC().Format(time.RFC3339))
		}
	}
}
