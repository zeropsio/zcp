package platform

import (
	"time"

	"github.com/zeropsio/zerops-go/types/enum"
)

// DefaultAPITimeout is the global timeout for each API call.
const DefaultAPITimeout = 30 * time.Second

// ImportTimeout bounds a service import's request instead of
// DefaultAPITimeout: Zerops answers an import only once it has written the
// stacks, and that answer carries the processes zcp then polls; an import of
// a few services has gone unanswered past 30 s.
const ImportTimeout = 2 * time.Minute

// UserInfo contains user details from auth/info endpoint.
//
// Memberships is the token's clientUserList in the platform's own order:
// every org (client) it belongs to. No entry is "the" org — a token can
// belong to several, and the org a project-scoped call targets is the one
// owning that project (Project.ClientID), never Memberships[0].
// UserID is the top-level response id — for an integration token this IS
// the token's own id (F1: integration tokens are user-shaped), used as
// {tokenId} in delegation paths.
type UserInfo struct {
	Memberships []ClientMembership `json:"memberships,omitempty"`
	UserID      string             `json:"userId,omitempty"`
	FullName    string             `json:"fullName"`
	Email       string             `json:"email"`
}

// ClientMembership is one entry of the token's clientUserList: an org
// (client) id plus the clientUserId — the user↔org link that
// project.userRoles[].id names when a role is granted on a project of
// that org.
type ClientMembership struct {
	ClientID     string `json:"clientId"`
	ClientUserID string `json:"clientUserId"`
}

// Project represents a Zerops project.
type Project struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	// ClientID is the org (client) that owns the project — the org every
	// clientId-filtered call about this project targets.
	ClientID string `json:"clientId,omitempty"`
	// Description is the project's own description; a launch marks the
	// project it creates with it (bundle.LaunchMarker). Read by ListProjects.
	Description   string `json:"description,omitempty"`
	SubdomainHost string `json:"subdomainHost,omitempty"` // e.g. "1df2.prg1.zerops.app"
	// Mode is the project core tier the platform reports: LIGHT | SERIOUS
	// (| LEGACY). The launch read-back verifies the emitted
	// project.corePackage was honored (the platform has silently dropped
	// import-yaml fields before — userRoles).
	Mode string `json:"mode,omitempty"`
	// LocationID is the region code of the primary instance location
	// (e.g. "eu-central") — read-back counterpart of project.location.
	LocationID string `json:"locationId,omitempty"`
	// LocationName is the name the platform gives that location, naming
	// the region in parentheses: "EU Central (prg1)", "US East (ny1)"
	// (live-verified 2026-10-24).
	LocationName string `json:"locationName,omitempty"`
	// Tags is the project's tag list.
	Tags []string `json:"tags,omitempty"`
}

// ServiceStack represents a Zerops service.
type ServiceStack struct {
	ID                   string          `json:"id"`
	Name                 string          `json:"name"` // hostname
	ProjectID            string          `json:"projectId"`
	ServiceStackTypeInfo ServiceTypeInfo `json:"serviceStackTypeInfo"`
	Status               string          `json:"status"`
	Mode                 string          `json:"mode"` // HA, NON_HA (deprecated; the deployment variant in the type is authoritative)
	// Profile is the live scaling tier (autoscalingProfileId) for
	// profile-bearing managed services (PostgreSQL/Valkey) — e.g.
	// "oltp-hobby", "oltp-staging", "staging". Read only from the FULL
	// GetService DTO; the lighter list (EsServiceStack) does not carry it,
	// so a service surfaced only via ListServices has an empty Profile.
	Profile string `json:"autoscalingProfileId,omitempty"`
	// ProfileOverrides are the profile's overridden settings (Valkey's
	// maxmemory-policy, a custom PostgreSQL's config), as the full DTO
	// returns them; nil when none are set.
	ProfileOverrides   map[string]any          `json:"autoscalingProfileOverrides,omitempty"`
	SubdomainAccess    bool                    `json:"subdomainAccess,omitempty"`
	Ports              []Port                  `json:"ports,omitempty"`
	CustomAutoscaling  *CustomAutoscaling      `json:"customAutoscaling,omitempty"`
	CurrentAutoscaling *CustomAutoscaling      `json:"currentAutoscaling,omitempty"`
	Created            string                  `json:"created"`
	LastUpdate         string                  `json:"lastUpdate,omitempty"`
	ActiveAppVersion   *ActiveAppVersionDigest `json:"activeAppVersion,omitempty"`
}

// ActiveAppVersionDigest projects the platform's ActiveAppVersion onto a
// minimal shape ZCP cares about: the version ID (used by setup-name
// cascade step 4 to fetch the source archive via GetAppVersionAppCode)
// and the GithubIntegration.ZeropsYamlSetup field (cascade step 3 — the
// per-latest-deploy setup-block name when the deploy came via the GH
// integration). Empty fields mean the service has no active app version
// OR the version wasn't deployed via integration.
//
// Created, Source and PublicGitSource are populated only through the
// full-DTO mapping path (mapActiveAppVersion, behind ListServicesDirect /
// GetService) for the eval farm's O7 artifact-promotion oracle
// (docs/spec-eval-farm.md §4.4 O7, finding E2): a direct, lag-free read of
// the target's ACTIVE appVersion, replacing a lookup through the
// ES-backed SearchAppVersions index that could report "not yet indexed"
// on a target that was genuinely active. Never serialized into any
// agent/user-facing tool response, state file or envelope — internal/tools,
// internal/ops and internal/workflow project ServiceStack onto narrower
// output types (ServiceInfo, ServiceSnapshot, launchState, …), none of
// which carry ActiveAppVersion at all.
//
// Plan: plans/setup-name-local-canonical-2026-05-27.md §SDK surface.
type ActiveAppVersionDigest struct {
	ID                         string               `json:"id,omitempty"`
	GithubIntegrationSetup     string               `json:"githubIntegrationSetup,omitempty"`
	PublicGitSourceExplicitSet *bool                `json:"publicGitSourceExplicitSetup,omitempty"`
	Created                    string               `json:"created,omitempty"`
	Source                     string               `json:"source,omitempty"`
	PublicGitSource            *AppVersionGitSource `json:"publicGitSource,omitempty"`
	// Built reports that the version carries a build — the other half, with
	// Source, of the startWithoutCode marker. Full-DTO reads only, like Source.
	Built bool `json:"built,omitempty"`
}

// AppVersionSourceNone is the source the platform stamps on the app version a
// `startWithoutCode: true` import leaves ACTIVE: no code was ever deployed.
const AppVersionSourceNone = "NONE"

// IsStartWithoutCode reports the placeholder app version a `startWithoutCode:
// true` import leaves ACTIVE — source NONE and no build. Its container runs,
// but nothing was ever deployed into it (live-verified 2026-09-29: every
// runtime of a Mate added from its group's recipe carried one, sequence 1,
// until its first real deploy made it BACKUP). An id-only digest (the
// Elasticsearch list) names no source and never reads as the placeholder.
func (d *ActiveAppVersionDigest) IsStartWithoutCode() bool {
	return d != nil && d.Source == AppVersionSourceNone && !d.Built
}

// HasDeployedCode reports whether code was ever deployed into the service:
// it has an active app version and that version is not the startWithoutCode
// placeholder. Neither Status (ACTIVE either way) nor the mere presence of an
// app version can tell an empty runtime from a deployed one. The placeholder is
// recognised only on a full-DTO read (ListServicesDirect, GetService); on the
// Elasticsearch list an active version reads as deployed code.
//
// Meaningful for runtimes only — a managed service never has an app version.
func (s *ServiceStack) HasDeployedCode() bool {
	v := s.ActiveAppVersion
	return v != nil && v.ID != "" && !v.IsStartWithoutCode()
}

// ServiceTypeInfo contains service type details.
type ServiceTypeInfo struct {
	ServiceStackTypeID           string `json:"serviceStackTypeId,omitempty"` // opaque ID required by ValidateZeropsYaml
	ServiceStackTypeVersionName  string `json:"serviceStackTypeVersionName"`  // e.g. "nodejs@22"
	ServiceStackTypeCategoryName string `json:"serviceStackTypeCategoryName"` // e.g. "USER", "CORE", "BUILD"
}

// systemCategories are internal service categories hidden from user-facing outputs.
var systemCategories = map[string]bool{
	"CORE":             true,
	"BUILD":            true,
	"INTERNAL":         true,
	"PREPARE_RUNTIME":  true,
	"HTTP_L7_BALANCER": true,
}

// IsSystem returns true if the service belongs to a system/internal category.
func (s *ServiceStack) IsSystem() bool {
	return systemCategories[s.ServiceStackTypeInfo.ServiceStackTypeCategoryName]
}

// IsLive reports whether the service is a live, running process — either
// RUNNING (a started runtime/managed service) or ACTIVE (a deployed runtime
// serving an appVersion). Single owner for the "is this service live right
// now" question; a RUNNING service keeps its boot env until restarted, so
// env changes still need an auto-restart against it.
func (s *ServiceStack) IsLive() bool {
	return s.Status == ServiceStatusRunning || s.Status == ServiceStatusActive
}

// Port represents a service port.
type Port struct {
	Port     int    `json:"port"`
	Protocol string `json:"protocol"`
	Public   bool   `json:"public"`
	// HTTPSupport mirrors the SDK ServicePort.HttpRouting flag — POST-ENABLE L7
	// routing state, NOT zerops.yaml intent. It flips true only after a
	// successful subdomain enable propagates, so it is empty on a freshly
	// deployed (not-yet-enabled) service. Use Scheme to identify an HTTP port
	// reliably; HTTPSupport is a secondary hint only.
	HTTPSupport bool `json:"httpSupport"`
	// Scheme is the port's protocol scheme (http, https, tcp, postgresql, …),
	// mapped from the SDK ServicePort.Scheme enum. Set at deploy time from the
	// port declaration, so it identifies the HTTP-serving port independent of
	// subdomain-enable timing — the reliable signal for HTTP-port selection.
	Scheme string `json:"scheme,omitempty"`
}

// CustomAutoscaling contains scaling configuration.
type CustomAutoscaling struct {
	HorizontalMinCount int32   `json:"horizontalMinCount"`
	HorizontalMaxCount int32   `json:"horizontalMaxCount"`
	CPUMode            string  `json:"cpuMode"` // SHARED, DEDICATED
	StartCPUCoreCount  int32   `json:"startCpuCoreCount"`
	MinCPU             int32   `json:"minCpu"`
	MaxCPU             int32   `json:"maxCpu"`
	MinRAM             float64 `json:"minRam"`
	MaxRAM             float64 `json:"maxRam"`
	MinDisk            float64 `json:"minDisk"`
	MaxDisk            float64 `json:"maxDisk"`
	MinFreeCPUCores    float64 `json:"minFreeCpuCores"`
	MinFreeCPUPercent  float64 `json:"minFreeCpuPercent"`
	MinFreeRAMGB       float64 `json:"minFreeRamGB"` //nolint:tagliatelle // matches Zerops import.yaml naming
	MinFreeRAMPercent  float64 `json:"minFreeRamPercent"`
	SwapEnabled        bool    `json:"swapEnabled"`
}

// AutoscalingParams maps MCP tool params to API request.
type AutoscalingParams struct {
	ServiceMode             string // Current HA/NON_HA mode — must be set to avoid API "mode update forbidden"
	HorizontalMinCount      *int32
	HorizontalMaxCount      *int32
	VerticalCPUMode         *string
	VerticalStartCPU        *int32
	VerticalMinCPU          *int32
	VerticalMaxCPU          *int32
	VerticalMinRAM          *float64
	VerticalMaxRAM          *float64
	VerticalMinDisk         *float64
	VerticalMaxDisk         *float64
	VerticalSwapEnabled     *bool
	VerticalMinFreeRAMGB    *float64
	VerticalMinFreeRAMPct   *float64
	VerticalMinFreeCPUCores *float64
	VerticalMinFreeCPUPct   *float64
}

// Process represents an async operation tracked by Zerops.
type Process struct {
	ID            string            `json:"id"`
	ActionName    string            `json:"actionName"`
	Status        string            `json:"status"` // see ProcessStatus* constants
	ServiceStacks []ServiceStackRef `json:"serviceStacks,omitempty"`
	Created       string            `json:"created"`
	Started       *string           `json:"started,omitempty"`
	Finished      *string           `json:"finished,omitempty"`
	FailReason    *string           `json:"failReason,omitempty"`
	// AppVersion is the embedded build/deploy phase digest of a stack.build
	// process (BUILDING/DEPLOYING/...). Populated from the DIRECT GET /process
	// DTOs (not the ES search); nil for lifecycle processes or when absent.
	// Used by ops.ProjectActivity to label build-vs-deploy without an ES-lagged
	// SearchAppVersions call.
	AppVersion *ProcessAppVersion `json:"appVersion,omitempty"`
}

// ProcessAppVersion is the minimal build/deploy-phase digest embedded in a
// Process (the appVersion the process is driving). Status mirrors the
// appVersion lifecycle (WAITING_TO_BUILD / BUILDING / DEPLOYING / ACTIVE / ...).
type ProcessAppVersion struct {
	// ID and Name are the version the process drives; a commit deploy finds
	// its version in flight by Name (ops.CommitDeploy).
	ID     string `json:"id,omitempty"`
	Name   string `json:"name,omitempty"`
	Status string `json:"status"`
}

// Process / build / service-stack status values returned by the Zerops API.
// These are wire-format strings — keep them in sync with the API rather
// than redefining them per-package.
const (
	ProcessStatusPending = "PENDING"
	ProcessStatusRunning = "RUNNING"
	// ProcessStatusRollbacking / ProcessStatusCanceling are the two in-flight
	// (non-terminal) process states beyond PENDING/RUNNING — a process that is
	// rolling back or being canceled is still running, not done. Mirror the SDK
	// ProcessStatusEnum (rollbacking/canceling). The terminal trio is
	// FINISHED/FAILED/CANCELED.
	ProcessStatusRollbacking = "ROLLBACKING"
	ProcessStatusCanceling   = "CANCELING"
	ProcessStatusFinished    = "FINISHED"
	ProcessStatusFailed      = "FAILED"
	ProcessStatusCanceled    = "CANCELED"

	AppVersionStatusUploading = "UPLOADING"
	// AppVersionStatusCanceled is a cancelled version as the adapter reports it:
	// the API spells it CANCELLED, a process CANCELED, and every read here
	// carries the one spelling.
	AppVersionStatusCanceled        = "CANCELED"
	BuildStatusWaitingToBuild       = "WAITING_TO_BUILD"
	BuildStatusBuilding             = "BUILDING"
	BuildStatusDeploying            = "DEPLOYING"
	BuildStatusBuildFailed          = "BUILD_FAILED"
	BuildStatusDeployFailed         = "DEPLOY_FAILED"
	BuildStatusPreparingRuntimeFail = "PREPARING_RUNTIME_FAILED"
	BuildStatusDeployed             = "DEPLOYED"
	// BuildStatusBackup is the appVersion status the PREVIOUSLY active
	// version flips to once a newer one activates (live-verified
	// 2026-09-14, docs/spec-workflows.md §8 R2 / §12.6 GF-8) — the only
	// status ops.ReactivateAppVersion accepts as a rollback target.
	BuildStatusBackup = "BACKUP"

	ServiceStatusNew           = "NEW"
	ServiceStatusActive        = "ACTIVE"
	ServiceStatusReadyToDeploy = "READY_TO_DEPLOY"
	ServiceStatusRunning       = "RUNNING"
	ServiceStatusFailed        = "FAILED"
	ServiceStatusStopped       = "STOPPED"
	ServiceStatusStarting      = "STARTING"

	// The deletion states, in both spellings a service read returns.
	ServiceStatusDeleting        = "DELETING"
	ServiceStatusServiceDeleting = "SERVICE_DELETING"
	ServiceStatusDeleted         = "DELETED"
	ServiceStatusServiceDeleted  = "SERVICE_DELETED"
)

// ServiceDeleting reports whether a service status says the service is being
// deleted.
func ServiceDeleting(status string) bool {
	return status == ServiceStatusDeleting || status == ServiceStatusServiceDeleting
}

// ServiceDeleted reports whether a service status says the service no longer
// exists.
func ServiceDeleted(status string) bool {
	return status == ServiceStatusDeleted || status == ServiceStatusServiceDeleted
}

// KnownStatusStrings is the single owner of "is this a real platform status
// string". It unions ZCP's curated service/build/process constants — which
// reflect the LIVE platform and include states the SDK enums omit
// (READY_TO_DEPLOY, RUNNING, DEPLOYED) — with the SDK status enums, which add
// transitional states the curated set doesn't enumerate (CREATING, STARTING,
// …). Atom-content lint validates status tokens against this so a phantom like
// NOT_YET_DEPLOYED (which exists in neither) cannot ship in agent-facing prose.
func KnownStatusStrings() map[string]bool {
	set := make(map[string]bool)
	for _, s := range []string{
		ProcessStatusPending, ProcessStatusRunning, ProcessStatusFinished, ProcessStatusFailed, ProcessStatusCanceled,
		BuildStatusBuilding, BuildStatusBuildFailed, BuildStatusDeployFailed, BuildStatusPreparingRuntimeFail, BuildStatusDeployed,
		ServiceStatusNew, ServiceStatusActive, ServiceStatusReadyToDeploy, ServiceStatusRunning, ServiceStatusFailed, ServiceStatusStopped,
	} {
		set[s] = true
	}
	for _, group := range [][]string{
		enum.ServiceStatusEnumAllStrings(),
		enum.AppVersionStatusEnumAllStrings(),
		enum.ProcessStatusEnumAllStrings(),
		enum.ContainerStatusEnumAllStrings(),
	} {
		for _, s := range group {
			set[s] = true
		}
	}
	return set
}

// ServiceStackRef is a lightweight service reference in a process.
// Category is the ref's serviceStackTypeInfo.serviceStackTypeCategory
// ("USER", "BUILD", "CORE", …): a stack.build process gains a second ref for
// its build container (category BUILD) once the build starts.
type ServiceStackRef struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Category string `json:"category,omitempty"`
}

// ProjectEnvType is the server-authoritative enum on project-level
// env entries (SDK EnvTypeEnum). USER values come from user authorship
// (ZCP_API_KEY, JWT_SECRET, ...); SYSTEM values are platform-injected
// (zeropsSubdomainHost, staticCdnUrl, envIsolation, ...).
//
// Closed enum — Phase 2 envclass treats SYSTEM as universal drop and
// classifies USER per LLM. New values would surface as drift via
// TestProjectEnvType_ClosedEnum.
type ProjectEnvType string

const (
	ProjectEnvUser   ProjectEnvType = "USER"
	ProjectEnvSystem ProjectEnvType = "SYSTEM"
)

// ServiceEnvType is the server-authoritative enum on service-stack
// env entries (SDK UserDataTypeEnum). Closed set: USER | SYSTEM
// (spec-zerops-env-lifecycle.md §1, `[LIVE 08-21]`) — the platform's
// 2026-08 model collapsed the wire enum from the legacy five-value
// READ_ONLY|EDITABLE|SECRET|INTERNAL|ENV set, which is RETIRED on the
// wire (the pinned SDK enum still lists it, but the server never
// returns it any more). Phase 2 envclass drops every service env
// regardless of Type (target's own managed services regenerate
// equivalents on import).
type ServiceEnvType string

const (
	// ServiceEnvUser is a user-authored service-scope var — either a
	// caller-set userData record or the read-only mirror of a yaml-baked
	// zerops.yaml run.envVariables key. ServiceEnvSystem is a
	// platform-injected intrinsic (hostname, ZEROPS_*, ...). `[LIVE 08-21]`
	ServiceEnvUser   ServiceEnvType = "USER"
	ServiceEnvSystem ServiceEnvType = "SYSTEM"
)

// ProjectEnvVar is a project-level env entry. Mirrors the SDK's
// ProjectEnv DTO with Type/Sensitive/Editable propagated from server.
// Returned by Client.GetProjectEnv.
type ProjectEnvVar struct {
	ID        string         `json:"id"`
	Key       string         `json:"key"`
	Content   string         `json:"content"`
	Type      ProjectEnvType `json:"type,omitempty"`
	Sensitive bool           `json:"sensitive,omitempty"`
	Editable  bool           `json:"editable,omitempty"`
	// LastUpdate is when the row last changed (the DTO's lastUpdate): a
	// value replaced in place keeps its id, so only this says it was
	// written since. Never serialized.
	LastUpdate time.Time `json:"-"`
}

// MaskedEnvValue is what the platform returns for a sensitive env value the
// reading token may not see — a read-only or project-scoped integration
// token (spec-zerops-env-lifecycle.md §7).
const MaskedEnvValue = "REDACTED"

// ServiceEnvVar is a service-stack env entry. Mirrors the SDK's
// ServiceStackEnv DTO. Note: NO Editable field — the SDK doesn't
// expose Editable on service-stack-env scope (verified live, see
// plans/research/env-types-investigation-2026-05-14.md). Returned
// by Client.GetServiceEnv.
type ServiceEnvVar struct {
	ID        string         `json:"id"`
	Key       string         `json:"key"`
	Content   string         `json:"content"`
	Type      ServiceEnvType `json:"type,omitempty"`
	Sensitive bool           `json:"sensitive,omitempty"`
	// Masked marks a row whose value the platform withheld from the reading
	// token (MaskedEnvValue). ops.FetchServiceEnv sets it and blanks Content,
	// so no consumer uses the placeholder as the secret.
	Masked bool `json:"-"`
	// LastUpdate is when the row last changed (the DTO's lastUpdate), as on
	// ProjectEnvVar. Never serialized.
	LastUpdate time.Time `json:"-"`
}

// EnvAccessor is the minimal read-side interface shared by
// ProjectEnvVar and ServiceEnvVar. Consumers that operate uniformly
// over either scope (envVarsToMaps, findEnvIDByKey, etc.) accept any
// type implementing this interface — keeps helpers single-source while
// preserving the compile-time scope split at API boundaries.
type EnvAccessor interface {
	GetID() string
	GetKey() string
	GetContent() string
	// IsSensitive reports the platform's sensitive flag: a value the person
	// stored write-only. Presentation sites never echo such a value.
	IsSensitive() bool
	// IsSystem reports a var the platform itself injects (type SYSTEM),
	// never one a person or the yaml set.
	IsSystem() bool
	// GetLastUpdate is when the row last changed; zero when the read
	// carried no time.
	GetLastUpdate() time.Time
}

// GetID, GetKey, GetContent, IsSensitive, IsSystem — ProjectEnvVar implements EnvAccessor.
func (p ProjectEnvVar) GetID() string      { return p.ID }
func (p ProjectEnvVar) GetKey() string     { return p.Key }
func (p ProjectEnvVar) GetContent() string { return p.Content }
func (p ProjectEnvVar) IsSensitive() bool  { return p.Sensitive }
func (p ProjectEnvVar) IsSystem() bool     { return p.Type == ProjectEnvSystem }

// GetLastUpdate — ProjectEnvVar implements EnvAccessor.
func (p ProjectEnvVar) GetLastUpdate() time.Time { return p.LastUpdate }

// GetID, GetKey, GetContent, IsSensitive, IsSystem — ServiceEnvVar implements EnvAccessor.
func (s ServiceEnvVar) GetID() string      { return s.ID }
func (s ServiceEnvVar) GetKey() string     { return s.Key }
func (s ServiceEnvVar) GetContent() string { return s.Content }
func (s ServiceEnvVar) IsSensitive() bool  { return s.Sensitive }
func (s ServiceEnvVar) IsSystem() bool     { return s.Type == ServiceEnvSystem }

// GetLastUpdate — ServiceEnvVar implements EnvAccessor.
func (s ServiceEnvVar) GetLastUpdate() time.Time { return s.LastUpdate }

// ImportResult represents the result of an import operation.
type ImportResult struct {
	ProjectID     string                 `json:"projectId"`
	ProjectName   string                 `json:"projectName"`
	ServiceStacks []ImportedServiceStack `json:"serviceStacks"`
}

// ImportedServiceStack represents one imported service.
type ImportedServiceStack struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Processes []Process `json:"processes,omitempty"`
	Error     *APIError `json:"error,omitempty"`
}

// APIError represents an error from the Zerops API.
//
// Meta mirrors the server's `error.meta[]` array — same shape as the
// top-level APIMeta plumbed through PlatformError — so per-service failures
// on the import endpoint also carry field-level detail to the LLM instead
// of collapsing to "Invalid parameter provided." See APIMetaItem in errors.go.
type APIError struct {
	Code    string        `json:"code"`
	Message string        `json:"message"`
	Meta    []APIMetaItem `json:"meta,omitempty"`
}

func (e *APIError) Error() string {
	return e.Message
}

// LogAccess carries the signed log-backend URL. Auth rides inside the URL
// itself (the backend ignores an Authorization header), so no separate token
// is kept.
type LogAccess struct {
	URL string `json:"url"`
}

// LogFetchParams contains parameters for fetching logs from the backend.
//
// Server-side filters (honoured by the Zerops log backend):
//   - ServiceID   → serviceStackId
//   - Severity    → minimumSeverity (syslog 0..7)
//   - Facility    → facility (16 = application, 17 = webserver)
//   - Tags        → tags= (CSV; exact match per element)
//   - ContainerID → containerId
//   - From        → from (RFC 3339; the backend honours `from` and ignores
//     `since`, live-verified 2026-12-09)
//   - Limit       → limit (clamped to [1, 1000] by the fetcher)
//
// Client-side filters (backend silently ignores these query names;
// logfetcher applies them post-fetch):
//   - Since  — parsed time.Time comparison (never lex)
//   - Search — case-sensitive substring match on Message
type LogFetchParams struct {
	ServiceID   string
	Severity    string // "" | "emergency" | "alert" | "critical" | "error" | "warning" | "notice" | "info" | "debug" | "all"
	Facility    string // "" | "application" | "webserver"
	Tags        []string
	ContainerID string
	From        time.Time
	Since       time.Time
	Limit       int
	Search      string
}

// LogEntry represents a single log entry.
//
// Tag and Facility are populated from the syslog envelope so consumers can
// scope filters at those dimensions without re-querying the backend. Tag in
// particular is the primary build-identity dimension: the Zerops builder emits
// entries with Tag = "zbuilder@<appVersionId>". FetchBuildWarnings relies on
// this to scope results to a single build.
type LogEntry struct {
	ID          string `json:"id,omitempty"`
	Timestamp   string `json:"timestamp"`
	Severity    string `json:"severity"`
	Facility    string `json:"facility,omitempty"` // e.g. "local0" (application), "daemon"
	Tag         string `json:"tag,omitempty"`      // syslog tag, e.g. "zbuilder@abc"
	Message     string `json:"message"`
	Container   string `json:"container,omitempty"`   // container hostname
	ContainerID string `json:"containerId,omitempty"` // container UUID
}

// ProcessEvent represents a process from the search API (activity timeline).
type ProcessEvent struct {
	ID              string            `json:"id"`
	ProjectID       string            `json:"projectId"`
	ServiceStacks   []ServiceStackRef `json:"serviceStacks,omitempty"`
	ActionName      string            `json:"actionName"`
	Status          string            `json:"status"`
	Created         string            `json:"created"`
	Started         *string           `json:"started,omitempty"`
	Finished        *string           `json:"finished,omitempty"`
	FailReason      *string           `json:"failReason,omitempty"`
	CreatedByUser   *UserRef          `json:"createdByUser,omitempty"`
	CreatedBySystem bool              `json:"createdBySystem"`
}

// AppVersionEvent represents a build/deploy event from the search API.
type AppVersionEvent struct {
	ID              string               `json:"id"`
	ProjectID       string               `json:"projectId"`
	ServiceStackID  string               `json:"serviceStackId"`
	Source          string               `json:"source"`
	Status          string               `json:"status"`
	Sequence        int                  `json:"sequence"`
	Build           *BuildInfo           `json:"build,omitempty"`
	PublicGitSource *AppVersionGitSource `json:"publicGitSource,omitempty"`
	Created         string               `json:"created"`
	LastUpdate      string               `json:"lastUpdate"`
	// Name is the version's name as created. The direct list has none.
	Name string `json:"name,omitempty"`
}

// AppVersionGitSource carries the public git repository an AppVersionEvent
// with Source == "GIT" was built from (docs/spec-eval-farm.md §4.4 O7: a
// non-nil PublicGitSource on the target's ACTIVE appVersion fails the
// artifact_promotion/<target>/no_git_source row).
type AppVersionGitSource struct {
	GitURL     string `json:"gitUrl"`
	BranchName string `json:"branchName"`
}

// BuildInfo contains build pipeline timing and target-container metadata.
//
// Timestamps are RFC3339Nano strings (upstream SDK emits with nanoseconds).
// ContainerCreationStart is the authoritative anchor for "this deploy's
// runtime container lifetime starts here" — FetchRuntimeLogs uses it as a
// Since filter so stale logs from prior container generations are excluded.
type BuildInfo struct {
	ServiceStackID            *string `json:"serviceStackId,omitempty"`            // build service-stack (persists across builds)
	ServiceStackName          *string `json:"serviceStackName,omitempty"`          // human-readable build service-stack name
	ServiceStackTypeVersionID *string `json:"serviceStackTypeVersionId,omitempty"` // e.g. "nodejs@22"
	PipelineStart             *string `json:"pipelineStart,omitempty"`
	PipelineFinish            *string `json:"pipelineFinish,omitempty"`
	PipelineFailed            *string `json:"pipelineFailed,omitempty"`
	ContainerCreationStart    *string `json:"containerCreationStart,omitempty"` // runtime container creation moment
	StartDate                 *string `json:"startDate,omitempty"`              // build-artifact upload start
	EndDate                   *string `json:"endDate,omitempty"`                // build-artifact upload end
	CacheSnapshotID           *string `json:"cacheSnapshotId,omitempty"`        // build-cache snapshot reused, if any
}

// UserRef is a lightweight user reference.
type UserRef struct {
	FullName string `json:"fullName"`
	Email    string `json:"email"`
}

// PublicHTTPRouting is one custom-domain routing entry on a project's public
// HTTP routing list (docs/spec-workflows.md §8 O3). The service-stack DTO and
// /service-stack/{id}/export carry no domain field — this is the only read
// that surfaces a service's public domain(s). A routing is "present" the
// moment it exists on the platform, regardless of DNS sync state (IsSynced
// false / a domain's DNSCheckStatus PENDING is a valid, existing routing).
type PublicHTTPRouting struct {
	ID         string
	SSLEnabled bool
	IsSynced   bool
	Domains    []PublicHTTPDomain
	Locations  []PublicHTTPLocation
}

// PublicHTTPDomain is one domain entry on a PublicHTTPRouting.
type PublicHTTPDomain struct {
	Name           string
	DNSCheckStatus string
	SSLStatus      string
}

// PublicHTTPLocation maps a routing path to the service stack that serves
// it.
type PublicHTTPLocation struct {
	Path      string
	Port      int
	ServiceID string
}
