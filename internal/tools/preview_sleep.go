package tools

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/workflow"
)

// A change's previews, and each dev pool of the Mate, sleep when nobody used
// them for an hour, found by a sweep at every :00 and :30 UTC: the one clock
// docs/spec-mate.md §0 rule 4 admits (§2.8e Sleep and wake, §2.8f). A sweep
// judges each from facts that outlive the zcp service, never from its own
// memory, so a restart neither delays nor hastens a sleep.
const (
	sweepEvery = 30 * time.Minute
	sleepAfter = time.Hour
	// sweepAfterStart keeps the first sweep past the boot's lease mounts
	// (zcp init's dev-pool leases step), which take no pool lock: their
	// checks are bounded at 15 s, and a stop seen live 11 s after a start
	// overlapped them.
	sweepAfterStart = 5 * time.Minute
)

// nextSweepAt is the first wall-clock half hour (:00 or :30 UTC) after now
// that is also at least sweepAfterStart after the service started: a restart
// skips at most one, and none races the boot's lease mounts.
func nextSweepAt(now, started time.Time) time.Time {
	next := now.Truncate(sweepEvery).Add(sweepEvery)
	for next.Before(started.Add(sweepAfterStart)) {
		next = next.Add(sweepEvery)
	}
	return next
}

// sweepTicks sends the time of each sweep, at nextSweepAt from its own start
// and every half hour after, until ctx ends.
func sweepTicks(ctx context.Context) <-chan time.Time {
	ticks := make(chan time.Time)
	started := time.Now()
	go func() {
		for {
			timer := time.NewTimer(time.Until(nextSweepAt(time.Now(), started)))
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case at := <-timer.C:
				select {
				case ticks <- at:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return ticks
}

// previewAccessTag tags the lines of the project's L7 balancer access log.
const previewAccessTag = "zl7nginx_access"

// previewChange is a change by its number, as a preview's mark names it: a
// number names one change in its application.
type previewChange int

// sweepFacts is what one sweep read, each fact one that outlives the zcp
// service.
type sweepFacts struct {
	// wake is whether the state file carries `wake`: only then may previews
	// sleep, since only then can the Mate's server relay a wake.
	wake bool
	// changes are each change's running preview services, and building the
	// changes a build is queued or building for.
	changes  map[previewChange][]platform.ServiceStack
	building map[previewChange]bool
	// turn is the state file's turn; turns is false when it carries none,
	// and then no pool sleeps.
	turn  hq.MateTurn
	turns bool
	// pools are the running dev pools of the Mate's parts by hostname, and
	// used each one's use mark.
	pools map[string]platform.ServiceStack
	used  map[string]time.Time
	// requested is when the balancer's access log last requested each
	// hostname within the hour read; cut is the oldest line of a read cut at
	// its most lines, before which any hostname may have been requested, and
	// zero for a whole read.
	requested map[string]time.Time
	cut       time.Time
	// processes are the project's processes, the finished ones with their
	// ends.
	processes []platform.Process
}

// sweepDecide is a sweep's verdict at the time at: the changes whose
// previews stop and the pools that sleep, each in order. A unit is held
// while a process runs on any of its services, and otherwise quiet since the
// latest of the newest line requesting any of them, the cut of a log read
// that did not reach the hour, and the end of the newest process on any of
// them; a change is also held while a build of it is queued or building, and
// a pool while a turn runs, quiet since no earlier than its use mark and the
// turn's last change. A unit not held sleeps once quiet for an hour.
func sweepDecide(at time.Time, f sweepFacts) (stop []previewChange, sleep []string) {
	activity := serviceActivities(f.processes)
	sleeps := func(services []platform.ServiceStack, held bool, marks ...time.Time) bool {
		since := f.cut
		for _, svc := range services {
			since = later(since, f.requested[svc.Name])
			held = held || activity[svc.ID].running
			since = later(since, activity[svc.ID].ended)
		}
		for _, mark := range marks {
			since = later(since, mark)
		}
		return !held && at.Sub(since) >= sleepAfter
	}
	if f.wake {
		for change, services := range f.changes {
			if sleeps(services, f.building[change]) {
				stop = append(stop, change)
			}
		}
	}
	if f.turns {
		for pool, svc := range f.pools {
			if sleeps([]platform.ServiceStack{svc}, f.turn.Running, f.used[pool], f.turn.At) {
				sleep = append(sleep, pool)
			}
		}
	}
	slices.Sort(stop)
	slices.Sort(sleep)
	return stop, sleep
}

// serviceActivity is what the project's processes say of one service:
// whether one runs on it now, and when the newest that ran on it ended.
type serviceActivity struct {
	running bool
	ended   time.Time
}

// serviceActivities is each service's activity by its ID.
func serviceActivities(processes []platform.Process) map[string]serviceActivity {
	out := map[string]serviceActivity{}
	for _, process := range processes {
		running := ops.IsProcessLive(process.Status)
		var ended time.Time
		if process.Finished != nil {
			ended, _ = time.Parse(time.RFC3339, *process.Finished)
		}
		for _, ref := range process.ServiceStacks {
			a := out[ref.ID]
			out[ref.ID] = serviceActivity{running: a.running || running, ended: later(a.ended, ended)}
		}
	}
	return out
}

// later is the later of a and b.
func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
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

// crawlerAgents are, in lower case, words naming a crawler's or a link
// preview fetcher's user agent: their requests are nobody using a preview or
// a pool.
var crawlerAgents = []string{"bot", "crawler", "spider", "slurp", "meta-webindexer", "meta-externalagent",
	"facebookexternalhit", "preview", "whatsapp", "embedly", "iframely"}

// accessLineIsUse is whether a balancer access log line is someone using
// what it requests: something was served (its status, after the quoted
// request, is below 500; a 502 is a stopped or broken service) and its user
// agent, the third quoted field, names no crawler (crawlerAgents). The line
// reads `… "<request>" <status> <bytes> "<referer>" "<user agent>" "<host>" …`.
func accessLineIsUse(line string) bool {
	quoted := strings.Split(line, `"`)
	if len(quoted) < 6 {
		return false
	}
	fields := strings.Fields(quoted[2])
	if len(fields) == 0 {
		return false
	}
	status, err := strconv.Atoi(fields[0])
	agent := strings.ToLower(quoted[5])
	return err == nil && status < 500 && !slices.ContainsFunc(crawlerAgents, func(word string) bool { return strings.Contains(agent, word) })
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

// sleepSweep looks at the time at: it reads what sweepDecide judges
// (readSweep), stops in parallel every running preview service of each
// change it stops, puts to sleep each dev pool it sleeps, and then writes
// what runs (published). It answers what it could not do.
func sleepSweep(ctx context.Context, d devGitDeps, at time.Time, named hq.MateStateNamed, published func()) []string {
	facts, lines, ok := readSweep(ctx, d, at, named)
	if !ok {
		return lines
	}
	stop, sleep := sweepDecide(at, facts)
	services := make([]platform.ServiceStack, 0, len(stop))
	for _, change := range stop {
		services = append(services, facts.changes[change]...)
	}
	if len(services) > 0 {
		lines = append(lines, previewProcesses(ctx, d, services, "stop", d.client.StopService, nil)...)
	}
	slept := false
	for _, pool := range sleep {
		svc := facts.pools[pool]
		outcome, err := ops.SleepPool(ctx, d.leaseDeps(), &svc, at.Add(-sleepAfter))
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

// readSweep reads what a sweep at the time at decides on: the state file's
// `wake` and `turn` (named), each running change's running preview
// services, the changes a build holds, the project's processes, the
// balancer's access log since an hour before at, and each running dev pool
// of the Mate's parts with its use mark. ok is false when a read the previews need failed; pools
// whose pairs or marks it could not read are left out.
func readSweep(ctx context.Context, d devGitDeps, at time.Time, named hq.MateStateNamed) (facts sweepFacts, lines []string, ok bool) {
	facts = sweepFacts{wake: named.CarriesWake(), changes: map[previewChange][]platform.ServiceStack{}, building: map[previewChange]bool{}}
	facts.turn, facts.turns = named.Turn()
	services, err := ops.ListProjectServicesDirect(ctx, d.client, d.rt.ProjectID)
	if err != nil {
		return facts, []string{fmt.Sprintf("could not read the project's services: %v", err)}, false
	}
	previews, err := ops.ReadPreviewServices(ctx, d.client, services)
	if err != nil {
		return facts, []string{fmt.Sprintf("could not read which services are previews: %v", err)}, false
	}
	for _, preview := range previews {
		if preview.Service.IsLive() {
			change := previewChange(preview.Mark.Number)
			facts.changes[change] = append(facts.changes[change], preview.Service)
		}
	}
	state := hqIdentity(d.rt).ReadMate()
	builds, known := state.PreviewBuilds()
	if _, heard := state.Heard(); !heard {
		return facts, []string{fmt.Sprintf("could not read the Mate's state: %v", state.Err())}, false
	}
	if !known {
		return facts, []string{"could not read the Mate's Preview builds"}, false
	}
	for _, build := range builds {
		if build.State == hq.PreviewBuildQueued || build.State == hq.PreviewBuildBuilding {
			facts.building[previewChange(build.Number)] = true
		}
	}
	facts.processes, err = d.client.GetProjectProcessesDirect(ctx, d.rt.ProjectID)
	if err != nil {
		return facts, []string{fmt.Sprintf("could not read the project's processes: %v", err)}, false
	}
	project, err := d.client.GetProject(ctx, d.rt.ProjectID)
	if err != nil || project == nil || project.SubdomainHost == "" {
		return facts, []string{fmt.Sprintf("could not read the project's subdomain host: %v", err)}, false
	}
	access, err := d.client.GetProjectLog(ctx, d.rt.ProjectID)
	if err != nil {
		return facts, []string{fmt.Sprintf("could not open the project's log: %v", err)}, false
	}
	entries, err := d.logFetcher.FetchLogs(ctx, access, platform.LogFetchParams{Tags: []string{previewAccessTag}, From: at.Add(-sleepAfter), Limit: platform.LogLimitMax})
	if err != nil {
		return facts, []string{fmt.Sprintf("could not read the balancer's access log: %v", err)}, false
	}
	facts.requested, facts.cut = previewRequestedAt(entries, project.SubdomainHost)
	facts.pools, facts.used, err = readSweepPools(d, services)
	if err != nil {
		lines = append(lines, fmt.Sprintf("no dev pool sleeps: %v", err))
	}
	return facts, lines, true
}

// previewRequestedAt is when the balancer's access log entries, oldest
// first, last requested each hostname (previewRequestedHosts) in a line that
// is someone's use (accessLineIsUse), and, when they are the most one read
// gives, the oldest entry's time: the read may not reach the hour, so any
// hostname may have been requested then.
func previewRequestedAt(entries []platform.LogEntry, subdomainHost string) (map[string]time.Time, time.Time) {
	requested := map[string]time.Time{}
	var cut time.Time
	for i, entry := range entries {
		at, _ := time.Parse(time.RFC3339, entry.Timestamp)
		if i == 0 && len(entries) >= platform.LogLimitMax {
			cut = at
		}
		if !accessLineIsUse(entry.Message) {
			continue
		}
		for host := range previewRequestedHosts([]string{entry.Message}, subdomainHost) {
			requested[host] = at
		}
	}
	return requested, cut
}

// readSweepPools is each running dev pool of the Mate's parts (the pools its
// pairs record) by hostname, and each one's use mark.
func readSweepPools(d devGitDeps, services []platform.ServiceStack) (map[string]platform.ServiceStack, map[string]time.Time, error) {
	metas, err := workflow.ListServiceMetas(d.stateDir)
	if err != nil {
		return nil, nil, fmt.Errorf("read the pairs: %w", err)
	}
	running := map[string]platform.ServiceStack{}
	used := map[string]time.Time{}
	for _, part := range mateRunParts(metas) {
		if part.pool == "" {
			continue
		}
		i := slices.IndexFunc(services, func(svc platform.ServiceStack) bool { return svc.Name == part.pool })
		if i < 0 || !services[i].IsLive() {
			continue
		}
		at, _, err := ops.PoolUsedAt(d.stateDir, part.pool)
		if err != nil {
			return nil, nil, fmt.Errorf("read pool %s's use mark: %w", part.pool, err)
		}
		running[part.pool] = services[i]
		used[part.pool] = at
	}
	return running, used, nil
}
