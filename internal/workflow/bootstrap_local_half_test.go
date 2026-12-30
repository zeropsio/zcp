package workflow

import (
	"testing"

	"github.com/zeropsio/zcp/internal/topology"
)

// witness: internal/workflow/bootstrap_outputs.go | bs.Route == BootstrapRouteAdopt || → bs.Route != BootstrapRouteRecipe ||
// witness: internal/workflow/bootstrap_outputs.go | BootstrapRouteAdopt || target.Runtime.IsExisting { → BootstrapRouteAdopt {
func TestWriteMetas_BCLocalHalf_RecordsWhatZeropsHas(t *testing.T) {
	t.Parallel()
	pair := RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: topology.PlanModeStandard, ExplicitStage: "appstage"}
	existing := pair
	existing.IsExisting = true
	lone := RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: topology.PlanModeDev}
	simple := RuntimeTarget{DevHostname: "appdev", Type: "nodejs@22", BootstrapMode: topology.PlanModeSimple}
	tests := []struct {
		name    string
		env     Environment
		route   BootstrapRoute
		runtime RuntimeTarget
		want    topology.Mode // "" = no meta
	}{
		{"local, a pair of the unnamed classic route", EnvLocal, "", pair, topology.PlanModeLocalStage},
		{"local, a classic pair", EnvLocal, BootstrapRouteClassic, pair, topology.PlanModeLocalStage},
		{"local, a recipe pair", EnvLocal, BootstrapRouteRecipe, pair, topology.PlanModeLocalStage},
		{"local, a classic lone dev", EnvLocal, "", lone, ""},
		{"local, a recipe lone dev", EnvLocal, BootstrapRouteRecipe, lone, ""},
		{"local, a classic simple service", EnvLocal, "", simple, topology.PlanModeSimple},
		{"local, a pair whose dev service is on Zerops", EnvLocal, "", existing, topology.PlanModeStandard},
		{"local, an adopted pair", EnvLocal, BootstrapRouteAdopt, pair, topology.PlanModeStandard},
		{"container, a classic pair", EnvContainer, "", pair, topology.PlanModeStandard},
		{"container, a classic lone dev", EnvContainer, "", lone, topology.PlanModeDev},
	}
	for _, tt := range tests {
		for step, record := range map[string]func(*Engine, *WorkflowState){
			"provision": (*Engine).writeProvisionMetas,
			"close":     (*Engine).writeBootstrapOutputs,
		} {
			t.Run(tt.name+"/"+step, func(t *testing.T) {
				t.Parallel()
				eng := NewEngine(t.TempDir(), tt.env, nil)
				record(eng, &WorkflowState{SessionID: "s", Bootstrap: &BootstrapState{
					Route: tt.route, Plan: &ServicePlan{Targets: []BootstrapTarget{{Runtime: tt.runtime}}},
				}})
				meta, err := ReadServiceMeta(eng.stateDir, "appdev")
				if err != nil {
					t.Fatalf("ReadServiceMeta: %v", err)
				}
				var got topology.Mode
				if meta != nil {
					got = meta.Mode
				}
				if got != tt.want {
					t.Errorf("recorded mode = %q, want %q", got, tt.want)
				}
			})
		}
	}
}
