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
	"github.com/zeropsio/zcp/internal/workflow"
)

// A change's previews, and each dev pool of the Mate, sleep when nobody used
// them for an hour, found by a sweep every 30 minutes: the one clock
// docs/spec-mate.md §0 rule 4 admits (§2.8e Sleep and wake, §2.8f).
const (
	previewSweepEvery = 30 * time.Minute
	sleepAfter        = time.Hour
)

// previewAccessTag tags the lines of the project's L7 balancer access log.
const previewAccessTag = "zl7nginx_access"

// previewChange is a change by its number, as a preview's mark names it: a
// number names one change in its application.
type previewChange int

// sleepQuiet is what the sweep keeps of a unit (a change's previews, a dev
// pool) that ran at its previous sweep: the hostnames of its services that
// ran, and how long it has been quiet through the windows since its count
// started.
type sleepQuiet struct {
	live  []string
	quiet time.Duration
}

// sleepDecide is one sweep's verdict on units of one kind, the stopped ones
// in order. A unit runs while any of its services runs (live, its running
// hostnames); it is quiet through the window when each of them also ran at the
// previous sweep (previous), no line requested any of them, and nothing holds
// it (busy: a change's build, a pool's use or a turn). A quiet unit adds the
// window to its count and is stopped once the count reaches an hour; a unit
// that runs and is not quiet starts its count again; one that does not run
// keeps none. A sweep whose reads failed (readOK false) stops nothing and
// starts every count again.
func sleepDecide[K cmp.Ordered](previous map[K]sleepQuiet, window time.Duration, live map[K][]string,
	requested map[string]bool, busy map[K]bool, readOK bool) (map[K]sleepQuiet, []K) {
	next := make(map[K]sleepQuiet, len(live))
	var stop []K
	for unit, hosts := range live {
		before := previous[unit]
		quiet := readOK && !busy[unit] && !slices.ContainsFunc(hosts, func(host string) bool {
			return requested[host] || !slices.Contains(before.live, host)
		})
		var count time.Duration
		if quiet {
			count = before.quiet + window
		}
		if count >= sleepAfter {
			stop = append(stop, unit)
			continue
		}
		next[unit] = sleepQuiet{live: hosts, quiet: count}
	}
	slices.Sort(stop)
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
// it last looked, and what it kept of each change and each dev pool that ran
// then. A restart starts it again, so a preview or a pool sleeps later, never
// sooner.
type previewSweep struct {
	at      time.Time
	changes map[previewChange]sleepQuiet
	pools   map[string]sleepQuiet
}

// previewSweepRead is what one sweep read: each running change's running
// preview services, the hostnames requested since the previous sweep, the
// changes a build holds, and whether every read answered; and each running
// dev pool of the Mate's parts, the pools a process runs on or a use marked
// since the previous sweep, and whether those reads answered (poolsOK).
type previewSweepRead struct {
	live      map[previewChange][]platform.ServiceStack
	requested map[string]bool
	busy      map[previewChange]bool
	ok        bool
	pools     map[string]platform.ServiceStack
	poolBusy  map[string]bool
	poolsOK   bool
}

// sweep looks at at: it reads the project, the Mate's state and the
// balancer's access log since the previous sweep, stops in parallel every
// running preview service of each change sleepDecide stops while the state
// file carries `wake`, puts to sleep each dev pool it stops while the file
// carries `turn` (named), and then writes what runs (published). It answers
// what it could not do.
func (s *previewSweep) sweep(ctx context.Context, d devGitDeps, at time.Time, named hq.MateStateNamed, published func()) []string {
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
	s.changes, stop = sleepDecide(s.changes, window, live, read.requested, read.busy, read.ok && named.CarriesWake())
	pools := make(map[string][]string, len(read.pools))
	for pool := range read.pools {
		pools[pool] = []string{pool}
	}
	turn, turnOK := named.Turn()
	var sleep []string
	s.pools, sleep = sleepDecide(s.pools, window, pools, read.requested, poolsHeld(pools, read.poolBusy, turn, from), read.ok && read.poolsOK && turnOK)
	services := make([]platform.ServiceStack, 0, len(stop))
	for _, change := range stop {
		services = append(services, read.live[change]...)
	}
	if len(services) > 0 {
		lines = append(lines, previewProcesses(ctx, d, services, "stop", d.client.StopService, nil)...)
	}
	slept := false
	for _, pool := range sleep {
		svc := read.pools[pool]
		outcome, err := ops.SleepPool(ctx, d.leaseDeps(), &svc, from)
		switch {
		case err != nil:
			lines = append(lines, fmt.Sprintf("could not put pool %s to sleep: %v", pool, err))
		case !outcome.Slept:
			lines = append(lines, fmt.Sprintf("pool %s stays up: %s", pool, outcome.Why))
		default:
			slept = true
		}
	}
	if len(services) > 0 || slept {
		published()
	}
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
		change := previewChange(preview.Mark.Number)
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
			read.busy[previewChange(build.Number)] = true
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
	read.pools, read.poolBusy, read.poolsOK = readSweepPools(d, services, processes, from)
	lines := make([]string, 0, len(entries))
	for _, entry := range entries {
		lines = append(lines, entry.Message)
	}
	read.requested = previewRequestedHosts(lines, project.SubdomainHost)
	read.ok = true
	return read, nil
}

// readSweepPools is each running dev pool of the Mate's parts (the pools its
// pairs record) by hostname, those a live process runs on or a use marked
// after from, and whether the pairs and every mark were read.
func readSweepPools(d devGitDeps, services []platform.ServiceStack, processes []platform.Process, from time.Time) (map[string]platform.ServiceStack, map[string]bool, bool) {
	metas, err := workflow.ListServiceMetas(d.stateDir)
	if err != nil {
		return nil, nil, false
	}
	running := map[string]platform.ServiceStack{}
	busy := map[string]bool{}
	for _, part := range mateRunParts(metas) {
		if part.pool == "" {
			continue
		}
		i := slices.IndexFunc(services, func(svc platform.ServiceStack) bool { return svc.Name == part.pool })
		if i < 0 || !services[i].IsLive() {
			continue
		}
		svc := services[i]
		running[part.pool] = svc
		used, marked, err := ops.PoolUsedAt(d.stateDir, part.pool)
		if err != nil {
			return nil, nil, false
		}
		busy[part.pool] = (marked && used.After(from)) || slices.ContainsFunc(processes, func(p platform.Process) bool {
			return ops.IsProcessLive(p.Status) && slices.ContainsFunc(p.ServiceStacks, func(ref platform.ServiceStackRef) bool { return ref.ID == svc.ID })
		})
	}
	return running, busy, true
}

// poolsHeld is which running pools a sweep's window, begun at from, holds up: every
// one while a turn ran in it (running now, or ended at or after from), since
// the agent works in its leases over ssh, which the balancer never sees; else
// those a process runs on or a use marked (busy).
func poolsHeld(pools map[string][]string, busy map[string]bool, turn hq.MateTurn, from time.Time) map[string]bool {
	if !turn.Running && turn.At.Before(from) {
		return busy
	}
	held := make(map[string]bool, len(pools))
	for pool := range pools {
		held[pool] = true
	}
	return held
}
