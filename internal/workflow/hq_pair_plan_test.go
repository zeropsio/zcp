package workflow

import (
	"fmt"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/topology"
)

// refusedInMate are calls a Mate's tools refuse for a pair whose code is in HQ.
var refusedInMate = []string{`strategy="git-push"`, "git-push-setup", "build-integration", `targetService="appstage"`}

func hqPairMeta(mode topology.Mode, closeMode topology.CloseDeployMode, push topology.GitPushState, deployed bool) *ServiceMeta {
	meta := &ServiceMeta{
		Hostname: "appdev", Mode: mode, BootstrappedAt: "2026-12-01T00:00:00Z",
		CloseDeployMode: closeMode, GitPushState: push, BuildIntegration: topology.BuildIntegrationNone,
		RemoteURL: "https://hq.example/git/org/app/appdev.git", HQ: &HQRepoRef{Repo: "appdev"},
	}
	if mode == topology.ModeStandard {
		meta.Stages = []topology.StageRef{{Hostname: "appstage", SetupName: "prod"}}
	}
	if deployed {
		meta.FirstDeployedAt = "2026-12-02T00:00:00Z"
	}
	return meta
}

// HP-ACCEPTED
// witness: internal/workflow/deploy_intent.go | if firstDeployBypass || target.CodeInHQ { → if firstDeployBypass {
// witness: internal/workflow/build_plan.go | target.Mode == topology.ModeStage && intent.Delivery != DeployDeliveryGitPush → false
func TestHQPairPlan_HPACCEPTED_NamesNoCallAMateRefuses(t *testing.T) {
	t.Parallel()
	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []topology.Mode{topology.ModeStandard, topology.ModeSimple, topology.ModeDev} {
		for _, closeMode := range []topology.CloseDeployMode{topology.CloseModeAuto, topology.CloseModeUnset, topology.CloseModeManual} {
			for _, push := range []topology.GitPushState{topology.GitPushConfigured, topology.GitPushBroken} {
				for _, runtime := range []topology.RuntimeClass{topology.RuntimeDynamic, topology.RuntimeImplicitWeb} {
					for _, deployed := range []bool{false, true} {
						t.Run(fmt.Sprintf("%s/%s/%s/%s/deployed=%v", mode, closeMode, push, runtime, deployed), func(t *testing.T) {
							t.Parallel()
							services := SnapshotsFromMetas([]*ServiceMeta{hqPairMeta(mode, closeMode, push, deployed)})
							hosts := make([]string, 0, len(services))
							for i := range services {
								services[i].Deployed = deployed
								services[i].RuntimeClass = runtime
								hosts = append(hosts, services[i].Hostname)
							}
							env := StateEnvelope{Phase: PhaseDevelopActive, Environment: EnvContainer, Mate: true, Services: services, WorkSession: &WorkSessionSummary{Intent: "change the page", Services: hosts}}
							plan := BuildPlan(env)
							if closeMode != topology.CloseModeManual && (plan.Primary.Tool != "zerops_deploy" || plan.Primary.Args["targetService"] != "appdev" || plan.Primary.Args["strategy"] != "") {
								t.Errorf("primary = %+v, want the dev half's own deploy", plan.Primary)
							}
							if stage, ok := plan.PerService["appstage"]; ok && stage.Tool == "zerops_deploy" {
								t.Errorf("stage step = %+v, want no deploy", stage)
							}
							atoms, err := Synthesize(env, corpus)
							if err != nil {
								t.Fatal(err)
							}
							texts := map[string]string{"status": RenderStatus(Response{Envelope: env, Plan: &plan})}
							for _, atom := range atoms {
								texts[atom.AtomID] = atom.Body
							}
							for name, text := range texts {
								for _, call := range refusedInMate {
									if strings.Contains(text, call) {
										t.Errorf("%s names %s:\n%s", name, call, text)
									}
								}
							}
						})
					}
				}
			}
		}
	}
}

// HP-STAGE
// witness: internal/workflow/render.go | env.LeaseList()), env) { → env.LeaseList()), env) && false {
func TestHQPairPlan_HPSTAGE_IsTheDevHalfsDraft(t *testing.T) {
	t.Parallel()
	env := StateEnvelope{
		Phase: PhaseDevelopActive, Mate: true,
		Services:    SnapshotsFromMetas([]*ServiceMeta{hqPairMeta(topology.ModeStandard, topology.CloseModeAuto, topology.GitPushConfigured, true)}),
		WorkSession: &WorkSessionSummary{Intent: "change the page", Services: []string{"appstage"}},
	}
	for i := range env.Services {
		env.Services[i].Deployed = true
	}
	plan := BuildPlan(env)
	if plan.Primary.Tool != "zerops_dev_server" || plan.Primary.Args["hostname"] != "appdev" {
		t.Errorf("primary = %+v, want the dev half's dev server", plan.Primary)
	}
	if out := RenderStatus(Response{Envelope: env, Plan: &plan}); strings.Contains(out, "zerops_deploy") {
		t.Errorf("status offers a deploy of the stage:\n%s", out)
	}
}

// HP-ROUTE
// witness: internal/workflow/router.go | m.GitPushState == topology.GitPushConfigured && !m.CodeInHQ() → m.GitPushState == topology.GitPushConfigured
// witness: internal/workflow/router.go | input.Environment, input.Mate) → input.Environment, false)
func TestHQPairPlan_HPROUTE_OffersNoPushSetup(t *testing.T) {
	t.Parallel()
	meta := hqPairMeta(topology.ModeStandard, topology.CloseModeAuto, topology.GitPushConfigured, true)
	for _, offer := range Route(RouterInput{Mate: true, ServiceMetas: []*ServiceMeta{meta}, LiveServices: []string{"appdev", "appstage"}}) {
		if strings.Contains(offer.Hint, "git-push-setup") || strings.Contains(offer.Hint, "GIT_TOKEN") {
			t.Errorf("%s hint = %s", offer.Workflow, offer.Hint)
		}
	}
}
