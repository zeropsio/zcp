package tools

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// stagingCutOff writes a variable and then answers with an error, or ends the
// process.
type stagingCutOff struct {
	*platform.Mock
	dies bool
}

func (c stagingCutOff) CreateServiceEnvVar(ctx context.Context, serviceID, key, content string, sensitive bool) (*platform.Process, error) {
	if _, err := c.Mock.CreateServiceEnvVar(ctx, serviceID, key, content, sensitive); err != nil {
		return nil, err
	}
	if c.dies {
		panic("the process ended")
	}
	return nil, platform.NewPlatformError(platform.ErrAPITimeout, "no answer", "")
}

// resetTwice resets the launch of name the way an agent does: asked, then
// acknowledged.
func resetTwice(t *testing.T, stateDir string, client platform.Client, projectID, name string) string {
	t.Helper()
	input := WorkflowInput{ProductionProjectName: name}
	if _, _, err := handleLaunchReset(context.Background(), stateDir, projectID, client, input, ""); err != nil {
		t.Fatal(err)
	}
	input.ConfirmDestructive = &DestructiveAck{Operation: launchResetOperation, AcknowledgedTargets: []string{name}}
	result, _, err := handleLaunchReset(context.Background(), stateDir, projectID, client, input, "")
	if err != nil {
		t.Fatal(err)
	}
	return getTextContent(t, result)
}

// LT-CUTOFF: the record names the token's service before the token is written.
// witness: internal/tools/launch_existing.go | 		TargetServiceHostname: runtimeHost, → 		TargetServiceHostname: "",
// witness: internal/tools/workflow_launch_production.go | 		if err := writeLaunchState(stateDir, state); err != nil { → 		if err := error(nil); err != nil {
// witness: internal/tools/launch_delegation.go | 		stagedToken{runtime: launchRuntimeHost(primaryRuntime), on: launchTokenHost(primaryRuntime, rt)}) → 		stagedToken{})
func TestLaunchStage_LTCutoff_TheResetFindsTheToken(t *testing.T) {
	// non-parallel: the launches swap the package's client factories.
	key := ops.LaunchTokenKey(generateLaunchID("source-project-id", "myapp-prod"))
	withKey := delegatedPublishInput()
	withKey.ConfirmLaunch, withKey.LaunchKey = false, sentinelMintedToken
	for into, input := range map[string]WorkflowInput{
		"a given project":              existingCompleteInput(),
		"a new project, the key given": withKey,
		"a new project, a key minted":  delegatedPublishInput(),
	} {
		for ended, dies := range map[string]bool{"its answer lost": false, "its process dead": true} {
			t.Run(into+", "+ended, func(t *testing.T) {
				stateDir := t.TempDir()
				installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
				defer installMockAdminFactory(t, happyMockAdmin())()
				defer setExistingProdTokenClientFactory(func(string, string) (platform.Client, error) {
					return existingTargetMock(expectedExistingProjectID, nil), nil
				})()
				client := pLP3MockClient().WithTokenDelegations(usableDelegation())
				func() {
					defer func() { _ = recover() }()
					_, _, err := handleLaunchProduction(context.Background(), "source-project-id", stagingCutOff{client, dies}, nil, nil,
						input, stateDir, pLP3ContainerRuntime(), pLP3SSHFrozen(), "")
					if err != nil {
						t.Error(err)
					}
				}()
				if !hasStaged(t, client, "svc-app", key) {
					t.Fatal("the case staged no token")
				}
				if state, err := readLaunchState(stateDir, generateLaunchID("source-project-id", "myapp-prod")); into == "a given project" && !dies &&
					(err != nil || !strings.Contains(state.LastError, expectedExistingProjectID)) {
					t.Errorf("%v: the record does not name the project to launch into again: %+v", err, state)
				}
				answer := resetTwice(t, stateDir, client, "source-project-id", "myapp-prod")
				if hasStaged(t, client, "svc-app", key) {
					t.Errorf("the reset leaves the launch's token staged: %s", answer)
				}
			})
		}
	}
}

// LT-PLACEKEPT: a Mate's key reads its staged token masked, so a retry may mint
// again, and its refusal keeps where the earlier token lies.
// witness: internal/tools/launch_delegation.go | earlier != nil && earlier.Status != topology.LaunchStatusReadyToLaunch → earlier != nil && earlier.Status == ""
func TestLaunchStage_LTPlacekept_ALaterMintRefusedKeepsIt(t *testing.T) {
	// non-parallel: the launches swap the package's client factories.
	key := ops.LaunchTokenKey(generateLaunchID("source-project-id", "myapp-prod"))
	stateDir := t.TempDir()
	installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
	defer installMockAdminFactory(t, happyMockAdmin())()
	earlier := earlierLaunch("source-project-id", canonicalLaunchTestRemoteURL, func(s *launchState) {
		s.LaunchID, s.TargetProjectName, s.TargetProjectID = generateLaunchID("source-project-id", "myapp-prod"), "myapp-prod", ""
		s.Status, s.CreateSent, s.TokenAcquisition = topology.LaunchStatusFailed, false, tokenAcquisitionDelegated
	})
	if err := writeLaunchState(stateDir, earlier); err != nil {
		t.Fatal(err)
	}
	client := pLP3MockClient().WithTokenDelegations(usableDelegation()).
		WithServiceEnv("svc-app", []platform.ServiceEnvVar{{ID: "own", Key: key, Masked: true}}).
		WithError("MintDelegatedLaunchToken", errors.New("no answer"))
	if _, _, err := handleLaunchProduction(context.Background(), "source-project-id", client, nil, nil,
		delegatedPublishInput(), stateDir, pLP3ContainerRuntime(), pLP3SSHFrozen(), ""); err != nil {
		t.Fatal(err)
	}
	if client.CallCount("MintDelegatedLaunchToken") != 1 {
		t.Fatal("the case minted nothing")
	}
	answer := resetTwice(t, stateDir, client, "source-project-id", "myapp-prod")
	if hasStaged(t, client, "svc-app", key) {
		t.Errorf("the reset leaves the earlier attempt's token staged: %s", answer)
	}
}

func hasStaged(t *testing.T, client platform.Client, serviceID, key string) bool {
	t.Helper()
	envs, err := client.GetServiceEnv(context.Background(), serviceID)
	if err != nil {
		t.Fatal(err)
	}
	return slices.ContainsFunc(envs, func(e platform.ServiceEnvVar) bool { return e.Key == key })
}

// LT-HOSTGONE: a deleted service has no staged token; a list nobody answered
// says nothing.
// witness: internal/tools/launch_stage.go | errors.As(err, &pe) && pe.Code == platform.ErrServiceNotFound → errors.As(err, &pe) && pe.Code == platform.ErrNetworkError
// witness: internal/tools/launch_stage.go | return "", fmt.Errorf("locate push-source service %q: %w", host, err) → return "", nil
func TestLaunchStage_LTHostgone_TheTokenGivenAgainGoesOn(t *testing.T) {
	// non-parallel: captureAdminFactory mutates the package-global factory.
	for read, listErr := range map[string]error{"gone": nil, "unread": errors.New("no answer")} {
		stateDir := t.TempDir()
		seedConfirmState(t, stateDir, topology.LaunchStatusLaunched, time.Time{})
		captureAdminFactory(t, platform.NewMockProjectAdminClient())
		state, err := readLaunchState(stateDir, generateLaunchID("src-proj", "myapp-prod"))
		if err != nil {
			t.Fatal(err)
		}
		client := platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc-other", Name: "other"}})
		if listErr != nil {
			client.WithError("ListServicesDirect", listErr)
		}
		if refusal := restageLaunchToken(context.Background(), client, stateDir, state, "own-token", ""); (refusal != nil) != (listErr != nil) {
			t.Errorf("%s: %v, want it refused = %t", read, refusal, listErr != nil)
		}
	}
}
