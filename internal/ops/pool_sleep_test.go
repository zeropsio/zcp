// Tests for: ops/pool_sleep.go — a Mate's dev pool sleeps whole and wakes on
// use (docs/spec-mate.md §2.8f, docs/spec-workflows.md §8 DP-43).
package ops

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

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
	events *[]string
}

func (c *poolPowerClient) GetService(ctx context.Context, id string) (*platform.ServiceStack, error) {
	svc, err := c.Mock.GetService(ctx, id)
	if err != nil || id != "svc-pool" {
		return svc, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	read := *svc
	read.Status = c.status
	if c.ending > 0 {
		c.ending--
		read.Status = "STOPPING"
	}
	return &read, nil
}

func (c *poolPowerClient) StartService(ctx context.Context, id string) (*platform.Process, error) {
	c.mu.Lock()
	c.status = platform.ServiceStatusActive
	*c.events = append(*c.events, "service-start")
	c.mu.Unlock()
	return c.Mock.StartService(ctx, id)
}

func (c *poolPowerClient) StopService(ctx context.Context, id string) (*platform.Process, error) {
	c.mu.Lock()
	c.status = platform.ServiceStatusStopped
	*c.events = append(*c.events, "service-stop")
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
	client := &poolPowerClient{Mock: mock, status: status, events: &pf.events}
	pf.deps.Client, pf.deps.MateEnabled, pf.deps.Env = client, true, mateLiveEnv
	if status == platform.ServiceStatusStopped {
		delete(pf.mounter.states, "/var/www/devpool-3")
	}
	return pf, client
}

// witness: internal/ops/pool_sleep.go | if err != nil || svc == nil || svc.IsLive() { → if err != nil || svc == nil {
// witness: internal/ops/pool_sleep.go | case err == nil && svc != nil && svc.Status == platform.ServiceStatusStopped && !started: → case err == nil && svc != nil && svc.Status == platform.ServiceStatusStopped && !started && false:
// witness: internal/ops/pool_sleep.go | v, err := unparkStarted(ctx, d, rp, rec, true, false, nil) → v, err, _ := LeaseView{}, error(nil), rp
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
		{"a stopped pool in a Mate", platform.ServiceStatusStopped, 0, true, []string{"service-start", "ssh-ready", "mount", "supervisor"}, true},
		{"a pool whose stop still ends", platform.ServiceStatusStopped, 2, true, []string{"service-start", "ssh-ready", "mount", "supervisor"}, true},
		{"a running pool in a Mate", platform.ServiceStatusActive, 0, true, nil, true},
		{"a stopped pool outside a Mate", platform.ServiceStatusStopped, 0, false, nil, false},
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
			pf, client := newPoolSleepFixture(t, platform.ServiceStatusActive)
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
			pf, client := newPoolSleepFixture(t, platform.ServiceStatusActive)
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

// witness: internal/ops/pool_sleep.go | if readErr == nil && pool != nil && pool.IsLive() { → if readErr == nil && pool != nil && pool.Status != "" {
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
			pf, client := newPoolSleepFixture(t, platform.ServiceStatusActive)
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
// witness: internal/ops/pool_limits.go | return status == platform.ServiceStatusStopped || status == "STOPPING" → return status == platform.ServiceStatusStopped
func TestLeaseCheck_LPAsleep_AStoppedPoolSleepsAndNothingElseDoes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status string
		asleep bool
	}{
		{platform.ServiceStatusStopped, true},
		{"STOPPING", true},
		{"STARTING", false},
		{platform.ServiceStatusActive, false},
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

// witness: internal/ops/lease_group.go | group, err := groupToRelease(ctx, d, repo, branch, settledHead == "") → group, err := groupToRelease(ctx, d, repo, branch, true)
// witness: internal/ops/lease_group.go | if svc, err := d.Client.GetService(ctx, r.PoolServiceID); err == nil && svc != nil && poolStopped(svc.Status) { → if svc, err := d.Client.GetService(ctx, r.PoolServiceID); err == nil && svc != nil && false {
func TestLeaseRelease_LPSettledWake_TheReleaseAtASettledHeadWakesAndMarksNoPool(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status string
		asleep bool
	}{
		{"a sleeping pool", platform.ServiceStatusStopped, true},
		{"a running pool", platform.ServiceStatusActive, false},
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
