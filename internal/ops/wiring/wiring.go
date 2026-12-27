// Package wiring reads which parts of an application a value points at and
// rewrites it for the place a copy of a part runs in (docs/spec-mate.md §2.8e
// What a change affects, Wiring). It is the one reading of a value's link to
// a part: the affected set, a Draft's overlay, a change's previews and a group
// environment's values all go through it. It sits below ops and ops/bundle,
// which both call it.
package wiring

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/zeropsio/zcp/internal/topology"
)

// Names is what a value can name a part by: the hostname of each part's
// main's preview and the project's subdomain host ("a012.prg1.zerops.app",
// or its bare label "a012"), which a part's public address is written with;
// "" reads only the `${zeropsSubdomainHost}` form of an address.
type Names struct {
	Parts         []string
	SubdomainHost string
}

// Place is the table of the place a copy runs in: for each part it holds
// there, keyed by the hostname of the part's main's preview, its row.
// Environment marks a group environment, a project of its own, where every
// reference to a part moves; beside main's previews only a reference to an
// address (`hostname`, `zeropsSubdomain`) does. Resolve marks a Draft, where a
// container has no service of its own to reference: a moved reference is
// written as the value it resolves to.
type Place struct {
	Rows        map[string]Row
	Environment bool
	Resolve     bool
}

// Row is a part in a place: its hostname there, its public address there for
// each HTTP port of its stage setup (none for a part with no HTTP port), and
// the port that answers each such port there.
type Row struct {
	Host      string
	Addresses map[int]string
	Ports     map[int]int
}

// The keys of a part's own variables that name where it is (L1): a reference
// to any other key, a secret or a port, points at nothing.
const (
	keyHostname  = "hostname"
	keySubdomain = "zeropsSubdomain"
)

type kind int

const (
	kindBare kind = iota
	kindHostPort
	kindURLHost
	kindReference
	kindAddress
)

// occurrence is one place in a value that names a part.
type occurrence struct {
	start, end int
	part       string
	kind       kind
	// port is the port written beside the host, 0 for none (an address
	// written without one serves on 80).
	port   int
	suffix string
	// key is a reference's key; hostEnd is where the part's name ends in a
	// public address.
	key     string
	ref     topology.EnvRef
	hostEnd int
}

const networkSuffix = ".zerops"

// addressDomain is what follows the project's label in a public address,
// written out or by variables (`.${zeropsLocation}.zerops.app`).
const addressDomain = `\.(?:[A-Za-z0-9.-]|\$\{[^}]*\})+`

// portUnknown is the port of a public address that writes it as a variable or
// leaves its domain out: no table row answers for it.
const portUnknown = -1

// hostBoundary is what may follow a hostname in a URL: anything a hostname
// cannot hold, so `apistage.example.com` (a domain) and `apistage2` name
// nothing.
func hostBoundary(value string, at int) bool {
	if at >= len(value) {
		return true
	}
	c := value[at]
	hostChar := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '.' || c == '-'
	return !hostChar
}

// byLength is parts, the longest first, so `${api_dev_x}` is api-dev's.
func byLength(parts []string) []string {
	out := slices.Clone(parts)
	slices.SortFunc(out, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	return out
}

// refHost is a hostname as a reference spells it: `my-db` as `my_db`.
func refHost(host string) string { return strings.ReplaceAll(host, "-", "_") }

// scan finds every place value names one of the parts. every: a reference
// to any key of a part counts, as in a group environment.
func (n Names) scan(value string, every bool) []occurrence {
	if value == "" || len(n.Parts) == 0 {
		return nil
	}
	parts := byLength(n.Parts)
	found := references(value, parts, every)
	found = append(found, n.addresses(value, parts)...)
	found = append(found, urlHosts(value, parts)...)
	found = append(found, listItems(value, parts)...)
	slices.SortStableFunc(found, func(a, b occurrence) int { return a.start - b.start })
	var out []occurrence
	end := -1
	for _, o := range found {
		if o.start >= end {
			out = append(out, o)
			end = o.end
		}
	}
	return out
}

// references finds `${<part>_<key>}`; every also takes the keys that are no
// address of the part.
func references(value string, parts []string, every bool) []occurrence {
	var found []occurrence
	for _, ref := range topology.FindEnvRefs(value) {
		for _, part := range parts {
			key, ok := strings.CutPrefix(ref.Name, refHost(part)+"_")
			if !ok || key == "" {
				continue
			}
			if every || key == keyHostname || key == keySubdomain {
				o := occurrence{start: ref.Start, end: ref.End, part: part, kind: kindReference, key: key, ref: ref}
				if key == keyHostname {
					o.readEndpoint(value)
				}
				found = append(found, o)
			}
			break
		}
	}
	return found
}

// addresses finds each part's public address, written out with the
// project's subdomain host or in the `${zeropsSubdomainHost}` form; its path
// or query and its scheme stay outside the occurrence, because a wss:// link or
// a cookie domain names the same address.
func (n Names) addresses(value string, parts []string) []occurrence {
	if n.SubdomainHost == "" && !strings.Contains(value, "${zeropsSubdomainHost}") {
		return nil
	}
	var out []occurrence
	for _, part := range parts {
		forms := []string{`\$\{zeropsSubdomainHost\}((?:-(?:[0-9]+|\$\{[^}]*\}))?)(` + addressDomain + `)?`}
		switch prefix, rest, ok := strings.Cut(n.SubdomainHost, "."); {
		case ok && prefix != "" && rest != "":
			forms = append(forms, regexp.QuoteMeta(prefix)+`((?:-[0-9]+)?)(\.`+regexp.QuoteMeta(rest)+`)`)
		case !ok && prefix != "":
			// Zerops names some projects' subdomain host by its bare label
			// ("8a"): the domain is whatever the address carries.
			forms = append(forms, regexp.QuoteMeta(prefix)+`((?:-[0-9]+)?)(`+addressDomain+`)`)
		}
		for _, form := range forms {
			re := regexp.MustCompile(`(^|[^A-Za-z0-9_-])` + regexp.QuoteMeta(part) + `-` + form)
			for _, m := range re.FindAllStringSubmatchIndex(value, -1) {
				if !hostBoundary(value, m[1]) {
					continue
				}
				port := 80
				if m[4] < m[5] {
					var err error
					if port, err = strconv.Atoi(value[m[4]+1 : m[5]]); err != nil {
						port = portUnknown
					}
				}
				if m[6] < 0 {
					port = portUnknown // the code that reads it adds the domain
				}
				out = append(out, occurrence{start: m[3], end: m[1], part: part, kind: kindAddress, port: port, hostEnd: m[3] + len(part)})
			}
		}
	}
	return out
}

// urlHosts finds each part's hostname as the host of a URL's authority:
// after `://` and after any user-info (`user:pw@`), with the port written
// beside it. A user name, an e-mail address or a scope (`@appstage/ui`) is no
// host.
func urlHosts(value string, parts []string) []occurrence {
	var out []occurrence
	for at := 0; ; {
		i := strings.Index(value[at:], "://")
		if i < 0 {
			break
		}
		from := at + i + len("://")
		at = from
		if o, ok := authorityHost(value, from); ok && slices.Contains(parts, o.part) {
			out = append(out, o)
		}
	}
	return out
}

// authorityHost reads the host of the URL whose `://` ends at from, after any
// user name and password.
func authorityHost(value string, from int) (occurrence, bool) {
	end := len(value)
	if k := strings.IndexAny(value[from:], "/?#, \t\n"); k >= 0 {
		end = from + k
	}
	host := from
	if k := strings.LastIndex(value[from:end], "@"); k >= 0 {
		host = from + k + 1
	}
	o, ok := networkHost(value[:end], host)
	o.kind = kindURLHost
	return o, ok
}

// networkHost reads the word at start as a host on the project's network; false
// when a domain or another character follows it.
func networkHost(value string, start int) (occurrence, bool) {
	end := start
	for !hostBoundary(value, end) && value[end] != '.' {
		end++
	}
	if end == start {
		return occurrence{}, false
	}
	o := occurrence{start: start, end: end, part: value[start:end], kind: kindBare}
	o.readEndpoint(value)
	if o.port != 0 || strings.HasPrefix(value[o.end:], ":${") {
		o.kind = kindHostPort
	}
	return o, hostBoundary(value, o.end)
}

// readEndpoint adds the `.zerops` suffix and the port written after the host.
func (o *occurrence) readEndpoint(value string) {
	if strings.HasPrefix(value[o.end:], networkSuffix) && hostBoundary(value, o.end+len(networkSuffix)) {
		o.suffix = networkSuffix
		o.end += len(networkSuffix)
	}
	o.end, o.port = portAfter(value, o.end)
}

// portAfter is where a host ending at end ends with the `:<port>` written
// beside it, and that port (0 for none).
func portAfter(value string, end int) (int, int) {
	if end >= len(value) || value[end] != ':' {
		return end, 0
	}
	j := end + 1
	for j < len(value) && value[j] >= '0' && value[j] <= '9' {
		j++
	}
	if j == end+1 {
		return end, 0
	}
	port, _ := strconv.Atoi(value[end+1 : j])
	return j, port
}

// hostSetting is a connection string's setting whose value is a host, as in
// `host=db port=5432`, `Server=db;Port=5432` and `mysql:host=db`.
var hostSetting = regexp.MustCompile(`(?i)(?:^|[;:\s"'])(?:host|hostname|server|addr|data source)=$`)

// listItems finds the hosts written without a scheme. A bare word is one only
// as a whole comma-separated item or the value of a hostSetting. A port tells
// a host at any place where a connection string or a list writes one:
// `user:pass@tcp(db:3306)/app`, `"api:3000"`.
func listItems(value string, parts []string) []occurrence {
	var out []occurrence
	at := 0
	for item := range strings.SplitSeq(value, ",") {
		for _, word := range split(value, at, at+len(item), " \t\r\n\"'") {
			for _, field := range split(value, word.from, beforeURL(value, word), ";=@()[]") {
				o, ok := networkHost(value[:field.to], field.from)
				if !ok || !slices.Contains(parts, o.part) {
					continue
				}
				rest := value[o.end:field.to]
				if o.kind == kindBare && value[field.from:field.to] != strings.TrimSpace(item) {
					if !hostSetting.MatchString(value[:field.from]) {
						continue
					}
					o.kind = kindHostPort
				}
				if rest == "" || o.kind == kindHostPort && strings.IndexAny(rest, ":/") == 0 {
					out = append(out, o)
				}
			}
		}
		at += len(item) + 1
	}
	return out
}

// beforeURL is where the part of word that can hold a host without a scheme
// ends. A URL's host is urlHosts' to read, and a query names no host
// (`?tag=api:42`).
func beforeURL(value string, word span) int {
	text := value[word.from:word.to]
	end := len(text)
	if i := strings.Index(text, "://"); i >= 0 {
		end = i
	}
	if i := strings.IndexAny(text[:end], "?#"); i >= 0 {
		end = i
	}
	return word.from + end
}

type span struct{ from, to int }

// split is the pieces of value[from:to] between the separators.
func split(value string, from, to int, separators string) []span {
	var out []span
	for from < to {
		end := to
		if i := strings.IndexAny(value[from:to], separators); i >= 0 {
			end = from + i
		}
		if end > from {
			out = append(out, span{from, end})
		}
		from = end + 1
	}
	return out
}

var (
	serviceScheme = regexp.MustCompile(`^(?i:https?|wss?|smtps?|rediss?|valkeys?|postgres(?:ql)?|mysql|mariadb|mongodb|amqps?|nats|tcp|udp|clickhouse|kafka)://`)
	addressKey    = regexp.MustCompile(`(?i)(?:HOST|HOSTNAME|ADDR|ENDPOINT|URL|URI)$`)
	hostKey       = regexp.MustCompile(`(?i)(?:HOST|HOSTNAME|ADDR)$`)
)

// AddressedService finds a candidate before the project lists it. A custom
// scheme can name an app screen and a URL variable can hold a relative path.
func AddressedService(key, value string) string {
	if scheme := serviceScheme.FindString(value); scheme != "" {
		o, ok := authorityHost(value, len(scheme))
		if ok && (o.end == len(value) || strings.IndexAny(value[o.end:], "/?#") == 0) {
			return o.part
		}
		return ""
	}
	o, ok := networkHost(value, 0)
	if !ok {
		return ""
	}
	rest := value[o.end:]
	if o.kind == kindBare && hostKey.MatchString(key) && rest == "" {
		return o.part
	}
	if o.kind == kindHostPort && addressKey.MatchString(key) &&
		(rest == "" || strings.HasPrefix(rest, "/") && !strings.ContainsAny(rest, " \t\r\n")) {
		return o.part
	}
	return ""
}

// PointsAt lists the parts that a preview or Draft reaches through value.
func (n Names) PointsAt(value string) []string {
	return partsOf(n.scan(value, false))
}

// TierTargets includes references to any key, since a tier runs in its own project.
func (n Names) TierTargets(value string) []string {
	return partsOf(n.scan(value, true))
}

// LocalTargets leaves public links for the tier to judge by its project's label and ports.
func (n Names) LocalTargets(value string) []string {
	return partsOf(slices.DeleteFunc(n.scan(value, true), func(o occurrence) bool { return o.kind == kindAddress }))
}

// ServiceReads counts references and project network addresses. A bare word
// such as SANDBOX_KIND=box cannot establish a dependency on a service.
func (n Names) ServiceReads(value string) []string {
	return partsOf(slices.DeleteFunc(n.scan(value, true), func(o occurrence) bool {
		return o.kind == kindAddress || o.kind == kindBare && o.suffix == ""
	}))
}

// ReferencedParts reads only references where a command can name a package or image.
func (n Names) ReferencedParts(value string) []string {
	return partsOf(references(value, byLength(n.Parts), true))
}

func partsOf(found []occurrence) []string {
	var parts []string
	for _, o := range found {
		if !slices.Contains(parts, o.part) {
			parts = append(parts, o.part)
		}
	}
	slices.Sort(parts)
	return parts
}

// Wire is value as a copy in place gets it: each place it points at a part
// the table holds rewritten in the form it was written — a hostname to the
// table's hostname, a port beside it that is one of the part's stage HTTP
// ports to the table's port for it, a public address to the table's, its
// path and query kept. A part the table does not hold keeps its value.
func (n Names) Wire(value string, place Place) string {
	occurrences := n.scan(value, place.Environment)
	if len(occurrences) == 0 {
		return value
	}
	var b strings.Builder
	at := 0
	for _, o := range occurrences {
		row, held := place.Rows[o.part]
		b.WriteString(value[at:o.start])
		at = o.end
		written := value[o.start:o.end]
		if held {
			written = place.wire(value, o, row, written)
		}
		b.WriteString(written)
	}
	b.WriteString(value[at:])
	return b.String()
}

// wire is one occurrence rewritten for row; written as it stood when the
// table cannot say it.
func (p Place) wire(value string, o occurrence, row Row, written string) string {
	port := func(port int) string {
		if moved, ok := row.Ports[port]; ok {
			return strconv.Itoa(moved)
		}
		return strconv.Itoa(port)
	}
	beside := o.suffix
	if strings.HasSuffix(row.Host, networkSuffix) {
		beside = ""
	}
	if o.port > 0 {
		beside += ":" + port(o.port)
	}
	switch o.kind {
	case kindBare, kindHostPort, kindURLHost:
		return row.Host + beside
	case kindReference:
		// Beside main's previews an address reference is written as the
		// table's address: the copy's own subdomain variable exists only once
		// its subdomain is on, after its first deploy, while a sibling's
		// build may bake the value in before.
		if o.key == keySubdomain && !p.Environment {
			if address := row.address(); address != "" {
				return o.ref.Modify(address)
			}
		}
		// Beside main's previews and in a Draft a hostname reference is
		// written as the table's hostname: the copy's service may start
		// after its caller, and a reference whose service appears after a
		// container started stays literal in what already runs there
		// (spec-zerops-env-lifecycle). A hostname is fixed at import.
		if o.key == keyHostname && !p.Environment {
			return o.ref.Modify(row.Host) + beside
		}
		if p.Resolve {
			return written
		}
		return "${" + refHost(row.Host) + "_" + o.key + o.ref.Raw[2+len(o.ref.Name):] + beside
	case kindAddress:
		if p.Environment {
			return row.Host + value[o.hostEnd:o.end]
		}
		if address := row.Addresses[o.port]; address != "" {
			return strings.TrimPrefix(address, "https://")
		}
	}
	return written
}

// address is the row's address on its lowest stage HTTP port, what a
// part's `zeropsSubdomain` stands for; "" for a part with none.
func (r Row) address() string {
	ports := make([]int, 0, len(r.Addresses))
	for port := range r.Addresses {
		ports = append(ports, port)
	}
	if len(ports) == 0 {
		return ""
	}
	return r.Addresses[slices.Min(ports)]
}
