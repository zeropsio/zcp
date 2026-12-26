package bundle

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/zeropsio/zcp/internal/platform"
)

// A value of the Mate's project may name the public address of one of its
// own services written out — `https://appstage-9108-3000.prg1.zerops.app`,
// 9108 the first label of the project's subdomain host. Copied into a tier it
// names the Mate's service from every project the tier makes, and renamed
// with its part (`app-9108-3000`) a host that exists nowhere: a Stage and a
// Small Production made from such a tier came up with a server address of
// no service. Every project a tier makes — the AI Agent tier's too — gets a
// subdomain label of its own, and the platform gives it to the project's
// services and variables as `${zeropsSubdomainHost}` from the project's
// creation, before any service is built: an address written with it
// resolved on the first boot, in a service variable and a project variable
// alike, on a project with no subdomain enabled anywhere (a live check
// read `https://app-${zeropsSubdomainHost}-8080.prg1.zerops.app` as the
// address with the project's own label, `https://app-<label>-8080.…`). So
// every tier writes such an address as the address the service it names has
// in the environment the tier makes:
//
//   - `https://<host>-${zeropsSubdomainHost}-<port>.` and the domain as
//     written, <host> the tier's name for the service (a group environment's
//     part renamed: appstage → app), no `-<port>` where the address names
//     none (port 80);
//   - what follows the address — a path, a query — kept.
//
// Never as `${zeropsSubdomain}` or `${<host>_zeropsSubdomain}`:
// zeropsSubdomain holds one `https://` address for each HTTP port the
// service serves, one per line, so a reference written for a setup of one
// HTTP port became two lines once its setup gained a second (5196), and the
// app reading it refused to start. And since the label is there from
// the start, the address needs no service created before its reader: it adds
// no read the order sees (orderSubdomainReads), and a project variable, which
// every service reads, is written the same way.
//
// A tier writes it so only where its service builds a setup whose HTTP
// ports — any number of them — include the one the address names, and the
// value writes the address `https://` with no port after it. An address that
// cannot be shown to be the service's is kept as written and said, never
// guessed: a setup declaring another HTTP port or none; a service the recipe
// reads no setup of (a utility, a managed service, a Box, a dev pool); a
// bare host or another scheme. A reference a person wrote —
// `${zeropsSubdomain}` of the value's own service, `${<host>_zeropsSubdomain}`
// of another the tier carries — to a service whose setup declares several
// HTTP ports is kept as written and said the same way, naming the form to
// write for the one meant, and the order still orders it. An address of a
// service the tier leaves out is not carried at all (valueWriter.without);
// one of a service a step of the Mate's brings back is kept as it is: an
// address written out reads nothing (spec-workflows.md §8 PS-3), what a
// tier's runtimes read is the closure check's (PS-3a), and the address the
// rewrite writes names only what the tier carries, so it adds no read.
//
// The address is as public as the subdomain it names, so it never makes a
// value look secret: the secret rule reads its label — the platform's name
// for the project, which may be a number (9108) and as often is not (a016) —
// as a number (tierSecret), where before a label with a letter in it made
// the whole value opaque and generated. Everything else the rule weighs
// stands: a credential's name, a password in the URL. A value the platform
// flags sensitive or reads back masked is a secret as before; a secret is
// generated (groupVaultFields), never rewritten and never said.

// mateAddress is a public address of a service of the Mate's own project
// written out in a value.
type mateAddress struct {
	// start and end bound the address in the value, `https://` included.
	start, end int
	// host is the service's hostname, lowercase.
	host string
	// port is the port the address names, 80 when it names none.
	port int
	// address is the host as written: `appstage-9108-3000.prg1.zerops.app`.
	address string
	// https reports the address written `https://` with no port after it,
	// the form the platform serves it in.
	https bool
}

// mateAddresses is every public address in value of a service among hosts
// (lowercase) of the Mate's own project, written out —
// `<hostname>-<label>[-<port>].<region>.zerops.app` (zerops.dev on devel),
// label the project's (mateSubdomainLabel) — in the order they stand. An
// address through the subdomain variables (`${zeropsSubdomainHost}`) names
// whichever project reads it, and a hostname holds no dash, so the label
// after the first one is the project's; a name going on past the address
// (`….zerops.app.example.com`) is a domain of its own.
func mateAddresses(value, label string, hosts map[string]bool) []mateAddress {
	if label == "" {
		return nil
	}
	var out []mateAddress
	for _, at := range zeropsSubdomainAddress.FindAllStringIndex(value, -1) {
		start, end := at[0], at[1]
		if end < len(value) && (value[end] == '.' || value[end] == '-') || start > 0 && value[start-1] == '_' {
			continue
		}
		address := value[start:end]
		first, _, _ := strings.Cut(strings.ToLower(address), ".")
		parts := strings.Split(first, "-")
		if len(parts) < 2 || len(parts) > 3 || !hosts[parts[0]] || parts[1] != label {
			continue
		}
		port := 80
		if len(parts) == 3 {
			if !recipePort.MatchString(parts[2]) {
				continue
			}
			port, _ = strconv.Atoi(parts[2])
		}
		found := mateAddress{start: start, end: end, host: parts[0], port: port, address: address}
		if strings.HasSuffix(strings.ToLower(value[:start]), "https://") {
			found.start -= len("https://")
			found.https = end == len(value) || value[end] != ':'
		}
		out = append(out, found)
	}
	return out
}

// setupHTTPPorts is the HTTP ports — run.ports items with httpSupport on,
// sorted — that setup of a zerops.yaml body declares: its own, else those of
// the one setup it extends. None when neither declares run.ports, the setup
// extends several, or the body does not parse.
func setupHTTPPorts(body, setup string) []int {
	entries := zeropsYAMLSetupEntries(body)
	for seen := map[string]bool{}; setup != "" && !seen[setup]; {
		seen[setup] = true
		entry, ok := entries[setup]
		if !ok {
			return nil
		}
		if run, ok := entry["run"].(map[string]any); ok {
			if list, ok := run["ports"].([]any); ok {
				return httpPorts(list)
			}
		}
		bases := yamlExtendsNames(entry["extends"])
		if len(bases) != 1 {
			return nil
		}
		setup = bases[0]
	}
	return nil
}

// httpPorts is the ports of a run.ports list whose httpSupport is on,
// sorted, each once.
func httpPorts(list []any) []int {
	var ports []int
	for _, item := range list {
		p, ok := item.(map[string]any)
		if !ok || p["httpSupport"] != true {
			continue
		}
		var port int
		switch v := p["port"].(type) {
		case int:
			port = v
		case string:
			port, _ = strconv.Atoi(strings.TrimSpace(v))
		}
		if port > 0 && !slices.Contains(ports, port) {
			ports = append(ports, port)
		}
	}
	slices.Sort(ports)
	return ports
}

// mateAddressReader tells the public addresses of the Mate's own project's
// services written out in a value (mateAddresses): label is the project's
// subdomain label, hosts its services, lowercase. The zero value tells none.
type mateAddressReader struct {
	label string
	hosts map[string]bool
}

// in is every address of the Mate's own project in value.
func (m mateAddressReader) in(value string) []mateAddress {
	return mateAddresses(value, m.label, m.hosts)
}

// public is value as the secret rule judges it: the label of each address of
// the Mate's own project read as the number it may well be.
func (m mateAddressReader) public(value string) string {
	found := m.in(value)
	if len(found) == 0 {
		return value
	}
	var b strings.Builder
	at := 0
	for _, a := range found {
		// The label follows the hostname and its dash.
		labelAt := a.end - len(a.address) + len(a.host) + len("-")
		b.WriteString(value[at:labelAt])
		b.WriteString("0")
		at = labelAt + len(m.label)
	}
	b.WriteString(value[at:])
	return b.String()
}

// tierSecret is recipeSecret of a variable a tier carries: an address of the
// Mate's own project written out is public, so its label never makes the
// value look secret (mateAddressReader.public) — but a value the platform
// flags sensitive or reads back masked is judged as it is.
func tierSecret(env ProjectEnvVar, mate mateAddressReader) (secret, setAgain bool) {
	if !env.Sensitive && env.Value != platform.MaskedEnvValue {
		env.Value = mate.public(env.Value)
	}
	return recipeSecret(env)
}

// valueWriter writes the variables a tier carries: which of them are secrets
// the tier generates or leaves for a person to set, what each other value is
// written as, what of a value names a service the tier leaves out, whether
// they are the project's, and it hears of each value left for a person to set
// (unsetValue).
type valueWriter interface {
	secret(env ProjectEnvVar) (secret, setAgain bool)
	write(key, value string) string
	project() bool
	without(value string) (rest, names string, public bool)
	leftPublic(key, host string)
	toSet(unset unsetValue)
}

// vaultWriter is the valueWriter of one owner's variables in a tier
// (tierAddresses.writer).
type vaultWriter struct {
	tier       *tierAddresses
	owner, own string
}

func (w vaultWriter) secret(env ProjectEnvVar) (secret, setAgain bool) {
	return tierSecret(env, w.tier.mate)
}

func (w vaultWriter) write(key, value string) string {
	return w.tier.write(w.owner, w.own, key, value)
}

// project is whether the variables are the project's: a secret a person
// sets is written empty there, which an environment made from the tier (HQ:
// a release's review, a Mate's stand-up) names as unset, and never in a
// service's vault, which an import writes onto the runtime as a value it
// holds, so the environment's keys (RP-TOSET) would read it as set.
func (w vaultWriter) project() bool { return w.owner == "" }

// toSet records a value the tier leaves for a person to set — once, on the
// write that renders the tier, never on the dry run that orders it.
func (w vaultWriter) toSet(unset unsetValue) {
	if !w.tier.collecting {
		unset.owner, unset.host = w.owner, w.own
		w.tier.unset = append(w.tier.unset, unset)
	}
}

// ownSubdomainReference is the reference to a service's own public address.
const ownSubdomainReference = "${zeropsSubdomain}"

// subdomainHostReference is the reference to the subdomain label of the
// project that reads it.
const subdomainHostReference = "${zeropsSubdomainHost}"

// addressBuild is the setup a tier's runtime builds, in its pair's
// zerops.yaml.
type addressBuild struct{ body, setup string }

// keptAddress is an address of the Mate's own project a tier keeps as
// written for a person to set (tierAddresses): the variable's owner and key,
// the address, why the tier keeps it, and the tier. reference reports a
// reference a person wrote (`${zeropsSubdomain}`) in place of the address.
type keptAddress struct {
	owner, key, address, why, tier string
	reference                      bool
}

// tierAddresses writes the Mate's own addresses in one tier's values.
type tierAddresses struct {
	// mate tells an address of the Mate's own project, and domain is the
	// domain its subdomain host is under (`prg1.zerops.app`), "" unknown.
	mate   mateAddressReader
	domain string
	title  string
	// promote names a group environment's own runtimes in the rest of a
	// value (pairPromoter), nil on the AI Agent tier; renames is its pair
	// halves' renames.
	promote func(string) string
	renames map[string]string
	// builds is the setup each runtime of the tier builds, and carried every
	// service the tier carries, by their hostnames in the tier; refHosts
	// maps a carried hostname as a reference spells it to the hostname.
	builds   map[string]addressBuild
	carried  map[string]bool
	refHosts map[string]string
	// services reads the project's services in a value, and absent are those
	// the tier leaves out for good, true for what only the Mate runs
	// (leavesOut).
	services *serviceReader
	absent   map[string]bool
	// elsewhere are those of absent that only other Mates run.
	elsewhere []string
	// linked are the variables left out for naming one of absent by its
	// public address alone (leftPublic).
	linked []unsetValue
	// collecting has write collect the public-address reads of the values it
	// writes (reads, projectReads) and say nothing of what it keeps: the dry
	// run the tier orders its priorities from (orderSubdomainReads).
	collecting   bool
	reads        []subdomainRead
	projectReads []projectRead
	// kept is what the tier kept as written for a person to set.
	kept []keptAddress
	// unset is what the tier leaves for a person to set, a secret no tier
	// carries and no random value serves or a value naming a service it leaves
	// out (groupVaultFields): its header names it.
	unset []unsetValue
}

// projectRead is a project variable's ${<host>_zeropsSubdomain} reference,
// which every service reads: the variable and the service it names.
type projectRead struct{ key, target string }

// carry records the services the tier carries, by their hostnames in it.
func (t *tierAddresses) carry(hosts []string) {
	t.carried, t.refHosts = map[string]bool{}, map[string]string{}
	for _, host := range hosts {
		t.carried[host] = true
		t.refHosts[canonicalRefHost(host)] = host
	}
}

// writer writes the variables of owner — `runtime "app"`, `dev pool
// "webpool"`, "" for the project's — whose own address is the one of the
// tier's service own ("" for none).
func (t *tierAddresses) writer(owner, own string) valueWriter {
	return vaultWriter{tier: t, owner: owner, own: own}
}

// write writes one value: each address of the Mate's own project as the
// address its service has in the environment the tier makes, or as written;
// the rest through promote. A group environment's value keeps only the app's
// own frame sources (withoutMateFrameSources).
func (t *tierAddresses) write(owner, own, key, value string) string {
	if t.promote != nil {
		value, _ = withoutMateFrameSources(value)
	}
	var b strings.Builder
	at := 0
	for _, a := range t.mate.in(value) {
		b.WriteString(t.rest(owner, own, key, value[at:a.start]))
		written := value[a.start:a.end]
		if host := t.tierHost(a.host); t.carried[host] {
			address, why := t.environmentAddress(host, a)
			switch {
			case why == "":
				written = address
			case !t.collecting:
				t.kept = append(t.kept, keptAddress{owner: owner, key: key, address: a.address, why: why, tier: t.title})
			}
		}
		b.WriteString(written)
		at = a.end
	}
	b.WriteString(t.rest(owner, own, key, value[at:]))
	return b.String()
}

// rest writes text of a value that holds no address of the Mate's own
// project, through promote. While the tier collects, it collects the
// public-address references text holds; on the write that renders the tier,
// it says each one that stands for no single address (severalHTTPPorts),
// kept as written.
func (t *tierAddresses) rest(owner, own, key, text string) string {
	if t.promote != nil {
		text = t.promote(text)
	}
	for _, name := range parseDollarBraceRefs(text) {
		spelled, ok := subdomainRefHost(name)
		target := t.refHosts[spelled]
		if "${"+name+"}" == ownSubdomainReference {
			target, ok = own, own != ""
		}
		switch {
		case !ok || target == "":
		case !t.collecting:
			if why := t.severalHTTPPorts(target); why != "" {
				t.kept = append(t.kept, keptAddress{owner: owner, key: key, address: "${" + name + "}", why: why, tier: t.title, reference: true})
			}
		case target == own:
		case own == "":
			t.projectReads = append(t.projectReads, projectRead{key: key, target: target})
		default:
			t.reads = append(t.reads, subdomainRead{reader: own, target: target, variable: "its " + key})
		}
	}
	return text
}

// tierHost is the tier's name for host, a service of the Mate's project.
func (t *tierAddresses) tierHost(host string) string {
	if renamed, ok := t.renames[host]; ok {
		return renamed
	}
	return host
}

// environmentAddress is a as the address of the tier's service host in the
// environment the tier makes — `https://<host>-${zeropsSubdomainHost}`, then
// the port and the domain as a writes them; why says why it cannot be.
func (t *tierAddresses) environmentAddress(host string, a mateAddress) (address, why string) {
	if !a.https {
		return "", "the platform serves the address as https:// with no port after it, which this value does not write"
	}
	build, read := t.builds[host]
	if !read {
		return "", fmt.Sprintf("the recipe reads no setup of %q, so whether it serves HTTP port %d is unknown", host, a.port)
	}
	ports := setupHTTPPorts(build.body, build.setup)
	switch {
	case len(ports) == 0:
		return "", fmt.Sprintf("%q builds setup %q, which declares no HTTP port", host, build.setup)
	case len(ports) == 1 && ports[0] != a.port:
		return "", fmt.Sprintf("%q builds setup %q, whose HTTP port is %d, not %d", host, build.setup, ports[0], a.port)
	case !slices.Contains(ports, a.port):
		return "", fmt.Sprintf("%q builds setup %q, whose HTTP ports are %s, not %d", host, build.setup, joinPorts(ports), a.port)
	}
	first, domain, _ := strings.Cut(a.address, ".")
	address = "https://" + host + "-" + subdomainHostReference
	if labels := strings.Split(first, "-"); len(labels) == 3 {
		address += "-" + labels[2]
	}
	return address + "." + domain, ""
}

// severalHTTPPorts says why a reference to the public address of the tier's
// service host stands for no single address: the setup it builds declares
// several HTTP ports, and zeropsSubdomain holds an address for each — ""
// when it does not.
func (t *tierAddresses) severalHTTPPorts(host string) string {
	build, read := t.builds[host]
	if !read {
		return ""
	}
	ports := setupHTTPPorts(build.body, build.setup)
	if len(ports) < 2 {
		return ""
	}
	domain := t.domain
	if domain == "" {
		domain = "<region>.zerops.app"
	}
	return fmt.Sprintf("zeropsSubdomain holds one https:// address per HTTP port, one per line, and %q builds setup %q, which declares HTTP ports %s: write https://%s-%s-<port>.%s for the one meant",
		host, build.setup, joinPorts(ports), host, subdomainHostReference, domain)
}

// joinPorts reads ports as `3000`, `3000 and 5173`, or `80, 3000 and 5173`.
func joinPorts(ports []int) string {
	words := make([]string, len(ports))
	for i, port := range ports {
		words[i] = strconv.Itoa(port)
	}
	if len(words) < 2 {
		return strings.Join(words, "")
	}
	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}

// keptAddressWarnings says each address — or a person's reference — a tier
// kept as written for a person to set, once for every tier that kept it for
// the same reason, in the order the tiers kept them.
func keptAddressWarnings(kept []keptAddress) []string {
	order, tiers := saidInTiers(kept, func(k keptAddress) (keptAddress, string) {
		tier := k.tier
		k.tier = ""
		return k, tier
	})
	warnings := make([]string, 0, len(order))
	for _, k := range order {
		variable := "project variable " + k.key
		if k.owner != "" {
			variable = k.key + " of " + k.owner
		}
		names := "names " + k.address + ", an address of this Mate's own project,"
		if k.reference {
			names = "reads " + k.address + ","
		}
		in, several := tierPhrase(tiers[k])
		keep, them := in+" keeps", "it"
		if several {
			keep, them = in+" keep", "them"
		}
		warnings = append(warnings, fmt.Sprintf(
			"%s %s and %s it as written: %s — set it by hand in an environment made from %s",
			variable, names, keep, k.why, them))
	}
	return warnings
}
