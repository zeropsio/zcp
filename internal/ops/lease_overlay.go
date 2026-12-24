package ops

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/ops/wiring"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"gopkg.in/yaml.v3"
)

// A Draft runs whole beside main's previews: each of its leases' dev servers
// gets its own values with every one that points at a part the branch's group
// leases rewritten by the one wiring function (wiring.Names.Wire) with the
// Draft's table (docs/spec-mate.md §2.8e Wiring; docs/spec-workflows.md §8
// DP-22, DP-31). A dev server is the supervisor's child, so the wired values
// reach it as the supervisor's env overlay (`zcp-devsup ctl env`), with the
// variables only the branch sets (DP-46); any other value pointing at no part
// the group leases is left out of it and keeps the container's own value,
// which reaches main's preview.

// PoolPartsFunc answers which part each dev pool serves and the setup it
// deploys, by pool hostname, for every pool zcp's pairs record. The Draft's
// table keys its rows by part; nil answers none.
type PoolPartsFunc func() map[string]PoolServes

// PoolServes is what a dev pool serves: its part, by the hostname of the
// part's main's preview, the zerops.yaml setup the pool deploys — its
// pair's PrimarySetupName, the pool's hostname where none is recorded, as a
// build reads a pool's values — and the setup the part's stage deploys.
type PoolServes struct{ Part, Setup, StageSetup string }

// parts is each pool's part; none for a nil f.
func (f PoolPartsFunc) parts() map[string]string {
	if f == nil {
		return nil
	}
	parts := map[string]string{}
	for pool, serves := range f() {
		parts[pool] = serves.Part
	}
	return parts
}

// stageSetup is the setup the stage of pool's part deploys, "" where f records
// none.
func (f PoolPartsFunc) stageSetup(pool string) string {
	if f == nil {
		return ""
	}
	return f()[pool].StageSetup
}

// setup is the setup pool deploys: the pool's hostname where f records none.
func (f PoolPartsFunc) setup(pool string) string {
	if f == nil {
		return pool
	}
	return cmpOr(f()[pool].Setup, pool)
}

// LeaseReach is what a lease's dev servers get through the overlay zcp hands
// their supervisor: each variable wired, with the parts it reaches and where,
// the variables the branch's own zerops.yaml sets, and those of either kind
// that keep the container's own value.
// It never carries a value, which may hold a credential.
type LeaseReach struct {
	// Set is each variable the overlay sets → the parts it reaches and the
	// container hostname or preview URL it reaches each at.
	Set map[string][]PartReach `json:"set,omitempty"`
	// FromBranch are the variables the overlay sets because the checkout's
	// zerops.yaml sets them otherwise than the container has them, sorted.
	FromBranch []string `json:"fromBranch,omitempty"`
	// LeftToContainerEnv are the variables pointing at a part, or set by the
	// branch, that the overlay leaves to the container's own value, sorted.
	LeftToContainerEnv []string `json:"leftToContainerEnv,omitempty"`
	// overlay is what `ctl env` sets: variable → wired value, and the heap
	// (leaseValues.nodeOptions); why says, for
	// each variable left, why; unleased those left because the branch leases no
	// part they point at; branch is the lease's; unread is draftTable's.
	overlay  map[string]string
	why      map[string]string
	unleased map[string]bool
	branch   string
	unread   []string
}

// PartReach is one part a variable reaches, by the hostname of its main's
// preview, and the container hostname or preview URL it reaches it at.
type PartReach struct {
	Part string `json:"part"`
	At   string `json:"at"`
}

// reported says whether any of the lease's values points at a part or is the
// branch's, so its reach belongs in a result.
func (r LeaseReach) reported() bool {
	return len(r.Set)+len(r.FromBranch)+len(r.LeftToContainerEnv) > 0
}

// overlayReads is what computing a lease's overlay reads beyond zcp's
// records: its checkout over ssh, its pool's variables, the project's services,
// the parts each pool serves and zcp's own live env (nil: LiveContainerEnv).
type overlayReads struct {
	ssh       SSHDeployer
	client    platform.Client
	projectID string
	stateDir  string
	poolParts PoolPartsFunc
	env       func(key string) (string, bool, error)
}

// overlayReads is d's.
func (d LeaseDeps) overlayReads() overlayReads {
	return overlayReads{ssh: d.SSH, client: d.Client, projectID: d.ProjectID, stateDir: d.StateDir, poolParts: d.PoolParts, env: d.env}
}

// leaseValues is a lease's own values (DP-22): the build and run lists of
// the setup its pool deploys (PoolServes) in the zerops.yaml its checkout
// holds now, and its pool's own service
// variables, each name once as the container's servers read it — a run value
// beats a service variable of the same name, and either beats a build value.
// A value built on others of the lease's holds what they hold (expandOwnRefs),
// so it moves with them; no other value takes in a secret. A masked, system or ZCP_ variable is none. Those the
// branch alone sets are marked (addBranchValues). A failed read is an error.
func (o overlayReads) leaseValues(ctx context.Context, lease LeaseTargetInfo) (leaseValues, error) {
	var heap NodeHeap
	var options string
	var heapErr error
	var wg sync.WaitGroup
	wg.Go(func() { heap, options, heapErr = o.poolNodeHeap(ctx, lease.Pool) })
	_, body, err := ReadRepoConfigFile(ctx, o.ssh, lease.Alias, LeaseWorkDir)
	wg.Wait()
	if err := cmp.Or(err, heapErr); err != nil {
		return leaseValues{}, err
	}
	setup := o.poolParts.setup(lease.Pool)
	run, build, err := poolSetupLists(body, setup)
	if err != nil {
		return leaseValues{}, err
	}
	rows, secrets, poolOwn := map[string]string{}, map[string]string{}, map[string]bool{}
	if o.client != nil && lease.PoolServiceID != "" {
		vars, err := FetchServiceUserEnvs(ctx, o.client, lease.PoolServiceID)
		if err != nil {
			return leaseValues{}, fmt.Errorf("read the variables of pool %s: %w", lease.Pool, err)
		}
		for _, row := range vars {
			poolOwn[row.Key] = true
			if row.Key == nodeOptions {
				options = row.Content
				if row.Masked {
					options = platform.MaskedEnvValue
				}
			}
			switch {
			case row.IsSystem() || row.Masked || strings.HasPrefix(row.Key, "ZCP_"):
			case row.IsSensitive() || credentialValueKeys[row.Key] || poolCredentialKeys[row.Key]:
				secrets[row.Key] = row.Content
			default:
				rows[row.Key] = row.Content
			}
		}
	}
	own := leaseValues{all: expandedOver(rows, build)}
	maps.Copy(own.all, secrets)
	container := expandedOver(rows, run)
	maps.Copy(own.all, container)
	if set, ok := container[nodeOptions]; ok {
		options = set
	}
	own.nodeOptions = heap.options(options)
	if err := o.addBranchValues(ctx, lease, body, setup, rows, poolOwn, &own); err != nil {
		return leaseValues{}, err
	}
	return own, nil
}

// poolNodeHeap is the heap pool's RAM allows and the project's own NODE_OPTIONS.
func (o overlayReads) poolNodeHeap(ctx context.Context, pool string) (NodeHeap, string, error) {
	heap, err := ServiceNodeHeap(ctx, o.client, o.projectID, pool)
	if err != nil || heap.LimitMB == 0 {
		return heap, "", err
	}
	shared, err := o.client.GetProjectEnv(ctx, o.projectID)
	if err != nil {
		return heap, "", fmt.Errorf("read the project's Shared values: %w", err)
	}
	for _, row := range shared {
		if row.Key == nodeOptions {
			return heap, row.Content, nil
		}
	}
	return heap, "", nil
}

// poolSetupLists is the run and build lists of setup in body, a zerops.yaml;
// none when body is empty or holds no such setup. A body that does not parse
// is an error.
func poolSetupLists(body, setup string) (run, build map[string]string, err error) {
	if strings.TrimSpace(body) == "" {
		return nil, nil, nil
	}
	var probe previewZerops
	if err := yaml.Unmarshal([]byte(body), &probe); err != nil {
		return nil, nil, fmt.Errorf("read the checked-out zerops.yaml: %w", err)
	}
	if !slices.ContainsFunc(probe.Zerops, func(entry map[string]any) bool { return entry["setup"] == setup }) {
		return nil, nil, nil
	}
	return SetupLists(body, setup)
}

// draftFacts is what the Draft's table is built from beside the group's
// records: the part each pool serves, the HTTP ports of each part's stage — those
// main's preview serves and those its setup declares in the branch's checkout,
// since before a part's first merge main's preview is a placeholder that serves
// none — the project's subdomain host its addresses are written with, each member's
// checked-out declaration by alias (absent: unread) and its preview URL.
type draftFacts struct {
	parts         map[string]string
	stagePorts    map[string][]int
	subdomainHost string
	declarations  map[string]*devsup.Declaration
	previewURL    previewURLFunc
}

// draftTable is the Draft's table for one group (docs/spec-mate.md §2.8e
// Wiring): each part a member leases, at the member's container hostname, its
// preview URL on each HTTP port of the part's stage and the port its Preview
// server answers each on; every other part as itself, so a reference to its
// address resolves in the copy. why names, for a leased part with no address,
// why zcp could not build it.
type draftTable struct {
	names  wiring.Names
	place  wiring.Place
	leased map[string]bool
	why    map[string]string
	// unread says which reads the table lacks because they failed, one each.
	unread []string
}

// draftTableOf builds the Draft's table of group from f.
func draftTableOf(group []LeaseTargetInfo, f draftFacts) draftTable {
	t := draftTable{
		names:  wiring.Names{SubdomainHost: f.subdomainHost},
		place:  wiring.Place{Rows: map[string]wiring.Row{}, Resolve: true},
		leased: map[string]bool{},
		why:    map[string]string{},
	}
	for _, part := range f.parts {
		if !slices.Contains(t.names.Parts, part) {
			t.names.Parts = append(t.names.Parts, part)
			t.place.Rows[part] = wiring.Row{Host: part}
		}
	}
	slices.Sort(t.names.Parts)
	for _, m := range group {
		part, ok := f.parts[m.Pool]
		if !ok {
			continue
		}
		row := wiring.Row{Host: m.ContainerHostname, Addresses: map[int]string{}, Ports: map[int]int{}}
		decl := f.declarations[m.Alias]
		url, why := memberPreviewURL(m, decl, f.previewURL)
		for _, port := range f.stagePorts[part] {
			if url != "" {
				row.Addresses[port] = url
			}
			if decl != nil {
				if preview, ok := decl.PreviewForPool(m.Pool); ok && preview.Port != 0 {
					row.Ports[port] = preview.Port
				}
			}
		}
		if url == "" {
			t.why[part] = why
		}
		t.place.Rows[part], t.leased[part] = row, true
	}
	return t
}

// memberPreviewURL is the preview URL of the lease m — previewPortBase of its
// own checkout's declaration + its container's stable number, at its pool's
// subdomain — or why zcp cannot build it.
func memberPreviewURL(m LeaseTargetInfo, decl *devsup.Declaration, previewURL previewURLFunc) (string, string) {
	switch {
	case decl == nil:
		return "", fmt.Sprintf("zcp could not read the declaration of %s's checkout, which names its preview port base", m.Alias)
	case decl.PreviewPortBase == 0:
		return "", fmt.Sprintf("the declaration of %s's checkout names no previewPortBase, so it has no preview port", m.Alias)
	case m.StableNumber == 0:
		return "", fmt.Sprintf("zcp's record of %s was written before it kept its container's stable number, which the preview port follows; a lease acquired from now on carries it", m.Alias)
	}
	port := decl.PreviewPortBase + m.StableNumber
	if previewURL != nil {
		if url := previewURL(m.Pool, port); url != "" {
			return url, ""
		}
	}
	return "", fmt.Sprintf("pool %s serves no HTTP address on %s's preview port %d (a port of the pool's run.ports with httpSupport)", m.Pool, m.Alias, port)
}

// subdomainHostRef is the project's subdomain host as a value references it.
const subdomainHostRef = "zeropsSubdomainHost"

// reach is values as lease's dev servers get them by t: each value pointing at
// a part the group leases, wired (wiring.Names.Wire), with every reference
// left in it resolved as the container would; a value pointing only at parts
// the group does not lease, at one whose address zcp cannot build, or holding
// a reference only the platform resolves keeps the container's own value. A
// value the branch sets is set whatever it points at — a part the group does
// not lease as main's preview — with its references resolved.
func (t draftTable) reach(values leaseValues, branch string) LeaseReach {
	r := LeaseReach{Set: map[string][]PartReach{}, overlay: map[string]string{}, why: map[string]string{}, unleased: map[string]bool{}, branch: branch}
	prefix, _, _ := strings.Cut(t.names.SubdomainHost, ".")
	for _, name := range slices.Sorted(maps.Keys(values.all)) {
		if devsup.OverlayNameError(name) != nil {
			continue
		}
		value, ofBranch := values.all[name], values.branch[name]
		parts := t.names.PointsAt(value)
		if len(parts) == 0 && !ofBranch {
			continue
		}
		var leased []string
		for _, part := range parts {
			if t.leased[part] {
				leased = append(leased, part)
			}
		}
		wired := t.names.Wire(value, t.place)
		if prefix != "" {
			wired = strings.ReplaceAll(wired, "${"+subdomainHostRef+"}", prefix)
		}
		var why string
		switch still := slices.DeleteFunc(t.names.PointsAt(wired), func(part string) bool { return !t.leased[part] }); {
		case len(leased) == 0 && !ofBranch:
			r.unleased[name] = true
			why = fmt.Sprintf("branch %s holds no lease of %s", branch, strings.Join(parts, ", "))
		case len(still) > 0:
			why = cmpOr(t.why[still[0]], t.unmoved(still[0]))
		case ofBranch:
			wired, why = values.resolve(wired)
		case len(topology.FindEnvRefs(wired)) > 0:
			why = fmt.Sprintf("it also reads %s, which only the platform resolves", topology.FindEnvRefs(wired)[0].Raw)
		}
		if why != "" {
			r.LeftToContainerEnv = append(r.LeftToContainerEnv, name)
			r.why[name] = why
			continue
		}
		r.overlay[name] = wired
		if ofBranch {
			r.FromBranch = append(r.FromBranch, name)
		}
		for _, part := range leased {
			row := t.place.Rows[part]
			for _, at := range append([]string{row.Host}, slices.Sorted(maps.Values(row.Addresses))...) {
				if strings.Contains(wired, at) && !slices.Contains(r.Set[name], PartReach{Part: part, At: at}) {
					r.Set[name] = append(r.Set[name], PartReach{Part: part, At: at})
				}
			}
		}
	}
	if values.nodeOptions != "" {
		r.overlay[nodeOptions] = values.nodeOptions
	}
	return r
}

// unmoved says why a value still points at part, which the group leases with an
// address: what the value names is no HTTP port of the part.
func (t draftTable) unmoved(part string) string {
	ports := slices.Sorted(maps.Keys(t.place.Rows[part].Addresses))
	if len(ports) == 0 {
		return fmt.Sprintf("%s has no HTTP port: its setup in zerops.yaml declares none in run.ports with httpSupport: true", part)
	}
	return fmt.Sprintf("%s answers on port %d, and the value names another: write %s, or http://%s:%d for a call from a server",
		part, ports[0], PublicAddressValue(part, ports[0], "<domain>"), part, ports[0])
}

// PublicAddressValue is the public address of part on port as a value every
// project resolves to its own; port 80 has no suffix.
func PublicAddressValue(part string, port int, domain string) string {
	suffix := ""
	if port != 80 {
		suffix = fmt.Sprintf("-%d", port)
	}
	return fmt.Sprintf("https://%s-${%s}%s.%s", part, subdomainHostRef, suffix, domain)
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// readDraftTable builds the Draft's table of group, reading what zcp's records
// do not hold: the parts each pool serves, the project's services (each
// part's stage HTTP ports) and subdomain host, each member's preview URL, the
// stage setup's HTTP ports in each member's checkout and the declaration of
// each not in known (by alias), all members at once. Reads that fail leave what they would give out, named in
// the table's unread.
func (o overlayReads) readDraftTable(ctx context.Context, group []LeaseTargetInfo, known map[string]*devsup.Declaration) draftTable {
	f := draftFacts{stagePorts: map[string][]int{}, declarations: map[string]*devsup.Declaration{}}
	f.parts = o.poolParts.parts()
	if len(f.parts) == 0 {
		return draftTableOf(group, f)
	}
	var failed []string
	types := map[string]string{} // each service's type
	if o.client != nil {
		if services, err := o.client.ListServicesDirect(ctx, o.projectID); err == nil {
			for _, svc := range services {
				types[svc.Name] = svc.ServiceStackTypeInfo.ServiceStackTypeVersionName
				for _, port := range svc.Ports {
					if IsHTTPPort(port) {
						f.stagePorts[svc.Name] = append(f.stagePorts[svc.Name], port.Port)
					}
				}
			}
		} else {
			failed = append(failed, "the project's services")
		}
		if project, err := o.client.GetProject(ctx, o.projectID); err == nil && project != nil {
			f.subdomainHost = project.SubdomainHost
		} else {
			failed = append(failed, "the project")
		}
		f.previewURL = leasePreviewURLs(ctx, o.client, o.projectID)
	}
	var members []LeaseTargetInfo
	for _, m := range group {
		if decl, ok := known[m.Alias]; ok {
			f.declarations[m.Alias] = decl
		}
		if _, leased := f.parts[m.Pool]; leased && o.ssh != nil {
			members = append(members, m)
		}
	}
	type memberRead struct {
		declaration *devsup.Declaration
		ports       []int
		failed      []string
	}
	reads, idx := make([]memberRead, len(members)), make([]int, len(members))
	for i := range idx {
		idx[i] = i
	}
	runMembers(idx, func(i int) {
		m, r := members[i], &reads[i]
		if _, ok := known[m.Alias]; !ok {
			checkout, note := readLeaseCheckout(ctx, o.ssh, m.Alias, "")
			r.declaration = checkout.declaration
			if note != "" {
				r.failed = append(r.failed, devsup.DeclarationPath+" in "+m.Alias)
			}
		}
		setup := o.poolParts.stageSetup(m.Pool)
		if setup == "" {
			return
		}
		readCtx, cancel := context.WithTimeout(ctx, containerIdentityTimeout)
		defer cancel()
		_, body, err := ReadRepoConfigFile(readCtx, o.ssh, m.Alias, LeaseWorkDir)
		if err != nil {
			r.failed = append(r.failed, "zerops.yaml in "+m.Alias)
			return
		}
		r.ports = SetupHTTPPorts(body, setup, types[f.parts[m.Pool]])
	})
	for i, m := range members {
		if reads[i].declaration != nil {
			f.declarations[m.Alias] = reads[i].declaration
		}
		part := f.parts[m.Pool]
		for _, port := range reads[i].ports {
			if !slices.Contains(f.stagePorts[part], port) {
				f.stagePorts[part] = append(f.stagePorts[part], port)
			}
		}
		failed = append(failed, reads[i].failed...)
	}
	t := draftTableOf(group, f)
	t.unread = failed
	return t
}

// containerHostnameIn finds a pool container's hostname in a value.
var containerHostnameIn = regexp.MustCompile(`node-id-[0-9]+\.runtime\.[a-z0-9]+\.zerops`)

// previewURLIn finds the first label of each https address in a value, which
// for a lease's preview URL starts `<pool>-`.
var previewURLIn = regexp.MustCompile(`https://([a-z0-9]+)-`)
