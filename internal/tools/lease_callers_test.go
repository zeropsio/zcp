package tools

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/devservertest"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/testhttp"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// callersPart is one part of the callers rig's application: its repository,
// its pool's container number and its stage.
type callersPart struct {
	repo   string
	number int
}

// The callers rig's application app-1: the api and its worker in repository
// api, the web app in appdev, the docs in docs; each part's pool is
// <part>pool, its stage <part>stage.
var callersParts = map[string]callersPart{
	"api": {repo: "api", number: 1}, "worker": {repo: "api", number: 2},
	"web": {repo: "appdev", number: 7}, "docs": {repo: "docs", number: 4},
}

const (
	callersApp    = "app-1"
	callersBranch = "feature"
	callersHanded = "1111111111111111111111111111111111111111" // the commit a handover hands over
	// The api's checkout in the agent's lease: no part's values point at
	// another yet.
	callersAPIYaml = `zerops:
  - setup: apipool
    run:
      envVariables:
        GREETING: hello
  - setup: workerpool
    run:
      envVariables:
        QUEUE: jobs
`
	// The web app's main: its pool reaches the api, so it calls it.
	callersWebYaml = `zerops:
  - setup: webpool
    run:
      envVariables:
        API_URL: http://apistage:3000/v1
`
	callersDocsYaml = `zerops:
  - setup: docspool
    run:
      envVariables:
        TITLE: Docs
`
)

// callersAPIStated is a handover stating the api alone, the part the
// agent's lease runs.
var callersAPIStated = []hq.PartRef{{Repo: "api", Part: "apistage"}}

// callersRig runs the callers pass over real lease operations against a
// fake orchestrator per pool and a container per alias; the agent holds
// apipool-1 on branch feature.
type callersRig struct {
	c       *draftCallers
	deps    ops.LeaseDeps
	orchs   map[string]*poolOrchestrator
	ssh     *callersSSH
	mains   map[string]string        // repository → its main's zerops.yaml
	heads   map[string]string        // repository → its zerops.yaml at callersHanded
	refused map[string]bool          // pools whose orchestrator is full
	held    map[string]chan struct{} // pools whose acquire answers once closed, or after 5 s
	mu      sync.Mutex
}

// callersSSH is rewireToolSSH that keeps, per host, every command sent.
type callersSSH struct {
	*rewireToolSSH
	mu   sync.Mutex
	sent map[string][]string
	at   map[string]string // host → the commit its checkout stands at
}

func (s *callersSSH) ExecSSH(ctx context.Context, host, command string) ([]byte, error) {
	s.mu.Lock()
	s.sent[host] = append(s.sent[host], command)
	at := s.at[host]
	s.mu.Unlock()
	if at != "" && strings.Contains(command, "checkout-head:") {
		return draftCheckout{head: at}.checkout(command)
	}
	return s.rewireToolSSH.ExecSSH(ctx, host, command)
}

func (s *callersSSH) ExecSSHStdin(ctx context.Context, host, command string, _ []byte) ([]byte, error) {
	return s.ExecSSH(ctx, host, command)
}

// newCallersRig is the rig with every part's stage running but those of unborn.
func newCallersRig(t *testing.T, unborn ...string) *callersRig {
	t.Helper()
	stateDir := t.TempDir()
	r := &callersRig{heads: map[string]string{}, orchs: map[string]*poolOrchestrator{}, refused: map[string]bool{}, held: map[string]chan struct{}{},
		mains: map[string]string{"appdev": callersWebYaml, "docs": callersDocsYaml}}
	containers := map[string]*devservertest.Container{}
	services := make([]platform.ServiceStack, 0, len(callersParts))
	urls := map[string]string{}
	mock := platform.NewMock().WithProject(&platform.Project{ID: "proj-1", Name: "proj", SubdomainHost: "abc1.prg1.zerops.app"})
	for _, part := range slices.Sorted(maps.Keys(callersParts)) {
		p, pool, stage := callersParts[part], part+"pool", part+"stage"
		meta := &workflow.ServiceMeta{Hostname: pool, RemoteURL: "https://hq.example/git/org-1/" + callersApp + "/" + p.repo,
			DevPool: &workflow.DevPoolRef{ServiceID: "svc-" + pool}, HQ: &workflow.HQRepoRef{AppID: callersApp, Repo: p.repo},
			Stages: []topology.StageRef{{Hostname: stage, SetupName: stage}}}
		if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
			t.Fatal(err)
		}
		o := &poolOrchestrator{pool: pool, token: pool + "-orchestrator-fixture", number: p.number}
		r.orchs[pool] = o
		hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			r.mu.Lock()
			full, held := r.refused[pool], r.held[pool]
			r.mu.Unlock()
			if held != nil && req.URL.Path == "/container/acquire" {
				select {
				case <-held:
				case <-time.After(5 * time.Second):
				}
			}
			if full && req.URL.Path == "/container/acquire" {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":{"code":"containerAction","message":"every container is reserved","meta":[{"metadata":{"reason":["all-reserved"],"retryable":["true"]}}]}}`))
				return
			}
			o.ServeHTTP(w, req)
		}))
		t.Cleanup(hs.Close)
		urls["http://orch."+pool+".zerops"] = hs.URL
		services = append(services,
			platform.ServiceStack{ID: "svc-" + pool, Name: pool, Status: platform.ReadServiceStatus("ACTIVE"),
				ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "swarm@1", ServiceStackTypeCategoryName: "USER"}})
		if !slices.Contains(unborn, part) {
			services = append(services, platform.ServiceStack{ID: "svc-" + stage, Name: stage, Status: platform.ReadServiceStatus("ACTIVE"),
				Ports:                []platform.Port{{Port: 3000, Protocol: "tcp", HTTPSupport: true}},
				ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22", ServiceStackTypeCategoryName: "USER"}})
		}
		mock = mock.WithServiceEnv("svc-"+pool, []platform.ServiceEnvVar{{Key: "API_TOKEN", Content: o.token, Sensitive: true}})
		c := devservertest.NewSupervised(`{"version":1,"servers":[{"name":"` + part + `","port":3000,"command":"run ` + part + `"}]}`)
		c.YAML = map[string]string{"api": callersAPIYaml, "appdev": callersWebYaml, "docs": callersDocsYaml}[p.repo]
		containers[fmt.Sprintf("%s-%d", pool, p.number)] = c
	}
	mock = mock.WithServices(services).WithAppVersionUserData("av", []platform.ServiceEnvVar{
		{Key: "GREETING", Content: "hello"}, {Key: "QUEUE", Content: "jobs"}, {Key: "TITLE", Content: "Docs"}, {Key: "API_URL", Content: "http://apistage:3000/v1"}})
	r.ssh = &callersSSH{rewireToolSSH: &rewireToolSSH{containers: containers}, sent: map[string][]string{}, at: map[string]string{}}
	factory := func(baseURL, token string) ops.SwarmAPI {
		return platform.NewSwarmClient(urls[baseURL], token, testhttp.Own(t))
	}
	r.deps = leaseDeps(mock, "proj-1", stateDir, factory, nil, r.ssh)
	r.deps.HQAddress = func() string { return "https://hq.example" }
	var background sync.WaitGroup
	r.deps.Warm.Go = background.Go
	t.Cleanup(background.Wait)
	// The agent's lease of the api on the branch.
	if _, err := ops.LeaseAcquireGroupChange(t.Context(), r.deps, []string{"apipool"}, "", callersBranch); err != nil {
		t.Fatalf("the agent's acquire: %v", err)
	}
	r.c = &draftCallers{lease: r.deps,
		read: func() hq.MateRead {
			names := []string{"api", "appdev", "docs"}
			repos := make([]hq.MateRepo, 0, len(names))
			for _, repo := range names {
				head := "main-of-" + repo
				repos = append(repos, hq.MateRepo{Name: repo, MainHead: &head})
			}
			app := callersApp
			return hq.HeardMateRead(hq.MateFacts{ProjectID: "proj-1", AppID: &app, Repos: repos})
		},
		values: func(app string, metas []*workflow.ServiceMeta) *previewValues {
			v := newPreviewValues(devGitDeps{client: mock, rt: runtime.Info{ProjectID: "proj-1"}}, app, metas)
			r.mu.Lock()
			defer r.mu.Unlock()
			for repo, body := range r.mains {
				v.yaml[hq.BuildRepo{Repo: repo, Main: "main-of-" + repo}] = body
			}
			for repo, body := range r.heads {
				v.yaml[hq.BuildRepo{Repo: repo, Main: callersHanded}] = body
			}
			return v
		},
	}
	return r
}

// leases are zcp's records of the branch: alias → whether it is a caller's.
func (r *callersRig) leases(t *testing.T) map[string]bool {
	t.Helper()
	all, err := ops.LeaseBranches(r.deps.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, lease := range all {
		if lease.Branch == callersBranch {
			out[lease.Alias] = lease.Caller
		}
	}
	return out
}

// witness: internal/tools/lease_callers.go | lines = append(lines, c.pass(ctx, lease.HQ.AppID, lease.Branch, nil)...) → lines = append(lines, c.pass(ctx, lease.HQ.AppID, "other", nil)...)
// witness: internal/tools/lease_callers.go | (!changed && !held[pool]) → (!changed && true)
// witness: internal/tools/lease_callers.go | ops.RecordDraftCalls(c.lease.StateDir, app, branch, calls) → ops.RecordDraftCalls(c.lease.StateDir, app, branch, nil)
func TestLeaseCallers_DC1_AnAcquireLeasesEachCallerTheGroupLacks(t *testing.T) {
	t.Parallel()
	r := newCallersRig(t)
	agent := ops.LeaseView{Alias: "apipool-1", Pool: "apipool", Branch: callersBranch, HQ: &hq.RepoRef{AppID: callersApp, Repo: "api"}}

	lines := acquiredCallers(t.Context(), r.c, serverWork{}, []ops.LeaseView{agent})
	if want := map[string]bool{"apipool-1": false, "webpool-7": true}; !maps.Equal(r.leases(t), want) {
		t.Fatalf("leases of %s = %v, lines %q; want the web app, which calls the api, leased as a caller and nothing for the docs", callersBranch, r.leases(t), lines)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "webpool-7") || !strings.Contains(lines[0], "webstage calls this Draft") {
		t.Errorf("lines = %q, want one naming the caller's copy", lines)
	}
	// The caller's copy keeps the call its runs are ordered by.
	if web, _, err := ops.LeaseTarget(r.deps.StateDir, "webpool-7"); err != nil || !slices.Equal(web.Calls, []string{"apistage"}) {
		t.Errorf("the caller's copy calls %q (%v), want the api", web.Calls, err)
	}
	// A second pass finds the caller held and leases nothing more.
	if again := r.c.pass(t.Context(), callersApp, callersBranch, nil); len(again) != 0 {
		t.Errorf("a pass over a whole Draft said %q", again)
	}
}

// witness: internal/tools/lease_callers.go | if part, ok := partOf[lease.Pool]; ok && handover == nil { → if part, ok := partOf[lease.Pool]; ok {
// witness: internal/tools/lease_callers.go | (changed && !agents[pool]) → (changed && false)
// witness: internal/tools/lease_callers.go | stated, heads = handover.Parts, handover.Heads → stated, heads = nil, handover.Heads
// witness: internal/tools/lease_callers.go | acquire, role = ops.LeaseAcquireChanged, "changes in" → acquire, role = ops.LeaseAcquireCaller, "changes in"
func TestLeaseCallers_DCChanged_AHandoverLeasesEachChangedPartForTheAgent(t *testing.T) {
	t.Parallel()
	r := newCallersRig(t)

	// Stating the api alone, the worker beside it in the repository is no
	// part of the Draft: it stays at its main's preview.
	r.c.pass(t.Context(), callersApp, callersBranch, &handoverAsk{Handover: true, Parts: callersAPIStated})
	if want := map[string]bool{"apipool-1": false, "webpool-7": true}; !maps.Equal(r.leases(t), want) {
		t.Fatalf("leases after a handover stating the api = %v, want the api's copy and its caller's, no worker", r.leases(t))
	}

	// Stating none, the Preview builds every part of the api's repository,
	// so the Draft runs the worker too, as the agent's copy.
	lines := r.c.pass(t.Context(), callersApp, callersBranch, &handoverAsk{Handover: true})
	if want := map[string]bool{"apipool-1": false, "webpool-7": true, "workerpool-2": false}; !maps.Equal(r.leases(t), want) {
		t.Fatalf("leases after a handover stating none = %v, lines %q; want the worker leased as the agent's copy", r.leases(t), lines)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "workerstage changes in this Draft") || !strings.Contains(lines[0], "workerpool-2") {
		t.Errorf("lines = %q, want one naming the worker's new copy", lines)
	}

	// A push's pass after the handover reads the worker's copy as the
	// agent's: it keeps it and leases nothing more.
	if again := r.c.pass(t.Context(), callersApp, callersBranch, nil); len(again) != 0 {
		t.Errorf("the pass after the handover said %q, want nothing leased or released", again)
	}
	if want := map[string]bool{"apipool-1": false, "webpool-7": true, "workerpool-2": false}; !maps.Equal(r.leases(t), want) {
		t.Errorf("leases after a push = %v, want the worker's copy kept", r.leases(t))
	}
}

// witness: internal/tools/lease_callers.go | Stated: stated, Added: added} → Stated: stated, Added: added[:0]}
// witness: internal/tools/lease_callers.go | || !setupChanged(ran, main, part.Setup, values.poolSetups[part.Part]) { → || main == nil {
// witness: internal/tools/lease_callers.go | if _, err := ops.FindService(services, part.Part); err == nil || → if _, err := ops.FindService(services, part.Part); false && err == nil ||
func TestLeaseCallers_DCAdded_AHandoverRunsThePartItsDraftAdds(t *testing.T) {
	t.Parallel()
	added := callersAPIYaml + "  - setup: workerstage\n    run:\n      base: nodejs@22\n"
	for name, tc := range map[string]struct {
		unborn     []string
		main, runs string
		joins      bool
	}{
		"added by the Draft":      {[]string{"worker"}, callersAPIYaml, added, true},
		"another Draft's":         {[]string{"worker"}, callersAPIYaml, callersAPIYaml, false},
		"on main, not yet born":   {[]string{"worker"}, added, added, false},
		"changed, its stage runs": {nil, callersAPIYaml, added, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newCallersRig(t, tc.unborn...)
			r.mains["api"] = tc.main
			r.ssh.containers["apipool-1"].YAML = tc.runs
			lines := r.c.pass(t.Context(), callersApp, callersBranch, &handoverAsk{Handover: true, Parts: []hq.PartRef{}})
			caller, joined := r.leases(t)["workerpool-2"]
			if joined != tc.joins || caller {
				t.Errorf("leases = %v, lines %q; want the worker among the agent's copies: %t", r.leases(t), lines, tc.joins)
			}
		})
	}
}

// witness: internal/tools/lease_callers.go | case heads[repo] != "": → case heads[repo] != "" && len(checkouts[repo]) == 0:
func TestLeaseCallers_DCHanded_AHandoverReadsTheCommitItHandsOver(t *testing.T) {
	t.Parallel()
	added := callersAPIYaml + "  - setup: workerstage\n    run:\n      base: nodejs@22\n"
	for name, tc := range map[string]struct{ at, runs, handed string }{
		"the lease stands behind":      {hqtest.PreviewHead, callersAPIYaml, added},
		"its file is not the commit's": {callersHanded, callersAPIYaml, added},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newCallersRig(t, "worker")
			r.mains["api"], r.heads["api"] = callersAPIYaml, tc.handed
			r.ssh.containers["apipool-1"].YAML, r.ssh.at["apipool-1"] = tc.runs, tc.at
			ask := &handoverAsk{Handover: true, Heads: map[string]string{"api": callersHanded}, Parts: []hq.PartRef{}}
			lines := r.c.passWithin(t.Context(), time.Minute, callersApp, callersBranch, ask)
			if caller, joined := r.leases(t)["workerpool-2"]; !joined || caller {
				t.Errorf("leases = %v, lines %q; want the worker the handed-over commit adds among the agent's copies", r.leases(t), lines)
			}
		})
	}
}

// witness: internal/tools/lease_callers.go | unread = append(unread, unreadPart{part: part, err: err, adds: true}) → return nil, []unreadPart{}, err
// witness: internal/tools/lease_callers.go | if part.adds { → if false {
func TestLeaseCallers_DCAddUnread_APartWhoseFilesAreNotReadLeavesTheOtherCopies(t *testing.T) {
	t.Parallel()
	r := newCallersRig(t, "worker")
	// HQ holds no main of the api's repository, so nothing says whether the
	// Draft adds the worker.
	r.c.read = func() hq.MateRead {
		app, web, docs := callersApp, "main-of-appdev", "main-of-docs"
		return hq.HeardMateRead(hq.MateFacts{ProjectID: "proj-1", AppID: &app, Repos: []hq.MateRepo{{Name: "api"}, {Name: "appdev", MainHead: &web}, {Name: "docs", MainHead: &docs}}})
	}
	lines := r.c.pass(t.Context(), callersApp, callersBranch, &handoverAsk{Handover: true, Parts: callersAPIStated})
	if want := map[string]bool{"apipool-1": false, "webpool-7": true}; !maps.Equal(r.leases(t), want) {
		t.Errorf("leases = %v, lines %q; want the api's caller leased all the same", r.leases(t), lines)
	}
	if said := strings.Join(lines, "\n"); strings.Count(said, "workerstage") != 1 || !strings.Contains(said, "leased no copy of it") || strings.Contains(said, "main's preview") {
		t.Errorf("lines = %q, want one naming the worker as not leased", lines)
	}
}

// bootedSSH answers host's supervisor as a warm container's: the supervisor
// its boot started answers before the checkout with the server it booted
// running, and refuses that server's restart.
type bootedSSH struct {
	ops.SSHDeployer
	host, found string
}

func (s bootedSSH) ExecSSH(ctx context.Context, host, command string) ([]byte, error) {
	switch {
	case host == s.host && strings.Contains(command, "zcp-devsup run"):
		return []byte(s.found + "\n@@zcp-devsup check 0\n"), nil
	case host == s.host && strings.Contains(command, "zcp-devsup ctl 'restart'"):
		return []byte("{\"code\":1,\"error\":\"spawn failed\"}\n@@zcp-devsup ctl 1\n"), nil
	}
	return s.SSHDeployer.ExecSSH(ctx, host, command)
}

// witness: internal/tools/lease_callers.go | if len(restarts) > 0 { → if len(restarts) < 0 {
func TestLeaseCallers_DCPreCheckout_AHandoverNeverSaysACopyOnItsOldFilesRunsTheBranch(t *testing.T) {
	t.Parallel()
	r := newCallersRig(t)
	worker := r.ssh.containers["workerpool-2"].Servers["worker"]
	found := fmt.Sprintf(`{"supervisor":{"version":"v9.300.0"},"servers":{"worker":{"pid":%d,"leaderStart":%d}}}`, worker.Pid, worker.LeaderStart)
	r.c.lease.SSH = bootedSSH{SSHDeployer: r.ssh, host: "workerpool-2", found: found}

	lines := r.c.pass(t.Context(), callersApp, callersBranch, &handoverAsk{Handover: true})
	at := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, "workerpool-2") })
	if at < 0 {
		t.Fatalf("lines = %q, want one naming the worker's new copy", lines)
	}
	if line := lines[at]; strings.Contains(line, "running the branch's") || !strings.Contains(line, `zerops_dev_server action=restart hostname="workerpool-2" name="worker"`) {
		t.Errorf("line %q: want it to say the worker still runs the files from before the checkout and how to restart it, never that it runs the branch", line)
	}
}

// witness: internal/tools/lease_callers.go | change, err := acquire(ctx, c.lease, pool, "", branch) → change, err := acquire(ctx, c.lease, pool, "", branch+"-caller")
func TestLeaseCallers_DC2_ACallerOfAnotherRepositoryHoldsTheBranchCutFromItsMain(t *testing.T) {
	t.Parallel()
	r := newCallersRig(t)

	r.c.pass(t.Context(), callersApp, callersBranch, nil)
	view, ok, err := ops.LeaseTarget(r.deps.StateDir, "webpool-7")
	if err != nil || !ok {
		t.Fatalf("no record of the caller's copy: %v", err)
	}
	if view.Branch != callersBranch || view.HQ == nil || *view.HQ != (hq.RepoRef{AppID: callersApp, Repo: "appdev"}) || !view.Caller {
		t.Fatalf("the caller's copy = %+v, want branch %s of appdev on the Mate's HQ, held for a caller", view, callersBranch)
	}
	r.ssh.mu.Lock()
	sent := slices.Clone(r.ssh.sent["webpool-7"])
	r.ssh.mu.Unlock()
	checkedOut := false
	for _, command := range sent {
		checkedOut = checkedOut || strings.Contains(command, callersBranch)
		if strings.Contains(command, "git push") || strings.Contains(command, " push ") {
			t.Errorf("zcp pushed from the caller's copy: %s", command)
		}
	}
	if !checkedOut {
		t.Errorf("no checkout of %s reached webpool-7: %q", callersBranch, sent)
	}
}

// witness: internal/ops/lease_group.go | if r := own[heldView.Alias]; r.Caller && !d.callerAcquire { → if r := own[heldView.Alias]; false {
// witness: internal/ops/lease_group.go | r.Caller, r.TakenOverAt = false, time.Now().UTC().Format(time.RFC3339Nano) → r.Caller = false
func TestLeaseCallers_DC3_AnAgentAcquireTakesACallersCopyOver(t *testing.T) {
	t.Parallel()
	r := newCallersRig(t)
	r.c.pass(t.Context(), callersApp, callersBranch, nil)
	leased, _, err := ops.LeaseTarget(r.deps.StateDir, "webpool-7")
	if err != nil {
		t.Fatal(err)
	}

	change, err := ops.LeaseAcquireGroupChange(t.Context(), r.deps, []string{"webpool"}, "", callersBranch)
	if err != nil {
		t.Fatalf("the agent's acquire of the web app: %v", err)
	}
	if len(change.Leases) != 1 || change.Leases[0].Alias != "webpool-7" || change.Leases[0].Caller {
		t.Fatalf("leases = %+v, want webpool-7 as the agent's", change.Leases)
	}
	o := r.orchs["webpool"]
	o.mu.Lock()
	acquires := o.acquires
	o.mu.Unlock()
	if acquires != 1 {
		t.Errorf("webpool's orchestrator was asked %d times, want once: the agent takes the caller's container, no other", acquires)
	}
	if want := map[string]bool{"apipool-1": false, "webpool-7": false}; !maps.Equal(r.leases(t), want) {
		t.Errorf("leases of %s = %v, want the web app's copy the agent's now", callersBranch, r.leases(t))
	}
	if again := r.c.pass(t.Context(), callersApp, callersBranch, nil); len(again) != 0 {
		t.Errorf("the pass after the takeover said %q, want nothing leased or released", again)
	}
	// The agent's work in it starts at the takeover: an Accept's take
	// before it never releases it as older work.
	// It stays the one acquisition its runs and status report.
	if taken, _, err := ops.LeaseTarget(r.deps.StateDir, "webpool-7"); err != nil || !taken.AcquiredAfter(leased.AcquiredAt) || taken.AcquiredAt != leased.AcquiredAt {
		t.Errorf("the copy taken over = %+v (%v), want acquired at the caller's %q and the agent's only after it", taken, err, leased.AcquiredAt)
	}
}

// witness: internal/tools/lease_callers.go | 	case errors.As(err, &full): → 	case errors.As(err, &full) && false:
func TestLeaseCallers_DC4_AFullPoolLeavesTheCallerAtMainsPreview(t *testing.T) {
	t.Parallel()
	r := newCallersRig(t)
	r.mu.Lock()
	r.refused["webpool"] = true
	r.mu.Unlock()

	lines := r.c.pass(t.Context(), callersApp, callersBranch, nil)
	if want := map[string]bool{"apipool-1": false}; !maps.Equal(r.leases(t), want) {
		t.Fatalf("leases = %v, want none taken on the full pool", r.leases(t))
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "pool webpool is full (all-reserved)") || !strings.Contains(lines[0], "main's preview") {
		t.Errorf("lines = %q, want the full pool named as why the web app stays at its main's preview", lines)
	}
}

// witness: internal/tools/lease_callers.go | 		if !wanted[lease.Pool] { → 		if false {
func TestLeaseCallers_DC5_ACallerLeavingTheSetIsReleased(t *testing.T) {
	t.Parallel()
	r := newCallersRig(t)
	r.c.pass(t.Context(), callersApp, callersBranch, nil)
	r.mu.Lock()
	r.mains["appdev"] = callersDocsYaml // main's web app no longer reaches the api
	r.mu.Unlock()

	lines := r.c.pass(t.Context(), callersApp, callersBranch, nil)
	if want := map[string]bool{"apipool-1": false}; !maps.Equal(r.leases(t), want) {
		t.Fatalf("leases = %v, lines %q; want the web app's copy released", r.leases(t), lines)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "webstage no longer calls this Draft") || !strings.Contains(lines[0], "webpool-7") {
		t.Errorf("lines = %q, want the released copy named", lines)
	}
}

// witness: internal/tools/lease_callers.go | 	return c.pass(ctx, lease.HQ.AppID, lease.Branch, nil) → 	return nil
func TestLeaseCallers_DC6_APushThatAddsALinkLeasesTheNewCaller(t *testing.T) {
	t.Parallel()
	r := newCallersRig(t)
	r.c.pass(t.Context(), callersApp, callersBranch, nil)
	// The pushed commit gives the worker, in the api's own repository, a
	// value reaching the api.
	r.ssh.containers["apipool-1"].SetYAML(strings.Replace(callersAPIYaml, "QUEUE: jobs", "QUEUE: jobs\n        API_HOST: apistage", 1))

	lines := r.c.afterPush(t.Context(), "apipool-1")
	if want := map[string]bool{"apipool-1": false, "webpool-7": true, "workerpool-2": true}; !maps.Equal(r.leases(t), want) {
		t.Fatalf("leases = %v, lines %q; want the worker leased as a new caller", r.leases(t), lines)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "workerpool-2") {
		t.Errorf("lines = %q, want the worker's copy named", lines)
	}
}

// witness: internal/tools/mate_runs.go | run.Role = string(topology.PreviewCaller) → run.Role = ""
// witness: internal/tools/mate_runs.go | 				run.Change = changes[i].Number → 				run.Change = 0
func TestMateRuns_DC7_ACallersCopyRunsAsItsChangesCaller(t *testing.T) {
	t.Parallel()
	read := mateRunsRead{metas: []*workflow.ServiceMeta{runsTestPair("app", "webpool", "webstage"), runsTestPair("api", "apipool", "apistage")},
		copies: &mate.CopyStatus{Leases: []mate.LeaseCopyStatus{
			{Alias: "apipool-1", Pool: "apipool", Branch: "feature/cart", State: mate.CopyRunning},
			{Alias: "webpool-2", Pool: "webpool", Branch: "feature/cart", State: mate.CopyRunning, Caller: true},
			{Alias: "webpool-3", Pool: "webpool", Branch: "feature/not-handed-over", State: mate.CopyRunning, Caller: true},
		}},
		changes: []workflow.HQChange{{AppID: "app", Number: 15, Repos: []string{"api"}, Branch: "feature/cart"}},
		err:     errZeropsNotAsked}
	got := map[string]mate.Run{}
	for _, run := range mateRunsOf(read, []mate.Run{}) {
		got[run.Host] = run
	}
	if web := got["webpool-2"]; web.Role != string(topology.PreviewCaller) || web.Change != 15 {
		t.Errorf("the caller's copy runs with role %q in change %d, want %q in 15", web.Role, web.Change, topology.PreviewCaller)
	}
	if early, ok := got["webpool-3"]; !ok || early.Role != "" || early.Change != 0 {
		t.Errorf("a caller's copy of a branch with no change runs with role %q in change %d, want it reported with neither: HQ refuses the whole report otherwise", early.Role, early.Change)
	}
	if api := got["apipool-1"]; api.Role != "" || api.Change != 0 {
		t.Errorf("the agent's copy runs with role %q in change %d, want neither", api.Role, api.Change)
	}
}

// witness: internal/tools/lease_callers.go | return "", fmt.Errorf("the main of %s is unknown", repo) → return "", nil
// witness: internal/tools/review_build_values.go | if in.Changed(hq.PartRef{Repo: part.Repo, Part: part.Part}) { → if true {
func TestLeaseCallers_DC8_APartOutsideTheDraftThatCannotBeReadPointsAtNothing(t *testing.T) {
	t.Parallel()
	r := newCallersRig(t)
	// HQ holds no main of docs yet, between its merge and its stand-up.
	r.c.read = func() hq.MateRead {
		repos := make([]hq.MateRepo, 0, 3)
		for _, repo := range []string{"api", "appdev"} {
			head := "main-of-" + repo
			repos = append(repos, hq.MateRepo{Name: repo, MainHead: &head})
		}
		repos = append(repos, hq.MateRepo{Name: "docs"})
		app := callersApp
		return hq.HeardMateRead(hq.MateFacts{ProjectID: "proj-1", AppID: &app, Repos: repos})
	}

	lines := r.c.pass(t.Context(), callersApp, callersBranch, nil)
	if want := map[string]bool{"apipool-1": false, "webpool-7": true}; !maps.Equal(r.leases(t), want) {
		t.Fatalf("leases of %s = %v, lines %q; want the web app leased beside a docs part zcp could not read", callersBranch, r.leases(t), lines)
	}
	if !slices.ContainsFunc(lines, func(line string) bool {
		return strings.Contains(line, "docsstage") && strings.Contains(line, "could not be read")
	}) {
		t.Errorf("lines = %q, want one naming the docs part it could not read", lines)
	}
}

// witness: internal/tools/lease_callers.go | 		if part.caller { → 		if false {
// witness: internal/tools/review_build_values.go | values.Values = read.Values → if err == nil { values.Values = read.Values }
func TestLeaseCallers_DCUnreadCaller_ACallerWithAnUnreadVaultIsLeased(t *testing.T) {
	t.Parallel()
	r := newCallersRig(t)
	of := r.c.values
	r.c.values = func(app string, metas []*workflow.ServiceMeta) *previewValues {
		v := of(app, metas)
		v.vault["apistage"], v.vault["apipool"] = nil, nil
		v.d.client = platform.NewMock().WithProject(&platform.Project{ID: "proj-1", SubdomainHost: "abc1.prg1.zerops.app"}).
			WithServices([]platform.ServiceStack{{ID: "svc-webstage", Name: "webstage"}, {ID: "svc-docsstage", Name: "docsstage"}}).
			WithError("GetServiceEnv", errors.New("the variables did not answer"))
		return v
	}

	lines := r.c.pass(t.Context(), callersApp, callersBranch, nil)

	if want := map[string]bool{"apipool-1": false, "webpool-7": true}; !maps.Equal(r.leases(t), want) {
		t.Fatalf("leases of %s = %v, lines %q; want the web app, whose setup calls the api", callersBranch, r.leases(t), lines)
	}
	if text := strings.Join(lines, "\n"); !strings.Contains(text, "docsstage of repository docs is not wired") || strings.Contains(text, "webstage of repository") {
		t.Errorf("lines = %q, want only docs named as not wired", lines)
	}
}

// witness: internal/tools/lease_callers.go | for _, lease := range append(copies.agent, copies.callers...) { → for _, lease := range copies.agent {
// witness: internal/tools/mate_copies.go | states := ops.DevServerStates(ctx, d.Client, d.ProjectID, &ops.DevServerResult{Hostname: info.Alias, Pool: info.Pool, Read: read}) → states := []topology.DevServerState(nil)
// witness: internal/tools/lease_callers.go | read, readErr := ops.ReadDevServersSettled(ctx, d.SSH, lease.Alias, supervisorRoot(d.StateDir, lease.Alias)) → read, readErr := ops.ReadDevServers(ctx, d.SSH, lease.Alias, supervisorRoot(d.StateDir, lease.Alias))
func TestLeaseCallers_DC9_AHandoverReportsEachCopyOfItsDraft(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "status.json")
	app := &hq.RepoRef{AppID: callersApp, Repo: "app"}
	// The agent's copy of the api and zcp's copy of the web app, its caller.
	writeContractLeaseRecord(t, dir, "apipool", "svc-apipool", "c-3", 3, callersBranch, "https://hq.example/git/org-1/app-1/app", "", app)
	writeContractLeaseRecord(t, dir, "webpool", "svc-webpool", "c-4", 4, callersBranch, "https://hq.example/git/org-1/app-1/app", "", app)
	caller := filepath.Join(dir, "leases", "webpool-4.json")
	raw, err := os.ReadFile(caller)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(caller, []byte(strings.Replace(string(raw), "{", `{"caller":true,`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ops.PublishMateLeases(dir, path); err != nil {
		t.Fatal(err)
	}
	// The status file's last read found both copies starting, with no address.
	earlier := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
	if err := mate.UpdateStatus(path, func(s *mate.Status) {
		for i := range s.Copies.Leases {
			s.Copies.Leases[i].State, s.Copies.Leases[i].StateAt = mate.CopyStarting, earlier
		}
	}); err != nil {
		t.Fatal(err)
	}
	pool := func(name string) platform.ServiceStack {
		return platform.ServiceStack{ID: "svc-" + name, Name: name, ProjectID: "proj-1", Status: platform.ReadServiceStatus("ACTIVE"), SubdomainAccess: true,
			Ports:                []platform.Port{{Port: 9003, Protocol: "tcp", HTTPSupport: true}, {Port: 9004, Protocol: "tcp", HTTPSupport: true}},
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "swarm@1"}}
	}
	client := platform.NewMock().WithServices([]platform.ServiceStack{pool("apipool"), pool("webpool")}).
		WithProject(&platform.Project{ID: "proj-1", SubdomainHost: "abc1.prg1.zerops.app"})
	containers := map[string]*devservertest.Container{}
	for alias, number := range map[string]int{"apipool-3": 3, "webpool-4": 4} {
		c := devservertest.NewSupervised(`{"version":1,"previewPortBase":9000,"servers":[{"name":"web","port":3000,"command":"run web","preview":true}]}`)
		c.StableNumber = number
		// Each copy's server answers starting at the first read, running
		// at the next: the handover waits for it to settle.
		c.Settle = map[string]int{"web": 1}
		c.Redeploy()
		containers[alias] = c
	}
	deps := ops.LeaseDeps{Client: client, ProjectID: "proj-1", StateDir: dir, SSH: &rewireToolSSH{containers: containers},
		Swarm: func(string, string) ops.SwarmAPI { return mateCopySwarm{} }, Env: func(string) (string, bool) { return "", false }}

	reportDraftCopies(t.Context(), deps, path, callersApp, callersBranch)

	status, err := mate.ReadStatus(path)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, lease := range status.Copies.Leases {
		got[lease.Alias] = string(lease.State) + " " + devRunAddress(lease.State, lease.DevServers)
	}
	want := map[string]string{
		"apipool-3": "running https://apipool-abc1-9003.prg1.zerops.app",
		"webpool-4": "running https://webpool-abc1-9004.prg1.zerops.app",
	}
	if !maps.Equal(got, want) {
		t.Errorf("the handover reported %v, want %v", got, want)
	}
}

// witness: internal/tools/lease_callers.go | 	timer := time.NewTimer(budget) → 	timer := time.NewTimer(time.Hour)
func TestLeaseCallers_DC10_AHandoverWaitsForItsCallersOnlyWithinItsBudget(t *testing.T) {
	t.Parallel()
	r := newCallersRig(t)
	// The web app's pool wakes a container for minutes.
	woken := make(chan struct{})
	r.mu.Lock()
	r.held["webpool"] = woken
	r.mu.Unlock()
	var beside sync.WaitGroup
	r.c.work = serverWork{spawn: beside.Go}

	lines := r.c.passWithin(t.Context(), 50*time.Millisecond, callersApp, callersBranch, &handoverAsk{Parts: callersAPIStated, Handover: true})
	if len(lines) != 1 || !strings.Contains(lines[0], "took longer than 50ms") || !strings.Contains(lines[0], "joins the Draft once its copy runs") {
		t.Errorf("lines = %q, want one saying the handover went on while the callers are leased", lines)
	}
	if want := map[string]bool{"apipool-1": false}; !maps.Equal(r.leases(t), want) {
		t.Fatalf("leases when the handover went on = %v, want the web app's still on its way", r.leases(t))
	}

	close(woken)
	beside.Wait()
	if want := map[string]bool{"apipool-1": false, "webpool-7": true}; !maps.Equal(r.leases(t), want) {
		t.Errorf("leases after the pool woke = %v, want the web app leased as a caller all the same", r.leases(t))
	}
}

// witness: internal/tools/lease_callers.go | 			if readErr != nil { → 			if false {
func TestLeaseCallers_DC11_ACopyTheHandoverCannotReadKeepsItsLastState(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "status.json")
	writeContractLeaseRecord(t, dir, "apipool", "svc-apipool", "c-3", 3, callersBranch, "https://hq.example/git/org-1/app-1/app", "", &hq.RepoRef{AppID: callersApp, Repo: "app"})
	if err := ops.PublishMateLeases(dir, path); err != nil {
		t.Fatal(err)
	}
	// The status file's last read found the copy running.
	earlier := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
	if err := mate.UpdateStatus(path, func(s *mate.Status) {
		for i := range s.Copies.Leases {
			s.Copies.Leases[i].State, s.Copies.Leases[i].StateAt = mate.CopyRunning, earlier
		}
	}); err != nil {
		t.Fatal(err)
	}
	// Its container does not answer over SSH in time.
	silent := devservertest.NewSupervised(`{"version":1,"servers":[{"name":"web","port":3000,"command":"run web","preview":true}]}`)
	silent.Silent = true
	deps := ops.LeaseDeps{Client: platform.NewMock(), ProjectID: "proj-1", StateDir: dir, SSH: &rewireToolSSH{containers: map[string]*devservertest.Container{"apipool-3": silent}},
		Swarm: func(string, string) ops.SwarmAPI { return mateCopySwarm{} }, Env: func(string) (string, bool) { return "", false }}

	reportDraftCopies(t.Context(), deps, path, callersApp, callersBranch)

	status, err := mate.ReadStatus(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Copies.Leases) != 1 || status.Copies.Leases[0].State != mate.CopyRunning || status.Copies.Leases[0].StateAt != earlier {
		t.Errorf("the copy after an unanswered read = %+v, want it running as last read", status.Copies.Leases)
	}
}

// witness: internal/ops/lease_group.go | 	if err == nil && d.draftAcquire && !slices.ContainsFunc(group, agentCopy) { → 	if false {
func TestLeaseCallers_DC12_NoCallerIsLeasedOnceTheAgentsCopiesAreGone(t *testing.T) {
	t.Parallel()
	r := newCallersRig(t)
	// The Draft's own copy went (its change accepted) before a pass that
	// read it reaches the web app's pool.
	if _, err := ops.LeaseReleaseChange(t.Context(), r.deps, "apipool-1", ops.LeaseReleaseBy{}, ops.LeaseDiscard{}); err != nil {
		t.Fatalf("release the agent's copy: %v", err)
	}

	_, err := ops.LeaseAcquireCaller(t.Context(), r.deps, "webpool", "", callersBranch)
	if !errors.Is(err, ops.ErrDraftCopiesGone) {
		t.Errorf("the caller's acquire = %v, want refused: the branch holds no copy of the agent's", err)
	}
	if leases := r.leases(t); len(leases) != 0 {
		t.Errorf("leases of %s = %v, want none", callersBranch, leases)
	}
	if line := r.c.acquire(t.Context(), "webstage", "webpool", callersBranch, false); !strings.Contains(line, "holds no copy of the agent's any more") {
		t.Errorf("the pass's line = %q, want it to say why no caller was leased", line)
	}
}

// witness: internal/tools/hq_lease_completion.go | 		if drafts[group.branch] { → 		if true {
func TestLeaseCallers_DC13_CallersOfABranchTheAgentLeftAreReleased(t *testing.T) {
	t.Parallel()
	r := newCallersRig(t)
	r.c.pass(t.Context(), callersApp, callersBranch, nil)
	// The agent's copy goes, and the caller's copy, in a repository the
	// change never touched, has no settled branch to end it.
	if _, err := ops.LeaseReleaseChange(t.Context(), r.deps, "apipool-1", ops.LeaseReleaseBy{}, ops.LeaseDiscard{}); err != nil {
		t.Fatalf("release the agent's copy: %v", err)
	}

	lines := releaseOrphanCallers(t.Context(), r.deps.StateDir, callersApp, settledRelease(r.deps))
	if leases := r.leases(t); len(leases) != 0 {
		t.Errorf("leases of %s = %v, lines %q; want the caller's copy released", callersBranch, leases, lines)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "zcp released webpool-7") {
		t.Errorf("lines = %q, want one naming the released caller's copy", lines)
	}
}

// witness: internal/ops/lease.go | 	if !rec.Caller || rec.AcquiredAt != acquiredAt { → 	if false {
func TestLeaseCallers_DC14_APassNeverReleasesACopyTheAgentTookOver(t *testing.T) {
	t.Parallel()
	r := newCallersRig(t)
	r.c.pass(t.Context(), callersApp, callersBranch, nil)
	read, err := readDraftCopies(r.deps.StateDir, callersApp, callersBranch)
	if err != nil || len(read.callers) != 1 {
		t.Fatalf("callers read = %+v (%v), want the web app's copy", read.callers, err)
	}
	// The agent takes the web app's copy over after the pass read it.
	if _, err := ops.LeaseAcquireGroupChange(t.Context(), r.deps, []string{"webpool"}, "", callersBranch); err != nil {
		t.Fatalf("the agent's acquire of the web app: %v", err)
	}

	line := r.c.release(t.Context(), read.callers[0], "webstage")
	if want := map[string]bool{"apipool-1": false, "webpool-7": false}; !maps.Equal(r.leases(t), want) {
		t.Errorf("leases = %v, line %q; want the agent's copy of the web app kept", r.leases(t), line)
	}
	if !strings.Contains(line, "the agent took it over") {
		t.Errorf("line = %q, want it to say the copy is the agent's now", line)
	}
}

// witness: internal/ops/lease_group.go | 	if slices.ContainsFunc(members, taken) { → 	if false {
func TestLeaseCallers_DC15_AReleaseThatReadACallersCopyLeavesItOnceTakenOver(t *testing.T) {
	t.Parallel()
	r := newCallersRig(t)
	r.c.pass(t.Context(), callersApp, callersBranch, nil)

	// The release reads the web app's copy as the caller's; the agent
	// takes it over before the release holds the group.
	_, err := ops.LeaseReleaseGroupConfirmed(t.Context(), r.deps, "https://hq.example/git/org-1/"+callersApp+"/appdev", callersBranch, func([]ops.LeaseTargetInfo) bool {
		if _, err := ops.LeaseAcquireGroupChange(t.Context(), r.deps, []string{"webpool"}, "", callersBranch); err != nil {
			t.Errorf("the agent's acquire of the web app: %v", err)
		}
		return true
	})
	if !errors.Is(err, ops.ErrCallerCopyTaken) {
		t.Errorf("the release = %v, want it refused: the copy it read is the agent's now", err)
	}
	if want := map[string]bool{"apipool-1": false, "webpool-7": false}; !maps.Equal(r.leases(t), want) {
		t.Errorf("leases = %v, want the agent's copy of the web app kept", r.leases(t))
	}
}

// witness: internal/tools/lease_callers.go | 			case <-c.work.stopped: → 			case <-make(chan struct{}):
func TestLeaseCallers_DC16_APassThatOutlivedItsHandoverStopsWithTheServer(t *testing.T) {
	t.Parallel()
	r := newCallersRig(t)
	// The pass is still reading the Draft's parts when the handover goes on.
	reading := make(chan struct{})
	values := r.c.values
	r.c.values = func(app string, metas []*workflow.ServiceMeta) *previewValues {
		<-reading
		return values(app, metas)
	}
	var beside sync.WaitGroup
	stopped := make(chan struct{})
	r.c.work = serverWork{stopped: stopped, spawn: beside.Go}

	// The server stops while the pass reads, past the handover's wait.
	close(stopped)
	r.c.passWithin(t.Context(), 50*time.Millisecond, callersApp, callersBranch, &handoverAsk{Parts: callersAPIStated, Handover: true})
	close(reading)
	beside.Wait()
	if want := map[string]bool{"apipool-1": false}; !maps.Equal(r.leases(t), want) {
		t.Errorf("leases after the server stopped = %v, want no caller leased", r.leases(t))
	}
}

// witness: internal/tools/lease_callers.go | ask = ask.apart() → _ = ask.apart()
func TestLeaseCallers_DCApart_ThePassReadsTheHandoverAsItWasHanded(t *testing.T) {
	t.Parallel()
	r := newCallersRig(t, "worker")
	r.mains["api"], r.heads["api"] = callersAPIYaml, callersAPIYaml+"  - setup: workerstage\n    run:\n      base: nodejs@22\n"
	var late []func()
	r.c.work = serverWork{spawn: func(fn func()) { late = append(late, fn) }}
	ask := &handoverAsk{Handover: true, Heads: map[string]string{"api": callersHanded}, Parts: []hq.PartRef{}}
	r.c.passWithin(t.Context(), time.Millisecond, callersApp, callersBranch, ask)
	// The handover goes on and writes its heads while the pass waits.
	delete(ask.Heads, "api")
	for _, fn := range late {
		fn()
	}
	if caller, joined := r.leases(t)["workerpool-2"]; !joined || caller {
		t.Errorf("leases = %v, want the worker of the commit that was handed over", r.leases(t))
	}
}

// witness: internal/tools/lease_callers.go | 	if next, ok := endDraftPass(key); ok { → 	if next, ok := endDraftPass(key); ok && false {
// witness: internal/tools/lease_callers.go | 	if _, running := draftPasses.running[key]; running { → 	if _, running := draftPasses.running[key]; running && false {
func TestLeaseCallers_DC17_APassAskedForWhileAnotherRunsNeverWaitsForIt(t *testing.T) {
	t.Parallel()
	r := newCallersRig(t)
	// The web app's pool wakes a container for minutes, past the handover.
	woken := make(chan struct{})
	r.mu.Lock()
	r.held["webpool"] = woken
	r.mu.Unlock()
	var beside sync.WaitGroup
	r.c.work = serverWork{spawn: beside.Go}
	r.c.passWithin(t.Context(), 50*time.Millisecond, callersApp, callersBranch, &handoverAsk{Parts: callersAPIStated, Handover: true})

	// A push gives the worker a value reaching the api, and the agent's
	// call on the branch asks for a pass while the outlived one waits.
	r.ssh.containers["apipool-1"].SetYAML(strings.Replace(callersAPIYaml, "QUEUE: jobs", "QUEUE: jobs\n        API_HOST: apistage", 1))
	answered := make(chan []string, 1)
	go func() { answered <- r.c.afterPush(t.Context(), "apipool-1") }()
	select {
	case lines := <-answered:
		if len(lines) != 1 || !strings.Contains(lines[0], "still running") {
			t.Errorf("lines = %q, want one saying the pass runs once the running one ends", lines)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the agent's call waited for the pass that outlived its handover")
	}

	close(woken)
	beside.Wait()
	if want := map[string]bool{"apipool-1": false, "webpool-7": true, "workerpool-2": true}; !maps.Equal(r.leases(t), want) {
		t.Errorf("leases once both passes ran = %v, want the web app and the new caller, the worker, leased", r.leases(t))
	}
}

// witness: internal/tools/lease_callers.go | 		c.work = work → 		_ = work
func TestLeaseCallers_DC18_AnAcquiresPassFollowsOnTheServersWork(t *testing.T) {
	t.Parallel()
	r := newCallersRig(t)
	// The web app's pool wakes a container for minutes.
	woken := make(chan struct{})
	r.mu.Lock()
	r.held["webpool"] = woken
	r.mu.Unlock()
	reading := make(chan struct{})
	var readOnce sync.Once
	values := r.c.values
	r.c.values = func(app string, metas []*workflow.ServiceMeta) *previewValues {
		readOnce.Do(func() { close(reading) })
		return values(app, metas)
	}
	var beside sync.WaitGroup
	var spawned atomic.Int32
	work := serverWork{spawn: func(fn func()) {
		spawned.Add(1)
		beside.Go(fn)
	}}
	agent := []ops.LeaseView{{Alias: "apipool-1", Pool: "apipool", Branch: callersBranch, HQ: &hq.RepoRef{AppID: callersApp, Repo: "api"}}}

	// Two acquires of the branch at once, as the lease tool runs them.
	first := make(chan []string, 1)
	go func() { first <- acquiredCallers(t.Context(), r.c, work, agent) }()
	<-reading
	second := *r.c
	if lines := acquiredCallers(t.Context(), &second, work, agent); len(lines) != 1 || !strings.Contains(lines[0], "still running") {
		t.Errorf("the second acquire's lines = %q, want one saying its pass follows the running one", lines)
	}
	close(woken)
	<-first
	beside.Wait()
	if n := spawned.Load(); n != 1 {
		t.Errorf("passes run on the server's work = %d, want the one that followed the running pass", n)
	}
}

// witness: internal/tools/lease_callers.go | 		warm.Go, warm.Stopped = w.spawn, w.stopped → 		warm.Go, warm.Stopped = nil, nil
func TestLeaseCallers_DC19_AChangeActionsWarmWorkIsTheServers(t *testing.T) {
	t.Parallel()
	stopped := make(chan struct{})
	var spawned atomic.Int32
	work := serverWork{stopped: stopped, spawn: func(fn func()) {
		spawned.Add(1)
		fn()
	}}
	rt := runtime.Info{MateEnabled: true}

	// open-change, describe-change and close-change build their lease
	// operations this way (workflow.go).
	deps := work.leaseDeps(LeaseDepsFor(nil, "p1", t.TempDir(), nil, nil, nil, rt))

	if deps.Warm == nil || deps.Warm.Go == nil {
		t.Fatal("the warm policy's work runs on a goroutine of its own, outside the server")
	}
	ran := false
	deps.Warm.Go(func() { ran = true })
	if !ran || spawned.Load() != 1 {
		t.Errorf("warm work ran %v, on the server's work %d times, want once there", ran, spawned.Load())
	}
	if deps.Warm.Stopped != (<-chan struct{})(stopped) {
		t.Error("the warm policy's work does not give up when the server stops")
	}
	if zero := (serverWork{}).leaseDeps(LeaseDepsFor(nil, "p1", t.TempDir(), nil, nil, nil, rt)); zero.Warm == nil || zero.Warm.Go != nil {
		t.Errorf("a call no server serves got warm work %+v, want its own goroutines", zero.Warm)
	}
}
