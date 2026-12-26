package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
)

// writeUnread names the person's message that waits, as the Mate's server does.
func writeUnread(t *testing.T, path, message string) {
	t.Helper()
	if err := os.WriteFile(path+".new", []byte(message), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
}

// witness: internal/tools/handback.go | if follow { → if !follow {
func TestHandBack_PFWrote_TheCallIsHandedBackAndTheWaitBringsItsEnd(t *testing.T) {
	t.Parallel()
	unread := filepath.Join(t.TempDir(), "serving.unread")
	writeUnread(t, unread, "")
	const id = "proc-restart-svc-wrote"
	api := platform.ServiceStack{ID: "svc-wrote", Name: "api", Status: platform.ReadServiceStatus("ACTIVE"),
		ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: "nodejs@22"}}
	restart := platform.Process{ID: id, ActionName: "stack.restart", Status: platform.ProcessStatusRunning}
	pushes := make(chan struct{})
	client := platform.NewMock().WithPushes(pushes).WithServices([]platform.ServiceStack{api}).WithService(&api).WithProcess(&restart)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	srv.AddReceivingMiddleware((&HandedCalls{Unread: unread}).Middleware)
	RegisterManage(srv, client, "proj-1", runtime.Info{})
	RegisterProcess(srv, client, "proj-1")

	answered := make(chan string, 1)
	go func() {
		answered <- getTextContent(t, callTool(t, srv, "zerops_manage", map[string]any{"action": "restart", "serviceHostname": "api"}))
	}()
	pushes <- struct{}{} // the call holds: it saw its process run
	writeUnread(t, unread, "message-1")
	var text string
	select {
	case text = <-answered:
	case <-time.After(10 * time.Second):
		t.Fatal("the call still holds after the person wrote")
	}
	var handed handedAnswer
	if err := json.Unmarshal([]byte(text), &handed); err != nil || !slices.Equal(handed.Processes, []ops.StartedProcess{{ProcessID: id, Action: "restart", Status: "PENDING", Service: "api"}}) {
		t.Fatalf("answer %s, want %s of api handed back while it runs", text, id)
	}
	if !strings.Contains(handed.Message, "The person wrote") || !strings.Contains(handed.NextActions, id) {
		t.Errorf("answer %s does not say that the person wrote and how the end comes", text)
	}

	ended := restart
	ended.Status = platform.ProcessStatusFinished
	client.WithProcess(&ended)
	select {
	case pushes <- struct{}{}:
	case <-time.After(10 * time.Second):
		t.Fatal("nobody follows the process of the call handed back")
	}
	text = getTextContent(t, callTool(t, srv, "zerops_process", map[string]any{"action": "wait", "processIds": []string{id}}))
	if !strings.Contains(text, `"results":[`) || !strings.Contains(text, `"settled":true`) {
		t.Errorf("wait answered %s, want the end and the call's result", text)
	}
}

// cutOn asks personWrote about a call on what, with the file as it stands. A
// call that is not cut ends once personWrote waits for the next message.
func cutOn(h *HandedCalls, ended <-chan struct{}, what ...string) bool {
	call, end := context.WithCancel(context.Background())
	defer end()
	waits := make(chan struct{})
	go func() {
		select {
		case waits <- struct{}{}:
			end()
		case <-call.Done():
		}
	}()
	return h.personWrote(call, waits, what, ended)
}

// witness: internal/tools/unread.go | return !c.on[w] → return c.id == id
// witness: internal/tools/unread.go | return !c.on[w] → return len(c.on) == 0
// witness: internal/tools/unread.go | if ctx.Err() != nil { → if false {
func TestHandBack_PFWroteOnce_OneMessageCutsEachCallAndNoneTwice(t *testing.T) {
	t.Parallel()
	h := &HandedCalls{Unread: filepath.Join(t.TempDir(), "serving.unread")}
	if cutOn(h, nil, "p-1") {
		t.Error("a call was cut where no message waits")
	}
	writeUnread(t, h.Unread, "message-1")
	ended := make(chan struct{})
	close(ended)
	if cutOn(h, ended, "p-1") {
		t.Error("a call that ended was handed back")
	}
	over, end := context.WithCancel(t.Context())
	end()
	if h.personWrote(over, nil, []string{"p-1"}, nil) {
		t.Error("message-1 cut a wait that ended")
	}
	if !cutOn(h, nil, "p-1") {
		t.Error("the call on p-1 holds while message-1 waits")
	}
	if !cutOn(h, nil, "p-2") {
		t.Error("the next call of the same answer holds while message-1 waits")
	}
	if cutOn(h, nil, "p-1", "p-2") {
		t.Error("message-1 cut the wait on calls it cut already")
	}
	writeUnread(t, h.Unread, "message-2")
	if !cutOn(h, nil, "p-1", "p-2") {
		t.Error("the wait holds while message-2 waits")
	}
}

// witness: internal/tools/unread.go | end(errPersonWrote) → end(nil)
// witness: internal/tools/unread.go | if wakes == nil { → if h.Unread == "" {
func TestProcessTool_PFWroteWait_AWaitHoldsUntilThePersonWrites(t *testing.T) {
	t.Parallel()
	h := &HandedCalls{Unread: filepath.Join(t.TempDir(), "serving.unread")}
	unnamed, end := h.holdWait(t.Context(), []string{"proc-1"})
	end()
	if _, bounded := unnamed.Deadline(); !bounded {
		t.Error("a wait has no bound where nothing says that the person wrote")
	}
	writeUnread(t, h.Unread, "")
	held, end := h.holdWait(t.Context(), []string{"proc-1"})
	end()
	if at, bounded := held.Deadline(); bounded {
		t.Errorf("a wait ends at %s though the server names the person's messages", at)
	}
	if os.Geteuid() != 0 { // root watches any directory
		blind := &HandedCalls{Unread: filepath.Join(t.TempDir(), "serving.unread")}
		writeUnread(t, blind.Unread, "")
		if err := os.Chmod(filepath.Dir(blind.Unread), 0o300); err != nil {
			t.Fatal(err)
		}
		unwatched, end := blind.holdWait(t.Context(), []string{"proc-1"})
		end()
		if err := os.Chmod(filepath.Dir(blind.Unread), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, bounded := unwatched.Deadline(); !bounded {
			t.Error("a wait has no bound where the file cannot be watched")
		}
	}

	pushes := make(chan struct{})
	client := platform.NewMock().WithPushes(pushes).
		WithProcess(&platform.Process{ID: "proc-1", ActionName: "stack.build", Status: platform.ProcessStatusRunning})
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	srv.AddReceivingMiddleware(h.Middleware)
	RegisterProcess(srv, client, "proj-1")
	answered := make(chan string, 1)
	go func() {
		answered <- getTextContent(t, callTool(t, srv, "zerops_process", map[string]any{"action": "wait", "processIds": []string{"proc-1"}}))
	}()
	pushes <- struct{}{} // the wait holds: it saw its process run
	writeUnread(t, h.Unread, "message-1")
	select {
	case text := <-answered:
		if !strings.Contains(text, "The person wrote") || !strings.Contains(text, `"pending":["proc-1"]`) {
			t.Errorf("wait answered %s, want that the person wrote and what still runs", text)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the wait still holds after the person wrote")
	}
}

// witness: internal/tools/handback.go | goesOn = append(goesOn, handed.processIDs...) → _ = handed.processIDs
func TestHandBack_PFWaitSteps_AWaitCutBeforeTheLastStepsNamesTheCall(t *testing.T) {
	t.Parallel()
	calls := &HandedCalls{}
	handed := &handedCall{processIDs: []string{"proc-1"}, done: make(chan struct{}), answer: jsonResult(map[string]string{"service": "api"})}
	calls.byProcess.Store("proc-1", handed)
	cut, cancel := context.WithCancel(context.WithValue(t.Context(), handedCallsKey{}, calls))
	cancel()
	answer := func() string {
		return getTextContent(t, waitWithHanded(cut, &ops.WaitResult{Settled: true, Processes: []ops.ProcessStatusResult{{ProcessID: "proc-1"}}}))
	}
	if text := answer(); strings.Contains(text, `"settled":true`) || !strings.Contains(text, `"pending":["proc-1"]`) {
		t.Errorf("wait answered %s, want proc-1 to wait on again", text)
	}
	close(handed.done)
	if text := answer(); !strings.Contains(text, `"settled":true`) || !strings.Contains(text, `"results":[`) {
		t.Errorf("wait answered %s, want the ended call's result", text)
	}
}

// witness: internal/tools/handback.go | waitCallFor(a.asked()) → waitCallFor(a.Pending)
func TestHandBack_PFWaitAll_ACutWaitNamesEveryProcessItWaitedOn(t *testing.T) {
	t.Parallel()
	calls := &HandedCalls{}
	batch := &handedCall{processIDs: []string{"p-api", "p-web"}, done: make(chan struct{}), answer: jsonResult(map[string]string{"summary": "both deployed"})}
	calls.byProcess.Store("p-api", batch)
	calls.byProcess.Store("p-web", batch)
	close(batch.done)
	ctx, cut := context.WithCancelCause(context.WithValue(t.Context(), handedCallsKey{}, calls))
	cut(errPersonWrote)
	api, web := ops.ProcessStatusResult{ProcessID: "p-api"}, ops.ProcessStatusResult{ProcessID: "p-web"}
	text := getTextContent(t, waitWithHanded(ctx, &ops.WaitResult{TimedOut: true, Processes: []ops.ProcessStatusResult{api}, Pending: []string{"p-web"}}))
	var answer ops.WaitResult
	if err := json.Unmarshal([]byte(text), &answer); err != nil || !strings.Contains(answer.Message, `processIds=["p-api","p-web"]`) {
		t.Errorf("cut wait answered %s, want both processes to wait on again", text)
	}
	text = getTextContent(t, waitWithHanded(ctx, &ops.WaitResult{Settled: true, Processes: []ops.ProcessStatusResult{api, web}}))
	if !strings.Contains(text, "both deployed") {
		t.Errorf("wait on both answered %s, want the batch's result", text)
	}
}

// witness: internal/tools/kept_call.go | ops.TellStarted(ctx, processes...) → _ = ops.TellStarted
// witness: internal/tools/deploy_batch.go | ctx = keptAlone(ctx) → _ = keptAlone(ctx)
func TestHandBack_PFHandBackBatch_NamesEveryBuildAndTheWaitBringsTheBatch(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stateDir := t.TempDir()
		build := func(service, status string) platform.Process {
			return platform.Process{ID: "p-" + service, ActionName: "stack.build", Status: status, AppVersion: &platform.ProcessAppVersion{ID: "av-" + service},
				ServiceStacks: []platform.ServiceStackRef{{ID: "svc-" + service, Name: service}}}
		}
		versions := func(status string) []platform.AppVersionEvent {
			return []platform.AppVersionEvent{{ID: "av-api", ServiceStackID: "svc-api", Status: platform.ReadVersionStatus(status), Sequence: 1}, {ID: "av-web", ServiceStackID: "svc-web", Status: platform.ReadVersionStatus(status), Sequence: 1}}
		}
		api, web := build("api", platform.ProcessStatusRunning), build("web", platform.ProcessStatusRunning)
		client := platform.NewMock().WithPushes(make(chan struct{})).WithServices([]platform.ServiceStack{
			{ID: "svc-src", Name: "apidev"}, {ID: "svc-api", Name: "api"}, {ID: "svc-web", Name: "web"},
		}).WithAppVersionEvents(versions("BUILDING")).WithProjectProcesses([]platform.Process{api, web})
		srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
		srv.AddReceivingMiddleware((&HandedCalls{StateDir: stateDir, ProjectID: "proj-1"}).Middleware)
		RegisterDeployBatch(srv, client, okHTTP, "proj-1", &stubSSH{output: []byte("ok")}, &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"},
			nil, runtime.Info{InContainer: true}, "", testDeployEngine(t), nil, DevsupSource{}, withVouchHeld())
		RegisterProcess(srv, client, "proj-1")

		text := getTextContent(t, callTool(t, srv, "zerops_deploy_batch", map[string]any{"follow": false, "targets": []map[string]any{
			{"sourceService": "apidev", "targetService": "api", "setup": "prod"}, {"sourceService": "apidev", "targetService": "web", "setup": "prod"}}}))
		var handed handedAnswer
		want := []ops.StartedProcess{
			{ProcessID: "p-api", Action: "stack.build", Status: "RUNNING", Service: "api", AppVersionID: "av-api"},
			{ProcessID: "p-web", Action: "stack.build", Status: "RUNNING", Service: "web", AppVersionID: "av-web"}}
		if err := json.Unmarshal([]byte(text), &handed); err != nil || !slices.Equal(handed.Processes, want) {
			t.Fatalf("answer %s, want %+v handed back", text, want)
		}
		records := keptRecords(t, stateDir)
		for _, path := range records {
			var record keptRecord
			if raw, err := os.ReadFile(path); err != nil || json.Unmarshal(raw, &record) != nil || len(record.ProcessIDs) != 1 {
				t.Errorf("record %s (%v), want its own process alone", raw, err)
			}
		}
		if len(records) != 2 {
			t.Errorf("records %v, want one a service", records)
		}

		api.Status, web.Status = platform.ProcessStatusFinished, platform.ProcessStatusFinished
		client.WithProcess(&api).WithProcess(&web).WithAppVersionEvents(versions("ACTIVE"))
		text = getTextContent(t, callTool(t, srv, "zerops_process", map[string]any{"action": "wait", "processIds": []string{"p-api", "p-web"}}))
		var waited struct {
			Results []ops.DeployBatchResult `json:"results"`
		}
		if err := json.Unmarshal([]byte(text), &waited); err != nil || len(waited.Results) != 1 || len(waited.Results[0].Entries) != 2 {
			t.Errorf("wait answered %s, want the batch's one result with both services", text)
		}
	})
}
