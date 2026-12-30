package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// MatePreviewRequest identifies the copy whose Draft is being opened.
type MatePreviewRequest struct {
	Lease, AcquiredAt, Service, Branch string
}

// MatePreviewAnswer is the on-demand answer to the Mate, not an observation
// stored in its status file.
type MatePreviewAnswer struct {
	Status string `json:"status"`
	URL    string `json:"url,omitempty"`
	Reason string `json:"reason,omitempty"`
}

const previewDraftEnded = "draft ended"

func previewFailure(reason string) MatePreviewAnswer {
	return MatePreviewAnswer{Status: "failed", Reason: reason}
}

// EnsureMatePreview starts the copy's preview server if needed and answers
// only after the supervisor reports it running at a browser address.
func EnsureMatePreview(ctx context.Context, d ops.LeaseDeps, httpClient ops.HTTPDoer, req MatePreviewRequest) MatePreviewAnswer {
	if req.Branch == "" || (req.Lease == "") == (req.Service == "") || (req.Lease != "" && req.AcquiredAt == "") || (req.Service != "" && req.AcquiredAt != "") {
		return previewFailure("invalid draft identity")
	}
	host := req.Service
	if req.Lease != "" {
		host = req.Lease
	}
	root := supervisorRoot(d.StateDir, host)
	if root == "" {
		root = ops.DevRepoRoot
	}
	lease, reason := previewCopy(ctx, d, req, host, root)
	if reason != "" {
		return previewFailure(reason)
	}
	ds, err := ops.ReadDevServers(ctx, d.SSH, host, root)
	reportPreviewCopy(ctx, d, req, lease, host, ds)
	var noSupervisor *ops.NoSupervisorError
	noSupervisorForLease := req.Lease != "" && ds != nil && errors.As(err, &noSupervisor)
	if ds == nil || ds.DeclarationErr != nil || (err != nil && !noSupervisorForLease) {
		return previewFailure("could not read the draft's preview server")
	}
	ds.Service = lease.Pool
	server, ok := ds.Declared.PreviewForPool(lease.Pool)
	if !ok {
		return previewFailure("no preview server is declared for this draft")
	}
	state := ds.State.Servers[server.Name]
	address := ""
	started := false
	result := &ops.DevServerResult{Hostname: host, Name: server.Name, Pool: lease.Pool, Port: server.Port,
		PreviewPort: state.PreviewPort, Running: state.Status == devsup.StatusRunning, Read: ds}
	if !result.Running {
		if _, reason = previewCopy(ctx, d, req, host, root); reason != "" {
			return previewFailure(reason)
		}
		started = true
		if state.Status == devsup.StatusStarting && ds.Supervisor.Supports(devsup.CapabilityWait) {
			started = false
			result, reason, err = awaitPreviewServer(ctx, d, req, ds, server, lease.Pool, root)
		} else {
			result, err = ops.ExecuteDevServer(ctx, d.SSH, d.Client, d.ProjectID, ops.DevServerParams{
				Action: "start", Hostname: host, Name: server.Name, Root: root, StateDir: d.StateDir,
				PoolParts: poolParts(d.StateDir), WaitSeconds: int(devsup.ListenWait / time.Second),
			})
			if err == nil && !result.Running && result.Reason == string(devsup.StatusStarting) && result.Read != nil && result.Read.Supervisor.Supports(devsup.CapabilityWait) {
				if _, reason = previewCopy(ctx, d, req, host, root); reason != "" {
					return previewFailure(reason)
				}
				result, reason, err = awaitPreviewServer(ctx, d, req, result.Read, server, lease.Pool, root)
			}
		}
		if result != nil {
			reportPreviewCopy(ctx, d, req, lease, host, result.Read)
		}
		if reason != "" {
			return previewFailure(reason)
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return previewFailure("preview server did not start in time")
		}
		if _, reason = previewCopy(ctx, d, req, host, root); reason != "" {
			return previewFailure(reason)
		}
		if err != nil {
			return previewFailure("could not start the draft's preview server")
		}
		if !result.Running {
			if result.Reason == string(devsup.StatusStarting) {
				return previewFailure("preview server did not start in time")
			}
			if result.Reason != "" {
				return previewFailure("preview server: " + strings.Join(strings.Fields(strings.ReplaceAll(result.Reason, "_", " ")), " "))
			}
			return previewFailure("preview server did not start")
		}
		if result.Reason == ops.ReasonLoopbackOnly {
			return previewFailure("preview server listens only on loopback")
		}
	}
	current, ok := result.Read.Declared.PreviewForPool(lease.Pool)
	if result.Read.DeclarationErr != nil || !ok || current.Name != server.Name || current.Port != server.Port {
		return previewFailure("the draft's preview server changed while opening")
	}
	if result.Read.LoopbackOnly[current.Port] {
		return previewFailure("preview server listens only on loopback")
	}
	if started {
		access := ensureDevServerPublicAccess(ctx, d.Client, httpClient, d.ProjectID, d.StateDir, host, result)
		result.PreviewURL = access.SubdomainURL
		address = access.SubdomainURL
	}
	if address == "" {
		for _, observed := range ops.DevServerStates(ctx, d.Client, d.ProjectID, result) {
			if observed.Name == server.Name && observed.URL != "" {
				address = observed.URL
				break
			}
		}
	}
	if address == "" {
		return previewFailure("the draft's preview address is unavailable")
	}
	if _, reason = previewCopy(ctx, d, req, host, root); reason != "" {
		return previewFailure(reason)
	}
	return MatePreviewAnswer{Status: "running", URL: address}
}

func reportPreviewCopy(ctx context.Context, d ops.LeaseDeps, req MatePreviewRequest, lease ops.LeaseTargetInfo, host string, read *ops.DevServers) {
	if !runtime.DetectFrom(mate.LiveLookup(mate.LiveEnvStorePath)).MateEnabled {
		return
	}
	target := ops.MateCopyTarget{Hostname: host}
	if req.Lease != "" {
		target.Pool, target.Branch, target.AcquiredAt = lease.Pool, req.Branch, req.AcquiredAt
	}
	if err := ops.ReportMateCopy(ctx, d, mate.StatusFilePath(), target, read); err != nil {
		logMateCopyError("report preview copy", err)
	}
}

// awaitPreviewServer uses the supervisor's existing start receipt, then reads
// the listener and address facts that can have changed while it waited.
func awaitPreviewServer(ctx context.Context, d ops.LeaseDeps, req MatePreviewRequest, ds *ops.DevServers, server devsup.Server, pool, root string) (*ops.DevServerResult, string, error) {
	if err := ops.WaitDevServer(ctx, d.SSH, ds, server.Name, int(devsup.ListenWait/time.Second)); err != nil {
		return nil, "", fmt.Errorf("wait for preview server: %w", err)
	}
	if _, reason := previewCopy(ctx, d, req, ds.Hostname, root); reason != "" {
		return nil, reason, nil
	}
	ds, err := ops.ReadDevServers(ctx, d.SSH, ds.Hostname, root)
	if err != nil {
		return nil, "", fmt.Errorf("read waited preview server: %w", err)
	}
	ds.Service = pool
	state := ds.State.Servers[server.Name]
	reason := ""
	if state.Status != devsup.StatusRunning {
		reason = string(state.Status)
	}
	return &ops.DevServerResult{Hostname: ds.Hostname, Name: server.Name, Pool: pool, Port: server.Port,
		PreviewPort: state.PreviewPort, Running: state.Status == devsup.StatusRunning, Reason: reason, Read: ds}, "", nil
}

func previewLeaseMatches(lease ops.LeaseTargetInfo, req MatePreviewRequest) bool {
	return lease.AcquiredAt == req.AcquiredAt && lease.Branch == req.Branch
}

// previewCopy checks the identity at each boundary where the call could
// reach a copy or hand its address back after a wait. A parked lease is woken
// as `zerops_lease action=unpark` wakes it (DP-28), never refused for being
// asleep, and checked again.
func previewCopy(ctx context.Context, d ops.LeaseDeps, req MatePreviewRequest, host, root string) (ops.LeaseTargetInfo, string) {
	if req.Lease != "" {
		lease, ok, err := ops.LeaseTarget(d.StateDir, host)
		if err != nil {
			return lease, "could not read the draft's lease"
		}
		if !ok || !previewLeaseMatches(lease, req) {
			return lease, previewDraftEnded
		}
		if err := ops.WakeLeasePool(ctx, d, host); err != nil {
			return lease, "could not wake the draft's pool: " + strings.Join(strings.Fields(err.Error()), " ")
		}
		for woken := false; ; woken = true {
			lease, ok, err = ops.LeaseTargetChecked(ctx, d, host, "opened")
			if ops.IsLeaseLost(err) {
				return lease, previewDraftEnded
			}
			if err != nil {
				return lease, "could not verify the draft's lease"
			}
			if !ok || !previewLeaseMatches(lease, req) {
				return lease, previewDraftEnded
			}
			if !lease.Parked {
				return lease, ""
			}
			if woken {
				return lease, "the draft's container did not wake"
			}
			if _, err := ops.LeaseUnpark(ctx, d, host); err != nil {
				return lease, "could not wake the draft's container: " + strings.Join(strings.Fields(err.Error()), " ")
			}
		}
	}
	meta, err := workflow.FindServiceMeta(d.StateDir, host)
	if err != nil {
		return ops.LeaseTargetInfo{}, "could not read the draft's service"
	}
	if meta == nil || !meta.HasStage() || meta.DevPool != nil {
		return ops.LeaseTargetInfo{}, previewDraftEnded
	}
	_, branch, _, err := ops.ReadEditHead(ctx, d.SSH, host, root)
	if err != nil {
		return ops.LeaseTargetInfo{}, "could not read the draft's branch"
	}
	if branch != req.Branch {
		return ops.LeaseTargetInfo{}, previewDraftEnded
	}
	return ops.LeaseTargetInfo{}, ""
}

// KeepMateCopies keeps the Mate-wide projection beside the supervised server.
// File replacement is the event; only a copy whose state is unknown, or a
// classic dev service no supervisor runs (no wait answers for it), is read
// again on a timer (readUnknown), never a liveness check of a supervised one.
func KeepMateCopies(ctx context.Context, env func() func(string) string, statusPath string, log func(string)) {
	rt := runtime.DetectFrom(env())
	if !rt.InContainer || !rt.MateEnabled {
		return
	}
	stateDir := runtime.ContainerStateDir
	servicesDir := filepath.Join(stateDir, "services")
	deps := liveDevGitDeps(env, log)
	keepCopyWatch(ctx, log, func() (bool, string) {
		if err := os.MkdirAll(servicesDir, 0o755); err != nil {
			return false, "copy observer cannot open service metadata"
		}
		watcher, err := fsnotify.NewWatcher()
		if err != nil {
			return false, "copy observer cannot watch service metadata"
		}
		defer watcher.Close()
		if err := watcher.Add(servicesDir); err != nil {
			return false, "copy observer cannot watch service metadata"
		}
		round, cancel := context.WithCancel(ctx)
		defer cancel()
		changed, err := hq.WatchReplacedFile(round, statusPath)
		if err != nil {
			return false, "copy observer cannot watch Mate status"
		}
		defer func() {
			cancel()
			for range changed {
			}
		}()
		return observeMateCopies(round, stateDir, statusPath, log, deps, watcher, changed)
	})
}

func keepCopyWatch(ctx context.Context, log func(string), watch func() (bool, string)) {
	delay := time.Second
	for ctx.Err() == nil {
		delivered, reason := watch()
		if ctx.Err() != nil {
			return
		}
		log(reason)
		if delivered {
			delay = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
			delay = min(2*delay, time.Minute)
		}
	}
}

func observeMateCopies(ctx context.Context, stateDir, statusPath string, log func(string), deps func(context.Context) (devGitDeps, bool), watcher *fsnotify.Watcher, changed <-chan struct{}) (bool, string) {
	bootAt := time.Now().UTC()
	if err := ops.MarkMateCopiesUnknown(statusPath, bootAt); err != nil {
		log("copy observer cannot mark its lost links")
	}
	if err := ops.PublishMateLeasesAtBoot(stateDir, statusPath, bootAt); err != nil {
		log("copy observer cannot publish leases")
	}
	if err := reconcileMateDevServicesAtBoot(stateDir, statusPath, bootAt); err != nil {
		log("copy observer cannot publish development services")
	}
	o := &mateCopyObserver{stateDir: stateDir, statusPath: statusPath, log: log,
		deps: deps, ssh: platform.NewSystemSSHDeployer(),
		done: make(chan mateCopyWaited, 64), scanDone: make(chan struct{}, 1), runs: make(chan struct{}, 1),
		active: map[mateCopyWaitKey]mateCopyActive{}, seen: map[mateCopyWaitKey]string{},
		checkoutRead: map[mateCopyWaitKey]bool{}}
	ctx, cancel := context.WithCancel(ctx)
	defer o.workers.Wait()
	defer cancel()
	o.workers.Go(func() { o.keepMateDevRuns(ctx) })
	o.observe(ctx)
	return o.run(ctx, watcher, changed)
}

// keepMateDevRuns composes the dev portion of the runs value again at each
// ask, one at a time beside the observer's loop: every replacement of the
// status file asks, so a save, a dev server's start or stop, a park, a wake or
// a release changes the copies' runs with no Zerops event (docs/spec-mate.md
// §1.0a). Its own write asks once more and writes nothing.
func (o *mateCopyObserver) keepMateDevRuns(ctx context.Context) {
	heard := map[string]string{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-o.runs:
			if err := publishMateDevRuns(ctx, o.stateDir, o.statusPath, heard); err != nil {
				o.log("copy observer cannot publish the copies' runs")
			}
		}
	}
}

type mateCopyWaitKey struct{ host, acquired, branch string }
type mateCopyWaited struct {
	key    mateCopyWaitKey
	target ops.MateCopyTarget
	// reread: target holds no wait (ops.ErrNoSupervisorWait); its look
	// reads it again.
	reread bool
}

// mateCopyActive is a copy's held wait, or with read its reads while unknown.
type mateCopyActive struct {
	at     string
	read   bool
	cancel context.CancelFunc
}

// Only run's goroutine changes active and the scan flags.
type mateCopyObserver struct {
	workers              sync.WaitGroup
	stateDir, statusPath string
	log                  func(string)
	deps                 func(context.Context) (devGitDeps, bool)
	ssh                  ops.SSHDeployer
	done                 chan mateCopyWaited
	scanDone             chan struct{}
	// runs asks the runs keeper (keepMateDevRuns) to compose the dev
	// portion again; one pending ask stands for any number.
	runs                chan struct{}
	active              map[mateCopyWaitKey]mateCopyActive
	seen                map[mateCopyWaitKey]string
	checkoutRead        map[mateCopyWaitKey]bool
	scanning, scanAgain bool
}

func (o *mateCopyObserver) run(ctx context.Context, watcher *fsnotify.Watcher, changed <-chan struct{}) (delivered bool, reason string) {
	defer func() {
		for _, active := range o.active {
			active.cancel()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return delivered, ""
		case _, ok := <-changed:
			if !ok {
				return delivered, "copy observer lost its status watch"
			}
			delivered = true
			o.observe(ctx)
		case event, ok := <-watcher.Events:
			if !ok || (event.Name == filepath.Join(o.stateDir, "services") && event.Op&(fsnotify.Remove|fsnotify.Rename) != 0) {
				return delivered, "copy observer lost its service metadata watch"
			}
			delivered = true
			if filepath.Ext(event.Name) == ".json" && event.Op&(fsnotify.Create|fsnotify.Rename|fsnotify.Remove|fsnotify.Write) != 0 {
				o.refresh(ctx)
			}
		case _, ok := <-watcher.Errors:
			if !ok {
				return delivered, "copy observer lost its service metadata watch"
			}
			o.log("copy observer service metadata watch lost events")
			o.refresh(ctx)
		case result := <-o.done:
			o.finishWait(ctx, result)
		case <-o.scanDone:
			o.scanning = false
			if o.scanAgain {
				o.scanAgain = false
				o.scan(ctx)
			}
		}
	}
}

func (o *mateCopyObserver) finishWait(ctx context.Context, result mateCopyWaited) {
	delete(o.active, result.key)
	switch {
	case result.reread:
		// Nothing reports its app's stop: its look after copyRereadEvery does.
		o.startRead(ctx, result.key, result.target, len(copyRereads))
	case result.target.State != "":
		if d, ok := o.deps(ctx); ok {
			o.startWait(ctx, result.key, result.target, d)
		}
	}
	o.observe(ctx)
}

func (o *mateCopyObserver) refresh(ctx context.Context) {
	if err := reconcileMateDevServices(o.stateDir, o.statusPath); err != nil {
		o.log("copy observer cannot publish development services")
		return
	}
	o.scan(ctx)
}

func (o *mateCopyObserver) scan(ctx context.Context) {
	if o.scanning {
		o.scanAgain = true
		return
	}
	o.scanning = true
	d, _ := o.deps(ctx)
	o.workers.Go(func() {
		lookMateDevServices(ctx, o.stateDir, o.statusPath, o.ssh, d.client, d.rt.ProjectID, o.log)
		select {
		case o.scanDone <- struct{}{}:
		case <-ctx.Done():
		}
	})
}

// readUnknown reads an unknown copy until observe sees it leave unknown and
// cancels: at once, then after each pause of copyRereads, then every
// copyRereadEvery; from reads past the pauses of a copy just read (a classic
// dev service no supervisor runs, which holds no wait). A read that fails, or one the platform client is not yet
// built for, leaves the copy unknown for the next. The cancel ends only the
// pause: a read runs to its end, since its own state report is what makes
// observe cancel, and a lease's servers and address are read after it.
func (o *mateCopyObserver) readUnknown(ctx context.Context, target ops.MateCopyTarget, from int) {
	stop := ctx.Done()
	ctx = context.WithoutCancel(ctx)
	for reads := from; ; reads++ {
		select {
		case <-stop:
			return
		case <-time.After(copyRereadAfter(reads)):
		}
		d, ok := o.deps(ctx)
		if !ok {
			continue
		}
		if target.Pool == "" {
			lookMateDevService(ctx, o.stateDir, o.statusPath, d.ssh, d.client, d.rt.ProjectID, target.Hostname, o.log)
			continue
		}
		o.readLease(ctx, LeaseDepsFor(d.client, d.rt.ProjectID, o.stateDir, d.swarm, nil, d.ssh, d.rt), target)
	}
}

// copyRereads are the pauses before an unknown copy's second, third and
// fourth reads; copyRereadEvery is the pause before each later one.
var copyRereads = [...]time.Duration{0, 10 * time.Second, 30 * time.Second, 90 * time.Second}

const copyRereadEvery = 5 * time.Minute

func copyRereadAfter(reads int) time.Duration {
	if reads < len(copyRereads) {
		return copyRereads[reads]
	}
	return copyRereadEvery
}

// readLease reads a held lease the copies hold as unknown: whether it is still
// the acquisition target names, parked, or its supervisor's state and servers.
func (o *mateCopyObserver) readLease(ctx context.Context, d ops.LeaseDeps, target ops.MateCopyTarget) {
	info, exists, checkErr := ops.LeaseTargetChecked(ctx, d, target.Hostname, "observed")
	if _, asleep := ops.PoolAsleep(checkErr); asleep {
		// Its pool sleeps: the copy is parked, also when the sleep's
		// own record of it was cut by zcp's exit (docs/spec-mate.md
		// §2.8f).
		checkErr = nil
		info.Parked = true
	}
	if checkErr != nil {
		// The copy stays unknown until a later read: say why this one failed.
		o.log(fmt.Sprintf("copy observer cannot read lease %s: %v", target.Hostname, checkErr))
		return
	}
	if !exists || info.AcquiredAt != target.AcquiredAt || info.Branch != target.Branch {
		return
	}
	if info.Parked {
		if err := ops.StoreMateCopyEvent(o.stateDir, o.statusPath, target, mate.CopyEvent{Kind: mate.CopyPark}, time.Now().UTC(), ""); err != nil {
			o.log("copy observer cannot store parked lease")
		}
		return
	}
	read, readErr := ops.ReadDevServers(ctx, d.SSH, target.Hostname, supervisorRoot(d.StateDir, target.Hostname))
	if err := reportLeaseCopy(ctx, d, o.statusPath, info, read, readErr); err != nil {
		o.log(fmt.Sprintf("copy observer cannot publish lease %s: %v", target.Hostname, err))
	}
	if readErr != nil {
		return
	}
	if _, _, err := ops.ObserveMateLeaseCheckout(ctx, d.SSH, d.StateDir, o.statusPath, target.Hostname); err != nil {
		o.log("copy observer cannot read lease checkout")
	}
}

// reportLeaseCopy publishes one read of a held lease's supervisor into the
// Mate's status file: the copy's state, and from a read that answered its dev
// servers with their addresses, in one write, so a write that does not land
// leaves an unknown copy unknown for the observer's next read. A read that
// failed (readErr) reports the link lost.
func reportLeaseCopy(ctx context.Context, d ops.LeaseDeps, statusPath string, info ops.LeaseTargetInfo, read *ops.DevServers, readErr error) error {
	target := ops.MateCopyTarget{Hostname: info.Alias, Pool: info.Pool, Branch: info.Branch, AcquiredAt: info.AcquiredAt}
	if readErr != nil {
		return ops.ReportMateCopy(ctx, d, statusPath, target, nil)
	}
	read.Service = info.Pool
	states := ops.DevServerStates(ctx, d.Client, d.ProjectID, &ops.DevServerResult{Hostname: info.Alias, Pool: info.Pool, Read: read})
	return ops.ReportMateLeaseCopy(ctx, d, statusPath, target, read, states)
}

func (o *mateCopyObserver) observe(ctx context.Context) {
	select {
	case o.runs <- struct{}{}:
	default:
	}
	status, err := mate.ReadStatus(o.statusPath)
	if err != nil || status.Copies == nil {
		return
	}
	var d devGitDeps
	var haveDeps, checked bool
	present := map[mateCopyWaitKey]bool{}
	start := func(target ops.MateCopyTarget) {
		key := mateCopyWaitKey{target.Hostname, target.AcquiredAt, target.Branch}
		present[key] = true
		active, running := o.active[key]
		if target.State == mate.CopyParked || target.State == mate.CopyGone || target.State == "" {
			if running {
				active.cancel()
			}
			return
		}
		if running {
			if active.read && target.State == mate.CopyUnknown {
				// A failed read writes unknown again: the reads go on.
				return
			}
			if active.at != target.StateAt {
				active.cancel()
			}
			return
		}
		if target.State == mate.CopyUnknown {
			o.startRead(ctx, key, target, 0)
			return
		}
		if o.seen[key] == target.StateAt {
			return
		}
		if !checked {
			d, haveDeps = o.deps(ctx)
			checked = true
		}
		if haveDeps {
			o.startWait(ctx, key, target, d)
		}
	}
	o.readCheckouts(ctx, status.Copies.Leases)
	for _, v := range status.Copies.Leases {
		start(ops.MateCopyTarget{Hostname: v.Alias, Pool: v.Pool, Branch: v.Branch, AcquiredAt: v.AcquiredAt, State: v.State, StateAt: v.StateAt, DevServers: v.DevServers})
	}
	for _, v := range status.Copies.DevServices {
		start(ops.MateCopyTarget{Hostname: v.Hostname, State: v.State, StateAt: v.StateAt, DevServers: v.DevServers})
	}
	for key, active := range o.active {
		if !present[key] {
			active.cancel()
		}
	}
	for key := range o.seen {
		if !present[key] {
			delete(o.seen, key)
		}
	}
}

// readCheckouts reads, once per acquisition, the checkout of each lease the
// copies hold with none read, so a lease just acquired or synced has its
// commit and pages before its first save. A parked or lost copy is not
// reached; it is read once it runs again.
func (o *mateCopyObserver) readCheckouts(ctx context.Context, leases []mate.LeaseCopyStatus) {
	held := map[mateCopyWaitKey]bool{}
	for _, lease := range leases {
		key := mateCopyWaitKey{lease.Alias, lease.AcquiredAt, lease.Branch}
		held[key] = true
		switch lease.State {
		case mate.CopyRunning, mate.CopyStarting, mate.CopyStopped, mate.CopyFailed:
		case mate.CopyParked, mate.CopyGone, mate.CopyUnknown:
			continue
		}
		if lease.Checkout != nil || o.checkoutRead[key] {
			continue
		}
		o.checkoutRead[key] = true
		o.workers.Go(func() {
			if _, _, err := ops.ObserveMateLeaseCheckout(ctx, o.ssh, o.stateDir, o.statusPath, lease.Alias); err != nil {
				o.log("copy observer cannot read lease checkout")
			}
		})
	}
	for key := range o.checkoutRead {
		if !held[key] {
			delete(o.checkoutRead, key)
		}
	}
}

func (o *mateCopyObserver) startRead(ctx context.Context, key mateCopyWaitKey, target ops.MateCopyTarget, from int) {
	readCtx, cancel := context.WithCancel(ctx)
	o.active[key] = mateCopyActive{at: target.StateAt, read: true, cancel: cancel}
	o.workers.Go(func() {
		defer cancel()
		o.readUnknown(readCtx, target, from)
		select {
		case o.done <- mateCopyWaited{key: key}:
		case <-ctx.Done():
		}
	})
}

func (o *mateCopyObserver) startWait(ctx context.Context, key mateCopyWaitKey, target ops.MateCopyTarget, d devGitDeps) {
	waitCtx, cancel := context.WithCancel(ctx)
	o.active[key] = mateCopyActive{at: target.StateAt, cancel: cancel}
	o.seen[key] = target.StateAt
	o.workers.Go(func() {
		defer cancel()
		ld := LeaseDepsFor(d.client, d.rt.ProjectID, o.stateDir, d.swarm, nil, d.ssh, d.rt)
		root := supervisorRoot(o.stateDir, target.Hostname)
		next, err := ops.AwaitMateServer(waitCtx, ld, o.statusPath, root, target)
		result := mateCopyWaited{key: key}
		switch {
		case errors.Is(err, ops.ErrNoSupervisorWait):
			result.target, result.reread = target, true
		case err != nil && waitCtx.Err() == nil:
			o.log("copy observer could not wait for a dev server")
			result.target = next
		}
		select {
		case o.done <- result:
		case <-ctx.Done():
		}
	})
}

// reconcileMateDevServices replaces the set without losing observations of
// copies that remain in it. Service metadata is read under the status lock.
func reconcileMateDevServices(stateDir, statusPath string) error {
	return reconcileMateDevServicesAtBoot(stateDir, statusPath, time.Time{})
}

func reconcileMateDevServicesAtBoot(stateDir, statusPath string, bootAt time.Time) error {
	return mate.UpdateStatusChecked(statusPath, func(s *mate.Status) error {
		metas, err := workflow.ListServiceMetas(stateDir)
		if err != nil {
			return fmt.Errorf("read dev services: %w", err)
		}
		hosts := map[string]bool{}
		for _, meta := range metas {
			if meta.HasStage() && meta.DevPool == nil {
				hosts[meta.Hostname] = true
				for _, host := range meta.CodeVolume.DevServiceHostnames() {
					hosts[host] = true
				}
			}
		}
		if s.Copies == nil {
			s.Copies = &mate.CopyStatus{}
		}
		old := map[string]mate.DevCopyStatus{}
		for _, dev := range s.Copies.DevServices {
			old[dev.Hostname] = dev
		}
		names := make([]string, 0, len(hosts))
		for host := range hosts {
			if host != "" {
				names = append(names, host)
			}
		}
		sort.Strings(names)
		devs := make([]mate.DevCopyStatus, 0, len(names))
		for _, host := range names {
			dev := old[host]
			dev.Hostname = host
			at, _ := time.Parse(time.RFC3339Nano, dev.StateAt)
			if !bootAt.IsZero() && bootAt.After(at) {
				dev.State, _ = mate.NextCopyState(dev.State, mate.CopyEvent{Kind: mate.CopyLinkLost})
				dev.StateAt = bootAt.UTC().Format(time.RFC3339Nano)
			} else if dev.State == "" {
				dev.State, _ = mate.NextCopyState("", mate.CopyEvent{Kind: mate.CopyRecorded})
				dev.StateAt = time.Now().UTC().Format(time.RFC3339Nano)
			}
			devs = append(devs, dev)
		}
		s.Copies.DevServices = devs
		return nil
	})
}

func lookMateDevServices(ctx context.Context, stateDir, statusPath string, ssh ops.SSHDeployer, client platform.Client, projectID string, log func(string)) {
	status, err := mate.ReadStatus(statusPath)
	if err != nil || status.Copies == nil {
		return
	}
	for _, dev := range status.Copies.DevServices {
		lookMateDevService(ctx, stateDir, statusPath, ssh, client, projectID, dev.Hostname, log)
	}
}

// lookMateDevService reads classic dev service host's branch, checkout, dev
// servers and copy state into the status file: one whose dev setup runs no
// supervisor is reported from its listeners (ops.ReportUnsupervisedCopy).
func lookMateDevService(ctx context.Context, stateDir, statusPath string, ssh ops.SSHDeployer, client platform.Client, projectID, host string, log func(string)) {
	lookCtx, cancel := context.WithTimeout(ctx, devGitSSHWithin)
	root := supervisorRoot(stateDir, host)
	if root == "" {
		root = ops.DevRepoRoot
	}
	checkout, branch, branchErr := ops.ReadCopyCheckout(lookCtx, ssh, host, root, time.Now())
	read, serverErr := ops.ReadDevServers(lookCtx, ssh, host, root)
	var noSupervisor *ops.NoSupervisorError
	unsupervised := errors.As(serverErr, &noSupervisor)
	ld := ops.LeaseDeps{StateDir: stateDir, SSH: ssh, Client: client, ProjectID: projectID}
	var servers *[]topology.DevServerState
	var serversAt time.Time
	var reportErr error
	switch {
	case serverErr == nil:
		states := ops.DevServerStates(lookCtx, client, projectID, &ops.DevServerResult{Hostname: host, Read: read})
		servers = &states
		serversAt = read.ReadAt
	case unsupervised:
		reportErr = ops.ReportUnsupervisedCopy(lookCtx, ld, statusPath, ops.MateCopyTarget{Hostname: host}, read)
	}
	cancel()
	if branchErr != nil || (serverErr != nil && !unsupervised) {
		log("copy observer could not read every fact for " + host)
	}
	if !unsupervised {
		reportErr = ops.ReportMateCopy(ctx, ld, statusPath, ops.MateCopyTarget{Hostname: host}, read)
	}
	if reportErr != nil {
		log("copy observer could not report " + host)
	}
	var branchRead *string
	var checkoutRead *mate.CopyCheckout
	if branchErr == nil {
		branchRead, checkoutRead = &branch, &checkout
	}
	if err := storeClassicLook(statusPath, host, branchRead, checkoutRead, servers, serversAt); err != nil {
		log("copy observer could not store the observation for " + host)
	}
}

// ObserveMateCheckout reads host's checkout into its copy in the status file
// (ops.ObserveMateCheckout): a lease's at its work directory, a dev service's
// where its supervisor runs. Its failure is only logged: metadata never fails
// the work it follows.
// The checkout read is returned, nil when unread.
func ObserveMateCheckout(ctx context.Context, ssh ops.SSHDeployer, stateDir, host string) *mate.CopyCheckout {
	root := supervisorRoot(stateDir, host)
	if root == "" {
		root = ops.DevRepoRoot
	}
	if lease, checkout, err := ops.ObserveMateLeaseCheckout(ctx, ssh, stateDir, mate.StatusFilePath(), host); lease {
		logMateCopyError("observe checkout", err)
		return checkout
	}
	checkout, branch, err := ops.ReadCopyCheckout(ctx, ssh, host, root, time.Now())
	if err != nil {
		logMateCopyError("observe checkout", err)
		return nil
	}
	logMateCopyError("store checkout", storeClassicLook(mate.StatusFilePath(), host, &branch, &checkout, nil, time.Time{}))
	return &checkout
}

// copyPagesLine is the pages line (links.ServicePages.Line) of each part
// copy host belongs to, read from its checkout, one per line; empty when the
// copy is no part's or its checkout unread.
func copyPagesLine(stateDir, host string, checkout *mate.CopyCheckout) string {
	if checkout == nil {
		return ""
	}
	metas, err := workflow.ListServiceMetas(stateDir)
	if err != nil {
		return ""
	}
	pool := host
	if leases, err := ops.LeaseBranches(stateDir); err == nil {
		for _, lease := range leases {
			if lease.Alias == host {
				pool = lease.Pool
			}
		}
	}
	var lines []string
	for _, part := range mateRunParts(metas) {
		if part.setup == "" || (part.pool != pool && part.dev != host) {
			continue
		}
		var run mate.Run
		devCheckout(&run, checkout, part.setup)
		if run.Pages == nil {
			continue
		}
		if line := run.Pages.Line(part.setup); line != "" {
			lines = append(lines, line)
		}
	}
	slices.Sort(lines)
	return strings.Join(slices.Compact(lines), "\n")
}

func storeClassicServers(stateDir, statusPath, host string, servers []topology.DevServerState, at time.Time) error {
	meta, err := workflow.FindServiceMeta(stateDir, host)
	if err != nil {
		return fmt.Errorf("find dev service: %w", err)
	}
	if meta == nil || !meta.HasStage() || meta.DevPool != nil {
		return nil
	}
	if err := reconcileMateDevServices(stateDir, statusPath); err != nil {
		return fmt.Errorf("reconcile development services: %w", err)
	}
	return storeClassicLook(statusPath, host, nil, nil, &servers, at)
}

// storeClassicLook keeps what a look at classic dev service host read, each
// fact only over an older one: its branch, its checkout and its dev servers.
func storeClassicLook(statusPath, host string, branch *string, checkout *mate.CopyCheckout, servers *[]topology.DevServerState, serversAt time.Time) error {
	return mate.UpdateStatus(statusPath, func(s *mate.Status) {
		if s.Copies == nil {
			return
		}
		for i := range s.Copies.DevServices {
			dev := &s.Copies.DevServices[i]
			if dev.Hostname != host {
				continue
			}
			oldServersAt, _ := time.Parse(time.RFC3339Nano, dev.DevServersReadAt)
			if checkout != nil {
				readAt, _ := time.Parse(time.RFC3339Nano, checkout.ReadAt)
				oldBranchAt, _ := time.Parse(time.RFC3339Nano, dev.BranchReadAt)
				if branch != nil && readAt.After(oldBranchAt) {
					dev.Branch, dev.BranchReadAt = branch, checkout.ReadAt
				}
				if ops.NewerCheckout(dev.Checkout, *checkout) {
					dev.Checkout = checkout
				}
			}
			if servers != nil && serversAt.After(oldServersAt) {
				kept := topology.KeepUnreadURLs(dev.DevServers, *servers)
				dev.DevServers, dev.DevServersReadAt = &kept, serversAt.UTC().Format(time.RFC3339Nano)
			}
			return
		}
	})
}

func logMateCopyError(action string, err error) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "[zcp] %s failed\n", action)
	}
}
