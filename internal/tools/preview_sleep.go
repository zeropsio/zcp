package tools

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
)

// A change's previews sleep when nobody used them for an hour, found by a
// sweep every 30 minutes: the one clock docs/spec-mate.md §0 rule 4 admits
// (§2.8e Sleep and wake).
const (
	previewSweepEvery = 30 * time.Minute
	previewSleepAfter = time.Hour
)

// previewAccessTag tags the lines of the project's L7 balancer access log.
const previewAccessTag = "zl7nginx_access"

// previewChange is a change by its repository and number, as a preview's
// mark names it.
type previewChange struct {
	repo   string
	number int
}

// previewQuiet is what the sweep keeps of a change that ran at its previous
// sweep: the hostnames of its preview services that ran, and how long it has
// been quiet through the windows since its count started.
type previewQuiet struct {
	live  []string
	quiet time.Duration
}

// previewSleepDecide is one sweep's verdict. A change runs while any of its
// preview services runs (live, its running hostnames); it is quiet through
// the window when each of them also ran at the previous sweep (previous), no
// line requested any of them, and no build holds it (busy). A quiet change
// adds the window to its count and is stopped once the count reaches an
// hour; a change that runs and is not quiet starts its count again; one that
// does not run keeps none. A sweep whose reads failed (readOK false) stops
// nothing and starts every count again.
func previewSleepDecide(previous map[previewChange]previewQuiet, window time.Duration, live map[previewChange][]string,
	requested map[string]bool, busy map[previewChange]bool, readOK bool) (map[previewChange]previewQuiet, []previewChange) {
	next := make(map[previewChange]previewQuiet, len(live))
	var stop []previewChange
	for change, hosts := range live {
		before := previous[change]
		quiet := readOK && !busy[change] && !slices.ContainsFunc(hosts, func(host string) bool {
			return requested[host] || !slices.Contains(before.live, host)
		})
		var count time.Duration
		if quiet {
			count = before.quiet + window
		}
		if count >= previewSleepAfter {
			stop = append(stop, change)
			continue
		}
		next[change] = previewQuiet{live: hosts, quiet: count}
	}
	slices.SortFunc(stop, func(a, b previewChange) int {
		return cmp.Or(cmp.Compare(a.repo, b.repo), cmp.Compare(a.number, b.number))
	})
	return next, stop
}

// previewRequestedHosts names the hostnames the balancer's access log lines
// request: a line names its requested host in quotes, and a service
// `<hostname>` is requested by a host whose first label is
// `<hostname>-<sub>`, optionally followed by `-<port>`, where sub is the
// first label of the project's subdomain host. Only a quote opens a host, so
// a referer's URL never names one.
func previewRequestedHosts(lines []string, subdomainHost string) map[string]bool {
	sub, _, _ := strings.Cut(subdomainHost, ".")
	requested := map[string]bool{}
	if sub == "" {
		return requested
	}
	for _, line := range lines {
		for rest := line; ; {
			i := strings.IndexByte(rest, '"')
			if i < 0 {
				break
			}
			rest = rest[i+1:]
			end := strings.IndexAny(rest, `."`)
			if end < 0 || rest[end] != '.' {
				continue
			}
			if host, ok := previewHostOf(strings.ToLower(rest[:end]), sub); ok {
				requested[host] = true
			}
		}
	}
	return requested
}

// previewHostOf is the hostname a subdomain's first label names:
// `<hostname>-<sub>` or `<hostname>-<sub>-<port>`.
func previewHostOf(label, sub string) (string, bool) {
	host, ok := strings.CutSuffix(label, "-"+sub)
	if !ok {
		i := strings.LastIndexByte(label, '-')
		if i < 0 || !allDigits(label[i+1:]) {
			return "", false
		}
		host, ok = strings.CutSuffix(label[:i], "-"+sub)
	}
	return host, ok && host != "" && !strings.ContainsFunc(host, func(r rune) bool { return (r < 'a' || r > 'z') && (r < '0' || r > '9') })
}

func allDigits(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(r rune) bool { return r < '0' || r > '9' })
}

// previewSweep is the sweep's memory while the Mate's zcp service runs: when
// it last looked, and what it kept of each change that ran then. A restart
// starts it again, so a preview sleeps later, never sooner.
type previewSweep struct {
	at      time.Time
	changes map[previewChange]previewQuiet
}

// previewSweepRead is what one sweep read: each running change's running
// preview services, the hostnames requested since the previous sweep, the
// changes a build holds, and whether every read answered.
type previewSweepRead struct {
	live      map[previewChange][]platform.ServiceStack
	requested map[string]bool
	busy      map[previewChange]bool
	ok        bool
}

// sweep looks at at: it reads the project, the Mate's state and the
// balancer's access log since the previous sweep, stops in parallel every
// running preview service of each change previewSleepDecide stops, and then
// writes what runs (published). It answers what it could not do.
func (s *previewSweep) sweep(ctx context.Context, d devGitDeps, at time.Time, published func()) []string {
	from := s.at
	// A tick comes a little late or early: windows count whole minutes, so
	// two of the sweep's half hours reach the hour.
	window := at.Sub(from).Round(time.Minute)
	s.at = at
	read, lines := readPreviewSweep(ctx, d, from)
	live := make(map[previewChange][]string, len(read.live))
	for change, services := range read.live {
		for _, svc := range services {
			live[change] = append(live[change], svc.Name)
		}
	}
	var stop []previewChange
	s.changes, stop = previewSleepDecide(s.changes, window, live, read.requested, read.busy, read.ok)
	services := make([]platform.ServiceStack, 0, len(stop))
	for _, change := range stop {
		services = append(services, read.live[change]...)
	}
	if len(services) == 0 {
		return lines
	}
	lines = append(lines, previewProcesses(ctx, d, services, "stop", d.client.StopService, nil)...)
	published()
	return lines
}

// readPreviewSweep reads what one sweep decides on. What runs comes first:
// once it is read, a later read that fails keeps it, and the sweep starts
// every count again. A log read that returns its most lines may not reach
// from, so it fails too.
func readPreviewSweep(ctx context.Context, d devGitDeps, from time.Time) (previewSweepRead, []string) {
	read := previewSweepRead{live: map[previewChange][]platform.ServiceStack{}, busy: map[previewChange]bool{}}
	services, err := ops.ListProjectServicesDirect(ctx, d.client, d.rt.ProjectID)
	if err != nil {
		return read, []string{fmt.Sprintf("could not read the project's services: %v", err)}
	}
	previews, err := ops.ReadPreviewServices(ctx, d.client, services)
	if err != nil {
		return read, []string{fmt.Sprintf("could not read which services are previews: %v", err)}
	}
	ids := map[string]previewChange{}
	for _, preview := range previews {
		change := previewChange{repo: preview.Mark.Repo, number: preview.Mark.Number}
		ids[preview.Service.ID] = change
		if preview.Service.IsLive() {
			read.live[change] = append(read.live[change], preview.Service)
		}
	}
	state := hqIdentity(d.rt).ReadMate()
	builds, known := state.PreviewBuilds()
	if _, heard := state.Heard(); !heard {
		return read, []string{fmt.Sprintf("could not read the Mate's state: %v", state.Err())}
	}
	if !known {
		return read, []string{"could not read the Mate's Preview builds"}
	}
	processes, err := d.client.GetProjectProcessesDirect(ctx, d.rt.ProjectID)
	if err != nil {
		return read, []string{fmt.Sprintf("could not read the project's processes: %v", err)}
	}
	project, err := d.client.GetProject(ctx, d.rt.ProjectID)
	if err != nil || project == nil || project.SubdomainHost == "" {
		return read, []string{fmt.Sprintf("could not read the project's subdomain host: %v", err)}
	}
	access, err := d.client.GetProjectLog(ctx, d.rt.ProjectID)
	if err != nil {
		return read, []string{fmt.Sprintf("could not open the project's log: %v", err)}
	}
	entries, err := d.logFetcher.FetchLogs(ctx, access, platform.LogFetchParams{Tags: []string{previewAccessTag}, From: from, Limit: platform.LogLimitMax})
	if err != nil {
		return read, []string{fmt.Sprintf("could not read the balancer's access log: %v", err)}
	}
	if len(entries) >= platform.LogLimitMax {
		return read, []string{fmt.Sprintf("the balancer's access log holds %d lines or more since %s, more than one read gives", platform.LogLimitMax, from.UTC().Format(time.RFC3339))}
	}
	for _, build := range builds {
		if build.State == hq.PreviewBuildQueued || build.State == hq.PreviewBuildBuilding {
			read.busy[previewChange{repo: build.Repo, number: build.Number}] = true
		}
	}
	for _, process := range processes {
		if !ops.IsProcessLive(process.Status) {
			continue
		}
		for _, ref := range process.ServiceStacks {
			if change, ok := ids[ref.ID]; ok {
				read.busy[change] = true
			}
		}
	}
	lines := make([]string, 0, len(entries))
	for _, entry := range entries {
		lines = append(lines, entry.Message)
	}
	read.requested = previewRequestedHosts(lines, project.SubdomainHost)
	read.ok = true
	return read, nil
}
