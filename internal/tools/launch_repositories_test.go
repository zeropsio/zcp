package tools

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

const workerLaunchRemoteURL = "https://github.com/example/worker.git"

// twoRepositories is a source project whose app and worker have a repository
// each, and the production project both are launched into.
type twoRepositories struct {
	stateDir string
	client   *platform.Mock
	target   *platform.Mock
}

func newTwoRepositories(t *testing.T, worker ...seedMetaOption) twoRepositories {
	t.Helper()
	s := twoRepositories{
		stateDir: t.TempDir(),
		client:   pLP3MockClient().WithServices([]platform.ServiceStack{launchService("app", "nodejs@22"), launchService("worker", "nodejs@22")}),
		target: existingTargetMock(expectedExistingProjectID, nil).WithImportResult(&platform.ImportResult{
			ProjectID:     expectedExistingProjectID,
			ServiceStacks: []platform.ImportedServiceStack{{ID: "prod-app", Name: "app"}, {ID: "prod-worker", Name: "worker"}},
		}),
	}
	seedLaunchGateReadyMeta(t, s.stateDir, "app", canonicalLaunchTestRemoteURL)
	seedLaunchGateReadyMeta(t, s.stateDir, "worker", workerLaunchRemoteURL, worker...)
	installFakeLiveRemoteReader(t, map[string]string{"app": canonicalLaunchTestRemoteURL, "worker": workerLaunchRemoteURL})
	t.Cleanup(setExistingProdTokenClientFactory(func(string, string) (platform.Client, error) { return s.target, nil }))
	return s
}

func (s twoRepositories) launch(t *testing.T, client platform.Client, change func(*WorkflowInput)) string {
	t.Helper()
	input := existingCompleteInput()
	input.TargetService = ""
	input.Promotables = []LaunchPromotableInput{{Hostname: "app"}, {Hostname: "worker"}}
	change(&input)
	result, _, err := handleLaunchProduction(context.Background(), "source-project-id", client, nil, nil,
		input, s.stateDir, pLP3ContainerRuntime(), pLP3SSHFrozen(), "")
	if err != nil {
		t.Fatal(err)
	}
	return extractText(result)
}

func (s twoRepositories) state(t *testing.T) *launchState {
	t.Helper()
	state, err := readLaunchState(s.stateDir, generateLaunchID("source-project-id", "myapp-prod"))
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// repositoryBlocks are the answer's deliveries by the repository their secret
// command writes to.
func repositoryBlocks(t *testing.T, answer launchProductionResponse) map[string]map[string]any {
	t.Helper()
	others, _ := answer.ProdCD["otherRepositories"].([]any)
	blocks := make([]map[string]any, 0, 1+len(others))
	blocks = append(blocks, answer.ProdCD)
	for _, other := range others {
		block, _ := other.(map[string]any)
		blocks = append(blocks, block)
	}
	byRepository := map[string]map[string]any{}
	for _, block := range blocks {
		secret, _ := block["secret"].(map[string]any)
		command, _ := secret["command"].(string)
		_, after, _ := strings.Cut(command, " -R ")
		repository, _, _ := strings.Cut(after, ";")
		byRepository[strings.TrimSpace(repository)] = block
	}
	return byRepository
}

func workflowText(block map[string]any) string {
	file, _ := block["workflowFile"].(map[string]any)
	content, _ := file["content"].(string)
	return content
}

func blockSteps(block map[string]any) string {
	var steps []string
	switch list := block["steps"].(type) {
	case []string:
		steps = list
	case []any:
		for _, step := range list {
			text, _ := step.(string)
			steps = append(steps, text)
		}
	}
	return strings.Join(steps, " ")
}

// LT-FORMERHOST: an attempt that leaves a service takes its token from there
// under both names.
// witness: internal/tools/launch_stage.go | if _, err := endStagedToken(ctx, client, stateDir, earlier); err != nil { → if _, err := unstageLaunchToken(ctx, client, earlier); err != nil {
// witness: internal/tools/launch_stage.go | release, busy := takeStagedToken(stateDir, earlier.SourceProjectID, earlier.tokenHost()) → release, busy := takeStagedToken(stateDir, earlier.SourceProjectID, "")
func TestLaunchStage_LTFormerhost_NoTokenStaysBehind(t *testing.T) {
	// non-parallel: the launches swap the package's client factories.
	own := ops.LaunchTokenKey(generateLaunchID("source-project-id", "myapp-prod"))
	neighbour := func(change func(*launchState)) *launchState {
		return earlierLaunch("source-project-id", canonicalLaunchTestRemoteURL, func(s *launchState) {
			s.TargetServiceHostname = "worker"
			change(s)
		})
	}
	for name, tc := range map[string]struct {
		neighbour *launchState
		theirs    bool // the neighbour has a token under its own name
		held      bool // another call holds the former service's tokens
		refused   bool // Zerops refuses the import
		launched  bool
		stays     bool // the token of an older zcp
	}{
		"no other launch there":                        {launched: true},
		"an open launch of an older zcp there":         {neighbour: neighbour(func(*launchState) {}), launched: true, stays: true},
		"an open launch there with a token of its own": {neighbour: neighbour(func(*launchState) {}), theirs: true, launched: true},
		"a closed launch there":                        {neighbour: neighbour(func(s *launchState) { s.WindowClosedAt = time.Now() }), launched: true},
		"another call holds the tokens there":          {held: true, stays: true},
		"the import is refused on the new service":     {refused: true},
		"the import is refused, an open launch of old": {neighbour: neighbour(func(*launchState) {}), refused: true, stays: true},
	} {
		t.Run(name, func(t *testing.T) {
			stateDir := t.TempDir()
			installLaunchGateReady(t, stateDir, "app", canonicalLaunchTestRemoteURL)
			earlier := earlierLaunch("source-project-id", canonicalLaunchTestRemoteURL, func(s *launchState) {
				s.LaunchID, s.TargetProjectName, s.TargetProjectID = generateLaunchID("source-project-id", "myapp-prod"), "myapp-prod", ""
				s.Status, s.CreateSent, s.TargetServiceHostname = topology.LaunchStatusFailed, false, "worker"
			})
			staged := []platform.ServiceEnvVar{{ID: "old", Key: ops.LaunchTokenEnvKey, Content: "old-token"}, {ID: "own", Key: own, Content: "own-token"}}
			for _, s := range []*launchState{earlier, tc.neighbour} {
				if s == nil {
					continue
				}
				if err := writeLaunchState(stateDir, s); err != nil {
					t.Fatal(err)
				}
			}
			if tc.theirs {
				staged = append(staged, platform.ServiceEnvVar{ID: "theirs", Key: ops.LaunchTokenKey(tc.neighbour.LaunchID), Content: "their-token"})
			}
			target := existingTargetMock(expectedExistingProjectID, nil)
			if tc.refused {
				target.WithError("ImportServices", platform.NewPlatformError(platform.ErrInvalidParameter, "refused", ""))
			}
			defer setExistingProdTokenClientFactory(func(string, string) (platform.Client, error) { return target, nil })()
			client := pLP3MockClient().WithServices([]platform.ServiceStack{launchService("app", "nodejs@22"), launchService("worker", "nodejs@22")}).
				WithServiceEnv("svc-worker", staged)
			if tc.held {
				release, refusal := takeStagedToken(stateDir, "source-project-id", "worker")
				if refusal != nil {
					t.Fatal(getTextContent(t, refusal))
				}
				defer release()
			}
			result, _, err := handleLaunchProduction(context.Background(), "source-project-id", client, nil, nil,
				existingCompleteInput(), stateDir, pLP3ContainerRuntime(), pLP3SSHFrozen(), "")
			if err != nil {
				t.Fatal(err)
			}
			launched := strings.Contains(extractText(result), `"status":"launched"`)
			old, left := hasStaged(t, client, "svc-worker", ops.LaunchTokenEnvKey), hasStaged(t, client, "svc-worker", own)
			t.Logf("%-46s launched %-5t old name stays %-5t own name stays %t", name, launched, old, left)
			if launched != tc.launched || old != tc.stays || left != tc.held {
				t.Errorf("want launched %t, old name stays %t, own name stays %t: %s", tc.launched, tc.stays, tc.held, extractText(result))
			}
			if !tc.held && !tc.launched && hasStaged(t, client, "svc-app", own) {
				t.Error("the refused launch left its token on the new service")
			}
		})
	}
}

// LT-NEWSERVICES: a launch made again into the same project delivers its new
// services under names of its own.
// witness: internal/tools/launch_prod_pipeline.go | strings.Join(target, "::"))[:8] → target[0])[:8]
// witness: internal/tools/launch_prod_pipeline.go | if state.TargetClientID != "" { → if false {
func TestLaunchDelivery_LTNewservices_TheFirstOnesKeepTheirs(t *testing.T) {
	// non-parallel: the launches swap the package's client factories.
	s := newTwoRepositories(t)
	first := decodeLaunchResp(t, []byte(s.launch(t, s.client, func(in *WorkflowInput) {
		in.Promotables = in.Promotables[:1]
	})))
	path, secret := deliveryNames(t, first.ProdCD)
	again := s.state(t)
	if named := prodCDActionsBlock(s.stateDir, again); true {
		if p, n := deliveryNames(t, named); p != path || n != secret || !again.deliveryKnown() {
			t.Errorf("read again it takes %s and %s, first %s and %s", p, n, path, secret)
		}
	}
	resetTwice(t, s.stateDir, s.client, "source-project-id", "myapp-prod")
	s.target.WithServices([]platform.ServiceStack{launchService("app", "nodejs@22")}).
		WithImportResult(&platform.ImportResult{
			ProjectID:     expectedExistingProjectID,
			ServiceStacks: []platform.ImportedServiceStack{{ID: "prod-worker", Name: "worker"}},
		})
	text := s.launch(t, s.client, func(in *WorkflowInput) {
		in.MergeStrategy = map[string]string{"app": mergeStrategySkip}
	})
	second := decodeLaunchResp(t, []byte(text))
	if second.ProdCD == nil {
		t.Fatalf("no delivery: %s", text)
	}
	secondPath, secondSecret := deliveryNames(t, second.ProdCD)
	t.Logf("app alone: %s, %s; reset, then worker beside it: %s, %s", path, secret, secondPath, secondSecret)
	if secondPath == path || secondSecret == secret {
		t.Error("the second launch writes over the delivery of the first one's service")
	}
	if !strings.Contains(text, "zerops-prod-*.yml") {
		t.Errorf("nothing says that the first one's workflow stays: %s", text)
	}
	before := earlierLaunch("src", canonicalLaunchTestRemoteURL, func(s *launchState) {
		id := generateLaunchID(s.LaunchID, s.TargetProjectID)[:8]
		s.ProdPipeline = &prodPipeline{WorkflowPath: ".github/workflows/zerops-prod-" + id + ".yml", SecretName: "ZEROPS_TOKEN_PROD_" + strings.ToUpper(id)}
	})
	if before.deliveryKnown() {
		t.Error("names given by the launch and the project alone may be another launch's too, and pass for its own")
	}
	if !strings.Contains(blockSteps(prodCDActionsBlock(s.stateDir, before)), "First read every file in .github/workflows") {
		t.Error("the agent is not told to look for the workflow the version before gave it")
	}
}

// LT-OWNREPO: each repository delivers its own services and no others.
// witness: internal/tools/launch_parts.go | if len(keys) < 2 { → if len(keys) < 9 {
// witness: internal/tools/launch_parts.go | d.foreign = p.foreign → d.foreign = nil
// witness: internal/tools/workflow_build_integration.go | value := read(launch.tokenHost(), key) → value := read(gitHost, key)
// witness: internal/tools/launch_parts.go | 			delete(view.PipelineConfigurations, host) → 			_ = host
// witness: internal/tools/workflow_launch_production.go | case !entry.Configured && slices.Contains(byActions, h): → case false:
func TestLaunchDelivery_LTOwnrepo_EachServiceItsOwnCode(t *testing.T) {
	// non-parallel: the launches swap the package's client factories.
	s := newTwoRepositories(t)
	text := s.launch(t, s.client, func(*WorkflowInput) {})
	answer := decodeLaunchResp(t, []byte(text))
	blocks := repositoryBlocks(t, answer)
	for repository, want := range map[string]struct{ service, other, host string }{
		"example/myapp":  {"prod-app", "prod-worker", "app"},
		"example/worker": {"prod-worker", "prod-app", "worker"},
	} {
		block := blocks[repository]
		content := workflowText(block)
		t.Logf("%-15s deploys %s = %t, %s = %t", repository, want.service, strings.Contains(content, want.service), want.other, strings.Contains(content, want.other))
		if !strings.Contains(content, want.service) || strings.Contains(content, want.other) {
			t.Errorf("%s: want a workflow for %s alone:\n%s", repository, want.service, content)
			continue
		}
		secret, _ := block["secret"].(map[string]any)
		command, _ := secret["command"].(string)
		if !strings.Contains(command, " "+want.host+` 'printf %s "$GIT_TOKEN"'`) || !strings.Contains(command, ` app 'printf %s "$ZCP_LAUNCH_TOKEN_`) {
			t.Errorf("%s: want the pair's own git key and the launch's token from app: %s", repository, command)
		}
		release := `service="` + want.host + `"`
		if !strings.Contains(blockSteps(block), release) || !strings.Contains(strings.Join(answer.FirstRelease.NextSteps, " "), release) {
			t.Errorf("%s: nothing says to release %s: %v", repository, want.host, answer.FirstRelease.NextSteps)
		}
	}
	for _, row := range answer.PipelineSummary {
		if row.State != "github-actions" {
			t.Errorf("%s is delivered by its workflow, and the summary asks for more: %+v", row.Hostname, row)
		}
	}
	renew := launchSecretRefreshCommand(s.stateDir, s.state(t))
	if !strings.Contains(renew, "-R example/myapp ") || !strings.Contains(renew, "-R example/worker ") {
		t.Errorf("the renewal leaves a repository with the old token: %s", renew)
	}

	old := s.state(t)
	old.ProdPipeline = nil
	if steps := blockSteps(prodCDActionsBlock(s.stateDir, old)); !strings.Contains(steps, "prod-worker") || !strings.Contains(steps, "remove") {
		t.Errorf("a workflow of an older zcp goes on sending app's code to worker: %s", steps)
	}

	pair, err := workflow.FindServiceMeta(s.stateDir, "worker")
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		change func(*workflow.ServiceMeta)
		want   string
	}{
		"worker by the dashboard":      {func(m *workflow.ServiceMeta) { m.BuildIntegration = topology.BuildIntegrationWebhook }, "dashboard TAG integration"},
		"worker undecided":             {func(m *workflow.ServiceMeta) { m.BuildIntegration = topology.BuildIntegrationNone }, "ASK THE USER"},
		"worker's pair pushes nowhere": {func(m *workflow.ServiceMeta) { m.RemoteURL, m.ProdLaunches = "", nil }, "git-push-setup"},
	} {
		if err := workflow.UpdateServiceMeta(s.stateDir, "worker", func(m *workflow.ServiceMeta) error {
			m.RemoteURL, m.ProdLaunches = pair.RemoteURL, pair.ProdLaunches
			tc.change(m)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		body := getTextContent(t, launchLaunchedResponse(nil, s.state(t), s.stateDir))
		mixed := decodeLaunchResp(t, []byte(body))
		steps := strings.Join(mixed.FirstRelease.NextSteps, " ")
		blocked := slices.ContainsFunc(mixed.Blockers, func(b topology.Blocker) bool { return strings.HasSuffix(b.ID, "-worker") })
		t.Logf("%-29s worker's pipeline is asked for = %t; steps: %s", name, blocked, steps)
		if strings.Contains(workflowText(mixed.ProdCD), "prod-worker") || !strings.Contains(steps, tc.want) || !blocked ||
			slices.ContainsFunc(mixed.Blockers, func(b topology.Blocker) bool { return strings.HasSuffix(b.ID, "-app") }) {
			t.Errorf("%s: want app by Actions and worker told apart (%q): %s", name, tc.want, body)
		}
	}
}

// LT-TAGONLY: a delivery is ready only when a release tag of the service's
// repository starts it.
// witness: internal/tools/launch_pipeline.go | current.IsActive && strings.EqualFold(current.EventType, defaultPipelineEventType) && → current.IsActive &&
// witness: internal/tools/launch_pipeline.go | entry.Configured = current.IsActive && → entry.Configured =
// witness: internal/tools/launch_state.go | 	settlePipelines(stateDir, &s) →
// witness: internal/tools/launch_pipeline.go | sameRepositoryName(current, runtime.RepoURL) || → true ||
func TestLaunchPipeline_LTTagonly_AnyOtherIsNotReady(t *testing.T) {
	t.Parallel()
	tag := platform.IntegrationStatus{State: platform.IntegrationConfigured, Provider: "GITHUB", RepositoryFullName: "Acme/XY3",
		EventType: platform.IntegrationEventTag, TagRegex: "v.*", IsActive: true}
	for name, tc := range map[string]struct {
		change func(*platform.IntegrationStatus)
		why    string
	}{
		"a tag, written in another case": {func(*platform.IntegrationStatus) {}, ""},
		"a branch": {func(s *platform.IntegrationStatus) {
			s.EventType, s.BranchName = platform.IntegrationEventBranch, "main"
		}, "branch main"},
		"switched off":       {func(s *platform.IntegrationStatus) { s.IsActive = false }, "inactive"},
		"another repository": {func(s *platform.IntegrationStatus) { s.RepositoryFullName = "acme/other" }, "acme/other"},
	} {
		stateDir, state := firstReleaseTestState(t, topology.BuildIntegrationWebhook)
		state.LaunchID = generateLaunchID("src", "weather-prod")
		status := tag
		tc.change(&status)
		executeLaunchPipelineCheck(context.Background(), platform.NewMockProjectAdminClient().WithIntegrationStatus("prod-svc-9", status), state,
			pipelineCheckInputs{Runtimes: state.RuntimeProds})
		stored := *state
		stored.PipelineConfigurations = map[string]pipelineConfigEntry{"weather": {Configured: true, CurrentConfig: &pipelineConfigCurrent{
			RepositoryFullName: status.RepositoryFullName, EventType: string(status.EventType), BranchName: status.BranchName, IsActive: status.IsActive,
		}}}
		if err := writeLaunchState(stateDir, &stored); err != nil {
			t.Fatal(err)
		}
		before, err := readLaunchState(stateDir, state.LaunchID)
		if err != nil {
			t.Fatal(err)
		}
		for by, s := range map[string]*launchState{"read now": state, "recorded by the version before": before} {
			body := decodeLaunchResp(t, []byte(getTextContent(t, launchLaunchedResponse(nil, s, stateDir))))
			done, _ := prodOpsDoneBoundary(s, topology.BuildIntegrationWebhook)["done"].(bool)
			t.Logf("%-31s %-31s ready %-5t %s", name, by, done, body.PipelineSummary[0].State)
			if ready := tc.why == ""; done != ready || (len(body.Blockers) == 0) != ready || (body.PipelineSummary[0].State == "configured") != ready {
				t.Errorf("%s, %s: ready = %t, want %t: %+v %+v", name, by, done, ready, body.Blockers, body.PipelineSummary)
			} else if !ready && !strings.Contains(body.Blockers[0].Message, tc.why) {
				t.Errorf("%s, %s: the answer does not say why: %s", name, by, body.Blockers[0].Message)
			}
		}
	}
}

// LT-SKIPREVIEW: a skipped service stays part of the source that was reviewed.
// witness: internal/tools/launch_existing.go | SourceSnapshot:        reviewed, → SourceSnapshot:        func(bundle.SourceSnapshot) bundle.SourceSnapshot { return launchBundle.Baseline() }(reviewed),
func TestLaunchExisting_LTSkipreview_TheSameSourceGoesOn(t *testing.T) {
	// non-parallel: the launches swap the package's client factories.
	s := newTwoRepositories(t)
	s.target.WithServices([]platform.ServiceStack{launchService("app", "nodejs@22")})
	skip := func(in *WorkflowInput) { in.MergeStrategy = map[string]string{"app": mergeStrategySkip} }
	if text := s.launch(t, stagingCutOff{s.client, false}, skip); !strings.Contains(text, "launch-token-stage-failed") {
		t.Fatalf("the case lost no answer: %s", text)
	}
	if text := s.launch(t, s.client, skip); !strings.Contains(text, `"status":"launched"`) {
		t.Errorf("the unchanged source is refused: %s", text)
	}
}

// LT-UNREADSTEPS: the steps follow what is known of each service's pipeline.
// witness: internal/tools/launch_parts.go | case entry.SkipReason != "": → case entry.SkipReason == "never":
// witness: internal/tools/launch_parts.go | case entry.SkipReason == pipelineSkipReasonOptedOut: → case entry.SkipReason == "never":
func TestLaunchPipeline_LTUnreadsteps_NothingIsConfiguredTwice(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		entry       pipelineConfigEntry
		want, never []string
	}{
		"unread":     {pipelineConfigEntry{SkipReason: "lookup-failed: denied"}, []string{"could not be read"}, []string{"Configure the dashboard TAG", "configure the pipeline (", "ASK THE USER"}},
		"missing":    {pipelineConfigEntry{}, []string{"onfigure the pipeline ("}, nil},
		"configured": {pipelineConfigEntry{Configured: true}, nil, []string{"Configure the dashboard TAG", "configure the pipeline (", "ASK THE USER", "could not be read"}},
		"declined":   {pipelineConfigEntry{SkipReason: pipelineSkipReasonOptedOut}, []string{"no tag deploys"}, []string{"Configure the dashboard TAG", "configure the pipeline ("}},
	} {
		for _, family := range []topology.BuildIntegration{topology.BuildIntegrationWebhook, topology.BuildIntegrationNone} {
			stateDir, state := firstReleaseTestState(t, family)
			state.PipelineConfigurations = map[string]pipelineConfigEntry{"weather": tc.entry}
			body := decodeLaunchResp(t, []byte(getTextContent(t, launchLaunchedResponse(nil, state, stateDir))))
			said := body.Guidance + " " + strings.Join(body.FirstRelease.NextSteps, " ")
			t.Logf("%-10s %-8s %v", name, family, body.FirstRelease.NextSteps)
			for _, want := range tc.want {
				if !strings.Contains(said, want) {
					t.Errorf("%s, %s: want %q: %s", name, family, want, said)
				}
			}
			for _, never := range tc.never {
				if strings.Contains(said, never) {
					t.Errorf("%s, %s: says %q: %s", name, family, never, said)
				}
			}
		}
	}
}

// LT-CLOSEDSTEPS: a closed launch asks for no first release.
// witness: internal/tools/workflow_launch_production.go | if state == nil || !state.WindowClosedAt.IsZero() { → if state == nil {
// witness: internal/tools/workflow_launch_production.go | deleteAtom, checklistAtom, pipelineAtom = closedGuidance(stateDir, state), "", "" → _ = closedGuidance(stateDir, state)
func TestLaunchConfirm_LTClosedsteps_NothingOfALaunchUnderWay(t *testing.T) {
	t.Parallel()
	corpus, err := workflow.LoadAtomCorpus()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range []topology.BuildIntegration{topology.BuildIntegrationActions, topology.BuildIntegrationWebhook, topology.BuildIntegrationNone} {
		stateDir, state := firstReleaseTestState(t, family)
		state.WindowClosedAt = time.Now()
		text := getTextContent(t, launchLaunchedResponse(corpus, state, stateDir))
		for _, never := range []string{"ORDER OF OPERATIONS", "EMPTY", "firstRelease", "confirmFunctional", "is read from the staged", "with this launch's token"} {
			if strings.Contains(text, never) {
				t.Errorf("%s: a closed launch still says %q: %s", family, never, text)
			}
		}
		if !strings.Contains(text, "window is closed") || !strings.Contains(text, `service=\"weather\"`) {
			t.Errorf("%s: want the closing and the later releases said: %s", family, text)
		}
	}
}
