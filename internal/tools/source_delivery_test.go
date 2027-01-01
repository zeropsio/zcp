package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// writeDeliveredMeta writes meta as adopted, first-deployed and pushing to a
// configured repository.
func writeDeliveredMeta(t *testing.T, meta *workflow.ServiceMeta) string {
	t.Helper()
	meta.GitPushState = topology.GitPushConfigured
	meta.RemoteURL = "https://github.com/acme/shop.git"
	meta.FirstDeployedAt = "2026-06-10T09:00:00Z"
	meta.BootstrapSession, meta.BootstrappedAt = "test", "2026-06-10"
	stateDir := t.TempDir()
	if err := workflow.WriteServiceMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	return stateDir
}

func localStageMeta() *workflow.ServiceMeta {
	return &workflow.ServiceMeta{Hostname: "myproject", Mode: topology.PlanModeLocalStage,
		Stages: []topology.StageRef{{Hostname: "api", SetupName: "prod"}}}
}

// buildIntegrationBody is the answer of one build-integration call, on a
// project with the services appdev, appstage and api.
func buildIntegrationBody(t *testing.T, stateDir string, rt runtime.Info, input WorkflowInput) map[string]any {
	t.Helper()
	client := platform.NewMock().WithServices([]platform.ServiceStack{
		{ID: "svc-dev", Name: "appdev"}, {ID: "svc-stage", Name: "appstage"}, {ID: "svc-api", Name: "api"},
	})
	result, _, _ := handleBuildIntegration(context.Background(), client, nil, "proj-1", input, stateDir, rt)
	body := map[string]any{}
	if err := json.Unmarshal([]byte(getTextContent(t, result)), &body); err != nil {
		t.Fatal(err)
	}
	return body
}

// witness: internal/tools/workflow_build_integration.go | Mode:            pushSourceMode(meta, meta.Hostname), → Mode:            meta.ModeFor(meta.Hostname),
// witness: internal/workflow/service_meta.go | return !m.DevIsPool() && m.Mode != topology.PlanModeLocalStage → return !m.DevIsPool()
func TestBuildIntegration_GDLocalStage_BuildsTheLinkedRuntime(t *testing.T) {
	t.Parallel()
	for name, override := range map[string]string{"no target named": "", "the project named": "myproject"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stateDir := writeDeliveredMeta(t, localStageMeta())
			body := buildIntegrationBody(t, stateDir, runtime.Info{}, WorkflowInput{Service: "myproject", Integration: "actions", BuildTarget: override})
			if body["buildTarget"] != "api" || body["buildSetup"] != "prod" {
				t.Errorf("CI builds %v with setup %v, want api with prod", body["buildTarget"], body["buildSetup"])
			}
			said, _ := json.Marshal(body)
			if !strings.Contains(string(said), "svc-api") {
				t.Errorf("the handoff lacks the service ID of api: %s", said)
			}
			if body["buildTargetDecision"] != nil {
				t.Errorf("the project's name asks for a decision: %v", body["buildTargetDecision"])
			}
		})
	}
	stateDir := writeDeliveredMeta(t, func() *workflow.ServiceMeta {
		m := localStageMeta()
		m.CloseDeployMode = topology.CloseModeAuto
		return m
	}())
	if host, _ := resolveBuildTargetForHost(stateDir, "myproject"); host != "api" {
		t.Errorf("record-deploy of the project reads %q, want api", host)
	}
}

// witness: internal/tools/workflow_build_integration.go | clearedIntegrationNextStep(meta, previous, previousBuilds), → clearedIntegrationNextStep(meta, previous, previousBuilds[:0]),
func TestBuildIntegration_GDNoStop_NamesWhatStillBuilds(t *testing.T) {
	t.Parallel()
	for previous, want := range map[topology.BuildIntegration]string{
		topology.BuildIntegrationActions: actionsWorkflowFilePath,
		topology.BuildIntegrationWebhook: "Deploy tab of ",
	} {
		t.Run(string(previous), func(t *testing.T) {
			t.Parallel()
			stateDir := writeDeliveredMeta(t, &workflow.ServiceMeta{Hostname: "appdev", Mode: topology.PlanModeStandard,
				Stages: []topology.StageRef{{Hostname: "appstage"}}, BuildIntegration: previous})
			for _, call := range []struct{ name, builds string }{{"first", "appstage"}, {"repeated", "the service it builds"}} {
				body := buildIntegrationBody(t, stateDir, runtime.Info{InContainer: true}, WorkflowInput{Service: "appdev", Integration: "none"})
				want := want
				if previous == topology.BuildIntegrationWebhook {
					want += call.builds
				}
				if next, _ := body["nextStep"].(string); !strings.Contains(next, want) || !strings.Contains(next, "until you") {
					t.Errorf("the %s call does not say that %q still builds: %q", call.name, want, next)
				}
			}
		})
	}
}

// witness: internal/tools/workflow_release.go | return localReleaseTagSuggestion(ctx, remote) → return []string{}, nil, releaseFirstVersion
// witness: internal/tools/workflow_release.go | names = append(names, strings.Fields(own)...) → _ = own
func TestRelease_GDNextTag_FollowsTheTagsOfACheckout(t *testing.T) {
	for _, tc := range []struct {
		name          string
		remote, local string
		want          string
	}{
		{"tagged on the remote alone", "v1.0.0", "", "v1.0.1"},
		{"a later tag in the checkout", "v1.0.0", "v1.2.0", "v1.2.1"},
		{"a release candidate is no release", "", "v1.0.0-rc.1", releaseFirstVersion},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workDir, remote := gitRepoFixture(t)
			t.Chdir(workDir)
			git := func(args ...string) {
				t.Helper()
				if out, err := exec.CommandContext(t.Context(), "git", args...).CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}
			git("push", "-q", "origin", "main")
			if tc.remote != "" {
				git("tag", tc.remote)
				git("push", "-q", "origin", tc.remote)
				git("tag", "-d", tc.remote)
			}
			if tc.local != "" {
				git("tag", tc.local)
			}
			if _, _, got := releaseTagSuggestion(t.Context(), nil, runtime.Info{}, "myproject", remote); got != tc.want {
				t.Errorf("suggested %s, want %s", got, tc.want)
			}
		})
	}
}

// witness: internal/tools/workflow_release.go | if commit != proof.LocalHead { → if !strings.HasPrefix(proof.LocalHead, commit) {
func TestRelease_GDApproval_RequiresTheFullCommitFromThePrompt(t *testing.T) {
	const approved = "1234567890abcdef1234567890abcdef12345678"
	for _, tc := range []struct{ name, head, commit string }{
		{"missing after another push", "abcdef1234567890abcdef1234567890abcdef12", ""},
		{"abbreviated", approved, approved[:10]},
		{"another push", "abcdef1234567890abcdef1234567890abcdef12", approved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			seedReleaseMeta(t, stateDir, nil)
			ssh := &containerSSHStub{}
			rt := runtime.Info{InContainer: true}
			input := WorkflowInput{Service: "weather"}
			stubPushProof(t, LaunchPushProofResult{LocalHead: approved, RemoteHead: approved})
			prompt, _, _ := handleRelease(t.Context(), nil, "", ssh, input, stateDir, rt)
			var body struct {
				Head     string `json:"head"`
				NextStep string `json:"nextStep"`
			}
			if err := json.Unmarshal([]byte(extractText(prompt)), &body); err != nil || body.Head != approved ||
				!strings.Contains(body.NextStep, `releaseCommit="`+approved+`"`) {
				t.Errorf("prompt lacks the full commit or confirmation call: %s", extractText(prompt))
			}
			stubPushProof(t, LaunchPushProofResult{LocalHead: tc.head, RemoteHead: tc.head})
			input.ReleaseVersion, input.ReleaseCommit = "v1.0.0", tc.commit
			res, _, _ := handleRelease(t.Context(), nil, "", ssh, input, stateDir, rt)
			if !res.IsError || !strings.Contains(extractText(res), "releaseCommit") || strings.Contains(strings.Join(ssh.commands, "\n"), "git tag -a") {
				t.Errorf("expected refusal before tagging, got %s with %v", extractText(res), ssh.commands)
			}
		})
	}
}

// witness: internal/tools/workflow_release.go | if slices.Contains(remoteTags, version) { → if slices.Contains(remoteTags, version) || slices.Contains(existing, version) {
// witness: internal/tools/workflow_release.go | err == nil && strings.TrimSpace(held) == commit → err == nil || strings.TrimSpace(held) == commit
// witness: internal/tools/workflow_release.go | to = ops.ShellQuote(meta.RemoteURL) → _ = meta
// witness: internal/tools/workflow_release.go | push := "git push --no-follow-tags " + to → push := "git push " + to
// witness: internal/tools/workflow_release.go | ops.ShellQuote(ref+":"+ref) → ops.ShellQuote(ref)
// witness: internal/tools/workflow_release.go | if !originPushesOnlyTo(localGitRunner(ctx, ""), meta.RemoteURL) { → if pushesElsewhere(meta.RemoteURL, originPushAddress(ctx, "", meta.RemoteURL, meta.RemoteURL)) {
func TestRelease_GDLocalTag_OnlyOffersToPushTheConfirmedCommit(t *testing.T) {
	for _, tc := range []struct {
		name, want                    string
		tag, moved, pushed, offerPush bool
		origin, to                    string
	}{
		{"free", "git tag -a", false, false, false, true, "recorded", "recorded"},
		{"local", "already exists locally", true, false, false, true, "recorded", "recorded"},
		{"older local tag", "already exists locally", true, true, false, false, "recorded", ""},
		{"both", "already exists on the remote", true, false, true, false, "recorded", ""},
		{"free, origin pushes to a fork", "git tag -a", false, false, false, true, "pushes to mirror", "recorded"},
		{"local, origin pushes to a fork", "already exists locally", true, false, false, true, "pushes to mirror", "recorded"},
		{"local, origin pushes to a fork too", "already exists locally", true, false, false, true, "pushes to both", "recorded"},
		{"local, the checkout sends tags along and elsewhere", "already exists locally", true, false, false, true, "sends tags along", "recorded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lab := newPushByName(t, true, tc.origin)
			t.Chdir(lab.dir)
			if tc.tag {
				runGitFixtureCmd(t, lab.dir, "tag", "-a", "v1.0.0", "-m", "release")
			}
			if tc.moved {
				runGitFixtureCmd(t, lab.dir, "commit", "--allow-empty", "-m", "later")
				runGitFixtureCmd(t, lab.dir, "push", "origin", "main")
			}
			if tc.pushed {
				runGitFixtureCmd(t, lab.dir, "push", "origin", "v1.0.0")
			}
			head := lab.git(lab.dir, "rev-parse", "HEAD")
			input := WorkflowInput{Service: "appdev", ReleaseVersion: "v1.0.0", ReleaseCommit: head}
			res, _, _ := handleRelease(t.Context(), nil, "", nil, input, lab.stateDir, runtime.Info{})
			said := extractText(res)
			if !strings.Contains(said, tc.want) || strings.Contains(said, "git push") != tc.offerPush || (!tc.tag && !strings.Contains(said, head)) {
				t.Errorf("want %q, push offered %t, got %s", tc.want, tc.offerPush, said)
			}
			if !tc.offerPush {
				return
			}
			if !tc.tag {
				runGitFixtureCmd(t, lab.dir, "tag", "-a", "v1.0.0", "-m", "release")
			}
			_, offered, _ := strings.Cut(said, "git push ")
			offered, _, _ = strings.Cut(offered, "\"")
			words := strings.Fields(strings.ReplaceAll(offered, "'", ""))
			runGitFixtureCmd(t, lab.dir, append([]string{"push"}, words...)...)
			if got := lab.git(lab.recorded, "tag", "--list"); got != "v1.0.0" {
				t.Errorf("the offered push put the tags %q on the repository, want the confirmed one alone", got)
			}
			if got := lab.holding("refs/tags/v1.0.0"); got != tc.to {
				t.Errorf("the offered push put the tag on %s, want %s", got, tc.to)
			}
		})
	}
}

// witness: internal/tools/deploy_local.go | input.Strategy, input.SHA, input.BreakGlass.Bool()); refusal != nil → input.Strategy, "", input.BreakGlass.Bool()); refusal != nil
// witness: internal/tools/deploy_ssh.go | input.Strategy, input.SHA, input.BreakGlass.Bool()); refusal != nil → input.Strategy, "", input.BreakGlass.Bool()); refusal != nil
// witness: internal/tools/deploy_repo_delivery.go | if repoDeliveryRedirect(stateDir, targetService, strategy, breakGlass) == nil { → if true {
func TestDeploy_GDCommit_IsNeverSwappedForTheBranch(t *testing.T) {
	t.Parallel()
	authInfo := &auth.Info{Key: func() string { return "t" }, APIHost: "api.app-prg1.zerops.io", Region: "prg1"}
	client := platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "app"}})
	ssh := &stubSSH{output: []byte("ok")}
	register := map[string]func(*mcp.Server, string){
		"local": func(srv *mcp.Server, stateDir string) {
			RegisterDeployLocal(srv, client, okHTTP, "proj-1", authInfo, nil, stateDir, testDeployEngine(t), nil)
		},
		"container": func(srv *mcp.Server, stateDir string) {
			RegisterDeploySSH(srv, client, okHTTP, "proj-1", ssh, authInfo, nil, runtime.Info{InContainer: true}, stateDir, testDeployEngine(t), nil, DevsupSource{})
		},
	}
	for where, add := range register {
		for _, strategy := range []string{"git-push", ""} {
			t.Run(where+" strategy="+strategy, func(t *testing.T) {
				t.Parallel()
				stateDir := writeDeliveredMeta(t, &workflow.ServiceMeta{Hostname: "app", Mode: topology.PlanModeSimple,
					BuildIntegration: topology.BuildIntegrationActions})
				srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
				add(srv, stateDir)
				args := map[string]any{"targetService": "app", "sha": "abc1234"}
				if strategy != "" {
					args["strategy"] = strategy
				}
				result := callTool(t, srv, "zerops_deploy", args)
				said := getTextContent(t, result)
				if !result.IsError || !strings.Contains(said, "abc1234 was not deployed and nothing was pushed") {
					t.Fatalf("the commit was dropped without a word: %s", said)
				}
			})
		}
	}
	stateDir := writeDeliveredMeta(t, &workflow.ServiceMeta{Hostname: "app", Mode: topology.PlanModeSimple,
		BuildIntegration: topology.BuildIntegrationActions})
	if commitDeliveryRefusal(stateDir, "app", "", "abc1234", true) != nil {
		t.Error("breakGlass=true deploys the commit directly, yet it was refused")
	}
}

// witness: internal/tools/workflow_build_integration.go | m.BuildIntegration, m.BuildTarget = bi, target → m.BuildIntegration, m.BuildTarget = bi, target[:0]
// witness: internal/workflow/deploy_intent.go | if dev.CIBuildTarget == dev.Hostname { → if false {
// witness: internal/workflow/deploy_intent.go | if target.Mode == topology.ModeStage && target.CIBuildTarget != "" && → if false &&
// witness: internal/tools/deploy_repo_delivery.go | if targetService != meta.Hostname && !slices → if false && !slices
func TestBuildIntegration_GDTarget_IsWhatEveryLaterStepReads(t *testing.T) {
	t.Parallel()
	pair := func() *workflow.ServiceMeta {
		return &workflow.ServiceMeta{Hostname: "appdev", Mode: topology.PlanModeStandard, CloseDeployMode: topology.CloseModeAuto,
			PrimarySetupName: "dev", Stages: []topology.StageRef{{Hostname: "appstage", SetupName: "prod"}}}
	}
	for _, integration := range []string{"actions", "webhook"} {
		t.Run(integration, func(t *testing.T) {
			t.Parallel()
			stateDir := writeDeliveredMeta(t, pair())
			call := func(input WorkflowInput) map[string]any {
				input.Service = "appdev"
				return buildIntegrationBody(t, stateDir, runtime.Info{InContainer: true}, input)
			}
			read := func() string {
				t.Helper()
				meta, err := workflow.FindServiceMeta(stateDir, "appdev")
				if err != nil {
					t.Fatal(err)
				}
				return hostList(anticipatedBuilds(meta))
			}
			call(WorkflowInput{Integration: integration, BuildTarget: "appdev"})
			if body := call(WorkflowInput{Integration: integration}); body["buildTarget"] != "appdev" || body["buildSetup"] != "dev" || body["buildTargetDecision"] != nil {
				t.Errorf("a call that names no target builds %v with setup %v and asks %v, want appdev with dev", body["buildTarget"], body["buildSetup"], body["buildTargetDecision"])
			}
			if got := read(); got != "appdev" {
				t.Errorf("a push is watched on %s, want appdev", got)
			}
			if host, _ := resolveBuildTargetForHost(stateDir, "appdev"); host != "appdev" {
				t.Errorf("record-deploy reads %q, want appdev", host)
			}
			if host, _ := resolveBuildTargetForHost(stateDir, "appstage"); host != "" {
				t.Errorf("the stage's deploy is awaited from a push that never builds it: %q", host)
			}
			if repoDeliveryRedirect(stateDir, "appstage", "", false) != nil {
				t.Error("a direct deploy of the stage is sent to a push that never builds it")
			}
			call(WorkflowInput{Integration: integration, BuildTarget: "appstage"})
			if got := read(); got != "appstage" {
				t.Errorf("after the target moved a push is watched on %s, want appstage", got)
			}
			call(WorkflowInput{Integration: integration, BuildTarget: "appdev"})
			call(WorkflowInput{Integration: "none"})
			call(WorkflowInput{Integration: integration})
			if got := read(); got != "appstage" {
				t.Errorf("a cleared target came back: %s", got)
			}
		})
	}
}

// witness: internal/tools/deploy_git_push.go | trigger == "" || trigger == to { → trigger == "" || trigger != "" {
// witness: internal/tools/deploy_git_push.go | trigger = status.BranchName → trigger = meta.TrackedRef
// witness: internal/tools/deploy_git_push.go | commit = pushedCommit(ctx, sshDeployer, hostname, workingDir, branch) → _ = pushedCommit(ctx, sshDeployer, hostname, workingDir, branch)
// witness: internal/tools/deploy_local_git.go | commit = wholeCommit(out) → _ = wholeCommit(out)
// witness: internal/tools/deploy_git_push.go | landed := pushLanded(branch, string(output)) → landed := branch
// witness: internal/tools/deploy_local_git.go | landed := pushLanded(branch, pushOut+pushErrOut) → landed := branch
// witness: internal/tools/deploy_git_push.go | case made == "[new tag]": → case false:
// witness: internal/tools/deploy_git_push.go | offered += ":" + one.trigger → offered += ""
// witness: internal/tools/deploy_local_git.go | case len(p.builds.on) == 0 && len(p.builds.beside) > 0 && result → case false && result
func TestGitPush_GDBranch_AwaitsABuildOnlyOfTheBranchThatStartsOne(t *testing.T) {
	// Not parallel: a work session is kept by the process.
	for _, tc := range []struct {
		name        string
		integration topology.BuildIntegration
		webhook     string // the branch Zerops says the webhook builds
		branch      string
		beside      string // the branch the answer sends to
		renames     string // the checkout's remote.origin.push
	}{
		{"actions, its branch", topology.BuildIntegrationActions, "", "main", "", ""},
		{"actions, its branch by refspec", topology.BuildIntegrationActions, "", "topic:refs/heads/main", "", ""},
		{"actions, another", topology.BuildIntegrationActions, "", "topic", "main", ""},
		{"actions, another renamed to its branch", topology.BuildIntegrationActions, "", "topic", "", "+refs/heads/topic:refs/heads/main"},
		{"actions, its branch renamed to another", topology.BuildIntegrationActions, "", "main", "main", "refs/heads/main:refs/heads/prod"},
		{"actions, its branch renamed to a tag", topology.BuildIntegrationActions, "", "main", "main", "refs/heads/main:refs/tags/main"},
		{"webhook, another renamed to a tag of its branch's name", topology.BuildIntegrationWebhook, "release", "main", "release", "refs/heads/main:refs/tags/release"},
		{"webhook, its own branch", topology.BuildIntegrationWebhook, "topic", "topic", "", ""},
		{"webhook, another", topology.BuildIntegrationWebhook, "release", "topic", "release", ""},
		{"webhook, unread", topology.BuildIntegrationWebhook, "", "topic", "", ""},
		{"webhook on tags, renamed to one", topology.BuildIntegrationWebhook, "^test/v", "refs/tags/v1", "", "refs/tags/*:refs/tags/test/*"},
		{"webhook on tags, renamed from one", topology.BuildIntegrationWebhook, "^v", "refs/tags/v1", "^v", "refs/tags/*:refs/tags/test/*"},
	} {
		for _, where := range []string{"container", "local"} {
			t.Run(where+" "+tc.name, func(t *testing.T) {
				workDir, remote := gitRepoFixture(t)
				git := func(args ...string) string {
					t.Helper()
					//nolint:gosec // test-only: git over t.TempDir checkouts
					out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", workDir}, args...)...).CombinedOutput()
					if err != nil {
						t.Fatalf("git %v: %v\n%s", args, err, out)
					}
					return strings.TrimSpace(string(out))
				}
				git("branch", "topic")
				status := platform.IntegrationStatus{BranchName: tc.webhook}
				if strings.HasPrefix(tc.webhook, "^") {
					status = platform.IntegrationStatus{EventType: platform.IntegrationEventTag, TagRegex: tc.webhook}
				}
				if tc.renames != "" {
					git("tag", "v1")
					git("config", "remote.origin.push", tc.renames)
				}
				stateDir := t.TempDir()
				if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{Hostname: "app", Mode: topology.PlanModeSimple,
					BootstrappedAt: "2026-06-10", CloseDeployMode: topology.CloseModeAuto, GitPushState: topology.GitPushConfigured,
					RemoteURL: remote, TrackedRef: "main", BuildIntegration: tc.integration}); err != nil {
					t.Fatal(err)
				}
				if err := workflow.SaveWorkSession(stateDir, workflow.NewWorkSession("proj-1", string(workflow.EnvLocal), "ship it", []string{"app"})); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = workflow.DeleteWorkSession(stateDir, os.Getpid()) })
				client := platform.NewMock().WithServices([]platform.ServiceStack{{ID: "svc-1", Name: "app"}}).
					WithIntegrationStatus("svc-1", status).
					WithServiceAppVersions("svc-1", []platform.AppVersionEvent{
						{ID: "av-other", ServiceStackID: "svc-1", Sequence: 1, Created: time.Now().Add(time.Hour).UTC().Format(time.RFC3339), Status: platform.AppVersionStatusActive.Status()},
						{ID: "av-own", ServiceStackID: "svc-1", Sequence: 2, Created: time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339), Status: platform.AppVersionStatusActive.Status()}}).
					WithProjectProcesses([]platform.Process{
						{ID: "p-1", AppVersion: &platform.ProcessAppVersion{ID: "av-other", Name: "main 0000000"}},
						{ID: "p-2", AppVersion: &platform.ProcessAppVersion{ID: "av-own", Name: "main " + git("rev-parse", "HEAD")[:7]}}})
				var result *mcp.CallToolResult
				if where == "local" {
					result = handleLocalGitPush(t.Context(), client, "proj-1", auth.Info{},
						DeployLocalInput{TargetService: "app", WorkingDir: workDir, Strategy: deployStrategyGitPush, Branch: tc.branch}, stateDir)
				} else {
					result = handleGitPush(t.Context(), client, "proj-1", laptopShell{dir: workDir}, nil, nil,
						DeploySSHInput{TargetService: "app", Strategy: deployStrategyGitPush, Branch: tc.branch}, stateDir, runtime.Info{InContainer: true})
				}
				said := getTextContent(t, result)
				if result.IsError || !strings.Contains(said, `"PUSHED"`) && !strings.Contains(said, `"DELIVERED"`) {
					t.Fatalf("the push failed: %s", said)
				}
				ws, err := workflow.CurrentWorkSession(stateDir)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(said, "possible deploy") != (tc.integration == topology.BuildIntegrationWebhook && tc.webhook == "") {
					t.Errorf("unexpected webhook warning for %q: %s", tc.webhook, said)
				}
				attempts := ws.Deploys["app"]
				if tc.beside != "" {
					if len(attempts) != 0 || !strings.Contains(said, "starts no build") || !strings.Contains(said, tc.beside) {
						t.Errorf("a push no build follows is recorded as %+v and answered %s", attempts, said)
					}
					if offers := strings.Contains(said, tc.beside+":"+tc.beside); offers != (strings.HasPrefix(tc.renames, "refs/heads/")) {
						t.Errorf("the push offered would be renamed again: %s", said)
					}
					return
				}
				if len(attempts) != 1 || strings.Contains(said, "starts no build") {
					t.Fatalf("the push that starts a build is recorded as %+v and answered %s", attempts, said)
				}
				if where == "container" && attempts[0].End.Version() != "av-own" {
					t.Errorf("the push took the build %q", attempts[0].End.Version())
				}
				if where == "local" && attempts[0].SHA != git("rev-parse", "HEAD") {
					t.Errorf("the push is recorded of commit %q", attempts[0].SHA)
				}
			})
		}
	}
}

// witness: internal/tools/deploy_git_push.go | status.EventType == platform.IntegrationEventTag → status.EventType == platform.IntegrationEventBranch
// witness: internal/tools/deploy_local_git.go | warnings = append(warnings, p.builds.warnings...) → _ = p.builds.warnings
// witness: internal/tools/deploy_git_push.go | if (isTag || maybeTag) && → if isTag &&
// witness: internal/tools/deploy_git_push.go | names = append(names, short) → _ = short
// witness: internal/tools/deploy_git_push.go | names = append(names, short) → names = []string{short}
// witness: internal/tools/deploy_git_push.go | cut && !isTag { → cut {
// witness: internal/tools/deploy_git_push.go | return tagMatches(status.TagRegex, name) }) → return true })
func TestGitPush_GDWebhook_BranchPushSkipsTagsAndNamesUncertainBuilds(t *testing.T) {
	tag := threeStageServices().WithIntegrationStatus("svc-web", platform.IntegrationStatus{EventType: platform.IntegrationEventTag, TagRegex: "^prod-.*$"})
	under := threeStageServices().WithIntegrationStatus("svc-web", platform.IntegrationStatus{EventType: platform.IntegrationEventTag, TagRegex: "^tags/prod-.*$"})
	const unread = "Could not read the webhook trigger for webstage"
	for _, tc := range []struct {
		name, branch string
		client       *platform.Mock
		want         string
		tracked      bool
	}{
		{"branch", "main", tag, "webstage builds only tags matching ^prod-.*$", false},
		{"tag", "HEAD:refs/tags/prod-1", tag, "Watch the build", true},
		{"tag of another name", "HEAD:refs/tags/v1.0.0", tag, "webstage builds only tags matching ^prod-.*$", false},
		{"tag by its short name", "prod-1", tag, "prod-1 may be a branch", true},
		{"tag under tags/", "tags/prod-1", tag, "prod-1 may be a branch", true},
		{"tag whose own name begins with tags/", "HEAD:refs/tags/tags/prod-1", tag, "webstage builds only tags matching ^prod-.*$", false},
		{"that tag by its short name", "tags/prod-1", under, "tags/prod-1 may be a branch", true},
		{"another one under tags/", "tags/v1", under, "webstage builds only tags matching ^tags/prod-.*$", false},
		{"lookup unavailable", "main", platform.NewMock(), unread, true},
		{"status unavailable", "main", threeStageServices().WithError("GetServiceStackIntegrationStatus", errors.New("unavailable")), unread, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := writeDeliveredMeta(t, &workflow.ServiceMeta{
				Hostname: "appdev", Mode: topology.PlanModeStandard, BuildIntegration: topology.BuildIntegrationWebhook,
				Stages: []topology.StageRef{{Hostname: "webstage", SetupName: "web"}},
			})
			push := localPush{
				input:  DeployLocalInput{TargetService: "appdev"},
				builds: pushBuildsOf(t.Context(), tc.client, "proj-1", stateDir, "appdev", tc.branch),
				result: &ops.GitPushResult{Status: "PUSHED", Branch: tc.branch},
			}
			said := getTextContent(t, push.answer(t.Context(), tc.client, "proj-1", stateDir, nil))
			if (len(push.result.Ends) == 1) != tc.tracked || !strings.Contains(said, tc.want) {
				t.Errorf("want tracked=%t and %q, got %s", tc.tracked, tc.want, said)
			}
		})
	}
}

// witness: internal/tools/launch_parts.go | return pattern != "" && pattern != defaultPipelineTagRegex → return pattern != ""
// witness: internal/tools/launch_parts.go | byHand = append(byHand, part.ownTags()...) → _ = part.ownTags()
func TestLaunch_GDTagRegex_OffersOnlyAReleaseThatStartsTheBuild(t *testing.T) {
	t.Parallel()
	for pattern, check := range map[string]bool{"^prod-.*$": true, "^v2": true, "^v1": true, defaultPipelineTagRegex: false, "": false} {
		t.Run(pattern, func(t *testing.T) {
			t.Parallel()
			stateDir, state := firstReleaseTestState(t, topology.BuildIntegrationWebhook)
			state.PipelineConfigurations["weather"] = pipelineConfigEntry{Configured: true, CurrentConfig: &pipelineConfigCurrent{TagRegex: pattern}}
			for when, said := range map[string]string{
				"first": strings.Join(launchParts(stateDir, state)[0].firstReleaseSteps(), "\n"),
				"later": closedGuidance(stateDir, state),
			} {
				if strings.Contains(said, "starts on tags matching "+pattern+".") != check ||
					strings.Contains(said, "would deploy nothing there") ||
					(check && !strings.Contains(said, "If the chosen vX.Y.Z matches")) ||
					strings.Contains(said, "zerops_workflow action=\"release\"") == check {
					t.Errorf("%s release for %q: %s", when, pattern, said)
				}
			}
		})
	}
}

// witness: internal/tools/launch_parts.go | -m <tag> <verified-commit> && → -m <tag> &&
// witness: internal/tools/launch_parts.go | to = ops.ShellQuote(p.meta.RemoteURL) → to = configuredRemote
// witness: internal/tools/workflow_release.go | "head":             proof.LocalHead, → "head":             shortSHA(proof.LocalHead),
// witness: internal/tools/workflow_release.go | ops.ShellQuote(proof.LocalHead) → ops.ShellQuote("HEAD")
func TestRelease_GDTagCommit_ManualTagsNameTheVerifiedCommit(t *testing.T) {
	workDir, remote := gitRepoFixture(t)
	t.Chdir(workDir)
	if _, err := runGit(t.Context(), workDir, "push", "origin", "main"); err != nil {
		t.Fatal(err)
	}
	sha, err := runGit(t.Context(), workDir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	sha = strings.TrimSpace(sha)
	stateDir, state := firstReleaseTestState(t, topology.BuildIntegrationWebhook)
	if err := workflow.UpdateServiceMeta(stateDir, "weather", func(m *workflow.ServiceMeta) error {
		m.RemoteURL, m.TrackedRef = remote, "main"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	state.PipelineConfigurations["weather"] = pipelineConfigEntry{Configured: true, CurrentConfig: &pipelineConfigCurrent{TagRegex: "^prod-"}}
	for when, said := range map[string]string{
		"first": strings.Join(launchParts(stateDir, state)[0].firstReleaseSteps(), "\n"),
		"later": closedGuidance(stateDir, state),
	} {
		if !strings.Contains(said, "git tag -a <tag> -m <tag> <verified-commit> &&") {
			t.Errorf("%s release leaves the tag on the current checkout: %s", when, said)
		}
		if !strings.Contains(said, "git push --no-follow-tags "+ops.ShellQuote(remote)+" refs/tags/<tag>:refs/tags/<tag>") {
			t.Errorf("%s release does not name the recorded repository: %s", when, said)
		}
	}
	for version, field := range map[string]string{"": "head", "v2.0.0": "suggestion"} {
		result, _, _ := handleRelease(t.Context(), nil, "", nil, WorkflowInput{Service: "weather", ReleaseVersion: version, ReleaseCommit: sha}, stateDir, runtime.Info{})
		var body map[string]any
		if err := json.Unmarshal([]byte(getTextContent(t, result)), &body); err != nil {
			t.Fatal(err)
		}
		said, _ := body[field].(string)
		want := sha
		if version != "" {
			want = "'" + sha + "' && git push"
		}
		if !strings.Contains(said, want) {
			t.Errorf("release %q lacks %q: %v", version, want, body)
		}
	}
}

// witness: internal/tools/deploy_git_push.go | status := webhookTrigger(ctx, client, projectID, host) → status := webhookTrigger(ctx, client, projectID, deployBuildHosts(target, anticipatedBuilds(meta))[0])
// witness: internal/tools/deploy_git_push.go | steps.Targets = builds.on → steps.Targets = builds.on[:0]
// witness: internal/tools/deploy_git_push.go | recordGitPush(stateDir, builds.on, → recordGitPush(stateDir, deployBuildHosts(input.TargetService, nil),
// witness: internal/tools/deploy_local_git.go | recordGitPush(stateDir, p.builds.on, → recordGitPush(stateDir, hosts[:0],
func TestGitPush_GDStages_EachStageAwaitsTheBranchOfItsOwnWebhook(t *testing.T) {
	// Not parallel: a work session is kept by the process.
	webhooks := map[string]string{"webstage": "main", "apistage": "release"}
	other := map[string]string{"webstage": "apistage", "apistage": "webstage"}
	for builds, branch := range webhooks {
		for _, where := range []string{"container", "local"} {
			t.Run(where+" "+branch, func(t *testing.T) {
				workDir, remote := gitRepoFixture(t)
				if out, err := exec.CommandContext(t.Context(), "git", "-C", workDir, "branch", "release").CombinedOutput(); err != nil {
					t.Fatalf("git branch: %v\n%s", err, out)
				}
				stateDir := t.TempDir()
				if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{Hostname: "appdev", Mode: topology.PlanModeStandard,
					Stages:         []topology.StageRef{{Hostname: "webstage", SetupName: "web"}, {Hostname: "apistage", SetupName: "api"}},
					BootstrappedAt: "2026-06-10", CloseDeployMode: topology.CloseModeAuto, GitPushState: topology.GitPushConfigured,
					RemoteURL: remote, TrackedRef: "main", BuildIntegration: topology.BuildIntegrationWebhook}); err != nil {
					t.Fatal(err)
				}
				if err := workflow.SaveWorkSession(stateDir, workflow.NewWorkSession("proj-1", string(workflow.EnvLocal), "ship it", []string{"appdev"})); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = workflow.DeleteWorkSession(stateDir, os.Getpid()) })
				created := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
				client := threeStageServices().
					WithIntegrationStatus("svc-web", platform.IntegrationStatus{BranchName: webhooks["webstage"]}).
					WithIntegrationStatus("svc-api", platform.IntegrationStatus{BranchName: webhooks["apistage"]}).
					WithAppVersionEvents([]platform.AppVersionEvent{
						{ID: "av-web", ProjectID: "proj-1", ServiceStackID: "svc-web", Created: created, Status: platform.ReadVersionStatus("BUILD_FAILED")},
						{ID: "av-api", ProjectID: "proj-1", ServiceStackID: "svc-api", Created: created, Status: platform.ReadVersionStatus("BUILD_FAILED")}})
				var result *mcp.CallToolResult
				if where == "local" {
					result = handleLocalGitPush(t.Context(), client, "proj-1", auth.Info{},
						DeployLocalInput{TargetService: "appdev", WorkingDir: workDir, Strategy: deployStrategyGitPush, Branch: branch}, stateDir)
				} else {
					result = handleGitPush(t.Context(), client, "proj-1", laptopShell{dir: workDir}, nil, nil,
						DeploySSHInput{TargetService: "appdev", Strategy: deployStrategyGitPush, Branch: branch}, stateDir, runtime.Info{InContainer: true})
				}
				said := getTextContent(t, result)
				ws, err := workflow.CurrentWorkSession(stateDir)
				if err != nil {
					t.Fatal(err)
				}
				beside := other[builds]
				if len(ws.Deploys) != 1 || len(ws.Deploys[builds]) != 1 {
					t.Fatalf("a push of %s, which builds %s alone, is recorded as %+v: %s", branch, builds, ws.Deploys, said)
				}
				if where == "container" && !strings.Contains(said, builds+": deploy failed in the build") {
					t.Errorf("the failed build of %s is not told: %s", builds, said)
				}
				if !strings.Contains(said, "The build integration of "+beside+" is set to build pushes to") {
					t.Errorf("the answer does not say that %s is not built: %s", beside, said)
				}
			})
		}
	}
}

// witness: internal/tools/launch_parts.go | if !p.onlyOwnTags() { → if len(own) == 0 {
// witness: internal/tools/launch_parts.go | if host := part.state.TargetServiceHostname; host != "" && !part.onlyOwnTags() { → if host := part.state.TargetServiceHostname; host != "" && len(part.ownTags()) == 0 {
func TestLaunch_GDTagEach_EveryRuntimeOfTheRepositoryGetsItsRelease(t *testing.T) {
	t.Parallel()
	stateDir, state := firstReleaseTestState(t, topology.BuildIntegrationWebhook)
	for host, pattern := range map[string]string{"weather": defaultPipelineTagRegex, "worker": "^worker-.*$", "mailer": "^mailer-.*$"} {
		if host != "weather" {
			state.RuntimeProds = append(state.RuntimeProds, launchRuntimeProd{ProdHostname: host, RepoURL: state.RuntimeProds[0].RepoURL, SetupName: host})
		}
		state.PipelineConfigurations[host] = pipelineConfigEntry{Configured: true, CurrentConfig: &pipelineConfigCurrent{TagRegex: pattern}}
	}
	for when, said := range map[string]string{
		"the first release": strings.Join(launchParts(stateDir, state)[0].firstReleaseSteps(), "\n"),
		"after the close":   closedGuidance(stateDir, state),
	} {
		for _, want := range []string{"zerops_workflow action=\"release\" service=\"weather\"", "worker starts on tags matching ^worker-.*$", "mailer starts on tags matching ^mailer-.*$"} {
			if !strings.Contains(said, want) {
				t.Errorf("%s: no %q in %s", when, want, said)
			}
		}
	}
}
