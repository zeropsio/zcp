package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

type whereBlockedSSH struct {
	started chan struct{}
	once    sync.Once
}

// witness: internal/tools/where.go | env = env.WithParts(nil) → env = env.WithParts(serverStates)
func TestWhere_WGPart_UsesTheStatusPartName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, setup, server, want string
	}{
		{"preview", "preview", "web", "preview"},
		{"app preview", "app-preview", "web", "app-preview"},
		{"no pair", "", "web", "web"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var services []workflow.ServiceSnapshot
			if tc.setup != "" {
				services = []workflow.ServiceSnapshot{{Hostname: "pool", DevIsPool: true, Stages: []topology.StageRef{{Hostname: "stage", SetupName: tc.setup}}}}
			}
			leases := []workflow.LeaseSnapshot{{Alias: "pool-1", Pool: "pool", State: "held", Branch: "feature"}}
			env := workflow.StateEnvelope{Services: services, Leases: &leases}
			servers := map[string]ops.DevServerRead{"pool-1": {Servers: []topology.DevServerState{{Name: tc.server, Status: "running"}}}}
			facts := whereFacts(env, nil, nil, servers, nil, nil, runtime.Info{}, nil, time.Time{}, nil, nil, nil)
			if len(facts.Copies) != 1 || facts.Copies[0].Part != tc.want || len(facts.Copies[0].DevServers) != 1 || facts.Copies[0].DevServers[0].Name != tc.server {
				t.Fatalf("copies = %+v, want part %q and server %q", facts.Copies, tc.want, tc.server)
			}
			if tc.setup != "" && (len(facts.Stages) != 1 || facts.Stages[0].Part != tc.want) {
				t.Errorf("stages = %+v, want part %q", facts.Stages, tc.want)
			}
		})
	}
}

// witness: internal/tools/where.go | 		if run.Slot == mate.RunMain { → 		if run.Slot == mate.RunDev {
// witness: internal/tools/where.go | 	if !rt.MateEnabled { → 	if false {
func TestWhere_WGMainRun_ReadsTheStoredMainRunsOfAMate(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "mate-status.json")
	runs := []mate.Run{
		{Slot: mate.RunMain, Host: "apistage", State: mate.RunBuilding},
		{Slot: mate.RunDev, Host: "apistage", State: mate.RunRunning},
	}
	raw, err := json.Marshal(mate.Status{Runs: &runs})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := whereMainRuns(runtime.Info{MateEnabled: true}, path); len(got) != 1 || got["apistage"].State != mate.RunBuilding {
		t.Errorf("main runs = %+v, want apistage building", got)
	}
	if got := whereMainRuns(runtime.Info{}, path); got != nil {
		t.Errorf("outside a Mate, main runs = %+v, want none", got)
	}
	if got := whereMainRuns(runtime.Info{MateEnabled: true}, filepath.Join(t.TempDir(), "absent.json")); got != nil {
		t.Errorf("an absent status file gives %+v, want none", got)
	}
}

// witness: internal/tools/where.go | Task: lease.Task → Task: ""
func TestWhere_WGTask_UsesEachBoundLeasesTask(t *testing.T) {
	t.Parallel()
	leases := []workflow.LeaseSnapshot{
		{Alias: "pool-1", Branch: "fix-a", Task: "task-a", State: "held"},
		{Alias: "pool-2", Branch: "fix-b", Task: "task-b", State: "held"},
	}
	env := workflow.StateEnvelope{Leases: &leases}
	answer := workflow.RenderWhere(whereFacts(env, nil, nil, nil, nil, nil, runtime.Info{}, []string{"pool-1", "pool-2"}, time.Time{}, nil, nil, nil))
	for _, want := range []string{"pool-1 (this conversation's) [task task-a]", "pool-2 (this conversation's) [task task-b]"} {
		if !strings.Contains(answer, want) {
			t.Errorf("where lacks %q:\n%s", want, answer)
		}
	}
}

// WG-STANDING — Where lists only open changes without a working copy, while their standing leaves existing tool JSON unchanged.
// witness: internal/tools/hq_change_status.go | line.Open = hq.ChangeIsOpen(change.State) → line.Open = true
func TestWhere_WGStanding_ListsOnlyOpenChanges(t *testing.T) {
	t.Parallel()
	app := "app-1"
	change := workflow.HQChange{AppID: app, Repos: []string{"app"}, Number: 7, Branch: "feature", Told: &workflow.HQChangeTold{State: hq.ChangeOpen}}
	at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	read := "Where the work stands, read by zcp at 2026-11-25T12:00:00Z. A tool result you received after that is newer."
	header := read + "\nchange #7 feature: no working copy"
	empty := read + "\n" + workflow.WhereNoPart
	for _, tc := range []struct {
		name, state, wire, want string
		open                    bool
	}{
		{"open", hq.ChangeOpen, `{"number":7,"branch":"feature","labels":null,"leases":null,"merged":false}`, header, true},
		{"closed", hq.ChangeClosed, `{"number":7,"branch":"feature","labels":null,"leases":null,"merged":false}`, empty, false},
		{"merged", hq.ChangeMerged, `{"number":7,"branch":"feature","labels":null,"leases":null,"merged":true}`, empty, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			state := statePtr(hq.MateFacts{AppID: &app, Changes: []hq.MateChange{{Number: 7, Branch: "feature", State: tc.state, Repos: []hq.ChangeRepo{{Repo: "app"}}}}})
			line, _, _ := changeLineNow(change, state)
			wire, err := json.Marshal(line)
			if err != nil || line.Open != tc.open || string(wire) != tc.wire {
				t.Fatalf("open = %v; wire = %s, err = %v; want %v and %s", line.Open, wire, err, tc.open, tc.wire)
			}
			got := workflow.RenderWhere(whereFacts(workflow.StateEnvelope{}, nil, nil, nil, nil, []workflow.HQRepoChanges{{Repo: "app", Changes: []workflow.HQChangeLine{line}}}, runtime.Info{}, nil, at, nil, nil, nil))
			if got != tc.want {
				t.Fatalf("where = %q; want %q", got, tc.want)
			}
		})
	}
}

func (s *whereBlockedSSH) ExecSSH(ctx context.Context, _, _ string) ([]byte, error) {
	s.once.Do(func() { close(s.started) })
	<-ctx.Done()
	return nil, ctx.Err()
}

func (s *whereBlockedSSH) ExecSSHStdin(ctx context.Context, host, cmd string, _ []byte) ([]byte, error) {
	return s.ExecSSH(ctx, host, cmd)
}

// witness: internal/tools/where.go | if !event.lease { → if event.lease {
func TestWhere_WGBaseRead_ReadsMainBesideTheClassicRef(t *testing.T) {
	t.Parallel()
	const head = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for _, tt := range []struct {
		name, root string
		lease      bool
	}{
		{name: "classic", root: ops.DevRepoRoot},
		{name: "lease", root: ops.LeaseWorkDir, lease: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				releaseRef := make(chan struct{})
				g := whereGatherer{
					rt:       runtime.Info{MateEnabled: true, HQ: &runtime.HQLink{}},
					events:   make(chan whereEvent, 4),
					branches: map[string]whereEvent{},
					refs:     map[string]whereEvent{},
					hqReads:  map[string]whereEvent{},
					deps: ops.LeaseDeps{
						SSH: checkoutSSH{head: head, branch: "feature", work: "checkout-clean", unpushed: "0"},
						GitRelay: func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
							select {
							case <-releaseRef:
								return []byte(head + "\trefs/heads/feature\n"), nil
							case <-ctx.Done():
								return nil, ctx.Err()
							}
						},
					},
				}
				g.startHead(ctx, "checkout", tt.root, "app", tt.lease)
				done := make(chan struct{})
				go func() { g.receive(ctx); close(done) }()
				synctest.Wait()
				if got := g.refs["checkout"]; tt.lease {
					if got.baseUnpushed != nil {
						t.Errorf("lease read %d commits against main while the ref was pending", *got.baseUnpushed)
					}
				} else if got.baseUnpushed == nil || *got.baseUnpushed != 0 {
					t.Error("classic copy did not read zero unpushed commits while the ref was pending")
				}
				close(releaseRef)
				<-done
				got := g.refs["checkout"]
				if got.ref == nil || !got.ref.Published || got.ref.Head != head {
					t.Fatalf("ref = %+v, want the published head %s", got.ref, head)
				}
				if tt.lease != (got.baseUnpushed == nil) {
					t.Fatal("the remote ref displaced the independent base result")
				}
				if tt.lease {
					t.Log("lease returned the published head without a base count")
				} else {
					t.Log("classic checkout returned zero unpushed commits before the published head")
				}
			})
		})
	}
}

// WG-BOUND — A read still unanswered when the bound passes leaves its fact not read and the answer still comes with every fact that was read.
// witness: internal/tools/where.go | return g.render(), g.repairDue, nil → return "", false, ctx.Err()
func TestWhere_WGBound_KeepsIndependentFacts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeLeaseRecordFile(t, dir, "devpool", "svc-pool", "c-abc", 3, "feat-x")
	meta := &workflow.ServiceMeta{Hostname: "devpool", Mode: topology.PlanModeStandard,
		BootstrappedAt: "2026-11-25", DevPool: &workflow.DevPoolRef{ServiceID: "svc-pool"},
		Stages: []topology.StageRef{{Hostname: "appstage", SetupName: "app"}}}
	if err := workflow.WriteServiceMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	pool := swarmPoolService("svc-pool", "devpool", "ACTIVE")
	running := "main 7e2d4c1"
	stage := platform.ServiceStack{ID: "svc-stage", Name: "appstage", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"},
		ActiveAppVersion: &platform.ActiveAppVersionDigest{ID: "av-1", Built: true, Source: "CLI", Name: &running}}
	client := platform.NewMock().WithProject(&platform.Project{ID: "proj-1", Name: "proj"}).
		WithServices([]platform.ServiceStack{pool, stage}).
		WithServiceEnv("svc-pool", []platform.ServiceEnvVar{{Key: "API_TOKEN", Content: "test", Sensitive: true}})
	orchestrator := retireSwarm{containers: []platform.SwarmContainer{{ID: "c-abc", Number: 3, Hostname: "node-id-3.runtime.devpool.zerops", Status: "ACTIVE", LockState: "reserved"}}}
	ssh := &whereBlockedSSH{started: make(chan struct{})}
	deps := ops.LeaseDeps{Client: client, ProjectID: "proj-1", StateDir: dir, SSH: ssh,
		Swarm: func(string, string) ops.SwarmAPI { return orchestrator }}
	at := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		type answer struct {
			text string
			err  error
		}
		result := make(chan answer, 1)
		go func() {
			text, err := WhereAnswer(ctx, deps, runtime.Info{}, []string{"devpool-3"}, at)
			result <- answer{text, err}
		}()
		<-ssh.started
		synctest.Wait() // The independently answered stage has reached the coordinator.
		cancel()
		got := <-result
		want := "Where the work stands, read by zcp at 2026-11-25T12:00:00Z. A tool result you received after that is newer.\n" +
			"devpool-3 (this conversation's): part app, branch feat-x, working copy not read (no answer in 3 s); dev servers not read (no answer in 3 s)\n" +
			"stage appstage (part app) runs main 7e2d4c1"
		if got.err != nil || got.text != want {
			t.Fatalf("answer = %q, error = %v; want %q", got.text, got.err, want)
		}
	})
}

// countedHQ counts the Mate's state reads it hands to HQ.
type countedHQ struct {
	hq    hq.Doer
	reads atomic.Int32
}

func (c *countedHQ) Do(req *http.Request) (*http.Response, error) {
	if req.URL.Path == "/api/mate/state" {
		c.reads.Add(1)
	}
	return c.hq.Do(req)
}

// WG-POOLDOWN — A copy whose pool sleeps or starts is said so, with what reads it again, and its open change is still read from HQ by the lease's branch.
// witness: internal/tools/where.go | g.startChangeRead(ctx, lease.Alias, lease.HQ.Repo, lease.Branch) → _ = lease
// witness: internal/tools/where.go | input.Unread = workcopy.PoolDownWords() → input.Unread = "lease was not verified"
// witness: internal/workflow/where.go | work = worktree.PoolDown → _ = work
func TestWhere_WGPoolDown_SaysTheCopySleepsAndItsChange(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status string
		want   []string
	}{
		{"STOPPED", []string{"its pool devpool sleeps and wakes with the next call to the copy", ", asleep;"}},
		{"STARTING", []string{"its pool devpool is starting, and a call to the copy waits for it", ", starting;"}},
	} {
		t.Run(tc.status, func(t *testing.T) {
			t.Parallel()
			dir, rt := openTaskState(t, openTaskRepo, "")
			srv := httptest.NewServer(hqtest.StateRoute(`{"rev":1,"projectId":"project","appId":"app","repos":[],"changes":[],"chief":null,"appName":"shop"}`,
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					if r.URL.Path != "/api/mate/changes" || r.URL.Query().Get("branch") != openTaskBranch {
						_, _ = io.WriteString(w, `{"change":null}`)
						return
					}
					_, _ = io.WriteString(w, `{"change":{"number":7,"repos":[{"repo":"`+openTaskRepo+`"}],"branch":"`+openTaskBranch+`","state":"open"}}`)
				})))
			t.Cleanup(srv.Close)
			rt.HQ.Origin = srv.URL
			client := platform.NewMock().WithProject(&platform.Project{ID: "project", Name: "proj"}).
				WithServices([]platform.ServiceStack{swarmPoolService("svc-pool", "devpool", tc.status)}).
				WithServiceEnv("svc-pool", []platform.ServiceEnvVar{{Key: "API_TOKEN", Content: "test", Sensitive: true}})
			deps := ops.LeaseDeps{Client: client, ProjectID: "project", StateDir: dir,
				Swarm: func(string, string) ops.SwarmAPI { return retireSwarm{} }}
			answer, err := WhereAnswer(t.Context(), deps, rt, nil, time.Date(2026, 12, 22, 4, 0, 0, 0, time.UTC))
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range append(tc.want, "change #7") {
				if !strings.Contains(answer, want) {
					t.Errorf("where answer lacks %q:\n%s", want, answer)
				}
			}
			if strings.Contains(answer, "unverified") {
				t.Errorf("where calls a stopped pool's lease unverified:\n%s", answer)
			}
		})
	}
}

// WG-ORIGINREF — In a Mate, the pushed head of a copy whose repository HQ holds is asked of HQ itself, under the organisation the project's key names when the container does not say it, never through the copy; any other git on a copy goes through the copy.
// witness: internal/tools/lease_release.go | id.OrgID = orgID → _ = orgID
// witness: internal/tools/lease_release.go | deps.GitRelay = originRelay(rt, deps.Client, deps.StateDir) → deps.GitRelay = ops.ZcpGitRelay
func TestWhere_WGOriginRef_AsksHQForThePushedHead(t *testing.T) {
	t.Parallel()
	const head = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	dir, rt := openTaskState(t, openTaskRepo, "")
	hqGit := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/git/org/app/"+openTaskRepo+".git/info/refs" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		_, _ = io.WriteString(w, "001e# service=git-upload-pack\n0000"+
			poolPartPktLine(head+" refs/heads/"+openTaskBranch+"\x00agent=git/test\n")+"0000")
	}))
	t.Cleanup(hqGit.Close)
	rt.HQ.Origin = hqGit.URL
	rt.OrgID = ""
	client := platform.NewMock()
	client.BindOrg("org")
	deps := leaseDepsIn(ops.LeaseDeps{Client: client, StateDir: dir}, rt)
	for branch, want := range map[string]string{openTaskBranch: head, "never-pushed": ""} {
		got, err := ops.ReadPushedHead(t.Context(), deps.GitRelay, "devpool-3", branch)
		if err != nil {
			t.Fatalf("%s: %v", branch, err)
		}
		if got != want {
			t.Errorf("%s = %q, want %q", branch, got, want)
		}
	}
}

// WG-ONEREAD — One where answer reads the Mate's state in HQ once, for its lease starts and its changes alike.
// witness: internal/tools/where.go | statusHQChanges(g.rt, deps.StateDir, g.now, read, false) → statusHQChanges(g.rt, deps.StateDir, g.now, mateChangesRead(g.rt), false)
func TestWhere_WGOneRead_ReadsTheMatesStateOnce(t *testing.T) {
	t.Parallel()
	dir, rt := openTaskState(t, openTaskRepo, "", &topology.LeaseStart{Base: &topology.ChangeVersion{Number: 2, Version: 3}})
	counted := &countedHQ{hq: rt.HQ.HTTP}
	rt.HQ.HTTP = counted
	deps := ops.LeaseDeps{Client: platform.NewMock().WithProject(&platform.Project{ID: "project", Name: "proj"}), ProjectID: "project", StateDir: dir}
	if _, err := WhereAnswer(t.Context(), deps, rt, nil, time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	if got := counted.reads.Load(); got != 1 {
		t.Fatalf("where read the Mate's state %d times; want once", got)
	}
}

// WG-OWNSTAGE — A Mate whose project is its application's Stage is told so on every turn's where, from the same read of its state: the Stage's name, the branch HQ deploys onto it (main of a repository without it) and its After merge rule, and nothing of production; a Mate in a project of its own is told nothing of the kind.
// witness: internal/tools/where.go | ownStage: whereOwnStage(state), repos → repos
func TestWhere_WGOwnStage_AStageMateKnowsItIsThatStage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, stage string
		recorded    bool
		want        []string
	}{
		{name: "after each merge", stage: `,"stage":{"name":"redesign","source":"main","afterMerge":"every-push"}`,
			want: []string{`This project is the application's Stage "redesign"`, "HQ deploys main onto it after each merge."}},
		{name: "a branch after each push", stage: `,"stage":{"name":"next","source":"next","afterMerge":"every-push"}`,
			want: []string{"HQ deploys branch next (main where a repository has no next) onto it each time it moves."}},
		{name: "only on update, as HQ records it", recorded: true,
			want: []string{`Stage "review"`, "HQ deploys branch feature (main where a repository has no feature) onto it only when a person updates the Stage."}},
		{name: "a Mate of its own"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir, rt := openTaskState(t, openTaskRepo, "")
			app := `{"appName":"shop","mates":1,"production":"zerops","hasStage":true` + tc.stage + `}`
			if tc.recorded {
				app = hqtest.Change(t, "state.app.stage")
			}
			counted := &countedHQ{hq: hqtest.StateHQ(`{"rev":1,"projectId":"project","appId":"app","repos":[],"changes":[],"chief":null,`+strings.TrimPrefix(app, "{"), nil)}
			rt.HQ.HTTP = counted
			deps := ops.LeaseDeps{Client: platform.NewMock().WithProject(&platform.Project{ID: "project", Name: "proj"}), ProjectID: "project", StateDir: dir}
			answer, err := WhereAnswer(t.Context(), deps, rt, nil, time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC))
			if err != nil {
				t.Fatal(err)
			}
			if got := counted.reads.Load(); got != 1 {
				t.Fatalf("where read the Mate's state %d times; want once", got)
			}
			for _, want := range tc.want {
				if !strings.Contains(answer, want) {
					t.Errorf("where answer lacks %q:\n%s", want, answer)
				}
			}
			// Production is the application-has words' (the recorded application has none).
			if strings.Contains(answer, "roduction") {
				t.Errorf("the where's Stage line speaks of production:\n%s", answer)
			}
			if len(tc.want) == 0 && strings.Contains(answer, "application's Stage") {
				t.Errorf("a Mate of its own was told it is a Stage:\n%s", answer)
			}
		})
	}
}

// WG-WIRE — The early envelope snapshot exposes stages before lease reconciliation without changing the envelope tools return.
// witness: internal/workflow/compute_envelope.go | if cfg.preview != nil { → if cfg.preview != nil && cfg.leases == nil {
func TestWhere_WGWire_PreservesExistingEnvelope(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeLeaseRecordFile(t, dir, "devpool", "svc-pool", "c-abc", 3, "feat-x")
	meta := &workflow.ServiceMeta{Hostname: "devpool", Mode: topology.PlanModeStandard,
		BootstrappedAt: "2026-11-25", DevPool: &workflow.DevPoolRef{ServiceID: "svc-pool"},
		Stages: []topology.StageRef{{Hostname: "appstage", SetupName: "app"}}}
	if err := workflow.WriteServiceMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	pool := swarmPoolService("svc-pool", "devpool", "ACTIVE")
	stage := platform.ServiceStack{ID: "svc-stage", Name: "appstage", Status: platform.ReadServiceStatus("ACTIVE"), ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}}
	client := platform.NewMock().WithProject(&platform.Project{ID: "proj-1", Name: "proj"}).WithServices([]platform.ServiceStack{pool, stage})
	previewed, beforeReconcile := false, false
	preview := workflow.WithEnvelopePreview(func(env workflow.StateEnvelope, _ []platform.ServiceStack) {
		previewed = len(env.LeaseList()) == 1 && env.LeaseList()[0].Unverified
		for _, svc := range env.Services {
			if svc.Hostname == "devpool" && len(svc.PairStageHostnames()) != 1 {
				previewed = false
			}
		}
	})
	reader := workflow.WithLeaseReader(func(context.Context) ([]workflow.LeaseSnapshot, error) {
		beforeReconcile = previewed
		return nil, errors.New("orchestrator unavailable")
	})
	env, err := workflow.ComputeEnvelope(context.Background(), client, dir, "proj-1", runtime.Info{},
		time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC), reader, workflow.WithLeasesAlwaysRead(), preview)
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(env.WithParts(nil))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"phase":"idle","environment":"local","idleScenario":"bootstrapped","project":{"id":"proj-1","name":"proj"},"services":[{"hostname":"appstage","typeVersion":"nodejs@22","runtimeClass":"dynamic","status":"ACTIVE","bootstrapped":true,"mode":"stage","closeDeployMode":"unset","gitPushState":"unconfigured","buildIntegration":"none","setupName":"app"},{"hostname":"devpool","typeVersion":"swarm@1","runtimeClass":"pool","status":"ACTIVE","bootstrapped":true,"closeDeployMode":"unset","gitPushState":"unconfigured","buildIntegration":"none","stages":[{"hostname":"appstage","setup":"app","part":"app"}]}],"leases":[{"alias":"devpool-3","pool":"devpool","branch":"feat-x","containerHostname":"node-id-3.runtime.devpool.zerops","state":"held","unverified":true,"acquiredAt":"2026-10-23T18:00:00Z","part":"app","stage":"appstage"}],"generated":"2026-11-25T12:00:00Z"}`
	if !beforeReconcile || string(got) != want {
		t.Fatalf("preview before reconciliation = %v; envelope = %s; want %s", beforeReconcile, got, want)
	}
}

// witness: internal/tools/where.go | fresh := answered && answer.err == nil → fresh := answered || answer.err == nil
func TestWhere_WGFresh_UnansweredReadCannotOpenChange(t *testing.T) {
	t.Parallel()
	facts := workflow.WhereFacts{Copies: []workflow.WhereCopy{{Name: "pool-1", Part: "api", Branch: "feature", Lease: true, State: "held", HasHQ: true}}}
	branches := map[string]whereEvent{"pool-1": {value: "feature", head: "head"}}
	refs := map[string]whereEvent{"pool-1": {ref: &topology.BranchRef{Head: "head", Published: true}}}
	planWhereEdits(&facts, map[string]string{"pool-1": "app"}, branches, refs, nil, nil)
	if got := facts.Copies[0].Step; got == nil || got.Action != workflow.EditUnknown || got.Reason != "HQ was not read" || facts.Copies[0].HasHQ {
		t.Errorf("an unanswered absence was accepted: %+v", facts.Copies[0])
	}
}

// WG-OTHERBRANCH — A lease whose checkout holds another branch names both and the call for each way on.
// witness: internal/tools/where.go | input.Leased, input.Elsewhere = workcopy.Branch, branch.value → input.Leased = workcopy.Branch
func TestWhere_WGOtherBranch_NamesTheWaysOn(t *testing.T) {
	t.Parallel()
	for checkedOut, push := range map[string]bool{"next": true, "main": false} {
		facts := workflow.WhereFacts{Copies: []workflow.WhereCopy{{Name: "pool-4", Part: "web", Branch: "feature", Lease: true, State: "held", HasHQ: true}}}
		planWhereEdits(&facts, map[string]string{"pool-4": "app"}, map[string]whereEvent{"pool-4": {value: checkedOut, head: "head"}}, nil, nil, nil)
		words := facts.Copies[0].Step.Words()
		for _, want := range []string{strconv.Quote(checkedOut) + " checked out", "zcp git pool-4 checkout feature", "zerops_lease action=release lease=pool-4"} {
			if !strings.Contains(words, want) {
				t.Errorf("on %s: %q lacks %q", checkedOut, words, want)
			}
		}
		if strings.Contains(words, "push -u origin "+checkedOut) != push {
			t.Errorf("on %s: %q, want its push named: %t", checkedOut, words, push)
		}
	}
}

// WG-HEAD — A detached checkout and an unborn branch say which branch or commit is absent instead of saying the checkout did not answer.
// witness: internal/tools/where.go | case branch.head == "": → case false:
func TestWhere_WGHead_NamesAbsentBranchOrCommit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		branch whereEvent
		want   string
	}{
		{name: "detached", branch: whereEvent{head: "head"}, want: "checkout is not on a branch"},
		{name: "unborn", branch: whereEvent{value: "feature"}, want: "checkout has no commit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			facts := workflow.WhereFacts{Copies: []workflow.WhereCopy{{Name: "pool-1", Part: "api", Branch: "feature", Lease: true, State: "held", HasHQ: true}}}
			planWhereEdits(&facts, map[string]string{"pool-1": "app"}, map[string]whereEvent{"pool-1": tc.branch}, nil, nil, nil)
			if got := facts.Copies[0].Step; got == nil || got.Action != workflow.EditUnknown || got.Reason != tc.want {
				t.Errorf("step = %+v, want unknown: %s", got, tc.want)
			}
		})
	}
}

// witness: internal/tools/where.go | !ok || head != at.head → !ok || head == ""
// witness: internal/tools/where.go | change.OnMain() && ended != nil → change.OnMain() && change.Branch != "" && ended != nil
// witness: internal/tools/where.go | workcopy.Settled = settled || → workcopy.Settled = settled &&
// witness: internal/tools/where.go | change.Standing.Draft == nil && change.AcceptedHead == change.Head → change.Standing.Draft != nil
// witness: internal/tools/where.go | moved && step.Reason == workflow.HQUnread → false
func TestWhere_WGSettled_ACopyWhoseWorkHQTook(t *testing.T) {
	t.Parallel()
	const app = "app-1"
	head, newer := strings.Repeat("a", 40), strings.Repeat("b", 40)
	// HQ names no branch on a settled change; its inventory answer does.
	merged := hq.MateChange{Number: 7, State: hq.ChangeMerged, Repos: []hq.ChangeRepo{{Repo: "app", Head: &head, LandedHead: &head}}}
	open := func(standing string) *hq.Change {
		return &hq.Change{Number: 7, Branch: "feature", Standing: recordedStanding(t, standing), Repos: []hq.ChangeRepo{{Repo: "app", Head: &head}},
			AcceptedVersion: &hq.AcceptedVersion{Repos: []hq.AcceptedRepo{{Repo: "app", Head: head}}}}
	}
	for _, tt := range []struct {
		name, at string
		open     *hq.Change
		ended    string
		settled  bool
		want     string
	}{
		{name: "merged", at: head, ended: hq.ChangeMerged, settled: true, want: "change #7 merged"},
		{name: "closed", at: head, ended: hq.ChangeClosed, settled: true, want: "what does not fit keeps this copy"},
		{name: "newer commits after the merge", at: newer, ended: hq.ChangeMerged, want: "no change yet"},
		{name: "accepted", at: head, open: open("change.mergeable"), settled: true, want: "handed over"},
		{name: "a Draft", at: head, open: open("draft.ready"), want: "handed over"},
		{name: "ended or opened between the two reads", at: head, ended: hq.ChangeOpen, want: "the change moved while this was read, read it again"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			id := app
			ended := merged
			ended.State = tt.ended
			told := hq.MateFacts{AppID: &id, Changes: []hq.MateChange{ended}, InventoryBranches: []hq.InventoryBranch{{Repo: "app", Branch: "feature", State: tt.ended, Head: &head}}}
			switch tt.ended {
			case "":
				told.Changes, told.InventoryBranches = nil, nil
			case hq.ChangeOpen:
				told.Changes[0].Branch = "feature"
			}
			state := statePtr(told)
			facts := workflow.WhereFacts{Copies: []workflow.WhereCopy{{Name: "pool-1", Part: "api", Branch: "feature", Lease: true, State: "held", HasHQ: true, Unsaved: &topology.LeaseUnsaved{Files: []string{"!! uploads/"}, FileCount: 1, Ignored: 1}}}}
			planWhereEdits(&facts, map[string]string{"pool-1": "app"}, map[string]whereEvent{"pool-1": {value: "feature", head: tt.at}},
				map[string]whereEvent{"pool-1": {ref: &topology.BranchRef{Head: tt.at, Published: true}}}, map[string]whereEvent{"pool-1": {change: tt.open}}, func() *hq.MateState { return state })
			if got := facts.Copies[0]; got.Settled != tt.settled || !strings.Contains(workflow.RenderWhere(facts), tt.want) {
				t.Errorf("settled %v, step %+v, want %v and %q in:\n%s", got.Settled, got.Step, tt.settled, tt.want, workflow.RenderWhere(facts))
			} else if tt.ended == hq.ChangeMerged && tt.settled && (got.Step == nil || !got.Step.HandedOver()) {
				t.Errorf("step = %+v, want the merged copy's work handed over", got.Step)
			}
		})
	}
}

// witness: internal/tools/where.go | repos[other.Name] != repos[workcopy.Name] → repos[other.Name] == repos[workcopy.Name]
func TestWhere_WGGroup_UnreadOtherCopyPreventsHandover(t *testing.T) {
	t.Parallel()
	head := "head"
	facts := workflow.WhereFacts{Copies: []workflow.WhereCopy{
		{Name: "pool-1", Part: "api", Branch: "feature", Lease: true, State: "held", HasHQ: true},
		{Name: "pool-2", Part: "api", Branch: "feature", Lease: true, State: "held", HasHQ: true},
	}}
	branches := map[string]whereEvent{"pool-1": {value: "feature", head: head}, "pool-2": {err: errors.New("offline")}}
	refs := map[string]whereEvent{"pool-1": {ref: &topology.BranchRef{Head: head, Published: true}}}
	hqReads := map[string]whereEvent{"pool-1": {change: &hq.Change{Number: 7, Standing: recordedStanding(t, "draft.ready"), Repos: []hq.ChangeRepo{{Repo: "app", Head: &head}}}}}
	planWhereEdits(&facts, map[string]string{"pool-1": "app", "pool-2": "app"}, branches, refs, hqReads, nil)
	if got := facts.Copies[0].Step; got == nil || got.Action != "read" || got.Copy != "pool-2" {
		t.Errorf("readable copy falsely handed over: %+v", got)
	}
	if got := facts.Copies[1].Step; got == nil || got.Action != workflow.EditUnknown {
		t.Errorf("unread copy = %+v, want unknown", got)
	}
}

// witness: internal/tools/hq_change_step.go | Standing: standing, Next: next, RecipeClashOnly → Next: next, RecipeClashOnly
func TestWhere_WGFailureStep_FreshFailureReachesPlanner(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, checkout, want string }{
		{"failed revision", "head", `zerops_check_log repo="app" change=7 expectedHead="head"`},
		{"different revision", "other", "HQ's change head differs from the checkout"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			head := "head"
			facts := workflow.WhereFacts{Copies: []workflow.WhereCopy{{Name: "appdev", Branch: "feature", HasHQ: true}}}
			branches := map[string]whereEvent{"appdev": {value: "feature", head: tt.checkout}}
			refs := map[string]whereEvent{"appdev": {ref: &topology.BranchRef{Head: tt.checkout, Published: true}}}
			reads := map[string]whereEvent{"appdev": {change: &hq.Change{Number: 7, Standing: recordedStanding(t, "draft.failed"), Next: &hq.ChangeNext{Move: hq.NextDescribe, Who: hq.NextWho{Mate: true, Group: "mate"}}, Repos: []hq.ChangeRepo{{Repo: "app", Head: &head}}}}}
			planWhereEdits(&facts, map[string]string{"appdev": "app"}, branches, refs, reads, nil)
			if step := facts.Copies[0].Step; step == nil || !strings.Contains(step.Words(), tt.want) {
				t.Fatalf("step = %+v, want %q", step, tt.want)
			}
		})
	}
}

// witness: internal/tools/hq_change_step.go | build != nil && !buildFailedIn(*build, repo) → build != nil && buildFailedIn(*build, repo)
func TestWhere_WGFailedRepo_RepairsOnlyWhereThePreviewFailed(t *testing.T) {
	t.Parallel()
	// HQ's answer: #9 in code and web, its first Accept failed in web alone.
	var read struct {
		Change *hq.Change `json:"change"`
	}
	if err := json.Unmarshal([]byte(hqtest.Change(t, "branch.failed")), &read); err != nil || read.Change == nil {
		t.Fatalf("recorded branch read: %v", err)
	}
	// While HQ gives the failure to the Mate: once its notice ended it is its people's.
	read.Change.Next = &hq.ChangeNext{Move: hq.NextDescribe, Who: hq.NextWho{Mate: true, Group: "mate"}}
	heads := read.Change.Heads()
	facts := workflow.WhereFacts{Copies: []workflow.WhereCopy{{Name: "apidev", Branch: "both", HasHQ: true}, {Name: "webdev", Branch: "both", HasHQ: true}}}
	branches := map[string]whereEvent{"apidev": {value: "both", head: heads["code"]}, "webdev": {value: "both", head: heads["web"]}}
	refs := map[string]whereEvent{
		"apidev": {ref: &topology.BranchRef{Head: heads["code"], Published: true}},
		"webdev": {ref: &topology.BranchRef{Head: heads["web"], Published: true}},
	}
	reads := map[string]whereEvent{"apidev": {change: read.Change}, "webdev": {change: read.Change}}
	planWhereEdits(&facts, map[string]string{"apidev": "code", "webdev": "web"}, branches, refs, reads, nil)
	if step := facts.Copies[0].Step; step == nil || step.Action != workflow.EditHandedOver {
		t.Errorf("code, whose part passed: step = %+v, want handed over", step)
	}
	if step := facts.Copies[1].Step; step == nil || !strings.Contains(step.Words(), `zerops_check_log repo="web" change=9 expectedHead="`+heads["web"]+`"`) {
		t.Errorf("web, whose part failed: step = %+v, want its repair", step)
	}
}

// witness: internal/tools/where.go | workcopy.NothingToHandOver = true → workcopy.NothingToHandOver = false
func TestWhere_WGNoCopy_SelectsTheRepositorysDevHalf(t *testing.T) {
	t.Parallel()
	env := workflow.StateEnvelope{Services: []workflow.ServiceSnapshot{
		{Hostname: "appdev", Stages: []topology.StageRef{{Hostname: "appstage"}}, HQRepo: "classic"},
		{Hostname: "webpool", HQRepo: "pool", DevIsPool: true},
	}}
	changes := []workflow.HQRepoChanges{
		{Repo: "classic", Changes: []workflow.HQChangeLine{{Number: 7, Branch: "feature", Open: true}}},
		{Repo: "pool", Changes: []workflow.HQChangeLine{{Number: 8, Branch: "other", Open: true}}},
	}
	head := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for _, tc := range []struct {
		name, branch, baseRead, want string
		dirty, ready, baseReadFails  bool
	}{
		{name: "handed over", branch: "earlier", ready: true, want: "checkout feature in appdev"},
		{name: "dirty", branch: "earlier", dirty: true, ready: true, want: "occupied by earlier: ask the person"},
		{name: "draft", branch: "earlier", want: "occupied by earlier: ask the person"},
		{name: "clean main", branch: "main", baseRead: "0\n", want: "checkout feature in appdev"},
		{name: "dirty main", branch: "main", dirty: true, baseRead: "0\n", want: "occupied by main: ask the person"},
		{name: "main commit only on another remote branch", branch: "main", baseRead: "1\n", want: "occupied by main: ask the person"},
		{name: "main read failed", branch: "main", baseReadFails: true, want: "unknown: checkout appdev unpushed commits were not read"},
		{name: "main history missing", branch: "main", baseRead: "?missing\n0\n", want: "unknown: checkout appdev unpushed commits were not read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			branches := map[string]whereEvent{"appdev": {value: tc.branch, head: head, dirty: tc.dirty}}
			refs := map[string]whereEvent{"appdev": {ref: &topology.BranchRef{Head: head, Published: true}}}
			standing := "draft.working"
			if tc.ready {
				standing = "draft.ready"
			}
			reads := map[string]whereEvent{"appdev": {change: &hq.Change{Number: 6, Standing: recordedStanding(t, standing), Repos: []hq.ChangeRepo{{Repo: "classic", Head: &head}}}}}
			if tc.branch == "main" {
				ssh := &stubSSH{output: []byte(tc.baseRead)}
				if tc.baseReadFails {
					ssh.err = errors.New("checkout did not answer")
				}
				g := newWhereGatherer(ops.LeaseDeps{Client: platform.NewMock(), ProjectID: "proj-1", SSH: ssh}, runtime.Info{MateEnabled: true}, nil, time.Time{})
				g.pending = 1
				g.process(context.Background(), whereEvent{kind: "branch", host: "appdev", root: "/var/www", repo: "classic", value: tc.branch, head: head, dirty: tc.dirty})
				g.receive(context.Background())
				branches, refs = g.branches, g.refs
			}
			answer := workflow.RenderWhere(whereFacts(env, nil, branches, nil, nil, changes, runtime.Info{MateEnabled: true}, nil, time.Time{}, refs, reads, nil))
			for _, want := range []string{"change #7 feature: no working copy; step: " + tc.want, "change #8 other: no working copy; step: acquire"} {
				if !strings.Contains(answer, want) {
					t.Errorf("where = %q; missing %q", answer, want)
				}
			}
		})
	}
}

// witness: internal/tools/where.go | workingCopy.WorkUnread != "" && service.HQRepo != "" → workingCopy.WorkUnread == "" && service.HQRepo != ""
func TestWhere_WGNoCopyRead_UnreadClassicBranchIsUnknown(t *testing.T) {
	t.Parallel()
	env := workflow.StateEnvelope{Services: []workflow.ServiceSnapshot{{Hostname: "appdev", Stages: []topology.StageRef{{Hostname: "appstage"}}, HQRepo: "app"}}}
	changes := []workflow.HQRepoChanges{{Repo: "app", Changes: []workflow.HQChangeLine{{Number: 7, Branch: "feature", Open: true}}}}
	answer := workflow.RenderWhere(whereFacts(env, nil, map[string]whereEvent{"appdev": {err: errors.New("unreachable")}}, nil, nil, changes, runtime.Info{MateEnabled: true}, nil, time.Time{}, nil, nil, nil))
	want := "change #7 feature: working copy not read (checkout appdev branch was not read); step: unknown: checkout appdev branch was not read"
	if !strings.Contains(answer, want) || strings.Contains(answer, "no working copy; step: checkout") {
		t.Fatalf("where = %q; want %q", answer, want)
	}
}

// witness: internal/tools/hq_change_target.go | changeBranchOf(workcopy.branch) → changeBranchOf(workcopy.name)
func TestOpenChange_WGOpenBranch_UsesClassicCheckout(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, branch string
		wantErr      bool
	}{
		{"feature", "feature", false},
		{"main", "main", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeWiredPair(t, dir, "appdev", "app")
			ssh := &stubSSH{output: []byte("checkout-head:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\ncheckout-branch:" + tc.branch + "\ncheckout-clean\n")}
			target, workcopy, err := resolveOpenChangeTarget(context.Background(), ssh, dir, changeAsk{Service: "appdev", Verb: changeVerbOpen})
			if tc.wantErr {
				if err == nil {
					t.Fatal("open from main was accepted")
				}
				return
			}
			if err != nil || target.Branch != tc.branch || workcopy == nil || workcopy.branch != tc.branch || workcopy.name != "appdev" {
				t.Fatalf("target = %+v, copy = %+v, error = %v", target, workcopy, err)
			}
		})
	}
}

// witness: internal/tools/hq_change_description.go | !workcopy.lease && target.Branch != "" && branch != target.Branch → !workcopy.lease && target.Branch != "" && branch == target.Branch
func TestDescription_WGNeedCopy_NamesLeaseOrClassicNextStep(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, service, branch, status, baseRead, want string
		pair                                          *workflow.ServiceMeta
		baseReadFails                                 bool
	}{
		{name: "pool without lease", service: "apppool", branch: "other", status: "clean", want: `zerops_lease action=acquire branch="feature" pool="apppool"`, pair: &workflow.ServiceMeta{Hostname: "apppool", DevPool: &workflow.DevPoolRef{}}},
		{name: "classic dirty on another branch", service: "appdev", branch: "other", status: "dirty", want: "occupied by other: ask the person", pair: &workflow.ServiceMeta{Hostname: "appdev"}},
		{name: "classic clean without handover read", service: "appdev", branch: "other", status: "clean", want: `zcp could not tell whether appdev may switch to "feature": run zcp where`, pair: &workflow.ServiceMeta{Hostname: "appdev"}},
		{name: "clean main", service: "appdev", branch: "main", status: "clean", baseRead: "0\n", want: "checkout feature in appdev", pair: &workflow.ServiceMeta{Hostname: "appdev"}},
		{name: "dirty main", service: "appdev", branch: "main", status: "dirty", want: "occupied by main: ask the person", pair: &workflow.ServiceMeta{Hostname: "appdev"}},
		{name: "unpushed main", service: "appdev", branch: "main", status: "clean", baseRead: "2\n", want: "occupied by main: ask the person", pair: &workflow.ServiceMeta{Hostname: "appdev"}},
		{name: "main read failed", service: "appdev", branch: "main", status: "clean", baseReadFails: true, want: `zcp could not tell whether appdev may switch to "feature": run zcp where`, pair: &workflow.ServiceMeta{Hostname: "appdev"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			ssh := &stubSSHWithCommands{statusOutput: []byte("checkout-head:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\ncheckout-branch:" + tc.branch + "\ncheckout-" + tc.status + "\n"), pushOutput: []byte(tc.baseRead)}
			if tc.baseReadFails {
				ssh.pushErr = errors.New("checkout did not answer")
			}
			neverPushed := func(context.Context, string, ...string) ([]byte, error) { return nil, nil }
			_, err := readDescriptionCopy(context.Background(), ops.LeaseDeps{SSH: ssh, StateDir: dir, GitRelay: neverPushed},
				changeTarget{AppID: "app", Repo: "app", Branch: "feature", Pair: tc.pair}, tc.service, true)
			var refusal *platform.PlatformError
			if !errors.As(err, &refusal) || refusal.Code != platform.ErrPrerequisiteMissing || !strings.Contains(refusal.Suggestion, tc.want) {
				t.Fatalf("refusal = %v; want next step %q", err, tc.want)
			}
		})
	}
}

// witness: internal/tools/hq_change_description.go | workcopy.head, workcopy.branch, workcopy.checkout = pushed, target.Branch, cmp.Or(branch, "HEAD") → workcopy.branch, workcopy.checkout = target.Branch, cmp.Or(branch, "HEAD")
func TestDescription_WGPushedHead_DescribesTheBranchWhereItIsNotCheckedOut(t *testing.T) {
	t.Parallel()
	const checkoutHead = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const pushed = "cccccccccccccccccccccccccccccccccccccccc"
	for _, status := range []string{"clean", "dirty"} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			ssh := &stubSSHWithCommands{statusOutput: []byte("checkout-head:" + checkoutHead + "\ncheckout-branch:newer-draft\ncheckout-" + status + "\n")}
			relay := func(_ context.Context, alias string, args ...string) ([]byte, error) {
				if alias != "appdev" || strings.Join(args, " ") != "ls-remote origin refs/heads/older-draft" {
					return nil, fmt.Errorf("unexpected relay %s %v", alias, args)
				}
				return []byte(pushed + "\trefs/heads/older-draft\n"), nil
			}
			deps := ops.LeaseDeps{SSH: ssh, StateDir: t.TempDir(), GitRelay: relay}
			target := changeTarget{AppID: "app", Repo: "app", Branch: "older-draft", Pair: &workflow.ServiceMeta{Hostname: "appdev"}}

			workcopy, err := readDescriptionCopy(context.Background(), deps, target, "appdev", true)

			if err != nil || workcopy.head != pushed || workcopy.branch != "older-draft" || workcopy.checkout != "newer-draft" || workcopy.dirty {
				t.Fatalf("copy = %+v, %v; want older-draft at its pushed head, the checkout's newer-draft and its work left out", workcopy, err)
			}
			answer := `{"change":{"number":7,"repos":[{"repo":"app","head":"` + pushed + `"}],"branch":"older-draft","state":"open","standing":{"draft":{"kind":"working"}}}}`
			doer := checkLogDoer(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(answer))}, nil
			})
			hqc, err := hq.Open(doer, hq.Identity{Origin: "https://hq.example", ProjectID: "p1", Key: "unit-key"})
			if err != nil {
				t.Fatal(err)
			}
			step, _, _ := readHandoverStep(context.Background(), deps, hqc, target, workcopy, nil)
			if step.Head != pushed || step.Number != 7 || !strings.HasPrefix(step.In, "where it is checked out in its dev service appdev") {
				t.Fatalf("handover step = %+v; want draft #7 at its pushed head, decided by no checkout", step)
			}
		})
	}
}

// witness: internal/tools/hq_change_description.go | step.Head == head && step.Number == number → step.Head != head && step.Number == number
func TestDescribed_WGDescribedHead_OnlySameCommitHandedOver(t *testing.T) {
	t.Parallel()
	head := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	other := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for _, tc := range []struct {
		name        string
		step        workflow.EditStep
		wantTurnEnd bool
	}{
		{"same change and head", workflow.EditStep{Action: workflow.EditHandedOver, Head: head, Number: 7}, true},
		{"other head", workflow.EditStep{Action: workflow.EditHandedOver, Head: other, Number: 7}, false},
		{"other change", workflow.EditStep{Action: workflow.EditHandedOver, Head: head, Number: 8}, false},
		{"other copy dirty", workflow.EditStep{Action: "commit", Copy: "pool-2"}, false},
		{"unknown", workflow.EditStep{Action: workflow.EditUnknown, Reason: "HQ was not read"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			current := &hq.Change{Number: 7, Standing: recordedStanding(t, "draft.ready"), Repos: []hq.ChangeRepo{{Repo: "code", Head: &head}}}
			answer := changeDescriptionResult{PullRequest: 7}
			answer.handover("code", head, tc.step, current, nil, nil, func() []topology.DevServerState { return nil })
			if got := strings.Contains(answer.Message, "End your turn"); got != tc.wantTurnEnd {
				t.Fatalf("handover = %q, want end of turn: %v", answer.Message, tc.wantTurnEnd)
			}
			if tc.step.Copy != "" && !strings.Contains(answer.Message, tc.step.Copy) {
				t.Fatalf("answer omitted the copy holding work: %s", answer.Message)
			}
			t.Log(answer.Message)
		})
	}
}

// witness: internal/tools/hq_change_description.go | c.Description = &words → if !existed { c.Description = &words }
func TestDescription_WGKeptHead_ExplicitDescribeBindsWordsToNewHead(t *testing.T) {
	t.Parallel()
	const words = "The same reviewed description."
	const newHead = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for _, tc := range []struct {
		name, previousHead string
	}{
		{"previous commit", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		{"empty previous head", ""},
		{"same commit", newHead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			ref := changeRef{AppID: "app", Repo: "repo", Number: 7}
			pick := changePick{Branch: "feature"}
			if err := keepChangeDescription(dir, ref, pick, workflow.ChangeDescription{Text: words, Heads: map[string]string{"repo": tc.previousHead}}); err != nil {
				t.Fatal(err)
			}
			before, found, err := workflow.ReadHQChange(dir, ref.AppID, ref.Number)
			if err != nil || !found || before.Description == nil || before.Description.Text != words || before.Description.Heads["repo"] != tc.previousHead {
				t.Fatalf("before new call: %+v, found %v, err %v", before.Description, found, err)
			}
			if err := keepChangeDescription(dir, ref, pick, workflow.ChangeDescription{Text: words, Heads: map[string]string{"repo": newHead}}); err != nil {
				t.Fatal(err)
			}
			after, found, err := workflow.ReadHQChange(dir, ref.AppID, ref.Number)
			if err != nil || !found || after.Description == nil || after.Description.Text != words || after.Description.Heads["repo"] != newHead {
				t.Fatalf("after new call: %+v, found %v, err %v; want words at %s", after.Description, found, err, newHead)
			}
			edit := descriptionEdit(words, "title", &handoverAsk{Heads: map[string]string{ref.Repo: newHead}, Handover: true})
			if edit.Body == nil || *edit.Body != words || edit.ExpectedHeads[ref.Repo] != newHead {
				t.Fatalf("description edit = %+v, want same words at %s", edit, newHead)
			}
		})
	}
}

// witness: internal/tools/hq_change_description.go | readStep().Words() → readStep().Action
func TestDescription_WGMovedStep_RefusalKeepsWordsAndNamesStep(t *testing.T) {
	t.Parallel()
	const head = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for _, tc := range []struct {
		name string
		step workflow.EditStep
		want []string
	}{
		{"ahead", workflow.EditStep{Action: "push", Copy: "pool-1"}, []string{"push", "pool-1"}},
		{"behind", workflow.EditStep{Action: "pull", Copy: "pool-1"}, []string{"pull", "pool-1"}},
		{"other copy", workflow.EditStep{Action: "commit", Copy: "pool-2"}, []string{"commit", "pool-2"}},
		{"unread", workflow.EditStep{Action: workflow.EditUnknown, Reason: "HQ was not read"}, []string{"unknown", "HQ was not read"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			result := descriptionWriteFailure("", changeRef{Number: 7}, changeDescriptionResult{Kept: true}, "draft #7", workflow.ChangeDescription{Text: "words"}, head, "",
				&hq.RefusedError{Status: 409, Code: "conflict", Reason: "head_moved"}, nil, func() workflow.EditStep { return tc.step }, false, false, nil)
			var got changeDescriptionResult
			if err := json.Unmarshal([]byte(resultText(t, result)), &got); err != nil {
				t.Fatal(err)
			}
			if !got.Kept || !strings.Contains(got.Message, head) {
				t.Fatalf("refusal reply = %+v, want words kept at %s", got, head)
			}
			for _, want := range tc.want {
				if !strings.Contains(got.Message, want) {
					t.Fatalf("refusal reply = %+v, want %q", got, want)
				}
			}
		})
	}
}

// witness: internal/tools/hq_change_description.go | || !maps.Equal(c.Description.Heads, words.Heads) →
func TestDescription_WGAckHead_OldAcknowledgementKeepsNewWords(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, keptHead, ackHead string
		wantKept                bool
	}{
		{"same head", "head-a", "head-a", false},
		{"new head", "head-b", "head-a", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			ref := changeRef{AppID: "app", Repo: "repo", Number: 7}
			at := func(head string) workflow.ChangeDescription {
				return workflow.ChangeDescription{Text: "words", Heads: map[string]string{"repo": head}}
			}
			if err := keepChangeDescription(dir, ref, changePick{Branch: "feature"}, at(tc.keptHead)); err != nil {
				t.Fatal(err)
			}
			forgetChangeDescription(dir, ref, at(tc.ackHead))
			change, found, err := workflow.ReadHQChange(dir, "app", 7)
			if err != nil || !found || (change.Description != nil) != tc.wantKept {
				t.Fatalf("stored description = %+v, found %v, err %v; want kept %v", change.Description, found, err, tc.wantKept)
			}
			if tc.wantKept && change.Description.Heads["repo"] != tc.keptHead {
				t.Fatalf("stored heads = %v, want %q", change.Description.Heads, tc.keptHead)
			}
		})
	}
}

// witness: internal/tools/hq_change_description.go | len(candidates) > 1 → len(candidates) > 2
func TestDescription_WGDescribeCopy_OnlyOneAddressedCheckout(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		candidates []descriptionCopy
		want       string
		wantError  bool
	}{
		{name: "none"},
		{name: "one", candidates: []descriptionCopy{{name: "pool-1"}}, want: "pool-1"},
		{name: "several", candidates: []descriptionCopy{{name: "pool-1"}, {name: "pool-2"}}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := uniqueDescriptionCopy(tc.candidates)
			if got.name != tc.want || (err != nil) != tc.wantError {
				t.Fatalf("copy = %q, error = %v; want %q, error %v", got.name, err, tc.want, tc.wantError)
			}
		})
	}
}

// witness: internal/tools/hq_change_open.go | Landed string `json:"landed,omitempty"` → Landed string `json:"-"`
func TestOpenChange_WGOpenReply_KeepsOpenAndDescription(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, description string
		created, failed   bool
	}{
		{"created and described", `{"described":true,"message":"handed over"}`, true, false},
		{"existing and kept", `{"described":false,"kept":true}`, false, false},
		{"description refused", `{"code":"API_ERROR","error":"description refused"}`, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opened := changeOpenResult{Created: tc.created, Landed: "Change #2 merged.", Message: "HQ's open answer was lost."}
			described := textResult(tc.description)
			described.IsError = tc.failed
			answer := openDescriptionResult(opened, described)
			var got struct {
				Created     bool            `json:"created"`
				Landed      string          `json:"landed"`
				Message     string          `json:"message"`
				Description json.RawMessage `json:"description"`
				Code        string          `json:"code"`
				Error       string          `json:"error"`
			}
			if err := json.Unmarshal([]byte(resultText(t, answer)), &got); err != nil {
				t.Fatal(err)
			}
			if tc.failed != (got.Code == "API_ERROR" && got.Error == "description refused") {
				t.Errorf("code %q, error %q on a failed %v", got.Code, got.Error, tc.failed)
			}
			if got.Created != tc.created || got.Landed != opened.Landed || got.Message != opened.Message || string(got.Description) != tc.description || answer.IsError != tc.failed {
				t.Fatalf("open and description = %+v, isError %v; want open %+v, description %s, isError %v", got, answer.IsError, opened, tc.description, tc.failed)
			}
		})
	}
}

// witness: internal/tools/hq_change_open.go | if describing { → if !describing {
func TestOpenChange_WGOpenStep_AsksOnlyForMissingDescription(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                      string
		created, describing, want bool
	}{
		{"new with description", true, true, false},
		{"new without description", true, false, true},
		{"existing with description", false, true, false},
		{"existing without description", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opened := hq.OpenedChange{Created: tc.created, Change: hq.Change{Number: 7, Branch: "feature"}}
			words := openChangeWords(changeTarget{Repo: "app", Branch: "feature"}, nil, nil, repoRoute{}, "", nil, opened, hq.HeardMateRead(hq.MateFacts{}), tc.describing)
			if got := strings.Contains(words, `action="describe-change"`); got != tc.want {
				t.Fatalf("open reply asks for a description = %v; want %v: %s", got, tc.want, words)
			}
		})
	}
}

// witness: internal/tools/where.go | StandupSince: whereStandupSince(rt, mate.StatusFilePath()), Chief: rt.Chief} → StandupSince: whereStandupSince(rt, mate.StatusFilePath())}
func TestWhereFacts_WGChief_AChiefProjectSaysNoBootstrap(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		rt        runtime.Info
		bootstrap bool
	}{
		{"a Chief", runtime.Info{Chief: true}, false},
		{"a Mate", runtime.Info{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			answer := workflow.RenderWhere(whereFacts(workflow.StateEnvelope{}, nil, nil, nil, nil, nil, tc.rt, nil, time.Time{}, nil, nil, nil))
			if got := strings.Contains(answer, workflow.WhereNoPart); got != tc.bootstrap {
				t.Errorf("bootstrap line said = %v, want %v:\n%s", got, tc.bootstrap, answer)
			}
		})
	}
}

// witness: internal/tools/where.go | ops.KeptSaves(g.deps.StateDir, g.now, 1); kept != "" → ops.KeptSaves(g.deps.StateDir, g.now, 1); false
func TestWhere_WGKept_NamesTheFilesSavedFromReturnedCopies(t *testing.T) {
	t.Parallel()
	dir, rt := openTaskState(t, openTaskRepo, "", nil)
	now := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	folder := filepath.Join(dir, "kept", fmt.Sprintf("save-%d-scope-first-1", now.Add(-time.Hour).UnixNano()))
	if err := os.MkdirAll(filepath.Join(folder, "checkout"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "checkout", "upload"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	deps := ops.LeaseDeps{Client: platform.NewMock().WithProject(&platform.Project{ID: "project", Name: "proj"}), ProjectID: "project", StateDir: dir}
	got, err := WhereAnswer(t.Context(), deps, rt, nil, now)
	if err != nil || !strings.Contains(got, folder+" (checkout/upload) until ") {
		t.Fatalf("where = %q, %v", got, err)
	}
}
