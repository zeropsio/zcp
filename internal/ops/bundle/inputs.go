package bundle

// ProjectEnvVar is the bundle's view of a project-level env entry
// awaiting classification. Distinct from platform.ProjectEnvVar
// (which carries the SDK shape) — this struct is the composer's input
// contract. The classification map keyed by Key drives composition.
//
// Phase 2 will migrate composer to consume platform.ProjectEnvVar
// directly once the envclass layer mediates.
type ProjectEnvVar struct {
	Key   string
	Value string
	// Sensitive is the platform's sensitive flag. The group recipe reads it
	// as one signal among several (recipeSecret); export and launch classify
	// every variable, and a sensitive one never carries its value into the
	// bundle whatever its bucket (composeProjectVault).
	Sensitive bool
	// Generated reports a value zcp drew at random for the app
	// (ops.GeneratedEnv): any random value serves it, whatever its name, so
	// the group recipe writes it generated. Only the group recipe reads it.
	Generated bool
}

// ManagedServiceEntry describes a managed dep to re-import alongside
// the runtime so connection refs (${db_*}, ${redis_*}, ...) and Local Storage
// run.volume.hostname mounts resolve in the destination project. Hostname + Type + Mode mirror Discover
// output; envs and a vault are intentionally absent — the platform
// regenerates managed credentials on import.
//
// QuotaGBytes carries the source object-storage quota (GB, 1-100
// range) for service types where ServiceTypeRules.
// RequiresObjectStorageSize=true. Zero defaults to 1 at compose time
// (platform import minimum); upstream caller may probe the source
// service's quotaGBytes env to plumb a higher value through. Closes
// F21 (object-storage entries missed the required objectStorageSize
// field, causing projectImportMissingParameter rejection).
type ManagedServiceEntry struct {
	Hostname string
	Type     string
	Mode     string // "HA" / "NON_HA" / "" — legacy; the variant in Type is authoritative
	// Profile is the live scaling tier (autoscalingProfileId) of a
	// profile-bearing source (PostgreSQL/Valkey) — export carries it
	// verbatim (identity snapshot, R7); empty for non-profile types and
	// when the source profile could not be read. Launch ignores it and
	// applies the production-default tier instead.
	Profile string
	// ProfileOverrides are the profile's overridden settings as the source
	// runs them (Valkey's maxmemory-policy); written wherever the profile a
	// tier writes takes them (profileOverridesFor).
	ProfileOverrides map[string]any
	QuotaGBytes      int // populated for object-storage; 0 → composer defaults to 1
	// ObjectStoragePolicy is an object storage's live access policy (private,
	// public-read, …, custom). Only a policy the platform names is written: a
	// custom one's document can hold a secret, and is never read. Empty emits
	// nothing: the platform's default, private. Only the group recipe reads
	// it today.
	ObjectStoragePolicy string
	// Scaling is the live vertical autoscaling shape. Only the group recipe
	// reads it: its identity tiers carry it as the service runs.
	Scaling *Scaling
}

// Scaling is the live platform-resolved autoscaling shape of a source runtime,
// projected verbatim into the export import.yaml so a re-import reproduces the
// deployed scaling instead of silently reverting to platform defaults (R7). All
// fields are zero-meaningful — a zero is omitted from the emitted YAML. Mapped
// from platform.CustomAutoscaling by the ops layer (bundle stays platform-free).
type Scaling struct {
	MinContainers int
	MaxContainers int
	MinCPU        int
	MaxCPU        int
	MinRAM        float64
	MaxRAM        float64
	MinDisk       float64
	MaxDisk       float64
	// MinFreeRAMGB / MinFreeRAMPercent are the free-memory buffer the service
	// keeps before it scales up — what lets a memory spike land before the
	// autoscaler reacts.
	MinFreeRAMGB      float64
	MinFreeRAMPercent float64
	// CPUMode is the live SHARED/DEDICATED setting. Carried so export reproduces
	// it (a DEDICATED service must not silently revert to SHARED on re-import)
	// and launch can warn when its DEDICATED prod policy overrides a SHARED source.
	CPUMode string
}

// BundleInputs feeds export-bundle composition. Mirrors the live state
// upper-layer handlers probe via Discover + SSH + git remote reads. The
// chosen runtime hostname (TargetHostname) determines the packaged half —
// there is no separate export variant value.
type BundleInputs struct {
	// ProjectName is the source project's name — copied verbatim into
	// `project.name` so re-imports describe their lineage.
	ProjectName string
	// TargetHostname is the chosen runtime hostname (dev or stage half).
	TargetHostname string
	// ServiceType is the runtime's platform type tag, e.g. "nodejs@22".
	ServiceType string
	// SubdomainEnabled mirrors Discover's per-service subdomainEnabled.
	// When true, the import.yaml runtime entry carries
	// `enableSubdomainAccess: true` (re-asserted from Discover per the
	// legacy atom's contract).
	SubdomainEnabled bool
	// SetupName names the `setup:` block in the bundled zerops.yaml the
	// runtime should resolve at build time.
	SetupName string
	// ZeropsYAMLBody is the verbatim source zerops.yaml content; the
	// composer reads it to detect cross-service references the agent
	// would otherwise miss.
	ZeropsYAMLBody string
	// RepoURL is the buildFromGit target — live `git remote get-url
	// origin` resolved by the handler. Empty value is rejected.
	RepoURL string
	// ProjectEnvs is the project vault's snapshot. Each
	// entry is bucketed via the classifications map at compose time.
	ProjectEnvs []ProjectEnvVar
	// ServiceEnvs is the runtime's per-service user-set env layer (the
	// slim service /env USER minus the yaml-baked mirror — what
	// `zerops_env set serviceHostname=X` writes). The platform stores
	// these as user data; buildFromGit does NOT rebuild them (they are
	// not in zerops.yaml), so dropping them silently lost the key on
	// re-import (GAP0-1). Emitted as the runtime entry's `vault:`,
	// bucketed via the same classifications map
	// (secret-safe default — an unclassified entry emits REPLACE_ME,
	// never the verbatim value).
	ServiceEnvs []ProjectEnvVar
	// ManagedServices lists managed deps the bundle must re-import.
	ManagedServices []ManagedServiceEntry
	// Scaling is the live autoscaling shape of the target runtime, projected
	// verbatim into the import.yaml (R7). Nil → the composer emits a warning
	// that the re-import will use platform defaults (never a silent drop).
	Scaling *Scaling
}

// LaunchRuntimeInput is the per-runtime payload BuildLaunch consumes
// to emit one `services[]` entry in the production import.yaml. The
// composer loops over LaunchBundleInputs.Runtimes and emits one
// runtimeEntry per LaunchRuntimeInput.
//
// All RepoURL values MUST come from ServiceMeta.RemoteURL of a meta
// whose GitPushState=configured (P-LP-10 invariant — enforced at the
// handler-side gate in internal/tools/launch_source_control_gate.go).
// The composer is a downstream consumer that trusts the gate-validated
// value and never reads live SSH for the URL embedded in the bundle.
type LaunchRuntimeInput struct {

	// ProdHostname is the hostname the production runtime gets in
	// import.yaml. Typically the source dev-half stripped of its mode
	// suffix (`appdev` → `app`, `workerstage` → `worker`); the handler
	// owns derivation and override semantics.
	ProdHostname string
	// ServiceType is the runtime's platform type tag (e.g. "nodejs@22").
	ServiceType string
	// SetupName is the `setup:` block name the runtime resolves at
	// build. Per-runtime so monorepo + multi-runtime projects can
	// reference different setup blocks under the same zerops.yaml,
	// AND separate-repo deployments can each reference their own
	// zerops.yaml's setup. Default "prod" when empty (BuildLaunch
	// applies the default).
	SetupName string
	// SetupProvenance names which cascade source produced SetupName
	// (handler-side resolution: override / recorded-prod / stage-setup /
	// dev-setup-promoted / default-prod). Display + consent metadata
	// ONLY — the composer never reads it; the ready-to-launch preview
	// surfaces it per runtime.
	SetupProvenance string
	// RepoURL is the buildFromGit value. Gate-validated; composer
	// rejects when empty.
	RepoURL string
	// GitCommitSHA — source HEAD at compose time. Per-runtime so
	// multi-runtime projects sharing a repo carry the same SHA while
	// separate-repo projects can carry different SHAs.
	GitCommitSHA string
	// ZeropsYAMLBody — verbatim source zerops.yaml content. Used by
	// the composer to detect cross-service env refs that need
	// preprocessor preamble; per-runtime so separate-repo runtimes
	// each contribute their own yaml.
	ZeropsYAMLBody string
	// ServiceEnvs — this runtime's per-service user-set env layer (the
	// slim service /env USER minus the yaml-baked mirror). Emitted as
	// the runtime entry's `vault:`, bucketed via the bundle
	// classifications map (secret-safe default). See
	// BundleInputs.ServiceEnvs (GAP0-1).
	ServiceEnvs []ProjectEnvVar
	// MinContainers / MaxContainers carry the user's EXPLICIT production
	// container decision (gap plan P2.1 consent). Zero = no consent →
	// the production HA floor of 2 applies as the DEFAULT
	// (reflect-with-floor over the live source scaling). A consented 1
	// is honored verbatim — warn-reported by the readiness rubric,
	// never silently raised.
	MinContainers int
	MaxContainers int
	// Scaling is the live source autoscaling shape (R7). Launch projects it
	// then applies named production transforms (minContainers HA floor, cpuMode
	// DEDICATED), each surfaced as a bundle warning rather than a silent
	// override. Nil → the production policy floor is used without reflection.
	Scaling *Scaling
	// Override emits `override: true` on the runtime's services[] entry so
	// the platform REPLACES an existing service with the same hostname on
	// import (the platform only overwrites when this is set; default false).
	// Set by the existing-project conflict resolver for replace-acked
	// runtimes. Managed services are never overridable, so there is no
	// equivalent field on ManagedServiceEntry.
	Override bool
}

// LaunchBundleInputs feeds composition for the launch variants
// (VariantLaunchNew / VariantLaunchExisting). Carries the per-project
// scope (TargetProjectName, SourceProjectID, ProjectEnvs, ManagedServices,
// KeepNonHA, AdditionalTags, Variant) plus the per-runtime payloads
// in Runtimes — one entry per promoted runtime. The composer loops
// over Runtimes to emit N runtime services in import.yaml; ManagedServices
// is deduplicated by hostname so multiple runtimes sharing infra get one
// entry each.
//
// Variant selects launch shape — the zero value is VariantLaunchNew
// (BuildLaunch treats an unset Variant as launch-new). Set explicitly to
// VariantLaunchExisting for the existing-project mutation path which calls
// PostProjectServiceStackImport (rejects yaml carrying a project: block).
type LaunchBundleInputs struct {
	// SourceProjectID — recorded on the bundle for audit.
	SourceProjectID string
	// TargetProjectName — what the new prod project will be named.
	TargetProjectName string
	// Runtimes — per-runtime payloads (one services[] entry each).
	// Composer requires at least one. Per-runtime checks (RepoURL,
	// ServiceType, ZeropsYAMLBody, setup-block presence) live on the
	// individual LaunchRuntimeInput; bundle-level field validation
	// rejects empty Runtimes.
	Runtimes []LaunchRuntimeInput
	// ProjectEnvs — source project-level env snapshot for classification.
	ProjectEnvs []ProjectEnvVar
	// ManagedServices — managed dep entries in source. Bundle promotes each
	// HA-capable type unless its Hostname is in KeepNonHA. Single-only/storage
	// services retain their exact source type.
	// Composer deduplicates by hostname so multiple runtimes sharing
	// infra get one entry each. The source's Swarm pools and Zerops Boxes
	// ride here too, told by type: a pool is never carried, a Box only where
	// a launched runtime reads it (P-LP-19).
	ManagedServices []ManagedServiceEntry
	// ProjectHostnames — the hostname of every service the source project
	// runs, launched or not (discover's whole list). A launched runtime whose
	// setup reads one the bundle does not carry refuses the launch
	// (P-LP-19); a name none of them has — a project variable, a runtime's
	// production hostname — is no service. The ManagedServices hostnames
	// count whether listed here or not.
	ProjectHostnames []string
	// TargetHostnames — the services the existing production project
	// already runs (VariantLaunchExisting: the target's listing, and every
	// hostname a skip merge (P-LP-12) leaves as production runs it). A
	// launched runtime that reads one reads a service production has, so
	// the closure check counts it carried.
	TargetHostnames []string
	// KeepNonHA — opt-out: HA-capable managed service hostnames the user
	// explicitly wants to stay NON_HA in prod. Storage/single-only services are
	// not choices here.
	KeepNonHA []string
	// HAIncapable — managed service hostnames whose TYPE has no `:ha`
	// variant on the platform (schema-derived: e.g. meilisearch ships only
	// `:single`). The composer keeps these single-node regardless of the
	// HA-promote default — emitting a non-existent `meilisearch:ha` would be
	// rejected by the platform import. Distinct from KeepNonHA (user choice
	// vs platform capability) so the warning text reflects the real reason.
	HAIncapable []string
	// ExcludeManaged — managed service hostnames the user explicitly
	// excluded from the production bundle (gap plan P2.0 — unreferenced
	// leftovers must be excludable instead of provision-then-destroy).
	ExcludeManaged []string
	// AdditionalTags — appended to canonical launch tags.
	AdditionalTags []string
	// Variant selects between launch-new (full project block — feeds
	// PostClientProjectImport) and launch-existing (services-only yaml
	// — feeds PostProjectServiceStackImport, which rejects project
	// blocks). Zero value (VariantExportDev) is invalid for launch
	// inputs; BuildLaunch normalizes to VariantLaunchNew.
	Variant Variant
	// LaunchID names the launch the production project is created by; the
	// launch-new project block carries it as its description (LaunchMarker).
	LaunchID string
	// CorePackage selects the production project's core tier
	// (project.corePackage): SERIOUS (dedicated core — the production
	// default + recommendation) or LIGHT (shared core — an explicit
	// cheaper choice the user may make; surfaced as a warn-severity
	// readiness recommendation, never a block). Empty defaults to
	// SERIOUS. VariantLaunchExisting ignores it (no project block).
	CorePackage string
	// Location is the production project's region code
	// (project.location). The offered menu derives from the live import
	// schema's location enum; empty defaults to eu-central so the
	// destination region is always explicit in the previewed bundle.
	Location string
}
