package ops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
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
		{name: "stop while placing", before: "starting", beforePhase: "place", after: "stopped", afterPhase: "place", event: VersionRunStopFinished, ok: true},
		{name: "stop a running version", before: "running", beforePhase: "start", after: "stopped", afterPhase: "start", event: VersionRunStopFinished, ok: true},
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
