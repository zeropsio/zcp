package tools

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// laptopLaunch runs a launch call on a laptop whose repository holds a
// production setup and whose project is recorded in the given mode, linked to
// the stage app when linked.
func laptopLaunch(t *testing.T, mode topology.Mode, linked bool, targetService string) string {
	t.Helper()
	opts := []seedMetaOption{withMetaMode(mode)}
	if linked {
		opts = append(opts, withMetaStageHostname("app"))
	}
	return laptopLaunchOf(t, pLP3MockClient(), "myproject", targetService, opts...)
}

// laptopLaunchOf is laptopLaunch for the services client answers and the
// record of project that opts shape.
func laptopLaunchOf(t *testing.T, client platform.Client, project, targetService string, opts ...seedMetaOption) string {
	t.Helper()
	t.Chdir(t.TempDir())
	if err := os.WriteFile("zerops.yaml", []byte("zerops:\n  - setup: prod\n    build:\n      base: nodejs@22\n    run:\n      base: nodejs@22\n      start: node dist/server.js\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"remote", "add", "origin", canonicalLaunchTestRemoteURL},
		{"add", "zerops.yaml"},
		{"-c", "user.name=test", "-c", "user.email=t@t.com", "commit", "-q", "-m", "init"},
	} {
		if out, err := exec.CommandContext(t.Context(), "git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	stateDir := t.TempDir()
	installLaunchGateReady(t, stateDir, project, canonicalLaunchTestRemoteURL, opts...)
	input := pLP3CompleteInput()
	input.TargetService = targetService

	result, _, err := handleLaunchProduction(t.Context(), "source-project-id", client, nil, nil, input, stateDir, runtime.Info{}, nil, "")
	if err != nil {
		t.Fatalf("handleLaunchProduction: %v", err)
	}
	return extractText(result)
}

// A laptop's project linked to its stage is launched from the stage, whether
// the call names the stage or the project.
// witness: internal/tools/launch_promotables.go | return meta.DevIsPool() || (meta != nil && meta.Mode == topology.PlanModeLocalStage) → return meta.DevIsPool() || (meta != nil && meta.Mode == topology.PlanModeLocalOnly)
func TestLaunchFromLaptop_LSLaptop_TheLinkedStageIsLaunched(t *testing.T) {
	for _, target := range []string{"app", "myproject"} {
		t.Run(target, func(t *testing.T) {
			text := laptopLaunch(t, topology.PlanModeLocalStage, true, target)
			if resp := decodeLaunchResp(t, []byte(text)); resp.Status != "ready-to-launch" {
				t.Fatalf("status = %q, want ready-to-launch:\n%s", resp.Status, text)
			}
			if !strings.Contains(text, `"services":[{"hostname":"app","type":"nodejs@22","role":"runtime"`) {
				t.Errorf("production is not made from the stage:\n%s", text)
			}
		})
	}
}

// witness: internal/tools/launch_source_context.go | !launchesStage(meta) && len(meta.Stages) == 1 → true
func TestLaunchFromLaptop_LSLaptopStages_TheNamedStageIsLaunched(t *testing.T) {
	client := pLP3MockClient().WithServices([]platform.ServiceStack{launchService("app", "nodejs@22"), launchService("worker", "python@3.12")})
	stages := func(m *workflow.ServiceMeta) { m.Stages = []topology.StageRef{{Hostname: "app"}, {Hostname: "worker"}} }

	text := laptopLaunchOf(t, client, "myproject", "worker", withMetaMode(topology.PlanModeLocalStage), stages)

	if !strings.Contains(text, `"services":[{"hostname":"worker","type":"python@3.12","role":"runtime"`) {
		t.Errorf("production is not made from the named stage:\n%s", text)
	}
}

// witness: internal/tools/launch_promotables.go | if meta.ProdSetupName != "" && len(meta.Stages) < 2 { → if meta.ProdSetupName != "" && ok {
func TestLaunchFromLaptop_LSLaptopRecorded_AnotherStagesRecordedSetupIsNotUsed(t *testing.T) {
	client := pLP3MockClient().WithServices([]platform.ServiceStack{launchService("app", "nodejs@22"), launchService("worker", "python@3.12")})
	launched := func(m *workflow.ServiceMeta) {
		m.Stages = []topology.StageRef{{Hostname: "app", SetupName: "app-setup"}, {Hostname: "worker", SetupName: "prod"}}
		m.ProdSetupName = "app-setup"
	}

	text := laptopLaunchOf(t, client, "myproject", "worker", withMetaMode(topology.PlanModeLocalStage), launched)

	if !strings.Contains(text, "ready-to-launch") || strings.Contains(text, "app-setup") {
		t.Errorf("the worker is not launched with its own setup:\n%s", text)
	}
}

// witness: internal/tools/workflow_export_probe.go | if !svc.IsInfrastructure { → if !svc.IsInfrastructure || svc.Hostname == "db" {
func TestLaunchFromLaptop_LSLaptopName_ADatabaseNamedLikeTheProjectIsLaunched(t *testing.T) {
	client := pLP3MockClient().WithServices([]platform.ServiceStack{launchService("app", "nodejs@22"), launchService("db", "postgresql:single@16")})

	text := laptopLaunchOf(t, client, "db", "app", withMetaMode(topology.PlanModeLocalStage), withMetaStageHostname("app"))

	if !strings.Contains(text, `{"hostname":"db","type":"postgresql:ha@16","role":"managed"`) {
		t.Errorf("production has no database:\n%s", text)
	}
}

// A laptop's project with no Zerops service linked has nothing to launch: the
// call ends with that reason and the call that links one.
// witness: internal/tools/launch_source_control_gate.go | unlinked := func(m *workflow.ServiceMeta) bool { return m.Mode == topology.PlanModeLocalOnly } → unlinked := func(*workflow.ServiceMeta) bool { return false }
func TestLaunchFromLaptop_LSUnlinked_EndsWithTheCallThatLinks(t *testing.T) {
	for _, target := range []string{"app", "myproject"} {
		t.Run(target, func(t *testing.T) {
			text := laptopLaunch(t, topology.PlanModeLocalOnly, false, target)
			for _, want := range []string{"source-control-required", "local-stage-not-linked", "adopt-local"} {
				if !strings.Contains(text, want) {
					t.Errorf("the answer lacks %q:\n%s", want, text)
				}
			}
			for _, not := range []string{"route=\\\"adopt\\\"", "direct promotion"} {
				if strings.Contains(text, not) {
					t.Errorf("the answer offers %q, which links nothing:\n%s", not, text)
				}
			}
		})
	}
}

// The production token is read from the linked service, never from the
// project's name, and GitHub's token is the person's.
// witness: internal/tools/workflow_build_integration.go | value := read(launch.tokenHost(), key) → value := read("myproject", key)
func TestLaunchFromLaptop_LSLaptopActions_TheTokenIsReadFromTheLinkedStage(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{
		Hostname: "myproject", Mode: topology.PlanModeLocalStage,
		Stages:           []topology.StageRef{{Hostname: "app"}},
		RemoteURL:        canonicalLaunchTestRemoteURL,
		BuildIntegration: topology.BuildIntegrationActions,
	}); err != nil {
		t.Fatal(err)
	}
	block := prodCDActionsBlock(stateDir, &launchState{
		LaunchID:              "3f2a9c1e00000000",
		TargetServiceHostname: "app",
		ImportedServices:      []importedServiceEntry{{ID: "prod-svc", Name: "app"}},
		RuntimeProds:          []launchRuntimeProd{{ProdHostname: "app"}},
	})
	secret, _ := block["secret"].(map[string]any)
	command, _ := secret["command"].(string)
	if !strings.Contains(command, " app 'printf %s \"$ZCP_LAUNCH_TOKEN_3F2A9C1E\"'") || !strings.Contains(command, "PAT the user provides") {
		t.Errorf("the command does not read the token from app with the person's PAT:\n%s", command)
	}
	if strings.Contains(command, "myproject") || strings.Contains(command, "$GIT_TOKEN") {
		t.Errorf("the command reads from the project's name or a GitHub token zcp does not hold:\n%s", command)
	}
}

// witness: internal/tools/deploy_setup_meta.go | if !onLaptop && setupName != "" && m.PrimarySetupName != setupName { → if (onLaptop || !onLaptop) && setupName != "" && m.PrimarySetupName != setupName {
func TestLaptopPush_LSLaptopSetup_ThePushOfTheProjectRecordsNoSetup(t *testing.T) {
	t.Parallel()
	const zeropsYAML = "zerops:\n  - setup: dev\n    run:\n      base: nodejs@22\n  - setup: prod\n    run:\n      base: nodejs@22\n"
	for _, own := range []string{"", "prod"} {
		stateDir := t.TempDir()
		if err := workflow.WriteServiceMeta(stateDir, &workflow.ServiceMeta{
			Hostname: "myproject", Mode: topology.PlanModeLocalStage, PrimarySetupName: own,
			Stages: []topology.StageRef{{Hostname: "app"}},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := recordDeploySetupMetaFromContent(stateDir, "myproject", "dev", zeropsYAML); err != nil {
			t.Fatal(err)
		}
		if meta, err := workflow.FindServiceMeta(stateDir, "myproject"); err != nil || meta.PrimarySetupName != own {
			t.Errorf("setup after the push = %q, %v, want %q", meta.PrimarySetupName, err, own)
		}
	}
}

// Production of one stage records its setup on the pair; the next launch, of
// another stage, does not take it.
// witness: internal/tools/launch_promotables.go | if meta.ProdSetupName != "" && len(meta.Stages) < 2 { → if meta.ProdSetupName != "" {
func TestLaunchFromDevPair_LSNamedStageSetup_AnotherStagesRecordedSetupIsNotTaken(t *testing.T) {
	stateDir := t.TempDir()
	installLaunchGateReady(t, stateDir, "appdev", canonicalLaunchTestRemoteURL, func(m *workflow.ServiceMeta) {
		m.Mode = topology.PlanModeStandard
		m.Stages = []topology.StageRef{{Hostname: "appstage", SetupName: "web"}, {Hostname: "jobsstage", SetupName: "jobs"}}
	})
	setupOf := func(host string) string {
		meta, err := workflow.FindServiceMeta(stateDir, host)
		if err != nil || meta == nil {
			t.Fatalf("record of %s = %v, %v", host, meta, err)
		}
		setup, _ := resolveLaunchSetupName(LaunchPromotableInput{Hostname: host}, "", meta)
		return setup
	}
	jobs := setupOf("jobsstage")
	recordProdLaunchBackRefs(stateDir, &launchState{TargetProjectID: "prod-1", TargetProjectName: "shop-prod"},
		[]resolvedLaunchRuntime{{ChoiceHostname: "jobsstage", PushHostname: "appdev", StageHostname: "jobsstage", ProdHostname: "jobs", SetupName: jobs}})
	if meta, err := workflow.FindServiceMeta(stateDir, "appdev"); err != nil || meta.ProdSetupName != "jobs" {
		t.Fatalf("the launch recorded %+v, %v; want its setup on the pair", meta, err)
	}
	if got := setupOf("appdev"); got != "web" {
		t.Errorf("the pair's launch after its jobs stage's builds setup %q, want its first stage's", got)
	}
}

// A stage zcp's record names and the project no longer runs is refused by name.
// witness: internal/tools/workflow_launch_production.go | } else if errors.Is(composeErr, errLaunchRuntimeGone) { → } else if errors.Is(composeErr, errLaunchRuntimeGone) && false {
func TestLaunchFromDevPair_LSStageGone_IsNotReadyToLaunch(t *testing.T) {
	stateDir := t.TempDir()
	installLaunchGateReady(t, stateDir, "appdev", canonicalLaunchTestRemoteURL, func(m *workflow.ServiceMeta) {
		m.Mode = topology.PlanModeStandard
		m.Stages = []topology.StageRef{{Hostname: "appstage"}, {Hostname: "jobsstage"}}
	})
	client := pLP3MockClient().WithServices([]platform.ServiceStack{launchService("appdev", "nodejs@22"), launchService("appstage", "nodejs@22")})
	input := pLP3CompleteInput()
	input.TargetService = "jobsstage"
	result, _, err := handleLaunchProduction(t.Context(), "source-project-id", client, nil, nil, input, stateDir, pLP3ContainerRuntime(), pLP3SSHFrozen(), "")
	if err != nil {
		t.Fatal(err)
	}
	if text := extractText(result); strings.Contains(text, `"status":"ready-to-launch"`) || !strings.Contains(text, "jobsstage") || !strings.Contains(text, "runs no such service") {
		t.Errorf("a stage the project does not run:\n%s", text)
	}
}

// witness: internal/tools/launch_bundle_compose.go | cmp.Or(r.StageHostname, launchRuntimeHost(r)) → cmp.Or(launchRuntimeHost(r), r.StageHostname)
// witness: internal/tools/launch_promotables.go | derivePromotedProdHostname(cmp.Or(stageHost, runtimeHost)) → derivePromotedProdHostname(cmp.Or(runtimeHost, stageHost))
func TestLaunchFromDevPair_LSNamedStage_TheNamedStageIsLaunched(t *testing.T) {
	stateDir := t.TempDir()
	installLaunchGateReady(t, stateDir, "appdev", canonicalLaunchTestRemoteURL, func(m *workflow.ServiceMeta) {
		m.Mode = topology.PlanModeStandard
		m.Stages = []topology.StageRef{{Hostname: "appstage"}, {Hostname: "jobsstage"}}
	})
	client := pLP3MockClient().WithServices([]platform.ServiceStack{
		launchService("appdev", "nodejs@22"), launchService("appstage", "nodejs@22"), launchService("jobsstage", "python@3.12"),
	})
	input := pLP3CompleteInput()
	input.TargetService = "jobsstage"

	result, _, err := handleLaunchProduction(t.Context(), "source-project-id", client, nil, nil, input, stateDir, pLP3ContainerRuntime(), pLP3SSHFrozen(), "")
	if err != nil {
		t.Fatal(err)
	}
	text := extractText(result)
	if !strings.Contains(text, "ready-to-launch") || !strings.Contains(text, `"hostname":"jobs","type":"python@3.12","role":"runtime"`) {
		t.Errorf("production is not made from the named stage:\n%s", text)
	}
}
