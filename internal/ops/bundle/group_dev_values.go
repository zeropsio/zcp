package bundle

import (
	"maps"
	"slices"

	"github.com/zeropsio/zcp/internal/ops/wiring"
	"github.com/zeropsio/zcp/internal/recipe"
)

// carryDevValues gives each part with a stage the values its pair's dev half
// holds and neither the stage nor the project does, but a pool's own setting.
// An agent sets a variable where its code runs, on the dev half, and the
// merged code reads it wherever the stage's setup runs. Which of them the
// stage's setup gives itself is the hand-over's to say: the Draft's
// zerops.yaml may differ from this one (StageRunKeys). One that names a
// service no group environment runs (hosts, mateOwnHosts; label the Mate's
// subdomain label) would point a stage at the dev loop: it is left out and
// answered.
func carryDevValues(runtimes []GroupRuntime, parts map[string][]groupPart, projectEnvs []ProjectEnvVar, hosts map[string]bool, label string) []recipe.DevValue {
	keysOf := func(envs []ProjectEnvVar) map[string]bool {
		keys := make(map[string]bool, len(envs))
		for _, env := range envs {
			keys[env.Key] = true
		}
		return keys
	}
	shared := keysOf(projectEnvs)
	var left []recipe.DevValue
	for _, r := range runtimes {
		list := parts[r.DevHostname]
		for i := range list {
			part := &list[i]
			if part.stage == "" {
				continue
			}
			own := keysOf(part.envs)
			for _, env := range r.ServiceEnvs {
				if env.Key == PoolSSHIsolationKey || own[env.Key] || shared[env.Key] {
					continue
				}
				// Mate's origin among frame sources lets it show the app.
				value, _ := withoutMateFrameSources(env.Value)
				if address := mateOwnAddress(value, label, hosts); address != "" {
					left = append(left, recipe.DevValue{Dev: r.DevHostname, Stage: part.stage, Key: env.Key, Address: address})
					continue
				}
				part.envs = append(slices.Clip(part.envs), env)
			}
		}
	}
	return left
}

// StageRunKeys is the names the setup of each of r's stages gives in its
// zerops.yaml's run.envVariables, by the stage's hostname; none for a stage
// whose setup cannot be told without a guess.
func StageRunKeys(r GroupRuntime) map[string]map[string]bool {
	keys := make(map[string]map[string]bool, len(r.Stages))
	for host, setup := range StageSetups(r) {
		keys[host] = SetupRunKeys(r.ZeropsYAMLBody, setup)
	}
	return keys
}

// StageSetups is the setup of each of r's stages by its hostname; none for a
// stage whose setup cannot be told without a guess.
func StageSetups(r GroupRuntime) map[string]string {
	setups, _ := groupPartSetups(r)
	of := make(map[string]string, len(r.Stages))
	for i, stage := range r.Stages {
		if i < len(setups) {
			of[stage.Hostname] = setups[i]
		}
	}
	return of
}

// mateOwnAddress is what of value names one of hosts, services only the Mate
// runs: its public address, or its hostname; "" for none.
func mateOwnAddress(value, label string, hosts map[string]bool) string {
	if address := mateAddressIn(value, label, hosts); address != "" {
		return address
	}
	names := wiring.Names{Parts: slices.Collect(maps.Keys(hosts))}
	if named := names.TierTargets(value); len(named) > 0 {
		return named[0]
	}
	return ""
}
