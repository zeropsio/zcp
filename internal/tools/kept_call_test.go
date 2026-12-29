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

	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/ops"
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
	RegisterDeployLocal(srv, client, okHTTP, "proj-1", nil, nil, stateDir, nil, nil)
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
	finished := process // the first call's poll still reads process
	finished.Status = platform.ProcessStatusFinished
	next := platform.NewMock().WithPushes(make(chan struct{})).WithServices([]platform.ServiceStack{listed}).WithProcess(&finished)
	client.WithProcess(&finished) // the first call ends too, in its own directory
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

// witness: internal/tools/kept_call.go | finish(ops.WithHandBack(context.WithoutCancel(ctx), func([]ops.StartedProcess) {}), kept) → finish(context.WithoutCancel(ctx), kept)
func TestKeptCall_PFKeptTold_TheWaitThatTookItUpIsNotHandedBackForIt(t *testing.T) {
	t.Parallel()
	calls := &HandedCalls{StateDir: t.TempDir(), ProjectID: "proj-1", Go: func(f func()) { f() }, Finishers: map[string]Finisher{
		"t": func(ctx context.Context, _ *keptCall) *mcp.CallToolResult {
			ops.TellStarted(ctx, ops.StartedProcess{ProcessID: "proc-1"})
			return nil
		}}}
	keepCall(context.WithValue(t.Context(), handedCallsKey{}, calls), "t", "its steps").release()
	calls.TakeUp(ops.WithHandBack(t.Context(), func(processes []ops.StartedProcess) {
		t.Errorf("the wait was told %v as its own processes", processes)
	}))
	if left := keptRecords(t, calls.StateDir); len(left) != 0 {
		t.Errorf("the call was not gone on with: %v", left)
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
		finishEnvChange(ctx, client, "proj-1", "", "zcp", envSteps{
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
			answer := getTextContent(t, settleEnvChange(t.Context(), client, "proj-1", "", "zcp", envSteps{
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

// takenUpBy has a zcp over stateDir, whose project client reads, finish every
// call left there, one after another.
func takenUpBy(t *testing.T, client platform.Client, stateDir string) {
	t.Helper()
	(&HandedCalls{StateDir: stateDir, ProjectID: "proj-1", Go: func(f func()) { f() }, Finishers: KeptCallFinishers(KeptCallDeps{
		Client: client, HTTPClient: okHTTP, ProjectID: "proj-1", StateDir: stateDir})}).TakeUp(t.Context())
	if left := keptRecords(t, stateDir); len(left) != 0 {
		t.Errorf("the finished calls are still kept: %v", left)
	}
}

// neverDeployed adopts each host in stateDir as a service no deploy landed on.
func neverDeployed(t *testing.T, stateDir string, hosts ...string) {
	t.Helper()
	for _, host := range hosts {
		if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{Hostname: host, Mode: topology.PlanModeSimple,
			GitPushState: topology.GitPushConfigured, BuildIntegration: topology.BuildIntegrationActions, BootstrappedAt: "2026-01-01"}); err != nil {
			t.Fatal(err)
		}
	}
}

func markedDeployed(t *testing.T, stateDir, host string) bool {
	t.Helper()
	meta, err := workflow.FindServiceMeta(stateDir, host)
	if err != nil || meta == nil {
		t.Fatalf("record of %s: %v, %v", host, meta, err)
	}
	return meta.FirstDeployedAt != ""
}

// witness: internal/tools/deploy_rollback.go | kept := keepCall(ctx, keptAppVersion, steps, steps.Put.Process.ProcessID) → var kept *keptCall
func TestKeptCall_PFKeptBack_AnAppVersionPutUpAgainIsFollowedNotAskedForAgain(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, version, running, from string }{
		{"a rollback", "av-old", platform.AppVersionStatusActive.String(), platform.BuildStatusBackup.String()},
		{"the newest again", appVersionLatest, "", platform.BuildStatusDeployFailed.String()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				api := platform.ServiceStack{ID: "svc-api", Name: "api", Status: platform.ReadServiceStatus("ACTIVE")}
				put := platform.Process{ID: "proc-put", ActionName: "stack.deploy.backup", Status: platform.ProcessStatusRunning}
				versions := []platform.AppVersionEvent{{ID: "av-old", ServiceStackID: "svc-api", Status: platform.ReadVersionStatus(tc.from), Sequence: 1}}
				if tc.running != "" {
					versions = append(versions, platform.AppVersionEvent{ID: "av-new", ServiceStackID: "svc-api", Status: platform.ReadVersionStatus(tc.running), Sequence: 2})
				}
				first := platform.NewMock().WithPushes(make(chan struct{})).WithServices([]platform.ServiceStack{api}).
					WithServiceAppVersions("svc-api", versions).WithAppVersionZeropsYaml("av-old", "run:\n  start: node .\n").
					WithRedeployAppVersionProcess(&put).WithProcess(&put)
				died := t.TempDir()
				callTool(t, keptServer(first, died), "zerops_deploy", map[string]any{"targetService": "api", "setup": "prod", "appVersion": tc.version, "follow": false})

				stateDir := diedWith(t, died)
				neverDeployed(t, stateDir, "api")
				put.Status = platform.ProcessStatusFinished
				next := platform.NewMock().WithPushes(make(chan struct{})).WithServices([]platform.ServiceStack{api}).WithProcess(&put)
				first.WithProcess(&put) // the first call ends too, in its own directory
				answer := getTextContent(t, callTool(t, keptServer(next, stateDir), "zerops_process", map[string]any{"action": "wait", "processIds": []string{put.ID}}))
				if !strings.Contains(answer, `"word":"deployed"`) {
					t.Errorf("wait answered %s, want the deploy's own result", answer)
				}
				if !markedDeployed(t, stateDir, "api") || len(next.CapturedRedeployAppVersion) != 0 {
					t.Errorf("marked deployed: %t, asked for again: %d times", markedDeployed(t, stateDir, "api"), len(next.CapturedRedeployAppVersion))
				}
				time.Sleep(time.Minute) // the first call ends in the bubble
			})
		})
	}
}

// witness: internal/tools/deploy_git_push.go | ops.IntegrationPush{At: steps.PushedAt, BuildID: steps.Builds[buildHost], → ops.IntegrationPush{At: steps.PushedAt,
// witness: internal/ops/progress.go | created.Before(firstAt) → created.After(firstAt)
func TestKeptCall_PFKeptPush_ATakenUpGitPushFollowsItsOwnBuild(t *testing.T) {
	t.Parallel()
	pushed := time.Now().Add(-time.Minute)
	at := func(after time.Duration) string { return pushed.Add(after).Format(time.RFC3339Nano) }
	client := platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc-app", Name: "app"}}).WithAppVersionEvents([]platform.AppVersionEvent{
		{ID: "before", ServiceStackID: "svc-app", Status: platform.BuildStatusBuildFailed.Status(), Created: at(-time.Minute)},
		{ID: "ours", ServiceStackID: "svc-app", Status: platform.BuildStatusBackup.Status(), Created: at(time.Second)},
		{ID: "theirs", ServiceStackID: "svc-app", Status: platform.BuildStatusBuildFailed.Status(), Created: at(2 * time.Second)},
	})
	for name, push := range map[string]gitPushSteps{
		"the record names its build":              {PushedAt: pushed.Add(-time.Hour), Builds: map[string]string{"app": "ours"}},
		"the push's zcp ended before it appeared": {PushedAt: pushed},
	} {
		stateDir := t.TempDir()
		neverDeployed(t, stateDir, "app")
		push.Result, push.Input = &ops.GitPushResult{Status: "PUSHED"}, DeploySSHInput{TargetService: "app"}
		calls := &HandedCalls{StateDir: stateDir, ProjectID: "proj-1"}
		keepCall(context.WithValue(t.Context(), handedCallsKey{}, calls), keptGitPush, push).release()
		takenUpBy(t, client, stateDir)
		if !markedDeployed(t, stateDir, "app") {
			t.Errorf("%s: it landed, and its service is not marked deployed", name)
		}
	}
}

// witness: internal/tools/deploy_git_push.go | kept = keepCall(ctx, keptGitPush, steps) → _ = steps
// witness: internal/tools/deploy_git_push.go | input.RemoteURL = "" // it → _ = input // it
// witness: internal/tools/kept_finishers.go | return finishGitPush(ctx, d, steps, true, kept, nil) → return finishGitPush(ctx, d, steps, true, nil, nil)
func TestKeptCall_PFKeptPushed_AGitPushIsKeptWithItsBuildOnceThatIsSeen(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stateDir := t.TempDir()
		neverDeployed(t, stateDir, "app")
		building := platform.AppVersionEvent{ID: "av-1", ServiceStackID: "svc-app", Status: platform.BuildStatusBuilding.Status(), Created: time.Now().Add(time.Second).Format(time.RFC3339Nano)}
		client := platform.NewMock().WithPushes(make(chan struct{})).WithServices([]platform.ServiceStack{{ID: "svc-app", Name: "app"}}).
			WithAppVersionEvents([]platform.AppVersionEvent{building})
		ctx := context.WithValue(t.Context(), handedCallsKey{}, &HandedCalls{StateDir: stateDir, ProjectID: "proj-1"})
		over := make(chan struct{})
		go func() {
			defer close(over)
			handleGitPush(ctx, client, "proj-1", &stubSSH{output: []byte("1")}, nil, nil, DeploySSHInput{TargetService: "app",
				RemoteURL: "https://a-token@example.test/app.git", Strategy: deployStrategyGitPush}, stateDir, runtime.Info{InContainer: true})
		}()
		namesItsBuild := func(whose string) {
			t.Helper()
			time.Sleep(3 * time.Second)
			records := keptRecords(t, stateDir)
			if len(records) != 1 {
				t.Fatalf("%s: records while the build runs: %v, want one", whose, records)
			}
			raw, err := os.ReadFile(records[0])
			if err != nil || !strings.Contains(string(raw), `"builds":{"app":"av-1"}`) || strings.Contains(string(raw), "a-token") {
				t.Errorf("%s: record %s (%v), want the build named and no token", whose, raw, err)
			}
		}
		namesItsBuild("the push")
		landed := building
		landed.Status = platform.AppVersionStatusActive.Status()
		client.WithAppVersionEvents([]platform.AppVersionEvent{landed})
		<-over
		if left := keptRecords(t, stateDir); len(left) != 0 {
			t.Errorf("the finished push is still kept: %v", left)
		}

		// A zcp that ended before the build appeared leaves a record without it.
		client.WithAppVersionEvents([]platform.AppVersionEvent{building})
		keepCall(ctx, keptGitPush, gitPushSteps{Result: &ops.GitPushResult{Status: "PUSHED"}, Input: DeploySSHInput{TargetService: "app"}, PushedAt: time.Now().Add(-time.Minute)}).release()
		taken := make(chan struct{})
		go func() {
			defer close(taken)
			takenUpBy(t, client, stateDir)
		}()
		namesItsBuild("the push taken up")
		client.WithAppVersionEvents([]platform.AppVersionEvent{landed})
		<-taken
	})
}

// witness: internal/tools/deploy_batch.go | if d.keep { → if !d.keep {
func TestKeptCall_PFKeptBatch_EachServiceOfABatchGoesOnAlone(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		builds := func(status string) *platform.Mock {
			return platform.NewMock().WithPushes(make(chan struct{})).WithServices([]platform.ServiceStack{
				{ID: "svc-src", Name: "appdev"}, {ID: "svc-api", Name: "api"}, {ID: "svc-web", Name: "web"},
			}).WithAppVersionEvents([]platform.AppVersionEvent{
				{ID: "av-api", ServiceStackID: "svc-api", Status: platform.ReadVersionStatus(status), Sequence: 1}, {ID: "av-web", ServiceStackID: "svc-web", Status: platform.ReadVersionStatus(status), Sequence: 1},
			})
		}
		client, died := builds("BUILDING"), t.TempDir()
		neverDeployed(t, died, "appdev", "api", "web")
		over := make(chan struct{})
		go func() {
			defer close(over)
			d := batchDeployer{client: client, httpClient: okHTTP, projectID: "proj-1", sshDeployer: &stubSSH{output: []byte("ok")}, stateDir: died, keep: true,
				authInfo: &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}}
			d.deploy(context.WithValue(t.Context(), handedCallsKey{}, &HandedCalls{StateDir: died, ProjectID: "proj-1"}), nil, []ops.DeployBatchTarget{
				{SourceService: "appdev", TargetService: "api", Setup: "prod"}, {SourceService: "appdev", TargetService: "web", Setup: "prod"}}, nil)
		}()
		time.Sleep(3 * time.Second)
		if records := keptRecords(t, died); len(records) != 2 {
			t.Fatalf("records while the batch builds: %v, want one a service", records)
		}
		stateDir := diedWith(t, died)
		neverDeployed(t, stateDir, "api", "web")
		client.WithAppVersionEvents([]platform.AppVersionEvent{
			{ID: "av-api", ServiceStackID: "svc-api", Status: platform.AppVersionStatusActive.Status(), Sequence: 1}, {ID: "av-web", ServiceStackID: "svc-web", Status: platform.AppVersionStatusActive.Status(), Sequence: 1}})
		takenUpBy(t, builds("ACTIVE"), stateDir)
		if !markedDeployed(t, stateDir, "api") || !markedDeployed(t, stateDir, "web") {
			t.Error("a service of the batch is not marked deployed after its zcp ended")
		}
		<-over
		if left := keptRecords(t, died); len(left) != 0 {
			t.Errorf("the finished batch is still kept: %v", left)
		}
	})
}
