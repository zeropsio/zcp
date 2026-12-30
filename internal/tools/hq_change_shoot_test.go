// Tests for: tools/hq_change_shoot.go — the Draft's pages describe-change
// pictures itself where the Draft's copy serves it.
package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/workflow"
)

// draftPageRunner answers a walk as agent-browser does for a page whose
// document answered status: the eval of the document's status reads it, and
// the screenshot is written where the walk asks for it.
type draftPageRunner struct {
	png    []byte
	status int
	opened []string
	// absent is text the page never shows: a wait for it times out.
	absent string
	// lateStatus, when set, is the status the document answers once the
	// images were waited for: a page that went to an error page meanwhile.
	lateStatus int
	// openError, when set, is why the browser could not open the page.
	openError string
	// serverError, when set, is the 5xx the page answered: the walk skips
	// every step but those that read the page.
	serverError int
	waited      bool
}

func (*draftPageRunner) LookPath() (string, error) { return "/fake/agent-browser", nil }
func (*draftPageRunner) Acquire(context.Context, ops.BrowserAsk) (ops.BrowserTurn, error) {
	return ops.BrowserTurn{Release: func(bool) ops.BrowserEnd { return ops.BrowserEnd{} }}, nil
}

func (r *draftPageRunner) Run(_ context.Context, stdin string, _ time.Duration, caller []bool) (string, string, bool, error) {
	var batch [][]string
	if err := json.Unmarshal([]byte(stdin), &batch); err != nil {
		return "", "", false, fmt.Errorf("draftPageRunner: parse stdin: %w", err)
	}
	out := make([]map[string]any, 0, len(batch))
	timedOut := false
	for i, cmd := range batch {
		if timedOut && caller[i] {
			out = append(out, map[string]any{"command": cmd, "success": false, "error": "not run: an earlier caller step failed"})
			continue
		}
		result := map[string]any{}
		if r.serverError != 0 && strings.HasPrefix(strings.Join(cmd, " "), "wait --text ") {
			out = append(out, map[string]any{"command": cmd, "success": false, "errorKind": ops.ErrorKindServerError,
				"error": fmt.Sprintf("not run: the page answered HTTP %d, a server error", r.serverError)})
			continue
		}
		if r.absent != "" && strings.Join(cmd, " ") == "wait --text "+r.absent+" --timeout 20000" {
			timedOut = true
			out = append(out, map[string]any{"command": cmd, "success": false, "error": "Timeout 20000ms exceeded"})
			continue
		}
		switch cmd[0] {
		case "open":
			r.opened = append(r.opened, cmd[len(cmd)-1])
			if r.openError != "" {
				out = append(out, map[string]any{"command": cmd, "success": false, "error": r.openError})
				continue
			}
		case "eval":
			result["result"] = r.status
			if r.waited && r.lateStatus != 0 {
				result["result"] = r.lateStatus
			}
			if strings.HasPrefix(cmd[len(cmd)-1], "new Promise(") {
				result["result"] = true
				r.waited = true
			}
		case "screenshot":
			if err := os.WriteFile(cmd[len(cmd)-1], r.png, 0o600); err != nil {
				return "", "", false, fmt.Errorf("draftPageRunner: write PNG: %w", err)
			}
		}
		out = append(out, map[string]any{"command": cmd, "success": true, "result": result})
	}
	b, err := json.Marshal(out)
	if err != nil {
		return "", "", false, fmt.Errorf("draftPageRunner: marshal: %w", err)
	}
	return string(b), "", false, nil
}

// witness: internal/ops/browser_shoot.go | case status >= 400: → case status >= 500:
func TestDescribe_HCShoot_PicturesTheNamedPagesWhereTheDraftRuns(t *testing.T) {
	// non-parallel: overrides the ops browser runner.
	const draft = "https://devpool-abc1-9003.prg1.zerops.app"
	const picturePath = "/api/apps/app/changes/7/attachments/att-1"
	img := image.NewRGBA(image.Rect(0, 0, 1280, 720))
	var shot bytes.Buffer
	if err := png.Encode(&shot, img); err != nil {
		t.Fatalf("encode test PNG: %v", err)
	}
	for _, tc := range []struct {
		name    string
		status  int
		running bool
		refusal []string
	}{
		{name: "a page that answers is pictured and shown", status: 200, running: true},
		{name: "a page that answers 404 refuses, naming it", status: 404, running: true, refusal: []string{"/guestbook", "HTTP 404"}},
		{name: "no copy serves the Draft", status: 200, refusal: []string{"could not take pictures of the Draft"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &draftPageRunner{png: shot.Bytes(), status: tc.status}
			defer ops.OverrideBrowserRunnerForTest(runner)()
			d := previewTestDeps(t)
			writeDraftState(t, &d)
			deps := runningDraftLease(t, d.stateDir, d.rt.HQ.Origin, tc.running)
			deps.GitRelay = func(context.Context, string, ...string) ([]byte, error) {
				return []byte(hqtest.PreviewHead + "\trefs/heads/feature\n"), nil
			}
			const words = "The guestbook keeps each visitor's line."
			input := WorkflowInput{Action: actionDescribeChange, Service: "devpool-3", Description: words,
				Shoot: []DraftShot{{Path: "/guestbook", Caption: "The guestbook with two lines"}}}
			var edit hq.ChangeEdit
			var attachments [][]byte
			doer := checkLogDoer(func(req *http.Request) (*http.Response, error) {
				switch req.Method + " " + req.URL.Path {
				case "GET /api/mate/changes":
					return previewTestAnswer(`{"change":` + recordedOpenChange(t, "draft.ready") + `}`), nil
				case "POST /api/mate/changes/7/attachments":
					data, err := io.ReadAll(req.Body)
					if err != nil {
						return nil, fmt.Errorf("read attached picture: %w", err)
					}
					attachments = append(attachments, data)
					answer := previewTestAnswer(`{"id":"att-1","path":"` + picturePath + `"}`)
					return answer, nil
				case "PATCH /api/mate/changes/7":
					if err := json.NewDecoder(req.Body).Decode(&edit); err != nil {
						return nil, fmt.Errorf("decode description: %w", err)
					}
					answer := previewTestAnswer(hqtest.Change(t, "edit.working"))
					return answer, nil
				}
				t.Errorf("unexpected %s %s", req.Method, req.URL.Path)
				return nil, fmt.Errorf("unexpected change request %s", req.Method)
			})
			result, _, err := handleDescribeChange(t.Context(), doer, deps, d.rt, serverWork{}, input)
			if err != nil || result == nil {
				t.Fatalf("describe result = %v, %v", result, err)
			}
			body := resultText(t, result)
			if tc.refusal != nil {
				var wire ErrorWire
				if err := json.Unmarshal([]byte(body), &wire); err != nil {
					t.Fatal(err)
				}
				for _, want := range tc.refusal {
					if !result.IsError || wire.Code != platform.ErrPrerequisiteMissing || !strings.Contains(wire.Error, want) {
						t.Fatalf("describe result = %s, want a %s refusal naming %q", body, platform.ErrPrerequisiteMissing, want)
					}
				}
				_, found, err := workflow.ReadHQChange(d.stateDir, "app", 7)
				if err != nil || found || edit.Body != nil || len(attachments) != 0 {
					t.Fatalf("refused description reached the ledger or HQ: kept=%t edit=%+v attachments=%d err=%v", found, edit, len(attachments), err)
				}
				t.Logf("refused: %s", wire.Error)
				return
			}
			want := words + "\n\n" + `<img alt="The guestbook with two lines" width="720" height="405" src="https://hq.example` + picturePath + `">`
			if result.IsError || edit.Body == nil || *edit.Body != want {
				t.Fatalf("describe result = %s, edit = %+v, want the body %q", body, edit, want)
			}
			if len(runner.opened) != 1 || runner.opened[0] != draft+"/guestbook" {
				t.Errorf("the browser opened %v, want %s/guestbook", runner.opened, draft)
			}
			if len(attachments) != 1 || !bytes.Equal(attachments[0], shot.Bytes()) {
				t.Errorf("HQ received %d attachments, want the one picture the browser took", len(attachments))
			}
			t.Logf("opened %v and published %q", runner.opened, *edit.Body)
		})
	}
}

// HC-SHOOT — a describe addressed to a lease that serves no page, a worker's,
// pictures the Draft where another lease of its branch serves it at the
// described head (a customer's was refused, 2026-12-18); one a commit behind
// pictures nothing.
// witness: internal/tools/hq_change_shoot.go | 	urls := runningDraftURLs(readDraftServers(ctx, deps, copies)) → 	urls := runningDraftURLs(readDraftServers(ctx, deps, copies[:1]))
// witness: internal/tools/hq_change_shoot.go | 		if err != nil || dirty || on != branch || at != head { → 		if err != nil || dirty || on != branch {
func TestDescribe_HCShootSibling_AWorkersLeasePicturesTheWebLeaseAtItsHead(t *testing.T) {
	// non-parallel: overrides the ops browser runner.
	for _, tc := range []struct {
		name, webHead string
		pictured      bool
	}{
		{"the web lease at the described head is pictured", hqtest.PreviewHead, true},
		{"a web lease a commit behind pictures nothing", "1111111111111111111111111111111111111111", false},
	} {
		t.Run(tc.name, func(t *testing.T) { workersLeaseShoot(t, tc.webHead, tc.pictured, false) })
	}
}

// HC-SHOOT-EACH — a worker's lease whose supervisor never answers spends its
// own read budget, not the web lease's beside it: the Draft is pictured there
// (one 3 s budget spent in turn read the worker only).
// witness: internal/tools/hq_change_description.go | 			cctx, cancel := context.WithTimeout(ctx, draftServersReadBudget) → 			cctx, cancel := context.WithCancel(ctx)
func TestDescribe_HCShootEach_ASlowCopySpendsOnlyItsOwnReadBudget(t *testing.T) {
	// non-parallel: overrides the ops browser runner and the read budget.
	defer func(was time.Duration) { draftServersReadBudget = was }(draftServersReadBudget)
	draftServersReadBudget = 300 * time.Millisecond
	workersLeaseShoot(t, hqtest.PreviewHead, true, true)
}

// behindSSH answers the checkout read of one host with its own head; a slow
// host answers no dev-server read until that read's deadline.
type behindSSH struct {
	ops.SSHDeployer
	host, head, slow string
}

func (s behindSSH) ExecSSH(ctx context.Context, host, command string) ([]byte, error) {
	if host == s.host && strings.Contains(command, "checkout-head:") {
		return []byte("checkout-head:" + s.head + "\ncheckout-branch:feature\ncheckout-clean"), nil
	}
	if host == s.slow && strings.Contains(command, "zcp-devsup ctl status") {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return s.SSHDeployer.ExecSSH(ctx, host, command)
}

// slowSwarm is an orchestrator that answers nothing about one container
// until the read's deadline.
type slowSwarm struct {
	ops.SwarmAPI
	container string
}

func (s slowSwarm) Renew(ctx context.Context, id, lease string) (platform.SwarmContainer, error) {
	if id == s.container {
		<-ctx.Done()
		return platform.SwarmContainer{}, ctx.Err()
	}
	return s.SwarmAPI.Renew(ctx, id, lease)
}

func (s slowSwarm) Container(ctx context.Context, id string) (platform.SwarmContainer, error) {
	if id == s.container {
		<-ctx.Done()
		return platform.SwarmContainer{}, ctx.Err()
	}
	return s.SwarmAPI.Container(ctx, id)
}

func workersLeaseShoot(t *testing.T, webHead string, pictured, slowWorker bool) {
	t.Helper()
	const draft = "https://devpool-abc1-9003.prg1.zerops.app"
	img := image.NewRGBA(image.Rect(0, 0, 1280, 720))
	var shot bytes.Buffer
	if err := png.Encode(&shot, img); err != nil {
		t.Fatalf("encode test PNG: %v", err)
	}
	runner := &draftPageRunner{png: shot.Bytes(), status: 200}
	defer ops.OverrideBrowserRunnerForTest(runner)()
	d := previewTestDeps(t)
	writeDraftState(t, &d)
	deps := runningDraftLease(t, d.stateDir, d.rt.HQ.Origin, true)
	web := swarmPoolService("svc-pool", "devpool", "ACTIVE")
	web.SubdomainAccess, web.Ports = true, []platform.Port{{Port: 9003, HTTPSupport: true}}
	worker := swarmPoolService("svc-worker", "workerpool", "ACTIVE")
	mock, ok := deps.Client.(*platform.Mock)
	if !ok {
		t.Fatalf("deps.Client is %T, want *platform.Mock", deps.Client)
	}
	// Each pool is read by its own id: the worker's has no HTTP port.
	mock.WithServices([]platform.ServiceStack{web, worker}).WithService(nil)
	writeContractLeaseRecord(t, d.stateDir, worker.Name, worker.ID, "c-w", 2, "feature", d.rt.HQ.Origin+"/git/org/app/code", "", &hq.RepoRef{AppID: "app", Repo: "code"})
	if err := workflow.WriteServiceMeta(d.stateDir, &workflow.ServiceMeta{Hostname: worker.Name, DevPool: &workflow.DevPoolRef{ServiceID: worker.ID}, HQ: &workflow.HQRepoRef{AppID: "app", Repo: "code"}}); err != nil {
		t.Fatal(err)
	}
	slow := ""
	if slowWorker {
		slow = "workerpool-2"
	}
	deps.SSH = behindSSH{SSHDeployer: deps.SSH, host: "devpool-3", head: webHead, slow: slow}
	if slowWorker {
		mock.WithServiceEnv(worker.ID, []platform.ServiceEnvVar{{Key: "API_TOKEN", Content: leaseTestToken, Sensitive: true}})
		swarm := deps.Swarm
		deps.Swarm = func(service, token string) ops.SwarmAPI {
			return slowSwarm{SwarmAPI: swarm(service, token), container: "c-w"}
		}
	}
	deps.GitRelay = func(context.Context, string, ...string) ([]byte, error) {
		return []byte(hqtest.PreviewHead + "\trefs/heads/feature\n"), nil
	}
	input := WorkflowInput{Action: actionDescribeChange, Service: "workerpool-2", Description: "Texts reach each customer.",
		Shoot: []DraftShot{{Path: "/owner", Caption: "The owner's list"}}}
	doer := checkLogDoer(func(req *http.Request) (*http.Response, error) {
		switch req.Method + " " + req.URL.Path {
		case "GET /api/mate/changes":
			return previewTestAnswer(`{"change":` + recordedOpenChange(t, "draft.ready") + `}`), nil
		case "POST /api/mate/changes/7/attachments":
			return previewTestAnswer(`{"id":"att-1","path":"/api/apps/app/changes/7/attachments/att-1"}`), nil
		case "PATCH /api/mate/changes/7":
			return previewTestAnswer(hqtest.Change(t, "edit.working")), nil
		}
		return nil, fmt.Errorf("unexpected change request %s %s", req.Method, req.URL.Path)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	began := time.Now()
	result, _, err := handleDescribeChange(ctx, doer, deps, d.rt, serverWork{}, input)
	if err != nil || result == nil {
		t.Fatalf("describe result = %v, %v", result, err)
	}
	if took := time.Since(began); slowWorker && took > 2*time.Second {
		t.Errorf("describe took %s; a copy's read ends within its own %s", took, draftServersReadBudget)
	}
	body := resultText(t, result)
	if !pictured {
		if !result.IsError || len(runner.opened) != 0 || !strings.Contains(body, "could not take pictures of the Draft") {
			t.Fatalf("describe = %s, opened %v; want no copy serving the Draft", body, runner.opened)
		}
		return
	}
	if result.IsError || len(runner.opened) != 1 || runner.opened[0] != draft+"/owner" {
		t.Fatalf("describe = %s, opened %v; want %s/owner pictured", body, runner.opened, draft)
	}
}

// HC-SHOOT-ELSEWHERE — a page that does not answer where it was asked names
// the copy asked and the change's lease in another repository whose dev server
// runs, with the call that pictures it; a lease of another branch is not named.
// witness: internal/tools/hq_change_shoot.go | "Name a page the Draft serves, or fix the page and describe again."+elsewhere(urls[0])) → "Name a page the Draft serves, or fix the page and describe again.")
// witness: internal/tools/hq_change_shoot.go | ref.Repo != change.Repo && lease.Branch == branch { → ref.Repo != change.Repo {
func TestDescribe_HCShootElsewhere_AMissingPageNamesTheChangesOtherRunningCopy(t *testing.T) {
	// non-parallel: overrides the ops browser runner.
	for _, tc := range []struct {
		name, branch string
		named        bool
	}{
		{"the change's branch in another repository", "feature", true},
		{"another branch in another repository", "elsewhere", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer ops.OverrideBrowserRunnerForTest(&draftPageRunner{status: 404})()
			d := previewTestDeps(t)
			writeDraftState(t, &d)
			deps := runningDraftLease(t, d.stateDir, d.rt.HQ.Origin, true)
			pool := func(id, name string) platform.ServiceStack {
				s := swarmPoolService(id, name, "ACTIVE")
				s.SubdomainAccess, s.Ports = true, []platform.Port{{Port: 9003, HTTPSupport: true}}
				return s
			}
			mock, ok := deps.Client.(*platform.Mock)
			if !ok {
				t.Fatalf("deps.Client is %T, want *platform.Mock", deps.Client)
			}
			web := pool("svc-web", "webpool")
			mock.WithServices([]platform.ServiceStack{pool("svc-pool", "devpool"), web}).WithService(nil).
				WithServiceEnv(web.ID, []platform.ServiceEnvVar{{Key: "API_TOKEN", Content: leaseTestToken, Sensitive: true}})
			writeContractLeaseRecord(t, d.stateDir, web.Name, web.ID, "c-w", 2, tc.branch, d.rt.HQ.Origin+"/git/org/app/web", "", &hq.RepoRef{AppID: "app", Repo: "web"})
			if err := workflow.WriteServiceMeta(d.stateDir, &workflow.ServiceMeta{Hostname: web.Name, DevPool: &workflow.DevPoolRef{ServiceID: web.ID}, HQ: &workflow.HQRepoRef{AppID: "app", Repo: "web"}}); err != nil {
				t.Fatal(err)
			}
			deps.GitRelay = func(context.Context, string, ...string) ([]byte, error) {
				return []byte(hqtest.PreviewHead + "\trefs/heads/feature\n"), nil
			}
			doer := checkLogDoer(func(req *http.Request) (*http.Response, error) {
				if req.Method+" "+req.URL.Path == "GET /api/mate/changes" {
					return previewTestAnswer(`{"change":` + recordedOpenChange(t, "draft.ready") + `}`), nil
				}
				return nil, fmt.Errorf("unexpected change request %s %s", req.Method, req.URL.Path)
			})
			result, _, err := handleDescribeChange(t.Context(), doer, deps, d.rt, serverWork{}, WorkflowInput{Action: actionDescribeChange, Service: "devpool-3",
				Description: "The guestbook keeps each line.", Shoot: []DraftShot{{Path: "/owner", Caption: "The owner's list"}}})
			if err != nil || result == nil {
				t.Fatalf("describe result = %v, %v", result, err)
			}
			body := resultText(t, result)
			if !result.IsError || !strings.Contains(body, `asked for service=\"devpool-3\"`) {
				t.Errorf("describe = %s, want a refusal naming the copy asked", body)
			}
			if got := strings.Contains(body, `call again with service=\"webpool-2\" (https://webpool-abc1-9003`); got != tc.named {
				t.Errorf("describe = %s, names webpool-2: %v, want %v", body, got, tc.named)
			}
		})
	}
}

// witness: internal/tools/hq_change_description.go | workcopy.atPushed = head == pushed && !dirty → workcopy.atPushed = !dirty
func TestDescribe_HCShootPushed_ADevServiceAtTheDraftsPushedHeadServesItOnAnyBranch(t *testing.T) {
	// non-parallel: overrides the ops browser runner.
	const other = "dddddddddddddddddddddddddddddddddddddddd"
	const draft = "https://apidev-abc1-3000.prg1.zerops.app"
	img := image.NewRGBA(image.Rect(0, 0, 1280, 720))
	var shot bytes.Buffer
	if err := png.Encode(&shot, img); err != nil {
		t.Fatalf("encode test PNG: %v", err)
	}
	for _, tc := range []struct {
		name   string
		head   string
		dirty  bool
		served bool
	}{
		{name: "main at the Draft's pushed head is pictured", head: hqtest.PreviewHead, served: true},
		{name: "main at another commit refuses", head: other},
		{name: "main at the pushed head with uncommitted work refuses", head: hqtest.PreviewHead, dirty: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &draftPageRunner{png: shot.Bytes(), status: 200}
			defer ops.OverrideBrowserRunnerForTest(runner)()
			d := previewTestDeps(t)
			writeDraftState(t, &d)
			apidev := platform.ServiceStack{ID: "svc-apidev", Name: "apidev", ProjectID: "project", Status: platform.ReadServiceStatus("ACTIVE"),
				SubdomainAccess: true, Ports: []platform.Port{{Port: 3000, HTTPSupport: true}}}
			client := platform.NewMock().WithProject(&platform.Project{ID: "project", SubdomainHost: "abc1.prg1.zerops.app"}).
				WithServices([]platform.ServiceStack{apidev}).WithService(&apidev)
			status := "clean"
			if tc.dirty {
				status = "dirty"
			}
			ssh := &leaseStubSSH{fn: func(command string) ([]byte, error) {
				switch {
				case strings.Contains(command, "checkout-head:"):
					return []byte("checkout-head:" + tc.head + "\ncheckout-branch:main\ncheckout-" + status + "\n"), nil
				case strings.Contains(command, "zcp-devsup ctl status --json"):
					return []byte("{}\n@@zcp-devsup version 0\n" +
						`{"format":1,"servers":{"web":{"status":"running"}}}` + "\n@@zcp-devsup status 0\n@@zcp-devsup listen 0\n" +
						`{"version":1,"servers":[{"name":"web","port":3000,"command":"npm run dev"}]}` + "\n@@zcp-devsup declaration 0\n"), nil
				}
				return nil, fmt.Errorf("unexpected command %s", command)
			}}
			relay := func(_ context.Context, alias string, args ...string) ([]byte, error) {
				if alias != "apidev" || strings.Join(args, " ") != "ls-remote origin refs/heads/feature" {
					return nil, fmt.Errorf("unexpected relay %s %v", alias, args)
				}
				return []byte(hqtest.PreviewHead + "\trefs/heads/feature\n"), nil
			}
			deps := ops.LeaseDeps{Client: client, ProjectID: "project", StateDir: d.stateDir, SSH: ssh, GitRelay: relay}
			input := WorkflowInput{Action: actionDescribeChange, Service: "apidev", Branch: "feature", Description: "The guestbook keeps each visitor's line.",
				Shoot: []DraftShot{{Path: "/guestbook", Caption: "The guestbook with two lines"}}}
			var edit hq.ChangeEdit
			doer := checkLogDoer(func(req *http.Request) (*http.Response, error) {
				switch req.Method + " " + req.URL.Path {
				case "GET /api/mate/changes":
					return previewTestAnswer(`{"change":` + recordedOpenChange(t, "draft.ready") + `}`), nil
				case "POST /api/mate/changes/7/attachments":
					answer := previewTestAnswer(`{"id":"att-1","path":"/api/apps/app/changes/7/attachments/att-1"}`)
					return answer, nil
				case "PATCH /api/mate/changes/7":
					if err := json.NewDecoder(req.Body).Decode(&edit); err != nil {
						return nil, fmt.Errorf("decode description: %w", err)
					}
					answer := previewTestAnswer(hqtest.Change(t, "edit.working"))
					return answer, nil
				}
				t.Errorf("unexpected %s %s", req.Method, req.URL.Path)
				return nil, fmt.Errorf("unexpected change request %s", req.Method)
			})
			result, _, err := handleDescribeChange(t.Context(), doer, deps, d.rt, serverWork{}, input)
			if err != nil || result == nil {
				t.Fatalf("describe result = %v, %v", result, err)
			}
			body := resultText(t, result)
			if !tc.served {
				var wire ErrorWire
				if err := json.Unmarshal([]byte(body), &wire); err != nil {
					t.Fatal(err)
				}
				if !result.IsError || wire.Code != platform.ErrPrerequisiteMissing || !strings.Contains(wire.Error, `apidev holds "main"`) ||
					edit.Body != nil || len(runner.opened) != 0 {
					t.Fatalf("describe result = %s, edit = %+v, opened %v; want a refusal saying apidev holds main, nothing written or pictured", body, edit, runner.opened)
				}
				return
			}
			if result.IsError || edit.Body == nil || !strings.Contains(*edit.Body, `<img alt="The guestbook with two lines"`) {
				t.Fatalf("describe result = %s, edit = %+v; want the page pictured in the description", body, edit)
			}
			if len(runner.opened) != 1 || runner.opened[0] != draft+"/guestbook" {
				t.Errorf("the browser opened %v, want %s/guestbook", runner.opened, draft)
			}
			if strings.Contains(body, "holds") {
				t.Errorf("describe result = %s; a copy at the Draft's head holds no other branch's work", body)
			}
		})
	}
}

// startingSSH is a lease's container whose dev server web is starting: its
// supervisor answers `ctl version` with capabilities, and `ctl wait` answers
// with the server running once it came (started), after which status reads
// running too. moveTo is the head the checkout holds after the wait.
type startingSSH struct {
	mu           sync.Mutex
	capabilities string
	started      bool
	waited       int
	moveTo       string
	// api adds a second server, worker, on the same port, starting until the
	// wait and running after it, while web follows started.
	api bool
	// readyAt is the status read from which web runs without a wait.
	readyAt, reads int
}

func (s *startingSSH) ExecSSH(_ context.Context, _, command string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	status := "starting"
	if s.waited > 0 && s.started || s.readyAt > 0 && s.reads >= s.readyAt {
		status = "running"
	}
	servers := `"web":{"status":"` + status + `","previewPort":9003}`
	if s.api {
		api := "starting"
		if s.waited > 0 {
			api = "running"
		}
		servers += `,"worker":{"status":"` + api + `","previewPort":9003}`
	}
	server := `{"format":1,"servers":{` + servers + `}}`
	switch {
	case strings.Contains(command, "zcp-devsup ctl status --json"):
		s.reads++
		if s.readyAt > 0 && s.reads >= s.readyAt {
			server = `{"format":1,"servers":{"web":{"status":"running","previewPort":9003}}}`
		}
		return []byte(`{"version":"1.0","formats":[1],"capabilities":` + s.capabilities + "}\n@@zcp-devsup version 0\n" +
			server + "\n@@zcp-devsup status 0\n@@zcp-devsup declaration 1\n"), nil
	case strings.Contains(command, "'wait' 'web'"):
		s.waited++
		if s.started {
			server = `{"format":1,"servers":{"web":{"status":"running","previewPort":9003}}}`
		}
		return []byte(server + "\n@@zcp-devsup ctl 0\n"), nil
	case strings.Contains(command, "checkout-head:"):
		head := hqtest.PreviewHead
		if s.waited > 0 && s.moveTo != "" {
			head = s.moveTo
		}
		return []byte("checkout-head:" + head + "\ncheckout-branch:feature\ncheckout-clean"), nil
	}
	return nil, fmt.Errorf("startingSSH: unexpected command %s", command)
}

func (s *startingSSH) ExecSSHStdin(ctx context.Context, host, command string, _ []byte) ([]byte, error) {
	return s.ExecSSH(ctx, host, command)
}

// HC-SHOOT-START — a describe whose Draft's dev server is starting waits for
// it through the supervisor's own wait when `ctl version` lists wait, checks
// the copy again and pictures the started page; an older supervisor, a copy
// moved meanwhile or a server that did not come refuses, saying which.
// witness: internal/tools/hq_change_shoot.go | 		urls, started, why = awaitDraftStart(ctx, deps, copies) → 		urls, started, why = nil, "", ""
// witness: internal/tools/hq_change_shoot.go | 		if ds == nil || !ds.Supervisor.Supports(devsup.CapabilityWait) { → 		if ds == nil {
// witness: internal/tools/hq_change_shoot.go | 		if !one.stillAt(ctx, deps.SSH) { → 		if false {
// witness: internal/tools/hq_change_shoot.go | 			if urls := runningDraftURLs(servers[i : i+1]); len(urls) > 0 { → 			if urls := runningDraftURLs(servers); len(urls) > 0 {
// witness: internal/tools/hq_change_shoot.go | 			return urls, "", "" // it came between the first read and this one → 			_ = urls
func TestDescribe_HCShootStart_AStartingDevServerIsWaitedForThenPictured(t *testing.T) {
	// non-parallel: overrides the ops browser runner.
	for _, tc := range []struct {
		name, capabilities, moveTo string
		started, api               bool
		waits, readyAt             int
		refusal                    string
	}{
		{name: "a wait-capable supervisor's server that starts is pictured", capabilities: `["wait"]`, started: true, waits: 1},
		{name: "an older supervisor is sent no wait", capabilities: `[]`, started: true, refusal: "no dev server of devpool-3 runs with an address"},
		{name: "a copy moved while its server started is not pictured", capabilities: `["wait"]`, started: true, waits: 1,
			moveTo: "1111111111111111111111111111111111111111", refusal: "no longer holds feature at the described head"},
		{name: "a server still starting after the wait is not pictured", capabilities: `["wait"]`, waits: 1, refusal: "is still starting after the wait"},
		{name: "another server that came during the wait is not pictured", capabilities: `["wait"]`, api: true, waits: 1, refusal: "web is still starting after the wait"},
		{name: "a server that came between the reads is pictured without a wait", capabilities: `["wait"]`, readyAt: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ssh := &startingSSH{capabilities: tc.capabilities, started: tc.started, moveTo: tc.moveTo, api: tc.api, readyAt: tc.readyAt}
			body, isErr, runner := shootWith(t, ssh, DraftShot{Path: "/guestbook", Caption: "The guestbook"}, "")
			if ssh.waited != tc.waits {
				t.Errorf("ctl wait sent %d times, want %d", ssh.waited, tc.waits)
			}
			if tc.refusal != "" {
				if !isErr || !strings.Contains(body, tc.refusal) || len(runner.opened) != 0 {
					t.Fatalf("describe = %s, opened %v; want a refusal saying %q", body, runner.opened, tc.refusal)
				}
				return
			}
			if tc.waits == 0 {
				if isErr || len(runner.opened) != 1 || strings.Contains(body, "zcp waited") {
					t.Fatalf("describe = %s, opened %v; want the page pictured with no wait", body, runner.opened)
				}
				return
			}
			if isErr || len(runner.opened) != 1 || !strings.Contains(body, "zcp waited") || !strings.Contains(body, "devpool-3's dev server web to start") {
				t.Fatalf("describe = %s, opened %v; want the started page pictured and the wait named", body, runner.opened)
			}
		})
	}
}

// HC-SHOOT-AWAITED — the answer says what zcp waited for before each picture:
// the page's load and in-frame images, and the caller's waitFor text or that
// the app's own content went unchecked; a waitFor the page never shows
// refuses the describe naming it, and a page that did not open, or answered a
// server error, refuses as that.
// witness: internal/ops/browser_shoot.go | 		if why := unansweredStep(step); why != "" { → 		if why := unansweredStep(step); why != "" && false {
// witness: internal/ops/browser_shoot.go | 		awaited += "; the app's own content unchecked" → 		awaited += ""
// witness: internal/ops/browser_shoot.go | 			return nil, fmt.Errorf("it did not show %q within %s", waitFor, browserShotWaitForTimeout) → 			continue
// witness: internal/ops/browser_shoot.go | 	commands = append(commands, browserShotImagesWait) → 	commands = append(commands, browserShotStatusProbe)
func TestDescribe_HCShootAwaited_TheAnswerSaysWhatThePictureWaitedFor(t *testing.T) {
	// non-parallel: overrides the ops browser runner.
	for _, tc := range []struct {
		name, waitFor, absent, want string
		refused                     bool
		page                        func(*draftPageRunner)
	}{
		{name: "no waitFor leaves the app's content unchecked", want: "after the page's load and its in-frame images; the app's own content unchecked"},
		{name: "a waitFor the page shows is named", waitFor: "Two lines", want: `after the page's load and its in-frame images and \"Two lines\"`},
		{name: "a waitFor the page never shows refuses", waitFor: "Two lines", absent: "Two lines", want: `did not show \"Two lines\" within 20s`, refused: true},
		{name: "a page that went to an error page during the waits refuses", page: func(r *draftPageRunner) { r.lateStatus = 404 }, want: "HTTP 404", refused: true},
		{name: "a waitFor on a page that answered a server error refuses as that error", waitFor: "Two lines", page: func(r *draftPageRunner) { r.serverError = 502 }, want: "the page answered HTTP 502", refused: true},
		{name: "a waitFor on a page the browser could not open refuses as that", waitFor: "Two lines", absent: "Two lines", page: func(r *draftPageRunner) { r.openError = "net::ERR_NAME_NOT_RESOLVED" }, want: "could not open it: net::ERR_NAME_NOT_RESOLVED", refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ssh := &startingSSH{capabilities: `["wait"]`, started: true, waited: 1}
			body, isErr, _ := shootWith(t, ssh, DraftShot{Path: "/guestbook", Caption: "The guestbook", WaitFor: tc.waitFor}, tc.absent, tc.page)
			if isErr != tc.refused || !strings.Contains(body, tc.want) {
				t.Fatalf("describe = %s (refused %t), want it to say %q", body, isErr, tc.want)
			}
		})
	}
}

// witness: internal/ops/browser_shoot.go | 			if why := shotDocumentFailure(result); why != "" { → 			if why := shotDocumentFailure(result); why != "" && false {
// witness: internal/ops/browser.go | 			caller = append(caller, false) → 			caller = append(caller, true)
func TestDescribe_HCShootStatus_MissingTextReportsThePageErrorFirst(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   string
	}{
		{404, "the page answered HTTP 404"},
		{200, `did not show \"Two lines\" within 20s`},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			ssh := &startingSSH{capabilities: `["wait"]`, started: true, waited: 1}
			shot := DraftShot{Path: "/guestbook", Caption: "The guestbook", WaitFor: "Two lines"}
			body, isErr, _ := shootWith(t, ssh, shot, shot.WaitFor, func(r *draftPageRunner) { r.status = tc.status })
			if !isErr || !strings.Contains(body, tc.want) {
				t.Fatalf("describe = %s (refused %t), want a refusal saying %q", body, isErr, tc.want)
			}
		})
	}
}

// shootWith describes the Draft of the lease devpool-3, whose container is
// ssh, with one page to picture, and answers the result's text, whether it
// was refused, and the browser that took it.
func shootWith(t *testing.T, ssh ops.SSHDeployer, shot DraftShot, absent string, set ...func(*draftPageRunner)) (string, bool, *draftPageRunner) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 1280, 720))
	var png1 bytes.Buffer
	if err := png.Encode(&png1, img); err != nil {
		t.Fatalf("encode test PNG: %v", err)
	}
	runner := &draftPageRunner{png: png1.Bytes(), status: 200, absent: absent}
	for _, with := range set {
		if with != nil {
			with(runner)
		}
	}
	t.Cleanup(ops.OverrideBrowserRunnerForTest(runner))
	d := previewTestDeps(t)
	writeDraftState(t, &d)
	deps := runningDraftLease(t, d.stateDir, d.rt.HQ.Origin, true)
	deps.SSH = ssh
	deps.GitRelay = func(context.Context, string, ...string) ([]byte, error) {
		return []byte(hqtest.PreviewHead + "\trefs/heads/feature\n"), nil
	}
	input := WorkflowInput{Action: actionDescribeChange, Service: "devpool-3", Description: "The guestbook keeps each line.", Shoot: []DraftShot{shot}}
	doer := checkLogDoer(func(req *http.Request) (*http.Response, error) {
		switch req.Method + " " + req.URL.Path {
		case "GET /api/mate/changes":
			return previewTestAnswer(`{"change":` + recordedOpenChange(t, "draft.ready") + `}`), nil
		case "POST /api/mate/changes/7/attachments":
			return previewTestAnswer(`{"id":"att-1","path":"/api/apps/app/changes/7/attachments/att-1"}`), nil
		case "PATCH /api/mate/changes/7":
			return previewTestAnswer(hqtest.Change(t, "edit.working")), nil
		}
		return nil, fmt.Errorf("unexpected change request %s %s", req.Method, req.URL.Path)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	result, _, err := handleDescribeChange(ctx, doer, deps, d.rt, serverWork{}, input)
	if err != nil || result == nil {
		t.Fatalf("describe result = %v, %v", result, err)
	}
	return resultText(t, result), result.IsError, runner
}
