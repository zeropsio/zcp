package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/devservertest"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// witness: internal/tools/mate_copies.go | case _, ok := <-watcher.Errors: → case _, ok := <-watcher.Events:
func TestMateCopies_MCWatchLoss_RefreshesCreatedAndRemovedServices(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		present bool
		before  []mate.DevCopyStatus
		want    []string
	}{
		{name: "created", present: true, want: []string{"appdev"}},
		{name: "removed", before: []mate.DevCopyStatus{{Hostname: "appdev"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "status.json")
				if tc.present {
					if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{Hostname: "appdev", Stages: []topology.StageRef{{Hostname: "appstage"}}}); err != nil {
						t.Fatal(err)
					}
				}
				if err := mate.UpdateStatus(path, func(s *mate.Status) { s.Copies = &mate.CopyStatus{DevServices: tc.before} }); err != nil {
					t.Fatal(err)
				}
				ssh := &leaseStubSSH{fn: func(string) ([]byte, error) { return nil, errors.New("link unavailable") }}
				o := &mateCopyObserver{stateDir: dir, statusPath: path, log: func(string) {}, ssh: ssh,
					deps: func(context.Context) (devGitDeps, bool) { return devGitDeps{}, false },
					done: make(chan mateCopyWaited, 1), scanDone: make(chan struct{}, 1),
					active: map[mateCopyWaitKey]mateCopyActive{}, seen: map[mateCopyWaitKey]string{}}
				watcher := &fsnotify.Watcher{Events: make(chan fsnotify.Event), Errors: make(chan error, 1)}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go o.run(ctx, watcher, make(chan struct{}))
				watcher.Errors <- errors.New("events lost")
				synctest.Wait()
				status, err := mate.ReadStatus(path)
				if err != nil {
					t.Fatal(err)
				}
				hosts := make([]string, 0, len(status.Copies.DevServices))
				for _, dev := range status.Copies.DevServices {
					hosts = append(hosts, dev.Hostname)
				}
				if !slices.Equal(hosts, tc.want) {
					t.Fatalf("dev services = %v, want %v", hosts, tc.want)
				}
			})
		})
	}
}

// witness: internal/tools/mate_copies.go | dev.State, _ = mate.NextCopyState(dev.State, mate.CopyEvent{Kind: mate.CopyLinkLost}) → dev.State, _ = mate.NextCopyState(dev.State, mate.CopyEvent{Kind: mate.CopyStop})
func TestMateCopies_MCBoot_ClassicCopiesStartUnknown(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 11, 27, 7, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		previous bool
		at       time.Time
		want     mate.CopyState
	}{{"new", false, time.Time{}, mate.CopyUnknown}, {"existing", true, base, mate.CopyUnknown}, {"newer report", true, base.Add(2 * time.Minute), mate.CopyRunning}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "status.json")
			if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{Hostname: "appdev", Stages: []topology.StageRef{{Hostname: "appstage"}}}); err != nil {
				t.Fatal(err)
			}
			if tc.previous {
				if err := mate.UpdateStatus(path, func(s *mate.Status) {
					s.Copies = &mate.CopyStatus{DevServices: []mate.DevCopyStatus{{Hostname: "appdev", State: mate.CopyRunning, StateAt: tc.at.Format(time.RFC3339Nano)}}}
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := reconcileMateDevServicesAtBoot(dir, path, base.Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			status, err := mate.ReadStatus(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := status.Copies.DevServices[0].State; got != tc.want {
				t.Fatalf("boot copy = %s, want %s", got, tc.want)
			}
		})
	}
}

// witness: internal/ops/mate_server_wait.go | &mateCopyServerRead{servers, ds.ReadAt} → &mateCopyServerRead{servers: servers}
func TestMateCopies_MCBootLeaseServers_PublishesCurrentServers(t *testing.T) {
	t.Parallel()
	const previewURL = "https://devpool-abc1-9003.prg1.zerops.app"
	type server struct{ name, status, url string }
	for _, tc := range []struct {
		name   string
		silent bool
		want   []server
	}{
		{name: "held Draft with a running server", want: []server{{"web", "running", previewURL}, {"worker", "stopped", ""}}},
		{name: "unread supervisor", silent: true, want: []server{{"web", "starting", previewURL}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "status.json")
				writeDevpoolLeaseFile(t, dir)
				previous := time.Now().UTC().Add(-time.Minute)
				if err := ops.PublishMateLeases(dir, path); err != nil {
					t.Fatal(err)
				}
				if err := mate.UpdateStatus(path, func(s *mate.Status) {
					lease := &s.Copies.Leases[0]
					lease.State, lease.StateAt = mate.CopyStarting, previous.Format(time.RFC3339Nano)
					lease.DevServers = &[]topology.DevServerState{{Name: "web", Port: 3000, Status: "starting", URL: previewURL, ReadAt: previous}}
					lease.DevServersReadAt = lease.StateAt
				}); err != nil {
					t.Fatal(err)
				}
				if err := ops.PublishMateLeasesAtBoot(dir, path, previous.Add(time.Second)); err != nil {
					t.Fatal(err)
				}
				pool := platform.ServiceStack{ID: "svc-pool", Name: "devpool", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"), SubdomainAccess: true,
					Ports:                []platform.Port{{Port: 9003, Protocol: "tcp", HTTPSupport: true}},
					ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "swarm@1"}}
				client := platform.NewMock().WithServices([]platform.ServiceStack{pool}).WithService(&pool).
					WithProject(&platform.Project{ID: "proj-1", SubdomainHost: "abc1.prg1.zerops.app"}).
					WithServiceEnv("svc-pool", []platform.ServiceEnvVar{{Key: "API_TOKEN", Content: "test-bearer"}})
				container := devservertest.NewSupervised(`{"version":1,"previewPortBase":9000,"servers":[{"name":"web","port":3000,"command":"run web","preview":true},{"name":"worker","command":"run worker"}]}`)
				container.StableNumber = 3
				container.Servers["worker"].Status = devsup.StatusStopped
				container.Silent = tc.silent
				deps := ops.LeaseDeps{Client: client, ProjectID: "proj-1", StateDir: dir, SSH: container,
					Swarm: func(string, string) ops.SwarmAPI { return mateCopySwarm{} }, Env: func(string) (string, bool) { return "", false }}
				observer := &mateCopyObserver{statusPath: path, log: func(message string) { t.Log(message) }}
				for attempt := range 2 {
					observer.readLease(t.Context(), deps, heldLeaseTarget(t, path))
					synctest.Wait()
					status, err := mate.ReadStatus(path)
					if err != nil {
						t.Fatal(err)
					}
					read := status.Copies.Leases[0].DevServers
					var got []server
					if read != nil {
						for _, v := range *read {
							got = append(got, server{v.Name, v.Status, v.URL})
						}
					}
					if !slices.Equal(got, tc.want) {
						t.Fatalf("boot read %d published %+v, want %+v", attempt+1, got, tc.want)
					}
				}
			})
		})
	}
}

// witness: internal/tools/mate_copies.go | if _, asleep := ops.PoolAsleep(checkErr); asleep { → if _, asleep := ops.PoolAsleep(nil); asleep {
func TestMateCopies_MCBootAsleep_ALeaseOfAStoppedPoolIsParked(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status string
		want   mate.CopyState
	}{
		{"STOPPED", mate.CopyParked},
		{"ACTIVE", mate.CopyUnknown},
	} {
		t.Run(tc.status, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "status.json")
				writeDevpoolLeaseFile(t, dir)
				if err := ops.PublishMateLeases(dir, path); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Second)
				if err := ops.PublishMateLeasesAtBoot(dir, path, time.Now().UTC()); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Second)
				pool := platform.ServiceStack{ID: "svc-pool", Name: "devpool", ProjectID: "proj-1", Status: platform.ReadServiceStatus(tc.status),
					ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "swarm@1"}}
				client := platform.NewMock().WithServices([]platform.ServiceStack{pool}).WithService(&pool).
					WithProject(&platform.Project{ID: "proj-1"}).
					WithServiceEnv("svc-pool", []platform.ServiceEnvVar{{Key: "API_TOKEN", Content: "test-bearer"}})
				deps := ops.LeaseDeps{Client: client, ProjectID: "proj-1", StateDir: dir,
					Swarm: func(string, string) ops.SwarmAPI { return unansweringSwarm{} }, Env: func(string) (string, bool) { return "", false }}
				observer := &mateCopyObserver{stateDir: dir, statusPath: path, log: func(message string) { t.Log(message) }}
				observer.readLease(t.Context(), deps, heldLeaseTarget(t, path))
				synctest.Wait()
				status, err := mate.ReadStatus(path)
				if err != nil {
					t.Fatal(err)
				}
				if got := status.Copies.Leases[0].State; got != tc.want {
					t.Errorf("boot copy = %s, want %s: a lease of a stopped pool is parked, one an orchestrator did not answer about stays unknown", got, tc.want)
				}
			})
		})
	}
}

// heldLeaseTarget is the first lease the status file at path holds.
func heldLeaseTarget(t *testing.T, path string) ops.MateCopyTarget {
	t.Helper()
	status, err := mate.ReadStatus(path)
	if err != nil {
		t.Fatal(err)
	}
	lease := status.Copies.Leases[0]
	return ops.MateCopyTarget{Hostname: lease.Alias, Pool: lease.Pool, Branch: lease.Branch, AcquiredAt: lease.AcquiredAt, State: lease.State, StateAt: lease.StateAt}
}

// unansweringSwarm is an orchestrator that does not answer, as one of a
// stopped pool does (the address resolves, nothing listens).
type unansweringSwarm struct{ ops.SwarmAPI }

func (unansweringSwarm) Renew(context.Context, string, string) (platform.SwarmContainer, error) {
	return platform.SwarmContainer{}, platform.NewPlatformError(platform.ErrNetworkError, "the orchestrator at http://orch.devpool.zerops did not answer: connect: connection refused", "")
}

// witness: internal/tools/mate_copies.go | for reads := from; ; reads++ { → for reads := from; reads < 1; reads++ {
func TestMateCopies_MCReread_AnUnknownCopyIsReadUntilAReadAnswers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                 string
		sshDown, depsMissing bool
	}{
		{name: "its read failed", sshDown: true},
		{name: "no platform client yet", depsMissing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "status.json")
				if err := mate.UpdateStatus(path, func(s *mate.Status) {
					s.Copies = &mate.CopyStatus{DevServices: []mate.DevCopyStatus{{Hostname: "appdev", State: mate.CopyUnknown,
						StateAt: time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)}}}
				}); err != nil {
					t.Fatal(err)
				}
				ssh := &downSSH{Container: devservertest.NewSupervised(`{"version":1,"servers":[{"name":"web","port":3000,"command":"run web","preview":true}]}`)}
				ssh.down.Store(tc.sshDown)
				var depsMissing atomic.Bool
				depsMissing.Store(tc.depsMissing)
				client := platform.NewMock().WithProject(&platform.Project{ID: "proj-1"})
				o := &mateCopyObserver{stateDir: dir, statusPath: path, log: func(message string) { t.Log(message) },
					done: make(chan mateCopyWaited, 1), active: map[mateCopyWaitKey]mateCopyActive{}, seen: map[mateCopyWaitKey]string{},
					deps: func(context.Context) (devGitDeps, bool) {
						return devGitDeps{client: client, ssh: ssh, rt: runtime.Info{ProjectID: "proj-1"}}, !depsMissing.Load()
					}}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				state := func() mate.CopyState {
					status, err := mate.ReadStatus(path)
					if err != nil {
						t.Fatal(err)
					}
					return status.Copies.DevServices[0].State
				}
				o.observe(ctx)
				synctest.Wait()
				if got := state(); got != mate.CopyUnknown {
					t.Fatalf("after the first read the copy is %s, want unknown", got)
				}
				ssh.down.Store(false)
				depsMissing.Store(false)
				time.Sleep(time.Minute)
				synctest.Wait()
				if got := state(); got != mate.CopyRunning {
					t.Fatalf("a minute after its first read failed the running copy is %s, want running", got)
				}
			})
		})
	}
}

// witness: internal/tools/mate_copies.go | ctx = context.WithoutCancel(ctx) → _ = context.WithoutCancel(ctx)
func TestMateCopies_MCRereadServes_AReReadDraftStoresItsAddress(t *testing.T) {
	t.Parallel()
	const previewURL = "https://devpool-abc1-9003.prg1.zerops.app"
	for _, tc := range []struct{ name, decl string }{
		{name: "a declared preview server", decl: `{"version":1,"previewPortBase":9000,"servers":[{"name":"web","port":3000,"command":"run web","preview":true}]}`},
		{name: "the one ported server", decl: `{"version":1,"previewPortBase":9000,"servers":[{"name":"web","port":3000,"command":"run web"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "status.json")
				writeDevpoolLeaseFile(t, dir)
				if err := ops.PublishMateLeases(dir, path); err != nil {
					t.Fatal(err)
				}
				if err := mate.UpdateStatus(path, func(s *mate.Status) {
					lease := &s.Copies.Leases[0]
					lease.State, lease.StateAt = mate.CopyUnknown, time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
				}); err != nil {
					t.Fatal(err)
				}
				// The pool as the platform answers it live: subdomain on, active,
				// its preview ports declared tcp with an http scheme.
				pool := platform.ServiceStack{ID: "svc-pool", Name: "devpool", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"), SubdomainAccess: true,
					Ports:                []platform.Port{{Port: 9003, Protocol: "tcp", Scheme: "http"}},
					ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "swarm@1"}}
				changed := make(chan struct{}, 1)
				client := &replacingClient{Mock: platform.NewMock().WithServices([]platform.ServiceStack{pool}).WithService(&pool).
					WithProject(&platform.Project{ID: "proj-1", SubdomainHost: "abc1.prg1.zerops.app"}).
					WithServiceEnv("svc-pool", []platform.ServiceEnvVar{{Key: "API_TOKEN", Content: "test-bearer"}}), changed: changed}
				container := devservertest.NewSupervised(tc.decl)
				container.StableNumber = 3
				ssh := heldWaitSSH{container}
				read := &checkoutReadSSH{heldWaitSSH: ssh, changed: changed}
				o := &mateCopyObserver{stateDir: dir, statusPath: path, log: func(message string) { t.Log(message) }, ssh: ssh,
					done: make(chan mateCopyWaited, 4), scanDone: make(chan struct{}, 1),
					active: map[mateCopyWaitKey]mateCopyActive{}, seen: map[mateCopyWaitKey]string{}, checkoutRead: map[mateCopyWaitKey]bool{},
					deps: func(context.Context) (devGitDeps, bool) {
						return devGitDeps{client: client, ssh: read, swarm: func(string, string) ops.SwarmAPI { return mateCopySwarm{} },
							rt: runtime.Info{ProjectID: "proj-1"}}, true
					}}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				watcher := &fsnotify.Watcher{Events: make(chan fsnotify.Event), Errors: make(chan error)}
				o.observe(ctx)
				go o.run(ctx, watcher, changed)
				time.Sleep(time.Minute)
				synctest.Wait()
				status, err := mate.ReadStatus(path)
				if err != nil {
					t.Fatal(err)
				}
				lease := status.Copies.Leases[0]
				var urls []string
				if lease.DevServers != nil {
					for _, server := range *lease.DevServers {
						urls = append(urls, server.URL)
					}
				}
				if lease.State != mate.CopyRunning || !slices.Equal(urls, []string{previewURL}) {
					t.Fatalf("after its re-read the Draft is %s at %q, want running at %q", lease.State, urls, previewURL)
				}
				if read.ended.Load() != 1 || read.cut.Load() {
					t.Fatalf("the re-read ended %d checkout reads, cut %t; want one read to its end", read.ended.Load(), read.cut.Load())
				}
			})
		})
	}
}

// witness: internal/topology/dev_server_state.go | if !out[i].URLUnread { → if true {
func TestMateCopies_MCAddressKept_AReadThatCouldNotGetTheAddressKeepsIt(t *testing.T) {
	t.Parallel()
	const previewURL = "https://devpool-abc1-9003.prg1.zerops.app"
	observerRead := func(ctx context.Context, observer *mateCopyObserver, deps ops.LeaseDeps, path string) error {
		observer.readLease(ctx, deps, heldLeaseTarget(t, path))
		return nil
	}
	heldWait := func(ctx context.Context, _ *mateCopyObserver, deps ops.LeaseDeps, path string) error {
		_, err := ops.AwaitMateServer(ctx, deps, path, "", heldLeaseTarget(t, path))
		return err
	}
	for _, tc := range []struct {
		name         string
		read         func(context.Context, *mateCopyObserver, ops.LeaseDeps, string) error
		projectFails bool
		subdomainOff bool
		// envFails: the project names its subdomain host by its bare label,
		// so the address comes from the pool's advertised list, whose read
		// fails.
		envFails bool
		want     string
	}{
		{name: "the observer's read, the platform not answering", read: observerRead, projectFails: true, want: previewURL},
		{name: "a held wait's answer, the platform not answering", read: heldWait, projectFails: true, want: previewURL},
		{name: "the observer's read, the pool's advertised addresses not answering", read: observerRead, envFails: true, want: previewURL},
		{name: "a held wait's answer, the pool's advertised addresses not answering", read: heldWait, envFails: true, want: previewURL},
		{name: "a held wait's answer, the pool's subdomain switched off", read: heldWait, subdomainOff: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "status.json")
				writeDevpoolLeaseFile(t, dir)
				if err := ops.PublishMateLeases(dir, path); err != nil {
					t.Fatal(err)
				}
				// The address as the dev-server tool stored it a minute ago.
				previous := time.Now().UTC().Add(-time.Minute)
				if err := mate.UpdateStatus(path, func(s *mate.Status) {
					lease := &s.Copies.Leases[0]
					lease.State, lease.StateAt = mate.CopyRunning, previous.Format(time.RFC3339Nano)
					lease.DevServers = &[]topology.DevServerState{{Name: "web", Port: 3000, Status: "running", URL: previewURL, ReadAt: previous}}
					lease.DevServersReadAt = lease.StateAt
				}); err != nil {
					t.Fatal(err)
				}
				pool := platform.ServiceStack{ID: "svc-pool", Name: "devpool", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"), SubdomainAccess: !tc.subdomainOff,
					Ports:                []platform.Port{{Port: 9003, Protocol: "tcp", Scheme: "http"}},
					ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "swarm@1"}}
				client := platform.NewMock().WithServices([]platform.ServiceStack{pool}).WithService(&pool).
					WithProject(&platform.Project{ID: "proj-1", SubdomainHost: "abc1.prg1.zerops.app"}).
					WithServiceEnv("svc-pool", []platform.ServiceEnvVar{{Key: "API_TOKEN", Content: "test-bearer"}})
				var zerops platform.Client = client
				if tc.envFails {
					client.WithProject(&platform.Project{ID: "proj-1", SubdomainHost: "abc1"})
					zerops = &advertFailingClient{Mock: client}
				}
				if tc.projectFails {
					client.WithError("GetProject", platform.NewPlatformError(platform.ErrNetworkError, "the platform did not answer", ""))
				}
				container := devservertest.NewSupervised(`{"version":1,"previewPortBase":9000,"servers":[{"name":"web","port":3000,"command":"run web","preview":true}]}`)
				container.StableNumber = 3
				container.WaitFinds = map[string]devsup.ServerState{"web": {Status: devsup.StatusRunning}}
				deps := ops.LeaseDeps{Client: zerops, ProjectID: "proj-1", StateDir: dir, SSH: container,
					Swarm: func(string, string) ops.SwarmAPI { return mateCopySwarm{} }, Env: func(string) (string, bool) { return "", false }}
				observer := &mateCopyObserver{stateDir: dir, statusPath: path, log: func(message string) { t.Log(message) }}
				if err := tc.read(t.Context(), observer, deps, path); err != nil {
					t.Fatal(err)
				}
				status, err := mate.ReadStatus(path)
				if err != nil {
					t.Fatal(err)
				}
				lease := status.Copies.Leases[0]
				if lease.DevServersReadAt == previous.Format(time.RFC3339Nano) {
					t.Fatalf("the read stored no servers")
				}
				var urls []string
				if lease.DevServers != nil {
					for _, server := range *lease.DevServers {
						urls = append(urls, server.URL)
					}
				}
				if !slices.Equal(urls, []string{tc.want}) {
					t.Fatalf("after the read the Draft's addresses are %q, want %q", urls, tc.want)
				}
			})
		})
	}
}

// replacingClient is the platform as the observer meets it: each project
// read takes a second, honours its context as a real call does, and the
// status file's replacement reaches the observer (changed) meanwhile.
type replacingClient struct {
	*platform.Mock
	changed chan<- struct{}
}

func (c *replacingClient) ListServicesDirect(ctx context.Context, projectID string) ([]platform.ServiceStack, error) {
	select {
	case c.changed <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		return nil, fmt.Errorf("list services: %w", ctx.Err())
	case <-time.After(time.Second):
	}
	return c.Mock.ListServicesDirect(ctx, projectID)
}

// advertFailingClient is the platform answering a service's variables once,
// for the lease check's orchestrator token, and not answering after: the
// read of the pool's advertised addresses that follows fails.
type advertFailingClient struct {
	*platform.Mock
	reads atomic.Int32
}

func (c *advertFailingClient) GetServiceEnv(ctx context.Context, serviceID string) ([]platform.ServiceEnvVar, error) {
	if c.reads.Add(1) > 1 {
		return nil, platform.NewPlatformError(platform.ErrNetworkError, "the platform did not answer", "")
	}
	return c.Mock.GetServiceEnv(ctx, serviceID)
}

// heldWaitSSH is a dev container whose held copy-state wait does not answer.
type heldWaitSSH struct{ *devservertest.Container }

func (heldWaitSSH) ExecSSHStdio(ctx context.Context, _, _ string, _ io.Reader, _, _ io.Writer) (int, error) {
	<-ctx.Done()
	return 1, ctx.Err()
}

// checkoutReadSSH answers a read of the checkout after a second, in which the
// observer sees the state the same re-read reported.
type checkoutReadSSH struct {
	heldWaitSSH
	changed chan<- struct{}
	ended   atomic.Int32
	cut     atomic.Bool
}

func (s *checkoutReadSSH) ExecSSH(ctx context.Context, host, command string) ([]byte, error) {
	if !strings.Contains(command, "links-size:") {
		return s.heldWaitSSH.ExecSSH(ctx, host, command)
	}
	select {
	case s.changed <- struct{}{}:
	default:
	}
	defer s.ended.Add(1)
	select {
	case <-ctx.Done():
		s.cut.Store(true)
		return nil, ctx.Err()
	case <-time.After(time.Second):
	}
	return s.heldWaitSSH.ExecSSH(ctx, host, command)
}

// downSSH is a dev container whose SSH fails while down.
type downSSH struct {
	*devservertest.Container
	down atomic.Bool
}

func (s *downSSH) ExecSSH(ctx context.Context, host, command string) ([]byte, error) {
	if s.down.Load() {
		return nil, &platform.SSHExecError{Hostname: host, Err: errors.New("connection reset")}
	}
	return s.Container.ExecSSH(ctx, host, command)
}

// witness: internal/tools/mate_copies.go | o.startWait(ctx, result.key, result.target, d) → _ = d
func TestMateCopies_MCWrite_WaitsForTheNextEventAfterAWriteFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ host string }{{"appdev"}, {"anotherdev"}} {
		t.Run(tc.host, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "status.json")
				const at = "2026-11-27T07:00:00Z"
				if err := mate.UpdateStatus(path, func(s *mate.Status) {
					s.Copies = &mate.CopyStatus{DevServices: []mate.DevCopyStatus{{Hostname: tc.host, State: mate.CopyStopped, StateAt: at}}}
				}); err != nil {
					t.Fatal(err)
				}
				started, release := make(chan struct{}, 2), make(chan struct{})
				ssh := &leaseStubSSH{fn: func(string) ([]byte, error) { started <- struct{}{}; <-release; return nil, errors.New("closed") }}
				key := mateCopyWaitKey{host: tc.host}
				o := &mateCopyObserver{statusPath: path, log: func(string) {}, done: make(chan mateCopyWaited, 2),
					active: map[mateCopyWaitKey]mateCopyActive{key: {at: at, cancel: func() {}}}, seen: map[mateCopyWaitKey]string{key: at},
					deps: func(context.Context) (devGitDeps, bool) { return devGitDeps{ssh: ssh}, true }}
				ctx, cancel := context.WithCancel(t.Context())
				defer close(release)
				defer cancel()
				o.finishWait(ctx, mateCopyWaited{key: key, target: ops.MateCopyTarget{Hostname: tc.host, State: mate.CopyStarting, StateAt: at}})
				synctest.Wait()
				if len(o.active) != 1 || len(started) != 1 {
					t.Fatalf("next wait: active=%d started=%d, want one", len(o.active), len(started))
				}
			})
		})
	}
}

// witness: internal/tools/mate_copies.go | if active.at != target.StateAt { → if true {
func TestMateCopies_MCWait_UnchangedStateKeepsOneWait(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ host string }{{"appdev"}, {"anotherdev"}} {
		t.Run(tc.host, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "status.json")
				if err := mate.UpdateStatus(path, func(s *mate.Status) {
					s.Copies = &mate.CopyStatus{DevServices: []mate.DevCopyStatus{{Hostname: tc.host, State: mate.CopyRunning, StateAt: "2026-11-27T07:00:00Z"}}}
				}); err != nil {
					t.Fatal(err)
				}
				started, release := make(chan struct{}, 2), make(chan struct{})
				ssh := &leaseStubSSH{fn: func(string) ([]byte, error) { started <- struct{}{}; <-release; return nil, errors.New("closed") }}
				o := &mateCopyObserver{statusPath: path, log: func(string) {}, done: make(chan mateCopyWaited, 2),
					active: map[mateCopyWaitKey]mateCopyActive{}, seen: map[mateCopyWaitKey]string{},
					deps: func(context.Context) (devGitDeps, bool) { return devGitDeps{ssh: ssh}, true }}
				ctx, cancel := context.WithCancel(t.Context())
				defer close(release)
				defer cancel()
				o.observe(ctx)
				synctest.Wait()
				if len(o.active) != 1 || len(started) != 1 {
					t.Fatalf("active = %d, started = %d, want one", len(o.active), len(started))
				}
				key := mateCopyWaitKey{host: tc.host}
				a := o.active[key]
				originalCancel := a.cancel
				cancelled := false
				a.cancel = func() { cancelled = true; originalCancel() }
				o.active[key] = a
				o.observe(ctx)
				synctest.Wait()
				if len(o.active) != 1 || len(started) != 1 || cancelled {
					t.Fatalf("unchanged copy replaced its wait: active=%d started=%d cancelled=%v", len(o.active), len(started), cancelled)
				}
			})
		})
	}
}

// non-parallel: the preview reporting entry point reads the process environment.
// witness: internal/tools/mate_copies.go | reportPreviewCopy(ctx, d, req, lease, host, ds) →
// witness: internal/ops/mate_server_wait.go | ds.Declared.PreviewForPool(service) → devsup.PreviewServer(ds.Declared.ForService(service))
func TestMateCopies_MCPreviewState_PublishesThePreviewReport(t *testing.T) {
	for _, tc := range []struct {
		name        string
		legacy      bool
		declaration string
		want        mate.CopyState
	}{
		{"supported", false, `{"version":1,"previewPortBase":9000,"servers":[{"name":"web","port":3000,"command":"run web","preview":true}]}`, mate.CopyRunning},
		{"older supervisor ignores a reserved listener", true, `{"version":1,"previewPortBase":9000,"servers":[{"name":"web","port":3000,"command":"run web"},{"name":"dos","port":9002,"command":"do not run"}]}`, mate.CopyRunning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "status.json")
			t.Setenv("ZCP_MATE_ENABLED", "1")
			t.Setenv(mate.EnvStatusFile, path)
			synctest.Test(t, func(t *testing.T) {
				writeDevpoolLeaseFile(t, dir)
				if err := ops.PublishMateLeases(dir, path); err != nil {
					t.Fatal(err)
				}
				if err := ops.MarkMateCopiesUnknown(path, time.Now().Add(time.Second)); err != nil {
					t.Fatal(err)
				}
				pool := platform.ServiceStack{ID: "svc-pool", Name: "devpool", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"), SubdomainAccess: true,
					Ports: []platform.Port{{Port: 9003, Protocol: "tcp", HTTPSupport: true}}, ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "swarm@1"}}
				client := platform.NewMock().WithServices([]platform.ServiceStack{pool}).WithService(&pool).
					WithProject(&platform.Project{ID: "proj-1", SubdomainHost: "abc1.prg1.zerops.app"}).
					WithServiceEnv("svc-pool", []platform.ServiceEnvVar{{Key: "API_TOKEN", Content: "test-bearer"}})
				c := devservertest.NewSupervised(tc.declaration)
				c.StableNumber = 3
				if tc.legacy {
					c.Capabilities = nil
					delete(c.Servers, "dos")
					c.Servers["web"].PreviewPort = 9003
				}
				d := ops.LeaseDeps{Client: client, ProjectID: "proj-1", StateDir: dir, SSH: c,
					Swarm: func(string, string) ops.SwarmAPI { return mateCopySwarm{} }, Env: func(string) (string, bool) { return "", false },
					Now: func() time.Time { return time.Now().Add(2 * time.Second) }}
				answer := EnsureMatePreview(t.Context(), d, okHTTP, MatePreviewRequest{Lease: "devpool-3", AcquiredAt: "2026-10-23T12:00:00Z", Branch: "feat-x"})
				if answer.Status != "running" {
					t.Fatalf("preview = %+v, want running", answer)
				}
				status, err := mate.ReadStatus(path)
				if err != nil {
					t.Fatal(err)
				}
				if got := status.Copies.Leases[0].State; got != tc.want {
					t.Fatalf("copy state = %s, want %s", got, tc.want)
				}
			})
		})
	}
}

// witness: internal/tools/mate_copies.go | if state.Status == devsup.StatusStarting && ds.Supervisor.Supports(devsup.CapabilityWait) { → if true {
// witness: internal/tools/mate_copies.go | ds.Declared.PreviewForPool(lease.Pool) → devsup.PreviewServer(ds.Servers())
// witness: internal/tools/mate_copies.go | result.Read.Declared.PreviewForPool(lease.Pool) → devsup.PreviewServer(result.Read.Servers())
func TestMateCopies_MCPreview_EnsuresTheSelectedServerAndReportsItsAddress(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, initial string
		legacy        bool
		wantStatus    string
		wantReason    string
	}{
		{"already running", "running", false, "running", ""},
		{"already starting", "starting", false, "running", ""},
		{"stopped", "stopped", false, "running", ""},
		{"older supervisor", "stopped", true, "running", ""},
		{"start fails", "crashed", false, "failed", "preview server: crashed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				writeDevpoolLeaseFile(t, dir)
				pool := platform.ServiceStack{ID: "svc-pool", Name: "devpool", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"), SubdomainAccess: true,
					Ports:                []platform.Port{{Port: 9003, Protocol: "tcp", HTTPSupport: true}},
					ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "swarm@1"}}
				client := platform.NewMock().WithServices([]platform.ServiceStack{pool}).WithService(&pool).
					WithProject(&platform.Project{ID: "proj-1", SubdomainHost: "abc1.prg1.zerops.app"}).
					WithServiceEnv("svc-pool", []platform.ServiceEnvVar{{Key: "API_TOKEN", Content: "test-bearer"}})
				c := devservertest.NewSupervised(`{"version":1,"previewPortBase":9000,"servers":[{"name":"web","port":3000,"command":"run web"},{"name":"dos","port":9002,"command":"do not run"}]}`)
				c.StableNumber = 3
				delete(c.Servers, "dos")
				c.Servers["web"].PreviewPort = 9003
				if tc.initial == "starting" {
					c.Servers["web"].Status = devsup.StatusStarting
					c.WaitFinds = map[string]devsup.ServerState{"web": {Status: devsup.StatusRunning, PreviewPort: 9003}}
				} else if tc.initial != "running" {
					c.Servers["web"].Status = devsup.StatusStopped
				}
				if tc.initial == "crashed" {
					c.Crash = map[string]bool{"web": true}
				}
				if tc.legacy {
					c.Capabilities = nil
				}
				d := ops.LeaseDeps{Client: client, ProjectID: "proj-1", StateDir: dir, SSH: c,
					Swarm: func(string, string) ops.SwarmAPI { return mateCopySwarm{} }, Env: func(string) (string, bool) { return "", false }}
				got := EnsureMatePreview(t.Context(), d, okHTTP, MatePreviewRequest{Lease: "devpool-3", AcquiredAt: "2026-10-23T12:00:00Z", Branch: "feat-x"})
				if got.Status != tc.wantStatus || got.Reason != tc.wantReason {
					t.Fatalf("answer = %+v, want %s / %s", got, tc.wantStatus, tc.wantReason)
				}
				if tc.wantStatus == "running" && got.URL != "https://devpool-abc1-9003.prg1.zerops.app" {
					t.Errorf("address = %q, want the selected web server's preview address", got.URL)
				}
				if tc.wantStatus == "running" && c.Status("web") != devsup.StatusRunning {
					t.Errorf("selected server = %s, want running", c.Status("web"))
				}
				if tc.wantStatus == "failed" && got.URL != "" {
					t.Errorf("failed answer carries address %q", got.URL)
				}
			})
		})
	}
}

// witness: internal/tools/mate_copies.go | if _, err := ops.LeaseUnpark(ctx, d, host); err != nil { → if err := error(nil); err != nil {
// witness: internal/tools/mate_copies.go | "could not wake the draft's container: " + strings.Join(strings.Fields(err.Error()), " ") → "could not wake the draft's container"
func TestMateCopies_MCParked_OpeningAParkedDraftWakesIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		refuse     error
		wantStatus string
	}{
		{"woken", nil, "running"},
		{"the wake refused", errors.New("the orchestrator is out of capacity"), "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				writeDevpoolLeaseFile(t, dir)
				pool := platform.ServiceStack{ID: "svc-pool", Name: "devpool", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"), SubdomainAccess: true,
					Ports:                []platform.Port{{Port: 9003, Protocol: "tcp", HTTPSupport: true}},
					ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "swarm@1"}}
				client := platform.NewMock().WithServices([]platform.ServiceStack{pool}).WithService(&pool).
					WithProject(&platform.Project{ID: "proj-1", SubdomainHost: "abc1.prg1.zerops.app"}).
					WithServiceEnv("svc-pool", []platform.ServiceEnvVar{{Key: "API_TOKEN", Content: "test-bearer"}})
				c := devservertest.NewSupervised(`{"version":1,"previewPortBase":9000,"servers":[{"name":"web","port":3000,"command":"run web"}]}`)
				c.StableNumber = 3
				c.Servers["web"].PreviewPort = 9003
				swarm := &parkedSwarm{refuse: tc.refuse}
				d := ops.LeaseDeps{Client: client, ProjectID: "proj-1", StateDir: dir, SSH: c,
					Swarm: func(string, string) ops.SwarmAPI { return swarm }, Env: func(string) (string, bool) { return "", false }}
				got := EnsureMatePreview(t.Context(), d, okHTTP, MatePreviewRequest{Lease: "devpool-3", AcquiredAt: "2026-10-23T12:00:00Z", Branch: "feat-x"})
				if got.Status != tc.wantStatus {
					t.Fatalf("answer = %+v, want %s", got, tc.wantStatus)
				}
				if tc.refuse != nil && !strings.Contains(got.Reason, tc.refuse.Error()) {
					t.Errorf("reason = %q, want the wake's refusal %q", got.Reason, tc.refuse.Error())
				}
				if tc.refuse == nil && got.URL != "https://devpool-abc1-9003.prg1.zerops.app" {
					t.Errorf("address = %q, want the woken draft's preview address", got.URL)
				}
			})
		})
	}
}

// parkedSwarm is an orchestrator whose lease's container is stopped until
// a start, unless it refuses the start.
type parkedSwarm struct {
	ops.SwarmAPI
	refuse  error
	mu      sync.Mutex
	started bool
}

func (s *parkedSwarm) Renew(_ context.Context, id, _ string) (platform.SwarmContainer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	status := platform.SwarmContainerStopped
	if s.started {
		status = platform.SwarmContainerActive
	}
	return platform.SwarmContainer{ID: id, Status: status, LockState: "reserved"}, nil
}

func (s *parkedSwarm) Start(_ context.Context, id, _ string) (platform.SwarmContainer, error) {
	if s.refuse != nil {
		return platform.SwarmContainer{}, s.refuse
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.started = true
	return platform.SwarmContainer{ID: id, Status: platform.SwarmContainerActive, LockState: "reserved"}, nil
}

// witness: internal/tools/mate_copies.go | if branch != req.Branch { → if branch == req.Branch {
func TestMateCopies_MCBranch_RefusesAClassicCopyOnAnotherBranch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ branch, want string }{{"feat-x", ""}, {"other", "draft ended"}} {
		t.Run(tc.branch, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{Hostname: "appdev", Stages: []topology.StageRef{{Hostname: "appstage"}}}); err != nil {
				t.Fatal(err)
			}
			ssh := &stubSSH{output: []byte("checkout-head:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\ncheckout-branch:" + tc.branch + "\ncheckout-clean\n")}
			_, reason := previewCopy(t.Context(), ops.LeaseDeps{StateDir: dir, SSH: ssh}, MatePreviewRequest{Service: "appdev", Branch: "feat-x"}, "appdev", ops.DevRepoRoot)
			if reason != tc.want {
				t.Errorf("reason = %q, want %q", reason, tc.want)
			}
		})
	}
}

// witness: internal/tools/mate_copies.go | return lease.AcquiredAt == req.AcquiredAt && lease.Branch == req.Branch → return true
func TestMateCopies_MCEnded_RefusesAChangedOrMissingLease(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, acquired, branch string
		record                 bool
	}{
		{"missing", "2026-10-23T12:00:00Z", "feat-x", false},
		{"reacquired", "2026-10-22T12:00:00Z", "feat-x", true},
		{"another branch", "2026-10-23T12:00:00Z", "other", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if tc.record {
				writeDevpoolLeaseFile(t, dir)
			}
			d := ops.LeaseDeps{StateDir: dir}
			got := EnsureMatePreview(t.Context(), d, okHTTP, MatePreviewRequest{Lease: "devpool-3", AcquiredAt: tc.acquired, Branch: tc.branch})
			if got.Status != "failed" || got.Reason != "draft ended" || got.URL != "" {
				t.Errorf("answer = %+v, want draft ended without an address", got)
			}
		})
	}
}

// witness: internal/tools/mate_copies.go | dev.Branch, dev.BranchReadAt = branch, checkout.ReadAt → dev.BranchReadAt = checkout.ReadAt
func TestMateCopies_MCClassic_RecordsTheCheckedOutBranch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, branch string }{{"work branch", "feature/card"}, {"detached checkout", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "status.json")
			synctest.Test(t, func(t *testing.T) {
				metas := []*workflow.ServiceMeta{
					{Hostname: "appdev", Stages: []topology.StageRef{{Hostname: "appstage"}}},
					{Hostname: "webpool", Stages: []topology.StageRef{{Hostname: "webstage"}}, DevPool: &workflow.DevPoolRef{}},
				}
				for _, meta := range metas {
					if err := workflow.WriteServiceMeta(dir, meta); err != nil {
						t.Fatal(err)
					}
				}
				if err := reconcileMateDevServices(dir, path); err != nil {
					t.Fatal(err)
				}
				at := time.Date(2026, 11, 27, 7, 0, 0, 0, time.UTC)
				if err := storeClassicLook(path, "appdev", &tc.branch, &mate.CopyCheckout{Commit: "0123456789abcdef0123456789abcdef01234567", ReadAt: at.Format(time.RFC3339Nano)}, nil, time.Time{}); err != nil {
					t.Fatal(err)
				}
				status, err := mate.ReadStatus(path)
				if err != nil {
					t.Fatal(err)
				}
				if status.Copies == nil || len(status.Copies.DevServices) != 1 {
					t.Fatalf("dev services = %+v, want only appdev", status.Copies)
				}
				if status.Copies.Leases != nil {
					t.Fatal("unread leases must not be an empty observation")
				}
				dev := status.Copies.DevServices[0]
				if dev.Hostname != "appdev" || dev.Branch == nil || *dev.Branch != tc.branch || dev.BranchReadAt != "2026-11-27T07:00:00Z" {
					t.Errorf("dev service = %+v, want its checked-out branch at the read time", dev)
				}
			})
		})
	}
}

type mateCopySwarm struct{ ops.SwarmAPI }

func (mateCopySwarm) Renew(_ context.Context, id, _ string) (platform.SwarmContainer, error) {
	return platform.SwarmContainer{ID: id, Status: platform.SwarmContainerActive, LockState: "reserved"}, nil
}

func (mateCopySwarm) Release(_ context.Context, id, _ string, _ bool) (platform.SwarmContainer, error) {
	return platform.SwarmContainer{ID: id}, nil
}

// non-parallel: terminal release publishes through the process environment.
// witness: internal/tools/hq_lease_completion.go | if lease.HQ == nil || lease.HQ.AppID != *appID || lease.HQ.Repo != group.repo { → if lease.HQ == nil || lease.HQ.AppID != *appID || lease.HQ.Repo != group.repo || len(readLeaseSessions(stateDir, lease.Alias)) > 0 {
func TestMateCopies_MCLeaseLife_TerminalChangeReleasesCleanCopyWhileConversationStaysOpen(t *testing.T) {
	const app, branch, alias = "app-1", "feature", "webpool-1"
	for _, tc := range []struct {
		name, checkoutHead, unsavedFiles string
		wantHeld                         []string
	}{
		{name: "clean at the merged head", checkoutHead: hqtest.PreviewHead},
		{name: "uncommitted file", checkoutHead: hqtest.PreviewHead, unsavedFiles: " M local.txt\n", wantHeld: []string{alias}},
		{name: "later pushed head", checkoutHead: "ffffffffffffffffffffffffffffffffffffffff", wantHeld: []string{alias}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("ZCP_MATE_ENABLED", "1")
			t.Setenv(mate.EnvStatusFile, filepath.Join(dir, "status.json"))
			writeHQLeaseRecord(t, dir, "webpool", 1, leaseReleaseHQRepo, branch)
			writeLeaseSession(t, dir, alias, acquiredAtOf(t, dir, alias), os.Getpid(), false)
			appID, head := app, hqtest.PreviewHead
			state := hq.MateFacts{Rev: 2, ProjectID: "p1", AppID: &appID, Repos: []hq.MateRepo{}, Changes: []hq.MateChange{},
				InventoryBranches: []hq.InventoryBranch{{Repo: "appdev", Branch: branch, State: hq.ChangeMerged, Head: &head}}}
			raw, err := json.Marshal(state)
			if err != nil {
				t.Fatal(err)
			}
			ssh := &settlementSSH{checkout: checkoutSSH{head: tc.checkoutHead, branch: branch, work: "checkout-clean"}}
			ssh.files = map[string]string{alias: tc.unsavedFiles}
			deps := settlementLeaseDeps(dir, ssh)
			d := devGitDeps{stateDir: dir, rt: runtime.Info{InContainer: true, MateEnabled: true, ProjectID: "p1",
				HQ: &runtime.HQLink{Origin: "https://hq.example", ProjectID: "p1", Key: "test-key",
					StatePath: filepath.Join(dir, "hq-state.json"), HTTP: hqtest.StateHQ(string(raw), nil)}},
				release: func(ctx context.Context, repo, branch, head string, confirm func([]ops.LeaseTargetInfo) bool) (ops.LeaseChange, error) {
					return ops.LeaseReleaseGroupAtHead(ctx, deps, repo, branch, head, confirm)
				}}
			ticks := make(chan time.Time)
			close(ticks)
			stateRead := make(chan hq.MateRead, 1)
			stateRead <- hqIdentity(d.rt).ReadMate(hq.MatePartRepos, hq.MatePartChanges, hq.MatePartInventoryBranches)
			var lines []string
			keepMateDevGit(t.Context(), func(context.Context) (devGitDeps, bool) { return d, true }, time.Time{},
				devGitRetryClock{C: ticks, arm: func(bool) {}}, stateRead, func(line string) { lines = append(lines, line) })
			if held := leaseRecordsLeft(t, dir); !slices.Equal(held, tc.wantHeld) {
				t.Fatalf("leases after startup = %v, want %v; report = %q", held, tc.wantHeld, lines)
			}
			if tc.unsavedFiles != "" && (len(lines) != 1 || !strings.Contains(lines[0], "local.txt")) {
				t.Errorf("release lines = %q, want the unsaved file", lines)
			}
		})
	}
}

// witness: internal/tools/mate_runs.go | p.statusPath, readZerops, func(_ context.Context, copies *mate.CopyStatus, stored []mate.Run) []mate.Run { → p.statusPath, nil, func(_ context.Context, copies *mate.CopyStatus, stored []mate.Run) []mate.Run { readZerops(ctx)
func TestMateCopies_MCRunsReadUnlocked_ACopyWriteLandsWhileWhatRunsIsRead(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stateDir := t.TempDir()
		path := filepath.Join(stateDir, "status.json")
		if err := mate.UpdateStatus(path, func(s *mate.Status) {
			s.Copies = &mate.CopyStatus{Leases: []mate.LeaseCopyStatus{{Alias: "hqpool-12", Pool: "hqpool", Branch: "fix", State: mate.CopyRunning}}}
		}); err != nil {
			t.Fatal(err)
		}
		const address = "https://hqpool-abc1-9003.prg1.zerops.app"
		var during error
		client := &copyWriteDuringRunsRead{Mock: platform.NewMock().WithProject(&platform.Project{ID: "project"}), write: func() {
			// The copy observer storing a re-read Draft's servers while
			// Zerops is still answering what runs.
			during = mate.UpdateStatus(path, func(s *mate.Status) {
				s.Copies.Leases[0].DevServers = &[]topology.DevServerState{{Name: "hq", Port: 5555, URL: address, Status: "running"}}
			})
		}}
		p := mateRuns{client: client, projectID: "project", stateDir: stateDir, statusPath: path, log: func(line string) { t.Error(line) }, repos: placedInApp}
		p.publish(t.Context())
		if during != nil {
			t.Fatalf("the copy's servers could not be stored while what runs was read: %v", during)
		}
		status, err := mate.ReadStatus(path)
		if err != nil || status.Copies == nil || status.Copies.Leases[0].DevServers == nil ||
			(*status.Copies.Leases[0].DevServers)[0].URL != address || status.Runs == nil {
			raw, _ := json.Marshal(status)
			t.Fatalf("status = %s (%v), want the copy at %s and the runs published", raw, err, address)
		}
	})
}

// copyWriteDuringRunsRead runs write while the project's processes are read,
// the first of the runs value's Zerops reads.
type copyWriteDuringRunsRead struct {
	*platform.Mock
	write func()
}

func (c *copyWriteDuringRunsRead) GetProjectProcessesDirect(ctx context.Context, projectID string) ([]platform.Process, error) {
	c.write()
	return c.Mock.GetProjectProcessesDirect(ctx, projectID)
}

// unsupervisedApp is a classic dev service no supervisor runs, its app
// started by hand: tcp 3000 with HTTP support and tcp 5432 without, its
// subdomain on.
func unsupervisedApp(t *testing.T) (dir, path string, client *platform.Mock) {
	t.Helper()
	dir = t.TempDir()
	path = filepath.Join(dir, "status.json")
	branch := "feat-x"
	if err := mate.UpdateStatus(path, func(s *mate.Status) {
		// As an earlier look left it: the app served, its subdomain was off.
		s.Copies = &mate.CopyStatus{DevServices: []mate.DevCopyStatus{{Hostname: "appdev", Branch: &branch,
			State: mate.CopyRunning, StateAt: time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano),
			DevServers:       &[]topology.DevServerState{{Name: "appdev", Port: 3000, Status: "running", ReadAt: time.Now().UTC().Add(-time.Hour)}},
			DevServersReadAt: time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)}}}
	}); err != nil {
		t.Fatal(err)
	}
	svc := platform.ServiceStack{ID: "svc-appdev", Name: "appdev", ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"), SubdomainAccess: true,
		Ports: []platform.Port{{Port: 3000, Protocol: "tcp", HTTPSupport: true}, {Port: 5432, Protocol: "tcp"}}}
	client = platform.NewMock().WithServices([]platform.ServiceStack{svc}).WithService(&svc).
		WithProject(&platform.Project{ID: "proj-1", SubdomainHost: "abc1.prg1.zerops.app"})
	return dir, path, client
}

// appdevRun is the dev run the copies give classic dev service appdev.
func appdevRun(t *testing.T, path string) mate.Run {
	t.Helper()
	status, err := mate.ReadStatus(path)
	if err != nil {
		t.Fatal(err)
	}
	runs := mateDevRuns(status.Copies, map[string]mateRunPart{"appstage": {repo: "app", dev: "appdev", setup: "prod"}}, nil, nil, nil)
	if len(runs) != 1 {
		t.Fatalf("runs = %+v, want appdev's one", runs)
	}
	return runs[0]
}

// witness: internal/ops/dev_server_envelope.go | if IsHTTPPort(p) && ds.Reachable[p.Port] && !slices.Contains(ports, p.Port) { → if IsHTTPPort(p) && !slices.Contains(ports, p.Port) {
func TestMateCopies_MCUnsupervised_AListenerOnItsHTTPPortRunsIt(t *testing.T) {
	t.Parallel()
	const address = "https://appdev-abc1-3000.prg1.zerops.app"
	for _, tc := range []struct {
		name          string
		container     func() *devservertest.Container
		sshDown       bool
		servicesFail  bool
		wantState     string
		wantAddress   string
		wantListeners []mate.RunListener
	}{
		{name: "a listener on its HTTP port", container: func() *devservertest.Container {
			return &devservertest.Container{Foreign: map[int]int{3000: 200}}
		}, wantState: mate.RunRunning, wantAddress: address, wantListeners: []mate.RunListener{{Server: "appdev", Port: 3000, State: mate.RunRunning}}},
		{name: "a listener on loopback only", container: func() *devservertest.Container {
			return &devservertest.Container{Foreign: map[int]int{3000: 200}, Loopback: map[int]bool{3000: true}}
		}, wantState: mate.RunUnknown, wantListeners: []mate.RunListener{}},
		{name: "a listener only on its port with no HTTP support", container: func() *devservertest.Container {
			return &devservertest.Container{Foreign: map[int]int{5432: 200}}
		}, wantState: mate.RunUnknown, wantListeners: []mate.RunListener{}},
		{name: "a read that failed", container: func() *devservertest.Container {
			return &devservertest.Container{Foreign: map[int]int{3000: 200}}
		}, sshDown: true, wantState: mate.RunUnknown, wantListeners: []mate.RunListener{{Server: "appdev", Port: 3000, State: mate.RunUnknown}}},
		{name: "its service unread", container: func() *devservertest.Container {
			return &devservertest.Container{Foreign: map[int]int{3000: 200}}
		}, servicesFail: true, wantState: mate.RunUnknown, wantListeners: []mate.RunListener{{Server: "appdev", Port: 3000, State: mate.RunUnknown}}},
		{name: "a supervisor runs it, its server stopped, another process on its port", container: func() *devservertest.Container {
			c := devservertest.NewSupervised(`{"version":1,"servers":[{"name":"web","port":3000,"command":"run web","preview":true}]}`)
			c.Servers["web"].Status = devsup.StatusStopped
			c.Foreign = map[int]int{3000: 200}
			return c
		}, wantState: mate.RunAsleep, wantListeners: []mate.RunListener{{Server: "web", Port: 3000, State: mate.RunAsleep}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir, path, client := unsupervisedApp(t)
			if tc.servicesFail {
				client.WithError("ListServicesDirect", platform.NewPlatformError(platform.ErrNetworkError, "the platform did not answer", ""))
			}
			ssh := &downSSH{Container: tc.container()}
			ssh.down.Store(tc.sshDown)
			lookMateDevService(t.Context(), dir, path, ssh, client, "proj-1", "appdev", func(message string) { t.Log(message) })
			run := appdevRun(t, path)
			var listeners []mate.RunListener
			if run.Listeners != nil {
				listeners = *run.Listeners
			}
			if run.State != tc.wantState || run.Address != tc.wantAddress || !slices.Equal(listeners, tc.wantListeners) {
				t.Errorf("run = %s at %q listening %+v, want %s at %q listening %+v", run.State, run.Address, listeners, tc.wantState, tc.wantAddress, tc.wantListeners)
			}
		})
	}
}

// witness: internal/tools/mate_copies.go | o.startRead(ctx, result.key, result.target, len(copyRereads)) → _ = result.target
func TestMateCopies_MCUnsupervisedStop_ItsStopShowsWithinFiveMinutes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir, path, client := unsupervisedApp(t)
		if err := mate.UpdateStatus(path, func(s *mate.Status) {
			s.Copies.DevServices[0].State = mate.CopyUnknown
		}); err != nil {
			t.Fatal(err)
		}
		container := &devservertest.Container{Foreign: map[int]int{3000: 200}}
		o := &mateCopyObserver{stateDir: dir, statusPath: path, log: func(message string) { t.Log(message) }, ssh: container,
			done: make(chan mateCopyWaited, 4), scanDone: make(chan struct{}, 1),
			active: map[mateCopyWaitKey]mateCopyActive{}, seen: map[mateCopyWaitKey]string{}, checkoutRead: map[mateCopyWaitKey]bool{},
			deps: func(context.Context) (devGitDeps, bool) {
				return devGitDeps{client: client, ssh: container, rt: runtime.Info{ProjectID: "proj-1"}}, true
			}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		changed := make(chan struct{}, 1)
		watcher := &fsnotify.Watcher{Events: make(chan fsnotify.Event), Errors: make(chan error)}
		o.observe(ctx)
		go o.run(ctx, watcher, changed)
		synctest.Wait()
		// Each look replaces the status file: the observer hears it.
		changed <- struct{}{}
		synctest.Wait()
		if run := appdevRun(t, path); run.State != mate.RunRunning {
			t.Fatalf("with its app serving the copy runs %s, want running", run.State)
		}
		container.Stop()
		time.Sleep(5*time.Minute + time.Second)
		synctest.Wait()
		if run := appdevRun(t, path); run.State != mate.RunUnknown || run.Address != "" {
			t.Errorf("five minutes after its app stopped the copy runs %s at %q, want unknown with no address", run.State, run.Address)
		}
	})
}

// witness: internal/tools/mate_copies.go | if delivered { → if delivered && delay < time.Minute {
func TestMateCopies_MCRenew_AfterWatchLossTheNextServerChangeAppears(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir, path, client := unsupervisedApp(t)
		if err := workflow.WriteServiceMeta(dir, &workflow.ServiceMeta{Hostname: "appdev", Stages: []topology.StageRef{{Hostname: "appstage"}}}); err != nil {
			t.Fatal(err)
		}
		container := &devservertest.Container{Foreign: map[int]int{3000: 200}}
		deps := func(context.Context) (devGitDeps, bool) {
			// A report must be newer than the mark that made the copy unknown.
			time.Sleep(time.Millisecond)
			return devGitDeps{client: client, ssh: container, rt: runtime.Info{ProjectID: "proj-1"}}, true
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var changed chan struct{}
		var attempts int
		ended := make(chan string, 12)
		go keepCopyWatch(ctx, func(reason string) { ended <- reason }, func() (bool, string) {
			attempts++
			if attempts <= 8 {
				return false, "cannot open watch"
			}
			changed = make(chan struct{}, 1)
			return observeMateCopies(ctx, dir, path, func(message string) { t.Log(message) }, deps, &fsnotify.Watcher{}, changed)
		})
		synctest.Wait()
		for i, seconds := range []int{1, 2, 4, 8, 16, 32, 60, 60} {
			time.Sleep(time.Duration(seconds)*time.Second - time.Nanosecond)
			synctest.Wait()
			if attempts != i+1 {
				t.Fatalf("before retry %d got %d attempts", i+1, attempts)
			}
			time.Sleep(time.Nanosecond)
			synctest.Wait()
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if changed == nil || appdevRun(t, path).State != mate.RunRunning {
			t.Fatal("the first watch did not publish the running server")
		}
		changed <- struct{}{}
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		close(changed)
		synctest.Wait()
		container.Stop()
		time.Sleep(time.Second + time.Millisecond)
		synctest.Wait()
		if run := appdevRun(t, path); run.State != mate.RunUnknown || run.Address != "" {
			t.Fatalf("one second after watch loss the stopped server still reads %s at %q", run.State, run.Address)
		}
		container.Foreign = map[int]int{3000: 200}
		time.Sleep(10*time.Second + time.Millisecond)
		synctest.Wait()
		if appdevRun(t, path).State != mate.RunRunning {
			t.Fatal("the renewed observer missed the server start")
		}
		close(changed)
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		cancel()
		time.Sleep(time.Minute)
		synctest.Wait()
		if ends := len(ended); attempts != 10 || ends != 10 {
			t.Errorf("got %d attempts and %d reports, want ten of each", attempts, ends)
		}
	})
}
