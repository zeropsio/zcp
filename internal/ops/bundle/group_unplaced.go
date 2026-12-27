package bundle

import (
	"cmp"
	"slices"
	"strings"

	"github.com/zeropsio/zcp/internal/ops/wiring"
	"github.com/zeropsio/zcp/internal/platform"
)

// An agent may set the address of a service before it creates the service. A
// recipe composed between the two cannot tell a mail catcher that only the
// Mate will run from a database every environment gets, so it writes no such
// value and says so. Once the service is there the tiers judge the value by
// what they run (vaultWriter.without), and the Draft whose code names it
// brings it.

// UnplacedAddress is a variable that holds the address of Service, which the
// project does not run.
type UnplacedAddress struct{ Key, Service string }

// UnplacedAddresses are the variables of the project and of its runtimes that
// hold the address of a service the project does not run.
func (in GroupRecipeInputs) UnplacedAddresses() []UnplacedAddress {
	if len(in.ProjectHostnames) == 0 {
		return nil
	}
	hosts, envs := in.projectValues()
	var unplaced []UnplacedAddress
	for _, env := range envs {
		if service := addressedService(env); service != "" && !slices.Contains(hosts, service) {
			unplaced = append(unplaced, UnplacedAddress{env.Key, service})
		}
	}
	slices.SortFunc(unplaced, func(a, b UnplacedAddress) int {
		return cmp.Or(cmp.Compare(a.Key, b.Key), cmp.Compare(a.Service, b.Service))
	})
	return slices.Compact(unplaced)
}

// projectValues are the services the project runs and the variables of the
// project and of its runtimes.
func (in GroupRecipeInputs) projectValues() (hosts []string, envs []ProjectEnvVar) {
	hosts, envs = slices.Clone(in.ProjectHostnames), slices.Clone(in.ProjectEnvs)
	for _, r := range in.Runtimes {
		hosts, envs = append(hosts, r.DevHostname), append(envs, r.ServiceEnvs...)
		for _, stage := range r.Stages {
			hosts, envs = append(hosts, stage.Hostname), append(envs, stage.ServiceEnvs...)
		}
	}
	return hosts, envs
}

// Without is in without the variables that hold one of unplaced.
func (in GroupRecipeInputs) Without(unplaced []UnplacedAddress) GroupRecipeInputs {
	if len(unplaced) == 0 {
		return in
	}
	placed := func(envs []ProjectEnvVar) []ProjectEnvVar {
		return slices.DeleteFunc(slices.Clone(envs), func(env ProjectEnvVar) bool {
			return slices.Contains(unplaced, UnplacedAddress{env.Key, addressedService(env)})
		})
	}
	in.ProjectEnvs = placed(in.ProjectEnvs)
	in.Runtimes = slices.Clone(in.Runtimes)
	for i, r := range in.Runtimes {
		in.Runtimes[i].ServiceEnvs = placed(r.ServiceEnvs)
		in.Runtimes[i].Stages = slices.Clone(r.Stages)
		for j, stage := range r.Stages {
			in.Runtimes[i].Stages[j].ServiceEnvs = placed(stage.ServiceEnvs)
		}
	}
	return in
}

// addressedService is the service whose address env holds, "" for none.
func addressedService(env ProjectEnvVar) string {
	value := strings.TrimSpace(env.Value)
	host := wiring.AddressedService(env.Key, value)
	if host == "" || host == "localhost" || recipeBoolean.MatchString(value) || platform.ValidateHostname(host) != nil {
		return ""
	}
	return host
}
