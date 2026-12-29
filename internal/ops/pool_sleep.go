package ops

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/platform"
)

// A Mate's dev pool sleeps whole (docs/spec-mate.md §2.8f, DP-43): the sweep
// stops its service once nobody used it for an hour, and a use, a turn
// starting or a person's open starts it again. A service stop and start keeps
// every container's id, number, hostname, lease, /var/www and $HOME and
// routes every slot again at once, where a container the orchestrator starts
// again stays off the pool's routes (DP-28), so the unit is the service.
//
// One waker or sleeper holds a pool's lock at a time (lockPool): a use that
// finds the lock held waits for it and reads the pool again, so it never
// reaches a lease the wake has not mounted and supervised yet, nor one the
// sleep is unmounting. Every use marks the pool first (MarkPoolUsed), and the
// sleep reads the mark again under the lock, so a call that began before the
// sweep decided keeps its pool up.

// poolUsedDir holds each pool's use mark, <stateDir>/pools/<pool>.used, whose
// modification time is the pool's last use.
const poolUsedDir = "pools"

// poolWakeWait bounds a wake's wait for its service to run: a start took
// 6.4 s live (2026-12-10), a VM pool's longer.
const poolWakeWait = 5 * time.Minute

// poolWakeEvery is how often a wake reads its service while it waits.
const poolWakeEvery = 2 * time.Second

func poolUsedPath(stateDir, pool string) string {
	return filepath.Join(stateDir, poolUsedDir, pool+".used")
}

func poolLockPath(stateDir, pool string) string {
	return filepath.Join(stateDir, leaseLocksDir, "pool-"+pool+".lock")
}

// MarkPoolUsed records that a call used pool at at.
func MarkPoolUsed(stateDir, pool string, at time.Time) error {
	path := poolUsedPath(stateDir, pool)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create the pools' use directory: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open %s's use mark: %w", pool, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close %s's use mark: %w", pool, err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		return fmt.Errorf("mark %s used: %w", pool, err)
	}
	return nil
}

// PoolUsedAt is when a call last used pool; ok is false when none ever did.
func PoolUsedAt(stateDir, pool string) (at time.Time, ok bool, err error) {
	info, err := os.Stat(poolUsedPath(stateDir, pool))
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("read %s's use mark: %w", pool, err)
	}
	return info.ModTime(), true, nil
}

// lockPool takes pool's lock, waiting until it is free or ctx ends; wait
// false tries it once and answers ok false when another holds it. The caller
// MUST call the returned release function when ok.
func lockPool(ctx context.Context, stateDir, pool string, wait bool) (unlock func(), ok bool, err error) {
	if err := os.MkdirAll(filepath.Join(stateDir, leaseLocksDir), 0o700); err != nil {
		return nil, false, fmt.Errorf("create lease lock directory: %w", err)
	}
	lctx := ctx
	if !wait {
		var cancel context.CancelFunc
		lctx, cancel = context.WithTimeout(ctx, 0)
		defer cancel()
	}
	unlock, err = lockKey(lctx, poolLockPath(stateDir, pool), "pool", nil)
	if err != nil {
		if !wait && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("lock pool %s: %w", pool, err)
	}
	return unlock, true, nil
}

// poolRecords are the lease records zcp holds of pool.
func poolRecords(stateDir, pool string) ([]leaseRecord, error) {
	records, err := readLeaseRecords(stateDir)
	if err != nil {
		return nil, err
	}
	var out []leaseRecord
	for _, rec := range records {
		if rec.PoolHostname == pool {
			out = append(out, rec)
		}
	}
	return out, nil
}

// WakePool marks pool used and, in a Mate, wakes it where its service is
// stopped or being started, waiting until it runs and each of its leases is
// back (docs/spec-mate.md §2.8f). Outside a Mate it does nothing: there no
// pool sleeps, and a stopped pool is reported as DP-10 says. A pool zcp
// cannot find or read is left to the caller, whose own call says what is
// wrong. It answers what the wake did, "" when the pool ran, and an error
// when it did not wake.
func WakePool(ctx context.Context, d LeaseDeps, pool string) (string, error) {
	note, _, err := wakePool(ctx, d, pool, nil, nil)
	return note, err
}

// wakePool is WakePool that also answers why the pool may not have woken
// where WakePool leaves that to its caller: its service not found or not
// read, or a lease the wake did not bring back. "" when none. On a pool that
// runs already it brings back each of restore, the leases a press asked for,
// as a wake does: a pool started by a use whose lease's return failed stays
// running with that lease unmounted or unsupervised, and only the press
// would restore it. Where it restores nothing, it mounts back each lease that
// mounts names (nil: none) and that is not mounted (remountLeases).
func wakePool(ctx context.Context, d LeaseDeps, pool string, restore []leaseRecord, mounts func(leaseRecord) bool) (note, unsure string, err error) {
	if !d.MateEnabled || d.StateDir == "" || d.Client == nil || pool == "" {
		return "", "", nil
	}
	if err := MarkPoolUsed(d.StateDir, pool, d.now()); err != nil {
		return "", "", err
	}
	id := poolServiceID(ctx, d, pool)
	if id == "" {
		return "", fmt.Sprintf("zcp found no service of pool %s", pool), nil
	}
	// Read before the pool's lock: a mount whose connection hangs answers only
	// after its probe's bound.
	unmounted := unmountedLeases(ctx, d, pool, mounts)
	unlock, _, err := lockPool(ctx, d.StateDir, pool, true)
	if err != nil {
		return "", "", err
	}
	defer unlock()
	svc, err := d.Client.GetService(ctx, id)
	switch {
	case err != nil:
		return "", fmt.Sprintf("the service of pool %s could not be read: %v", pool, err), nil
	case svc == nil:
		return "", fmt.Sprintf("zcp found no service of pool %s", pool), nil
	case svc.IsLive() && len(restore) > 0:
		return restoreLeases(ctx, d, svc, restore, false, fmt.Sprintf("pool %s runs", pool))
	case svc.IsLive():
		note, err := remountLeases(ctx, d, pool, unmounted)
		return note, "", err
	}
	return wakePoolLocked(ctx, d, svc)
}

// unmountedLeases are the aliases of pool's leases that mounts names and
// whose directory holds no mount, or a dead one. A mount that cannot be read
// is left to the call that reaches it.
func unmountedLeases(ctx context.Context, d LeaseDeps, pool string, mounts func(leaseRecord) bool) []string {
	if mounts == nil || d.Host.Mounter == nil {
		return nil
	}
	records, err := poolRecords(d.StateDir, pool)
	if err != nil {
		return nil
	}
	var aliases []string
	for _, rec := range records {
		if mounts(rec) && leaseUnmounted(ctx, d, rec.alias()) {
			aliases = append(aliases, rec.alias())
		}
	}
	return aliases
}

func leaseUnmounted(ctx context.Context, d LeaseDeps, alias string) bool {
	state, err := d.Host.Mounter.CheckMount(ctx, filepath.Join(mountBase, alias))
	return err == nil && state != platform.MountStateActive
}

// remountLeases mounts back, at once, the leases aliases name on a pool that
// runs, and answers which it mounted; the first mount that failed is its
// error. It starts no container and no server. The caller holds the pool's
// lock.
func remountLeases(ctx context.Context, d LeaseDeps, pool string, aliases []string) (note string, err error) {
	if len(aliases) == 0 {
		return "", nil
	}
	_ = d.Host.refreshAliases(ctx, d)
	back, failed := make([]bool, len(aliases)), make([]error, len(aliases))
	var group sync.WaitGroup
	for i, alias := range aliases {
		group.Go(func() { back[i], failed[i] = remountLease(ctx, d, alias) })
	}
	group.Wait()
	var mounted []string
	for i, alias := range aliases {
		if back[i] {
			mounted = append(mounted, alias)
		}
		err = cmp.Or(err, failed[i])
	}
	if len(mounted) > 0 {
		note = fmt.Sprintf("pool %s runs; mounted back %s", pool, strings.Join(mounted, ", "))
	}
	return note, err
}

// remountLease mounts alias's lease back when the orchestrator answers its
// container active and the lease's. Any other answer is the caller's own
// check to say. A release or an acquire of the lease holds its lock, and is
// never waited for: mounted inside a release, the container could be the
// next holder's.
func remountLease(ctx context.Context, d LeaseDeps, alias string) (mounted bool, err error) {
	rec, err := loadLeaseRecord(d.StateDir, alias)
	if err != nil {
		return false, nil // the caller's own read of the record says why
	}
	if recordRepo(rec) != "" {
		once, cancel := context.WithTimeout(ctx, 0)
		defer cancel()
		unlock, err := lockReleaseGroup(once, d, []leaseRecord{rec}, "")
		if err != nil {
			return false, nil // held: the lease is being released or acquired
		}
		defer unlock()
		if now, err := loadLeaseRecord(d.StateDir, alias); err != nil || now.Lease != rec.Lease {
			return false, nil // released before the lock was taken
		}
	}
	verdict := readLeaseOwnership(ctx, d, rec)
	if verdict.own != leaseOurs || verdict.container.Status != platform.SwarmContainerActive || powerTransition(verdict.container) {
		return false, nil
	}
	if !leaseUnmounted(ctx, d, alias) {
		return false, nil
	}
	if _, err := MountLease(ctx, d.Host.Mounter, alias); err != nil {
		return false, err
	}
	publishMateLeaseWake(d, rec, false)
	return true, nil
}

// PoolWake is what waking one pool did: Note what the wake said, Err why
// the pool did not wake (nil when it woke or ran already).
type PoolWake struct {
	Pool string
	Note string
	Err  error
}

// Line is what the wake says: its error's words, else its note ("" for
// none).
func (w PoolWake) Line() string {
	if w.Err != nil {
		return w.Err.Error()
	}
	return w.Note
}

// WakePools wakes each of pools at once (WakePool) and answers each pool's
// wake, in pools' order, each of a running pool's leases mounted back
// (remountLeases): Err also when its service was not found or read,
// or a lease the wake did not bring back, which WakePool leaves to its
// caller, since a wake's caller has no later call that would say so.
func WakePools(ctx context.Context, d LeaseDeps, pools []string) []PoolWake {
	return wakeEach(ctx, d, pools, nil, func(leaseRecord) bool { return true })
}

// WakeDraftPools wakes each pool holding a lease of the Draft on branch in
// the HQ application app, its lease group (DP-17) by zcp's records, as
// WakePools does, and on a pool that runs already brings back each of the
// Draft's leases on it (wakePool). It answers each pool's wake, in the
// records' order; err when the records could not be read.
func WakeDraftPools(ctx context.Context, d LeaseDeps, app, branch string) ([]PoolWake, error) {
	group, err := leaseGroupRecords(d.StateDir, appGroupKey(app), branch)
	if err != nil {
		return nil, err
	}
	var pools []string
	for _, rec := range group {
		if !slices.Contains(pools, rec.PoolHostname) {
			pools = append(pools, rec.PoolHostname)
		}
	}
	onPool := func(pool string) []leaseRecord {
		var on []leaseRecord
		for _, rec := range group {
			if rec.PoolHostname == pool {
				on = append(on, rec)
			}
		}
		return on
	}
	woken := wakeEach(ctx, d, pools, onPool, nil)
	// The press asks this Draft awake, and only this Draft: each of its
	// leases on a pool that woke has the dev servers its copy needs started
	// when a stop left them all stopped (wakeCopyServers). A pool's wake for
	// any other use restores leases and starts no server a stop left stopped.
	if d.SSH != nil {
		for i, w := range woken {
			if w.Err != nil {
				continue
			}
			var failed []string
			mine := onPool(w.Pool)
			for _, rec := range mine {
				note, err := wakeCopyServers(ctx, d, rec.alias(), rec.PoolHostname)
				woken[i].Note = joinNotes(woken[i].Note, note)
				if err != nil {
					failed = append(failed, err.Error())
				}
			}
			if len(failed) > 0 {
				woken[i].Err = errors.New(strings.Join(failed, "; "))
			}
		}
	}
	return woken, nil
}

// wakeEach wakes each of pools at once (wakePool), restoring on a running
// pool the leases restore names of it (nil: none) or mounting back those
// mounts names, and answers each pool's
// wake, an unsure one as its Err.
func wakeEach(ctx context.Context, d LeaseDeps, pools []string, restore func(pool string) []leaseRecord, mounts func(leaseRecord) bool) []PoolWake {
	woken := make([]PoolWake, len(pools))
	var group sync.WaitGroup
	for i, pool := range pools {
		group.Go(func() {
			var asked []leaseRecord
			if restore != nil {
				asked = restore(pool)
			}
			note, unsure, err := wakePool(ctx, d, pool, asked, mounts)
			if err == nil && unsure != "" {
				err = errors.New(unsure)
			}
			woken[i] = PoolWake{Pool: pool, Note: note, Err: err}
		})
	}
	group.Wait()
	return woken
}

// wakeLeasePools wakes the pools of the lease records named by aliases
// before an operation reaches them. A record zcp cannot read wakes nothing:
// the operation itself says so.
func wakeLeasePools(ctx context.Context, d LeaseDeps, aliases ...string) error {
	return wakePoolsOrRefuse(ctx, d, poolsOfLeases(d, aliases), nil)
}

// poolsOfLeases are the pools of the lease records aliases name.
func poolsOfLeases(d LeaseDeps, aliases []string) []string {
	var pools []string
	if records, err := readLeaseRecords(d.StateDir); err == nil {
		for _, rec := range records {
			if slices.Contains(aliases, rec.alias()) && !slices.Contains(pools, rec.PoolHostname) {
				pools = append(pools, rec.PoolHostname)
			}
		}
	}
	return pools
}

// wakePoolsOrRefuse wakes each of pools in turn (wakePool) and refuses with
// the first that did not wake or mount back a lease mounts names.
func wakePoolsOrRefuse(ctx context.Context, d LeaseDeps, pools []string, mounts func(leaseRecord) bool) error {
	for _, pool := range pools {
		if _, _, err := wakePool(ctx, d, pool, nil, mounts); err != nil {
			return err
		}
	}
	return nil
}

// WakeLeasePool wakes the pools of the leases aliases name and mounts those
// leases back on a pool that runs, for a call that works in their containers:
// a dev server, a deploy, a verify, a mount, a git run, a sync or a Draft's
// open. A release or a park only wakes (wakeLeasePools): a copy that will not
// mount is still given up.
func WakeLeasePool(ctx context.Context, d LeaseDeps, aliases ...string) error {
	return wakePoolsOrRefuse(ctx, d, poolsOfLeases(d, aliases), func(rec leaseRecord) bool {
		return slices.Contains(aliases, rec.alias())
	})
}

// poolServiceID is pool's service ID: a lease record's, else the project's
// listing's; "" when neither names it.
func poolServiceID(ctx context.Context, d LeaseDeps, pool string) string {
	if records, err := poolRecords(d.StateDir, pool); err == nil {
		for _, rec := range records {
			if rec.PoolServiceID != "" {
				return rec.PoolServiceID
			}
		}
	}
	svc, err := LookupService(ctx, d.Client, d.ProjectID, pool)
	if err != nil || svc == nil {
		return ""
	}
	return svc.ID
}

// wakePoolLocked starts svc, waits until it runs, and brings each of its
// leases back as an unpark does, without the reroute a service start does not
// need. The caller holds the pool's lock.
func wakePoolLocked(ctx context.Context, d LeaseDeps, svc *platform.ServiceStack) (note, unsure string, err error) {
	pool := svc.Name
	running, err := startPoolAndWait(ctx, d, svc.ID)
	if err != nil {
		return "", "", platform.NewPlatformError(platform.ErrAPIError,
			fmt.Sprintf("Pool '%s' sleeps and did not wake: %v", pool, err),
			fmt.Sprintf("zerops_discover shows its status; call again once it is ACTIVE. %s", poolStopKeeps))
	}
	records, err := poolRecords(d.StateDir, pool)
	if err != nil {
		return "", "", err
	}
	if len(records) == 0 {
		return fmt.Sprintf("pool %s woke", pool), "", nil
	}
	return restoreLeases(ctx, d, running, records, true, fmt.Sprintf("pool %s woke", pool))
}

// restoreLeases brings each of records, leases of pool svc, which runs, back
// as an unpark does, without the reroute a service start does not need:
// restarted says the pool's containers were just started. note is head and
// what each lease said; unsure names the leases not brought back: unmounted,
// lost, or their supervisor neither running nor started. The caller holds
// the pool's lock.
func restoreLeases(ctx context.Context, d LeaseDeps, svc *platform.ServiceStack, records []leaseRecord, restarted bool, head string) (note, unsure string, err error) {
	pool := svc.Name
	rp, err := orchestratorFor(ctx, d, svc)
	if err != nil {
		return "", "", err
	}
	var (
		mu         sync.Mutex
		notes      []string
		unrestored []string
		group      sync.WaitGroup
	)
	for _, rec := range records {
		group.Go(func() {
			v, err := restoreLease(ctx, d, rp, rec, restarted)
			note := v.Note
			if err != nil {
				note = err.Error()
			}
			mu.Lock()
			defer mu.Unlock()
			if note != "" {
				notes = append(notes, rec.alias()+": "+note)
			}
			if err != nil || v.State != LeaseStateHeld || v.supervisorDown {
				unrestored = append(unrestored, rec.alias())
			}
		})
	}
	group.Wait()
	note = joinNotes(append([]string{head}, notes...)...)
	if len(unrestored) > 0 {
		slices.Sort(unrestored)
		unsure = fmt.Sprintf("pool %s runs, but the wake did not bring back its lease %s: %s", pool, strings.Join(unrestored, ", "), note)
	}
	return note, unsure, nil
}

// restoreLease brings back one lease of a woken pool. Starting a pool starts
// each of its containers, so after it the lease runs again. On a pool that ran
// already, the orchestrator says whether the lease's own container runs: a
// parked one is started first, as an unpark does, since the press asks for the
// Draft awake; a running one is restored in place.
func restoreLease(ctx context.Context, d LeaseDeps, rp *resolvedPool, rec leaseRecord, restarted bool) (LeaseView, error) {
	if restarted {
		return unparkStarted(ctx, d, rp, rec, true, false, nil)
	}
	verdict, err := leaseContainerFor(ctx, d, rec, "unpark")
	if err != nil {
		return LeaseView{}, err
	}
	if verdict.container.Status == platform.SwarmContainerActive {
		return unparkStarted(ctx, d, verdict.rp, rec, false, false, nil)
	}
	if _, err := verdict.rp.api.Start(ctx, rec.ContainerID, rec.Lease); err != nil {
		return LeaseView{}, leaseOrchestratorError(ctx, d, verdict.rp, "unpark "+rec.alias(), err)
	}
	return unparkStarted(ctx, d, verdict.rp, rec, true, true, nil)
}

// startPoolAndWait starts the pool's service and follows the start's
// process by its id, then the service until it settles, and answers it
// running. A stop still ending reads STOPPING first, for up to half a minute
// (live, 2026-12-10): the service is read every poolWakeEvery until it reads
// stopped, then started once; a start already running is waited out the same
// way. All of it is bounded by poolWakeWait; a start whose follow stops before
// its process ends is named by its id.
func startPoolAndWait(ctx context.Context, d LeaseDeps, id string) (*platform.ServiceStack, error) {
	ctx, cancel := context.WithTimeout(ctx, poolWakeWait)
	defer cancel()
	for {
		svc, err := d.Client.GetService(ctx, id)
		switch {
		case err == nil && svc != nil && svc.IsLive():
			return svc, nil
		case err == nil && svc != nil && svc.Status.Stands() == platform.RunStopped:
			return startAndFollow(ctx, d, id)
		}
		select {
		case <-ctx.Done():
			if err != nil {
				return nil, fmt.Errorf("its service could not be read (%w)", err)
			}
			status := "unread"
			if svc != nil {
				status = svc.Status.String()
			}
			return nil, fmt.Errorf("its service was still %s after %s", status, poolWakeWait)
		case <-time.After(poolWakeEvery):
		}
	}
}

// startAndFollow starts stopped service id, follows the start's process to
// its end and then the service to its settled status, which must be running.
func startAndFollow(ctx context.Context, d LeaseDeps, id string) (*platform.ServiceStack, error) {
	proc, err := d.Client.StartService(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("its start was refused (%w)", err)
	}
	if proc != nil && proc.ID != "" {
		ended, err := FollowProcess(ctx, d.Client, proc.ID, nil)
		var running *StillRunningError
		if errors.As(err, &running) {
			// The start was not seen to end: the service's own status decides
			// whether the pool woke, so its leases come back on a live one.
			if svc, readErr := AwaitServiceSettled(ctx, d.Client, id, poolWakeWait); readErr == nil && svc.IsLive() {
				return svc, nil
			}
		}
		if err != nil {
			return nil, fmt.Errorf("its start %w", err)
		}
		if ended != nil && ended.Status != platform.ProcessStatusFinished {
			return nil, fmt.Errorf("its start, Zerops process %s, ended %s", proc.ID, ended.Status)
		}
	}
	svc, err := AwaitServiceSettled(ctx, d.Client, id, poolWakeWait)
	switch {
	case errors.Is(err, ErrServiceSettling):
		return nil, fmt.Errorf("its service was still %s after its start ended", svc.Status)
	case err != nil:
		return nil, fmt.Errorf("its service could not be read after its start (%w)", err)
	case !svc.IsLive():
		return nil, fmt.Errorf("its service read %s after its start ended", svc.Status)
	}
	return svc, nil
}

// PoolSlept is what SleepPool did: whether the pool sleeps now, and why not.
type PoolSlept struct {
	Slept bool
	Why   string
}

// SleepPool puts pool svc to sleep for the sweep, unless a call holds its
// lock or used it after quietFrom: it unmounts each of its leases (a stopped
// container's mount hangs whatever reads it), stops the service, waits for the
// stop and records each lease's copy parked. A lease that will not unmount
// keeps the pool up, and a refused stop mounts them again.
func SleepPool(ctx context.Context, d LeaseDeps, svc *platform.ServiceStack, quietFrom time.Time) (PoolSlept, error) {
	pool := svc.Name
	unlock, ok, err := lockPool(ctx, d.StateDir, pool, false)
	if err != nil {
		return PoolSlept{}, err
	}
	if !ok {
		return PoolSlept{Why: "a call is using it"}, nil
	}
	defer unlock()
	used, marked, err := PoolUsedAt(d.StateDir, pool)
	if err != nil {
		return PoolSlept{}, err
	}
	if marked && used.After(quietFrom) {
		return PoolSlept{Why: "a call used it since the sweep read it"}, nil
	}
	records, err := poolRecords(d.StateDir, pool)
	if err != nil {
		return PoolSlept{}, err
	}
	remount := func() {
		for _, rec := range records {
			_ = d.Host.mountLease(ctx, rec)
		}
	}
	for _, rec := range records {
		if err := d.Host.unmountLease(ctx, d, rec); err != nil {
			remount()
			return PoolSlept{Why: fmt.Sprintf("lease %s would not unmount (%v)", rec.alias(), err)}, nil
		}
	}
	process, err := d.Client.StopService(ctx, svc.ID)
	if err != nil {
		remount()
		return PoolSlept{}, fmt.Errorf("stop pool %s: %w", pool, err)
	}
	slept := PoolSlept{Slept: true}
	if process != nil && process.ID != "" {
		ended, err := PollProcess(ctx, d.Client, process.ID, nil)
		switch {
		case err == nil && ProcessEndError(ended.Status, ended.FailReason) != nil:
			// The stop ended without finishing: the pool runs on, so its
			// leases are mounted again.
			remount()
			return PoolSlept{Why: fmt.Sprintf("its stop %s did not finish (%v)", process.ID, ProcessEndError(ended.Status, ended.FailReason))}, nil
		case err != nil:
			// The stop was not seen to end: the process read once more decides.
			// Only a stop read ended failed or canceled gives the leases back; a
			// stop still pending may yet stop the pool, whose mounts' reads would
			// then hang, so they stay unmounted.
			if again, againErr := d.Client.GetProcess(ctx, process.ID); againErr == nil && again != nil {
				if outcome := ProcessOutcomeOf(again.Status); outcome == ProcessFailed || outcome == ProcessCanceled {
					remount()
					return PoolSlept{Why: fmt.Sprintf("its stop %s %s", process.ID, outcome)}, nil
				}
			}
			pool, readErr := d.Client.GetService(ctx, svc.ID)
			if readErr != nil || pool == nil || pool.Status.Stands() != platform.RunStopped {
				state := "could not be read"
				if readErr == nil && pool != nil {
					state = "reads " + pool.Status.String()
				}
				slept = PoolSlept{Why: fmt.Sprintf("its stop %s was not seen to end (%v) and the pool %s, so its leases stay unmounted", process.ID, err, state)}
			}
		}
	}
	// A pool not seen stopped has lost only its mounts: its copies read
	// unknown until something reads them again, never paused.
	event := mate.CopyEvent{Kind: mate.CopyLinkLost}
	if slept.Slept {
		event.Kind = mate.CopyPark
	}
	for _, rec := range records {
		publishMateLeaseEvent(d, rec, event)
	}
	return slept, nil
}
