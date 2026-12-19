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
}

func (*draftPageRunner) LookPath() (string, error) { return "/fake/agent-browser", nil }
func (*draftPageRunner) Acquire(context.Context, string) (ops.BrowserTurn, error) {
	return ops.BrowserTurn{Release: func(bool) (string, error) { return "", nil }}, nil
}

func (r *draftPageRunner) Run(_ context.Context, stdin string, _ time.Duration, _ []bool) (string, string, bool, error) {
	var batch [][]string
	if err := json.Unmarshal([]byte(stdin), &batch); err != nil {
		return "", "", false, fmt.Errorf("draftPageRunner: parse stdin: %w", err)
	}
	out := make([]map[string]any, 0, len(batch))
	for _, cmd := range batch {
		result := map[string]any{}
		switch cmd[0] {
		case "open":
			r.opened = append(r.opened, cmd[len(cmd)-1])
		case "eval":
			result["result"] = r.status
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
		{name: "no copy serves the Draft", status: 200, refusal: []string{"No copy serves the Draft"}},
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
		if !result.IsError || len(runner.opened) != 0 || !strings.Contains(body, "No copy serves the Draft") {
			t.Fatalf("describe = %s, opened %v; want no copy serving the Draft", body, runner.opened)
		}
		return
	}
	if result.IsError || len(runner.opened) != 1 || runner.opened[0] != draft+"/owner" {
		t.Fatalf("describe = %s, opened %v; want %s/owner pictured", body, runner.opened, draft)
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
