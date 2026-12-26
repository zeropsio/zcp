package bundle

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
)

// An agent may set the address of a service before it creates the service. A
// recipe composed between the two cannot tell a mail catcher that only the
// Mate will run from a database every environment gets, so it writes no such
// value and says so. Once the service is there the tiers judge the value by
// what they run (vaultWriter.without), and the Draft whose code names it
// brings it.

// plainHost is a service's hostname as Zerops allows it, with the project
// network's own suffix or not.
const plainHost = `([a-z][a-z0-9]*)(?:\.zerops)?`

var (
	// urlHost finds the plain host of a URL of a scheme that reaches a service.
	// Another scheme may name an app's screen (shop://home).
	urlHost = regexp.MustCompile(`^(?i:https?|wss?|smtps?|rediss?|valkeys?|postgres(?:ql)?|mysql|mariadb|mongodb|amqps?|nats|tcp|udp|clickhouse|kafka)://(?:[^/@\s]*@)?` + plainHost + `(?::\d+)?(?:[/?#]|$)`)
	// hostPort finds it before a port, in a variable named as an address.
	hostPort   = regexp.MustCompile(`^` + plainHost + `:\d+(?:/\S*)?$`)
	addressKey = regexp.MustCompile(`(?i)(?:HOST|HOSTNAME|ADDR|ENDPOINT|URL|URI)$`)
	// loneHost finds it as the whole value, in a variable named as a host: a
	// lone word in a URL's is a path of the app (LOGIN_URL=dashboard).
	loneHost = regexp.MustCompile(`^` + plainHost + `$`)
	hostKey  = regexp.MustCompile(`(?i)(?:HOST|HOSTNAME|ADDR)$`)
)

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
	found := urlHost.FindStringSubmatch(value)
	if found == nil && addressKey.MatchString(env.Key) {
		found = hostPort.FindStringSubmatch(value)
	}
	if found == nil && hostKey.MatchString(env.Key) && !recipeBoolean.MatchString(value) {
		found = loneHost.FindStringSubmatch(value)
	}
	if found == nil || found[1] == "localhost" {
		return ""
	}
	return found[1]
}
