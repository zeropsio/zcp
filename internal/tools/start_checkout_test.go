package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// startLab is a Mate whose new app "app" with the part "site" is being
// started by a call of a conversation that is handed messages.
type startLab struct {
	*newPartLab
	calls  *HandedCalls
	unread string
	path   string
	pushes chan struct{}
}

const startImport = "proc-import-db"

func newStartLab(t *testing.T) *startLab {
	t.Helper()
	lab := newNewPartLabOn(t, false, nil)
	base := t.TempDir()
	l := &startLab{newPartLab: lab, unread: filepath.Join(t.TempDir(), "serving.unread"), path: filepath.Join(base, "app-code"), pushes: make(chan struct{})}
	writeUnread(t, l.unread, "")
	lab.hq.lands = true
	l.calls = &HandedCalls{Unread: l.unread, CodeBase: base}
	lab.birth.status = func() (*workflow.BootstrapResponse, error) {
		return &workflow.BootstrapResponse{Kind: "session-active", SessionID: "s1", Intent: "a site", Progress: workflow.BootstrapProgress{Total: 3, Completed: 0}}, nil
	}
	return l
}

func (l *startLab) ctx() context.Context {
	return context.WithValue(l.t.Context(), handedCallsKey{}, l.calls)
}

// call is one tool call of the conversation: its answer's text.
func (l *startLab) call(run func(context.Context) *mcp.CallToolResult) (text string, failed bool) {
	l.t.Helper()
	result, err := l.calls.handBack(l.ctx(), true, func(ctx context.Context) (mcp.Result, error) { return run(ctx), nil })
	if err != nil {
		l.t.Fatal(err)
	}
	answer, ok := result.(*mcp.CallToolResult)
	if !ok {
		l.t.Fatalf("the call answered %T", result)
	}
	return getTextContent(l.t, answer), answer.IsError
}

// birthCall is the plan's whole birth, held at a database Zerops creates.
func (l *startLab) birthCall() (text string, failed bool) {
	l.t.Helper()
	l.process(platform.ProcessStatusRunning)
	l.mock.WithPushes(l.pushes).WithImportResult(&platform.ImportResult{ServiceStacks: []platform.ImportedServiceStack{
		{ID: "svc-db", Name: "db", Processes: []platform.Process{{ID: startImport, ActionName: "stack.create", Status: platform.ProcessStatusPending}}},
	}})
	deps := []workflow.Dependency{{Hostname: "db", Type: "postgresql@18", Mode: "NON_HA", Resolution: workflow.ResolutionCreate}}
	return l.call(func(ctx context.Context) *mcp.CallToolResult {
		if _, err := l.birth.ensurePooledParts(ctx, l.parts, deps, "app", nil); err != nil {
			return convertError(err)
		}
		return jsonResult("stood")
	})
}

func (l *startLab) process(status string) {
	l.mock.WithProcess(&platform.Process{ID: startImport, ActionName: "stack.create", Status: status})
}

// failImport has Zerops end the database's creation as failed.
func (l *startLab) failImport() {
	l.t.Helper()
	over := l.calls.start.Load().call.done
	l.process(platform.ProcessStatusFailed)
	select {
	case l.pushes <- struct{}{}:
	case <-over: // its first read came after the failure and needed no push
	case <-time.After(10 * time.Second):
		l.t.Fatal("nobody follows the start that answered early")
	}
	<-over
}

// started is a start that answered early and then stood.
func (l *startLab) started() {
	l.t.Helper()
	text, failed := l.call(func(ctx context.Context) *mcp.CallToolResult {
		hqc := l.client()
		if err := l.birth.seedOrCheckMain(ctx, hqc, labApp, "app", l.parts, nil); err != nil {
			return convertError(err)
		}
		l.birth.handOver(ctx, hqc, labApp, "app", l.parts, l.importing())
		return jsonResult(map[string]any{"sessionId": "s1", "message": "stood", "envelope": map[string]any{}})
	})
	if failed || !strings.Contains(text, l.path) {
		l.t.Fatalf("the start answered %s, want its checkout", text)
	}
	<-l.calls.start.Load().call.done
}

func (l *startLab) importing() []ops.ImportProcessOutput {
	return []ops.ImportProcessOutput{{ProcessID: startImport, ActionName: "stack.create", Status: "PENDING", Service: "sitepool"}}
}

func (l *startLab) client() hq.Client {
	l.t.Helper()
	hqc, err := hq.Open(l.hq.client(), l.birth.d.identity())
	if err != nil {
		l.t.Fatal(err)
	}
	return hqc
}

// stood records the parts' services as the finished bootstrap does.
func (l *startLab) stood() {
	l.t.Helper()
	if err := workflow.WriteServiceMeta(l.stateDir, &workflow.ServiceMeta{Hostname: "sitepool", Mode: topology.PlanModeStandard,
		Stages: []topology.StageRef{{Hostname: "sitestage"}}, BootstrapSession: "s1", BootstrappedAt: "2026-12-24"}); err != nil {
		l.t.Fatal(err)
	}
}

// writes puts files in the checkout, as the agent does.
func (l *startLab) writes(files map[string]string) {
	l.t.Helper()
	for name, body := range files {
		path := filepath.Join(l.path, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			l.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			l.t.Fatal(err)
		}
	}
}

// acquire is the tool's acquire of the part's pool as far as the files go: a
// lab has no orchestrator, so one that reached the containers panics.
func (l *startLab) acquire(branch string) (text string, failed bool) {
	l.t.Helper()
	result, _, err := acquireLease(l.ctx(), ops.LeaseDeps{StateDir: l.stateDir}, l.hq.client(), l.rt, serverWork{}, nil, LeaseInput{Action: "acquire", Pool: "sitepool", Branch: branch}, nil)
	if err != nil {
		l.t.Fatal(err)
	}
	return getTextContent(l.t, result), result.IsError
}

func (l *startLab) made() bool {
	info, err := os.Lstat(l.path)
	return err == nil && info.IsDir()
}

// witness: internal/tools/start_checkout.go | ProcessID: p.ProcessID, Action: p.ActionName → ProcessID: p.ServiceID, Action: p.ActionName
// witness: internal/tools/handback.go | own = answer → own = nil
// witness: internal/tools/start_checkout.go | early := s.early → early := startedEarly{Processes: s.early.Processes}
// witness: internal/tools/start_checkout.go | early.Message = rows + → _ = rows +
// witness: internal/tools/start_checkout.go | notes.read(b.setups, stages, func(hostname string) string { return types[hostname] }) → _, _ = stages, types
func TestStartCheckout_WBEarly_AnswersWithACheckoutWhileZeropsMakesTheContainers(t *testing.T) {
	statusFile := filepath.Join(t.TempDir(), "status.json")
	t.Setenv(mate.EnvStatusFile, statusFile)
	l := newStartLab(t)
	text, failed := l.birthCall()
	var early startedEarly
	if err := json.Unmarshal([]byte(text), &early); err != nil || failed {
		t.Fatalf("the start answered %s: %v", text, err)
	}
	if !early.HandedBack || early.SessionID != "s1" || early.Progress.Total != 3 || early.Checkout != l.path || len(early.Processes) != 1 || early.Processes[0].ProcessID != startImport {
		t.Errorf("early answer %+v", early)
	}
	for _, want := range []string{"sitepool", "Install, build and run nothing there", "action=\"acquire\"", "site runs in several containers", topology.SharedRows + ", messages to other open pages"} {
		if !strings.Contains(early.Message+early.NextActions, want) {
			t.Errorf("the early answer does not say %q: %s", want, text)
		}
	}
	if !l.made() || l.calls.start.Load().call.over() {
		t.Error("want a checkout there while the start goes on")
	}
	if again := workflowHeldByStart(l.ctx(), l.mock, WorkflowInput{Action: "status"}, l.rt); again == nil || getTextContent(t, again) != text {
		t.Errorf("a status meanwhile answered %v, want the start's own answer", again)
	}
	if err := mate.UpdateStandup(statusFile, func(st *mate.StandupStatus) {
		*st = runningPooledStandup()
		st.Verdict.Rows = []mate.StandupRow{{Hostname: "sitestage", State: mate.RowBuilding}}
	}); err != nil {
		t.Fatal(err)
	}
	again := workflowHeldByStart(l.ctx(), l.mock, WorkflowInput{Action: "status"}, l.rt)
	if said := getTextContent(t, again); !strings.Contains(said, "sitestage building") || !strings.Contains(said, l.path) {
		t.Errorf("a status during the builds answered %s, want them named", said)
	}
	l.failImport()
}

// witness: internal/tools/start_checkout.go | goWords = goToolchainWords(b.goRelease(ctx)) → _ = b.goRelease
func TestStartCheckout_WBGo_NamesTheGoReleaseItsContainerCompiles(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, devType, release string
		said                   bool
	}{
		{"a Go part", "ubuntu/go@1", "go1.27.5", true},
		{"a Go part, release not read", "ubuntu/go@1", "", false},
		{"a Node part", "ubuntu/nodejs@22", "go1.27.5", false},
	} {
		l := newStartLab(t)
		l.parts[0].devType = tc.devType
		l.birth.goRelease = func(context.Context) string { return tc.release }
		text, _ := l.birthCall()
		if got := strings.Contains(text, "toolchain go1.27.5"); got != tc.said || strings.Contains(text, "Go: ") != tc.said {
			t.Errorf("%s: names the release = %t, want %t: %s", tc.name, got, tc.said, text)
		}
		l.failImport()
	}
}

// witness: internal/tools/start_checkout.go | !b.seeded || → false ||
// witness: internal/tools/start_checkout.go | b.draft != nil || → false ||
// witness: internal/tools/start_checkout.go | len(processes) == 0 || → false ||
// witness: internal/tools/start_checkout.go | return strings.Contains(p.devType, "php") → return false
// witness: internal/tools/handback.go | if _, call := req.(*mcp.CallToolRequest); follow && (h.Unread == "" || !call) { → if _, call := req.(*mcp.CallToolRequest); follow && !call {
func TestStartCheckout_WBAtEnd_EveryOtherStartAnswersAtItsEnd(t *testing.T) {
	t.Parallel()
	l := newStartLab(t)
	hqc := l.client()
	if err := l.birth.seedOrCheckMain(t.Context(), hqc, labApp, "app", l.parts, nil); err != nil {
		t.Fatal(err)
	}
	php := []pooledPlanPart{l.parts[0]}
	php[0].devType = "php-nginx@8.4"
	for name, tc := range map[string]struct {
		change func(*pooledBirth)
		parts  []pooledPlanPart
		none   bool
	}{
		"main holds other code": {change: func(b *pooledBirth) { b.seeded = false }, parts: l.parts},
		"on a Draft":            {change: func(b *pooledBirth) { b.draft = &planDraft{} }, parts: l.parts},
		"a PHP part":            {change: func(*pooledBirth) {}, parts: php},
		"nothing made":          {change: func(*pooledBirth) {}, parts: l.parts, none: true},
	} {
		birth := *l.birth
		tc.change(&birth)
		processes := l.importing()
		if tc.none {
			processes = nil
			// HandOver also refuses an empty process list, after a checkout
			// would already have been made and then removed.
			birth.status = func() (*workflow.BootstrapResponse, error) {
				t.Error("a start with no imports asked for a bootstrap for an early answer")
				return nil, errors.New("no import")
			}
		}
		text, _ := l.call(func(ctx context.Context) *mcp.CallToolResult {
			birth.handOver(ctx, hqc, labApp, "app", tc.parts, processes)
			return jsonResult("the end")
		})
		if !strings.Contains(text, "the end") || l.made() || l.calls.start.Load() != nil {
			t.Errorf("%s: answered %s, checkout there = %t", name, text, l.made())
		}
	}
	quiet := &HandedCalls{CodeBase: l.calls.CodeBase}
	if _, err := quiet.Middleware(func(ctx context.Context, _ string, _ mcp.Request) (mcp.Result, error) {
		if ops.CanHandOver(ctx) {
			t.Error("a start nobody hands messages may answer early")
		}
		return jsonResult("the end"), nil
	})(t.Context(), "tools/call", &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: "zerops_workflow"}}); err != nil {
		t.Fatal(err)
	}
}

// witness: internal/tools/handback.go | if !claim() { → if claim() && false {
// witness: internal/tools/start_checkout.go | _ = os.RemoveAll(files.Path) → _ = files.Path
func TestStartCheckout_WBWrote_ACutStartLeavesNoCheckout(t *testing.T) {
	t.Parallel()
	l := newStartLab(t)
	hqc := l.client()
	if err := l.birth.seedOrCheckMain(t.Context(), hqc, labApp, "app", l.parts, nil); err != nil {
		t.Fatal(err)
	}
	cut, ended := make(chan struct{}), make(chan struct{})
	text, _ := l.call(func(ctx context.Context) *mcp.CallToolResult {
		defer close(ended)
		ops.TellStarted(ctx, ops.StartedProcess{ProcessID: startImport})
		writeUnread(t, l.unread, "message-1")
		<-cut
		l.birth.handOver(ctx, hqc, labApp, "app", l.parts, l.importing())
		return jsonResult("the end")
	})
	close(cut)
	<-ended
	if !strings.Contains(text, "The person wrote") || strings.Contains(text, l.path) {
		t.Errorf("the cut start answered %s", text)
	}
	if _, kept := startCheckoutFor(l.stateDir, []string{"sitepool"}); kept || l.made() || l.calls.start.Load() != nil {
		t.Error("a checkout nobody was told of is left")
	}
}

// witness: internal/tools/start_checkout.go | if s.failed() && s.tell() { → if s.failed() {
// witness: internal/tools/start_checkout.go | return withFields(text, s.files.stay(), → return withFields(text, "",
// witness: internal/tools/start_checkout.go | if over && startsMatePlan(input, rt) { → if !over && startsMatePlan(input, rt) {
func TestStartCheckout_WBFailed_TheNextCallTellsTheFailureOnce(t *testing.T) {
	t.Parallel()
	l := newStartLab(t)
	if text, failed := l.birthCall(); failed {
		t.Fatalf("the start answered %s", text)
	}
	l.writes(map[string]string{"server.js": "ok\n"})
	l.failImport()
	text, failed := l.acquire("kanban")
	for _, want := range []string{"did not finish creating", "What you wrote stays in " + l.path, "\"start\":{\"failed\":true,\"sessionId\":\"s1\"}"} {
		if !failed || !strings.Contains(text, want) {
			t.Errorf("the acquire answered %s, want an error with %q", text, want)
		}
	}
	if text, _ = l.acquire("kanban"); strings.Contains(text, "did not finish creating") || !strings.Contains(text, "Send the same start again") {
		t.Errorf("the second acquire answered %s, want the way on without the failure again", text)
	}
	if held := workflowHeldByStart(l.ctx(), l.mock, WorkflowInput{Action: "start", Workflow: workflowBootstrap}, l.rt); held != nil || l.calls.start.Load() != nil {
		t.Errorf("the same start again is held: %v", held)
	}
	if !l.made() {
		t.Error("the files are gone")
	}
}

// witness: internal/tools/start_checkout.go | case <-wait.Done(): → case <-ctx.Done():
func TestStartCheckout_WBHeld_AWaitingCallIsLetGoWhenThePersonWrites(t *testing.T) {
	t.Parallel()
	l := newStartLab(t)
	if text, failed := l.birthCall(); failed {
		t.Fatalf("the start answered %s", text)
	}
	writeUnread(t, l.unread, "message-1")
	answered := make(chan string, 1)
	go func() {
		text, _ := l.acquire("kanban")
		answered <- text
	}()
	select {
	case text := <-answered:
		if !strings.Contains(text, "The person wrote") || !strings.Contains(text, "send this same call again") {
			t.Errorf("the acquire answered %s", text)
		}
	case <-time.After(10 * time.Second):
		t.Error("the acquire still holds after the person wrote")
	}
	l.failImport()
	if text, failed := l.acquire("kanban"); !failed || !strings.Contains(text, "did not finish creating") {
		t.Errorf("the same call again answered %s, want the start's end", text)
	}
}

// witness: internal/tools/handback.go | s.tell() → s.failed()
// witness: internal/tools/start_checkout.go | delete(end, "envelope") → delete(end, "")
func TestStartCheckout_WBWait_TheEndComesOnce(t *testing.T) {
	t.Parallel()
	l := newStartLab(t)
	l.started()
	s := l.calls.start.Load()
	end := string(l.calls.startEnd())
	if !strings.Contains(end, "\"message\":\"stood\"") || strings.Contains(end, "envelope") {
		t.Errorf("the acquire carries %s, want the start's end without its envelope", end)
	}
	s.told.Store(false)
	waited := waitWithHanded(l.ctx(), &ops.WaitResult{Settled: true, Processes: []ops.ProcessStatusResult{{ProcessID: startImport}}})
	if text := getTextContent(t, waited); !strings.Contains(text, "stood") {
		t.Errorf("the wait answered %s, want the start's end", text)
	}
	if again := l.calls.startEnd(); again != nil {
		t.Errorf("the acquire repeats %s", again)
	}
}

// witness: internal/topology/not_committed.go | "**/.env", → "**/.environment",
// witness: internal/topology/not_committed.go | if files == "" { → if files != "-" {
// witness: internal/tools/start_checkout.go | if err := os.Symlink(mount, j.files.Path); err != nil { → if err := os.Symlink(kept, j.files.Path); err != nil {
// witness: internal/tools/start_checkout.go | checkout.Push(ctx, join.head, branch) → checkout.Push(ctx, join.head, "other")
func TestStartCheckout_WBJoin_TheFilesGoToTheBranchAndTheLeaseTakesTheirPlace(t *testing.T) {
	t.Parallel()
	l := newStartLab(t)
	l.started()
	l.stood()
	l.writes(map[string]string{"src/server.js": "ok\n", ".env": "KEY=1\n", "certs/web.pem": "-----BEGIN " + "PRIVATE KEY-----\nx\n", "certs/ca.pem": "-----BEGIN CERTIFICATE-----\nx\n", "node_modules/x/index.js": "x\n"})
	l.hq.git(t.Context(), l.path, "config", "status.showUntrackedFiles", "no")
	l.writes(map[string]string{"zerops.yaml": "zerops: # mine\n"})
	l.hq.git(t.Context(), l.path, "update-index", "--assume-unchanged", "zerops.yaml")
	join, refused := joinStart(l.ctx(), l.stateDir, l.hq.client(), l.rt, []string{"sitepool"}, "kanban")
	if refused != nil || join == nil {
		t.Fatalf("the join answered %v", refused)
	}
	if l.refHead("app", "refs/heads/kanban") != join.head || !strings.Contains(l.fileAt("app", "kanban", "src/server.js"), "ok") {
		t.Error("the branch in HQ does not hold what was written")
	}
	if files := l.hq.git(t.Context(), l.hq.repoDir(labApp, "app"), "ls-tree", "-r", "--name-only", "kanban"); strings.Contains(files, ".env") || strings.Contains(files, "node_modules") || strings.Contains(files, "web.pem") || !strings.Contains(files, "ca.pem") {
		t.Errorf("the commit took %s", files)
	}
	said := join.into(t.Context(), l.stateDir, l.calls.CodeBase, ops.LeaseView{Alias: "sitepool-1", Pool: "sitepool"})
	if to, err := os.Readlink(l.path); err != nil || to != filepath.Join(l.calls.CodeBase, "sitepool-1") {
		t.Errorf("the checkout's path leads to %q: %v", to, err)
	}
	if raw, err := os.ReadFile(filepath.Join(l.path+".left", ".env")); err != nil || string(raw) != "KEY=1\n" {
		t.Errorf("the .env is not kept: %v", err)
	}
	if !strings.Contains(said, "No commit took zerops.yaml, .env, certs/web.pem: "+l.path+".left") || !strings.Contains(said, "write on there") {
		t.Errorf("the acquire says %s", said)
	}
	if again, refused := joinStart(l.ctx(), l.stateDir, l.hq.client(), l.rt, []string{"sitepool"}, "kanban"); again != nil || refused != nil {
		t.Error("a second acquire brings the files in again")
	}
}

// witness: internal/hq/checkout.go | topology.UnstageNewSecrets(base, → topology.UnstageNewSecrets(made,
// witness: internal/hq/checkout.go | if holding != "" { → if holding == "-" {
func TestStartCheckout_WBSecret_WhatTheAgentStagedOrCommittedItselfStaysOut(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"staged", "committed"} {
		l := newStartLab(t)
		l.started()
		l.stood()
		l.writes(map[string]string{"README.md": "first\n"})
		l.hq.git(t.Context(), l.path, "add", "-A")
		l.hq.git(t.Context(), l.path, "commit", "-q", "-m", "First")
		l.writes(map[string]string{"server.js": "ok\n", ".env": "KEY=1\n", "api/.env.local": "KEY=2\n"})
		l.hq.git(t.Context(), l.path, "add", "-A")
		if name == "committed" {
			l.hq.git(t.Context(), l.path, "commit", "-q", "-m", "Everything")
			l.writes(map[string]string{"late.js": "ok\n"})
		}
		join, refused := joinStart(l.ctx(), l.stateDir, l.hq.client(), l.rt, []string{"sitepool"}, "kanban")
		if refused != nil || join == nil {
			t.Fatalf("%s: the join answered %v", name, refused)
		}
		repo := l.hq.repoDir(labApp, "app")
		if files := l.hq.git(t.Context(), repo, "log", "--format=%s", "--name-only", "kanban"); strings.Contains(files, ".env") || !strings.Contains(files, "First") || !strings.Contains(files, "server.js") {
			t.Errorf("%s: the branch's history in HQ holds %s", name, files)
		}
		said := join.into(t.Context(), l.stateDir, l.calls.CodeBase, ops.LeaseView{Alias: "sitepool-1", Pool: "sitepool"})
		for file, body := range map[string]string{".env": "KEY=1\n", "api/.env.local": "KEY=2\n"} {
			if raw, err := os.ReadFile(filepath.Join(l.path+".left", file)); err != nil || string(raw) != body {
				t.Errorf("%s: %s is not kept: %v", name, file, err)
			}
		}
		if !strings.Contains(said, "No commit took .env, api/.env.local:") {
			t.Errorf("%s: the acquire says %s", name, said)
		}
	}
}

// witness: internal/hq/checkout.go | "-G" + topology.PrivateKeyHead, "HEAD"} → "-Gnone", "HEAD"}
// witness: internal/hq/checkout.go | "--diff-filter=AMT", "-M100%" → "--diff-filter=AT", "-M100%"
// witness: internal/hq/checkout.go | slices.Concat(committed, written) → slices.Concat(committed, written[:0])
// witness: internal/hq/checkout.go | slices.Concat(keys, gone) → slices.Concat(keys, gone[:0])
// witness: internal/hq/checkout.go | "commit-tree", tree, "-p", base → "commit-tree", tree, "-p", made
// witness: internal/hq/checkout.go | "--untracked-files=all" → "--untracked-files=normal"
func TestStartCheckout_WBKey_ACommittedPrivateKeyIsInNoPushedCommit(t *testing.T) {
	t.Parallel()
	const key, cert, file = "-----BEGIN " + "PRIVATE KEY-----\nx\n", "-----BEGIN CERTIFICATE-----\nx\n", "certs/jwt.pem"
	type files map[string]string // "" deletes the file
	for _, tt := range []struct {
		name    string
		main    files   // what main holds
		commits []files // the agent's
		side    bool    // the commits come from a branch merged in
		written files   // in no commit
		stay    int     // how many of the commits are pushed as they are
		holds   string  // files of the branch in HQ
	}{
		{name: "committed", commits: []files{{"server.js": "ok\n", "certs/ca.pem": cert, file: key}}, holds: "certs/ca.pem server.js"},
		{name: "deleted later", commits: []files{{"server.js": "ok\n", file: key}, {file: ""}}, holds: "server.js"},
		{name: "filled later", commits: []files{{"server.js": "ok\n", file: "later\n"}, {file: key}}, holds: "server.js"},
		{name: "filled in no commit", commits: []files{{"server.js": "ok\n", file: "later\n"}}, written: files{file: key}, holds: "server.js"},
		{name: "alone in its directory", commits: []files{{file: key}}},
		{name: "deleted on a merged branch", commits: []files{{file: key}, {"server.js": "ok\n", file: ""}}, side: true, holds: "server.js"},
		{name: "after a certificate ignored since", commits: []files{{"certs/ca.pem": cert}, {file: key}, {".gitignore": "*.pem\n"}}, stay: 1, holds: ".gitignore certs/ca.pem"},
		{name: "beside a certificate ignored since", commits: []files{{"certs/ca.pem": cert, file: key}, {".gitignore": "*.pem\n"}}, holds: ".gitignore certs/ca.pem"},
		{name: "moved from where main holds it", main: files{"old.pem": key}, commits: []files{{"old.pem": ""}, {file: key}}, holds: file},
		{name: "changed where main holds it", main: files{file: key}, commits: []files{{file: "new\n" + key}}, stay: 1, holds: file},
		{name: "a certificate alone", commits: []files{{"server.js": "ok\n", "certs/ca.pem": cert}}, stay: 1, holds: "certs/ca.pem server.js"},
	} {
		l := newStartLab(t)
		l.started()
		l.stood()
		git := func(args ...string) string { return l.hq.git(t.Context(), l.path, args...) }
		put := func(files files) {
			for name, body := range files {
				if body != "" {
					l.writes(map[string]string{name: body})
				} else if err := os.Remove(filepath.Join(l.path, name)); err != nil {
					t.Fatal(err)
				}
			}
		}
		commit := func(message string, files files) string {
			put(files)
			git("add", "-A")
			git("commit", "-q", "-m", message)
			return git("rev-parse", "HEAD")
		}
		if tt.main != nil {
			commit("Main", tt.main)
			git("update-ref", "refs/remotes/origin/main", "HEAD")
		}
		made := make([]string, 0, 1+len(tt.commits))
		made = append(made, commit("First", files{"README.md": "first\n"}))
		if tt.side {
			git("checkout", "-q", "-b", "side")
		}
		for _, files := range tt.commits {
			made = append(made, commit("Work", files))
		}
		if tt.side {
			git("checkout", "-q", "-")
			git("merge", "-q", "--no-ff", "-m", "Merge", "side")
		}
		put(tt.written)
		lies, _ := os.ReadFile(filepath.Join(l.path, file))
		join, refused := joinStart(l.ctx(), l.stateDir, l.hq.client(), l.rt, []string{"sitepool"}, "kanban")
		if refused != nil || join == nil {
			t.Fatalf("%s: the join answered %v", tt.name, refused)
		}
		repo := l.hq.repoDir(labApp, "app")
		history := l.hq.git(t.Context(), repo, "log", "--format=%H", "-m", "--name-only", "kanban")
		for i, sha := range made {
			if strings.Contains(history, sha) != (i <= tt.stay) {
				t.Errorf("%s: the branch in HQ holds the agent's commit %d: %t, want %t", tt.name, i, i > tt.stay, i <= tt.stay)
			}
		}
		held := strings.Fields(l.hq.git(t.Context(), repo, "ls-tree", "-r", "--name-only", "kanban"))
		held = slices.DeleteFunc(held, func(name string) bool {
			return slices.Contains([]string{".zcp/dev-servers.json", "README.md", "zerops.yaml"}, name)
		})
		if got := strings.Join(held, " "); got != tt.holds {
			t.Errorf("%s: the branch in HQ holds %q, want %q", tt.name, got, tt.holds)
		}
		if strings.Contains(tt.holds, file) {
			continue
		}
		if strings.Contains(history, file) {
			t.Errorf("%s: the branch's history in HQ holds %s", tt.name, file)
		}
		if string(lies) != key {
			continue
		}
		said := join.into(t.Context(), l.stateDir, l.calls.CodeBase, ops.LeaseView{Alias: "sitepool-1", Pool: "sitepool"})
		if raw, err := os.ReadFile(filepath.Join(l.path+".left", file)); err != nil || string(raw) != key {
			t.Errorf("%s: %s is not kept: %v", tt.name, file, err)
		}
		if !strings.Contains(said, "No commit took "+file+":") {
			t.Errorf("%s: the acquire says %s", tt.name, said)
		}
	}
}

// witness: internal/hq/checkout.go | "reset", "-q", made); err → "reset", "-q", base); err
// witness: internal/hq/checkout.go | "reset", "-q", base, "--", topology → "rev-parse", "-q", base, "--", topology
// witness: internal/hq/checkout.go | len(files) == 0 || → true ||
// witness: internal/hq/checkout.go | if err != nil || len(files) == 0 || → if err != nil { return err }; if len(files) == 0 ||
func TestStartCheckout_WBRetry_ARefusedAcquireForgetsNoCommittedFile(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("runs real git against a fake HQ")
	}
	const key, cert = "-----BEGIN " + "PRIVATE KEY-----\nx\n", "-----BEGIN CERTIFICATE-----\nx\n"
	for _, tt := range []struct {
		name   string
		refuse func(t *testing.T, l *startLab)
		repair string // what the agent removes before it sends the call again
	}{
		{name: "a repository without a commit", repair: "gen/.git", refuse: func(t *testing.T, l *startLab) {
			t.Helper()
			l.writes(map[string]string{"gen/a.js": "ok\n"})
			l.hq.git(t.Context(), l.path, "init", "-q", "gen")
		}},
		{name: "a repository with a commit", repair: "gen/.git", refuse: func(t *testing.T, l *startLab) {
			t.Helper()
			l.writes(map[string]string{"gen/a.js": "ok\n"})
			l.hq.git(t.Context(), l.path, "init", "-q", "gen")
			l.hq.git(t.Context(), filepath.Join(l.path, "gen"), "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "Generated")
		}},
		{name: "a repository the agent committed as a link", repair: "gen/.git", refuse: func(t *testing.T, l *startLab) {
			t.Helper()
			l.writes(map[string]string{"gen/a.js": "ok\n"})
			l.hq.git(t.Context(), l.path, "init", "-q", "gen")
			l.hq.git(t.Context(), filepath.Join(l.path, "gen"), "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "Generated")
			// a recorded git makes no .git of its own
			l.writes(map[string]string{"gen/.git/description": "x\n"})
			l.hq.git(t.Context(), l.path, "add", "gen")
			l.hq.git(t.Context(), l.path, "commit", "-q", "-m", "Generated")
		}},
		{name: "a branch git cannot move, and a file in place of a link", repair: ".git/HEAD.lock", refuse: func(t *testing.T, l *startLab) {
			t.Helper()
			for _, link := range []string{"tool", "kit/gen"} {
				l.writes(map[string]string{link + "/a.js": "ok\n"})
				l.hq.git(t.Context(), l.path, "init", "-q", link)
				l.hq.git(t.Context(), filepath.Join(l.path, link), "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "Generated")
				l.hq.git(t.Context(), l.path, "add", link)
			}
			l.hq.git(t.Context(), l.path, "commit", "-q", "-m", "Generated")
			for _, folder := range []string{"tool", "kit"} {
				if err := os.RemoveAll(filepath.Join(l.path, folder)); err != nil {
					t.Fatal(err)
				}
			}
			l.writes(map[string]string{"tool": "a script\n", "kit": "a script\n", ".git/HEAD.lock": ""})
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			l := newStartLab(t)
			l.started()
			l.stood()
			git := func(args ...string) string { return l.hq.git(t.Context(), l.path, args...) }
			l.writes(map[string]string{"server.js": "ok\n", "certs/ca.pem": cert, "certs/jwt.pem": key, "web/node_modules/x/index.js": "x\n"})
			git("add", "-A", "-f")
			git("commit", "-q", "-m", "Work")
			l.writes(map[string]string{".gitignore": "*.pem\n"})
			tt.refuse(t, l)
			made := git("rev-parse", "HEAD")
			if _, refused := joinStart(l.ctx(), l.stateDir, l.hq.client(), l.rt, []string{"sitepool"}, "kanban"); refused == nil {
				t.Fatal("the acquire was not refused")
			}
			if head := git("rev-parse", "HEAD"); head != made {
				t.Errorf("the refused acquire left the checkout at %s, not at the agent's commit %s", head, made)
			}
			if err := os.RemoveAll(filepath.Join(l.path, tt.repair)); err != nil {
				t.Fatal(err)
			}
			if join, refused := joinStart(l.ctx(), l.stateDir, l.hq.client(), l.rt, []string{"sitepool"}, "kanban"); refused != nil || join == nil {
				t.Fatalf("the join answered %v", refused)
			}
			files := strings.Fields(l.hq.git(t.Context(), l.hq.repoDir(labApp, "app"), "log", "--format=", "--name-only", "kanban"))
			if !slices.Contains(files, "certs/ca.pem") || !slices.Contains(files, "server.js") || strings.HasPrefix(tt.repair, "gen/") && !slices.Contains(files, "gen/a.js") {
				t.Errorf("the branch in HQ holds %q, want the certificate the agent committed and the files of gen", files)
			}
			if slices.Contains(files, "certs/jwt.pem") || slices.Contains(files, "web/node_modules/x/index.js") {
				t.Errorf("the branch's history in HQ holds the key or what an install makes: %q", files)
			}
		})
	}
}

// witness: internal/topology/not_committed.go | --diff-filter=A" → --diff-filter=ACDMR"
// witness: internal/topology/not_committed.go | "update-index", "-z", "--force-remove", "--stdin" → "update-index", "-z", "--add", "--stdin"
func TestStartCheckout_WBGone_TrackedFilesGoAsTheAgentLeftThem(t *testing.T) {
	t.Parallel()
	const env = "A=1\nB=2\nC=3\nD=4\n"
	chain := strings.Repeat("the chain both keys carry\n", 40)
	l := newStartLab(t)
	l.started()
	l.stood()
	l.writes(map[string]string{".gitignore": "dist/\n", "server.key": "old\n" + chain, "tls.key": "x\n", ".env": env, "server.js": "ok\n"})
	l.hq.git(t.Context(), l.path, "add", "-A", "-f")
	l.hq.git(t.Context(), l.path, "commit", "-q", "-m", "What main holds")
	l.hq.git(t.Context(), l.path, "update-ref", "refs/remotes/origin/main", "HEAD")
	if err := errors.Join(os.Remove(filepath.Join(l.path, "server.key")), os.Remove(filepath.Join(l.path, ".env"))); err != nil {
		t.Fatal(err)
	}
	l.writes(map[string]string{
		"conf/server.key": "new\n" + chain, "tls.key": "moved to a variable\n", "conf/.env": env + "E=5\n",
		"web/.env.local": "KEY=1\n", "web/node_modules/x/index.js": "x\n", "dist/a.js": "x\n",
	})
	if join, refused := joinStart(l.ctx(), l.stateDir, l.hq.client(), l.rt, []string{"sitepool"}, "kanban"); refused != nil || join == nil {
		t.Fatalf("the join answered %v", refused)
	}
	repo := l.hq.repoDir(labApp, "app")
	if files := strings.Fields(l.hq.git(t.Context(), repo, "ls-tree", "-r", "--name-only", "kanban")); !slices.Equal(files, []string{".gitignore", ".zcp/dev-servers.json", "conf/.env", "server.js", "tls.key", "zerops.yaml"}) {
		t.Errorf("the branch holds %q, want the tracked files as the agent left them and no new secret", files)
	}
	if got := l.hq.git(t.Context(), repo, "show", "kanban:tls.key"); strings.TrimSpace(got) != "moved to a variable" {
		t.Errorf("the branch's tls.key is %q, want its change", got)
	}
}

// witness: internal/hq/checkout.go | "--all", "--reflog", "--not" → "--not"
// witness: internal/hq/checkout.go | "--reflog", "--not" → "--not"
// witness: internal/tools/start_checkout.go | 	case commits: → 	case commits && false:
func TestStartCheckout_WBKept_ACommitThatDidNotGoToHQIsKept(t *testing.T) {
	t.Parallel()
	displaced := newStartLab(t)
	displaced.started()
	displaced.stood()
	displaced.writes(map[string]string{"server.js": "ok\n", ".env": "KEY=1\n"})
	displaced.hq.git(t.Context(), displaced.path, "add", "-A")
	displaced.hq.git(t.Context(), displaced.path, "commit", "-q", "-m", "Everything")
	displaced.hq.git(t.Context(), displaced.path, "rm", "-q", ".env")
	displaced.hq.git(t.Context(), displaced.path, "commit", "-q", "-m", "No .env")
	join, refused := joinStart(displaced.ctx(), displaced.stateDir, displaced.hq.client(), displaced.rt, []string{"sitepool"}, "kanban")
	if refused != nil || join == nil {
		t.Fatalf("the join answered %v", refused)
	}
	if said := join.into(t.Context(), displaced.stateDir, displaced.calls.CodeBase, ops.LeaseView{Alias: "sitepool-1", Pool: "sitepool"}); !strings.Contains(said, "did not go to HQ: "+displaced.path+".left keeps it") {
		t.Errorf("with a commit that held a .env, the acquire says %s", said)
	}

	l := newStartLab(t)
	l.started()
	l.stood()
	l.writes(map[string]string{"server.js": "ok\n"})
	join, refused = joinStart(l.ctx(), l.stateDir, l.hq.client(), l.rt, []string{"sitepool"}, "kanban")
	if refused != nil || join == nil {
		t.Fatalf("the join answered %v", refused)
	}
	l.writes(map[string]string{"late.js": "late\n"})
	l.hq.git(t.Context(), l.path, "stash", "-q", "-u")
	said := join.into(t.Context(), l.stateDir, l.calls.CodeBase, ops.LeaseView{Alias: "sitepool-1", Pool: "sitepool"})
	if !strings.Contains(said, "did not go to HQ: "+l.path+".left keeps it") {
		t.Errorf("the acquire says %s", said)
	}
	if stash := l.hq.git(t.Context(), l.path+".left", "stash", "list"); stash == "" {
		t.Error("the stash is gone")
	}
}

// WB-STAGED: a file staged and gone from the disk keeps the old checkout; one
// edited since, or deleted from a commit, does not.
// witness: internal/hq/checkout.go | "--create-reflog", "refs/zcp/staged", commit) → "--create-reflog", "refs/zcp/staged", commit+"^")
// witness: internal/hq/checkout.go | !slices.ContainsFunc(gone, func(path string) bool { return slices.Contains(staged, path) }) → len(staged) == 0
// witness: internal/hq/checkout.go | "--no-renames", "--diff-filter=AMT", "HEAD") → "--no-renames", "--diff-filter=AM", "HEAD")
func TestStartCheckout_WBStaged_WhatOnlyTheIndexHoldsIsKept(t *testing.T) {
	t.Parallel()
	join := func(l *startLab) string {
		t.Helper()
		join, refused := joinStart(l.ctx(), l.stateDir, l.hq.client(), l.rt, []string{"sitepool"}, "kanban")
		if refused != nil || join == nil {
			t.Fatalf("the join answered %v", refused)
		}
		return join.into(t.Context(), l.stateDir, l.calls.CodeBase, ops.LeaseView{Alias: "sitepool-1", Pool: "sitepool"})
	}
	l := newStartLab(t)
	l.started()
	l.stood()
	l.writes(map[string]string{"server.js": "ok\n", "plan.md": "staged alone\n"})
	l.hq.git(t.Context(), l.path, "add", "plan.md")
	if err := os.Remove(filepath.Join(l.path, "plan.md")); err != nil {
		t.Fatal(err)
	}
	if said := join(l); !strings.Contains(said, "refs/zcp/staged there) that did not go to HQ: "+l.path+".left keeps it") {
		t.Fatalf("the acquire says %s", said)
	}
	if got := l.hq.git(t.Context(), l.path+".left", "show", "refs/zcp/staged:plan.md"); strings.TrimSpace(got) != "staged alone" {
		t.Errorf("plan.md as it was staged reads %q", got)
	}

	typed := newStartLab(t)
	typed.started()
	typed.stood()
	typed.writes(map[string]string{"server.js": "ok\n"})
	link := filepath.Join(typed.path, "zerops.yaml")
	// a replayed clone writes no file
	if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.Symlink("deploy/zerops.yaml", link); err != nil {
		t.Fatal(err)
	}
	typed.hq.git(t.Context(), typed.path, "add", "zerops.yaml")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if said := join(typed); !strings.Contains(said, typed.path+".left keeps it") {
		t.Errorf("with a staged link in place of a committed file, the acquire says %s", said)
	}

	edited := newStartLab(t)
	edited.started()
	edited.stood()
	edited.writes(map[string]string{"server.js": "ok\n"})
	edited.hq.git(t.Context(), edited.path, "add", "server.js")
	edited.writes(map[string]string{"server.js": "better\n"})
	// a replayed clone writes no file
	if err := os.Remove(filepath.Join(edited.path, "zerops.yaml")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if said := join(edited); strings.Contains(said, ".left") {
		t.Errorf("with a staged file edited since and a committed one deleted, the acquire says %s", said)
	}
}

// witness: internal/tools/start_checkout.go | meta == nil || !meta.IsComplete() { → meta == nil && false {
// witness: internal/tools/start_checkout.go | "No container was taken. "+files.stay()+" "+next → next
// witness: internal/tools/start_checkout.go | files.Path, err), afterPushStop(err.Error(), again)) → files.Path, err), again)
// witness: internal/tools/start_checkout.go | Keep the nested repository intact. → Remove that .git.
// witness: internal/hq/checkout.go | return ErrBranchMoved → return err
// witness: internal/hq/checkout.go | strings.HasPrefix(mode, "160000 ") → strings.HasPrefix(mode, "160001 ")
func TestStartCheckout_WBStays_ARefusedJoinLeavesTheFiles(t *testing.T) {
	t.Parallel()
	l := newStartLab(t)
	l.started()
	l.writes(map[string]string{"server.js": "ok\n"})
	refused := func(why, branch string, words ...string) {
		t.Helper()
		text, failed := l.acquire(branch)
		for _, want := range append(words, "No container was taken", "stays in "+l.path) {
			if !failed || !strings.Contains(text, want) {
				t.Errorf("%s: answered %s, want an error with %q", why, text, want)
			}
		}
		if _, kept := startCheckoutFor(l.stateDir, []string{"sitepool"}); !kept || !l.made() {
			t.Errorf("%s: the checkout is not as it was", why)
		}
	}
	refused("the start stopped at a step", "kanban", "did not end", "\"message\":\"stood\"")
	// the zcp that started it ended: the next one knows the checkout alone
	l.calls.start.Store(nil)
	refused("the start did not end", "kanban", "did not end", "Send the same start again")
	l.stood()
	nested := filepath.Join(l.path, "lib")
	l.hq.git(t.Context(), "", "init", "-q", nested)
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	recovery := []string{"lib is a repository of its own", "Keep the nested repository intact", "local-only commits", "git stash list", "outside the checkout"}
	refused("a repository of its own without a commit", "kanban", recovery...)
	l.hq.git(t.Context(), nested, "-c", "user.name=a", "-c", "user.email=a@example.invalid", "commit", "-q", "--allow-empty", "-m", "own")
	refused("a repository of its own", "kanban", recovery...)
	if err := os.RemoveAll(nested); err != nil {
		t.Fatal(err)
	}
	l.hq.answerWith(http.StatusServiceUnavailable, "unavailable", 1, func(r *http.Request) bool { return strings.HasPrefix(r.URL.Path, "/git/") })
	refused("HQ did not answer", "kanban", "HQ did not take the files", "Send the same call again")
	l.hq.answerWith(http.StatusRequestEntityTooLarge, "too_large", 1, func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "/git-receive-pack") })
	refused("the push is too large", "kanban", "HQ did not take the files", "out of every commit", "Then send the same call again")
	l.pushAsMate("taken", map[string]string{"other.js": "mine\n"})
	refused("the branch moved", "taken", "holds other commits", "a branch name of its own")
}

// witness: internal/tools/start_checkout.go | !c.mine() || → false ||
// witness: internal/tools/start_checkout.go | err == nil && !info.IsDir() { → err == nil && !info.IsDir() && false {
func TestStartCheckout_WBMine_OnlyItsConversationTakesACheckoutIn(t *testing.T) {
	t.Parallel()
	state, dir := t.TempDir(), t.TempDir()
	c := startCheckout{Repository: "app", Pools: []string{"sitepool"}, Path: filepath.Join(dir, "app-code"), Serving: "another conversation's"}
	if err := os.Mkdir(c.Path, 0o755); err != nil {
		t.Fatal(err)
	}
	found := func(pools ...string) bool {
		t.Helper()
		if err := c.keep(state); err != nil {
			t.Fatal(err)
		}
		_, found := startCheckoutFor(state, pools)
		return found
	}
	if found("sitepool") {
		t.Error("another conversation's checkout is taken in")
	}
	c.Serving = os.Getenv(servingFileEnv)
	if c.PID = os.Getpid(); !found("apipool", "sitepool") || found("apipool") {
		t.Error("the conversation's own checkout is found by its pools alone")
	}
	if err := os.Remove(c.Path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, c.Path); err != nil {
		t.Fatal(err)
	}
	if found("sitepool") {
		t.Error("a checkout that leads to a lease is taken in again")
	}
}
