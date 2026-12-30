package tools

import (
	"testing"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// witness: internal/tools/workflow_checks.go | if !devIsLocal && target.Runtime.DevHostname → if target.Runtime.DevHostname
// witness: internal/tools/workflow_checks.go | typeCheckStages := devIsLocal || → typeCheckStages :=
func TestCheckProvision_BRLocalHalf_AsksOnlyForWhatIsImported(t *testing.T) {
	t.Parallel()
	service := func(name, typ, status string) platform.ServiceStack {
		return platform.ServiceStack{ID: name, Name: name, Status: platform.ReadServiceStatus(status),
			ServiceStackTypeInfo: platform.ServiceTypeInfo{ServiceStackTypeVersionName: typ}}
	}
	stage := service("appstage", "nodejs@22", "READY_TO_DEPLOY")
	tests := []struct {
		name  string
		env   workflow.Environment
		route workflow.BootstrapRoute
		mode  topology.Mode
		live  []platform.ServiceStack
		want  bool
	}{
		{"local classic pair, its stage only", workflow.EnvLocal, "", topology.PlanModeStandard, []platform.ServiceStack{stage}, true},
		{"local recipe pair, its stage only", workflow.EnvLocal, workflow.BootstrapRouteRecipe, topology.PlanModeStandard, []platform.ServiceStack{stage}, true},
		{"local classic pair, a stage of another type", workflow.EnvLocal, "", topology.PlanModeStandard, []platform.ServiceStack{service("appstage", "go@1", "READY_TO_DEPLOY")}, false},
		{"local classic pair, no stage", workflow.EnvLocal, "", topology.PlanModeStandard, nil, false},
		{"local classic lone dev, no runtime", workflow.EnvLocal, "", topology.PlanModeDev, nil, true},
		{"local classic simple, its service missing", workflow.EnvLocal, "", topology.PlanModeSimple, nil, false},
		{"local recipe simple, its service missing", workflow.EnvLocal, workflow.BootstrapRouteRecipe, topology.PlanModeSimple, nil, false},
		{"local adopted pair, its dev missing", workflow.EnvLocal, workflow.BootstrapRouteAdopt, topology.PlanModeStandard, []platform.ServiceStack{stage}, false},
		{"container classic pair, its dev missing", workflow.EnvContainer, "", topology.PlanModeStandard, []platform.ServiceStack{stage}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runtime := workflow.RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: tt.mode}
			if tt.mode == topology.PlanModeStandard {
				runtime.ExplicitStage = "appstage"
			}
			plan := &workflow.ServicePlan{Targets: []workflow.BootstrapTarget{{Runtime: runtime}}}
			engine := workflow.NewEngine(t.TempDir(), tt.env, nil)
			if _, err := engine.BootstrapStart("proj-1", "local half"); err != nil {
				t.Fatalf("BootstrapStart: %v", err)
			}
			check := checkProvision(platform.NewMock().WithServices(tt.live), nil, "proj-1", engine)
			got, err := check(t.Context(), plan, &workflow.BootstrapState{Route: tt.route})
			if err != nil {
				t.Fatalf("provision check: %v", err)
			}
			if got.Passed != tt.want {
				t.Errorf("passed = %v, want %v: %+v", got.Passed, tt.want, got.Checks)
			}
		})
	}
}
