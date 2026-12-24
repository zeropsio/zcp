package bundle

import (
	"regexp"
	"slices"
	"strings"
)

// An agent may set the address of a service before it creates the service. A
// setup composed between the two cannot tell a mail catcher that only the Mate
// will run from a database every environment gets, so it writes no such value.
// Once the service is there the tiers judge it by what they run
// (vaultWriter.without), and the Draft whose code names it brings it.

// plainHost is a service's hostname as Zerops allows it, with the project
// network's own suffix or not.
const plainHost = `([a-z][a-z0-9]*)(?:\.zerops)?`

var (
	// urlHost finds the plain host of a URL of a scheme that reaches a service.
	// Another scheme may name an app's screen (shop://home).
	urlHost = regexp.MustCompile(`^(?i:https?|wss?|smtps?|rediss?|valkeys?|postgres(?:ql)?|mysql|mariadb|mongodb|amqps?|nats|tcp|udp|clickhouse|kafka)://(?:[^/@\s]*@)?` + plainHost + `(?:[:/?#]|$)`)
	// loneHost finds it as the whole value, a port and a path after it or not.
	loneHost = regexp.MustCompile(`^` + plainHost + `(?::\d+)?(?:/\S*)?$`)
	// addressKey is the name of a variable whose lone word is an address: of
	// any other it is just a word (LOG_LEVEL=info).
	addressKey = regexp.MustCompile(`(?i)(?:HOST|HOSTNAME|ADDR|ENDPOINT|URL|URI)$`)
)

// WithoutUnplacedAddresses is in without the variables that hold the address
// of a service the project does not run.
func (in GroupRecipeInputs) WithoutUnplacedAddresses() GroupRecipeInputs {
	if len(in.ProjectHostnames) == 0 {
		return in
	}
	hosts := slices.Clone(in.ProjectHostnames)
	for _, r := range in.Runtimes {
		hosts = append(hosts, r.DevHostname)
		for _, stage := range r.Stages {
			hosts = append(hosts, stage.Hostname)
		}
	}
	placed := func(envs []ProjectEnvVar) []ProjectEnvVar {
		return slices.DeleteFunc(slices.Clone(envs), func(env ProjectEnvVar) bool { return unplacedAddress(env, hosts) })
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

// unplacedAddress reports whether env's value, or one of a list, is the
// address of a service that is none of hosts.
func unplacedAddress(env ProjectEnvVar, hosts []string) bool {
	return slices.ContainsFunc(strings.Split(env.Value, ","), func(item string) bool {
		item = strings.TrimSpace(item)
		found := urlHost.FindStringSubmatch(item)
		if found == nil && addressKey.MatchString(env.Key) {
			found = loneHost.FindStringSubmatch(item)
		}
		return found != nil && found[1] != "localhost" && !slices.Contains(hosts, found[1])
	})
}
