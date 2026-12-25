package ops

import (
	"context"
	"fmt"
	"strings"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// DiscoverResult contains project and service information.
//
// Per-service AdoptionState (8-state enum) classifies each service into
// exactly one bucket: adopted (ZCP-tracked, complete meta), resumable
// (mid-bootstrap, workflow route=resume target), adoptable (live
// runtime without meta, workflow route=adopt candidate), managed-dep
// (db/cache/storage), zcp-self (control-plane), bootstrapping, pool, sandbox. Warnings carries
// directive prose pointing at the correct recovery (route=adopt for
// adoptables, route=resume sessionId=<...> for resumables).
//
// Replaced the prior `ManagedByZCP` bool whose `false` value carried
// 4 different meanings depending on other fields (mixed-semantics
// problem documented in plans/discover-adoption-state-enum-2026-05-27.md).
type DiscoverResult struct {
	Project  ProjectInfo   `json:"project"`
	Services []ServiceInfo `json:"services"`
	Notes    []string      `json:"notes,omitempty"`
	Warnings []string      `json:"warnings,omitempty"`
}

// AdoptionState classifies a service's ZCP-tracking status into one of
// eight mutually-exclusive buckets. Replaces the legacy ManagedByZCP
// bool whose `false` value meant 4 different things depending on
// IsInfrastructure / Type / meta state.
//
// State semantics:
//
//   - AdoptionAdopted — ServiceMeta exists AND IsComplete (BootstrappedAt
//     stamped). Covers BOTH greenfield bootstrap AND brownfield
//     adopt-route — "tracked via complete meta, regardless of how it
//     got there". Agent uses this service directly via develop/deploy.
//
//   - AdoptionResumable — ServiceMeta exists, incomplete, AND
//     BootstrapSession != "". A prior bootstrap session owns the slot
//     but didn't finish. Workflow route=resume target (NOT route=adopt
//     — adopt would reject as already ZCP-owned). Recovery requires
//     the session ID, which lives on the meta.
//
//   - AdoptionAdoptable — Runtime service without complete meta AND
//     without BootstrapSession (orphan meta or no meta at all).
//     Workflow route=adopt candidate. Mirrors
//     workflow.adoptableServices semantics in internal/workflow/route.go.
//
//   - AdoptionManagedDep — IsInfrastructure (postgresql, valkey,
//     meilisearch, object-storage). Lives as API-authoritative
//     dependency; no ServiceMeta concept, never an adopt target.
//
//   - AdoptionZCPSelf — Type == "zcp@1" (control-plane container
//     running THIS process). USER category on platform; without
//     explicit filter it would slip past IsInfrastructure check.
//     Never an adopt target.
//
//   - AdoptionPool / AdoptionSandbox — a Swarm pool (`swarm@1`,
//     `swarm-vm@1`) / a Zerops Box (`ubuntu/zbox@1`). Classified by type
//     string (the platform category reads like a runtime's / a database's),
//     reported with an `adoptionReason`; never an adopt target, never
//     infrastructure (spec-workflows.md §8 PS-1/PS-2).
//
//   - AdoptionBootstrapping — no complete meta, but a LIVE bootstrap
//     session that has reached the provision step is actively creating
//     this service (the window between zerops_import and the
//     provision-step partial-meta write). NOT adoptable (the agent
//     created it) and NOT resumable (the session is alive, not a dead
//     session to reclaim) — the agent should just continue its current
//     flow, so NO warning fires. Distinct from AdoptionResumable, whose
//     route=resume / "route=adopt would reject" guidance is for a DEAD
//     session's meta-stamped incomplete bootstrap.
type AdoptionState string

const (
	AdoptionAdopted       AdoptionState = "adopted"
	AdoptionResumable     AdoptionState = "resumable"
	AdoptionAdoptable     AdoptionState = "adoptable"
	AdoptionManagedDep    AdoptionState = "managed-dep"
	AdoptionZCPSelf       AdoptionState = "zcp-self"
	AdoptionBootstrapping AdoptionState = "bootstrapping"
	AdoptionPool          AdoptionState = "pool"
	AdoptionSandbox       AdoptionState = "sandbox"
)

// AdoptionReason returns the one-line reason a service reads as the given
// AdoptionState when the state alone does not tell the agent why it is not
// an adopt target — "" for every other state. Single owner of the prose, so
// the discover surface and any future reader cannot drift.
func AdoptionReason(state AdoptionState) string {
	switch state {
	case AdoptionPool:
		return "a Swarm pool — its orchestrator hands out containers; deploy its image, never adopt it as an app's dev or stage"
	case AdoptionSandbox:
		return "a Zerops Box — hosts sandboxes; not an app runtime"
	case AdoptionAdopted, AdoptionResumable, AdoptionAdoptable, AdoptionManagedDep, AdoptionZCPSelf, AdoptionBootstrapping:
		return ""
	}
	return ""
}

// ProjectInfo contains basic project information.
type ProjectInfo struct {
	ID     string           `json:"id"`
	Name   string           `json:"name"`
	Status string           `json:"status"`
	Envs   []map[string]any `json:"envs,omitempty"`
}

// ServiceInfo contains service details for the discover response.
//
// Refs is populated for managed services (topology.IsManagedService)
// when env keys are also fetched. Each entry is a `${hostname_key}`
// reference string the agent can copy verbatim into env wiring (e.g.
// `DATABASE_URL=${db_connectionString}`), keyed off live env names so
// the canonical hostname stays in sync with the running service. The
// hostname half uses underscore-canonical form to match the platform's
// env interpolator (`my-db` → `my_db`); runtime services omit the
// field — they don't expose envs through the `${...}` interpolator.
type ServiceInfo struct {
	Hostname  string                 `json:"hostname"`
	ServiceID string                 `json:"serviceId"`
	Type      string                 `json:"type"`
	Status    platform.ServiceStatus `json:"status"`
	// Mode is internal-only (json:"-") — NOT serialized to the agent. The
	// deployment variant in Type (`postgresql:single@18`) is the authoritative
	// HA indicator post-migration; a sibling `mode: NON_HA` is redundant and
	// nudged agents to author the deprecated legacy `mode:` form. Populated for
	// internal consumers only (export/launch bundle composition, prod
	// autoscaling). See buildSummaryServiceInfo.
	Mode             string        `json:"-"`
	AdoptionState    AdoptionState `json:"adoptionState"`
	AdoptionReason   string        `json:"adoptionReason,omitempty"`
	IsInfrastructure bool          `json:"isInfrastructure"`
	// Deployed answers, for a runtime, whether code was ever deployed into
	// it (platform.ServiceStack.HasDeployedCode): false for a runtime that
	// holds only the placeholder a startWithoutCode import leaves — ACTIVE,
	// with a running container and nothing in it — or no app version at all.
	// Nil for managed services, the control plane, a Swarm pool and a Zerops
	// Box, which never take an app's code.
	Deployed         *bool  `json:"deployed,omitempty"`
	MountPath        string `json:"mountPath,omitempty"`
	SubdomainEnabled bool   `json:"subdomainEnabled,omitempty"`
	SubdomainURL     string `json:"subdomainUrl,omitempty"`
	// Retain the selected port from the typed service snapshot for cockpit links.
	// Summary responses omit Ports; resolving later must not refetch the service.
	subdomainPort int
	// PublicAccess is the PA-5 structured summary (docs/spec-workflows.md
	// §8 O3): {intent, subdomain, url, domains[]}, populated for every
	// HTTP-class runtime (dynamic/implicit/static — never managed deps,
	// workers, or system services) via ObservePublicAccessAll. Intent here
	// is derived from observed state alone (topology.DeriveAdoptedIntent) —
	// ops has no ServiceMeta access (layering: ops must not import
	// workflow); the tools-layer discover wrapper overlays the persisted
	// intent when a meta index is available (enrichWithMetaStatus).
	PublicAccess *PublicAccessSummary `json:"publicAccess,omitempty"`
	Created      string               `json:"created,omitempty"`
	Containers   map[string]any       `json:"containers,omitempty"`
	Resources    map[string]any       `json:"resources,omitempty"`
	Ports        []map[string]any     `json:"ports,omitempty"`
	Envs         []map[string]any     `json:"envs,omitempty"`
	Refs         []string             `json:"refs,omitempty"`
	// Activity holds the FULL set of live build/deploy/lifecycle processes running
	// on this service right now — set by the discover tool's enrichWithMetaStatus
	// step, never by the ops layer (so zerops_env action="get", which calls
	// ops.Discover directly, structurally excludes it). Absent when the service is
	// idle ("surface once, don't dump"); a service carrying activity is NOT idle:
	// wait for it to clear (zerops_process action="wait" service=<host>) before
	// adopting/deploying onto it. A list because a service can run several ops at
	// once (a buildFromGit import enqueues build AND subdomain-enable together).
	Activity []LiveOp `json:"activity,omitempty"`
}

// Discover fetches project and service information.
// When includeEnvs is true, env var keys and annotations are returned.
// When includeEnvValues is also true, actual env var values are included (for troubleshooting).
// When includeProjectEnvs is true AND hostname filter is set, project-level
// envs are attached alongside the service envs — the unscoped path always
// attaches them. Default false at this layer is a caller-safety choice:
// zerops_env action="get" delegates here scoped to one service and must
// not return raw project env values implicitly. Only zerops_discover sets
// it true; see Phase 1 of plans/archive/env-discover-three-changes-2026-05-20.md.
func Discover(
	ctx context.Context,
	client platform.Client,
	projectID string,
	hostname string,
	includeEnvs bool,
	includeEnvValues bool,
	includeProjectEnvs bool,
) (*DiscoverResult, error) {
	proj, err := client.GetProject(ctx, projectID)
	if err != nil {
		return nil, err
	}

	// DIRECT (non-ES) read: the ES service-stack search trails the DB after an
	// import (load-dependent), so a just-imported buildFromGit service would be
	// invisible to discover for seconds. The direct GET reflects authoritative
	// state immediately (live-verified). System/BUILD-category rows the direct
	// list also returns are filtered downstream by IsSystem (enrichWithMetaStatus).
	services, err := client.ListServicesDirect(ctx, projectID)
	if err != nil {
		return nil, err
	}

	result := &DiscoverResult{
		Project: ProjectInfo{
			ID:     proj.ID,
			Name:   proj.Name,
			Status: proj.Status,
		},
	}

	if hostname != "" {
		// Scoped Discover hides system services regardless of whether
		// the hostname matched one (system service IS lookup) or
		// missed entirely (any not-found path). Both cases must yield
		// the same ErrServiceNotFound + user-visible "Available
		// services:" suggestion so agents see a consistent view.
		//
		// Implementation: scan user-visible slice once; lookup misses
		// or system-category hits both fall to the same ErrServiceNotFound
		// branch. This avoids leaking system hostnames via the suggestion
		// list (a maintainer's live verification 2026-05-27 caught the leak
		// when `Discover service="<nonexistent>"` returned a list
		// containing buildappdev*, core, etc.).
		visible := filterUserVisible(services)
		svc := findServiceByHostname(visible, hostname)
		if svc == nil {
			return nil, platform.NewPlatformError(
				platform.ErrServiceNotFound,
				fmt.Sprintf("Service '%s' not found", hostname),
				"Available services: "+ListHostnames(visible),
			)
		}
		// Fetch full detail (includes CurrentAutoscaling with active config).
		detail, getErr := client.GetService(ctx, svc.ID)
		if getErr != nil {
			return nil, getErr
		}
		info := buildDetailedServiceInfo(detail)
		var rawEnvs []platform.ServiceEnvVar
		if includeEnvs {
			rawEnvs = attachEnvs(ctx, client, &info, *detail, result, includeEnvValues)
		}
		if detail.SubdomainAccess {
			info.SubdomainURL = ExtractSubdomainURL(ctx, client, detail, rawEnvs)
		}
		if isHTTPClassService(detail) {
			if obs, obsErr := ObservePublicAccess(ctx, client, projectID, detail); obsErr == nil {
				info.PublicAccess = publicAccessSummaryFromObservation(obs)
			} else {
				result.Warnings = append(result.Warnings,
					fmt.Sprintf("public access observation failed for %s: %s", info.Hostname, obsErr.Error()))
			}
		}
		result.Services = []ServiceInfo{info}
		if includeEnvs && includeProjectEnvs {
			attachProjectEnvs(ctx, client, &result.Project, projectID, result, includeEnvValues)
		}
		addEnvRefNotes(result)
		return result, nil
	}

	result.Services = make([]ServiceInfo, 0, len(services))
	var httpSvcs []*platform.ServiceStack
	for i := range services {
		if services[i].IsSystem() {
			continue
		}
		info := buildSummaryServiceInfo(&services[i])
		if includeEnvs {
			attachEnvs(ctx, client, &info, services[i], result, includeEnvValues)
		}
		result.Services = append(result.Services, info)
		if isHTTPClassService(&services[i]) {
			httpSvcs = append(httpSvcs, &services[i])
		}
	}

	// PA-5 (docs/spec-workflows.md §8 O3): one ListPublicHTTPRoutings +
	// one ProjectActivity read for the whole project, not one per HTTP-
	// class runtime — ObservePublicAccessAll batches both.
	if len(httpSvcs) > 0 {
		if obsAll, obsErr := ObservePublicAccessAll(ctx, client, projectID, httpSvcs); obsErr == nil {
			for i := range result.Services {
				if obs, ok := obsAll[result.Services[i].Hostname]; ok {
					result.Services[i].PublicAccess = publicAccessSummaryFromObservation(obs)
				}
			}
		} else {
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("public access observation failed: %s", obsErr.Error()))
		}
	}

	if includeEnvs {
		attachProjectEnvs(ctx, client, &result.Project, projectID, result, includeEnvValues)
	}

	addEnvRefNotes(result)
	return result, nil
}

// isHTTPClassService reports whether svc is an HTTP-class runtime eligible
// for the PA-5 publicAccess field: dynamic/implicit-webserver/static —
// never a managed dependency, worker, or system service (system services
// are already filtered upstream of every call site here).
func isHTTPClassService(svc *platform.ServiceStack) bool {
	typeVersion := svc.ServiceStackTypeInfo.ServiceStackTypeVersionName
	if topology.IsManagedService(typeVersion) || topology.IsPoolOrSandboxType(typeVersion) {
		return false
	}
	rc := classifyRuntime(typeVersion, len(svc.Ports) > 0, nil)
	return rc == RuntimeDynamic || rc == RuntimeImplicit || rc == RuntimeStatic
}

// publicAccessSummaryFromObservation renders a PublicAccessSummary from a
// live PublicAccessObservation with no persisted ServiceMeta available —
// intent is derived from observed state alone (topology.DeriveAdoptedIntent,
// the same rule PA-6 adopt uses for a never-recorded hostname). The tools-
// layer discover wrapper overlays the persisted intent when a meta index is
// available (ops must not import workflow — layering rule).
func publicAccessSummaryFromObservation(obs PublicAccessObservation) *PublicAccessSummary {
	return SummarizePublicAccess("", topology.PublicAccessRecord{Intent: topology.DeriveAdoptedIntent(obs.Observed)}, obs.Observed, obs.URL)
}

func buildSummaryServiceInfo(svc *platform.ServiceStack) ServiceInfo {
	typeVersion := svc.ServiceStackTypeInfo.ServiceStackTypeVersionName
	// Mode (HA/NON_HA) is populated on the struct ONLY for managed types where
	// it is load-bearing for INTERNAL consumers (export/launch bundle
	// composition + prod autoscaling read svc.Mode) — runtime services govern
	// replicas via containers.min/maxContainers (surfacing mode there misled
	// agents into "HA on runtime = N replicas" reasoning), object-storage is
	// always internally replicated. It is NOT serialized to the agent (Mode is
	// json:"-"): the deployment variant in the type (`postgresql:single@18`) is
	// the authoritative HA indicator, so a sibling `mode:` in the response is
	// redundant and nudged agents to author the deprecated legacy form.
	mode := ""
	if topology.ServiceSupportsMode(typeVersion) {
		mode = svc.Mode
	}
	info := ServiceInfo{
		Hostname:         svc.Name,
		ServiceID:        svc.ID,
		Type:             typeVersion,
		Status:           svc.Status,
		Mode:             mode,
		IsInfrastructure: topology.IsManagedService(typeVersion),
		SubdomainEnabled: svc.SubdomainAccess,
	}
	if port, ok := PreferredHTTPPort(svc.Ports); ok {
		info.subdomainPort = port.Port
	}
	if !info.IsInfrastructure && typeVersion != zcpSelfType && !topology.IsPoolOrSandboxType(typeVersion) {
		deployed := svc.HasDeployedCode()
		info.Deployed = &deployed
	}
	return info
}

// zcpSelfType is the service type of the control-plane container running
// zcp itself — a runtime by category, but never a deploy target.
const zcpSelfType = "zcp@1"

func buildDetailedServiceInfo(svc *platform.ServiceStack) ServiceInfo {
	info := buildSummaryServiceInfo(svc)
	info.Created = svc.Created

	// Prefer CurrentAutoscaling (active config) over CustomAutoscaling (user overrides).
	a := svc.CurrentAutoscaling
	if a == nil {
		a = svc.CustomAutoscaling
	}
	if a != nil {
		info.Resources = buildResourcesMap(a)
		info.Containers = buildContainersMap(a)
	}

	if len(svc.Ports) > 0 {
		info.Ports = make([]map[string]any, len(svc.Ports))
		for i, p := range svc.Ports {
			info.Ports[i] = map[string]any{
				"port":        p.Port,
				"protocol":    p.Protocol,
				"public":      p.Public,
				"httpSupport": p.HTTPSupport,
			}
		}
	}

	return info
}

// buildResourcesMap creates a resources map from autoscaling, omitting zero/empty values.
func buildResourcesMap(a *platform.CustomAutoscaling) map[string]any {
	m := make(map[string]any)
	if a.CPUMode != "" {
		m["cpuMode"] = a.CPUMode
	}
	if a.MinCPU != 0 {
		m["minCpu"] = a.MinCPU
	}
	if a.MaxCPU != 0 {
		m["maxCpu"] = a.MaxCPU
	}
	if a.MinRAM != 0 {
		m["minRam"] = a.MinRAM
	}
	if a.MaxRAM != 0 {
		m["maxRam"] = a.MaxRAM
	}
	if a.MinDisk != 0 {
		m["minDisk"] = a.MinDisk
	}
	if a.MaxDisk != 0 {
		m["maxDisk"] = a.MaxDisk
	}
	if a.StartCPUCoreCount != 0 {
		m["startCpuCoreCount"] = a.StartCPUCoreCount
	}
	if a.MinFreeCPUCores != 0 {
		m["minFreeCpuCores"] = a.MinFreeCPUCores
	}
	if a.MinFreeCPUPercent != 0 {
		m["minFreeCpuPercent"] = a.MinFreeCPUPercent
	}
	if a.MinFreeRAMGB != 0 {
		m["minFreeRamGB"] = a.MinFreeRAMGB
	}
	if a.MinFreeRAMPercent != 0 {
		m["minFreeRamPercent"] = a.MinFreeRAMPercent
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

// buildContainersMap creates a containers map from autoscaling, omitting zero values.
func buildContainersMap(a *platform.CustomAutoscaling) map[string]any {
	m := make(map[string]any)
	if a.HorizontalMinCount != 0 {
		m["minContainers"] = a.HorizontalMinCount
	}
	if a.HorizontalMaxCount != 0 {
		m["maxContainers"] = a.HorizontalMaxCount
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

func attachProjectEnvs(ctx context.Context, client platform.Client, info *ProjectInfo, projectID string, result *DiscoverResult, includeValues bool) {
	envs, err := client.GetProjectEnv(ctx, projectID)
	if err != nil {
		result.Warnings = append(result.Warnings,
			fmt.Sprintf("Failed to fetch project env vars: %s", err.Error()))
		return
	}
	// Project-scope envs have no owning managed service — pass "" so only the
	// ZCP-owned credential class can mask (GIT_TOKEN etc.).
	info.Envs = envVarsToMaps(envs, includeValues, "")
}

// attachEnvs fetches service env vars and converts them for JSON output.
// Returns the slim raw envs for internal use (e.g. extractSubdomainURL).
//
// Two layers are surfaced: the slim service-stack /env (own userData +
// intrinsic) and, for a LIVE runtime service, the yaml-baked
// run.envVariables from the active app version (the GUI "from master"
// layer — spec §1/§6). Since 2026-08 a yaml-baked key is ALSO mirrored
// read-only on the slim /env (same Type as a user-set var), so the two
// reads can return the same key — deduped below to exactly one map per
// key, tagged source="zerops.yaml" when it is yaml-baked; a genuine
// user-set / intrinsic key keeps its existing (untagged) shape.
// Lifecycle-gated by AppVersionEnvVars (managed deps + never-deployed
// runtimes yield none). These are the service's OWN vars, never project
// envs, so service-scoped env-get does not broaden its scope.
func attachEnvs(ctx context.Context, client platform.Client, info *ServiceInfo, svc platform.ServiceStack, result *DiscoverResult, includeValues bool) []platform.ServiceEnvVar {
	envs, err := client.GetServiceEnv(ctx, svc.ID)
	if err != nil {
		result.Warnings = append(result.Warnings,
			fmt.Sprintf("Failed to fetch env vars for %s: %s", info.Hostname, err.Error()))
		return nil
	}
	info.Envs = envVarsToMaps(envs, includeValues, info.Type)
	annotateConnectionStringShape(info.Envs, info.Type, info.Hostname)
	if topology.IsManagedService(info.Type) && len(envs) > 0 {
		canonHost := strings.ReplaceAll(info.Hostname, "-", "_")
		info.Refs = make([]string, 0, len(envs))
		for _, env := range envs {
			info.Refs = append(info.Refs, fmt.Sprintf("${%s_%s}", canonHost, env.Key))
		}
	}

	yamlBaked, err := AppVersionEnvVars(ctx, client, svc)
	if err != nil {
		result.Warnings = append(result.Warnings,
			fmt.Sprintf("Failed to fetch yaml-baked env vars for %s: %s", info.Hostname, err.Error()))
		return envs
	}
	// Index the slim maps by key so a yaml-baked key already listed (the
	// 2026-08 read-only mirror) gets tagged in place instead of appended a
	// second time — exactly one map per key.
	bySlimKey := make(map[string]map[string]any, len(info.Envs))
	for _, m := range info.Envs {
		if key, ok := m["key"].(string); ok {
			bySlimKey[key] = m
		}
	}
	for _, m := range envVarsToMaps(yamlBaked, includeValues, info.Type) {
		key, _ := m["key"].(string)
		if existing, dup := bySlimKey[key]; dup {
			existing["source"] = string(EnvLayerYamlBaked)
			continue
		}
		m["source"] = string(EnvLayerYamlBaked)
		info.Envs = append(info.Envs, m)
	}
	return envs
}

// BuildSubdomainURL constructs a full subdomain URL for a service port.
// Pattern: https://{hostname}-{prefix}-{port}.{rest} (port 80 omits the port suffix).
// Returns "" if subdomainHost has no domain suffix (bare prefix like "a001").
func BuildSubdomainURL(hostname, subdomainHost string, port int) string {
	prefix, rest, found := strings.Cut(subdomainHost, ".")
	if !found || rest == "" {
		return ""
	}
	if port == 80 {
		return fmt.Sprintf("https://%s-%s.%s", hostname, prefix, rest)
	}
	return fmt.Sprintf("https://%s-%s-%d.%s", hostname, prefix, port, rest)
}

// FillSubdomainURLs resolves the live subdomain URL for every subdomain-enabled
// service in a discover result, reading each service's zeropsSubdomain env — the
// exact URL the platform provisioned, the same ground truth the single-service
// Discover path uses. It deliberately is NOT part of the lean all-services
// Discover: that path stays env-fetch-free for the agent-facing tool (which
// resolves one service's URL on demand). The Studio cockpit calls this so every
// HTTP service shows a live "Open" link. Cost: one GetServiceEnv per enabled
// service; a not-yet-propagated URL simply stays empty (honest, no fake link).
//
// Reconstructing the URL from the project subdomainHost is unreliable: GetProject
// returns only the bare prefix for some projects (e.g. "8a"), and the region
// domain lives only in the service env — so reading the env is the correct owner.
func FillSubdomainURLs(ctx context.Context, client platform.Client, result *DiscoverResult) {
	if result == nil {
		return
	}
	for i := range result.Services {
		s := &result.Services[i]
		if !s.SubdomainEnabled || s.SubdomainURL != "" || s.ServiceID == "" {
			continue
		}
		s.SubdomainURL = ExtractSubdomainURL(ctx, client, &platform.ServiceStack{
			ID: s.ServiceID, Name: s.Hostname, Ports: []platform.Port{{Port: s.subdomainPort}},
		}, nil)
	}
}

// ExtractSubdomainURL resolves the preferred HTTP port to one URL from the
// platform's zeropsSubdomain list. Cached envs avoid a fetch when the key is
// present; a missing key is refetched to preserve asynchronous propagation.
func ExtractSubdomainURL(ctx context.Context, client platform.Client, svc *platform.ServiceStack, rawEnvs []platform.ServiceEnvVar) string {
	port, _ := PreferredHTTPPort(svc.Ports)
	address, _ := subdomainURLForPort(ctx, client, "", svc, port.Port, rawEnvs)
	return address
}

// addEnvRefNotes appends an explanatory note if any service env contains
// cross-service references, for each SQL service the database name its
// connectionString leaves out (DI-SQL-DBNAME), and for a service whose
// subdomain is off and that has no domain, that its zeropsSubdomain value is no address
// (DI-NO-ADDRESS).
func addEnvRefNotes(result *DiscoverResult) {
	refs := false
	var sql []string
	for _, svc := range result.Services {
		for _, env := range svc.Envs {
			if env["key"] == "zeropsSubdomain" && env["value"] != nil && !svc.SubdomainEnabled && (svc.PublicAccess == nil || len(svc.PublicAccess.Domains) == 0) {
				result.Notes = append(result.Notes, fmt.Sprintf(
					"The Zerops subdomain of %[1]s is off, so its `zeropsSubdomain` value is none to give a person; a Stage's opens with its first deploy. Once it is on, `subdomainUrl` here is its address, with the port.", svc.Hostname))
			}
			refs = refs || env["isReference"] == true
			if env["key"] == envKeyConnectionString && isSQLServiceType(svc.Type) {
				sql = append(sql, svc.Hostname)
			}
		}
	}
	if refs {
		result.Notes = append(result.Notes,
			"Values showing ${...} are cross-service references — resolved inside the running container, not in the API. Do not restart to resolve them.")
	}
	for _, host := range sql {
		result.Notes = append(result.Notes, fmt.Sprintf(
			"`${%[1]s_connectionString}` names no database: a client that needs one (Django, Prisma, SQLAlchemy, Sequelize, ...) reads `${%[1]s_connectionString}/${%[1]s_dbName}`.", host))
	}
}

// envKeyConnectionString is the generated variable holding a managed
// service's connection URL.
const envKeyConnectionString = "connectionString"

// isSQLServiceType reports whether typeVersion is a PostgreSQL, MariaDB or
// MySQL service, whose generated connectionString omits the database name.
func isSQLServiceType(typeVersion string) bool {
	for _, family := range []string{"postgresql", "mariadb", "mysql"} {
		if strings.HasPrefix(typeVersion, family) {
			return true
		}
	}
	return false
}
