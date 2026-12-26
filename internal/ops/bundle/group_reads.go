package bundle

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/ops/wiring"
)

// What a tier's runtimes read of the project's services.
//
// A runtime reads a service through a variable: one of the setup it builds —
// the setup a tier names for it, with those of every setup it extends — or
// one of its own the tier writes as written in its vault. A variable reads
// a service by a `${host_key}` reference (the platform's interpolator spells
// `my-db` as `my_db`), or by the service as the host of an address on the
// project network — right after `://` or `@`, or opening a `host:port`
// value, as the hostname alone or `host.zerops`, and followed by what ends a
// hostname (`:`, `/`, the end). A `-` or a `.` after it makes it another
// name: a subdomain URL (`box-${zeropsSubdomainHost}-8080.prg1.zerops.app`)
// reaches the service from outside, a domain is not the project's. A bare
// word stays a word — `SMTP_HOST: mailpit` and `SANDBOX_KIND: box` read
// alike — so it reads nothing.
//
// A tier has to carry what its runtimes read, or an environment made from it
// starts an app that cannot reach it. So a tier carries the Zerops Box a
// runtime it carries reads, by either kind of variable (GroupBox) — a
// runtime it does not carry, such as one serving the Mate itself, takes its
// Box nowhere — and a read by a setup the tier builds of any other service
// the Mate's project runs that the tier does not carry refuses the whole
// recipe (groupTierClosure): a tier on the group repository stays there. A
// runtime's own variables never refuse it: one naming a service the tier
// leaves out is left for a person to set (group_absent.go). Only a hostname the project runs is a
// service, so a project variable (`${zeropsSubdomainHost}`) or a group
// environment's own runtime under its own name never is.
//
// A production launch is one more such tier, of the runtimes it launches
// (BuildLaunch): it reads them with the same reader, carries the Box they
// read, and refuses a read of a service it does not carry (closureGaps).

// serviceReader finds the services among a set of hostnames a setup's
// variables read, its patterns built once per recipe.
type serviceReader struct {
	// refHosts are the hostnames as a reference spells them, longest first:
	// `${api_v2_port}` is api-v2's, not api's.
	refHosts []string
	// byRef maps a reference spelling back to the hostname.
	byRef map[string]string
	// addresses is each hostname's address pattern.
	addresses map[string]*regexp.Regexp
}

// serviceRead is one variable of a setup that reads a service.
type serviceRead struct {
	// variable is the variable's block and key: `run.envVariables.BOX_API_URL`.
	variable string
	host     string
}

func newServiceReader(hosts []string) *serviceReader {
	sr := &serviceReader{byRef: map[string]string{}, addresses: map[string]*regexp.Regexp{}}
	for _, h := range hosts {
		if h = strings.TrimSpace(h); h == "" || sr.addresses[h] != nil {
			continue
		}
		ref := canonicalRefHost(h)
		sr.refHosts = append(sr.refHosts, ref)
		sr.byRef[ref] = h
		q := regexp.QuoteMeta(h)
		sr.addresses[h] = regexp.MustCompile(`(?:(?:://|@)` + q + `(?:\.zerops)?|(?:^|[\s,])` + q + `(?:\.zerops)?:[0-9]+)(?:[^A-Za-z0-9_.\-]|$)`)
	}
	sort.Slice(sr.refHosts, func(i, j int) bool {
		if len(sr.refHosts[i]) != len(sr.refHosts[j]) {
			return len(sr.refHosts[i]) > len(sr.refHosts[j])
		}
		return sr.refHosts[i] < sr.refHosts[j]
	})
	return sr
}

// reads is what setup of a zerops.yaml body reads among the reader's
// hostnames, in its build.envVariables and its run.envVariables — each with
// those of the setups it extends — by variable, then hostname. A body that
// does not parse, or a setup it does not declare, reads nothing.
func (sr *serviceReader) reads(body, setup string) []serviceRead {
	if len(sr.addresses) == 0 {
		return nil
	}
	var out []serviceRead
	for _, v := range setupVariables(body, setup) {
		for _, host := range sr.hostsIn(v.value) {
			out = append(out, serviceRead{variable: v.name, host: host})
		}
	}
	return out
}

// setupVariable is one text variable of a setup: its block and key
// (`run.envVariables.BOX_API_URL`) and its value.
type setupVariable struct{ name, value string }

// readSetups is body's setups by name, none for one that does not parse.
func readSetups(body string) map[string]buildReadSetup {
	var doc struct {
		Zerops []buildReadSetup `yaml:"zerops"`
	}
	if err := yaml.Unmarshal([]byte(body), &doc); err != nil {
		return nil
	}
	bySetup := make(map[string]buildReadSetup, len(doc.Zerops))
	for _, s := range doc.Zerops {
		bySetup[s.Setup] = s
	}
	return bySetup
}

// SetupRunKeys is the names setup's run.envVariables gives in body, those of
// the setups it extends among them, whatever each value's type.
func SetupRunKeys(body, setup string) map[string]bool {
	keys := map[string]bool{}
	for key := range inheritedVars(readSetups(body), setup, func(x buildReadSetup) map[string]any { return x.Run.EnvVariables }, map[string]bool{}) {
		keys[key] = true
	}
	return keys
}

// RunKeysTaken is the names each of was's setups gives in its run.envVariables
// that the same setup of body does not, by setup.
func RunKeysTaken(was, body string) map[string]map[string]bool {
	taken, setups := map[string]map[string]bool{}, readSetups(body)
	for setup := range readSetups(was) {
		if _, declared := setups[setup]; !declared {
			continue
		}
		gives := SetupRunKeys(body, setup)
		for key := range SetupRunKeys(was, setup) {
			if !gives[key] {
				if taken[setup] == nil {
					taken[setup] = map[string]bool{}
				}
				taken[setup][key] = true
			}
		}
	}
	return taken
}

// setupVariables is setup's build.envVariables, then its run.envVariables,
// each with those of the setups it extends, by key. None for a body that does
// not parse or a setup it does not declare.
func setupVariables(body, setup string) []setupVariable {
	if strings.TrimSpace(body) == "" || strings.TrimSpace(setup) == "" {
		return nil
	}
	bySetup := readSetups(body)
	if _, declared := bySetup[setup]; !declared {
		return nil
	}
	blocks := []struct {
		name string
		vars map[string]any
	}{
		{"build.envVariables", inheritedVars(bySetup, setup, func(x buildReadSetup) map[string]any { return x.Build.EnvVariables }, map[string]bool{})},
		{"run.envVariables", inheritedVars(bySetup, setup, func(x buildReadSetup) map[string]any { return x.Run.EnvVariables }, map[string]bool{})},
	}
	var out []setupVariable
	for _, block := range blocks {
		for _, key := range slices.Sorted(maps.Keys(block.vars)) {
			if value, ok := block.vars[key].(string); ok {
				out = append(out, setupVariable{name: block.name + "." + key, value: value})
			}
		}
	}
	return out
}

// variableBlocks are the fields of a zerops.yaml and of a tier that hold
// variables, whose values alone may be a service's address: in a command
// `@redis/client` is a package and `redis:7` an image.
var variableBlocks = map[string]bool{"envVariables": true, "envSecrets": true, "dotEnvSecrets": true, "vault": true}

// ServicesRead is which of hosts the values of a YAML body read, a
// zerops.yaml's or a tier's: by a variable of the service in any of its
// fields, by its address in a variable's value. A body that does not parse is
// read line by line, for the first alone.
func ServicesRead(body string, hosts []string) map[string]bool {
	read := map[string]bool{}
	sr := newServiceReader(hosts)
	add := func(hosts []string) {
		for _, host := range hosts {
			read[host] = true
		}
	}
	var doc yaml.Node
	if yaml.Unmarshal([]byte(body), &doc) != nil {
		for line := range strings.SplitSeq(body, "\n") {
			add(sr.referencedIn(line))
		}
		return read
	}
	var walk func(node *yaml.Node, variable bool)
	walk = func(node *yaml.Node, variable bool) {
		switch {
		case node.Kind == yaml.ScalarNode && variable:
			add(sr.hostsIn(node.Value))
		case node.Kind == yaml.ScalarNode:
			add(sr.referencedIn(node.Value))
		}
		for i, child := range node.Content {
			block := node.Kind == yaml.MappingNode && i%2 == 1 && variableBlocks[node.Content[i-1].Value]
			walk(child, variable || block)
		}
	}
	walk(&doc, false)
	return read
}

// referencedIn is the hostnames one value reads by a variable of theirs.
func (sr *serviceReader) referencedIn(value string) []string {
	var hosts []string
	for _, name := range parseDollarBraceRefs(value) {
		if ref := longestHostPrefix(name, sr.refHosts); ref != "" {
			hosts = append(hosts, sr.byRef[ref])
		}
	}
	return hosts
}

// hostsIn is the hostnames one value reads, sorted.
func (sr *serviceReader) hostsIn(value string) []string {
	found := map[string]bool{}
	for _, host := range sr.referencedIn(value) {
		found[host] = true
	}
	for host, address := range sr.addresses {
		if address.MatchString(value) {
			found[host] = true
		}
	}
	return slices.Sorted(maps.Keys(found))
}

// tierReader is an entry of a tier and what it reads with: the setup of its
// pair's zerops.yaml the tier builds for it — a runtime's, or the one a
// part's dev pool (pool) has its leases deploy; none for a utility, whose
// zerops.yaml the recipe never reads — and the values of its own variables
// the tier writes as written (writtenValues).
type tierReader struct {
	hostname, setup, body string
	pool                  bool
	vault                 []string
}

// writtenValues is the values of envs a tier writes as written, each through
// promote (nil keeps it as it is): a secret the tier generates (tierSecret,
// which judges an address of the Mate's own project public as the tier does)
// is never written, so it names nothing. An address of the Mate's own
// project written out reads nothing, so what the tier writes for one — a
// reference to a service the tier carries, or the address as written — reads
// nothing more than it does.
func writtenValues(envs []ProjectEnvVar, promote func(string) string, mate mateAddressReader) []string {
	values := make([]string, 0, len(envs))
	for _, env := range envs {
		if secret, _ := tierSecret(env, mate); secret {
			continue
		}
		value := env.Value
		if promote != nil {
			value = promote(value)
		}
		values = append(values, value)
	}
	return values
}

// TierClosureError is BuildGroupRecipe's refusal of a recipe a tier of which
// carries a runtime whose setup reads a service the Mate's project runs and
// the tier does not carry (groupTierClosure). Recipe is the recipe's name;
// Reads are those reads, each as groupTierClosure says it — the tier, the
// runtime, the setup, the variable and the service. The recipe pass tells it
// from the composer's other refusals by its type and makes it a required
// step in its own words (Error), never in a second phrasing.
type TierClosureError struct {
	Recipe string
	Reads  []string
	// Renamed is set when a read names a part the tier runs under another name.
	Renamed bool
	// TestMail is set when a read names a test mail catcher.
	TestMail bool
}

// ClosureRefusal is what every TierClosureError says, whatever it names.
const ClosureRefusal = "a tier carries a runtime whose setup reads a service this Mate's project runs and the tier does not carry"

func (e *TierClosureError) Error() string {
	return fmt.Sprintf("group recipe %q: "+ClosureRefusal+", so an environment made from it would start an app that cannot reach it — nothing is proposed until every tier carries what its runtimes read: %s. %s",
		e.Recipe, strings.Join(e.Reads, "; "), GapWay(e.Renamed, e.TestMail))
}

// GapWay is the way out of a read its tier lacks: of a part the tier runs
// under another name when renamed, of a test mail catcher when testMail.
func GapWay(renamed, testMail bool) string {
	way := "Carry the service in that tier (the warnings say why it is left out) or stop the setup reading it"
	if renamed {
		way += ". A part has another name in each environment, so its address cannot stand in a setup: give the calling stage a variable with the value it reads now, under a name the setup does not use (`zerops_env action=\"set\"` on that stage), which each tier writes with its own name. Then have the setup read that variable in a Draft: `${NAME}` in run.envVariables, `${RUNTIME_NAME}` in build.envVariables"
	}
	if testMail {
		way += ". " + TestMailWords
	}
	return way
}

// StageNamesInSetup is each variable of setup, in body, that reaches one of
// names' parts — the application's stages in the Mate's project — by a name
// every group environment gives another (GroupPromotedHostname): a service read
// a tier's closure refuses once it is on main (serviceReader), or a value a
// tier's variable is rewritten by (wiring.Names). Each is said as `<variable>
// names "<stage>"`, read in the setup such an environment builds, which it
// returns too (GroupEnvironmentSetup).
func StageNamesInSetup(body, setup string, names wiring.Names) (built string, reads []string) {
	built = GroupEnvironmentSetup(GroupRuntime{ZeropsYAMLBody: body}, setup)
	names.Parts = slices.DeleteFunc(slices.Clone(names.Parts), func(host string) bool { return GroupPromotedHostname(host) == host })
	sr := newServiceReader(names.Parts)
	for _, v := range setupVariables(body, built) {
		hosts := slices.Concat(sr.hostsIn(v.value), names.PointsAt(v.value))
		slices.Sort(hosts)
		for _, host := range slices.Compact(hosts) {
			reads = append(reads, fmt.Sprintf("%s names %q", v.name, host))
		}
	}
	return built, reads
}

// closureGap is a read by a reader, through the setup it builds, of a service
// the project runs that what carries the reader does not carry.
type closureGap struct {
	reader tierReader
	read   serviceRead
	// runsAs is the name the tier runs that service under, "" for none.
	runsAs string
}

// String says the gap as `runtime "<host>" builds setup "<setup>", whose
// <variable> names "<service>"`, and the name the tier runs it under — a dev
// pool "deploys" the setup instead.
func (g closureGap) String() string {
	builds := fmt.Sprintf("runtime %q builds", g.reader.hostname)
	if g.reader.pool {
		builds = fmt.Sprintf("dev pool %q deploys", g.reader.hostname)
	}
	said := fmt.Sprintf("%s setup %q, whose %s names %q", builds, g.reader.setup, g.read.variable, g.read.host)
	if g.runsAs != "" {
		said += fmt.Sprintf(", which the tier runs as %q", g.runsAs)
	}
	return said
}

// closureGaps is each read by a reader — by the setup it builds — of a
// service the project runs (project) that is not carried (carried), in the
// readers' order, each once. A hostname no service of the project has is no
// service: a project variable, or a runtime's own name where it runs. A
// reader's own variables never make a gap.
func closureGaps(sr *serviceReader, readers []tierReader, carried, project map[string]bool) []closureGap {
	var out []closureGap
	seen := map[string]bool{}
	for _, reader := range readers {
		for _, read := range sr.reads(reader.body, reader.setup) {
			if !project[read.host] || carried[read.host] {
				continue
			}
			gap := closureGap{reader: reader, read: read}
			if line := gap.String(); !seen[line] {
				seen[line] = true
				out = append(out, gap)
			}
		}
	}
	return out
}

// groupTierClosure is each gap of a tier (closureGaps), in the tier's order,
// but a gap reading a utility zcp's rule leaves out of the tier (out),
// which holds the tier back instead (heldBack) and refuses no other tier. A
// gap naming a part the tier runs under another name (renames) says that name.
func groupTierClosure(sr *serviceReader, readers []tierReader, carried, project map[string]bool, out map[string]bool, renames map[string]string) (unclosed, heldBack []closureGap) {
	for _, gap := range closureGaps(sr, readers, carried, project) {
		if out[gap.read.host] {
			heldBack = append(heldBack, gap)
			continue
		}
		if name := renames[gap.read.host]; carried[name] {
			gap.runsAs = name
		}
		unclosed = append(unclosed, gap)
	}
	return unclosed, heldBack
}

// tierHostnames is the hostnames a tier's services carry.
func tierHostnames(services []yamlItem) map[string]bool {
	hosts := make(map[string]bool, len(services))
	for _, item := range services {
		for _, field := range item.fields {
			if host, ok := field.value.(string); ok && field.key == "hostname" {
				hosts[host] = true
			}
		}
	}
	return hosts
}

// tierReads is what the readers of a tier read among sr's hostnames — through
// the setup the tier builds for them or the variables it writes for them —
// by hostname: the readers that read it, in the tier's order.
func tierReads(sr *serviceReader, readers []tierReader) map[string][]string {
	out := map[string][]string{}
	add := func(host, reader string) {
		if !slices.Contains(out[host], reader) {
			out[host] = append(out[host], reader)
		}
	}
	for _, reader := range readers {
		for _, read := range sr.reads(reader.body, reader.setup) {
			add(read.host, reader.hostname)
		}
		for _, value := range reader.vault {
			for _, host := range sr.hostsIn(value) {
				add(host, reader.hostname)
			}
		}
	}
	return out
}

// groupBoxes is the Boxes every tier chooses from, sorted and each once; a
// Box the reader did not describe whole is left out and said.
func groupBoxes(in []GroupBox) ([]GroupBox, []string) {
	var boxes []GroupBox
	var warnings []string
	seen := map[string]bool{}
	for _, b := range in {
		if strings.TrimSpace(b.Hostname) == "" || strings.TrimSpace(b.ServiceType) == "" {
			warnings = append(warnings, fmt.Sprintf("Zerops Box %q is left out of the recipe: its hostname or type is unknown", b.Hostname))
			continue
		}
		if seen[b.Hostname] {
			continue
		}
		seen[b.Hostname] = true
		boxes = append(boxes, b)
	}
	sort.SliceStable(boxes, func(i, j int) bool { return boxes[i].Hostname < boxes[j].Hostname })
	return boxes, warnings
}

// boxHostnames is the Boxes' hostnames.
func boxHostnames(boxes []GroupBox) []string {
	hosts := make([]string, 0, len(boxes))
	for _, b := range boxes {
		hosts = append(hosts, b.Hostname)
	}
	return hosts
}

// boxesAnyPartReads is the Boxes some tier may carry, sorted: those a setup
// any tier builds for a runtime reads — the dev half's, and each part's
// stage and group-environment setup — or a runtime's or a utility's own
// variables do. A group environment's part never takes such a Box's
// hostname. mate judges what a tier writes as written (writtenValues).
func boxesAnyPartReads(sr *serviceReader, boxes []GroupBox, runtimes []GroupRuntime, parts map[string][]groupPart, utilities []GroupUtility, mate mateAddressReader) []string {
	readers := make([]tierReader, 0, 3*len(runtimes)+len(utilities))
	for _, r := range runtimes {
		readers = append(readers, tierReader{hostname: r.DevHostname, setup: r.SetupName, body: r.ZeropsYAMLBody, vault: writtenValues(r.ServiceEnvs, nil, mate)})
		for _, part := range parts[r.DevHostname] {
			readers = append(readers,
				tierReader{hostname: r.DevHostname, setup: part.setup, body: r.ZeropsYAMLBody, vault: writtenValues(part.envs, nil, mate)},
				tierReader{hostname: r.DevHostname, setup: part.environmentSetup, body: r.ZeropsYAMLBody})
		}
	}
	for _, u := range utilities {
		readers = append(readers, tierReader{hostname: u.Hostname, vault: writtenValues(u.ServiceEnvs, nil, mate)})
	}
	read := tierReads(sr, readers)
	var hosts []string
	for _, b := range boxes {
		if len(read[b.Hostname]) > 0 {
			hosts = append(hosts, b.Hostname)
		}
	}
	return hosts
}

// groupBoxEntry writes a Box as a Box import takes it: its hostname and
// type, created with the managed services — before every runtime that reads
// it — and its public access as it runs, which its sandboxes' port URLs
// need. No mode, no HA variant and no scale: it is one VM. The comment names
// the runtimes that read it and what a new Box needs.
func groupBoxEntry(b GroupBox, readers []string) (map[string]any, string) {
	entry := boxImportEntry(b)
	comment := fmt.Sprintf("A Zerops Box, read by %s. A Box can be created only in a project in region prg1, and it comes up with no base: finish its setup with `zbox setup` (zcp's zerops_import does it itself).",
		quoteAnd(readers))
	return entry, strings.Join(wrapWords(comment, commentWidth-4), "\n")
}

// boxImportEntry is a Box as an import takes it, for a tier and a launch
// alike: its hostname and type, the managed services' priority, and its
// public access when b has it on. No build, no mode, no HA variant and no
// scale: it is one VM.
func boxImportEntry(b GroupBox) map[string]any {
	entry := map[string]any{
		"hostname": b.Hostname,
		"type":     b.ServiceType,
		"priority": managedPriority,
	}
	if b.SubdomainEnabled {
		entry["enableSubdomainAccess"] = true
	}
	return entry
}

// groupBoxWarnings says which Box no tier carries: nothing the recipe
// carries reads it, so it is no part of the app — an agent's own Box.
func groupBoxWarnings(boxes []GroupBox, carried map[string]bool) []string {
	var warnings []string
	for _, b := range boxes {
		if !carried[b.Hostname] {
			warnings = append(warnings, fmt.Sprintf(
				"Zerops Box %q (%s) is not carried in the recipe: no runtime the recipe carries reads it, so it is no part of the app — a variable of a runtime that names it (a ${%s_…} reference, or http://%s:8080), in its setup or its own, brings it into every tier that carries that runtime",
				b.Hostname, b.ServiceType, canonicalRefHost(b.Hostname), b.Hostname))
		}
	}
	return warnings
}
