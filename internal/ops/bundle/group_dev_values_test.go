package bundle

import (
	"testing"

	"github.com/zeropsio/zcp/internal/recipe"
)

// witness: internal/ops/bundle/group.go | if inputs.DevValues { → if true {
// witness: internal/ops/bundle/group_dev_values.go | if env.Key == PoolSSHIsolationKey || own → if own
// witness: internal/ops/bundle/group_dev_values.go | own[env.Key] || shared[env.Key] { → own[env.Key] || shared["-"] {
// witness: internal/ops/bundle/group_dev_values.go | part.envs = append(slices.Clip(part.envs), env) → part.envs = append(slices.Clip(part.envs[:0]), env)
// witness: internal/ops/bundle/group_dev_values.go | mateOwnAddress(value, label, hosts); → mateOwnAddress(value, "", nil);
// witness: internal/ops/bundle/group_dev_values.go | value, _ := withoutMateFrameSources(env.Value) → value := env.Value
func TestBuildGroupRecipe_GSDevValues_AStageRunsWithWhatItsPoolAloneHolds(t *testing.T) {
	t.Parallel()
	in := groupInputsFixture()
	r := &in.Runtimes[0]
	r.DevPool, r.ServiceType = true, "swarm@1"
	dev, stage := r.DevHostname, &r.Stages[0]
	r.ServiceEnvs = []ProjectEnvVar{
		{Key: "RETURN_DAYS", Value: "30"},
		{Key: "OWN", Value: "dev"},
		{Key: "SHARED", Value: "dev"},
		{Key: "LOOP", Value: "http://" + dev + ".zerops:3000"},
		{Key: PoolSSHIsolationKey, Value: "vpn"},
		{Key: "FRAMES", Value: "'self' https://mate.zerops.io https://" + dev + "-a001-8080.prg1.zerops.app"},
	}
	in.MateSubdomainHost = "a001.prg1.zerops.app"
	stage.ServiceEnvs = []ProjectEnvVar{{Key: "OWN", Value: "stage"}}
	in.ProjectEnvs = append(in.ProjectEnvs, ProjectEnvVar{Key: "SHARED", Value: "project"})
	for _, asked := range []bool{false, true} {
		in.DevValues = asked
		layout, _, err := BuildGroupRecipe(in)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(layout.DevOnly) == 1 && layout.DevOnly[0] == (recipe.DevValue{Dev: dev, Stage: stage.Hostname, Key: "LOOP", Address: dev}); got != asked {
			t.Errorf("DevValues %t: left out %+v", asked, layout.DevOnly)
		}
		for _, tier := range layout.Tiers {
			host := tier.Hostnames[stage.Hostname]
			if host == "" {
				host = stage.Hostname // the AI Agent tier renames none
			}
			if got := TierVaultValue(tier.ImportYAML, host, "RETURN_DAYS"); (got == "30") != asked {
				t.Errorf("DevValues %t, %s: RETURN_DAYS = %q", asked, tier.Title, got)
			}
			if got := TierVaultValue(tier.ImportYAML, host, "OWN"); got != "stage" {
				t.Errorf("DevValues %t, %s: OWN = %q, want the stage's", asked, tier.Title, got)
			}
			for _, key := range []string{"SHARED", "LOOP", PoolSSHIsolationKey} {
				if TierHoldsValue(tier.ImportYAML, host, key) {
					t.Errorf("DevValues %t, %s gives %s %s", asked, tier.Title, host, key)
				}
			}
		}
	}
}
