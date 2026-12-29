package tools

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// launchedInto are two productions launched from one repository and service,
// each into a given project with a token of its own.
type launchedInto struct {
	stateDir string
	client   *platform.Mock
	tokens   map[string]string // by production name
}

func launchTwo(t *testing.T) launchedInto {
	t.Helper()
	l := launchedInto{stateDir: t.TempDir(), client: pLP3MockClient(), tokens: map[string]string{"a-prod": "token-a", "b-prod": "token-b"}}
	installLaunchGateReady(t, l.stateDir, "app", canonicalLaunchTestRemoteURL)
	t.Cleanup(setExistingProdTokenClientFactory(func(token, _ string) (platform.Client, error) {
		id := strings.TrimPrefix(token, "token-")
		return existingTargetMock("project-"+id, nil).WithImportResult(&platform.ImportResult{
			ProjectID:     "project-" + id,
			ServiceStacks: []platform.ImportedServiceStack{{ID: "svc-prod-" + id, Name: "app"}},
		}), nil
	}))
	captureAdminFactory(t, platform.NewMockProjectAdminClient())
	for _, name := range []string{"a-prod", "b-prod"} {
		input := existingCompleteInput()
		input.ProductionProjectName, input.ExistingProjectID, input.ExistingProdToken = name, "project-"+name[:1], l.tokens[name]
		result, _, err := handleLaunchProduction(context.Background(), "source-project-id", l.client, nil, nil, input,
			l.stateDir, pLP3ContainerRuntime(), pLP3SSHFrozen(), "")
		if err != nil {
			t.Fatal(err)
		}
		if answer := decodeLaunchResp(t, []byte(extractText(result))); answer.Status != topology.LaunchStatusLaunched {
			t.Fatalf("%s: want it launched: %s", name, extractText(result))
		}
	}
	return l
}

// maskedSource answers every service variable masked, as a Mate's key reads it.
type maskedSource struct{ *platform.Mock }

func (c maskedSource) GetServiceEnv(ctx context.Context, serviceID string) ([]platform.ServiceEnvVar, error) {
	envs, err := c.Mock.GetServiceEnv(ctx, serviceID)
	envs = slices.Clone(envs)
	for i := range envs {
		envs[i].Content, envs[i].Masked = "", true
	}
	return envs, err
}

// againWith is the launch call made again with the production's token.
func againWith(name, token string) WorkflowInput {
	input := existingCompleteInput()
	input.ProductionProjectName, input.ExistingProjectID, input.ExistingProdToken, input.LaunchKey = name, "", "", token
	return input
}

func (l launchedInto) state(t *testing.T, name string) *launchState {
	t.Helper()
	state, err := readLaunchState(l.stateDir, generateLaunchID("source-project-id", name))
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func (l launchedInto) confirm(t *testing.T, name string) string {
	t.Helper()
	input := confirmInput(true)
	input.ProductionProjectName = name
	result, _, err := handleLaunchConfirmProduction(context.Background(), "source-project-id", l.client, input, l.stateDir, "")
	if err != nil || result.IsError {
		t.Fatalf("confirm %s: %v, %s", name, err, getTextContent(t, result))
	}
	return getTextContent(t, result)
}

var stagedKeyInCommand = regexp.MustCompile(`"\$(ZCP_LAUNCH_TOKEN\w*)"`)

// conveyed is the token secret.command would take into the repository.
func conveyed(t *testing.T, client platform.Client, block map[string]any) string {
	t.Helper()
	secret, _ := block["secret"].(map[string]any)
	command, _ := secret["command"].(string)
	key := stagedKeyInCommand.FindStringSubmatch(command)
	if key == nil {
		t.Fatalf("the command reads no staged token: %s", command)
	}
	envs, err := client.GetServiceEnv(context.Background(), "svc-app")
	if err != nil {
		t.Fatal(err)
	}
	for _, env := range envs {
		if env.Key == key[1] {
			return env.Content
		}
	}
	return ""
}

// LT-OWNKEY: each launch stages its token under a name of its own, and its end
// deletes that one alone.
// witness: internal/ops/env.go | return LaunchTokenEnvKey + "_" + strings.ToUpper(launchID[:min(8, len(launchID))]) → return LaunchTokenEnvKey + strings.ToUpper(launchID[:0])
func TestLaunchStage_LTOwnkey_EachDeliveryTakesItsOwnToken(t *testing.T) {
	// non-parallel: the launches swap the package's client factories.
	l := launchTwo(t)
	paths, secrets := map[string]bool{}, map[string]bool{}
	for name, token := range l.tokens {
		block := prodCDActionsBlock(l.stateDir, l.state(t, name))
		if got := conveyed(t, l.client, block); got != token {
			t.Errorf("%s takes %q, want %q", name, got, token)
		}
		path, secret := deliveryNames(t, block)
		paths[path], secrets[secret] = true, true
	}
	if len(paths) != 2 || len(secrets) != 2 {
		t.Errorf("two productions share a name: %v, %v", paths, secrets)
	}
	l.confirm(t, "b-prod")
	if got := conveyed(t, l.client, prodCDActionsBlock(l.stateDir, l.state(t, "a-prod"))); got != "token-a" {
		t.Errorf("once b is confirmed a takes %q", got)
	}
}

// LT-RENEWOWN: the renewal sets the secret the production's workflow reads.
// witness: internal/tools/launch_prod_pipeline.go | cmp.Or(d.repository, ownerRepoPlaceholder), d.names.SecretName, "" → cmp.Or(d.repository, ownerRepoPlaceholder), "ZEROPS_TOKEN_PROD", ""
func TestLaunchDelivery_LTRenewown_TheNameItWasGiven(t *testing.T) {
	// non-parallel: the launch swaps the package's client factories.
	stateDir := t.TempDir()
	installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
	block := launchAnswers()["a new project"](t, stateDir).ProdCD
	path, secret := deliveryNames(t, block)
	if path == firstWorkflowPath || secret == firstSecretName {
		t.Errorf("takes the names a production in no record here may have: %q, %q", path, secret)
	}
	state, err := readLaunchState(stateDir, generateLaunchID("source-project-id", "myapp-prod"))
	if err != nil {
		t.Fatal(err)
	}
	if renew := launchSecretRefreshCommand(stateDir, state); !strings.Contains(renew, "gh secret set "+secret+" ") {
		t.Errorf("renews another secret than %s: %s", secret, renew)
	}
}

// LT-OLDDELIVERY: a record of an older zcp proves no secret name.
// witness: internal/tools/launch_prod_pipeline.go | 	if !d.known { → 	if false {
func TestLaunchDelivery_LTOlddelivery_IsReadInTheRepository(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
	old := earlierLaunch("src", canonicalLaunchTestRemoteURL, func(*launchState) {})
	newer := earlierLaunch("src", canonicalLaunchTestRemoteURL, func(s *launchState) {
		s.LaunchID, s.TargetProjectName, s.CreatedAt = generateLaunchID("src", "newest-prod"), "newest-prod", time.Now()
	})
	for _, s := range []*launchState{old, newer} {
		if err := writeLaunchState(stateDir, s); err != nil {
			t.Fatal(err)
		}
	}
	renew := launchSecretRefreshCommand(stateDir, old)
	if strings.Contains(renew, "gh secret set ZEROPS_TOKEN") || !strings.Contains(renew, "svc-earlier") {
		t.Errorf("renews a secret the record does not prove, or names no service to look for: %s", renew)
	}
}

// LT-RENEWALL: the advice to regenerate a token covers every production that
// may have been given the same one.
// witness: internal/tools/launch_stage.go | return s.tokenHost() != "" && s.Status → return s != nil && s.Status
// witness: internal/tools/launch_confirm.go | if !other.hasProduction() && !other.needsStagedToken() { → if true {
// witness: internal/tools/launch_confirm.go | if !other.hasProduction() && !other.needsStagedToken() { → if !other.hasProduction() {
func TestLaunchConfirm_LTRenewall_EveryDeliveryOfTheToken(t *testing.T) {
	// non-parallel: the launches swap the package's client factories.
	l := launchTwo(t)
	_, secret := deliveryNames(t, prodCDActionsBlock(l.stateDir, l.state(t, "a-prod")))
	if err := writeLaunchState(l.stateDir, earlierLaunch("source-project-id", canonicalLaunchTestRemoteURL, func(s *launchState) {
		s.Status, s.TargetProjectID = topology.LaunchStatusFailed, "" // a retry of it uses its staged token
	})); err != nil {
		t.Fatal(err)
	}
	if err := writeLaunchState(l.stateDir, earlierLaunch("source-project-id", canonicalLaunchTestRemoteURL, func(s *launchState) {
		s.LaunchID, s.TargetProjectName = generateLaunchID("source-project-id", "unstaged-prod"), "unstaged-prod"
		s.Status, s.TargetProjectID, s.TargetServiceHostname = topology.LaunchStatusFailed, "", "" // it staged none
	})); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"b-prod", "b-prod"} { // the second answers a closed window
		answer := l.confirm(t, name)
		if !strings.Contains(answer, "a-prod") || !strings.Contains(answer, "earlier-prod") || !strings.Contains(answer, "gh secret set "+secret+" ") {
			t.Errorf("the advice to regenerate leaves out a-prod's delivery (%s): %s", secret, answer)
		}
		if strings.Contains(answer, "unstaged-prod") {
			t.Errorf("a launch that staged no token is said to have one: %s", answer)
		}
	}
}

// LT-REFUSEDKEY: a refused launch deletes its own token while another call
// holds the service's tokens.
// witness: internal/tools/launch_existing_refused.go | _, unstageErr := unstageLaunchToken(ctx, source, state) → unstageErr := error(nil)
func TestLaunchStage_LTRefusedkey_GoesWithoutTheHostsLock(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	seedConfirmState(t, stateDir, topology.LaunchStatusLaunching, time.Time{})
	state, err := readLaunchState(stateDir, generateLaunchID("src-proj", "myapp-prod"))
	if err != nil {
		t.Fatal(err)
	}
	state.TargetClientID = "org"
	key := ops.LaunchTokenKey(state.LaunchID)
	client := stagedSourceClient().WithServiceEnv("svc-dev", []platform.ServiceEnvVar{{ID: "own", Key: key, Content: "refused"}})
	release, refusal := takeStagedToken(stateDir, "src-proj", "appdev")
	if refusal != nil {
		t.Fatal(getTextContent(t, refusal))
	}
	endLaunchWithNothingImported(context.Background(), nil, client, platform.NewMock(), stateDir, state, nil, "the import", errors.New("refused"))
	release()
	if envs, _ := client.GetServiceEnv(context.Background(), "svc-dev"); slices.ContainsFunc(envs, func(e platform.ServiceEnvVar) bool { return e.Key == key }) {
		t.Error("the refused launch left its token staged, and no launch is left to delete it")
	}
}

// LT-LOOKUPAGAIN: a failed read settles nothing about the pipeline.
// witness: internal/tools/launch_pipeline.go | id = "pipeline-unread-" + hostname → id += ""
// witness: internal/tools/launch_pipeline.go | e.SkipReason != pipelineSkipReasonOptedOut → e.SkipReason == ""
// witness: internal/tools/workflow_launch_production.go | entry.pending() && entry.SkipReason == "" → entry.pending()
// witness: internal/tools/workflow_launch_production.go | resumeKey, tokErr := resolveLaunchWindowToken(ctx, client, projectID, existing, cmp.Or(input.LaunchKey, input.ExistingProdToken)) → resumeKey, tokErr := resolveLaunchWindowToken(ctx, client, projectID, existing, input.LaunchKey)
func TestLaunchPipeline_LTLookupagain_ADeniedReadIsReadAgain(t *testing.T) {
	// non-parallel: captureAdminFactory mutates the package-global factory.
	stateDir := t.TempDir()
	installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
	state := earlierLaunch("source-project-id", canonicalLaunchTestRemoteURL, func(s *launchState) {
		s.PipelineConfigurations = map[string]pipelineConfigEntry{"app": {SkipReason: "lookup-failed: denied"}}
	})
	if err := writeLaunchState(stateDir, state); err != nil {
		t.Fatal(err)
	}
	if len(pipelineBlockers(state, topology.BuildIntegrationNone)) == 0 {
		t.Error("a pipeline nobody could read is shown as nothing to do")
	}
	ids := map[string]bool{}
	for _, b := range pipelineBlockers(&launchState{PipelineConfigurations: map[string]pipelineConfigEntry{
		"app": {SkipReason: "lookup-failed: denied"}, "worker": {},
	}}, topology.BuildIntegrationNone) {
		ids[b.ID] = strings.Contains(b.Message, "launchKey")
	}
	if !ids["pipeline-unread-app"] || !ids["pipeline-not-configured-worker"] {
		t.Errorf("an unread pipeline is not told from a missing one: %v", ids)
	}
	state.PipelineCheckedAt = time.Now()
	if atom := pickPipelineAtomID(state, topology.BuildIntegrationNone); atom != "" {
		t.Errorf("a pipeline nobody could read is explained as %s", atom)
	}
	captureAdminFactory(t, platform.NewMockProjectAdminClient().WithServices([]platform.ServiceStack{{ID: "svc-earlier", Name: "app"}}).
		WithIntegrationStatus("svc-earlier", platform.IntegrationStatus{State: platform.IntegrationConfigured}))
	newProject := againWith("earlier-prod", "own-token")
	given := newProject
	given.LaunchKey, given.ExistingProjectID, given.ExistingProdToken = "", "earlier-pid", "own-token"
	for as, input := range map[string]WorkflowInput{"launchKey": newProject, "existingProdToken": given} {
		if err := writeLaunchState(stateDir, state); err != nil {
			t.Fatal(err)
		}
		if _, _, err := handleLaunchProduction(context.Background(), "source-project-id", maskedSource{pLP3MockClient()}, nil, nil,
			input, stateDir, pLP3ContainerRuntime(), pLP3SSHFrozen(), ""); err != nil {
			t.Fatal(err)
		}
		got, err := readLaunchState(stateDir, state.LaunchID)
		if err != nil || !got.PipelineConfigurations["app"].Configured {
			t.Errorf("%s: %+v, %v: want the pipeline read again with the right key", as, got.PipelineConfigurations, err)
		}
	}
}

// LT-NOBODYSKEY: a token an older zcp staged may be any launch's, so no
// delivery takes it.
// witness: internal/tools/workflow_launch_production.go | ghSecretSetFromStagedSecret(tokenHost, pipeline.SecretName, key, → ghSecretSetFromStagedSecret(tokenHost, pipeline.SecretName, ops.LaunchTokenEnvKey,
func TestLaunchStage_LTNobodyskey_IsNeverConveyed(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
	client := platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc-app", Name: "app"}}).
		WithServiceEnv("svc-app", []platform.ServiceEnvVar{{Key: ops.LaunchTokenEnvKey, Content: "somebody's"}})
	old := earlierLaunch("src", canonicalLaunchTestRemoteURL, func(*launchState) {})
	block := prodCDActionsBlock(stateDir, old)
	if got := conveyed(t, client, block); got != "" {
		t.Errorf("the delivery takes %q, a token of no known launch", got)
	}
	if steps := strings.Join(block["steps"].([]string), " "); !strings.Contains(steps, "launchKey=") || !strings.Contains(steps, "svc-earlier") && !strings.Contains(steps, "workflowFile.content") {
		t.Errorf("the steps do not say how the delivery gets its token: %s", steps)
	}
}

// LT-RESTAGE: a token given again is staged once it is shown to reach the
// production.
// witness: internal/tools/launch_pipeline.go | err := reachesProduction(ctx, client, state, token, apiHost); → err := error(nil);
// witness: internal/tools/workflow_launch_production.go | refusal := restageLaunchToken(ctx, client, stateDir, existing, token, apiHost); → refusal := (*mcp.CallToolResult)(nil);
func TestLaunchStage_LTRestage_OnlyATokenThatReachesTheProduction(t *testing.T) {
	// non-parallel: the launches swap the package's client factories.
	for name, tc := range map[string]struct {
		token, want string
		refused     bool
	}{
		"its own":   {"token-a", "token-a", false},
		"another's": {"token-b", "", true},
	} {
		t.Run(name, func(t *testing.T) {
			l := launchTwo(t)
			state := l.state(t, "a-prod")
			if _, err := ops.EnvDeleteServiceKeyIfPresent(context.Background(), l.client, "svc-app", ops.LaunchTokenKey(state.LaunchID)); err != nil {
				t.Fatal(err)
			}
			result, _, err := handleLaunchProduction(context.Background(), "source-project-id", l.client, nil, nil,
				againWith("a-prod", tc.token),
				l.stateDir, pLP3ContainerRuntime(), pLP3SSHFrozen(), "")
			if err != nil || result.IsError != tc.refused {
				t.Fatalf("refused = %t, want %t (%v): %s", result.IsError, tc.refused, err, extractText(result))
			}
			if got := conveyed(t, l.client, prodCDActionsBlock(l.stateDir, state)); got != tc.want {
				t.Errorf("a's delivery takes %q, want %q", got, tc.want)
			}
		})
	}
}

// LT-MOVEDREPO: a pair that pushes elsewhere since the launch conveys nothing
// before the person says which repository delivers.
// witness: internal/tools/launch_prod_pipeline.go | d.repository != "" && !strings.EqualFold(d.repository, to) → d.repository == "" && to == ""
// witness: internal/tools/launch_prod_pipeline.go | d.to, d.from, d.find(), → d.to, d.from, "",
func TestLaunchDelivery_LTMovedrepo_ThePersonSaysWhichDelivers(t *testing.T) {
	t.Parallel()
	for recorded, own := range map[string]bool{"by this zcp": true, "by an older zcp": false} {
		t.Run(recorded, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
			state := earlierLaunch("src", "https://github.com/acme/earlier.git", func(s *launchState) {
				if own {
					s.takeProject(s.TargetProjectID)
				}
			})
			block := prodCDActionsBlock(stateDir, state)
			question, _ := block["question"].(string)
			if block["secret"] != nil || !strings.Contains(question, "acme/earlier") {
				t.Errorf("want the person asked and no token conveyed: %v", block)
			}
			release := composeFirstReleaseBlock(topology.BuildIntegrationActions, state, movedDelivery(stateDir, state))
			if steps := strings.Join(release.NextSteps, " "); steps != question+" Release nothing before that." {
				t.Errorf("the first release does not wait for the answer: %s", steps)
			}
			names := ownProdPipeline(state)
			if !strings.Contains(question, names.SecretName) || !strings.Contains(question, names.WorkflowPath) {
				t.Errorf("the question leaves out the names the other repository needs: %s", question)
			}
			if looks := strings.Contains(question, "If one deploys to service id svc-earlier, keep it"); looks == own {
				t.Errorf("the workflow it may have already is looked for = %t, want %t: %s", looks, !own, question)
			}
			renew := launchSecretRefreshCommand(stateDir, state)
			if strings.Contains(renew, "-R acme/") || !strings.Contains(renew, "acme/earlier or "+ownerRepoOf(canonicalLaunchTestRemoteURL)) {
				t.Errorf("renews the secret of a repository nobody said delivers: %s", renew)
			}
			if named := strings.Contains(renew, names.SecretName); named != own {
				t.Errorf("the renewal names the new secret = %t, want %t: %s", named, own, renew)
			}
		})
	}
}

// LT-OWNNAMES: the project is part of a delivery's names.
// witness: internal/tools/launch_prod_pipeline.go | generateLaunchID(state.LaunchID, state.TargetProjectID)[:8] → generateLaunchID(state.LaunchID, "")[:8]
func TestLaunchDelivery_LTOwnnames_AlsoUnderTheSameName(t *testing.T) {
	t.Parallel()
	first, second := &launchState{LaunchID: "3f2a9c1e00000000"}, &launchState{LaunchID: "3f2a9c1e00000000"}
	first.takeProject("project-1")
	second.takeProject("project-2")
	if a, b := *first.ProdPipeline, *second.ProdPipeline; a.WorkflowPath == b.WorkflowPath || a.SecretName == b.SecretName {
		t.Errorf("two projects launched under one name share a delivery: %v, %v", a, b)
	}
}
