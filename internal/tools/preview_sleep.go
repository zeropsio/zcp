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
	"github.com/zeropsio/zcp/internal/topology"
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
	// used each one's use mark. For each service the sweep skips, strays says why.
	pools  map[string]platform.ServiceStack
	used   map[string]time.Time
	strays map[string]poolHold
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

// poolVerdict is a sweep's judgement of one running dev pool of the project:
// that it sleeps, or why it stays up, and the latest fact of its use (since,
// by), each said in one line of the sweep's log.
type poolVerdict struct {
	pool  string
	held  poolHold
	since time.Time
	by    useFact
}

// poolHold is why a sweep keeps a running pool up; poolSleeps when nothing
// does.
type poolHold uint8

const (
	poolSleeps poolHold = iota
	// poolUsed: its latest use is within the hour.
	poolUsed
	// poolTurnRuns: a turn runs in the Mate.
	poolTurnRuns
	// poolProcessRuns: a Zerops process runs on it.
	poolProcessRuns
	// poolNoTurn: the state file carries no turn, so no pool sleeps.
	poolNoTurn
	// poolNoPart: no pair records it as a part's dev pool, so the sweep does
	// not judge it.
	poolNoPart
	poolMissingID
)

// useFact names the fact a unit's latest use is.
type useFact uint8

const (
	usedNever useFact = iota
	usedLogCut
	usedRequest
	usedProcess
	usedMark
	usedTurn
)

// lastUse is a unit's latest use and the fact it is, and whether a Zerops
// process runs on one of its services.
type lastUse struct {
	at      time.Time
	by      useFact
	running bool
}

// saw takes at, a use by the fact by, when it is later than the latest yet.
func (u *lastUse) saw(at time.Time, by useFact) {
	if at.After(u.at) {
		u.at, u.by = at, by
	}
}

// lastUseOf is the latest use of services: the newest line requesting any of
// them, the cut of a log read that did not reach the hour, and the end of the
// newest process on any of them.
func (f sweepFacts) lastUseOf(activity map[string]serviceActivity, services []platform.ServiceStack) lastUse {
	var u lastUse
	u.saw(f.cut, usedLogCut)
	for _, svc := range services {
		u.saw(f.requested[svc.Name], usedRequest)
		u.saw(activity[svc.ID].ended, usedProcess)
		u.running = u.running || activity[svc.ID].running
	}
	return u
}

// sweepDecide selects candidates for sleep at the time at, in order,
// and gives a verdict on each running dev pool, by
// hostname. A unit is held while a process runs on any of its services, and
// otherwise quiet since its last use (lastUseOf); a change is also held while
// a build of it is queued or building, and a pool while a turn runs, its last
// use no earlier than its use mark and the turn's last change. A unit not
// held sleeps once quiet for an hour. A pool sleeps only while the state file
// carries turn, and one no pair records as a part's is never judged.
func sweepDecide(at time.Time, f sweepFacts) (stop []previewChange, pools []poolVerdict) {
	activity := serviceActivities(f.processes)
	if f.wake {
		for change, services := range f.changes {
			u := f.lastUseOf(activity, services)
			if !u.running && !f.building[change] && at.Sub(u.at) >= sleepAfter {
				stop = append(stop, change)
			}
		}
	}
	for pool, svc := range f.pools {
		u := f.lastUseOf(activity, []platform.ServiceStack{svc})
		u.saw(f.used[pool], usedMark)
		if f.turns {
			u.saw(f.turn.At, usedTurn)
		}
		v := poolVerdict{pool: pool, since: u.at, by: u.by}
		switch {
		case !f.turns:
			v.held = poolNoTurn
		case f.turn.Running:
			v.held = poolTurnRuns
		case u.running:
			v.held = poolProcessRuns
		case at.Sub(u.at) < sleepAfter:
			v.held = poolUsed
		}
		pools = append(pools, v)
	}
	for pool, held := range f.strays {
		pools = append(pools, poolVerdict{pool: pool, held: held})
	}
	slices.Sort(stop)
	slices.SortFunc(pools, func(a, b poolVerdict) int { return strings.Compare(a.pool, b.pool) })
	return stop, pools
}

// line is the verdict as one line of the sweep's log.
func (v poolVerdict) line() string {
	switch v.held {
	case poolUsed:
		return fmt.Sprintf("pool %s stays up: %s, within the hour", v.pool, v.lastUse())
	case poolTurnRuns:
		return fmt.Sprintf("pool %s stays up: a turn runs in the Mate", v.pool)
	case poolProcessRuns:
		return fmt.Sprintf("pool %s stays up: a Zerops process runs on it", v.pool)
	case poolNoTurn:
		return fmt.Sprintf("pool %s stays up: the Mate's state file carries no turn, and without one no pool sleeps", v.pool)
	case poolMissingID:
		return fmt.Sprintf("the sweep skips service %s because the pair records no pool ID", v.pool)
	case poolNoPart:
		return fmt.Sprintf("pool %s is not judged: no pair records it as the dev pool of a part on the Mate's HQ", v.pool)
	case poolSleeps:
	}
	return fmt.Sprintf("pool %s sleeps: %s", v.pool, v.lastUse())
}

// lastUse says the pool's latest use and the fact it is.
func (v poolVerdict) lastUse() string {
	at := v.since.UTC().Format(time.RFC3339)
	switch v.by {
	case usedLogCut:
		return "the balancer's access log read reaches back only to " + at
	case usedRequest:
		return "the balancer served it at " + at
	case usedProcess:
		return "a Zerops process on it ended at " + at
	case usedMark:
		return "a zcp call used it at " + at
	case usedTurn:
		return "the Mate's turn last changed at " + at
	case usedNever:
	}
	return "nothing ever used it"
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
// what runs (published). It answers what it could not do and one line per
// running dev pool: that it sleeps, or why it stays up or is not judged. A
// read that fails stops nothing, which its line says.
func sleepSweep(ctx context.Context, d devGitDeps, at time.Time, named hq.MateStateNamed, published func()) []string {
	facts, lines, ok := readSweep(ctx, d, at, named)
	if !ok {
		for i, line := range lines {
			lines[i] = "nothing sleeps: " + line
		}
		return lines
	}
	stop, pools := sweepDecide(at, facts)
	var requests []previewRequest
	for _, change := range stop {
		for _, svc := range facts.changes[change] {
			requests = append(requests, previewRequest{number: int(change), service: svc})
		}
	}
	asked, err := askPreviewChanges(ctx, d, previewStop, requests)
	if err != nil {
		lines = append(lines, fmt.Sprintf("kept every preview as it is: %v", err))
	} else if len(asked) > 0 {
		said, _ := waitPreviewProcesses(ctx, d, asked, "stop")
		lines = append(lines, said...)
	}
	slept := false
	for _, verdict := range pools {
		if verdict.held != poolSleeps {
			lines = append(lines, verdict.line())
			continue
		}
		svc := facts.pools[verdict.pool]
		outcome, err := ops.SleepPool(ctx, d.leaseDeps(), &svc, at.Add(-sleepAfter))
		switch {
		case err != nil:
			lines = append(lines, fmt.Sprintf("could not put pool %s to sleep: %v", verdict.pool, err))
		case !outcome.Slept:
			lines = append(lines, fmt.Sprintf("pool %s did not sleep: %s", verdict.pool, outcome.Why))
		default:
			slept = true
			lines = append(lines, verdict.line())
		}
	}
	if len(asked) > 0 || slept {
		published()
	}
	return lines
}

// sweepAsksBuilds reports whether a sweep asks HQ for the Mate's Preview
// builds: a build holds only a running preview, and a preview stops only
// while the state file carries `wake`, so a sweep with nothing to stop asks
// HQ nothing.
func sweepAsksBuilds(f sweepFacts) bool { return f.wake && len(f.changes) > 0 }

// readSweep reads what a sweep at the time at decides on: the state file's
// `wake` and `turn` (named), each running change's running preview
// services, the changes a build holds (asked of HQ only when one may stop), the project's processes, the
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
	if sweepAsksBuilds(facts) {
		state := hqIdentity(d.rt).ReadMate(hq.MatePartPreviewBuilds)
		if err := state.Err(); err != nil {
			return facts, []string{fmt.Sprintf("could not read the Mate's state: %v", err)}, false
		}
		builds, err := state.PreviewBuilds()
		if err != nil {
			return facts, []string{fmt.Sprintf("could not read the Mate's Preview builds: %v", err)}, false
		}
		for _, build := range builds {
			if build.State == hq.PreviewBuildQueued || build.State == hq.PreviewBuildBuilding {
				facts.building[previewChange(build.Number)] = true
			}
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
	facts.pools, facts.used, facts.strays, err = readSweepPools(d, services)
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

func readSweepPools(d devGitDeps, services []platform.ServiceStack) (running map[string]platform.ServiceStack, used map[string]time.Time, strays map[string]poolHold, err error) {
	metas, err := workflow.ListServiceMetas(d.stateDir)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read the pairs: %w", err)
	}
	running, used = map[string]platform.ServiceStack{}, map[string]time.Time{}
	strays = map[string]poolHold{}
	for _, part := range mateRunParts(metas) {
		if part.pool == "" {
			continue
		}
		i := slices.IndexFunc(services, func(svc platform.ServiceStack) bool { return svc.Name == part.pool })
		if i < 0 || !services[i].IsLive() {
			continue
		}
		if part.poolID == "" || services[i].ID != part.poolID {
			if part.poolID == "" {
				strays[part.pool] = poolMissingID
			}
			continue
		}
		at, _, err := ops.PoolUsedAt(d.stateDir, part.pool)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("read pool %s's use mark: %w", part.pool, err)
		}
		running[part.pool] = services[i]
		used[part.pool] = at
	}
	for _, svc := range services {
		if _, part := running[svc.Name]; !part && svc.IsLive() && topology.IsPoolType(svc.ServiceStackTypeInfo.ServiceStackTypeVersionName) {
			if _, skipped := strays[svc.Name]; !skipped {
				strays[svc.Name] = poolNoPart
			}
		}
	}
	return running, used, strays, nil
}
