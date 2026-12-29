package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// launchEnds are the calls that end the launch of myapp-prod.
func launchEnds() map[string]func(stateDir string, client platform.Client) (*mcp.CallToolResult, error) {
	return map[string]func(stateDir string, client platform.Client) (*mcp.CallToolResult, error){
		"reset": func(stateDir string, client platform.Client) (*mcp.CallToolResult, error) {
			res, _, err := handleLaunchReset(context.Background(), stateDir, "src-proj", client, WorkflowInput{
				ProductionProjectName: "myapp-prod",
				ConfirmDestructive:    &DestructiveAck{Operation: launchResetOperation, AcknowledgedTargets: []string{"myapp-prod"}},
			}, "")
			return res, err
		},
		"confirm": func(stateDir string, client platform.Client) (*mcp.CallToolResult, error) {
			res, _, err := handleLaunchConfirmProduction(context.Background(), "src-proj", client, confirmInput(true), stateDir, "")
			return res, err
		},
		"refused by Zerops": func(stateDir string, client platform.Client) (*mcp.CallToolResult, error) {
			state, err := readLaunchState(stateDir, generateLaunchID("src-proj", "myapp-prod"))
			if err != nil {
				return nil, err
			}
			state.TargetClientID = "org"
			endLaunchWithNothingImported(context.Background(), nil, client, platform.NewMock(), stateDir, state, nil, "the import", errors.New("refused"))
			return &mcp.CallToolResult{}, nil
		},
	}
}

// otherLaunch is a launch of the same service under another production name.
func otherLaunch(change func(*launchState)) *launchState {
	s := &launchState{
		LaunchID:              generateLaunchID("src-proj", "other-prod"),
		SourceProjectID:       "src-proj",
		TargetProjectName:     "other-prod",
		TargetProjectID:       "other-pid",
		TargetServiceHostname: "appdev",
		CreateSent:            true,
		Status:                topology.LaunchStatusLaunched,
	}
	change(s)
	return s
}

// LT-TOKENKEPT: the end of one launch keeps the staged token while another
// launch of the service needs it.
// witness: internal/tools/launch_stage.go | 	if len(end.neededBy) > 0 { → 	if false {
// witness: internal/tools/launch_stage.go | s.WindowClosedAt.IsZero() && → true &&
// witness: internal/tools/launch_stage.go | s.Status != topology.LaunchStatusReadyToLaunch && → true &&
// witness: internal/tools/launch_stage.go | s.tokenHost() == state.tokenHost() && → true &&
// witness: internal/tools/launch_stage.go | s.SourceProjectID == state.SourceProjectID && → true &&
func TestLaunchStage_LTTokenkept_TheLastLaunchDeletesIt(t *testing.T) {
	// non-parallel: captureAdminFactory mutates the package-global factory.
	others := map[string]struct {
		launch *launchState
		kept   bool
	}{
		"launched, window open": {otherLaunch(func(*launchState) {}), true},
		"launching":             {otherLaunch(func(s *launchState) { s.Status, s.TargetProjectID = topology.LaunchStatusLaunching, "" }), true},
		"failed, retried with the staged token": {otherLaunch(func(s *launchState) {
			s.Status, s.TargetProjectID = topology.LaunchStatusFailed, ""
		}), true},
		"window closed":   {otherLaunch(func(s *launchState) { s.WindowClosedAt = time.Now() }), false},
		"only previewed":  {otherLaunch(func(s *launchState) { s.Status = topology.LaunchStatusReadyToLaunch }), false},
		"another service": {otherLaunch(func(s *launchState) { s.TargetServiceHostname = "workerdev" }), false},
		"another project": {otherLaunch(func(s *launchState) { s.SourceProjectID = "src-other" }), false},
		"refused before its import": {otherLaunch(func(s *launchState) {
			s.Status, s.TargetProjectID, s.TargetClientID, s.CreateSent = topology.LaunchStatusFailed, "", "org", false
		}), false},
	}
	t.Run("reset, the other unreadable", unreadableRecordKeepsToken)
	for end, call := range launchEnds() {
		for name, other := range others {
			t.Run(end+", the other "+name, func(t *testing.T) {
				stateDir := t.TempDir()
				seedConfirmState(t, stateDir, topology.LaunchStatusLaunched, time.Time{})
				if err := writeLaunchState(stateDir, other.launch); err != nil {
					t.Fatal(err)
				}
				client := stagedSourceClient()
				captureAdminFactory(t, platform.NewMockProjectAdminClient())

				result, err := call(stateDir, client)
				if err != nil || result.IsError {
					t.Fatalf("%v, %+v, want the launch ended", err, result)
				}
				if kept := stagedTokenValue(t, client, "svc-dev") != ""; kept != other.kept {
					t.Errorf("staged token kept = %t, want %t", kept, other.kept)
				}
				if other.kept && end != "refused by Zerops" && !strings.Contains(getTextContent(t, result), "other-prod") {
					t.Errorf("the answer does not name the launch that needs the token: %s", getTextContent(t, result))
				}
			})
		}
	}
}

// unreadableRecordKeepsToken: a record zcp cannot read may be a launch that
// needs the token.
func unreadableRecordKeepsToken(t *testing.T) {
	t.Helper()
	stateDir := t.TempDir()
	seedConfirmState(t, stateDir, topology.LaunchStatusLaunched, time.Time{})
	torn := filepath.Join(stateDir, launchStateDir, "torn.json")
	if err := os.WriteFile(torn, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	client := stagedSourceClient()
	captureAdminFactory(t, platform.NewMockProjectAdminClient())
	result, err := launchEnds()["reset"](stateDir, client)
	if err != nil || result.IsError {
		t.Fatalf("%v, %+v, want the launch reset", err, result)
	}
	if stagedTokenValue(t, client, "svc-dev") == "" || !strings.Contains(getTextContent(t, result), "torn.json") {
		t.Errorf("want the token kept and the record named: %s", getTextContent(t, result))
	}
}

// LT-TOKENGONE: confirm and reset finish when the staging service is gone.
// If the service list is unreadable, both refuse and keep the launch unchanged.
// witness: internal/tools/launch_stage.go | pe.Code == platform.ErrServiceNotFound → pe.Code == platform.ErrNetworkError
// witness: internal/tools/launch_reset.go | stageErr != nil && !errors.Is(stageErr, errTokenHostGone) → stageErr != nil
func TestLaunchStage_LTTokengone_OnlyAbsenceAllowsCleanup(t *testing.T) {
	ends := launchEnds()
	id := generateLaunchID("src-proj", "myapp-prod")
	for _, end := range []string{"confirm", "reset", "reset of a project zcp made"} {
		for name, listErr := range map[string]error{
			"service gone":      nil,
			"list unreadable":   platform.NewPlatformError(platform.ErrNetworkError, "the platform did not answer", ""),
			"list returned 404": &platform.PlatformError{Code: platform.ErrServiceNotFound, APICode: "projectNotFound"},
		} {
			t.Run(end+"/"+name, func(t *testing.T) {
				dir := t.TempDir()
				seedConfirmState(t, dir, topology.LaunchStatusLaunched, time.Time{})
				before, err := readLaunchState(dir, id)
				if err != nil {
					t.Fatal(err)
				}
				end, made := strings.CutSuffix(end, " of a project zcp made")
				if made {
					before.CreateSent = true
					if err := writeLaunchState(dir, before); err != nil {
						t.Fatal(err)
					}
				}
				client := platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc-other", Name: "other"}})
				if listErr != nil {
					client.WithError("ListServicesDirect", listErr)
				}
				result, err := ends[end](dir, client)
				if err != nil {
					t.Fatal(err)
				}
				after, readErr := readLaunchState(dir, id)
				if listErr != nil {
					if !result.IsError || readErr != nil || !reflect.DeepEqual(before, after) {
						t.Errorf("want refusal and unchanged launch, got %s, %+v, %v", getTextContent(t, result), after, readErr)
					}
					return
				}
				if result.IsError {
					t.Fatal(getTextContent(t, result))
				}
				if end == "reset" {
					if !errors.Is(readErr, ErrLaunchStateMissing) {
						t.Errorf("want the launch record removed, got %+v, %v", after, readErr)
					}
					if said := getTextContent(t, result); made && !strings.Contains(said, "prod-proj-123 still exists") {
						t.Errorf("the answer does not say that the project stays: %s", said)
					}
					return
				}
				body := getTextContent(t, result)
				if readErr != nil || after.WindowClosedAt.IsZero() || !strings.Contains(body, `"status":"window-closed"`) ||
					!strings.Contains(body, `"stagedSecretDeleted":false`) {
					t.Errorf("want the window closed with the secret already absent, got %s, %+v, %v", body, after, readErr)
				}
			})
		}
	}
}

// LT-TOKENCLOSED: a launch whose window is closed reads no token, though one
// stays staged for another launch.
// witness: internal/tools/launch_stage.go | host == "" || !state.WindowClosedAt.IsZero() → host == ""
func TestLaunchStage_LTTokenclosed_AClosedLaunchReadsNone(t *testing.T) {
	state := otherLaunch(func(s *launchState) { s.WindowClosedAt = time.Now() })
	if token, err := launchKeyFromStage(context.Background(), stagedSourceClient(), "src-proj", state); err != nil || token != "" {
		t.Errorf("a closed launch read a staged token (error %v)", err)
	}
}

// LT-TOKENBUSY: while one launch stages the token or decides its end, another
// launch of the service is refused and changes nothing.
// witness: internal/tools/launch_reset.go | takeStagedToken(stateDir, state.SourceProjectID, state.tokenHost()) → takeStagedToken(stateDir, "", "none")
// witness: internal/tools/launch_confirm.go | takeStagedToken(stateDir, state.SourceProjectID, state.tokenHost()) → takeStagedToken(stateDir, "", "none")
// witness: internal/tools/workflow_launch_production.go | takeStagedToken(stateDir, sourceProjectID, stagedOn) → takeStagedToken(stateDir, "", "none")
func TestLaunchStage_LTTokenbusy_AnotherLaunchIsRefused(t *testing.T) {
	// non-parallel: captureAdminFactory mutates the package-global factory.
	ends := launchEnds()
	for _, end := range []string{"reset", "confirm"} {
		t.Run(end, func(t *testing.T) {
			stateDir := t.TempDir()
			seedConfirmState(t, stateDir, topology.LaunchStatusLaunched, time.Time{})
			client := stagedSourceClient()
			captureAdminFactory(t, platform.NewMockProjectAdminClient())
			release, refusal := takeStagedToken(stateDir, "src-proj", "appdev")
			if refusal != nil {
				t.Fatal(getTextContent(t, refusal))
			}
			result, err := ends[end](stateDir, client)
			release()
			if err != nil || !result.IsError || stagedTokenValue(t, client, "svc-dev") == "" {
				t.Errorf("%v, %s, want it refused and the token there", err, getTextContent(t, result))
			}
			state, err := readLaunchState(stateDir, generateLaunchID("src-proj", "myapp-prod"))
			if err != nil || !state.WindowClosedAt.IsZero() {
				t.Errorf("the refused call changed the launch: %+v, %v", state, err)
			}
			if result, err = ends[end](stateDir, client); err != nil || result.IsError {
				t.Errorf("once the token is free: %v, %s, want it done", err, getTextContent(t, result))
			}
		})
	}
	t.Run("publish", func(t *testing.T) {
		stateDir := withTempState(t)
		installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
		client := pLP3MockClient().WithTokenDelegations(usableDelegation()).
			WithMintedToken(platform.MintedToken{Token: sentinelMintedToken, TokenID: "minted-id"})
		defer installMockAdminFactory(t, happyMockAdmin())()
		publish := func() string {
			t.Helper()
			result, _, err := handleLaunchProduction(context.Background(), "source-project-id", client, nil, nil,
				delegatedPublishInput(), stateDir, pLP3ContainerRuntime(), pLP3SSHFrozen(), "")
			if err != nil {
				t.Fatal(err)
			}
			return getTextContent(t, result)
		}
		release, refusal := takeStagedToken(stateDir, "source-project-id", "app")
		if refusal != nil {
			t.Fatal(getTextContent(t, refusal))
		}
		busy := publish()
		release()
		if !strings.Contains(busy, "another launch of") || client.CallCount("MintDelegatedLaunchToken") != 0 {
			t.Errorf("want the publish refused before it mints: %s", busy)
		}
		if again := publish(); !strings.Contains(again, `"status":"launched"`) {
			t.Errorf("once the token is free: %s, want it launched", again)
		}
	})
}

// LT-HELDWORDS: the refusal of a held launch says that a call holds it, not
// that the call changes something: a preview holds it too.
// witness: internal/tools/workflow_launch_production.go | Wait for that call to end → Another call is mid-mutation
func TestLaunchLock_LTHeldwords_ClaimNoChange(t *testing.T) {
	text := getTextContent(t, launchInProgressResponse())
	for _, wrong := range []string{"mutation", "in progress"} {
		if strings.Contains(text, wrong) {
			t.Errorf("says %q of a call that may only read: %s", wrong, text)
		}
	}
	if !strings.Contains(text, "another call holds this launch") {
		t.Errorf("does not say why: %s", text)
	}
}

// LT-KEYWINS: a call that passes its launch's own token acts with it, though
// another launch of the service staged its token over it.
// witness: internal/tools/launch_stage.go | 	if explicit != "" { → 	if explicit == "" {
func TestLaunchStage_LTKeywins_ThePassedTokenActs(t *testing.T) {
	// non-parallel: captureAdminFactory mutates the package-global factory.
	for name, call := range map[string]func(stateDir string, client platform.Client, input WorkflowInput) (*mcp.CallToolResult, any, error){
		"prod-ops": func(stateDir string, client platform.Client, input WorkflowInput) (*mcp.CallToolResult, any, error) {
			input.ProdOperation = "status"
			return handleLaunchProdOps(context.Background(), "src-proj", client, nil, input, stateDir, "")
		},
		"reset": func(stateDir string, client platform.Client, input WorkflowInput) (*mcp.CallToolResult, any, error) {
			state, err := readLaunchState(stateDir, generateLaunchID("src-proj", "myapp-prod"))
			if err != nil {
				return nil, nil, err
			}
			input.ConfirmDestructive = &DestructiveAck{Operation: launchResetOperation, AcknowledgedTargets: []string{"myapp-prod", state.TargetProjectID}}
			return handleLaunchReset(context.Background(), stateDir, "src-proj", client, input, "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			stateDir := t.TempDir()
			seedConfirmState(t, stateDir, topology.LaunchStatusLaunched, time.Time{})
			launchID := generateLaunchID("src-proj", "myapp-prod")
			state, err := readLaunchState(stateDir, launchID)
			if err != nil {
				t.Fatal(err)
			}
			state.CreateSent = true
			if err := writeLaunchState(stateDir, state); err != nil {
				t.Fatal(err)
			}
			captured := captureAdminFactory(t, platform.NewMockProjectAdminClient())
			if _, _, err := call(stateDir, stagedSourceClient(), WorkflowInput{ProductionProjectName: "myapp-prod", LaunchKey: "own-token"}); err != nil {
				t.Fatal(err)
			}
			if *captured != "own-token" {
				t.Errorf("acted with %q, want the token the call passed", *captured)
			}
		})
	}
}
