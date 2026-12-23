package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// keptServer is one zcp of a Mate: the tools that keep a call, over stateDir.
func keptServer(client platform.Client, stateDir string) *mcp.Server {
	calls := &HandedCalls{StateDir: stateDir, ProjectID: "proj-1", Finishers: KeptCallFinishers(KeptCallDeps{
		Client: client, HTTPClient: okHTTP, ProjectID: "proj-1", StateDir: stateDir})}
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
	srv.AddReceivingMiddleware(calls.Middleware)
	RegisterDelete(srv, client, "proj-1", stateDir, nil, runtime.Info{}, nil)
	RegisterEnv(srv, client, "proj-1", "zcp")
	RegisterProcess(srv, client, "proj-1")
	return srv
}

// diedWith is the state directory a zcp leaves when it is killed now: its
// records as they stand, their locks free.
func diedWith(t *testing.T, stateDir string) string {
	t.Helper()
	left := t.TempDir()
	if err := os.CopyFS(filepath.Join(left, keptCallsDir), os.DirFS(filepath.Join(stateDir, keptCallsDir))); err != nil {
		t.Fatalf("no record of the call: %v", err)
	}
	return left
}

func keptRecords(t *testing.T, stateDir string) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(stateDir, keptCallsDir, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

// deletedAfterDeath hands a delete of api back in one zcp, kills it, ends the
// delete with the project then listing listed, and waits in the next zcp. It
// answers the wait and whether api's record is still there.
func deletedAfterDeath(t *testing.T, listed platform.ServiceStack) (answer string, recordLeft bool) {
	t.Helper()
	api := platform.ServiceStack{ID: "svc-api", Name: "api", Status: platform.ReadServiceStatus("ACTIVE")}
	process := platform.Process{ID: "proc-delete-svc-api", ActionName: "stack.delete", Status: platform.ProcessStatusRunning,
		ServiceStacks: []platform.ServiceStackRef{{ID: "svc-api", Name: "api"}}}
	client := platform.NewMock().WithPushes(make(chan struct{})).WithProject(&platform.Project{ID: "proj-1", Name: "demo"}).
		WithServices([]platform.ServiceStack{api}).WithService(&api).WithProcess(&process)
	first := t.TempDir()
	callTool(t, keptServer(client, first), "zerops_delete", map[string]any{"serviceHostname": "api", "consent": "api", "follow": false})

	stateDir := diedWith(t, first)
	if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{Hostname: "api", Mode: topology.PlanModeSimple, BootstrappedAt: "2026-01-01"}); err != nil {
		t.Fatal(err)
	}
	process.Status = platform.ProcessStatusFinished
	next := platform.NewMock().WithPushes(make(chan struct{})).WithServices([]platform.ServiceStack{listed}).WithProcess(&process)
	client.WithProcess(&process) // the first call ends too, in its own directory
	answer = getTextContent(t, callTool(t, keptServer(next, stateDir), "zerops_process", map[string]any{"action": "wait", "processIds": []string{process.ID}}))
	if left := keptRecords(t, stateDir); len(left) != 0 {
		t.Errorf("the finished call is still kept: %v", left)
	}
	time.Sleep(time.Minute) // the first call ends in the bubble
	meta, _ := workflow.FindServiceMeta(stateDir, "api")
	return answer, meta != nil
}

// witness: internal/tools/handback.go | calls.TakeUp(ctx) → _ = calls
func TestKeptCall_PFKept_TheNextZcpDoesTheLastStepsAndTheWaitBringsTheResult(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		answer, recordLeft := deletedAfterDeath(t, platform.ServiceStack{ID: "svc-web", Name: "web"})
		if !strings.Contains(answer, "results") || !strings.Contains(answer, "FINISHED") {
			t.Errorf("wait answered %s, want the delete's own result", answer)
		}
		if recordLeft {
			t.Error("the deleted service's record is still there")
		}
	})
}

// witness: internal/tools/delete.go | (!takenUp || !nameTakenAgain( → (!takenUp || nameTakenAgain(
func TestKeptCall_PFKeptName_ADeleteForgetsNoOtherServiceOfThatName(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		if _, recordLeft := deletedAfterDeath(t, platform.ServiceStack{ID: "svc-api-2", Name: "api"}); !recordLeft {
			t.Error("the record of the new service of that name is gone")
		}
	})
}

// witness: internal/tools/kept_call.go | if err != nil || !held { → if err != nil || (held && !held) {
func TestKeptCall_PFKeptOne_OneZcpAtATimeGoesOnWithIt(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	runs := make(chan string, 4)
	zcp := func() *HandedCalls {
		return &HandedCalls{StateDir: stateDir, ProjectID: "proj-1", Go: func(f func()) { f() }, Finishers: map[string]Finisher{
			"t": func(_ context.Context, kept *keptCall) *mcp.CallToolResult {
				var steps string
				if err := kept.steps(&steps); err != nil {
					t.Error(err)
				}
				runs <- steps
				return nil
			}}}
	}
	kept := keepCall(context.WithValue(t.Context(), handedCallsKey{}, zcp()), "t", "its steps")
	zcp().TakeUp(t.Context())
	if len(runs) != 0 {
		t.Fatal("another zcp took up a call whose zcp lives")
	}
	kept.release()
	zcp().TakeUp(t.Context())
	zcp().TakeUp(t.Context())
	if len(runs) != 1 || <-runs != "its steps" {
		t.Errorf("the call went on %d times after its zcp ended, want once with its steps", len(runs))
	}
}

// witness: internal/tools/env_finish.go | ctx = context.WithoutCancel(ctx) // a caller → _ = ctx // a caller
func TestKeptCall_PFKeptCut_ACallersLeavingCutsNoStep(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		client := aiKeyMock().WithPushes(make(chan struct{})).
			WithProcess(&platform.Process{ID: "proc-projenvset", Status: platform.ProcessStatusRunning})
		ctx, leave := context.WithCancel(t.Context())
		began := time.Now()
		time.AfterFunc(2*time.Second, leave)
		time.AfterFunc(5*time.Second, func() {
			client.WithProcess(&platform.Process{ID: "proc-projenvset", Status: platform.ProcessStatusFinished})
		})
		finishEnvChange(ctx, client, "proj-1", "zcp", envSteps{
			Input: EnvInput{Action: "set", Project: true}, Keys: []string{"NEBIUS_API_KEY"},
			Process: &platform.Process{ID: "proc-projenvset", Status: platform.ProcessStatusRunning}}, nil)
		if waited := time.Since(began); waited < 5*time.Second || client.CallCounts["RestartService"] != 1 {
			t.Errorf("%d restarts after %s, want the reader's one, after the change ended at 5s", client.CallCounts["RestartService"], waited)
		}
	})
}

// witness: internal/tools/env_finish.go | steps.Input.Variables = nil // → _ = steps //
func TestKeptCall_PFKeptSecret_TheRecordHoldsNoValue(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		client := aiKeyMock().WithPushes(make(chan struct{})).
			WithProcess(&platform.Process{ID: "proc-projenvset", Status: platform.ProcessStatusRunning})
		stateDir := t.TempDir()
		callTool(t, keptServer(client, stateDir), "zerops_env", map[string]any{
			"action": "set", "project": true, "variables": []string{"NEBIUS_API_KEY=not-for-the-disk"}, "follow": false})
		records := keptRecords(t, stateDir)
		if len(records) != 1 {
			t.Fatalf("records %v, want the set's", records)
		}
		raw, err := os.ReadFile(records[0])
		if err != nil {
			t.Fatal(err)
		}
		if got := string(raw); strings.Contains(got, "not-for-the-disk") || !strings.Contains(got, "NEBIUS_API_KEY") {
			t.Errorf("record %s, want the key without its value", got)
		}
		client.WithProcess(&platform.Process{ID: "proc-projenvset", Status: platform.ProcessStatusFinished})
		time.Sleep(time.Minute) // the call ends in the bubble
	})
}

// witness: internal/tools/env.go | if err == nil && proc == nil { → if err == nil {
func TestKeptCall_PFKeptRestart_AReaderStartedAgainSinceIsNotRestartedTwice(t *testing.T) {
	t.Parallel()
	finished := "2026-01-01T10:00:05Z"
	for _, tc := range []struct {
		name, action, created string
		restarts              int
	}{
		{"restarted by the zcp that ended", "stack.restart", "2026-01-01T10:00:06Z", 0},
		{"deployed since", "stack.build", "2026-01-01T10:00:06Z", 0},
		{"last started before the change", "stack.restart", "2026-01-01T10:00:04Z", 1},
		{"only scaled since", "stack.updateAutoscaling", "2026-01-01T10:00:06Z", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			since := platform.Process{ID: "proc-since", ActionName: tc.action, Status: platform.ProcessStatusFinished, Created: tc.created,
				ServiceStacks: []platform.ServiceStackRef{{ID: "svc-app"}}}
			client := aiKeyMock().WithProjectProcesses([]platform.Process{since}).WithProcess(&since).
				WithProcess(&platform.Process{ID: "proc-projenvset", Status: platform.ProcessStatusFinished, Finished: &finished})
			answer := getTextContent(t, settleEnvChange(t.Context(), client, "proj-1", "zcp", envSteps{
				Input: EnvInput{Action: "set", Project: true}, Keys: []string{"NEBIUS_API_KEY"},
				Process: &platform.Process{ID: "proc-projenvset", Created: "2026-01-01T10:00:00Z"},
			}, true, nil))
			if got := client.CallCounts["RestartService"]; got != tc.restarts {
				t.Errorf("%d restarts, want %d", got, tc.restarts)
			}
			if !strings.Contains(answer, `"restartedServices":["app"]`) {
				t.Errorf("answer %s does not say app restarted", answer)
			}
		})
	}
}
