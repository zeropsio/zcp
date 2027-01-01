// Tests for: ops/pool_sleep.go — a Mate's dev pool sleeps whole and wakes on
// use (docs/spec-mate.md §2.8f, docs/spec-workflows.md §8 DP-43).
package ops

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops/devservertest"
	"github.com/zeropsio/zcp/internal/platform"
)

// poolPowerClient is the platform client whose pool service svc-pool starts
// and stops as asked, recording each in events.
type poolPowerClient struct {
	*platform.Mock
	mu     sync.Mutex
	status string
	// ending is how many reads still say STOPPING: a stop that ends.
	ending int
	// readErr fails each read of svc-pool.
	readErr error
	events  eventSink
}

func (c *poolPowerClient) GetService(ctx context.Context, id string) (*platform.ServiceStack, error) {
	if c.readErr != nil && id == "svc-pool" {
		return nil, c.readErr
	}
	svc, err := c.Mock.GetService(ctx, id)
	if err != nil || id != "svc-pool" {
		return svc, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	read := *svc
	read.Status = platform.ReadServiceStatus(c.status)
	if c.ending > 0 {
		c.ending--
		read.Status = platform.ReadServiceStatus("STOPPING")
	}
	return &read, nil
}

func (c *poolPowerClient) StartService(ctx context.Context, id string) (*platform.Process, error) {
	c.mu.Lock()
	c.status = "ACTIVE"
	c.events.add("service-start")
	c.mu.Unlock()
	return c.Mock.StartService(ctx, id)
}

func (c *poolPowerClient) StopService(ctx context.Context, id string) (*platform.Process, error) {
	c.mu.Lock()
	c.status = "STOPPED"
	c.events.add("service-stop")
	c.mu.Unlock()
	return c.Mock.StopService(ctx, id)
}

// newPoolSleepFixture holds devpool-3 in a Mate whose pool svc-pool reads
// status: running and mounted, or, for a stopped pool, unmounted as its
// sleep left it.
func newPoolSleepFixture(t *testing.T, status string) (*parkFixture, *poolPowerClient) {
	t.Helper()
	pf := newParkFixture(t, false)
	mock := pf.deps.Client.(*platform.Mock)
	mock.WithProcess(&platform.Process{ID: "proc-stop-svc-pool", Status: platform.ProcessStatusFinished})
	mock.WithProcess(&platform.Process{ID: "proc-start-svc-pool", Status: platform.ProcessStatusFinished})
	client := &poolPowerClient{Mock: mock, status: status, events: pf.sink()}
	pf.deps.Client, pf.deps.MateEnabled, pf.deps.Env = client, true, mateLiveEnv
	if status == "STOPPED" {
		delete(pf.mounter.states, "/var/www/devpool-3")
	}
	return pf, client
}

// witness: internal/ops/pool_sleep.go | case svc.IsLive(): → case false:
// witness: internal/ops/pool_sleep.go | case err == nil && svc != nil && svc.Status.Stands() == platform.RunStopped: → case false:
// witness: internal/ops/pool_sleep.go | return unparkStarted(ctx, d, rp, rec, true, false, nil) → return rec.view(LeaseStateHeld), nil
// witness: internal/ops/pool_sleep.go | if !d.MateEnabled || d.StateDir == "" || d.Client == nil || pool == "" { → if d.StateDir == "" || d.Client == nil || pool == "" {
// witness: internal/ops/pool_sleep.go | if err := MarkPoolUsed(d.StateDir, pool, d.now()); err != nil { → if err := error(nil); err != nil {
func TestPoolWake_LPPoolWake_AUseStartsAStoppedPoolAndBringsItsLeasesBack(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status string
		ending int
		mate   bool
		want   []string
		marked bool
	}{
		{"a stopped pool in a Mate", "STOPPED", 0, true, []string{"service-start", "ssh-ready", "mount", "supervisor"}, true},
		{"a pool whose stop still ends", "STOPPED", 2, true, []string{"service-start", "ssh-ready", "mount", "supervisor"}, true},
		{"a running pool in a Mate", "ACTIVE", 0, true, nil, true},
		{"a stopped pool outside a Mate", "STOPPED", 0, false, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pf, client := newPoolSleepFixture(t, tc.status)
			client.ending = tc.ending
			pf.deps.MateEnabled = tc.mate
			var err error
			synctest.Test(t, func(t *testing.T) {
				_, err = WakePool(context.Background(), pf.deps, testPoolHost)
			})
			if err != nil {
				t.Fatalf("WakePool: %v", err)
			}
			var got []string
			for _, e := range pf.events {
				if !slices.Contains(got, e) && e != "install-aliases" {
					got = append(got, e)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("events = %v, want %v: the service started, then each lease's ssh, mount and supervisor, and never an orchestrator start or reroute", got, tc.want)
			}
			if tc.want != nil && pf.mounter.states["/var/www/devpool-3"] != platform.MountStateActive {
				t.Error("/var/www/devpool-3 is not mounted again")
			}
			if _, marked, _ := PoolUsedAt(pf.stateDir, testPoolHost); marked != tc.marked {
				t.Errorf("use marked = %t, want %t", marked, tc.marked)
			}
		})
	}
}

// witness: internal/ops/pool_sleep.go | if ended != nil && ended.Status != platform.ProcessStatusFinished { → if false {
// witness: internal/ops/pool_sleep.go | ended, err := FollowProcess(ctx, d.Client, proc.ID, nil) → ended, err := proc, error(nil)
// witness: internal/ops/pool_sleep.go | if svc, readErr := AwaitServiceSettled(ctx, d.Client, id, poolWakeWait); readErr == nil && svc.IsLive() { → if svc, readErr := AwaitServiceSettled(ctx, d.Client, id, poolWakeWait); false && readErr == nil && svc.IsLive() {
func TestPoolWake_LPWakeFollow_AWakeFollowsItsStartsProcess(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status string
		want   string // "" : the pool woke and its lease is mounted again
	}{
		{"a start that failed", platform.ProcessStatusFailed, "proc-start-svc-pool, ended FAILED"},
		{"a start not seen to end on a service that reads running", platform.ProcessStatusRunning, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pf, client := newPoolSleepFixture(t, "STOPPED")
			client.WithProcess(&platform.Process{ID: "proc-start-svc-pool", Status: tc.status})
			var err error
			synctest.Test(t, func(t *testing.T) {
				client.WithPushes(make(chan struct{})) // Zerops pushes nothing: the start never ends
				_, err = WakePool(context.Background(), pf.deps, testPoolHost)
			})
			switch {
			case tc.want == "" && err != nil:
				t.Errorf("WakePool: %v, want the pool woke on its service reading running", err)
			case tc.want == "" && pf.mounter.states["/var/www/devpool-3"] != platform.MountStateActive:
				t.Error("/var/www/devpool-3 is not mounted again")
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Errorf("WakePool: %v, want it to say %q", err, tc.want)
			}
		})
	}
}

// LP-DRAFTWAKE — A Draft's wake (WakeDraftPools) on a pool already running
// brings back each of the Draft's leases on it that its last wake left
// unmounted; a press's wake of the pool alone (WakePools) mounts it back.
// witness: internal/ops/pool_sleep.go | case svc.IsLive() && len(restore) > 0: → case false:
// witness: internal/ops/pool_sleep.go | return on → return nil
func TestPoolWake_LPDraftWake_ARunningPoolsUnrestoredLeaseIsBroughtBack(t *testing.T) {
	t.Parallel()
	for _, draft := range []bool{true, false} {
		t.Run(fmt.Sprintf("draft %t", draft), func(t *testing.T) {
			t.Parallel()
			pf, _ := newPoolSleepFixture(t, "ACTIVE")
			// The last wake started the pool and failed to mount the lease.
			delete(pf.mounter.states, "/var/www/devpool-3")
			records, err := readLeaseRecords(pf.stateDir)
			if err != nil || len(records) != 1 {
				t.Fatalf("records %v: %v", records, err)
			}
			records[0].HQ = &hq.RepoRef{AppID: "app-1", Repo: "web"}
			if err := writeLeaseRecord(pf.stateDir, records[0]); err != nil {
				t.Fatal(err)
			}
			var woken []PoolWake
			synctest.Test(t, func(t *testing.T) {
				if draft {
					woken, err = WakeDraftPools(context.Background(), pf.deps, "app-1", "feat-x")
				} else {
					woken = WakePools(context.Background(), pf.deps, []string{testPoolHost})
				}
			})
			if err != nil || len(woken) != 1 || woken[0].Pool != testPoolHost || woken[0].Err != nil {
				t.Fatalf("the wake answered %+v (%v); want devpool woken", woken, err)
			}
			if pf.mounter.states["/var/www/devpool-3"] != platform.MountStateActive {
				t.Error("devpool-3 is not mounted: a wake leaves no lease of a running pool unmounted")
			}
			if supervised := slices.Contains(pf.events, "supervisor"); supervised != draft {
				t.Errorf("events %v: the supervisor asked %t, want %t: only a Draft's wake restores its lease", pf.events, supervised, draft)
			}
			if slices.Contains(pf.events, "service-start") || len(pf.swarm.starts) != 0 {
				t.Errorf("events %v, starts %+v: a running pool and its running lease are not started", pf.events, pf.swarm.starts)
			}
		})
	}
}

// witness: internal/ops/pool_sleep.go | return slices.Contains(aliases, rec.alias()) → return false
// witness: internal/ops/pool_sleep.go | return err == nil && state != platform.MountStateActive → return err == nil && state == platform.MountStateNotMounted
// witness: internal/ops/pool_sleep.go | if verdict.own != leaseOurs || verdict.container.Status != platform.SwarmContainerActive || powerTransition(verdict.container) { → if verdict.own != leaseOurs {
// witness: internal/ops/pool_sleep.go | err = cmp.Or(err, failed[i]) → err = cmp.Or(err, nil)
// witness: internal/ops/pool_sleep.go | return wakePoolsOrRefuse(ctx, d, poolsOfLeases(d, aliases), nil) → return WakeLeasePool(ctx, d, aliases...)
func TestPoolWake_LPRemount_AUseMountsItsCopyBackOnARunningPool(t *testing.T) {
	t.Parallel()
	const dir = "/var/www/devpool-3"
	for _, tc := range []struct {
		name    string
		setup   func(*testing.T, *parkFixture)
		use     func(context.Context, LeaseDeps, string) error
		mounted bool
		refused bool
	}{
		{name: "not mounted", mounted: true},
		{name: "its mount dead", mounted: true, setup: func(_ *testing.T, pf *parkFixture) {
			pf.mounter.states[dir] = platform.MountStateStale
		}},
		{name: "parked by an agent", setup: func(_ *testing.T, pf *parkFixture) {
			pf.swarm.containers[0].Status = platform.SwarmContainerStopped
		}},
		{name: "another holder's by now", setup: func(_ *testing.T, pf *parkFixture) {
			pf.swarm.foreign = map[string]bool{"c-3": true}
		}},
		{name: "being released", setup: func(t *testing.T, pf *parkFixture) {
			t.Helper()
			rec, err := loadLeaseRecord(pf.stateDir, "devpool-3")
			if err != nil {
				t.Fatal(err)
			}
			unlock, err := lockReleaseGroup(context.Background(), pf.deps, []leaseRecord{rec}, "")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(unlock)
		}},
		{name: "the mount fails", refused: true, setup: func(_ *testing.T, pf *parkFixture) {
			pf.mounter.mountErr = errors.New("connection reset")
		}},
		{name: "a release or a park only wakes", use: func(ctx context.Context, d LeaseDeps, alias string) error {
			return wakeLeasePools(ctx, d, alias)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pf, _ := newPoolSleepFixture(t, "ACTIVE")
			delete(pf.mounter.states, dir)
			if tc.setup != nil {
				tc.setup(t, pf)
			}
			use := func(ctx context.Context, d LeaseDeps, alias string) error { return WakeLeasePool(ctx, d, alias) }
			if tc.use != nil {
				use = tc.use
			}
			var err error
			synctest.Test(t, func(t *testing.T) { err = use(context.Background(), pf.deps, "devpool-3") })
			if (err != nil) != tc.refused {
				t.Fatalf("the use answered %v, want refused %t", err, tc.refused)
			}
			if mounted := pf.mounter.states[dir] == platform.MountStateActive; mounted != tc.mounted {
				t.Errorf("mounted %t, want %t", mounted, tc.mounted)
			}
			if slices.Contains(pf.events, "service-start") || slices.Contains(pf.events, "supervisor") || len(pf.swarm.starts) != 0 {
				t.Errorf("events %v, starts %+v: a mount starts no container and no server", pf.events, pf.swarm.starts)
			}
		})
	}
}

// Not parallel: a published copy state consults the process environment.
// witness: internal/ops/pool_sleep.go | event.Kind = mate.CopyPark → _ = mate.CopyPark
// witness: internal/ops/pool_sleep.go | event := mate.CopyEvent{Kind: mate.CopyLinkLost} → event := mate.CopyEvent{Kind: mate.CopyPark}
func TestPoolSleep_LPSleepSaid_OnlyAPoolSeenStoppedPausesItsCopies(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ending int
		want   mate.CopyState
	}{
		{"seen stopped", 0, mate.CopyParked},
		{"still stopping", 1, mate.CopyUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "status.json")
			t.Setenv("ZCP_MATE_ENABLED", "1")
			t.Setenv(mate.EnvStatusFile, path)
			pf, client := newPoolSleepFixture(t, "ACTIVE")
			client.WithError("GetProcess", errors.New("zerops answered 503"))
			if err := mate.UpdateStatus(path, func(s *mate.Status) {
				for i := range s.Copies.Leases {
					s.Copies.Leases[i].State, s.Copies.Leases[i].StateAt = mate.CopyRunning, parkNow.Add(-time.Hour).Format(time.RFC3339Nano)
				}
			}); err != nil {
				t.Fatal(err)
			}
			svc, err := client.GetService(context.Background(), "svc-pool")
			if err != nil {
				t.Fatal(err)
			}
			client.ending = tc.ending
			synctest.Test(t, func(t *testing.T) {
				_, err = SleepPool(context.Background(), pf.deps, svc, parkNow.Add(-30*time.Minute))
			})
			if err != nil {
				t.Fatalf("SleepPool: %v", err)
			}
			status, err := mate.ReadStatus(path)
			if err != nil || len(status.Copies.Leases) != 1 {
				t.Fatalf("status %+v: %v", status, err)
			}
			if got := status.Copies.Leases[0].State; got != tc.want {
				t.Errorf("the copy reads %s, want %s", got, tc.want)
			}
		})
	}
}

// A Draft's wake on a running pool whose lease an agent parked starts that
// lease's container, as an unpark does, and brings the lease back.
// witness: internal/ops/pool_sleep.go | if verdict.container.Status == platform.SwarmContainerActive { → if true {
// witness: internal/ops/pool_sleep.go | if _, err := verdict.rp.api.Start(ctx, rec.ContainerID, rec.Lease); err != nil { → if err := error(nil); err != nil {
func TestPoolWake_LPDraftWakeParked_ARunningPoolsParkedLeaseIsUnparked(t *testing.T) {
	t.Parallel()
	pf, _ := newPoolSleepFixture(t, "ACTIVE")
	pf.swarm.containers[0].Status = platform.SwarmContainerStopped
	delete(pf.mounter.states, "/var/www/devpool-3")
	records, err := readLeaseRecords(pf.stateDir)
	if err != nil || len(records) != 1 {
		t.Fatalf("records %v: %v", records, err)
	}
	records[0].HQ = &hq.RepoRef{AppID: "app-1", Repo: "web"}
	if err := writeLeaseRecord(pf.stateDir, records[0]); err != nil {
		t.Fatal(err)
	}
	var woken []PoolWake
	synctest.Test(t, func(t *testing.T) {
		woken, err = WakeDraftPools(context.Background(), pf.deps, "app-1", "feat-x")
	})
	if err != nil || len(woken) != 1 || woken[0].Err != nil {
		t.Fatalf("the wake answered %+v (%v); want devpool woken", woken, err)
	}
	if len(pf.swarm.starts) != 1 || pf.swarm.starts[0].id != "c-3" {
		t.Errorf("starts %+v: want the parked c-3 started once", pf.swarm.starts)
	}
	if pf.mounter.states["/var/www/devpool-3"] != platform.MountStateActive {
		t.Error("devpool-3 is not mounted after its wake")
	}
	if slices.Contains(pf.events, "service-start") {
		t.Errorf("events %v: a running pool is not started", pf.events)
	}
}

// A pool's wake answered to a wake's caller says it did not wake where
// WakePool leaves that to its caller: the pool's service not read, or a
// lease the wake did not bring back.
// witness: internal/ops/pool_sleep.go | return "", fmt.Sprintf("the service of pool %s could not be read: %v", pool, err), nil → return "", "", nil
// witness: internal/ops/pool_sleep.go | if err != nil || v.State != LeaseStateHeld || v.supervisorDown { → if err != nil || v.supervisorDown {
// witness: internal/ops/pool_sleep.go | if err == nil && unsure != "" { → if false {
// witness: internal/ops/pool_sleep.go | if err != nil || v.State != LeaseStateHeld || v.supervisorDown { → if err != nil || v.State != LeaseStateHeld {
// witness: internal/ops/lease_park.go | r.outcome != leaseSupervisorStarted && r.outcome != leaseSupervisorAbsent) → r.outcome != leaseSupervisorStarted)
func TestPoolWake_LPPoolWakeSaid_APoolThatDidNotWakeIsSaidSo(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		readErr   error
		unready   int
		failStart bool
		// absent: the pool's image carries no supervisor, no dev pool; it woke.
		absent bool
	}{
		{"its service not read", errors.New("refused"), 0, false, false},
		{"its lease not brought back", nil, 1 << 30, false, false},
		{"its lease's supervisor not started", nil, 0, true, false},
		{"a pool with no supervisor in its image", nil, 0, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pf, client := newPoolSleepFixture(t, "STOPPED")
			client.readErr = tc.readErr
			pf.ssh.unready = tc.unready
			pf.ssh.c.FailStart = tc.failStart
			pf.ssh.c.Installed = !tc.absent
			var woken []PoolWake
			synctest.Test(t, func(t *testing.T) {
				woken = WakePools(context.Background(), pf.deps, []string{testPoolHost})
			})
			if len(woken) != 1 || (woken[0].Err == nil) != tc.absent {
				t.Errorf("WakePools answered %+v; want the pool said not woken unless no supervisor belongs to it", woken)
			}
		})
	}
}

// witness: internal/ops/pool_sleep.go | if marked && used.After(quietFrom) { → if marked && used.Before(time.Time{}) {
// witness: internal/ops/pool_sleep.go | if err := d.Host.unmountLease(ctx, d, rec); err != nil { → if err := error(nil); err != nil {
func TestPoolSleep_LPPoolSleep_AQuietPoolUnmountsThenStops(t *testing.T) {
	t.Parallel()
	quietFrom := parkNow.Add(-30 * time.Minute)
	for _, tc := range []struct {
		name   string
		usedAt time.Time
		slept  bool
		want   []string
	}{
		{"nobody used it since the sweep read it", quietFrom.Add(-time.Hour), true, []string{"unmount", "service-stop"}},
		{"a call used it since", quietFrom.Add(time.Minute), false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pf, client := newPoolSleepFixture(t, "ACTIVE")
			if err := MarkPoolUsed(pf.stateDir, testPoolHost, tc.usedAt); err != nil {
				t.Fatal(err)
			}
			svc, err := client.GetService(context.Background(), "svc-pool")
			if err != nil {
				t.Fatal(err)
			}
			var out PoolSlept
			synctest.Test(t, func(t *testing.T) {
				out, err = SleepPool(context.Background(), pf.deps, svc, quietFrom)
			})
			if err != nil {
				t.Fatalf("SleepPool: %v", err)
			}
			if out.Slept != tc.slept || !slices.Equal(pf.events, tc.want) {
				t.Errorf("slept %t with events %v, want %t with %v: a pool sleeps only unused, and unmounts each lease before its stop", out.Slept, pf.events, tc.slept, tc.want)
			}
		})
	}
}

// witness: internal/ops/pool_sleep.go | case err == nil && ProcessEndError(ended.Status, ended.FailReason) != nil: → case false:
func TestPoolSleep_LPSleepUnfinished_AStopThatDoesNotFinishPutsTheLeasesBack(t *testing.T) {
	t.Parallel()
	for _, status := range []string{platform.ProcessStatusFailed, platform.ProcessStatusCanceled} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			pf, client := newPoolSleepFixture(t, "ACTIVE")
			client.WithProcess(&platform.Process{ID: "proc-stop-svc-pool", Status: status})
			svc, err := client.GetService(context.Background(), "svc-pool")
			if err != nil {
				t.Fatal(err)
			}
			var out PoolSlept
			synctest.Test(t, func(t *testing.T) {
				out, err = SleepPool(context.Background(), pf.deps, svc, parkNow.Add(-30*time.Minute))
			})
			if err != nil {
				t.Fatalf("SleepPool: %v", err)
			}
			if out.Slept || out.Why == "" {
				t.Errorf("a %s stop answered slept %t (%q), want not slept with why", status, out.Slept, out.Why)
			}
			if pf.mounter.states["/var/www/devpool-3"] != platform.MountStateActive {
				t.Errorf("after a %s stop /var/www/devpool-3 is not mounted again: the pool runs on with its leases unmounted", status)
			}
		})
	}
}

// witness: internal/ops/pool_sleep.go | if readErr != nil || pool == nil || pool.Status.Stands() != platform.RunStopped { → if false {
func TestPoolSleep_LPSleepUnseen_AStopNotSeenToEndLeavesAStoppedPoolsLeasesUnmounted(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		ending int
		slept  bool
	}{
		{"the pool reads stopped", 0, true},
		{"the pool reads stopping", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pf, client := newPoolSleepFixture(t, "ACTIVE")
			client.WithError("GetProcess", errors.New("zerops answered 503"))
			svc, err := client.GetService(context.Background(), "svc-pool")
			if err != nil {
				t.Fatal(err)
			}
			client.mu.Lock()
			client.ending = tc.ending
			client.mu.Unlock()
			var out PoolSlept
			synctest.Test(t, func(t *testing.T) {
				out, err = SleepPool(context.Background(), pf.deps, svc, parkNow.Add(-30*time.Minute))
			})
			if err != nil {
				t.Fatalf("SleepPool: %v", err)
			}
			if out.Slept != tc.slept {
				t.Errorf("a lost stop read where %s answered slept %t (%q), want %t", tc.name, out.Slept, out.Why, tc.slept)
			}
			if pf.mounter.states["/var/www/devpool-3"] == platform.MountStateActive {
				t.Errorf("a lost stop read where %s mounted /var/www/devpool-3 again: reads of a stopped pool's mount hang", tc.name)
			}
		})
	}
}

// witness: internal/ops/pool_limits.go | cause = &poolAsleepError{pool: pool, err: cause} → _ = pool
// witness: internal/ops/pool_limits.go | return word == platform.RunStopped || word == platform.RunStopping → return word == platform.RunStopped
func TestLeaseCheck_LPAsleep_AStoppedPoolSleepsAndNothingElseDoes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status string
		asleep bool
	}{
		{"STOPPED", true},
		{"STOPPING", true},
		{"STARTING", false},
		{"ACTIVE", false},
	} {
		t.Run(tc.status, func(t *testing.T) {
			t.Parallel()
			fx := poolStatusFixture(t, tc.status, tc.status)
			recordLease(t, fx.stateDir, testPoolHost, "svc-pool", 3, "feat-x")
			fx.swarm.renewErr = noRouteToHost()
			_, _, err := LeaseTargetChecked(context.Background(), fx.deps, "devpool-3", "mounted at boot")
			if err == nil {
				t.Fatal("the check vouched for a lease its orchestrator did not answer about")
			}
			pool, asleep := PoolAsleep(err)
			if asleep != tc.asleep || (asleep && pool != testPoolHost) {
				t.Errorf("asleep = %t (pool %q), want %t: only a stopped pool's service says its pool sleeps (%v)", asleep, pool, tc.asleep, err)
			}
		})
	}
}

// listAskedSwarm says whether the orchestrator was asked for its containers.
type listAskedSwarm struct {
	SwarmAPI

	asked *bool
}

func (s listAskedSwarm) Containers(ctx context.Context) ([]platform.SwarmContainer, error) {
	*s.asked = true
	return s.SwarmAPI.Containers(ctx)
}

// LP-DOWNREAD — A status read of a pool whose service reads stopped, or being started, asks its orchestrator nothing: its leases stay held and unverified and say which; a listing that lags a running pool is confirmed by id first.
// witness: internal/ops/lease.go | if d.Client != nil && poolAnswersNothing(rp.svc.Status) { → if false {
// witness: internal/ops/lease.go | if status, _ := poolRunStatus(ctx, d, rp); poolAnswersNothing(status) { → if status := rp.svc.Status; true {
func TestLeaseStatus_LPDownRead_AsksNoOrchestratorOfAPoolThatDoesNotRun(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, listed, byID, down string
		asked                    bool
	}{
		{name: "asleep", listed: "STOPPED", byID: "STOPPED", down: LeasePoolAsleep},
		{name: "starting", listed: "STARTING", byID: "STARTING", down: LeasePoolStarting},
		{name: "listed late", listed: "STOPPED", byID: "ACTIVE", asked: true},
		{name: "running", listed: "ACTIVE", byID: "ACTIVE", asked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fx := poolStatusFixture(t, tc.listed, tc.byID)
			recordLease(t, fx.stateDir, testPoolHost, "svc-pool", 3, "feat-x")
			swarm, asked := fx.deps.Swarm, false
			fx.deps.Swarm = func(url, token string) SwarmAPI {
				return listAskedSwarm{SwarmAPI: swarm(url, token), asked: &asked}
			}
			status, err := LeaseStatus(t.Context(), fx.deps, "")
			if err != nil {
				t.Fatal(err)
			}
			if asked != tc.asked {
				t.Errorf("asked the orchestrator = %t, want %t", asked, tc.asked)
			}
			if len(status.Leases) != 1 || status.Leases[0].PoolDown != tc.down {
				t.Fatalf("leases = %+v, want one whose pool is %q", status.Leases, tc.down)
			}
			if lease := status.Leases[0]; tc.down != "" && (lease.State != LeaseStateHeld || !lease.Unverified) {
				t.Errorf("lease = %s, unverified %t; want held and unverified: a stop keeps the lease", lease.State, lease.Unverified)
			}
		})
	}
}

// witness: internal/ops/lease_group.go | group, err := groupToRelease(ctx, d, repo, branch, pressed) → group, err := groupToRelease(ctx, d, repo, branch, true)
// witness: internal/ops/lease_group.go | if svc, err := d.Client.GetService(ctx, r.PoolServiceID); err == nil && svc != nil && poolStopped(svc.Status) { → if svc, err := d.Client.GetService(ctx, r.PoolServiceID); err == nil && svc != nil && false {
func TestLeaseRelease_LPSettledWake_TheReleaseAtASettledHeadWakesAndMarksNoPool(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status string
		asleep bool
	}{
		{"a sleeping pool", "STOPPED", true},
		{"a running pool", "ACTIVE", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pf, _ := newPoolSleepFixture(t, tc.status)
			var err error
			synctest.Test(t, func(t *testing.T) {
				_, err = LeaseReleaseGroupAtHead(context.Background(), pf.deps, testRepo, "feat-x", "0123456789abcdef0123456789abcdef01234567",
					func([]LeaseTargetInfo) bool { return true })
			})
			if pool, asleep := PoolAsleep(err); asleep != tc.asleep || (asleep && pool != testPoolHost) {
				t.Errorf("refused as asleep = %t (pool %q), want %t (%v)", asleep, pool, tc.asleep, err)
			}
			if slices.Contains(pf.events, "service-start") {
				t.Errorf("events = %v: the release started the pool's service", pf.events)
			}
			if _, marked, _ := PoolUsedAt(pf.stateDir, testPoolHost); marked {
				t.Error("the release marked the pool used: nobody pressed it")
			}
		})
	}
}

// LP-WAKECOPY — A Draft's wake starts the dev servers its copy needs to read
// running when a stop left it asleep (copyServersToWake), on a running pool and
// on one it woke; any other wake of the pool starts no server a stop left
// stopped, and an older supervisor keeps the wake that starts nothing.
// witness: internal/ops/pool_sleep.go | note, err := wakeCopyServers(ctx, d, rec.alias(), rec.PoolHostname) → note, err := "", error(nil); _ = rec
// witness: internal/ops/copy_wake.go | if ds == nil || !ds.Supervisor.Supports(devsup.CapabilityCopyProcesses) { → if ds == nil {
func TestPoolWake_LPWakeCopy_ADraftsWakeStartsItsStoppedWorker(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		pool  string
		draft bool
		old   bool
		other bool
		want  devsup.Desired
	}{
		{"a Draft's wake on a running pool", "ACTIVE", true, false, false, devsup.DesiredRunning},
		{"a Draft's wake on a sleeping pool", "STOPPED", true, false, false, devsup.DesiredRunning},
		{"another Draft's wake on its pool", "ACTIVE", true, false, true, devsup.DesiredStopped},
		{"a use's wake of the sleeping pool", "STOPPED", false, false, false, devsup.DesiredStopped},
		{"an older supervisor", "ACTIVE", true, true, false, devsup.DesiredStopped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pf, _ := newPoolSleepFixture(t, tc.pool)
			pf.ssh.c.Running = true
			pf.ssh.c.Declaration = `{"version":1,"servers":[{"name":"worker","command":"node worker.js"}]}`
			pf.ssh.c.Servers = map[string]*devsup.ServerState{"worker": {Source: devsup.SourceDeclared, Desired: devsup.DesiredStopped, Status: devsup.StatusStopped}}
			if tc.old {
				pf.ssh.c.Capabilities = slices.DeleteFunc(slices.Clone(devsup.Capabilities), func(c string) bool { return c == devsup.CapabilityCopyProcesses })
			}
			records, err := readLeaseRecords(pf.stateDir)
			if err != nil || len(records) != 1 {
				t.Fatalf("records %v: %v", records, err)
			}
			records[0].HQ = &hq.RepoRef{AppID: "app-1", Repo: "web"}
			if err := writeLeaseRecord(pf.stateDir, records[0]); err != nil {
				t.Fatal(err)
			}
			branch := "feat-x"
			if tc.other {
				branch = "feat-y"
			}
			var woken []PoolWake
			synctest.Test(t, func(t *testing.T) {
				if tc.draft {
					woken, err = WakeDraftPools(context.Background(), pf.deps, "app-1", branch)
				} else {
					woken = WakePools(context.Background(), pf.deps, []string{testPoolHost})
				}
			})
			if err != nil || (!tc.other && (len(woken) != 1 || woken[0].Err != nil)) {
				t.Fatalf("the wake answered %+v (%v); want devpool woken", woken, err)
			}
			if got := pf.ssh.c.Servers["worker"].Desired; got != tc.want {
				t.Errorf("worker desired %s after the wake, want %s (%+v)", got, tc.want, woken)
			}
		})
	}
}

// LP-WAKEDEV — A Draft's wake starts the stopped dev server of a standalone
// dev service, also one on a port a pool copy reserves, and says so of one
// zcp cannot start or whose declaration
// it cannot read.
// witness: internal/ops/copy_wake.go | names := copyServersToWake(ds, false) → names := copyServersToWake(ds, true)
// witness: internal/ops/copy_wake.go | return "", fmt.Errorf("%s: its dev servers could not be read: %w", host, err) → return "", nil
// witness: internal/ops/copy_wake.go | if ds.DeclarationErr != nil { → if false {
// witness: internal/ops/copy_wake.go | errors.As(err, &none) && !none.Installed → errors.As(err, &none) && none.Installed
func TestDevServiceWake_LPWakeDev_ADraftsWakeStartsItsStandaloneDevServer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		port         int
		down, absent bool
		file         string // its declaration, where not the one below
		want         devsup.Desired
	}{
		{"its stopped server", 8080, false, false, "", devsup.DesiredRunning},
		{"on a port a pool copy keeps for its preview", 3001, false, false, "", devsup.DesiredRunning},
		{"no supervisor runs", 8080, true, false, "", devsup.DesiredStopped},
		{"it has no supervisor: nothing of zcp's to wake", 8080, false, true, "", devsup.DesiredStopped},
		{"its declaration is half written", 8080, false, false, `{"version":1,"serv`, devsup.DesiredStopped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pf, _ := newPoolSleepFixture(t, "ACTIVE")
			pf.ssh.c.Running, pf.ssh.c.Installed = !tc.down, !tc.absent
			pf.ssh.c.Declaration = fmt.Sprintf(`{"version":1,"previewPortBase":3000,"servers":[{"name":"web","command":"node web.js","port":%d}]}`, tc.port)
			if tc.file != "" {
				pf.ssh.c.Declaration = tc.file
			}
			pf.ssh.c.Servers = map[string]*devsup.ServerState{"web": {Source: devsup.SourceDeclared, Desired: devsup.DesiredStopped, Status: devsup.StatusStopped}}
			var err error
			synctest.Test(t, func(t *testing.T) {
				_, err = WakeDevService(context.Background(), pf.deps, "appdev", "")
			})
			if fails := tc.down || tc.file != ""; (err != nil) != fails {
				t.Errorf("the wake answered %v, want an error %t", err, fails)
			}
			if got := pf.ssh.c.Servers["web"].Desired; got != tc.want {
				t.Errorf("the dev server is desired %s, want %s", got, tc.want)
			}
		})
	}
}

// copyServersToWake starts what the copy's state is read from, and only
// while nothing of it is wanted running.
// witness: internal/ops/copy_wake.go | return []string{preview.Name} → return nil
// witness: internal/ops/copy_wake.go | return nil // the copy reads stopped whatever runs → continue
// witness: internal/ops/copy_wake.go | case st.Desired != devsup.DesiredStopped: → case st.Desired == "":
// witness: internal/ops/copy_wake.go | if len(auto) > 0 { → if false {
func TestPoolWake_LPWakeCopyServers_WhatACopyNeedsToReadRunning(t *testing.T) {
	t.Parallel()
	off := false
	worker := devsup.Server{Name: "worker", Command: "w"}
	manual := devsup.Server{Name: "mailer", Command: "m", Autostart: &off}
	web := devsup.Server{Name: "web", Command: "web", Port: 3000}
	api := devsup.Server{Name: "api", Command: "api", Port: 3001}
	state := func(desired map[string]devsup.Desired) devsup.State {
		s := devsup.State{Servers: map[string]devsup.ServerState{}}
		for n, d := range desired {
			s.Servers[n] = devsup.ServerState{Source: devsup.SourceDeclared, Desired: d}
		}
		return s
	}
	for _, tc := range []struct {
		name    string
		servers []devsup.Server
		desired map[string]devsup.Desired
		want    []string
	}{
		{"a stopped worker", []devsup.Server{worker}, map[string]devsup.Desired{"worker": devsup.DesiredStopped}, []string{"worker"}},
		{"a running worker", []devsup.Server{worker, manual}, map[string]devsup.Desired{"worker": devsup.DesiredRunning, "mailer": devsup.DesiredStopped}, nil},
		{"the autostart ones, not the manual", []devsup.Server{worker, manual}, map[string]devsup.Desired{"worker": devsup.DesiredStopped, "mailer": devsup.DesiredStopped}, []string{"worker"}},
		{"only manual ones: all", []devsup.Server{manual}, map[string]devsup.Desired{"mailer": devsup.DesiredStopped}, []string{"mailer"}},
		{"a stopped preview server", []devsup.Server{web, worker}, map[string]devsup.Desired{"web": devsup.DesiredStopped, "worker": devsup.DesiredStopped}, []string{"web"}},
		{"ported servers, none preview", []devsup.Server{web, api, worker}, map[string]devsup.Desired{"web": devsup.DesiredStopped, "api": devsup.DesiredStopped, "worker": devsup.DesiredStopped}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ds := &DevServers{Hostname: "devpool-3", Service: "devpool", Declared: devsup.Declaration{Version: 1, Servers: tc.servers},
				Supervisor: SupervisorVersion{Capabilities: devsup.Capabilities}, State: state(tc.desired)}
			if got := copyServersToWake(ds, true); !slices.Equal(got, tc.want) {
				t.Errorf("copyServersToWake = %v, want %v", got, tc.want)
			}
		})
	}
}

// LP-WAKECOPYOTHER — A Draft's wake of a sleeping pool brings back every lease on
// it but starts the stopped servers of that Draft's copies only: another
// Draft's worker an agent stopped stays stopped.
// witness: internal/ops/pool_sleep.go | mine := onPool(w.Pool) → mine, _ := poolRecords(d.StateDir, w.Pool)
func TestPoolWake_LPWakeCopyOther_AnotherDraftsStoppedWorkerStaysStopped(t *testing.T) {
	t.Parallel()
	pf, _ := newPoolSleepFixture(t, "STOPPED")
	recordLeaseAt(t, pf.stateDir, testPoolHost, "svc-pool", 4, "feat-y", testRepo, parkNow.Add(-24*time.Hour))
	pf.swarm.containers = append(pf.swarm.containers, reservedContainer("c-4", 4))
	worker := func() *devservertest.Container {
		return &devservertest.Container{
			Installed: true, Running: true, SupervisorVersion: "v9.504.0", Formats: []int{1}, Capabilities: slices.Clone(devsup.Capabilities),
			Declaration: `{"version":1,"servers":[{"name":"worker","command":"node worker.js"}]}`,
			Servers:     map[string]*devsup.ServerState{"worker": {Source: devsup.SourceDeclared, Desired: devsup.DesiredStopped, Status: devsup.StatusStopped}},
		}
	}
	mine, other := worker(), worker()
	pf.ssh.byHost = map[string]*devservertest.Container{"devpool-3": mine, "devpool-4": other}
	records, err := readLeaseRecords(pf.stateDir)
	if err != nil || len(records) != 2 {
		t.Fatalf("records %v: %v", records, err)
	}
	for _, rec := range records {
		rec.HQ = &hq.RepoRef{AppID: "app-1", Repo: "web"}
		if err := writeLeaseRecord(pf.stateDir, rec); err != nil {
			t.Fatal(err)
		}
	}
	var woken []PoolWake
	synctest.Test(t, func(t *testing.T) {
		woken, err = WakeDraftPools(context.Background(), pf.deps, "app-1", "feat-x")
	})
	if err != nil || len(woken) != 1 || woken[0].Err != nil {
		t.Fatalf("the wake answered %+v (%v); want devpool woken", woken, err)
	}
	if got := mine.Servers["worker"].Desired; got != devsup.DesiredRunning {
		t.Errorf("feat-x's worker desired %s, want running: the press asks its Draft awake", got)
	}
	if got := other.Servers["worker"].Desired; got != devsup.DesiredStopped {
		t.Errorf("feat-y's worker desired %s, want stopped: another Draft's wake starts none of its servers", got)
	}
}
