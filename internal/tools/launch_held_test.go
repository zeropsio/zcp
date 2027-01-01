package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// holdLaunch holds the launch's lock the way another call mutating it does,
// until the test ends.
func holdLaunch(t *testing.T, stateDir, launchID string) {
	t.Helper()
	held, err := tryLaunchLock(stateDir, launchID)
	if err != nil {
		t.Fatalf("hold the launch: %v", err)
	}
	t.Cleanup(held.release)
}

// keptOpen is one admin mock behind every client the factory builds: each
// call's Close leaves it open for the next, as a fresh client would be.
type keptOpen struct {
	*platform.MockProjectAdminClient
}

func (keptOpen) Close() {}

// witness: internal/tools/launch_status_recovery.go | active.unansweredCreate() + launchAbandonGuidance → active.unansweredCreate()
// witness: internal/tools/workflow_launch_production.go | case p.Description == marker: → case p.Description != marker:
func TestLaunchResume_LaunchingWithoutProject_ReadsItsHandle(t *testing.T) {
	launchID := generateLaunchID("source-project-id", "myapp-prod")
	marked := func(id string) platform.Project {
		return platform.Project{ID: id, Name: "myapp-prod", Description: bundle.LaunchMarker(launchID)}
	}
	unmarked := platform.Project{ID: "someone-elses-id", Name: "myapp-prod", Description: "our shop"}
	tests := []struct {
		name   string
		held   bool
		staged bool
		// createSent: the call that ended had sent the create.
		createSent bool
		projects   []platform.Project
		// wantText is in the response; wantTarget the target project the
		// state records after it; wantStatus the state's status.
		wantText   string
		wantTarget string
		wantStatus topology.LaunchProductionStatus
		wantImport bool
	}{
		{"another call holds it", true, true, false, nil, "another call holds this launch", "", topology.LaunchStatusLaunching, false},
		{"its call ended before the create", false, true, false, nil, "", "new-prod-id", topology.LaunchStatusLaunched, true},
		{"its call ended before the create, a project of the name not its own", false, true, false,
			[]platform.Project{unmarked}, "", "new-prod-id", topology.LaunchStatusLaunched, true},
		{"its create made the project", false, true, true,
			[]platform.Project{marked("orphan-id"), unmarked, {ID: "other-id", Name: "other"}},
			"cannot verify", "orphan-id", topology.LaunchStatusLaunching, false},
		{"its create sent, no project of its own found", false, true, true, nil,
			"Mate will look for it.", "", topology.LaunchStatusLaunching, false},
		{"its create sent, only a project of the name not its own", false, true, true,
			[]platform.Project{unmarked}, "Mate cannot tell whether this project belongs to the launch.", "", topology.LaunchStatusLaunching, false},
		{"two marked projects", false, true, true, []platform.Project{marked("one"), marked("two")}, "Two projects carry this launch.", "", topology.LaunchStatusLaunching, false},
		{"its call ended, nothing staged", false, false, false, nil, "delegation-unavailable", "", topology.LaunchStatusLaunching, false},
	}
	t.Run("its call ended before the full state write", func(t *testing.T) { launchesAgainFromPreMint(t, launchID) })
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stateDir := withTempState(t)
			installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
			sourceClient := pLP3MockClient()
			if tt.staged {
				svc, err := ops.LookupService(context.Background(), sourceClient, "source-project-id", "app")
				if err != nil {
					t.Fatalf("lookup app service: %v", err)
				}
				if _, err := ops.EnvSetService(context.Background(), sourceClient, svc.ID, ops.LaunchTokenKey(launchID), sentinelMintedToken, true); err != nil {
					t.Fatalf("pre-stage token: %v", err)
				}
			}
			seed := &launchState{
				LaunchID:              launchID,
				SourceProjectID:       "source-project-id",
				TargetProjectName:     "myapp-prod",
				TargetServiceHostname: "app",
				Status:                topology.LaunchStatusLaunching,
				TokenAcquisition:      "delegated",
				MintedTokenName:       "zcp-launch-myapp-prod",
				CreateSent:            tt.createSent,
			}
			if err := writeLaunchState(stateDir, seed); err != nil {
				t.Fatalf("seed state: %v", err)
			}
			// Written a day ago: the age of a held launch frees nothing.
			seed.LastUpdate = time.Now().Add(-24 * time.Hour)
			if err := writeRawLaunchStateForTest(t, stateDir, seed); err != nil {
				t.Fatalf("seed state: %v", err)
			}
			if tt.held {
				holdLaunch(t, stateDir, launchID)
			}
			mockAdmin := happyMockAdmin().WithProjects(tt.projects).WithProject(&platform.Project{ID: "orphan-id"})
			defer setProjectAdminClientFactory(func(string, string, string) (platform.ProjectAdminClient, error) {
				return keptOpen{mockAdmin}, nil
			})()

			result, _, err := handleLaunchProduction(context.Background(), "source-project-id", sourceClient, nil, nil,
				delegatedPublishInput(), stateDir, pLP3ContainerRuntime(), pLP3SSHFrozen(), "")
			if err != nil {
				t.Fatalf("handleLaunchProduction: %v", err)
			}
			text := extractText(result)
			if tt.wantText != "" && !strings.Contains(text, tt.wantText) {
				t.Errorf("response lacks %q:\n%s", tt.wantText, text)
			}
			if got := mockAdmin.CapturedImportYAML != ""; got != tt.wantImport {
				t.Errorf("created the production project: %v, want %v", got, tt.wantImport)
			}
			state, err := readLaunchState(stateDir, launchID)
			if err != nil {
				t.Fatalf("read state: %v", err)
			}
			if state.TargetProjectID != tt.wantTarget || state.Status != tt.wantStatus {
				t.Errorf("state = %s / %q, want %s / %q", state.Status, state.TargetProjectID, tt.wantStatus, tt.wantTarget)
			}
			if got := sourceClient.CallCounts["MintDelegatedLaunchToken"]; got != 0 {
				t.Errorf("minted %d launch tokens, want none", got)
			}
			if !tt.createSent || len(tt.projects) != 0 {
				return
			}
			if !strings.Contains(text, "Zerops did not answer whether it made myapp-prod. Call the same launch again shortly. Mate will look for it.") || strings.Contains(text, "reset") {
				t.Error("an empty search should first offer another lookup")
			}
			for _, status := range []string{extractText(renderLaunchActiveRecovery(nil, state, nil)), launchOverlayAddendum(stateDir, "source-project-id")} {
				if !strings.Contains(status, "check Zerops") || !strings.Contains(status, "paid project") ||
					!strings.Contains(status, "confirmed reset") || !strings.Contains(status, "staged token") || strings.Contains(status, sentinelMintedTokenPrefix) {
					t.Error("status should explain when to abandon the launch and what reset loses")
				}
			}
			reset := WorkflowInput{ProductionProjectName: "myapp-prod"}
			first, _, err := handleLaunchReset(t.Context(), stateDir, "source-project-id", sourceClient, reset, "")
			if err != nil || !strings.Contains(extractText(first), "wouldDestroy") {
				t.Fatal("reset did not ask for confirmation")
			}
			reset.ConfirmDestructive = &DestructiveAck{Operation: launchResetOperation, AcknowledgedTargets: []string{"myapp-prod"}}
			second, _, err := handleLaunchReset(t.Context(), stateDir, "source-project-id", sourceClient, reset, "")
			if err != nil {
				t.Fatal(err)
			}
			report := unmarshalResetReport(t, second)
			if _, err := os.Stat(launchStatePath(stateDir, launchID)); !os.IsNotExist(err) || !report.StagedSecretDeleted || mockAdmin.CapturedDeleteProject != "" {
				t.Error("confirmed reset must remove only the record and staged token")
			}
		})
	}
}

// The pre-mint state of an older zcp names no stage service: a call that ended with it on disk ended
// before the full state write, so before the create — it launches again, with the token
// a prior attempt staged, minting nothing.
func launchesAgainFromPreMint(t *testing.T, launchID string) {
	t.Helper()
	stateDir := withTempState(t)
	installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
	sourceClient := pLP3MockClient()
	svc, err := ops.LookupService(context.Background(), sourceClient, "source-project-id", "app")
	if err != nil {
		t.Fatalf("lookup app service: %v", err)
	}
	if _, err := ops.EnvSetService(context.Background(), sourceClient, svc.ID, ops.LaunchTokenKey(launchID), sentinelMintedToken, true); err != nil {
		t.Fatalf("pre-stage token: %v", err)
	}
	if err := writeLaunchState(stateDir, &launchState{
		LaunchID:          launchID,
		SourceProjectID:   "source-project-id",
		TargetProjectName: "myapp-prod",
		Status:            topology.LaunchStatusLaunching,
		TokenAcquisition:  "delegated",
		MintedTokenName:   "zcp-launch-myapp-prod",
	}); err != nil {
		t.Fatalf("seed state: %v", err)
	}
	mockAdmin := happyMockAdmin().WithProjects([]platform.Project{{ID: "unrelated-id", Name: "other"}})
	defer setProjectAdminClientFactory(func(string, string, string) (platform.ProjectAdminClient, error) {
		return keptOpen{mockAdmin}, nil
	})()

	if _, _, err := handleLaunchProduction(context.Background(), "source-project-id", sourceClient, nil, nil,
		delegatedPublishInput(), stateDir, pLP3ContainerRuntime(), pLP3SSHFrozen(), ""); err != nil {
		t.Fatalf("handleLaunchProduction: %v", err)
	}
	state, err := readLaunchState(stateDir, launchID)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	if state.Status != topology.LaunchStatusLaunched || state.TargetProjectID != "new-prod-id" {
		t.Errorf("state = %s / %q, want launched / new-prod-id", state.Status, state.TargetProjectID)
	}
	if got := sourceClient.CallCounts["MintDelegatedLaunchToken"]; got != 0 {
		t.Errorf("minted %d launch tokens, want none", got)
	}
}

// witness: internal/tools/workflow_launch_production.go | state.takeServices(imported) → state.takeServices(nil)
func TestExecuteLaunchMutation_RecordsTheProjectBeforeAnythingElse(t *testing.T) {
	stateDir := withTempState(t)
	installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
	sourceClient := pLP3MockClient()
	launchID := generateLaunchID("source-project-id", "myapp-prod")
	mockAdmin := happyMockAdmin()
	var recorded string
	heldMidway := false
	mockAdmin.OnGrantSelfRole = func() {
		state, err := readLaunchState(stateDir, launchID)
		if err == nil {
			recorded = state.TargetProjectID
			if len(state.ImportedServices) != 1 || state.ImportedServices[0].ID != "svc-prod-app" || strings.Join(launchProcessIDs(state), ",") != "proc-1" {
				t.Errorf("import at grant = %+v, want svc-prod-app and proc-1", state.ImportedServices)
			}
		}
		other, err := tryLaunchLock(stateDir, launchID)
		heldMidway = errors.Is(err, errLaunchHeld)
		if err == nil {
			other.release()
		}
	}
	defer installMockAdminFactory(t, mockAdmin)()
	input := delegatedPublishInput()
	input.ConfirmLaunch = false
	input.LaunchKey = sentinelMintedToken

	if _, _, err := handleLaunchProduction(context.Background(), "source-project-id", sourceClient, nil, nil,
		input, stateDir, pLP3ContainerRuntime(), pLP3SSHFrozen(), ""); err != nil {
		t.Fatalf("handleLaunchProduction: %v", err)
	}
	if recorded != "new-prod-id" {
		t.Errorf("state's target project when the next call went out = %q, want new-prod-id", recorded)
	}
	if !heldMidway {
		t.Error("a second call could take the launch while the mutation ran")
	}
	if after, err := tryLaunchLock(stateDir, launchID); err != nil {
		t.Errorf("the launch is still held after its call returned: %v", err)
	} else {
		after.release()
	}
}

// TestExecuteLaunchMutation_UnansweredCreate_ReadsItsHandleNext: a create
// Zerops did not answer — the network, a timeout, its own 5xx — may have made
// the project. The launch stays `launching` and says so, and the next call
// reads its handle before creating anything; a create Zerops refused (4xx)
// made nothing and fails as before.
func TestExecuteLaunchMutation_UnansweredCreate_ReadsItsHandleNext(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus topology.LaunchProductionStatus
		wantText   string
	}{
		{"the network failed", platform.NewPlatformError(platform.ErrNetworkError, "connection reset", ""),
			topology.LaunchStatusLaunching, "did not answer"},
		{"the call timed out", platform.NewPlatformError(platform.ErrAPITimeout, "API request timed out", ""),
			topology.LaunchStatusLaunching, "did not answer"},
		{"its answer was lost", platform.NewPlatformError(platform.ErrZeropsWriteUncertain, "Zerops did not answer \"create and import a project\" (API request timed out): it may or may not have been done", ""),
			topology.LaunchStatusLaunching, "did not answer"},
		{"Zerops refused it", &platform.PlatformError{Code: platform.ErrInvalidParameter, Message: "projectNameInvalid", APICode: "projectNameInvalid"},
			topology.LaunchStatusFailed, "CreateAndImportProject failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stateDir := withTempState(t)
			installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
			sourceClient := pLP3MockClient()
			launchID := generateLaunchID("source-project-id", "myapp-prod")
			failing := platform.NewMockProjectAdminClient().WithImportError(tt.err)
			restore := setProjectAdminClientFactory(func(string, string, string) (platform.ProjectAdminClient, error) {
				return keptOpen{failing}, nil
			})
			input := delegatedPublishInput()
			input.ConfirmLaunch = false
			input.LaunchKey = sentinelMintedToken

			result, _, err := handleLaunchProduction(context.Background(), "source-project-id", sourceClient, nil, nil,
				input, stateDir, pLP3ContainerRuntime(), pLP3SSHFrozen(), "")
			restore()
			if err != nil {
				t.Fatalf("handleLaunchProduction: %v", err)
			}
			if text := extractText(result); !strings.Contains(text, tt.wantText) {
				t.Errorf("response lacks %q:\n%s", tt.wantText, text)
			}
			state, err := readLaunchState(stateDir, launchID)
			if err != nil {
				t.Fatalf("read state: %v", err)
			}
			if state.Status != tt.wantStatus || state.TargetProjectID != "" || !state.CreateSent {
				t.Fatalf("state = %s / %q / create sent %v, want %s with no project, its create sent",
					state.Status, state.TargetProjectID, state.CreateSent, tt.wantStatus)
			}
			if tt.wantStatus != topology.LaunchStatusLaunching {
				return
			}

			// The next call: Zerops had made the project after all.
			found := happyMockAdmin().WithProjects([]platform.Project{
				{ID: "made-id", Name: "myapp-prod", Description: bundle.LaunchMarker(launchID)},
			})
			defer setProjectAdminClientFactory(func(string, string, string) (platform.ProjectAdminClient, error) {
				return keptOpen{found}, nil
			})()
			if _, _, err := handleLaunchProduction(context.Background(), "source-project-id", sourceClient, nil, nil,
				input, stateDir, pLP3ContainerRuntime(), pLP3SSHFrozen(), ""); err != nil {
				t.Fatalf("next handleLaunchProduction: %v", err)
			}
			if found.CapturedImportYAML != "" {
				t.Error("the next call created the production project again")
			}
			state, err = readLaunchState(stateDir, launchID)
			if err != nil {
				t.Fatalf("read state: %v", err)
			}
			if state.Status != topology.LaunchStatusLaunching || state.TargetProjectID != "made-id" {
				t.Errorf("state = %s / %q, want launching / made-id", state.Status, state.TargetProjectID)
			}
		})
	}
}

// TestExecuteLaunchMutation_CreateNotSentUnrecorded: the launch records that
// its create is going out before it sends it; where that record cannot be
// written, nothing is created.
func TestExecuteLaunchMutation_CreateNotSentUnrecorded(t *testing.T) {
	stateDir := withTempState(t)
	installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
	launchProdDir := filepath.Join(stateDir, launchStateDir)
	if err := os.MkdirAll(launchProdDir, 0o755); err != nil {
		t.Fatalf("seed launch-production dir: %v", err)
	}
	if err := os.Chmod(launchProdDir, 0o500); err != nil {
		t.Fatalf("chmod launch-production dir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(launchProdDir, 0o755) })
	mockAdmin := happyMockAdmin()
	defer installMockAdminFactory(t, mockAdmin)()
	input := delegatedPublishInput()
	input.ConfirmLaunch = false
	input.LaunchKey = sentinelMintedToken

	result, _, err := handleLaunchProduction(context.Background(), "source-project-id", pLP3MockClient(), nil, nil,
		input, stateDir, pLP3ContainerRuntime(), pLP3SSHFrozen(), "")
	if err != nil {
		t.Fatalf("handleLaunchProduction: %v", err)
	}
	if text := extractText(result); !strings.Contains(text, "launch-state-write-failed") {
		t.Errorf("response must refuse on the unwritten record:\n%s", text)
	}
	if mockAdmin.CapturedImportYAML != "" {
		t.Error("created the production project with no record of the create")
	}
}

type blockedImportSave struct {
	keptOpen
	tmp         string
	keepBlocked bool
}

func (a blockedImportSave) CreateAndImportProject(ctx context.Context, yaml string) (*platform.ImportResult, error) {
	result, err := a.keptOpen.CreateAndImportProject(ctx, yaml)
	if err := os.Mkdir(a.tmp, 0o700); err != nil {
		return nil, err
	}
	return result, err
}

func (a blockedImportSave) GetProcess(ctx context.Context, id string) (*platform.Process, error) {
	if !a.keepBlocked {
		if err := os.Remove(a.tmp); err != nil {
			return nil, err
		}
	}
	return a.keptOpen.GetProcess(ctx, id)
}

// witness: internal/tools/workflow_launch_production.go | if importSaveErr == nil { → if true {
func TestExecuteLaunchMutation_LTSaveImport_FollowSavesTheResultAfterAWriteFailure(t *testing.T) {
	for _, tc := range []struct {
		name        string
		keepBlocked bool
	}{
		{"only the first save fails", false},
		{"both saves fail", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := withTempState(t)
			installLaunchGateReady(t, dir, "app", canonicalLaunchTestRemoteURL)
			id := generateLaunchID("source-project-id", "myapp-prod")
			admin := blockedImportSave{keptOpen{happyMockAdmin()}, launchStatePath(dir, id) + ".tmp", tc.keepBlocked}
			admin.OnGrantSelfRole = func() { t.Error("grant before saving the import") }
			defer setProjectAdminClientFactory(func(string, string, string) (platform.ProjectAdminClient, error) {
				return admin, nil
			})()
			input := delegatedPublishInput()
			input.ConfirmLaunch = false
			input.LaunchKey = sentinelMintedToken
			result, _, err := handleLaunchProduction(t.Context(), "source-project-id", pLP3MockClient(), nil, nil, input, dir, pLP3ContainerRuntime(), pLP3SSHFrozen(), "")
			if err != nil {
				t.Fatal(err)
			}
			state, err := readLaunchState(dir, id)
			if tc.keepBlocked {
				if err != nil || !state.CreateSent || state.TargetProjectID != "" || !strings.Contains(extractText(result), "could not save the import result") {
					t.Error("an unsaved import must keep the create recorded and report the failed save")
				}
				return
			}
			if err != nil || state.Status != topology.LaunchStatusLaunched || state.TargetProjectID != "new-prod-id" ||
				len(state.ImportedServices) != 1 || state.ImportedServices[0].ID != "svc-prod-app" ||
				strings.Join(launchProcessIDs(state), ",") != "proc-1" || admin.CapturedGetProcessID != "proc-1" {
				t.Error("follow did not save the completed import")
			}
			if text := extractText(result); !strings.Contains(text, "Production stands and nothing runs in it yet.") || strings.Contains(text, sentinelMintedTokenPrefix) {
				t.Error("missing first release guidance or exposed token")
			}
			scanLaunchStateDirForSentinels(t, dir, sentinelMintedTokenPrefix)
		})
	}
}
