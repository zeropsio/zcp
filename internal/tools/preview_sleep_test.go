package tools

import (
	"maps"
	"reflect"
	"slices"
	"testing"
	"time"
)

// witness: internal/tools/preview_sleep.go | if count >= previewSleepAfter { → if count > previewSleepAfter {
// witness: internal/tools/preview_sleep.go | return requested[host] || !slices.Contains(before.live, host) → return !slices.Contains(before.live, host)
// witness: internal/tools/preview_sleep.go | return requested[host] || !slices.Contains(before.live, host) → return requested[host]
// witness: internal/tools/preview_sleep.go | quiet := readOK && !busy[change] && → quiet := readOK &&
// witness: internal/tools/preview_sleep.go | quiet := readOK && !busy[change] && → quiet := !busy[change] &&
func TestPreviewSweep_MRSleep_AChangeUnusedForAnHourSleeps(t *testing.T) {
	t.Parallel()
	c15, c16 := previewChange{repo: "api", number: 15}, previewChange{repo: "api", number: 16}
	const half = 30 * time.Minute
	for _, tc := range []struct {
		name      string
		previous  map[previewChange]previewQuiet
		live      map[previewChange][]string
		requested []string
		busy      []previewChange
		readOK    bool
		want      map[previewChange]previewQuiet
		stop      []previewChange
	}{
		{name: "a second quiet half hour stops it, a request to another change's preview starts that one's count again",
			previous: map[previewChange]previewQuiet{c15: {live: []string{"apic15", "webc15"}, quiet: half}, c16: {live: []string{"apic16"}, quiet: half}},
			live:     map[previewChange][]string{c15: {"apic15", "webc15"}, c16: {"apic16"}}, requested: []string{"apic16"}, readOK: true,
			want: map[previewChange]previewQuiet{c16: {live: []string{"apic16"}}}, stop: []previewChange{c15}},
		{name: "a first quiet half hour counts",
			previous: map[previewChange]previewQuiet{c15: {live: []string{"apic15"}}},
			live:     map[previewChange][]string{c15: {"apic15"}}, readOK: true,
			want: map[previewChange]previewQuiet{c15: {live: []string{"apic15"}, quiet: half}}},
		{name: "a request to any of its previews starts its count again",
			previous: map[previewChange]previewQuiet{c15: {live: []string{"apic15", "webc15"}, quiet: half}},
			live:     map[previewChange][]string{c15: {"apic15", "webc15"}}, requested: []string{"webc15"}, readOK: true,
			want: map[previewChange]previewQuiet{c15: {live: []string{"apic15", "webc15"}}}},
		{name: "a build of it keeps it",
			previous: map[previewChange]previewQuiet{c15: {live: []string{"apic15"}, quiet: half}},
			live:     map[previewChange][]string{c15: {"apic15"}}, busy: []previewChange{c15}, readOK: true,
			want: map[previewChange]previewQuiet{c15: {live: []string{"apic15"}}}},
		{name: "one that did not run at the previous sweep starts at nothing",
			live: map[previewChange][]string{c15: {"apic15"}}, readOK: true,
			want: map[previewChange]previewQuiet{c15: {live: []string{"apic15"}}}},
		{name: "a preview that did not run at the previous sweep starts its change's count again",
			previous: map[previewChange]previewQuiet{c15: {live: []string{"apic15"}, quiet: half}},
			live:     map[previewChange][]string{c15: {"apic15", "webc15"}}, readOK: true,
			want: map[previewChange]previewQuiet{c15: {live: []string{"apic15", "webc15"}}}},
		{name: "a failed or truncated read stops nothing and starts every count again",
			previous: map[previewChange]previewQuiet{c15: {live: []string{"apic15"}, quiet: half}},
			live:     map[previewChange][]string{c15: {"apic15"}}, readOK: false,
			want: map[previewChange]previewQuiet{c15: {live: []string{"apic15"}}}},
		{name: "one that does not run keeps no count",
			previous: map[previewChange]previewQuiet{c15: {live: []string{"apic15"}, quiet: half}},
			readOK:   true, want: map[previewChange]previewQuiet{}},
	} {
		requested := map[string]bool{}
		for _, host := range tc.requested {
			requested[host] = true
		}
		busy := map[previewChange]bool{}
		for _, change := range tc.busy {
			busy[change] = true
		}
		next, stop := previewSleepDecide(tc.previous, half, tc.live, requested, busy, tc.readOK)
		if !reflect.DeepEqual(next, tc.want) || !slices.Equal(stop, tc.stop) {
			t.Errorf("%s: counts %v and stops %v, want %v and %v", tc.name, next, stop, tc.want, tc.stop)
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
