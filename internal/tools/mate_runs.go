package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/links"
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
	awaits    []string
	metas     []*workflow.ServiceMeta
	copies    *mate.CopyStatus
	records   map[string]ops.PreviewRecord
	pages     map[string][]ops.VersionPages
	services  []platform.ServiceStack
	processes []platform.Process
	previews  []ops.PreviewService
	failed    map[string]bool     // service ID: its newest version failed
	unread    map[string]bool     // service ID: its versions could not be read
	heads     map[string][]string // repository: the commits HQ names of its main (mainHeads), read only for a short name
	names     map[string]string   // service ID: its active version's name
	failures  map[string]string   // service ID: its newest version's name, while that version failed
	addresses map[string]string   // service ID: its subdomain's address, while enabled
	// changes is the change ledger, which names the change a copy's branch
	// serves.
	changes []workflow.HQChange
	// copyCalls are, by lease alias, the parts a Draft's copy calls, as its
	// lease record keeps them (ops.RecordDraftCalls).
	copyCalls map[string][]string
	// replayed are the lease aliases whose copy said nothing since the last
	// composition: what it last said is no news of its pool.
	replayed map[string]bool
	launch   bool // the value stored is the previous launch's, forgotten
	// unplaced says HQ named no application for this read, so no preview in it
	// is proven the Mate's own.
	unplaced bool
	err      error
}

// mateRunsOf is the runs value (docs/spec-mate.md §2.8e The runs value):
// dev copies holding a branch other than main, the changes' previews and
// each part's main's preview, grouped by slot and then by change, a part
// before every part it calls, else by host. stored is the value before: a
// read that fails takes back none of its facts. With Zerops unread, each
// preview and main's preview keeps its stored run and a copy stored asleep,
// waking or unknown its state and address; a service whose versions are unread keeps its
// stored failure, and an enabled subdomain whose address is unread its stored
// address. A run holds nothing of another service's or another acquisition's.
// An unplaced read gives a preview no run and no address stored lacks.
func mateRunsOf(read mateRunsRead, stored []mate.Run) []mate.Run {
	parts := mateRunParts(read.metas)
	ids := map[string]string{}
	for _, svc := range read.services {
		ids[svc.Name] = svc.ID
	}
	runs := mateDevRuns(read.copies, parts, read.poolSleep(parts), ids, read.changes)
	before := func(run mate.Run) *mate.Run {
		i := slices.IndexFunc(stored, func(old mate.Run) bool {
			same := func(a, b string) bool { return a == b || a == "" || b == "" }
			return old.Slot == run.Slot && old.Host == run.Host && old.Branch == run.Branch && old.Change == run.Change &&
				same(old.ServiceID, run.ServiceID) && same(old.AcquiredAt, run.AcquiredAt)
		})
		if i < 0 {
			return nil
		}
		return &stored[i]
	}
	if read.err != nil {
		// Whether a copy's pool sleeps is Zerops's word: the one before holds
		// when Zerops did not answer. When Zerops was not asked, a copy just
		// heard running or starting proves its pool awake, and one not
		// heard since proves nothing. An unknown of the launch's first publish
		// is no word of Zerops (forgotten).
		notAsked := errors.Is(read.err, errZeropsNotAsked)
		for i, run := range runs {
			old := before(run)
			if old == nil {
				continue
			}
			replayed := read.replayed[run.Host]
			awake := notAsked && (run.State == mate.RunRunning || run.State == mate.RunBuilding) && !replayed
			held := old.State == mate.RunAsleep || old.State == mate.RunWaking
			if old.State == mate.RunUnknown {
				held = replayed || !notAsked && !read.launch
			}
			if held && !awake {
				runs[i].State, runs[i].Address = old.State, old.Address
				runs[i].Listeners = devListeners(runs[i].State, copyServers(read.copies, run.Host))
			}
			if runs[i].ServiceID == "" {
				runs[i].ServiceID = old.ServiceID
			}
		}
		for _, run := range stored {
			if run.Slot == mate.RunMain && !notAsked {
				run.Awaits = read.awaits
			}
			if run.Slot != mate.RunDev {
				runs = append(runs, run)
			}
		}
		return fitMateRuns(orderMateRuns(runs, read.records, read.copyCalls, read.changes), mateRunsBudget)
	}
	for _, preview := range read.previews {
		svc, mark := preview.Service, preview.Mark
		run := mate.Run{Slot: mate.RunPreview, Repo: parts[mark.Part].repo, Part: mark.Part, Setup: parts[mark.Part].setup, Host: svc.Name,
			Change: mark.Number, Role: string(mark.Role), ServiceID: svc.ID}
		if svc.ActiveAppVersion != nil {
			run.AppVersionID = svc.ActiveAppVersion.ID
		}
		if record, ok := read.records[svc.ID]; ok && svc.ActiveAppVersion != nil && record.AppVersionID == svc.ActiveAppVersion.ID && record.Commit != "" {
			run.Commit = &record.Commit
		}
		read.versionPages(&run)
		old := before(run)
		if read.unplaced && old == nil {
			continue
		}
		run = read.served(run, &svc, old)
		if read.unplaced && run.Address != old.Address {
			run.Address = ""
		}
		if !svc.HasDeployedCode() {
			// Its address answers nothing until its first version runs.
			run.Address = ""
		}
		run.Listeners = httpListeners(svc.Ports, run.State)
		runs = append(runs, run)
	}
	for _, stage := range slices.Sorted(maps.Keys(parts)) {
		part := parts[stage]
		i := slices.IndexFunc(read.services, func(svc platform.ServiceStack) bool { return svc.Name == stage })
		if i < 0 {
			continue
		}
		svc := read.services[i]
		unborn := !svc.HasDeployedCode()
		run := mate.Run{Slot: mate.RunMain, Awaits: read.awaits, Repo: part.repo, Part: stage, Setup: part.setup, Host: stage, ServiceID: svc.ID,
			// A version zcp holds no pages of (versionPages) is unknown,
			// never undescribed.
			Pages: &links.ServicePages{State: links.StateUnknown}}
		if svc.ActiveAppVersion != nil {
			run.AppVersionID = svc.ActiveAppVersion.ID
		}
		if commit := read.builtFrom(read.names[svc.ID], part.repo, before(run)); commit != "" {
			run.Commit = &commit
		}
		read.versionPages(&run)
		run = read.served(run, &svc, before(run))
		// A stage with no code yet runs nothing, so it is said only while
		// its first version builds or after that version failed (a read
		// that leaves its versions unread keeps what was said): the merged
		// code is on its way to main, or did not get there. Its address
		// answers nothing until that version runs.
		if unborn && run.State != mate.RunBuilding && run.State != mate.RunFailed {
			continue
		}
		if unborn {
			run.Address = ""
		}
		if run.State == mate.RunFailed {
			run.FailedCommit = read.builtFrom(read.failures[svc.ID], part.repo, before(run))
			if old := before(run); run.FailedCommit == "" && read.unread[svc.ID] && old != nil && old.State == mate.RunFailed {
				run.FailedCommit = old.FailedCommit
			}
		}
		run.Listeners = httpListeners(svc.Ports, run.State)
		runs = append(runs, run)
	}
	return fitMateRuns(orderMateRuns(runs, read.records, read.copyCalls, read.changes), mateRunsBudget)
}

// builtFrom is the whole commit the version named name was built from, "" when
// zcp cannot tell: the name's own, or the commit a checkout's short name begins,
// among HQ's heads of repo and what the run before held.
func (r mateRunsRead) builtFrom(name, repo string, before *mate.Run) string {
	if commit := topology.AppVersionCommit(name); commit != "" {
		return commit
	}
	known := slices.Clone(r.heads[repo])
	if before != nil {
		if before.Commit != nil {
			known = append(known, *before.Commit)
		}
		known = append(known, before.FailedCommit)
	}
	i := slices.IndexFunc(known, func(commit string) bool { return topology.VersionBuiltFrom(name, commit) })
	if i < 0 {
		return ""
	}
	return known[i]
}

// shortNamed is whether a version read is named by a short commit, which only
// HQ's heads tell whole.
func (r mateRunsRead) shortNamed() bool {
	for _, names := range []map[string]string{r.names, r.failures} {
		for _, name := range names {
			if topology.VersionShortCommit(name) != "" {
				return true
			}
		}
	}
	return false
}

// mateReposFor reads the Mate's application and its repositories from the HQ
// of the container rt.
func mateReposFor(rt runtime.Info) func() hq.MateRead {
	return func() hq.MateRead { return hqIdentity(rt).ReadMate(hq.MatePartRepos) }
}

// mainHeads are the commits HQ names of each repository's main: the one its
// main's preview runs and main's own; none from a read HQ did not answer.
func mainHeads(read hq.MateRead) map[string][]string {
	repos, err := read.Repos()
	if err != nil {
		fmt.Fprintf(os.Stderr, "[zcp] read the commits HQ names of main: %v\n", err)
		return nil
	}
	heads := make(map[string][]string, len(repos))
	for _, repo := range repos {
		heads[repo.Name] = []string{repo.Stage()}
		if repo.MainHead != nil {
			heads[repo.Name] = append(heads[repo.Name], *repo.MainHead)
		}
	}
	return heads
}

// versionPages gives a preview's or main's preview's run the pages its active
// version was deployed with, read at the commit it runs. A version whose
// deploy zcp holds no pages of, or whose commit is not known, leaves run as it is.
func (r mateRunsRead) versionPages(run *mate.Run) {
	if run.Commit == nil || run.AppVersionID == "" {
		return
	}
	versions := r.pages[run.ServiceID]
	if i := slices.IndexFunc(versions, func(v ops.VersionPages) bool { return v.AppVersionID == run.AppVersionID }); i >= 0 {
		run.Pages, run.PagesAt = &versions[i].Pages, &mate.RunPagesAt{Commit: *run.Commit}
	}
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
// setup is the zeropsSetup its pages are stated for.
// poolID is the pool's service id as the pair records it, "" where it records none.
type mateRunPart struct{ repo, pool, poolID, dev, setup string }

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
			part.repo, part.setup = meta.HQ.Repo, stage.SetupName
			if meta.DevIsPool() {
				part.pool, part.poolID = meta.Hostname, meta.DevPool.ServiceID
			} else {
				part.dev = meta.Hostname
			}
			parts[stage.Hostname] = part
		}
	}
	return parts
}

// poolSleep is each part pool that sleeps, wakes or goes to sleep, by
// hostname: waking while it starts, asleep while it is stopped, unknown while
// it stops (docs/spec-mate.md §2.8f). Any other pool's copies speak for
// themselves. With Zerops unread, none: mateRunsOf keeps the copies' stored
// sleep.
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
		switch word, work := svc.Status.Stands(), ops.ServiceWork(r.processes, svc.ID); {
		case word == platform.RunGone:
		case word == platform.RunStarting, work == platform.WorkStart:
			sleep[part.pool] = mate.RunWaking
		case word == platform.RunStopped:
			sleep[part.pool] = mate.RunAsleep
		case word == platform.RunStopping, work == platform.WorkStop:
			sleep[part.pool] = mate.RunUnknown
		}
	}
	return sleep
}

// mateDevRuns are the copies holding a branch other than main: leases and
// classic dev services. A copy's state follows its copy state, and its
// address is its running preview server's, except that a lease of a pool that
// sleeps or wakes (poolSleep) takes the pool's state and the address its
// preview server last served. Its service is the pool's or the dev service's
// in ids (by hostname), its listeners its named dev servers', and its commit
// and pages its checkout's last read (devCheckout). A copy zcp holds for a
// Draft's caller is the caller's, of the change its branch serves in zcp's
// change ledger (changes; none while the branch has no change).
func mateDevRuns(copies *mate.CopyStatus, parts map[string]mateRunPart, poolSleep map[string]string, ids map[string]string, changes []workflow.HQChange) []mate.Run {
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
		run := mate.Run{Slot: mate.RunDev, Repo: part.repo, Part: stage, Setup: part.setup, Host: lease.Alias, Branch: lease.Branch,
			State: devRunState(lease.State), Address: devRunAddress(lease.State, lease.DevServers),
			ServiceID: ids[lease.Pool], AcquiredAt: lease.AcquiredAt}
		if lease.Caller {
			// HQ refuses a whole report that names a caller of no change.
			if i := slices.IndexFunc(changes, func(c workflow.HQChange) bool { return c.Branch == lease.Branch }); i >= 0 {
				run.Role = string(topology.PreviewCaller)
				run.Change = changes[i].Number
			}
		}
		if sleep, ok := poolSleep[lease.Pool]; ok {
			run.State, run.Address = sleep, servedAddress(lease.DevServers)
		}
		run.Listeners = devListeners(run.State, lease.DevServers)
		devCheckout(&run, lease.Checkout, part.setup)
		runs = append(runs, run)
	}
	for _, dev := range copies.DevServices {
		stage, part, ok := partOf(func(p mateRunPart) bool { return p.dev == dev.Hostname })
		if !ok || dev.Branch == nil || *dev.Branch == "" || *dev.Branch == leaseMainBranch {
			continue
		}
		run := mate.Run{Slot: mate.RunDev, Repo: part.repo, Part: stage, Setup: part.setup, Host: dev.Hostname, Branch: *dev.Branch,
			State: devRunState(dev.State), Address: devRunAddress(dev.State, dev.DevServers), ServiceID: ids[dev.Hostname]}
		run.Listeners = devListeners(run.State, dev.DevServers)
		devCheckout(&run, dev.Checkout, part.setup)
		runs = append(runs, run)
	}
	return runs
}

// devCheckout gives a dev run its checkout's commit and the pages its file
// states for setup, read at that commit and marked dirty where the worktree
// differed. A checkout never read says nothing; a file not read whole, an
// unborn branch or a part with no setup are unknown pages, never undescribed.
func devCheckout(run *mate.Run, checkout *mate.CopyCheckout, setup string) {
	if checkout == nil {
		return
	}
	if checkout.Commit != "" {
		commit := checkout.Commit
		run.Commit = &commit
	}
	if checkout.LinksUnread || checkout.Commit == "" || setup == "" {
		run.Pages = &links.ServicePages{State: links.StateUnknown}
		return
	}
	text := ""
	if checkout.Links != nil {
		text = *checkout.Links
	}
	pages := links.Project(links.Parse([]byte(text)), setup)
	run.Pages, run.PagesAt = &pages, &mate.RunPagesAt{Commit: checkout.Commit, Dirty: checkout.Dirty}
}

// devListeners are a copy's named dev servers' ports as the run's listeners:
// each server's own state, except that one the supervisor last read running
// stands as the run does while the run does not run (its pool asleep,
// waking or unknown). Servers never read say nothing.
func devListeners(runState string, servers *[]topology.DevServerState) *[]mate.RunListener {
	if servers == nil {
		return nil
	}
	listeners := []mate.RunListener{}
	for _, server := range *servers {
		if server.Port <= 0 {
			continue
		}
		state := devServerRunState(server.Status)
		if state == mate.RunRunning && runState != mate.RunRunning {
			state = runState
		}
		listeners = append(listeners, mate.RunListener{Server: server.Name, Port: server.Port, State: state})
	}
	return &listeners
}

// devServerRunState is a dev server's supervisor status as a run's state.
func devServerRunState(status string) string {
	switch devsup.Status(status) {
	case devsup.StatusRunning:
		return mate.RunRunning
	case devsup.StatusStarting:
		return mate.RunBuilding
	case devsup.StatusStopped:
		return mate.RunAsleep
	case devsup.StatusCrashed:
		return mate.RunFailed
	}
	return mate.RunUnknown
}

// copyServers are the dev servers the copies hold for host.
func copyServers(copies *mate.CopyStatus, host string) *[]topology.DevServerState {
	if copies == nil {
		return nil
	}
	for _, lease := range copies.Leases {
		if lease.Alias == host {
			return lease.DevServers
		}
	}
	for _, dev := range copies.DevServices {
		if dev.Hostname == host {
			return dev.DevServers
		}
	}
	return nil
}

// httpListeners are a preview's or main's preview's HTTP-scheme ports, each
// standing as the run does.
func httpListeners(ports []platform.Port, state string) *[]mate.RunListener {
	listeners := []mate.RunListener{}
	for _, port := range ports {
		if ops.IsHTTPScheme(port) {
			listeners = append(listeners, mate.RunListener{Port: port.Port, State: state})
		}
	}
	return &listeners
}

// mateRunsBudget is the most the runs value takes encoded: the Mate server
// relays it in a frame of 64 KiB with its envelope.
const mateRunsBudget = 48 << 10

// fitMateRuns keeps runs within budget encoded by leaving out pages, the
// largest first, as unknown: identities, states and commits always stay.
func fitMateRuns(runs []mate.Run, budget int) []mate.Run {
	size := func(v any) int {
		raw, err := json.Marshal(v)
		if err != nil {
			return 0 // runs and pages are plain values: never so
		}
		return len(raw)
	}
	for total := size(runs); total > budget; {
		largest, at := -1, 0
		for i, run := range runs {
			if run.Pages == nil || run.Pages.State == links.StateUnknown {
				continue
			}
			if n := size(run.Pages); n > at {
				largest, at = i, n
			}
		}
		if largest < 0 {
			return runs
		}
		runs[largest].Pages, runs[largest].PagesAt = &links.ServicePages{State: links.StateUnknown}, nil
		total = size(runs)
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
// version process runs on it, waking while it starts, asleep while it is
// stopped, failed while its newest version failed, running while Zerops says
// that its code runs, unknown otherwise. While its versions are unread, a
// failure is the word of the run before.
func (r mateRunsRead) stateOf(svc *platform.ServiceStack, before *mate.Run) string {
	work := ops.ServiceWork(r.processes, svc.ID)
	word := svc.Runs(work)
	failed := r.failed[svc.ID]
	if r.unread[svc.ID] {
		failed = before != nil && before.State == mate.RunFailed
	}
	switch {
	case slices.ContainsFunc(r.processes, func(p platform.Process) bool { return ops.IsStageVersionProcess(p, svc.ID) }):
		return mate.RunBuilding
	case word == platform.RunStarting && (work == platform.WorkStart || svc.HasDeployedCode()):
		return mate.RunWaking
	case word == platform.RunStopped:
		return mate.RunAsleep
	case failed:
		return mate.RunFailed
	case word == platform.RunRunning:
		return mate.RunRunning
	}
	return mate.RunUnknown
}

// orderMateRuns groups runs by slot, then by the change they serve (a
// preview by its change; a copy by the change the ledger keeps on its branch,
// else by repository and branch; a main's preview by repository). In a
// change's group its entry parts come first: each run serving HTTP (it has a
// listener) whose part no other run of the group calls, as the previews'
// records and the Draft's lease records (copyCalls, by alias) keep the calls;
// then a part before every part it calls, else by host.
func orderMateRuns(runs []mate.Run, records map[string]ops.PreviewRecord, copyCalls map[string][]string, changes []workflow.HQChange) []mate.Run {
	callsOf := func(run mate.Run) []string {
		if run.Slot == mate.RunDev {
			return copyCalls[run.Host]
		}
		return records[run.ServiceID].Calls
	}
	calls := map[string][]string{}
	for _, record := range records {
		calls[record.Part] = append(calls[record.Part], record.Calls...)
	}
	for _, run := range runs {
		if run.Slot == mate.RunDev {
			calls[run.Part] = append(calls[run.Part], callsOf(run)...)
		}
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
	changeOf := func(run mate.Run) int {
		if run.Slot == mate.RunDev && run.Change == 0 && run.Branch != "" {
			if i := slices.IndexFunc(changes, func(c workflow.HQChange) bool { return c.Branch == run.Branch }); i >= 0 {
				return changes[i].Number
			}
		}
		if run.Slot == mate.RunMain {
			return 0
		}
		return run.Change
	}
	group := func(run mate.Run) string {
		if number := changeOf(run); number > 0 {
			return fmt.Sprintf("#%09d", number)
		}
		if run.Slot == mate.RunDev {
			return run.Repo + "\x00" + run.Branch
		}
		return run.Repo
	}
	// called is, per group, each part another run of the group calls.
	called := map[string]map[string]bool{}
	for _, run := range runs {
		if run.Slot == mate.RunMain {
			continue
		}
		g := group(run)
		for _, part := range callsOf(run) {
			if part == run.Part {
				continue
			}
			if called[g] == nil {
				called[g] = map[string]bool{}
			}
			called[g][part] = true
		}
	}
	entry := func(run mate.Run) int {
		if changeOf(run) > 0 && run.Listeners != nil && len(*run.Listeners) > 0 && !called[group(run)][run.Part] {
			return 0
		}
		return 1
	}
	slot := map[string]int{mate.RunDev: 0, mate.RunPreview: 1, mate.RunMain: 2}
	slices.SortStableFunc(runs, func(a, b mate.Run) int {
		return cmp.Or(cmp.Compare(slot[a.Slot], slot[b.Slot]), cmp.Compare(group(a), group(b)),
			cmp.Compare(entry(a), entry(b)), cmp.Compare(callers[a.Part], callers[b.Part]), cmp.Compare(a.Host, b.Host))
	})
	return runs
}

// draftCopyCalls are, by alias, the calls each lease record keeps; none
// where the records cannot be read, so the copies keep their host order.
func draftCopyCalls(stateDir string) map[string][]string {
	leases, err := ops.LeaseBranches(stateDir)
	if err != nil {
		return nil
	}
	calls := map[string][]string{}
	for _, lease := range leases {
		if len(lease.Calls) > 0 {
			calls[lease.Alias] = lease.Calls
		}
	}
	return calls
}

// mateRuns reads and publishes the runs value.
type mateRuns struct {
	client                          platform.Client
	unread                          error // why client cannot read
	projectID, stateDir, statusPath string
	log                             func(string)
	// repos reads the Mate's application, whose previews alone are published
	// (ownPreview), and the commits HQ names of each main (mainHeads); nil for
	// a publish that asks HQ nothing.
	repos  func() hq.MateRead
	launch bool // the launch's first publish: the value stored is the previous launch's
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
			read.failed[svc.ID] = newest.Status.Failed() || newest.Status.Cancelled()
			if read.failed[svc.ID] {
				failedID = newest.ID
			}
		}
		// A name that could not be read is left out: the value says no
		// commit then, and the next read brings it.
		names := ops.NewVersionNames(p.client, p.projectID, &svc, read.processes)
		if active := svc.ActiveAppVersion; active != nil {
			running, _ := names.Of(ctx, active.ID)
			read.names[svc.ID] = running.Name
		}
		if failedID != "" {
			failed, _ := names.Of(ctx, failedID)
			read.failures[svc.ID] = failed.Name
		}
	}
}

// mateRunsPublishBound bounds one publish, which reads the project and then
// each service's app versions: a request is bounded by
// platform.DefaultAPITimeout, and a project of a few dozen services at the
// measured read p99 (0.25 s) fits well inside 30 s.
const mateRunsPublishBound = 30 * time.Second

// publish reads and publishes the runs value with one read. Its failure is
// only logged.
func (p mateRuns) publish(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, mateRunsPublishBound)
	defer cancel()
	var zerops mateRunsRead
	app := ""
	readZerops := func(ctx context.Context) {
		zerops.metas, _ = workflow.ListServiceMetas(p.stateDir)
		p.read(ctx, &zerops)
		if zerops.err != nil {
			fmt.Fprintf(os.Stderr, "[zcp] read what runs: %v\n", zerops.err)
		}
		zerops.unplaced = true
		if p.repos == nil || len(zerops.previews) == 0 && !zerops.shortNamed() {
			return
		}
		answer := p.repos()
		zerops.heads = mainHeads(answer)
		placed, err := placedIn(answer)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[zcp] read which application's previews run: %v\n", err)
			return
		}
		app, zerops.unplaced = placed, false
	}
	if err := ops.PublishMateRuns(ctx, p.stateDir, p.statusPath, readZerops, func(_ context.Context, copies *mate.CopyStatus, stored []mate.Run) []mate.Run {
		read := zerops
		hosts, err := awaitedPermissions(p.stateDir)
		if err != nil {
			p.log(err.Error())
			return nil
		}
		read.awaits = hosts
		read.copies = copies
		read.metas, _ = workflow.ListServiceMetas(p.stateDir)
		read.records, _ = ops.ReadPreviewRecords(p.stateDir)
		read.pages, _ = ops.ReadVersionPages(p.stateDir)
		read.changes, _ = workflow.ListHQChanges(p.stateDir)
		if !read.unplaced {
			read.previews = slices.DeleteFunc(slices.Clone(read.previews), func(preview ops.PreviewService) bool { return !ownPreview(read.changes, app, preview) })
		}
		read.copyCalls = draftCopyCalls(p.stateDir)
		read.launch = p.launch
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

// A permission change need not cause a Zerops event.
func publishServiceWait(ctx context.Context, stateDir string) {
	err := ops.PublishMateRuns(ctx, stateDir, mate.StatusFilePath(), nil, func(_ context.Context, _ *mate.CopyStatus, stored []mate.Run) []mate.Run {
		hosts, err := awaitedPermissions(stateDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[zcp] %v\n", err)
			return nil
		}
		runs := slices.Clone(stored)
		for i := range runs {
			if runs[i].Slot == mate.RunMain {
				runs[i].Awaits = hosts
			}
		}
		return fitMateRuns(runs, mateRunsBudget)
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "[zcp] publish awaited services: %v\n", err)
	}
}

// errZeropsNotAsked is the Zerops part of a dev portion's composition: not
// read, so every run but the copies' keeps what the value held.
var errZeropsNotAsked = errors.New("composing the copies' runs only")

// publishMateDevRuns composes the dev portion of the runs value again from
// the copies of the same update of the status file, with no network read: the
// previews and main's previews stay as the value held them, a copy's pool
// sleep and service as its run before held them. A value never published is
// left for the launch's publish. heard is when each copy last changed its
// state, by lease and acquisition, as the last published composition saw it: a
// failed write leaves it, so the next one hears the same news. Its failure is
// the caller's to log.
func publishMateDevRuns(ctx context.Context, stateDir, statusPath string, heard map[string]string) error {
	said := map[string]string{}
	if err := ops.PublishMateRuns(ctx, stateDir, statusPath, nil, func(_ context.Context, copies *mate.CopyStatus, stored []mate.Run) []mate.Run {
		if stored == nil {
			return nil
		}
		read := mateRunsRead{copies: copies, err: errZeropsNotAsked, replayed: map[string]bool{}}
		if copies != nil {
			for _, lease := range copies.Leases {
				key := lease.Alias + " " + lease.AcquiredAt
				read.replayed[lease.Alias] = lease.StateAt != "" && heard[key] == lease.StateAt
				said[key] = lease.StateAt
			}
		}
		read.metas, _ = workflow.ListServiceMetas(stateDir)
		read.records, _ = ops.ReadPreviewRecords(stateDir)
		read.changes, _ = workflow.ListHQChanges(stateDir)
		read.copyCalls = draftCopyCalls(stateDir)
		runs := mateRunsOf(read, stored)
		if runs == nil {
			runs = []mate.Run{}
		}
		return runs
	}); err != nil {
		return fmt.Errorf("publish the copies' runs: %w", err)
	}
	maps.Copy(heard, said)
	return nil
}

// forgotten is the previous launch's value as the launch's first publish
// holds it: no fact of this launch, so each run is unknown with no address,
// no commit and no failed commit (a run names one only while it is failed).
func forgotten(stored []mate.Run) []mate.Run {
	runs := slices.Clone(stored)
	for i := range runs {
		runs[i].State, runs[i].Address, runs[i].Commit = mate.RunUnknown, "", nil
		runs[i].AppVersionID, runs[i].Listeners, runs[i].FailedCommit = "", nil, ""
		if runs[i].Pages != nil {
			runs[i].Pages, runs[i].PagesAt = &links.ServicePages{State: links.StateUnknown}, nil
		}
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
		repos: mateReposFor(rt),
		log:   func(line string) { fmt.Fprintf(os.Stderr, "[zcp] %s\n", line) }}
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
	// The launch's own publish asks HQ nothing: HQ may take longer to answer
	// than that publish has.
	p.launch, p.repos = false, mateReposFor(rt)
	go func() {
		// Reads on pushes alone, without a wait's own clock: the keeper's
		// value heals at the next connect, and a fleet's keepers reading every
		// few seconds would load Zerops for as long as the Mates live.
		p.keep(ctx, watch.ProjectPushes(apiHost, liveKey, client.CurrentOrg))
	}()
}
