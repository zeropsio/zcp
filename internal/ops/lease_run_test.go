package ops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

const failedRunState = "failed"

const acceptedRunCommit = "1111111111111111111111111111111111111111"
const acceptedRunTree = "2222222222222222222222222222222222222222"
const acceptedRunRef = "refs/changes/3/versions/2/built"
const acceptedRunDeclaration = `{"version":1,"previewPortBase":5000,"prepare":"pnpm install --frozen-lockfile","servers":[{"name":"api","service":"apipool","port":8080,"command":"go run ."},{"name":"web","service":"webpool","port":3000,"command":"pnpm dev"}]}`

func newRunInput() VersionRunStart {
	return VersionRunStart{
		Target: VersionRunTarget{Repo: "app", Ref: acceptedRunRef, Tree: acceptedRunTree},
		Change: 3, Version: 2, Person: "person", Request: "request", Origin: "chat",
	}
}

func newTwoPartRun(t *testing.T, swarms map[string]*fakeSwarm) VersionRunDeps {
	t.Helper()
	decl, err := devsup.ParseDeclaration([]byte(acceptedRunDeclaration))
	if err != nil {
		t.Fatal(err)
	}
	pools, err := versionRunParts(decl, []string{"webpool", "apipool", "sparepool"})
	if err != nil {
		t.Fatal(err)
	}
	mock := platform.NewMock().WithProject(&platform.Project{ID: "p1", Name: "proj", SubdomainHost: "project.example.test"})
	services := make([]platform.ServiceStack, 0, len(pools))
	for i, pool := range pools {
		id := "id-" + pool
		c := reservedContainer("place-"+pool, int64(i+1))
		c.Hostname, c.ServiceID = fmt.Sprintf("node-id-%d.runtime.%s.zerops", i+1, pool), id
		swarms[orchestratorURL(pool)] = &fakeSwarm{acquired: platform.SwarmAcquired{Container: c, Lease: platform.SwarmLease(testLease)}}
		services = append(services, platform.ServiceStack{
			ID: id, Name: pool, Status: "ACTIVE", SubdomainAccess: true, Ports: []platform.Port{{Port: 5001 + i, Scheme: "http"}},
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "swarm@1"},
		})
		mock.WithServiceEnv(id, []platform.ServiceEnvVar{{Key: "API_TOKEN", Content: testPoolToken}})
	}
	state := t.TempDir()
	d := VersionRunDeps{
		LeaseDeps: LeaseDeps{ProjectID: "p1", StateDir: state, Client: mock.WithServices(services),
			Swarm: func(base, _ string) SwarmAPI { return swarms[base] },
			Env:   func(string) (string, bool) { return "", false },
		},
		StatusPath: filepath.Join(state, "status.json"),
		OpenTree: func(context.Context, VersionRunTarget) (VersionRunSource, error) {
			return VersionRunSource{Remote: "https://hq.example.test/git/app.git", Ref: acceptedRunRef, Commit: acceptedRunCommit,
				Pools: pools, Declaration: decl}, nil
		},
	}
	return d
}

// witness: internal/ops/lease_checkout.go | checkout --detach -q -f " + shellQuote(src.Commit) → checkout --detach -q -f " + shellQuote("FETCH_HEAD")
func TestVersionRun_LPRunPlace_PinsEveryPartAndResetsOnStop(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		origin bool
	}{
		{name: "stop the run by ID"},
		{name: "archive the starting chat", origin: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				swarms := map[string]*fakeSwarm{}
				d := newTwoPartRun(t, swarms)
				ssh := &leaseSSH{fn: func(host, command string) ([]byte, error) {
					server, slot := "api", "1"
					switch host {
					case "node-id-1.runtime.apipool.zerops":
					case "node-id-2.runtime.webpool.zerops":
						server, slot = "web", "2"
					default:
						return nil, fmt.Errorf("unexpected host %s", host)
					}
					status := `{"servers":{"` + server + `":{"status":"running","desired":"running"}}}`
					var phase topology.VersionRunPhase
					var output string
					switch {
					case strings.HasPrefix(command, relayedMark) && strings.Contains(command, " checkout --detach -q -f '"+acceptedRunCommit+"'") &&
						strings.Contains(command, "'"+acceptedRunRef+"'") && !strings.Contains(command, "git push"):
						phase, output = "checkout", "@@zcp-lease slot "+slot+"\n"
					case strings.Contains(command, "pnpm install --frozen-lockfile"):
						phase = "install"
					case strings.Contains(command, "@@zcp-devsup check"):
						phase, output = "start", "{}\n@@zcp-devsup check 0\n"
					case strings.Contains(command, "@@zcp-devsup declaration"):
						phase, output = "start", "{}\n@@zcp-devsup version 0\n"+status+"\n@@zcp-devsup status 0\n@@zcp-devsup declaration 1\n"
					case strings.Contains(command, "ctl 'reload'"):
						phase, output = "start", status+"\n@@zcp-devsup ctl 0\n"
					default:
						return nil, fmt.Errorf("unexpected command for %s", host)
					}
					file, err := mate.ReadStatus(d.StatusPath)
					if err != nil || file.Runs == nil || len(*file.Runs) != 1 || (*file.Runs)[0].Phase != phase {
						return nil, fmt.Errorf("the status file did not publish %s before the remote step", phase)
					}
					return []byte(output), nil
				}}
				d.SSH, d.HQGit = ssh, relayedThrough{deps: &d.LeaseDeps}
				ctx := context.Background()
				args := newRunInput()
				run, err := LaunchVersionRun(ctx, d, args, time.Time{})
				if err != nil || run == nil || run.State != "running" {
					t.Fatalf("version did not start its two detached copies: run = %+v, error = %v", run, err)
				}
				wantParts := []topology.VersionRunPart{
					{Pool: "apipool", Alias: "apipool-1", Address: "https://apipool-project-5001.example.test"},
					{Pool: "webpool", Alias: "webpool-2", Address: "https://webpool-project-5002.example.test"},
				}
				if run.Commit != acceptedRunTree || !reflect.DeepEqual(run.Parts, wantParts) {
					t.Fatalf("running tree %s, parts = %+v", run.Commit, run.Parts)
				}
				status, err := mate.ReadStatus(d.StatusPath)
				if err != nil || status.Runs == nil || !reflect.DeepEqual(*status.Runs, []topology.VersionRun{*run}) {
					t.Fatalf("status should carry the serving run: %+v, %v", status.Runs, err)
				}
				for _, part := range run.Parts {
					if _, found, err := readLeaseRecord(d.StateDir, part.Alias); err != nil || found {
						t.Fatalf("%s is addressable as a working copy: found = %t, error = %v", part.Alias, found, err)
					}
				}
				stop := VersionRunRequest{StopID: run.ID}
				if tc.origin {
					stop = VersionRunRequest{StopOrigin: run.Origin}
				}
				ended, err := StopVersionRun(ctx, d, stop)
				if err != nil || ended.State != "stopped" {
					t.Fatalf("stop left the run held: %+v, %v", ended, err)
				}
				status, err = mate.ReadStatus(d.StatusPath)
				if err != nil || status.Runs == nil || len(*status.Runs) > 0 {
					t.Fatalf("stop left a status row: %+v, %v", status.Runs, err)
				}
				for _, pool := range wantParts {
					swarm := swarms[orchestratorURL(pool.Pool)]
					if !reflect.DeepEqual(swarm.releases, []fakeRelease{{"place-" + pool.Pool, testLease, true}}) {
						t.Errorf("%s was not returned with a reset", pool.Pool)
					}
				}
			})
		})
	}
}

type versionRunAnswer struct {
	run *topology.VersionRun
	err error
}

// witness: internal/ops/lease_run.go | AdvanceVersionRun(current.Run, step.event, "") → AdvanceVersionRun(completed.Run, step.event, "")
func TestVersionRun_LPRunPendingStop_EndsBeforeTheOutstandingStep(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		phase     topology.VersionRunPhase
		lostReply bool
	}{
		{name: "place", phase: topology.VersionRunPlace},
		{name: "place reply lost", phase: topology.VersionRunPlace, lostReply: true},
		{name: "install", phase: topology.VersionRunInstall},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				d := newTwoPartRun(t, map[string]*fakeSwarm{})
				api, web := newPoolOrch("apipool", "id-apipool", 1), newPoolOrch(groupWebPool, "id-webpool", 2)
				orchestrators := map[string]SwarmAPI{orchestratorURL(api.pool): api, orchestratorURL(web.pool): web}
				d.Swarm = func(url, _ string) SwarmAPI { return orchestrators[url] }
				gate, entered := make(chan struct{}), make(chan struct{}, 1)
				resume := sync.OnceFunc(func() { close(gate) })
				var workers sync.WaitGroup
				defer func() { resume(); workers.Wait() }()
				if tc.phase == topology.VersionRunPlace {
					web.gate, web.entered = gate, entered
				}
				if tc.lostReply {
					web.acquireErr = context.DeadlineExceeded
				}
				d.SSH = &leaseSSH{fn: func(host, command string) ([]byte, error) {
					isWeb := strings.Contains(host, "."+web.pool+".")
					switch {
					case strings.Contains(command, "checkout --detach"):
						if isWeb {
							return []byte("@@zcp-lease slot 2\n"), nil
						}
						return []byte("@@zcp-lease slot 1\n"), nil
					case strings.Contains(command, "pnpm install --frozen-lockfile"):
						if isWeb {
							entered <- struct{}{}
							<-gate
						}
						return nil, nil
					default:
						t.Errorf("startup reached the supervisor after the run ended on %s", host)
						return nil, errors.New("unexpected server start")
					}
				}}
				d.HQGit = relayedThrough{deps: &d.LeaseDeps}
				ctx := context.Background()
				in := newRunInput()
				launched := make(chan versionRunAnswer, 1)
				workers.Go(func() {
					run, err := LaunchVersionRun(ctx, d, in, time.Now().Add(time.Minute))
					launched <- versionRunAnswer{run, err}
				})
				select {
				case <-entered:
				case out := <-launched:
					t.Fatalf("launch ended before %s: %+v, %v", tc.phase, out.run, out.err)
				}
				synctest.Wait()
				if api.leaseOf("c-apipool-1") == "" {
					t.Fatal("the API place was not held when the web part blocked")
				}
				pending, err := mate.ReadStatus(d.StatusPath)
				if err != nil || pending.Runs == nil || len(*pending.Runs) != 1 || (*pending.Runs)[0].Phase != tc.phase {
					t.Fatalf("status did not publish the outstanding %s step: %+v, %v", tc.phase, pending, err)
				}
				id := (*pending.Runs)[0].ID
				stop := VersionRunRequest{StopID: id}
				if tc.phase == topology.VersionRunPlace {
					stop = VersionRunRequest{StopOrigin: in.Origin}
				}
				stopped := make(chan versionRunAnswer, 1)
				workers.Go(func() {
					stopCtx, cancel := context.WithTimeout(ctx, versionRunReleaseBudget)
					defer cancel()
					run, err := StopVersionRun(stopCtx, d, stop)
					stopped <- versionRunAnswer{run, err}
				})
				synctest.Wait()
				select {
				case out := <-stopped:
					if out.err != nil || out.run == nil || out.run.State != topology.VersionRunStopped || out.run.Phase != tc.phase {
						t.Fatalf("stop during %s answered %+v, %v", tc.phase, out.run, out.err)
					}
				default:
					t.Fatalf("stop waited for %s to finish", tc.phase)
				}
				assertNoVersionRunInStatus(t, d.StatusPath)
				if api.leaseOf("c-apipool-1") != "" || web.leaseOf("c-webpool-2") != "" {
					t.Fatal("stop left a known place held until the outstanding call answered")
				}
				resume()
				out := <-launched
				if out.err != nil || out.run == nil || out.run.State != topology.VersionRunStopped || out.run.Phase != tc.phase {
					t.Fatalf("late %s changed the stopped run: %+v, %v", tc.phase, out.run, out.err)
				}
				if tc.lostReply && !strings.Contains(out.run.Reason, "unknown-holder") {
					t.Fatalf("the ended run lost its incomplete reservation warning: %q", out.run.Reason)
				}
				assertNoVersionRunInStatus(t, d.StatusPath)
				if api.leaseOf("c-apipool-1") != "" || web.leaseOf("c-webpool-2") != "" {
					t.Fatal("a place was still held after the outstanding call answered")
				}
			})
		})
	}
}

func assertNoVersionRunInStatus(t *testing.T, path string) {
	t.Helper()
	status, err := mate.ReadStatus(path)
	if err != nil || status.Runs == nil || len(*status.Runs) != 0 {
		t.Fatalf("the status still shows the stopped run: %+v, %v", status, err)
	}
}

// witness: internal/ops/lease_group.go | rp := m.rp → rp := m.rp; unlock, err := lockLeaseKeys(ctx, d.StateDir, "", "pool reservation", []string{m.pool}); if err != nil { m.err = err; return }; defer unlock()
func TestVersionRun_LPRunReservations_TwoBranchesCanReserveConcurrently(t *testing.T) {
	t.Parallel()
	for _, mate := range []bool{true, false} {
		t.Run(fmt.Sprintf("second acquire from Mate server: %t", mate), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				gf := newGroupFixture(t)
				gate, entered := make(chan struct{}), make(chan struct{}, 1)
				gf.hq.gate, gf.hq.entered = gate, entered
				resume := sync.OnceFunc(func() { close(gate) })
				var workers sync.WaitGroup
				defer func() { resume(); workers.Wait() }()
				ctx := context.Background()
				first := make(chan error, 1)
				workers.Go(func() {
					_, err := LeaseAcquireForMate(ctx, gf.deps, groupHQPool, testRepo, "first", time.Now().Add(time.Minute))
					first <- err
				})
				<-entered
				gf.hq.mu.Lock()
				gf.hq.gate, gf.hq.entered = nil, nil
				gf.hq.mu.Unlock()
				second := make(chan error, 1)
				workers.Go(func() {
					if mate {
						_, err := LeaseAcquireForMate(ctx, gf.deps, groupHQPool, testRepo, "second", time.Now().Add(time.Minute))
						second <- err
					} else {
						_, err := LeaseAcquire(ctx, gf.deps, groupHQPool, testRepo, "second")
						second <- err
					}
				})
				synctest.Wait()
				select {
				case err := <-second:
					if err != nil {
						t.Fatalf("second acquire was refused while the first was waiting: %v", err)
					}
				default:
					t.Fatal("a different branch waited behind a pending pool reservation")
				}
				if got := gf.records(t)["hqpool-3"].Branch; got != "second" {
					t.Fatalf("the first available place was recorded for branch %q, want second", got)
				}
				resume()
				if err := <-first; err != nil {
					t.Fatalf("the first acquire failed after its reservation answered: %v", err)
				}
			})
		})
	}
}

// witness: internal/ops/lease_run.go | reply.Reason == platform.SwarmReasonAllReserved → reply.Reason == platform.SwarmReasonContainersPreparing
func TestVersionRun_LPRunLastPlace_RefusesWithTheWinnerAndReturnsOtherPlaces(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		gf := newGroupFixture(t)
		for i := range 3 {
			gf.hq.put(reservedContainer(fmt.Sprintf("holder-%d", i), int64(i+8)), testLease)
		}
		d := VersionRunDeps{LeaseDeps: gf.deps, StatusPath: filepath.Join(gf.stateDir, "status.json"),
			OpenTree: func(context.Context, VersionRunTarget) (VersionRunSource, error) {
				return VersionRunSource{Pools: []string{groupHQPool, groupWebPool}}, nil
			},
		}
		gate, entered := make(chan struct{}), make(chan struct{}, 1)
		resume := sync.OnceFunc(func() { close(gate) })
		var workers sync.WaitGroup
		defer func() { resume(); workers.Wait() }()
		gf.hq.gate, gf.hq.entered = gate, entered
		ctx := context.Background()
		launched := make(chan versionRunAnswer, 1)
		workers.Go(func() {
			run, err := LaunchVersionRun(ctx, d, newRunInput(), time.Now().Add(time.Minute))
			launched <- versionRunAnswer{run, err}
		})
		select {
		case <-entered:
		case out := <-launched:
			t.Fatalf("run ended before trying to reserve the last place: %+v, %v", out.run, out.err)
		}
		gf.hq.mu.Lock()
		gf.hq.gate, gf.hq.entered = nil, nil
		gf.hq.mu.Unlock()
		working := make(chan error, 1)
		workers.Go(func() {
			_, err := LeaseAcquireForMate(ctx, gf.deps, groupHQPool, testRepo, "crew-work", time.Now().Add(time.Minute))
			working <- err
		})
		synctest.Wait()
		select {
		case err := <-working:
			if err != nil {
				t.Fatalf("the crewmate could not take the last place: %v", err)
			}
		default:
			t.Fatal("the crewmate waited for the version's reservation to finish")
		}
		gf.hq.mu.Lock()
		gf.hq.acquireErr = &platform.SwarmError{Status: 400, Reason: platform.SwarmReasonAllReserved}
		gf.hq.mu.Unlock()
		resume()
		out := <-launched
		var refusal *VersionRunRefusalError
		if out.run != nil || !errors.As(out.err, &refusal) || refusal.Code != PoolFullCode || len(refusal.Pools) != 1 {
			t.Fatalf("the raced reservation answered %+v, %v, want pool_full for one pool", out.run, out.err)
		}
		pool := refusal.Pools[0]
		crew := VersionRunHolder{Kind: "crew", Alias: "hqpool-3", Branch: "crew-work"}
		if pool.Pool != groupHQPool || pool.Free != 0 || len(pool.Holders) != 4 || !slices.Contains(pool.Holders, crew) {
			t.Fatalf("the full pool omitted the working copy that won the last place: %+v", pool)
		}
		if gf.web.leaseOf("c-webpool-7") != "" || gf.hq.leaseOf("c-hqpool-3") == "" {
			t.Fatal("the refusal kept the run's other place or reset the crewmate's place")
		}
		again, err := LaunchVersionRun(ctx, d, newRunInput(), time.Now().Add(time.Minute))
		if again != nil || !errors.As(err, &refusal) || refusal.Code != PoolFullCode {
			t.Fatalf("the same request replayed the refused run: %+v, %v", again, err)
		}
	})
}

// witness: internal/ops/lease_checkout.go | if actual == "" || actual != accepted { → if actual == "" {
func TestVersionRun_LPRunTree_WrongOrAbsentTreeReservesNothing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, gotTree string }{
		{name: "kept ref gone"},
		{name: "kept ref now points to another tree", gotTree: acceptedRunCommit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			swarms := map[string]*fakeSwarm{}
			d := newTwoPartRun(t, swarms)
			open := d.OpenTree
			d.OpenTree = func(ctx context.Context, target VersionRunTarget) (VersionRunSource, error) {
				if err := verifyVersionRunTree(tc.gotTree, target.Tree); err != nil {
					return VersionRunSource{}, err
				}
				return open(ctx, target)
			}
			_, err := LaunchVersionRun(context.Background(), d, newRunInput(), time.Time{})
			var refusal *VersionRunRefusalError
			if !errors.As(err, &refusal) || refusal.Code != "tree_missing" {
				t.Fatalf("wanted tree_missing before taking any place for %q, got %v", tc.gotTree, err)
			}
			for _, pool := range swarms {
				if len(pool.reserved) != 0 {
					t.Error("the missing tree reserved pool capacity")
				}
			}
		})
	}
}

// witness: internal/ops/lease_checkout.go | if len(pools) == 0 { → if false {
func TestVersionRun_LPRunPool_RefusalNamesTheMissingFact(t *testing.T) {
	t.Parallel()
	const noPool = "Run this version needs a dev pool for this repository, and this Mate has none."
	for _, tc := range []struct {
		name, service string
		pools         []string
		refusal       string
	}{
		{name: "no pools, server without service", refusal: noPool},
		{name: "no pools, server naming a service", service: "appdev", refusal: noPool},
		{name: "two pools, server without service", pools: []string{"apipool", "webpool"},
			refusal: "The accepted tree must name a dev pool for each server in a multi-part repository."},
		{name: "one pool, server naming another service", service: "appdev", pools: []string{"webpool"},
			refusal: "The accepted tree's dev server web runs on appdev, which is not a dev pool of this repository."},
		{name: "one pool, server without service", pools: []string{"webpool"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			decl := devsup.Declaration{PreviewPortBase: 5000, Servers: []devsup.Server{{Name: "web", Service: tc.service, Port: 3000, Command: "pnpm dev"}}}
			parts, err := versionRunParts(decl, tc.pools)
			if tc.refusal == "" {
				if err != nil || !slices.Equal(parts, tc.pools) {
					t.Fatalf("the only pool was not selected: parts = %v, error = %v", parts, err)
				}
				return
			}
			var refusal *VersionRunRefusalError
			if !errors.As(err, &refusal) || refusal.Code != "PREREQUISITE_MISSING" || refusal.Message != tc.refusal {
				t.Fatalf("wanted PREREQUISITE_MISSING %q, got %v", tc.refusal, err)
			}
		})
	}
}

// witness: internal/ops/lease_checkout.go | decl.PreviewForPool(pool) → devsup.PreviewServer(decl.ForService(pool))
func TestVersionRun_LPRunReserved_UsesOnlyAvailablePreviewListeners(t *testing.T) {
	t.Parallel()
	extra := devsup.Server{Name: "extra", Service: "webpool", Port: 4002}
	web := devsup.Server{Name: "web", Service: "webpool", Port: 3999}
	for _, tc := range []struct {
		name    string
		servers []devsup.Server
		want    []string
	}{
		{name: "valid preview beside a leaked declaration", servers: []devsup.Server{extra, web}, want: []string{"webpool"}},
		{name: "only listener is on another copy's port", servers: []devsup.Server{extra}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parts, err := versionRunParts(devsup.Declaration{PreviewPortBase: 4000, Servers: tc.servers}, []string{"webpool"})
			if !slices.Equal(parts, tc.want) {
				t.Errorf("parts = %v, want %v, error %v", parts, tc.want, err)
			}
			var refusal *VersionRunRefusalError
			if tc.want == nil {
				if !errors.As(err, &refusal) || refusal.Code != "PREREQUISITE_MISSING" {
					t.Errorf("error = %v, want missing Preview prerequisite", err)
				}
			} else if err != nil {
				t.Errorf("error = %v, want a runnable version", err)
			}
		})
	}
}

// witness: internal/ops/lease_run.go | may be held as unknown-holder until a pool admin → may be in use until a pool admin
func TestVersionRun_LPRunLost_ReplaysFailedRunAfterAnUnansweredReservation(t *testing.T) {
	t.Parallel()
	for _, lostPool := range []string{"apipool", "webpool"} {
		t.Run(lostPool, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				swarms := map[string]*fakeSwarm{}
				d := newTwoPartRun(t, swarms)
				swarms[orchestratorURL(lostPool)].acquireErr = context.DeadlineExceeded
				ctx := context.Background()
				in := newRunInput()
				run, err := LaunchVersionRun(ctx, d, in, time.Time{})
				if err != nil || run == nil || run.State != failedRunState || run.Phase != "place" || !strings.Contains(run.Reason, "unknown-holder") {
					t.Fatalf("run does not identify the unknown-holder outcome: %+v, %v", run, err)
				}
				replay, err := LaunchVersionRun(ctx, d, in, time.Time{})
				if err != nil || !reflect.DeepEqual(replay, run) {
					t.Fatalf("lost answer did not replay the failed run: %+v, %v", replay, err)
				}
				for _, pool := range []string{"apipool", "webpool"} {
					swarm := swarms[orchestratorURL(pool)]
					if pool != lostPool && !reflect.DeepEqual(swarm.releases, []fakeRelease{{"place-" + pool, testLease, true}}) {
						t.Errorf("the known place in %s was not reset after %s did not answer", pool, lostPool)
					}
				}
			})
		})
	}
}

// witness: internal/ops/lease_run.go | Snapshot: today, Pools: pools → Snapshot: &hq.PreviewBuildSnapshot{Services: today.Services}, Pools: pools
func TestVersionRun_LPRunCheck_ProjectsTheSnapshotDigest(t *testing.T) {
	t.Parallel()
	for _, digest := range []string{"2a97c3f2", "765ce377"} {
		t.Run(digest, func(t *testing.T) {
			t.Parallel()
			d := newTwoPartRun(t, map[string]*fakeSwarm{})
			check, err := CheckVersionRun(context.Background(), d, newRunInput().Target, func(context.Context) (*hq.PreviewBuildSnapshot, error) {
				return &hq.PreviewBuildSnapshot{
					Services:    []hq.PreviewBuildService{{Name: "pg", Type: "postgresql", Version: "17"}},
					VaultDigest: digest,
				}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			wire, err := json.Marshal(check)
			if err != nil {
				t.Fatal(err)
			}
			want := `"snapshot":{"services":[{"name":"pg","type":"postgresql","version":"17"}],"vaultDigest":"` + digest + `"}`
			if !bytes.Contains(wire, []byte(want)) {
				t.Fatalf("run-check did not carry the opaque vault digest and service facts: %s", wire)
			}
		})
	}
}

// witness: internal/ops/lease_run_decide.go | if rec.Request == req.Request { → if rec.Request == req.Replace {
func TestVersionRun_LPRunRequest_OnlyTheNamedRunCanBeReplaced(t *testing.T) {
	t.Parallel()
	starting := VersionRunRecord{Request: "req-1", Run: topology.VersionRun{ID: "run-1", Person: "person-1", State: "starting"}}
	running := VersionRunRecord{Request: "req-1", Run: topology.VersionRun{ID: "run-1", Person: "person-1", State: "running"}}
	stopped := VersionRunRecord{Request: "req-1", Run: topology.VersionRun{ID: "run-1", Person: "person-1", State: "stopped"}}
	failed := VersionRunRecord{Request: "req-1", Run: topology.VersionRun{ID: "run-1", Person: "person-1", State: failedRunState}}
	successor := VersionRunRecord{Request: "req-2", Run: topology.VersionRun{ID: "run-2", Person: "person-1", State: "running"}}
	for _, tc := range []struct {
		name    string
		records []VersionRunRecord
		req     VersionRunRequest
		want    VersionRunDecision
	}{
		{
			name: "first run",
			req:  VersionRunRequest{Person: "person-1", Request: "req-1"},
			want: VersionRunDecision{Action: VersionRunLaunch},
		},
		{
			name:    "lost answer while starting",
			records: []VersionRunRecord{starting},
			req:     VersionRunRequest{Person: "person-1", Request: "req-1"},
			want:    VersionRunDecision{Action: VersionRunReturn, RunID: "run-1"},
		},
		{
			name:    "lost answer after start",
			records: []VersionRunRecord{running},
			req:     VersionRunRequest{Person: "person-1", Request: "req-1"},
			want:    VersionRunDecision{Action: VersionRunReturn, RunID: "run-1"},
		},
		{
			name:    "lost answer after replacement",
			records: []VersionRunRecord{successor, stopped},
			req:     VersionRunRequest{Person: "person-1", Request: "req-1"},
			want:    VersionRunDecision{Action: VersionRunReturn, RunID: "run-1"},
		},
		{
			name:    "lost answer after a failed start",
			records: []VersionRunRecord{failed},
			req:     VersionRunRequest{Person: "person-1", Request: "req-1"},
			want:    VersionRunDecision{Action: VersionRunReturn, RunID: "run-1"},
		},
		{
			name:    "another request while starting",
			records: []VersionRunRecord{starting},
			req:     VersionRunRequest{Person: "person-1", Request: "req-2"},
			want:    VersionRunDecision{Action: VersionRunRefuse, Code: "run_exists", RunID: "run-1"},
		},
		{
			name:    "another request while running",
			records: []VersionRunRecord{running},
			req:     VersionRunRequest{Person: "person-1", Request: "req-2"},
			want:    VersionRunDecision{Action: VersionRunRefuse, Code: "run_exists", RunID: "run-1"},
		},
		{
			name:    "replace the active run",
			records: []VersionRunRecord{starting},
			req:     VersionRunRequest{Person: "person-1", Request: "req-2", Replace: "run-1"},
			want:    VersionRunDecision{Action: VersionRunReplace, RunID: "run-1"},
		},
		{
			name:    "replace a stale row",
			records: []VersionRunRecord{successor, stopped},
			req:     VersionRunRequest{Person: "person-1", Request: "req-3", Replace: "run-1"},
			want:    VersionRunDecision{Action: VersionRunRefuse, Code: "run_exists", RunID: "run-2"},
		},
		{
			name:    "a new launch after failure",
			records: []VersionRunRecord{failed},
			req:     VersionRunRequest{Person: "person-1", Request: "req-2"},
			want:    VersionRunDecision{Action: VersionRunLaunch},
		},
		{
			name:    "someone else's run leaves this person's slot open",
			records: []VersionRunRecord{running},
			req:     VersionRunRequest{Person: "person-2", Request: "req-2", Replace: "run-1"},
			want:    VersionRunDecision{Action: VersionRunLaunch},
		},
		{
			name:    "another person cannot replay the request",
			records: []VersionRunRecord{running},
			req:     VersionRunRequest{Person: "person-2", Request: "req-1"},
			want:    VersionRunDecision{Action: VersionRunRefuse, Code: platform.ErrInvalidUsage},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := DecideVersionRun(tc.req, tc.records, nil); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("decision = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// witness: internal/ops/lease_run_decide.go | if occupied >= pool.Capacity { → if occupied > pool.Capacity {
func TestVersionRun_LPRunCapacity_RefusalNamesHoldersInEveryFullPool(t *testing.T) {
	t.Parallel()
	poolA := VersionRunPool{Pool: "webpool", Capacity: 1, Holders: []VersionRunHolder{{Kind: "run", Alias: "webpool-1", RunID: "run-1"}}}
	poolB := VersionRunPool{Pool: "apipool", Capacity: 2, Holders: []VersionRunHolder{
		{Kind: "draft", Alias: "apipool-1", Branch: "draft-1"},
		{Kind: "crew", Alias: "apipool-2", Branch: "crew-1"},
	}}
	active := VersionRunRecord{Request: "req-1", Run: topology.VersionRun{ID: "run-1", Person: "person-1", State: "running"}}
	for _, tc := range []struct {
		name    string
		records []VersionRunRecord
		req     VersionRunRequest
		pools   []VersionRunPool
		want    VersionRunDecision
	}{
		{
			name: "two pools with places",
			req:  VersionRunRequest{Person: "person-1", Request: "req-1"},
			pools: []VersionRunPool{
				{Pool: "webpool", Capacity: 1},
				{Pool: "apipool", Capacity: 2, Holders: []VersionRunHolder{{Kind: "draft", Alias: "apipool-1", Branch: "draft-1"}}},
			},
			want: VersionRunDecision{Action: VersionRunLaunch},
		},
		{
			name:    "both pools full for a different person",
			records: []VersionRunRecord{active},
			req:     VersionRunRequest{Person: "person-2", Request: "req-2", Replace: "run-1"},
			pools:   []VersionRunPool{poolA, poolB},
			want:    VersionRunDecision{Action: VersionRunRefuse, Code: "pool_full", Full: []VersionRunPool{poolA, poolB}},
		},
		{
			name:    "retry reads its run even when all places are now held",
			records: []VersionRunRecord{active},
			req:     VersionRunRequest{Person: "person-1", Request: "req-1"},
			pools:   []VersionRunPool{poolA, poolB},
			want:    VersionRunDecision{Action: VersionRunReturn, RunID: "run-1"},
		},
		{
			name:    "replacing would leave another pool full",
			records: []VersionRunRecord{active},
			req:     VersionRunRequest{Person: "person-1", Request: "req-2", Replace: "run-1"},
			pools:   []VersionRunPool{poolA, poolB},
			want:    VersionRunDecision{Action: VersionRunRefuse, Code: "pool_full", Full: []VersionRunPool{poolB}},
		},
		{
			name:    "one pool has only the predecessor's place",
			records: []VersionRunRecord{active},
			req:     VersionRunRequest{Person: "person-1", Request: "req-2", Replace: "run-1"},
			pools:   []VersionRunPool{poolA, {Pool: "apipool", Capacity: 1}},
			want:    VersionRunDecision{Action: VersionRunReplace, RunID: "run-1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := DecideVersionRun(tc.req, tc.records, tc.pools); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("decision = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// witness: internal/ops/lease_run.go | return VersionRunHolder{Kind: poolHolderRun, Alias: run.Places[i].alias(), RunID: run.Run.ID} → return VersionRunHolder{Kind: LeaseStateUnknownHolder, Alias: run.Places[i].alias()}
func TestLease_LPRunHolder_StatusAndFullPoolNameTheRun(t *testing.T) {
	t.Parallel()
	const runID = "run-17"
	for _, tc := range []struct {
		name   string
		places int64
		check  func(t *testing.T, fx *leaseFixture)
	}{
		{
			name:   "status distinguishes a working copy, run and unknown reservation",
			places: 3,
			check: func(t *testing.T, fx *leaseFixture) {
				t.Helper()
				copyPlace := fx.swarm.containers[0]
				if err := writeLeaseRecord(fx.stateDir, leaseRecord{
					PoolHostname: testPoolHost, PoolServiceID: copyPlace.ServiceID,
					ContainerID: copyPlace.ID, ContainerNumber: copyPlace.Number, ContainerHostname: copyPlace.Hostname,
					Lease: testLease, Branch: "draft", AcquiredAt: "2026-11-29T12:00:00Z",
				}); err != nil {
					t.Fatal(err)
				}
				status, err := LeaseStatus(t.Context(), fx.deps, testPoolHost)
				if err != nil {
					t.Fatal(err)
				}
				views := status.Leases
				if len(views) != 3 {
					t.Fatalf("status listed %d places, want 3", len(views))
				}
				if v := views[0]; v.Alias != "devpool-1" || v.State != LeaseStateHeld || v.Branch != "draft" || v.RunID != "" {
					t.Errorf("status place 1 = %+v, want held working copy on draft", v)
				}
				if v := views[1]; v.Alias != "devpool-2" || v.State != LeaseStateUnknownHolder || v.RunID != "" {
					t.Errorf("status place 2 = %+v, want unknown-holder", v)
				}
				if v := views[2]; v.Alias != "devpool-3" || v.State != LeaseStateHeld || v.RunID != runID || v.Note != "" {
					t.Errorf("status place 3 state=%q run=%q note=%q, want held by %s with no lost-acquire note", v.State, v.RunID, v.Note, runID)
				}
			},
		},
		{
			name:   "acquire refuses with the full pool's run",
			places: 1,
			check: func(t *testing.T, fx *leaseFixture) {
				t.Helper()
				fx.swarm.limits = platform.SwarmPool{MaximumContainerCount: 1}
				fx.swarm.acquireErr = allReserved(causeAtMaximum)
				_, err := LeaseAcquire(t.Context(), fx.deps, testPoolHost, testRepo, "draft")
				var full *LeasePoolFullError
				if !errors.As(err, &full) || full.APICode != platform.SwarmReasonAllReserved {
					t.Fatalf("acquire = %v, want the full-pool refusal", err)
				}
				personMessage, personSuggestion := full.PersonWords()
				for _, refusal := range []struct{ message, suggestion string }{
					{full.Message, full.Suggestion}, {personMessage, personSuggestion},
				} {
					if !strings.Contains(refusal.message, runID) || !strings.Contains(refusal.message, "devpool-1") ||
						strings.Contains(refusal.message+refusal.suggestion, LeaseStateUnknownHolder) ||
						strings.Contains(refusal.message+refusal.suggestion, "lost acquire") {
						t.Errorf("refusal = %q / %q, want devpool-1 held by run %s", refusal.message, refusal.suggestion, runID)
					}
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fx := newLeaseFixture(t)
			fx.swarm.containers = reservedRange(tc.places)
			place := fx.swarm.containers[tc.places-1]
			record := VersionRunRecord{
				Run: topology.VersionRun{ID: runID, State: topology.VersionRunRunning},
				Places: []leaseRecord{{PoolHostname: testPoolHost, PoolServiceID: place.ServiceID,
					ContainerID: place.ID, ContainerNumber: place.Number, ContainerHostname: place.Hostname, Lease: testLease}},
			}
			if err := editVersionRuns(VersionRunDeps{LeaseDeps: fx.deps}, false, func(records *[]VersionRunRecord) (bool, error) {
				*records = []VersionRunRecord{record}
				return true, nil
			}); err != nil {
				t.Fatal(err)
			}
			tc.check(t, fx)
		})
	}
}

// witness: internal/ops/lease_run_decide.go | if req.StopID != "" && req.StopID != rec.Run.ID || req.StopOrigin != "" && req.StopOrigin != rec.Run.Origin { → if req.StopOrigin != "" && req.StopOrigin != rec.Run.Origin {
func TestVersionRun_LPRunStop_TheAddressedRunIsTheOnlyStopTarget(t *testing.T) {
	t.Parallel()
	old := VersionRunRecord{Run: topology.VersionRun{ID: "run-1", Person: "person-1", Origin: "chat-1", State: "stopped"}}
	successor := VersionRunRecord{Run: topology.VersionRun{ID: "run-2", Person: "person-1", Origin: "chat-1", State: "starting"}}
	other := VersionRunRecord{Run: topology.VersionRun{ID: "run-3", Person: "person-2", Origin: "chat-2", State: "running"}}
	failed := VersionRunRecord{Run: topology.VersionRun{ID: "run-4", Person: "person-3", Origin: "chat-3", State: failedRunState}}
	records := []VersionRunRecord{failed, other, successor, old}
	for _, tc := range []struct {
		name string
		req  VersionRunRequest
		want VersionRunDecision
	}{
		{
			name: "stale row in the successor's chat",
			req:  VersionRunRequest{StopID: "run-1"},
			want: VersionRunDecision{Action: VersionRunReturn, RunID: "run-1"},
		},
		{
			name: "stop while starting",
			req:  VersionRunRequest{StopID: "run-2"},
			want: VersionRunDecision{Action: VersionRunStop, RunID: "run-2"},
		},
		{
			name: "an archive stops the run that chat started",
			req:  VersionRunRequest{StopOrigin: "chat-1"},
			want: VersionRunDecision{Action: VersionRunStop, RunID: "run-2"},
		},
		{
			name: "stop a failed run by ID",
			req:  VersionRunRequest{StopID: "run-4"},
			want: VersionRunDecision{Action: VersionRunReturn, RunID: "run-4"},
		},
		{
			name: "archive a chat whose run failed",
			req:  VersionRunRequest{StopOrigin: "chat-3"},
			want: VersionRunDecision{Action: VersionRunReturn, RunID: "run-4"},
		},
		{
			name: "unknown ID",
			req:  VersionRunRequest{StopID: "run-5"},
			want: VersionRunDecision{Action: VersionRunNoMatch},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := DecideVersionRun(tc.req, records, nil)
			if got.Action != tc.want.Action || got.RunID != tc.want.RunID {
				t.Fatalf("decision = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// witness: internal/ops/lease_run.go | allowed = starting && phase == topology.VersionRunStart → allowed = starting
func TestVersionRun_LPRunPhase_OnlyACompletedStartRuns(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                    string
		before, after           topology.VersionRunState
		beforePhase, afterPhase topology.VersionRunPhase
		event                   VersionRunEvent
		ok                      bool
	}{
		{name: "admit", after: "starting", afterPhase: "place", event: VersionRunAdmitted, ok: true},
		{name: "place", before: "starting", beforePhase: "place", after: "starting", afterPhase: "checkout", event: VersionRunPlaced, ok: true},
		{name: "checkout", before: "starting", beforePhase: "checkout", after: "starting", afterPhase: "install", event: VersionRunCheckedOut, ok: true},
		{name: "install", before: "starting", beforePhase: "install", after: "starting", afterPhase: "start", event: VersionRunInstalled, ok: true},
		{name: "start", before: "starting", beforePhase: "start", after: "running", afterPhase: "start", event: VersionRunServersStarted, ok: true},
		{name: "unexpected early start", before: "starting", beforePhase: "install", after: "starting", afterPhase: "install", event: VersionRunServersStarted},
		{name: "failed checkout", before: "starting", beforePhase: "checkout", after: failedRunState, afterPhase: "checkout", event: VersionRunStartFailed, ok: true},
		{name: "stop while placing", before: "starting", beforePhase: "place", after: "stopped", afterPhase: "place", event: VersionRunStopped, ok: true},
		{name: "stop a running version", before: "running", beforePhase: "start", after: "stopped", afterPhase: "start", event: VersionRunStopped, ok: true},
		{name: "late start result", before: "stopped", beforePhase: "start", after: "stopped", afterPhase: "start", event: VersionRunServersStarted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const reason = "The kept tree could not be read."
			got, ok := AdvanceVersionRun(topology.VersionRun{ID: "run-1", State: tc.before, Phase: tc.beforePhase}, tc.event, reason)
			if ok != tc.ok || got.State != tc.after || got.Phase != tc.afterPhase {
				t.Fatalf("advance = (%s, %s, %t), want (%s, %s, %t)", got.State, got.Phase, ok, tc.after, tc.afterPhase, tc.ok)
			}
			if tc.after == failedRunState && got.Reason != reason {
				t.Fatalf("failed run reason = %q, want %q", got.Reason, reason)
			}
		})
	}
}

// witness: internal/ops/lease_run.go | return versionRunPlacement{}, failedVersionRunPreflight(in, "Could not read the accepted tree from Git. Check the repository connection."), nil → return versionRunPlacement{}, failedVersionRunPreflight(in, "Could not read the accepted tree from Git. Check the repository connection."), createVersionRun(d, newVersionRun(in))
func TestVersionRun_LPRunPreflight_RetryReadsAgainAfterAFailedRead(t *testing.T) {
	t.Parallel()
	d := newTwoPartRun(t, map[string]*fakeSwarm{})
	reads := 0
	d.OpenTree = func(context.Context, VersionRunTarget) (VersionRunSource, error) {
		reads++
		if reads == 1 {
			return VersionRunSource{}, errors.New("git unreachable")
		}
		return VersionRunSource{}, verifyVersionRunTree("", acceptedRunTree)
	}
	ctx := context.Background()
	run, err := LaunchVersionRun(ctx, d, newRunInput(), time.Time{})
	if err != nil || run == nil || run.State != failedRunState {
		t.Fatalf("the unreadable tree answered %+v, %v, want a failed run", run, err)
	}
	retry, err := LaunchVersionRun(ctx, d, newRunInput(), time.Time{})
	var refusal *VersionRunRefusalError
	if retry != nil || !errors.As(err, &refusal) || refusal.Code != "tree_missing" {
		t.Fatalf("the retry replayed the failed read instead of reading again: %+v, %v", retry, err)
	}
}

// witness: internal/ops/lease_run.go | if versionRunActive(rec.Run) || len(rec.Places) > 0 { → if versionRunActive(rec.Run) {
func TestVersionRun_LPRunBound_KeepsTheLatestEndedRunPerPerson(t *testing.T) {
	t.Parallel()
	row := func(id, person string, state topology.VersionRunState, places int) VersionRunRecord {
		return VersionRunRecord{Request: "req-" + id, Run: topology.VersionRun{ID: id, Person: person, State: state},
			Places: make([]leaseRecord, places)}
	}
	records := []VersionRunRecord{
		row("run-6", "person-1", topology.VersionRunStarting, 0),
		row("run-5", "person-2", topology.VersionRunFailed, 0),
		row("run-4", "person-1", topology.VersionRunStopped, 0),
		row("run-3", "person-1", topology.VersionRunFailed, 0),
		row("run-2", "person-1", topology.VersionRunStopped, 1),
		row("run-1", "person-2", topology.VersionRunStopped, 0),
	}
	kept := make([]string, 0, len(records))
	for _, rec := range pruneVersionRuns(records) {
		kept = append(kept, rec.Run.ID)
	}
	if want := []string{"run-6", "run-5", "run-4", "run-2"}; !slices.Equal(kept, want) {
		t.Fatalf("kept %v, want %v", kept, want)
	}
}

// witness: internal/ops/lease_run.go | unlockOrigin, err := lockVersionRunOrigin(startCtx, d.StateDir, in.Origin) → unlockOrigin, err := func() {}, error(nil)
func TestVersionRun_LPRunArchive_StopWaitsForTheLaunchInPreflight(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		d := newTwoPartRun(t, map[string]*fakeSwarm{})
		api, web := newPoolOrch("apipool", "id-apipool", 1), newPoolOrch(groupWebPool, "id-webpool", 2)
		orchestrators := map[string]SwarmAPI{orchestratorURL(api.pool): api, orchestratorURL(web.pool): web}
		d.Swarm = func(url, _ string) SwarmAPI { return orchestrators[url] }
		d.SSH = &leaseSSH{fn: func(host, _ string) ([]byte, error) {
			t.Errorf("the archived chat's run reached %s", host)
			return nil, errors.New("unexpected checkout")
		}}
		tree, treeEntered := make(chan struct{}), make(chan struct{}, 1)
		place := make(chan struct{})
		web.gate, web.entered = place, make(chan struct{}, 1)
		resumeTree, resumePlace := sync.OnceFunc(func() { close(tree) }), sync.OnceFunc(func() { close(place) })
		var workers sync.WaitGroup
		defer func() { resumeTree(); resumePlace(); workers.Wait() }()
		open := d.OpenTree
		d.OpenTree = func(ctx context.Context, target VersionRunTarget) (VersionRunSource, error) {
			treeEntered <- struct{}{}
			<-tree
			return open(ctx, target)
		}
		ctx := context.Background()
		in := newRunInput()
		launched := make(chan versionRunAnswer, 1)
		workers.Go(func() {
			run, err := LaunchVersionRun(ctx, d, in, time.Now().Add(time.Minute))
			launched <- versionRunAnswer{run, err}
		})
		<-treeEntered
		stopped := make(chan versionRunAnswer, 1)
		workers.Go(func() {
			stopCtx, cancel := context.WithTimeout(ctx, versionRunReleaseBudget)
			defer cancel()
			run, err := StopVersionRun(stopCtx, d, VersionRunRequest{StopOrigin: in.Origin})
			stopped <- versionRunAnswer{run, err}
		})
		synctest.Wait()
		select {
		case out := <-stopped:
			t.Fatalf("the archive answered before the launch recorded its run: %+v, %v", out.run, out.err)
		default:
		}
		resumeTree()
		out := <-stopped
		if out.err != nil || out.run == nil || out.run.State != topology.VersionRunStopped {
			t.Fatalf("the archive did not stop its chat's run: %+v, %v", out.run, out.err)
		}
		resumePlace()
		if out := <-launched; out.run == nil || out.run.State != topology.VersionRunStopped {
			t.Fatalf("the archived chat's launch answered %+v, %v, want its stopped run", out.run, out.err)
		}
	})
}
