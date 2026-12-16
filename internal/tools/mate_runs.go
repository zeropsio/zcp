package tools

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/platform/watch"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// mateRunsRead is one read of what runs for the Mate's application: zcp's
// records, the copies the status file holds, and Zerops's services. err is
// why Zerops could not be read; its runs then stay as the value held them.
type mateRunsRead struct {
	metas     []*workflow.ServiceMeta
	copies    *mate.CopyStatus
	records   map[string]ops.PreviewRecord
	services  []platform.ServiceStack
	processes []platform.Process
	previews  []ops.PreviewService
	failed    map[string]bool   // service ID: its newest version failed
	unread    map[string]bool   // service ID: its versions could not be read
	names     map[string]string // service ID: its active version's name
	failures  map[string]string // service ID: its newest version's name, while that version failed
	addresses map[string]string // service ID: its subdomain's address, while enabled
	err       error
}

// mateRunsOf is the runs value (docs/spec-mate.md §2.8e The runs value):
// dev copies holding a branch other than main, the changes' previews and
// each part's main's preview, grouped by slot and then by change, a part
// before every part it calls, else by host. stored is the value before: a
// read that fails takes back none of its facts. With Zerops unread, each
// preview and main's preview keeps its stored run and a copy stored asleep or
// waking its state and address; a service whose versions are unread keeps its
// stored running or failed, and an enabled subdomain whose address is unread
// its stored address.
func mateRunsOf(read mateRunsRead, stored []mate.Run) []mate.Run {
	parts := mateRunParts(read.metas)
	runs := mateDevRuns(read.copies, parts, read.poolSleep(parts))
	before := func(run mate.Run) *mate.Run {
		i := slices.IndexFunc(stored, func(old mate.Run) bool {
			return old.Slot == run.Slot && old.Host == run.Host && old.Branch == run.Branch && old.Change == run.Change
		})
		if i < 0 {
			return nil
		}
		return &stored[i]
	}
	if read.err != nil {
		// Whether a copy's pool sleeps is Zerops's word: the one before holds.
		for i, run := range runs {
			if old := before(run); old != nil && (old.State == mate.RunAsleep || old.State == mate.RunWaking) {
				runs[i].State, runs[i].Address = old.State, old.Address
			}
		}
		for _, run := range stored {
			if run.Slot != mate.RunDev {
				runs = append(runs, run)
			}
		}
		return orderMateRuns(runs, read.records)
	}
	for _, preview := range read.previews {
		svc, mark := preview.Service, preview.Mark
		run := mate.Run{Slot: mate.RunPreview, Repo: parts[mark.Part].repo, Part: mark.Part, Host: svc.Name,
			Change: mark.Number, Role: string(mark.Role)}
		if record, ok := read.records[svc.ID]; ok && svc.ActiveAppVersion != nil && record.AppVersionID == svc.ActiveAppVersion.ID && record.Commit != "" {
			run.Commit = &record.Commit
		}
		runs = append(runs, read.served(run, &svc, before(run)))
	}
	for _, stage := range slices.Sorted(maps.Keys(parts)) {
		part := parts[stage]
		i := slices.IndexFunc(read.services, func(svc platform.ServiceStack) bool { return svc.Name == stage })
		if i < 0 || !read.services[i].HasDeployedCode() {
			continue
		}
		svc := read.services[i]
		run := mate.Run{Slot: mate.RunMain, Repo: part.repo, Part: stage, Host: stage}
		if commit := topology.AppVersionCommit(read.names[svc.ID]); commit != "" {
			run.Commit = &commit
		}
		run = read.served(run, &svc, before(run))
		if run.State == mate.RunFailed {
			run.FailedCommit = topology.AppVersionCommit(read.failures[svc.ID])
			if old := before(run); run.FailedCommit == "" && read.unread[svc.ID] && old != nil && old.State == mate.RunFailed {
				run.FailedCommit = old.FailedCommit
			}
		}
		runs = append(runs, run)
	}
	return orderMateRuns(runs, read.records)
}

// served is run with svc's state (stateOf) and address: an enabled subdomain
// whose address the read left unread keeps the address before holds.
func (r mateRunsRead) served(run mate.Run, svc *platform.ServiceStack, before *mate.Run) mate.Run {
	run.State, run.Address = r.stateOf(svc, before), r.addresses[svc.ID]
	if run.Address == "" && svc.SubdomainAccess && before != nil {
		run.Address = before.Address
	}
	return run
}

// mateRunPart is a part of the Mate's application: its repository and the
// pool its dev copies come from, or its classic dev service.
type mateRunPart struct{ repo, pool, dev string }

// mateRunParts is every part the Mate's pairs record, by the hostname of its
// main's preview. The setup repository has no previews.
func mateRunParts(metas []*workflow.ServiceMeta) map[string]mateRunPart {
	parts := map[string]mateRunPart{}
	for _, meta := range metas {
		if meta == nil || meta.HQ == nil || !hasPreviewBuilds(meta.HQ.Repo) {
			continue
		}
		for _, stage := range meta.Stages {
			if stage.Hostname == "" {
				continue
			}
			part := parts[stage.Hostname]
			part.repo = meta.HQ.Repo
			if meta.DevIsPool() {
				part.pool = meta.Hostname
			} else {
				part.dev = meta.Hostname
			}
			parts[stage.Hostname] = part
		}
	}
	return parts
}

// poolSleep is each part pool that sleeps or wakes, by hostname: waking
// while a start runs on its service, asleep while it is stopped
// (docs/spec-mate.md §2.8f). With Zerops unread, none: mateRunsOf keeps the
// copies' stored sleep.
func (r mateRunsRead) poolSleep(parts map[string]mateRunPart) map[string]string {
	if r.err != nil {
		return nil
	}
	sleep := map[string]string{}
	for _, part := range parts {
		i := slices.IndexFunc(r.services, func(svc platform.ServiceStack) bool { return part.pool != "" && svc.Name == part.pool })
		if i < 0 {
			continue
		}
		svc := r.services[i]
		switch {
		case slices.ContainsFunc(r.processes, func(p platform.Process) bool { return ops.IsServiceStartProcess(p, svc.ID) }):
			sleep[part.pool] = mate.RunWaking
		case svc.Status.Is(platform.ServiceStatusStopped):
			sleep[part.pool] = mate.RunAsleep
		}
	}
	return sleep
}

// mateDevRuns are the copies holding a branch other than main: leases and
// classic dev services. A copy's state follows its copy state, and its
// address is its running preview server's, except that a lease of a pool that
// sleeps or wakes (poolSleep) takes the pool's state and the address its
// preview server last served; its commit zcp's status does not hold.
func mateDevRuns(copies *mate.CopyStatus, parts map[string]mateRunPart, poolSleep map[string]string) []mate.Run {
	if copies == nil {
		return nil
	}
	partOf := func(of func(mateRunPart) bool) (string, mateRunPart, bool) {
		for stage, part := range parts {
			if of(part) {
				return stage, part, true
			}
		}
		return "", mateRunPart{}, false
	}
	var runs []mate.Run
	for _, lease := range copies.Leases {
		stage, part, ok := partOf(func(p mateRunPart) bool { return p.pool == lease.Pool })
		if !ok || lease.Branch == "" || lease.Branch == leaseMainBranch {
			continue
		}
		run := mate.Run{Slot: mate.RunDev, Repo: part.repo, Part: stage, Host: lease.Alias, Branch: lease.Branch,
			State: devRunState(lease.State), Address: devRunAddress(lease.State, lease.DevServers)}
		if sleep, ok := poolSleep[lease.Pool]; ok {
			run.State, run.Address = sleep, servedAddress(lease.DevServers)
		}
		runs = append(runs, run)
	}
	for _, dev := range copies.DevServices {
		stage, part, ok := partOf(func(p mateRunPart) bool { return p.dev == dev.Hostname })
		if !ok || dev.Branch == nil || *dev.Branch == "" || *dev.Branch == leaseMainBranch {
			continue
		}
		runs = append(runs, mate.Run{Slot: mate.RunDev, Repo: part.repo, Part: stage, Host: dev.Hostname, Branch: *dev.Branch,
			State: devRunState(dev.State), Address: devRunAddress(dev.State, dev.DevServers)})
	}
	return runs
}

const leaseMainBranch = "main"

// devRunState is a copy's state as a run's: starting is building, parked and
// stopped are asleep.
func devRunState(state mate.CopyState) string {
	switch state {
	case mate.CopyStarting:
		return mate.RunBuilding
	case mate.CopyParked, mate.CopyStopped:
		return mate.RunAsleep
	case mate.CopyRunning:
		return mate.RunRunning
	case mate.CopyFailed:
		return mate.RunFailed
	case mate.CopyUnknown, mate.CopyGone:
		return mate.RunUnknown
	}
	return mate.RunUnknown
}

// servedAddress is the address the copy's preview server served at its last
// read, whatever its status since.
func servedAddress(servers *[]topology.DevServerState) string {
	if servers == nil {
		return ""
	}
	for _, server := range *servers {
		if server.URL != "" {
			return server.URL
		}
	}
	return ""
}

func devRunAddress(state mate.CopyState, servers *[]topology.DevServerState) string {
	if state != mate.CopyRunning || servers == nil {
		return ""
	}
	for _, server := range *servers {
		if server.Status == standupDevServerRunning && server.URL != "" {
			return server.URL
		}
	}
	return ""
}

// stateOf is a preview's or main's preview's state: building while a
// version process runs on it, waking while a start runs on it, asleep while
// it is stopped, failed while its newest version failed, running otherwise.
// While its versions are unread, whether it failed is the word of the run
// before, running or failed; unknown without one.
func (r mateRunsRead) stateOf(svc *platform.ServiceStack, before *mate.Run) string {
	switch {
	case slices.ContainsFunc(r.processes, func(p platform.Process) bool { return ops.IsStageVersionProcess(p, svc.ID) }):
		return mate.RunBuilding
	case slices.ContainsFunc(r.processes, func(p platform.Process) bool { return ops.IsServiceStartProcess(p, svc.ID) }):
		return mate.RunWaking
	case svc.Status.Is(platform.ServiceStatusStopped):
		return mate.RunAsleep
	case !r.unread[svc.ID] && r.failed[svc.ID]:
		return mate.RunFailed
	case !r.unread[svc.ID]:
		return mate.RunRunning
	case before != nil && (before.State == mate.RunRunning || before.State == mate.RunFailed):
		return before.State
	}
	return mate.RunUnknown
}

// orderMateRuns groups runs by slot, then by change (a preview by its change,
// a copy by repository and branch, a main's preview by repository); within a
// group a part comes before every part it calls, as the previews' wiring
// recorded the calls, else by host.
func orderMateRuns(runs []mate.Run, records map[string]ops.PreviewRecord) []mate.Run {
	calls := map[string][]string{}
	for _, record := range records {
		calls[record.Part] = append(calls[record.Part], record.Calls...)
	}
	// callers counts the parts that call a part, directly or through
	// another: a part has fewer than every part it calls.
	callers := map[string]int{}
	for caller := range calls {
		seen := map[string]bool{caller: true}
		next := slices.Clone(calls[caller])
		for len(next) > 0 {
			part := next[0]
			next = next[1:]
			if seen[part] {
				continue
			}
			seen[part] = true
			callers[part]++
			next = append(next, calls[part]...)
		}
	}
	slot := map[string]int{mate.RunDev: 0, mate.RunPreview: 1, mate.RunMain: 2}
	group := func(run mate.Run) string {
		switch run.Slot {
		case mate.RunPreview:
			if run.Change > 0 {
				return fmt.Sprintf("#%09d", run.Change)
			}
		case mate.RunDev:
			return run.Repo + "\x00" + run.Branch
		}
		return run.Repo
	}
	slices.SortStableFunc(runs, func(a, b mate.Run) int {
		return cmp.Or(cmp.Compare(slot[a.Slot], slot[b.Slot]), cmp.Compare(group(a), group(b)),
			cmp.Compare(callers[a.Part], callers[b.Part]), cmp.Compare(a.Host, b.Host))
	})
	return runs
}

// mateRuns reads and publishes the runs value.
type mateRuns struct {
	client                          platform.Client
	unread                          error // why client cannot read
	projectID, stateDir, statusPath string
	log                             func(string)
	launch                          bool // the launch's first publish: the value stored is the previous launch's
}

// mateRunsReadAgain is how long a read Zerops answered as transient waits to
// be asked again, once: the first step of the 10 s / 1 min / 5 min retry of a
// service we do not own, and the only one a publish's timeout holds.
const mateRunsReadAgain = 10 * time.Second

// read reads what runs, asking again once after mateRunsReadAgain when
// Zerops's answer is transient (platform.IsTransient): the push whose read
// failed is the only wake for the change it announced.
func (p mateRuns) read(ctx context.Context, read *mateRunsRead) {
	if p.unread != nil {
		read.err = fmt.Errorf("the platform client: %w", p.unread)
		return
	}
	p.readZerops(ctx, read)
	if read.err == nil || !platform.IsTransient(read.err) {
		return
	}
	fmt.Fprintf(os.Stderr, "[zcp] read what runs: %v; asking again in %s\n", read.err, mateRunsReadAgain)
	timer := time.NewTimer(mateRunsReadAgain)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-timer.C:
	}
	p.readZerops(ctx, read)
}

// readZerops reads Zerops's part of what runs: the processes first, so a
// version process that ends between the reads has its version in the second.
func (p mateRuns) readZerops(ctx context.Context, read *mateRunsRead) {
	if read.processes, read.err = p.client.GetProjectProcessesDirect(ctx, p.projectID); read.err != nil {
		return
	}
	if read.services, read.err = ops.ListProjectServicesDirect(ctx, p.client, p.projectID); read.err != nil {
		return
	}
	if read.previews, read.err = ops.ReadPreviewServices(ctx, p.client, read.services); read.err != nil {
		return
	}
	subdomainHost := ""
	if project, err := p.client.GetProject(ctx, p.projectID); err == nil && project != nil {
		subdomainHost = project.SubdomainHost
	}
	read.failed, read.unread, read.names, read.failures, read.addresses = map[string]bool{}, map[string]bool{}, map[string]string{}, map[string]string{}, map[string]string{}
	targets := make([]platform.ServiceStack, 0, len(read.previews))
	for _, preview := range read.previews {
		targets = append(targets, preview.Service)
	}
	parts := mateRunParts(read.metas)
	for _, svc := range read.services {
		if _, ok := parts[svc.Name]; ok {
			targets = append(targets, svc)
		}
	}
	for _, svc := range targets {
		if svc.SubdomainAccess {
			port, _ := ops.PreferredHTTPPort(svc.Ports)
			read.addresses[svc.ID] = ops.SubdomainAddress(ctx, p.client, subdomainHost, &svc, port.Port)
		}
		failedID := ""
		if versions, err := p.client.ListServiceAppVersions(ctx, svc.ID); err != nil {
			read.unread[svc.ID] = true
		} else {
			newest := slices.MaxFunc(append(versions, platform.AppVersionEvent{}), func(a, b platform.AppVersionEvent) int {
				return cmp.Compare(a.Created, b.Created)
			})
			read.failed[svc.ID] = reviewFailedStatus(newest.Status)
			if read.failed[svc.ID] {
				failedID = newest.ID
			}
		}
		if svc.ActiveAppVersion == nil && failedID == "" {
			continue
		}
		names, err := p.client.ListServiceAppVersionNames(ctx, p.projectID, svc.ID)
		if err != nil {
			continue
		}
		if svc.ActiveAppVersion != nil {
			read.names[svc.ID] = names[svc.ActiveAppVersion.ID]
		}
		if failedID != "" {
			read.failures[svc.ID] = names[failedID]
		}
	}
}

// publish reads and publishes the runs value with one read. Its failure is
// only logged.
func (p mateRuns) publish(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, platform.DefaultAPITimeout)
	defer cancel()
	if err := ops.PublishMateRuns(ctx, p.stateDir, p.statusPath, func(ctx context.Context, stored []mate.Run) []mate.Run {
		read := mateRunsRead{}
		read.metas, _ = workflow.ListServiceMetas(p.stateDir)
		read.records, _ = ops.ReadPreviewRecords(p.stateDir)
		if status, err := mate.ReadStatus(p.statusPath); err == nil {
			read.copies = status.Copies
		}
		p.read(ctx, &read)
		if read.err != nil {
			fmt.Fprintf(os.Stderr, "[zcp] read what runs: %v\n", read.err)
		}
		if p.launch {
			stored = forgotten(stored)
		}
		runs := mateRunsOf(read, stored)
		if runs == nil {
			runs = []mate.Run{}
		}
		return runs
	}); err != nil {
		p.log(fmt.Sprintf("publish what runs: %v", err))
	}
}

// forgotten is the previous launch's value as the launch's first publish
// holds it: no fact of this launch, so each run is unknown with no address
// and no commit.
func forgotten(stored []mate.Run) []mate.Run {
	runs := slices.Clone(stored)
	for i := range runs {
		runs[i].State, runs[i].Address, runs[i].Commit = mate.RunUnknown, "", nil
	}
	return runs
}

// keep publishes again on each change Zerops pushes of the project's services
// and processes, whoever made it, and after each (re)connect, until ctx ends.
func (p mateRuns) keep(ctx context.Context, pushes watch.Pushes) {
	wakes := pushes(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-wakes:
			p.publish(ctx)
		}
	}
}

// publishMateRuns publishes what runs for a Mate's application. It outlives
// the caller's cancellation and its failure is only logged: the work that
// ended keeps its own outcome.
func publishMateRuns(ctx context.Context, client platform.Client, projectID, stateDir string, rt runtime.Info) {
	if !rt.MateEnabled {
		return
	}
	p := mateRuns{client: client, projectID: projectID, stateDir: stateDir, statusPath: mate.StatusFilePath(),
		log: func(line string) { fmt.Fprintf(os.Stderr, "[zcp] %s\n", line) }}
	p.publish(context.WithoutCancel(ctx))
}

// PublishMateRunsAtBoot replaces the runs value of the previous launch beside
// the server's start, which relays each change of the status file, then keeps
// it while ctx lives (keep): Zerops pushes every
// version process and every start and stop, whoever made it. The previous
// launch's value holds no fact of this one (forgotten): a Zerops that does not
// answer leaves every preview unknown, and no keeper: the value then changes
// only at zcp's own publishes.
func PublishMateRunsAtBoot(ctx context.Context, env func() func(string) string, stateDir, statusPath string, log func(string)) {
	lookup := env()
	rt := runtime.DetectFrom(lookup)
	if !rt.InContainer || !rt.MateEnabled {
		return
	}
	boot, cancel := context.WithTimeout(ctx, standupBootRead)
	defer cancel()
	apiHost := mate.ResolveAPIHost(lookup("ZCP_API_HOST"))
	// The key is read at each request and the org at each push connect: a pool
	// item's service boots under the pool's key and org, which its claim
	// replaces without restarting it.
	liveKey := func() string { return env()(hq.EnvKey) }
	client, err := platform.NewKeyedProjectClient(boot, liveKey, apiHost, rt.ProjectID)
	p := mateRuns{client: client, unread: err, projectID: rt.ProjectID, stateDir: stateDir, statusPath: statusPath, log: log, launch: true}
	p.publish(boot)
	if err != nil {
		log(fmt.Sprintf("the runs are not kept: %v", err))
		return
	}
	p.launch = false
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log(fmt.Sprintf("keeping the runs stopped: %v", r))
			}
		}()
		// No reads while unsubscribed: the keeper's value heals at the next
		// connect, and a fleet's keepers reading every few seconds through a
		// Zerops-wide drop would load Zerops while it is down.
		p.keep(ctx, watch.ProjectPushes(apiHost, liveKey, client.CurrentOrg, 0))
	}()
}
