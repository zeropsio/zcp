package tools

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
)

// witness: internal/tools/workflow_launch_production.go | 	if len(seen.Running) > 0 { → 	if false {
// witness: internal/tools/workflow_launch_production.go | proc, err := ops.FollowProcess(ctx, admin, pid, nil) → proc, err := ops.PollProcess(ctx, admin, pid, nil)
func TestFinalizeImportedRuntimes_PFLaunch_AProcessNotSeenToEndKeepsTheLaunchLaunching(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		mock := platform.NewMock().WithPushes(make(chan struct{})).WithError("GetProcess", platform.NewPlatformError(platform.ErrAPITimeout, "no answer", ""))
		state := &launchState{TargetProjectID: "prod-1", ImportedServices: []importedServiceEntry{{ID: "svc1", Name: "app", ProcessIDs: []string{"p1"}}}}
		outcome, seen := finalizeImportedRuntimes(t.Context(), mock, platform.NewMockProjectAdminClient(), state, pipelineCheckInputs{})
		if outcome != launchFinalizeUnconfirmed || state.Status != topology.LaunchStatusLaunching {
			t.Fatalf("outcome %v status %q, want not confirmed and still launching", outcome, state.Status)
		}
		text := extractText(launchUnconfirmedResponse(state, seen))
		for _, want := range []string{"Not confirmed yet", "p1", "zerops_process", "prod-1"} {
			if !strings.Contains(text, want) {
				t.Errorf("answer lacks %q:\n%s", want, text)
			}
		}
		if strings.Contains(text, `"status":"launched"`) {
			t.Errorf("answer says launched while p1 was not seen to end:\n%s", text)
		}
	})
}

// witness: internal/tools/workflow_launch_production.go | if existing.Status == topology.LaunchStatusLaunching && len(launchProcessIDs(existing)) > 0 { → if false {
func TestHandleLaunchProduction_PFLaunchFollow_ALaunchingLaunchIsLaunchedOnceEveryProcessEnded(t *testing.T) {
	stateDir := withTempState(t)
	installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
	launchID := generateLaunchID("source-id", "myapp-prod")
	if err := writeLaunchState(stateDir, &launchState{
		LaunchID: launchID, SourceProjectID: "source-id", TargetProjectID: "prod-1", TargetClientID: "org-1",
		TargetProjectName: "myapp-prod", Status: topology.LaunchStatusLaunching,
		ImportedServices: []importedServiceEntry{{ID: "svc-app", Name: "app", ProcessIDs: []string{"p1"}}},
	}); err != nil {
		t.Fatal(err)
	}
	defer installMockAdminFactory(t, platform.NewMockProjectAdminClient().
		WithProcess(&platform.Process{ID: "p1", Status: "FINISHED"}))()
	input := WorkflowInput{Workflow: workflowLaunchProduction, ProductionProjectName: "myapp-prod", TargetService: "app", LaunchKey: sentinelLaunchKey, SkipPipelineSetup: true}
	call, _, err := handleLaunchProduction(context.Background(), "source-id", platform.NewMock(), nil, nil, input, stateDir,
		runtime.Info{InContainer: true, ServiceName: "zcp"}, &launchSSHStub{}, "")
	if err != nil {
		t.Fatal(err)
	}
	state, err := readLaunchState(stateDir, launchID)
	if err != nil {
		t.Fatal(err)
	}
	if state.Status != topology.LaunchStatusLaunched {
		t.Errorf("status %q, want launched once p1 was seen to end:\n%s", state.Status, extractText(call))
	}
}

// witness: internal/tools/launch_existing.go | 		if uncertain { → 		if false {
// witness: internal/tools/workflow_launch_production.go | 		} else if state.Status == topology.LaunchStatusLaunching && !state.madeTarget() { → 		} else if false {
func TestLaunchExistingProject_PFLaunchImport_AnImportNotAnsweredIsUnconfirmedAndNotSentAgain(t *testing.T) {
	stateDir := t.TempDir()
	installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
	targetMock := existingTargetMock("expected-target-id", nil).
		WithError("ImportServices", platform.NewPlatformError(platform.ErrZeropsWriteUncertain, "Zerops did not answer", ""))
	defer setExistingProdTokenClientFactory(func(_, _ string) (platform.Client, error) {
		return targetMock, nil
	})()
	source := pLP3MockClient()
	for _, call := range []string{"the launch", "the same launch again"} {
		result, _, err := handleLaunchProduction(context.Background(), "source-project-id", source, nil, nil, existingCompleteInput(),
			stateDir, pLP3ContainerRuntime(), pLP3SSHFrozen(), "")
		if err != nil {
			t.Fatal(err)
		}
		text := extractText(result)
		for _, want := range []string{"may or may not have taken", "Nothing was sent again", "reset", "before any new import"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s: answer lacks %q:\n%s", call, want, text)
			}
		}
	}
	if sent := targetMock.CallCount("ImportServices"); sent != 1 {
		t.Errorf("the import was sent %d times, want once", sent)
	}
}
