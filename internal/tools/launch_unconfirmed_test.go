package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/zeropsio/zcp/internal/ops/bundle"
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

// witness: internal/tools/workflow_launch_production.go | if existing.TargetProjectID != "" && len(launchProcessIDs(existing)) > 0 { → if false {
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

type cutImportAdmin struct {
	keptOpen
	creates, searches  int
	projects, services []string
}

func (a *cutImportAdmin) CreateAndImportProject(ctx context.Context, yaml string) (*platform.ImportResult, error) {
	a.creates++
	return a.keptOpen.CreateAndImportProject(ctx, yaml)
}

func (a *cutImportAdmin) ListProjects(ctx context.Context) ([]platform.Project, error) {
	a.searches++
	return a.keptOpen.ListProjects(ctx)
}

func (a *cutImportAdmin) GetProject(ctx context.Context, id string) (*platform.Project, error) {
	a.projects = append(a.projects, id)
	return a.keptOpen.GetProject(ctx, id)
}

func (a *cutImportAdmin) ListServices(ctx context.Context, id string) ([]platform.ServiceStack, error) {
	a.services = append(a.services, id)
	if len(a.services) == 2 {
		return nil, errors.New(sentinelMintedToken)
	}
	return a.keptOpen.ListServices(ctx, id)
}

// witness: internal/tools/workflow_launch_production.go | if _, err := admin.ListServices(ctx, state.TargetProjectID); err != nil { → if false {
func TestLaunchResume_LTCutImport_InspectWithoutImportingAgain(t *testing.T) {
	dir := withTempState(t)
	installLaunchGateReady(t, dir, "app", canonicalLaunchTestRemoteURL)
	src := pLP3MockClient()
	id := generateLaunchID("source-project-id", "myapp-prod")
	project := platform.Project{ID: "made-id", Name: "myapp-prod", Description: bundle.LaunchMarker(id)}
	mock := happyMockAdmin().
		WithImportError(platform.NewPlatformError(platform.ErrNetworkError, sentinelMintedToken, "")).
		WithProjects([]platform.Project{project}).
		WithProject(&project).
		WithServices([]platform.ServiceStack{{ID: sentinelMintedToken}})
	admin := &cutImportAdmin{keptOpen: keptOpen{mock}}
	admin.OnGrantSelfRole = func() { t.Fatal("unexpected grant") }
	defer setProjectAdminClientFactory(func(key, _, _ string) (platform.ProjectAdminClient, error) {
		if key != sentinelMintedToken {
			t.Fatal("wrong launch token")
		}
		return admin, nil
	})()
	input := delegatedPublishInput()
	input.ConfirmLaunch = false
	input.LaunchKey = sentinelMintedToken
	for i, want := range []string{"Zerops did not answer whether it made myapp-prod. Call the same launch again shortly. Mate will look for it.",
		"The production project exists. Mate cannot verify that its import finished, and the same launch called again answers the same. Ask the person to check its services in Zerops. If they are all there, a person manages production in Zerops from here. If not, a reset of this launch deletes the project, once the person agrees. Mate will not create another project.",
		"Mate could not check the production project in Zerops. Call the same launch again when access is available. Mate will not create another project."} {
		result, _, err := handleLaunchProduction(t.Context(), "source-project-id", src, nil, nil, input, dir, pLP3ContainerRuntime(), pLP3SSHFrozen(), "")
		if err != nil {
			t.Fatal(err)
		}
		text := extractText(result)
		if strings.Contains(text, sentinelMintedTokenPrefix) || !strings.Contains(text, want) {
			t.Errorf("call %d leaked data or missed guidance", i)
		}
		scanLaunchStateDirForSentinels(t, dir, sentinelMintedTokenPrefix)
		if i > 0 {
			var got map[string]any
			if json.Unmarshal([]byte(text), &got) != nil || len(got) != 5 || got["status"] != "launching" || got["phase"] != "launch-production-active" || got["workflow"] != "launch-production" || got["productionProjectId"] != "made-id" || got["guidance"] != want {
				t.Errorf("wrong interrupted response on call %d", i)
			}
			state, err := readLaunchState(dir, id)
			if err != nil || state.Status != topology.LaunchStatusLaunching || state.TargetProjectID != "made-id" || len(state.ImportedServices) != 0 {
				t.Errorf("wrong recorded import on call %d", i)
			}
		}
		input = WorkflowInput{ProductionProjectName: "myapp-prod", Workflow: workflowLaunchProduction}
	}
	if admin.creates != 1 || admin.searches != 1 || strings.Join(admin.projects, ",") != "made-id,made-id" || strings.Join(admin.services, ",") != "made-id,made-id" || src.CallCounts["MintDelegatedLaunchToken"] != 0 {
		t.Errorf("creates %d searches %d projects %v services %v", admin.creates, admin.searches, admin.projects, admin.services)
	}
}
