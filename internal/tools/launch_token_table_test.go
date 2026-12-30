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
// witness: internal/tools/launch_delegation.go | 		stagedToken{runtime: launchRuntimeHost(primaryRuntime), on: host}) → 		stagedToken{})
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

type launchTokenReplacement struct {
	*platform.Mock
	beforeUpdate func()
}

func (c launchTokenReplacement) UpdateServiceEnvVar(ctx context.Context, id, key, content string, sensitive bool) (*platform.Process, error) {
	c.beforeUpdate()
	return c.Mock.UpdateServiceEnvVar(ctx, id, key, content, sensitive)
}

// witness: internal/tools/workflow_launch_production.go | if mintedName == "" && existing != nil { → if input.LaunchKey == "" && mintedName == "" && existing != nil {
func TestLaunchStage_LTKeychange_OnlyAStagedReplacementClearsTheName(t *testing.T) {
	for outcome, stageErr := range map[string]error{"refused": errors.New("refused"), "accepted": nil} {
		t.Run(outcome, func(t *testing.T) {
			stateDir := t.TempDir()
			installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
			defer installMockAdminFactory(t, happyMockAdmin())()
			const source = "source-project-id"
			input := delegatedPublishInput()
			input.ConfirmLaunch, input.LaunchKey = false, "replacement"
			earlier := earlierLaunch(source, canonicalLaunchTestRemoteURL, func(s *launchState) {
				s.LaunchID, s.TargetProjectName, s.TargetProjectID = generateLaunchID(source, input.ProductionProjectName), input.ProductionProjectName, ""
				s.Status, s.CreateSent = topology.LaunchStatusFailed, false
				s.TokenAcquisition, s.MintedTokenName = tokenAcquisitionDelegated, "first-token"
			})
			if err := writeLaunchState(stateDir, earlier); err != nil {
				t.Fatal(err)
			}
			client := pLP3MockClient().WithServiceEnv("svc-app", []platform.ServiceEnvVar{
				{ID: "own", Key: ops.LaunchTokenKey(earlier.LaunchID), Content: sentinelMintedToken},
			})
			if stageErr != nil {
				client.WithError("UpdateServiceEnvVar", stageErr)
			}
			var before *launchState
			replacement := launchTokenReplacement{client, func() {
				var err error
				before, err = readLaunchState(stateDir, earlier.LaunchID)
				if err != nil {
					t.Fatal(err)
				}
			}}
			if _, _, err := handleLaunchProduction(context.Background(), source, replacement, nil, nil,
				input, stateDir, pLP3ContainerRuntime(), pLP3SSHFrozen(), ""); err != nil {
				t.Fatal(err)
			}
			if before == nil || before.Status != topology.LaunchStatusLaunching || before.MintedTokenName != "first-token" || before.TokenAcquisition != tokenAcquisitionDelegated {
				t.Fatalf("record before replacement lost the minted token: %+v", before)
			}
			after, err := readLaunchState(stateDir, earlier.LaunchID)
			if err != nil {
				t.Fatal(err)
			}
			if stageErr != nil {
				if after.MintedTokenName != "first-token" || after.TokenAcquisition != tokenAcquisitionDelegated {
					t.Errorf("refused replacement lost the minted token: %+v", after)
				}
			} else if after.MintedTokenName != "" || after.TokenAcquisition != "" {
				t.Errorf("accepted replacement still names the minted token: %+v", after)
			}
		})
	}
}

// LT-PLACEKEPT: a Mate's key reads its staged token masked, so a retry may mint
// again, and its refusal keeps where the earlier token lies.
// witness: internal/tools/launch_delegation.go | if earlier.mayHaveStaged() { → if false {
// witness: internal/tools/launch_delegation.go | mintedName = cmp.Or(mintedName, earlier.MintedTokenName) → _ = cmp.Or(mintedName, earlier.MintedTokenName)
func TestLaunchStage_LTPlacekept_ALaterMintRefusedKeepsIt(t *testing.T) {
	// non-parallel: the launches swap the package's client factories.
	key := ops.LaunchTokenKey(generateLaunchID("source-project-id", "myapp-prod"))
	stateDir := t.TempDir()
	installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
	defer installMockAdminFactory(t, happyMockAdmin())()
	earlier := earlierLaunch("source-project-id", canonicalLaunchTestRemoteURL, func(s *launchState) {
		s.LaunchID, s.TargetProjectName, s.TargetProjectID = generateLaunchID("source-project-id", "myapp-prod"), "myapp-prod", ""
		s.Status, s.CreateSent, s.TokenAcquisition = topology.LaunchStatusFailed, false, tokenAcquisitionDelegated
		s.MintedTokenName = "zcp-made-before"
	})
	if err := writeLaunchState(stateDir, earlier); err != nil {
		t.Fatal(err)
	}
	client := pLP3MockClient().WithTokenDelegations(usableDelegation()).
		WithServiceEnv("svc-app", []platform.ServiceEnvVar{{ID: "own", Key: key, Masked: true}}).
		WithError("MintDelegatedLaunchToken", platform.NewPlatformError(platform.ErrDelegationUnavailable, "refused", ""))
	if _, _, err := handleLaunchProduction(context.Background(), "source-project-id", client, nil, nil,
		delegatedPublishInput(), stateDir, pLP3ContainerRuntime(), pLP3SSHFrozen(), ""); err != nil {
		t.Fatal(err)
	}
	if client.CallCount("MintDelegatedLaunchToken") != 1 {
		t.Fatal("the case minted nothing")
	}
	if state, err := readLaunchState(stateDir, earlier.LaunchID); err != nil || state.MintedTokenName != "zcp-made-before" {
		t.Errorf("%v: the record lost the name of the token that is staged: %+v", err, state)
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

// LT-WHICHTOKEN: only the launch's own record says which token is its.
// witness: internal/tools/launch_prod_pipeline.go | 	case state.MintedTokenName != "": → 	case false:
// witness: internal/tools/launch_prod_pipeline.go | 	case state.deliveryKnown(): → 	case true:
// witness: internal/tools/workflow_launch_production.go | state.TokenAcquisition, state.MintedTokenName = existing.TokenAcquisition, existing.MintedTokenName → _ = existing.MintedTokenName
func TestLaunchToken_LTWhichtoken_OnlyWhatTheRecordSays(t *testing.T) {
	// non-parallel: the retry swaps the package's client factories.
	stateDir := t.TempDir()
	installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
	const gave, unknown = "the one the user gave for this launch", "not known to zcp"
	for launched, tc := range map[string]struct {
		change      func(*launchState)
		want, never string
	}{
		"with the user's token": {func(s *launchState) { s.takeProject("p") }, gave, unknown},
		"with a minted token":   {func(s *launchState) { s.takeProject("p"); s.MintedTokenName = "zcp-made" }, `zcp made and named "zcp-made", unless the user has since given the launch call`, unknown},
		"by an older zcp":       {func(*launchState) {}, unknown, gave},
	} {
		state := earlierLaunch("src", canonicalLaunchTestRemoteURL, tc.change)
		advice := launchTokenLifecycleBlock(state, stateDir)
		for at, text := range map[string]string{"regenerate": advice["token"].(string), "stage again": restageWords(state)} {
			if !strings.Contains(text, tc.want) || strings.Contains(text, tc.never) {
				t.Errorf("%s, %s: want %q: %s", launched, at, tc.want, text)
			}
		}
		if !strings.Contains(advice["recommendation"].(string), regenerateWarning) {
			t.Errorf("%s: the advice to regenerate leaves out the other productions of the token: %v", launched, advice)
		}
	}

	failed := earlierLaunch("source-project-id", canonicalLaunchTestRemoteURL, func(s *launchState) {
		s.LaunchID, s.TargetProjectName, s.TargetProjectID = generateLaunchID("source-project-id", "myapp-prod"), "myapp-prod", ""
		s.Status, s.CreateSent = topology.LaunchStatusFailed, false
		s.TokenAcquisition, s.MintedTokenName = tokenAcquisitionDelegated, "zcp-made"
	})
	if err := writeLaunchState(stateDir, failed); err != nil {
		t.Fatal(err)
	}
	defer installMockAdminFactory(t, happyMockAdmin())()
	client := pLP3MockClient().WithTokenDelegations(usableDelegation()).
		WithServiceEnv("svc-app", []platform.ServiceEnvVar{{ID: "own", Key: ops.LaunchTokenKey(failed.LaunchID), Content: sentinelMintedToken}})
	if _, _, err := handleLaunchProduction(context.Background(), "source-project-id", client, nil, nil,
		delegatedPublishInput(), stateDir, pLP3ContainerRuntime(), pLP3SSHFrozen(), ""); err != nil {
		t.Fatal(err)
	}
	again, err := readLaunchState(stateDir, failed.LaunchID)
	if err != nil || again.TargetProjectID == "" || client.CallCount("MintDelegatedLaunchToken") != 0 || again.MintedTokenName != "zcp-made" {
		t.Errorf("%v: a retry with the staged token loses its name: %+v", err, again)
	}
}

// LT-LEFTOUT: the first launched runtime holds the token and names the delivery.
// witness: internal/tools/launch_existing.go | resolved, gateResult.Checks = keepAt(resolved, launched), → resolved, gateResult.Checks = resolved,
// witness: internal/tools/launch_existing.go | keepAt(resolved, launched), keepAt(gateResult.Checks, launched) → keepAt(resolved, launched), gateResult.Checks
func TestLaunchExisting_LTLeftout_TheLaunchedRuntimeHoldsTheToken(t *testing.T) {
	// non-parallel: the launch swaps the package's client factories.
	const workerRepo = "https://github.com/example/worker"
	stateDir := t.TempDir()
	seedLaunchGateReadyMeta(t, stateDir, "worker", workerRepo)
	seedLaunchGateReadyMeta(t, stateDir, "app", canonicalLaunchTestRemoteURL)
	installFakeLiveRemoteReader(t, map[string]string{"app": canonicalLaunchTestRemoteURL, "worker": workerRepo})
	target := existingTargetMock(expectedExistingProjectID, []platform.ServiceStack{launchService("app", "nodejs@22")})
	defer setExistingProdTokenClientFactory(func(string, string) (platform.Client, error) { return target, nil })()
	client := pLP3MockClient().WithServices([]platform.ServiceStack{launchService("app", "nodejs@22"), launchService("worker", "nodejs@22")})
	input := existingCompleteInput()
	input.TargetService = ""
	input.Promotables = []LaunchPromotableInput{{Hostname: "app"}, {Hostname: "worker"}}
	input.MergeStrategy = map[string]string{"app": mergeStrategySkip}
	result, _, err := handleLaunchProduction(context.Background(), "source-project-id", client, nil, nil,
		input, stateDir, pLP3ContainerRuntime(), pLP3SSHFrozen(), "")
	if err != nil {
		t.Fatal(err)
	}
	launchID := generateLaunchID("source-project-id", input.ProductionProjectName)
	state, err := readLaunchState(stateDir, launchID)
	if err != nil || state == nil {
		t.Fatalf("%v: no record: %s", err, extractText(result))
	}
	if key := ops.LaunchTokenKey(launchID); !hasStaged(t, client, "svc-worker", key) || hasStaged(t, client, "svc-app", key) {
		t.Errorf("want the token on worker alone: %s", extractText(result))
	}
	if state.TargetServiceHostname != "worker" || state.SourceRepoURL != workerRepo {
		t.Errorf("the delivery is %s from %s, want worker's", state.TargetServiceHostname, state.SourceRepoURL)
	}
}

// LT-ONEPLACE: a launch called again leaves its token in one service.
// witness: internal/tools/workflow_launch_production.go | clearEarlierToken(ctx, client, stateDir, corpus, existing, stagedOn) → clearEarlierToken(ctx, client, stateDir, corpus, nil, stagedOn)
// witness: internal/tools/launch_delegation.go | clearEarlierToken(ctx, client, stateDir, corpus, existing, host) → clearEarlierToken(ctx, client, stateDir, corpus, nil, host)
// witness: internal/tools/launch_delegation.go | 		stagedOn = existing.tokenHost() → 		_ = existing.tokenHost()
// witness: internal/tools/launch_existing.go | clearEarlierToken(ctx, sourceClient, stateDir, corpus, existing, stageHost) → clearEarlierToken(ctx, sourceClient, stateDir, corpus, nil, stageHost)
// witness: internal/tools/launch_promotables.go | launchRuntimeHost(r) == existing.TargetServiceHostname → false
func TestLaunchStage_LTOneplace_ARetryLeavesNoSecondToken(t *testing.T) {
	// non-parallel: the launches swap the package's client factories.
	earlier := earlierLaunch("source-project-id", canonicalLaunchTestRemoteURL, func(s *launchState) {
		s.LaunchID, s.TargetProjectName, s.TargetProjectID = generateLaunchID("source-project-id", "myapp-prod"), "myapp-prod", ""
		s.Status, s.CreateSent, s.TargetServiceHostname = topology.LaunchStatusFailed, false, "worker"
	})
	key := ops.LaunchTokenKey(earlier.LaunchID)
	withKey := delegatedPublishInput()
	withKey.ConfirmLaunch, withKey.LaunchKey = false, sentinelMintedToken
	readable := platform.ServiceEnvVar{ID: "own", Key: key, Content: "earlier-token"}
	masked := platform.ServiceEnvVar{ID: "own", Key: key, Masked: true}
	for into, tc := range map[string]struct {
		input  WorkflowInput
		staged platform.ServiceEnvVar
		token  string
	}{
		"a given project":                        {existingCompleteInput(), readable, sentinelExistingProdToken},
		"a new project, the key given":           {withKey, readable, sentinelMintedToken},
		"a new project, its staged token reused": {delegatedPublishInput(), readable, "earlier-token"},
		"a new project, minted anew":             {delegatedPublishInput(), masked, sentinelMintedToken},
	} {
		t.Run(into+", without the earlier service", func(t *testing.T) {
			stateDir := t.TempDir()
			installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
			if err := writeLaunchState(stateDir, earlier); err != nil {
				t.Fatal(err)
			}
			defer installMockAdminFactory(t, happyMockAdmin())()
			defer setExistingProdTokenClientFactory(func(string, string) (platform.Client, error) {
				return existingTargetMock(expectedExistingProjectID, nil), nil
			})()
			client := pLP3MockClient().WithTokenDelegations(usableDelegation()).
				WithMintedToken(platform.MintedToken{Token: sentinelMintedToken, TokenID: "minted-id"})
			services, err := client.ListServicesDirect(context.Background(), "source-project-id")
			if err != nil {
				t.Fatal(err)
			}
			worker := services[0]
			worker.ID, worker.Name = "svc-worker", "worker"
			client.WithServices(append(slices.Clone(services), worker)).
				WithServiceEnv("svc-worker", []platform.ServiceEnvVar{tc.staged})
			result, _, err := handleLaunchProduction(context.Background(), "source-project-id", client, nil, nil,
				tc.input, stateDir, pLP3ContainerRuntime(), pLP3SSHFrozen(), "")
			if err != nil {
				t.Fatal(err)
			}
			envs, err := client.GetServiceEnv(context.Background(), "svc-app")
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(envs, func(e platform.ServiceEnvVar) bool { return e.Key == key && e.Content == tc.token }) || hasStaged(t, client, "svc-worker", key) {
				t.Errorf("want the token on app alone: %s", extractText(result))
			}
		})
	}

	stateDir := t.TempDir()
	runtimes := launchAgainRuntimes(stateDir, WorkflowInput{Promotables: []LaunchPromotableInput{{Hostname: "app"}, {Hostname: "worker"}}}, earlier)
	if len(runtimes) != 2 || launchRuntimeHost(runtimes[0]) != "worker" || launchRuntimeHost(runtimes[1]) != "app" {
		t.Errorf("the retry's order moves the token from worker: %+v", runtimes)
	}
}

// LT-GIVENAGAIN: nothing is looked for with the token of a cut off launch into
// a given project, for it created none.
// witness: internal/tools/workflow_launch_production.go | if existing.TargetClientID == "" { // → if true { //
func TestLaunchExisting_LTGivenagain_TakesTheNewToken(t *testing.T) {
	// non-parallel: the launches swap the package's client factories.
	stateDir := t.TempDir()
	installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
	cutOff := earlierLaunch("source-project-id", canonicalLaunchTestRemoteURL, func(s *launchState) {
		s.LaunchID, s.TargetProjectName, s.TargetProjectID = generateLaunchID("source-project-id", "myapp-prod"), "myapp-prod", ""
		s.Status, s.CreateSent, s.TargetClientID, s.ImportedServices = topology.LaunchStatusLaunching, false, "user-client-id", nil
	})
	if err := writeLaunchState(stateDir, cutOff); err != nil {
		t.Fatal(err)
	}
	defer setProjectAdminClientFactory(func(token, _, _ string) (platform.ProjectAdminClient, error) {
		if token == "old-token" {
			return nil, platform.NewPlatformError(platform.ErrPermissionDenied, "the old token is refused", "")
		}
		return happyMockAdmin(), nil
	})()
	defer setExistingProdTokenClientFactory(func(string, string) (platform.Client, error) {
		return existingTargetMock(expectedExistingProjectID, nil), nil
	})()
	client := pLP3MockClient().WithServiceEnv("svc-app", []platform.ServiceEnvVar{{ID: "own", Key: ops.LaunchTokenKey(cutOff.LaunchID), Content: "old-token"}})
	result, _, err := handleLaunchProduction(context.Background(), "source-project-id", client, nil, nil,
		existingCompleteInput(), stateDir, pLP3ContainerRuntime(), pLP3SSHFrozen(), "")
	if err != nil {
		t.Fatal(err)
	}
	if answer := decodeLaunchResp(t, []byte(extractText(result))); answer.Status != topology.LaunchStatusLaunched {
		t.Errorf("want it launched with the new token: %s", extractText(result))
	}
}
