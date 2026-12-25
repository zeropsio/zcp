package workflow

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/topology"
)

// ErrPlanShapeInvalid is the sentinel completePlanWithTargets wraps a
// ValidateBootstrapTargets failure with — hostname pattern, missing/invalid
// bootstrapMode, unresolvable runtime type, or a dependency resolution/mode
// mismatch. Distinguishes the classic/explicit-plan "the submitted target
// list itself is malformed" root cause from the adopt route's pairing
// ambiguity (ErrAdoptPairingChoice) and the recipe route's derived-shape
// mismatch (ErrRecipePlanMismatch) via platform.SubcodeWorkerPlanShape —
// spec-telemetry.md §4.2 error_subcode, telemetry-production-readiness plan S4.
var ErrPlanShapeInvalid = errors.New("bootstrap plan: submitted target list fails shape validation")

// HA mode constants.
const (
	ModeHA    = "HA"
	ModeNonHA = "NON_HA"
)

// Dependency resolution constants.
const (
	ResolutionCreate = "CREATE"
	ResolutionExists = "EXISTS"
	ResolutionShared = "SHARED"
)

// validBootstrapModes is the set of valid BootstrapMode values. Empty is NOT
// valid: bootstrapMode is required on every runtime target. The earlier
// empty→standard default trapped agents who omitted mode for a single dev
// container — they hit "standard mode requires explicit stageHostname" with
// no link to the actual cause (missing mode).
//
//nolint:gochecknoglobals // enum-set table; value-only, not mutated.
var validBootstrapModes = map[topology.Mode]bool{
	topology.PlanModeStandard: true, topology.PlanModeDev: true, topology.PlanModeSimple: true,
}

// ValidBootstrapModes returns the accepted bootstrapMode values. Single owner
// for the bootstrap-plan mode enum — tool-schema drift tests pin the schema
// prose against this set so a new mode cannot go unsurfaced.
func ValidBootstrapModes() []string {
	out := make([]string, 0, len(validBootstrapModes))
	for m := range validBootstrapModes {
		out = append(out, string(m))
	}
	sort.Strings(out) // deterministic — map iteration order is not stable
	return out
}

// validPublicAccessPlanValues is the set of accepted RuntimeTarget.PublicAccess
// values (§8 O3 PA-6). Empty is valid here (unlike bootstrapMode) — it means
// "auto", the default. "domain" is deliberately excluded: it is derive-only
// (adopt sets it from observed custom domains), never planned by an agent.
//
//nolint:gochecknoglobals // enum-set table; value-only, not mutated.
var validPublicAccessPlanValues = map[string]bool{
	"": true, string(topology.PublicAccessAuto): true, string(topology.PublicAccessSubdomain): true, string(topology.PublicAccessNone): true,
}

// BootstrapTarget represents one runtime service and its dependencies in the bootstrap plan.
type BootstrapTarget struct {
	Runtime      RuntimeTarget `json:"runtime"`
	Dependencies []Dependency  `json:"dependencies,omitempty"`
}

// flattenedRuntimeFields are RuntimeTarget keys that agents reflexively place
// at the top level of a plan target. json.Unmarshal silently drops unknown
// keys, so a flatten goes undetected and the agent later sees a confusing
// mode/stage error. UnmarshalJSON catches them at parse time with an
// actionable diagnostic.
//
//nolint:gochecknoglobals // value-only enum table.
var flattenedRuntimeFields = []string{"bootstrapMode", "stageHostname", "devHostname", "type", "isExisting"}

// UnmarshalJSON hard-rejects flattened RuntimeTarget fields at the top level
// of a plan target. The actionable diagnostic returns the complete corrected
// target JSON (with leaked keys folded into "runtime") so the agent can
// paste-and-resend in one turn instead of hand-reconstructing the nested
// shape from a one-field example. All flattened fields are reported in one
// error so the fix lands in one round-trip.
func (t *BootstrapTarget) UnmarshalJSON(data []byte) error {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(data, &probe); err != nil {
		return err
	}
	var leaked []string
	for _, key := range flattenedRuntimeFields {
		if _, ok := probe[key]; ok {
			leaked = append(leaked, key)
		}
	}
	if len(leaked) > 0 {
		return fmt.Errorf("plan target: flattened fields [%s] must nest inside runtime. Resubmit this target as:\n%s",
			strings.Join(leaked, ", "), renderCorrectedTarget(probe, leaked))
	}
	type alias BootstrapTarget
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*t = BootstrapTarget(a)
	return nil
}

// renderCorrectedTarget folds leaked top-level keys into "runtime" and
// returns the marshalled corrected target shape. Existing nested runtime
// fields take precedence when a key appears in both flat and nested form
// (presence of flat is the bug; the nested copy reflects the agent's
// considered intent). Best-effort: marshal errors fall back to a static
// nested-shape stub so the error still names the corrected shape.
func renderCorrectedTarget(probe map[string]json.RawMessage, leaked []string) string {
	runtimeMap := make(map[string]json.RawMessage)
	if raw, ok := probe["runtime"]; ok {
		_ = json.Unmarshal(raw, &runtimeMap)
	}
	for _, key := range leaked {
		if _, exists := runtimeMap[key]; !exists {
			runtimeMap[key] = probe[key]
		}
	}
	runtimeBytes, err := json.Marshal(runtimeMap)
	if err != nil {
		return `{"runtime":{<leaked keys + existing runtime fields>}}`
	}
	corrected := map[string]json.RawMessage{"runtime": runtimeBytes}
	if deps, ok := probe["dependencies"]; ok {
		corrected["dependencies"] = deps
	}
	out, err := json.MarshalIndent(corrected, "", "  ")
	if err != nil {
		return `{"runtime":{<leaked keys + existing runtime fields>}}`
	}
	return string(out)
}

// RuntimeTarget describes a runtime service to bootstrap.
//
// Type carries the OS in the composite identifier (`alpine/nodejs@22`);
// a bare `nodejs@22` validates by type equivalence. There is no `os`
// sibling: it had no reader, so an `os: ubuntu` beside a bare type was
// silently dropped, and the strict input schema now refuses it.
type RuntimeTarget struct {
	DevHostname   string        `json:"devHostname"`
	Type          string        `json:"type"`
	IsExisting    bool          `json:"isExisting,omitempty"`
	BootstrapMode topology.Mode `json:"bootstrapMode,omitempty"` // required: standard, dev, or simple
	ExplicitStage string        `json:"stageHostname,omitempty"` // explicit stage hostname for standard mode
	// StageType is the stage half's runtime type when it differs from Type
	// (cross-type pair, e.g. dev nodejs → stage static). Empty means the
	// stage half is the same type as Type. Recipe plans derive it from their
	// shape. A Mate's pooled plan can choose it separately from the dev toolchain.
	StageType string `json:"stageType,omitempty"`
	// BuildFromGit is the recipe runtime's buildFromGit source URL. Derive-only
	// (DeriveRecipePlan sets it from the recipe shape); agent-authored plans
	// leave it empty. A non-empty value means the platform clones + builds +
	// deploys curated code at import — so the service is already deployed when
	// it reaches ACTIVE (see ServiceMeta.ProvisionedFromGit / DeriveDeployed,
	// B4). (R3-P4 derive-only precedent.)
	BuildFromGit string `json:"buildFromGit,omitempty"`
	// ServesHTTP records whether this runtime serves HTTP, known from the
	// recipe shape's RoleKind at parse time (false for a zeropsSetup:worker).
	// nil = unknown (agent-authored / adopt plans leave it nil and let deploy
	// discover it from HasPorts). Derive-only; flows to ServiceMeta.ServesHTTPByHost
	// so verify classifies a worker correctly on the first call. (R3-P4)
	ServesHTTP *bool `json:"servesHttp,omitempty"`
	// PrimarySetupName / StageSetupName carry the recipe runtime's LITERAL
	// zeropsSetup string for the primary (dev/lone) and stage halves — the
	// single owner of the setup name (a worker's is "worker", not the "prod"
	// the old mode→convention table returned). Empty on agent-authored/adopt
	// plans. Derive-only; flows to ServiceMeta.{Primary,Stage}SetupName. (R3-P4)
	PrimarySetupName string `json:"primarySetupName,omitempty"`
	StageSetupName   string `json:"stageSetupName,omitempty"`
	// Stages lists a standard pair's stages when it has more than one — one
	// per part of an app whose parts share the dev half's repository, each
	// with its zerops.yml setup. A one-stage pair spells its stage with
	// stageHostname (+ stageSetupName) as before; a plan uses one spelling or
	// the other, never both. Read through StageRefs.
	Stages []topology.StageRef `json:"stages,omitempty"`
	// PublicAccess is the plan's public-access intent for this runtime
	// (§8 O3 PA-6): "" | "auto" | "subdomain" | "none". Empty means auto —
	// the default one-time subdomain auto-enable. "domain" is DERIVE-ONLY
	// (adopt sets it from observed custom domains) and is rejected here by
	// ValidateBootstrapTargets — an agent-authored plan cannot request it.
	PublicAccess string `json:"publicAccess,omitempty" jsonschema:"auto (default) | subdomain | none = internal-only, never public. Other values are rejected. In a Mate each of several parts says subdomain (a browser or anything outside calls it) or none (only the other parts' servers do)."`
	// ClosedHalves are the pair's services the recipe's tier keeps closed:
	// their record is none whatever PublicAccess says of the pair. Only the
	// stand-up's adopt sets it.
	ClosedHalves []string `json:"-"`
	// CodeVolume records the pair as variant B: its repository on a shared
	// local-storage service mounted under /var/www in the dev half and in
	// every further dev service it names. Derive-only and never published:
	// zcp sets up no new code volume (docs/spec-mate.md §2.8a.4a), so only
	// adopt sets it, for a volume already holding the repository, and an
	// agent's plan carrying it is refused (plannedCodeVolumeError). It stays a
	// field of the plan because the plan is what provision and close write
	// the pair's meta from.
	CodeVolume *topology.CodeVolume `json:"codeVolume,omitempty"`
}

// StageEffectiveType returns the stage half's runtime type: StageType when set
// (cross-type pair, e.g. nodejs dev → static stage), else Type. Consumers that
// create, check or snapshot the stage half use this.
func (r RuntimeTarget) StageEffectiveType() string {
	if r.StageType != "" {
		return r.StageType
	}
	return r.Type
}

// catalogTypeErrors validates a target's runtime type(s) against the schema
// catalog: the dev Type, plus StageType when set (a cross-type pair's stage
// half differs, e.g. nodejs dev → static stage). nil schemas (cache absent)
// skips the check. Extracted from ValidateBootstrapTargets to keep that
// function under the maintainability-index lint threshold.
func catalogTypeErrors(rt RuntimeTarget, schemas *schema.Schemas) []string {
	if schemas == nil {
		return nil
	}
	var errs []string
	if !schemas.HasServiceType(rt.Type) {
		errs = append(errs, fmt.Sprintf("target %q type %q not found in available service types", rt.DevHostname, rt.Type))
	}
	if rt.StageType != "" && !schemas.HasServiceType(rt.StageType) {
		errs = append(errs, fmt.Sprintf("target %q stage type %q not found in available service types", rt.DevHostname, rt.StageType))
	}
	return errs
}

// infrastructureKindError refuses a pool or Box as a runtime target (either
// half of the pair): a Swarm pool / Zerops Box is infrastructure an app uses,
// not the app, so the plan must import it as part of the app's infrastructure
// instead. It runs
// before the catalog check so the refusal holds whether or not the catalog
// lists the type. Returns "" when neither half is such a kind. Spec:
// spec-workflows.md §8 PS-5.
func infrastructureKindError(rt RuntimeTarget) string {
	for _, typ := range []string{rt.Type, rt.StageType} {
		if topology.IsPoolType(typ) {
			return fmt.Sprintf("target %q: type %q is a Swarm pool, not an app runtime — import it as part of the app's infrastructure, not as a bootstrap target", rt.DevHostname, typ)
		}
		if topology.IsSandboxType(typ) {
			return fmt.Sprintf("target %q: type %q is a Zerops Box, not an app runtime — import it as part of the app's infrastructure, not as a bootstrap target", rt.DevHostname, typ)
		}
	}
	return ""
}

// liveInfrastructureError refuses a pool or Box the project runs as any half
// of a pair — the dev half, a stage, a code volume's further dev service — by
// its LIVE type: an adopt plan names services that exist, and the type the
// plan writes for one proves nothing about it, so infrastructureKindError,
// which reads the plan's types, never sees a pool written down as
// nodejs@22. A pool keys a pair only through the pool migration's re-key
// (spec-workflows.md §8 PS-2, §13 PM-10). "" when no half is one.
func liveInfrastructureError(rt RuntimeTarget, liveTypes map[string]string) string {
	halves := append(append([]string{rt.DevHostname}, rt.StageHostnames()...), rt.CodeVolume.DevServiceHostnames()...)
	for _, host := range halves {
		typ := liveTypes[host]
		var kind string
		switch {
		case topology.IsPoolType(typ):
			kind = "a Swarm pool"
		case topology.IsSandboxType(typ):
			kind = "a Zerops Box"
		default:
			continue
		}
		return fmt.Sprintf("target %q: %q is %s (%s) in this project, not an app runtime — it is infrastructure an app uses, never adopted as a half of a pair; leave it out of the plan (a pool keys a pair only through zerops_workflow workflow=\"pool-migrate\")", rt.DevHostname, host, kind, typ)
	}
	return ""
}

// poolDependencyError refuses a Swarm pool named as a dependency of a runtime
// (spec-workflows.md §8 PS-2, PS-5): a pool — a part's dev pool, or one the
// app runs code in — is no managed service a runtime is wired to, and the
// plan neither creates nor records one. Its LIVE type decides first, so a
// pool the project runs is refused whatever type the plan writes for it; the
// classic route reads no listing, so there the plan's own type is what is
// read. Runs before the catalog check, so the refusal holds whether or not
// the catalog lists the type. A Zerops Box is not refused: it is a dependency
// of the runtime (PS-15). "" when the dependency is no pool.
func poolDependencyError(devHostname string, dep Dependency, liveTypes map[string]string) string {
	var what string
	switch live := liveTypes[dep.Hostname]; {
	case topology.IsPoolType(live):
		what = fmt.Sprintf("%q is a Swarm pool (%s) in this project", dep.Hostname, live)
	case topology.IsPoolType(dep.Type):
		what = fmt.Sprintf("type %q is a Swarm pool", dep.Type)
	default:
		return ""
	}
	return fmt.Sprintf("target %q dependency %q: %s — a pool is never a dependency of a runtime, whether it is a part's dev pool or one the app runs code in; leave it out of the plan. A pool the project runs stays as it is: an app calls its orchestrator with the pool's API_TOKEN by reference (${%s_API_TOKEN}), and a dev pool's containers are leased with zerops_lease. A new pool takes its own zerops_import (zerops_knowledge uri=\"zerops://themes/pools-and-box\")", devHostname, dep.Hostname, what, dep.Hostname)
}

// publicAccessPlanError validates a target's publicAccess field (§8 O3
// PA-6): "" (→auto), auto, subdomain, none. "domain" is derive-only — adopt
// sets it from observed custom domains; an agent-authored plan can never
// request it. Returns "" when valid. Extracted from ValidateBootstrapTargets
// to keep that loop under the maintainability-index lint threshold.
func publicAccessPlanError(rt RuntimeTarget) string {
	if validPublicAccessPlanValues[rt.PublicAccess] {
		return ""
	}
	return fmt.Sprintf(`target %q: invalid publicAccess %q (allowed: auto, subdomain, none; omit for auto)`, rt.DevHostname, rt.PublicAccess)
}

// EffectiveMode returns the bootstrap mode. Empty is no longer mapped to
// standard — it indicates a missing required field caught by
// ValidateBootstrapTargets.
func (r RuntimeTarget) EffectiveMode() topology.Mode {
	return r.BootstrapMode
}

// StageRefs returns the stages of a standard pair: Stages when the plan lists
// them, else the one stage spelled by stageHostname/stageSetupName. The plan
// names every stage explicitly: service names are arbitrary strings, so the
// old `{base}dev → {base}stage` derivation silently misclassified repos with
// non-conforming hostnames. Returns nil for dev/simple modes OR when standard
// mode was requested without a stage; the latter is a caller bug —
// ValidateBootstrapTargets catches it with a hard error.
func (r RuntimeTarget) StageRefs() []topology.StageRef {
	if r.EffectiveMode() != topology.PlanModeStandard {
		return nil
	}
	if len(r.Stages) > 0 {
		return r.Stages
	}
	if r.ExplicitStage == "" {
		return nil
	}
	return []topology.StageRef{{Hostname: r.ExplicitStage, SetupName: r.StageSetupName}}
}

// StageHostnames returns the hostname of every stage StageRefs names.
func (r RuntimeTarget) StageHostnames() []string {
	refs := r.StageRefs()
	out := make([]string, 0, len(refs))
	for _, s := range refs {
		out = append(out, s.Hostname)
	}
	return out
}

// Dependency describes a service dependency for a bootstrap target.
type Dependency struct {
	Hostname   string `json:"hostname"`
	Type       string `json:"type"`
	Mode       string `json:"mode,omitempty"`       // NON_HA (or SINGLE) or HA, defaults to NON_HA for managed services that take a mode
	Resolution string `json:"resolution,omitempty"` // CREATE, EXISTS, SHARED
}

// ServicePlan is the structured plan submitted during the bootstrap "plan" step.
type ServicePlan struct {
	Targets []BootstrapTarget `json:"targets"`
	// Repository is the HQ repository a Mate's pooled plan's parts share;
	// empty for every other plan.
	Repository string `json:"repository,omitempty"`
	// Draft is the branch of the Draft a Mate's pooled plan's parts ride on
	// while their repository's main lacks their setups (docs/spec-mate.md
	// §2.8b B-10): each part has its pool alone, its stage coming with the
	// Draft's merge. Empty for every other plan.
	Draft string `json:"draft,omitempty"`
	// Birth is what a Mate's pooled plan's birth learned of the person's
	// code; nil for every other plan.
	Birth     *PooledBirth `json:"birth,omitempty"`
	CreatedAt string       `json:"createdAt"`
}

// RuntimeBase returns the base runtime name (before @) of the first target.
func (p *ServicePlan) RuntimeBase() string {
	if p == nil || len(p.Targets) == 0 {
		return ""
	}
	base, _, _ := strings.Cut(p.Targets[0].Runtime.Type, "@")
	return base
}

// DependencyTypes returns unique dependency types across all targets.
func (p *ServicePlan) DependencyTypes() []string {
	if p == nil {
		return nil
	}
	seen := make(map[string]bool)
	var types []string
	for _, t := range p.Targets {
		for _, d := range t.Dependencies {
			if !seen[d.Type] {
				seen[d.Type] = true
				types = append(types, d.Type)
			}
		}
	}
	return types
}

// IsAllExisting returns true when every target runtime has IsExisting=true
// and every dependency has resolution EXISTS. This signals a pure adoption
// plan where no new services need to be created.
func (p *ServicePlan) IsAllExisting() bool {
	if p == nil || len(p.Targets) == 0 {
		return false
	}
	for _, t := range p.Targets {
		if !t.Runtime.IsExisting {
			return false
		}
		for _, d := range t.Dependencies {
			if d.Resolution != ResolutionExists {
				return false
			}
		}
	}
	return true
}

// ValidatePlanHostname checks that a hostname matches Zerops constraints.
// Delegates to platform.ValidateHostname for canonical validation rules.
func ValidatePlanHostname(hostname string) error {
	if err := platform.ValidateHostname(hostname); err != nil {
		return fmt.Errorf("%s", err.Message)
	}
	return nil
}

// isManagedTypeWithLive checks if a service type requires a Mode field.
// Uses the schema-derived managed-base set when available, falls back to
// static topology classification.
//
// Both sides key on topology.CanonicalBaseName (OS prefix, mode suffix, and
// version stripped, storage spellings normalized), so a bare-form plan dep
// (`postgresql@18`) matches a composite-only schema set (`postgresql:single@18`
// → `postgresql`) and `sharedstorage:ha` matches `shared-storage` — without
// this symmetric keying the dep would silently miss the set and skip mode
// defaulting / HA validation downstream.
func isManagedTypeWithLive(serviceType string, liveManaged map[string]bool) bool {
	if len(liveManaged) > 0 {
		return liveManaged[topology.CanonicalBaseName(serviceType)]
	}
	return topology.IsManagedService(serviceType)
}

// resolveManagedDepMode normalizes the deployment-mode encoding for a managed
// dependency. The deployment variant in the type (`postgresql:single@18` / `:ha`)
// is the modern, authoritative form: when present, any sibling `mode:` is dropped
// (redundant — and a `:ha` type with `mode: NON_HA` would self-contradict). Only
// the legacy BARE form (`postgresql@18`) still defaults to NON_HA for backward
// compatibility; "single", the variant's own word, is NON_HA. A type that takes
// no mode (object storage) gets none. Returns the normalized mode, whether NON_HA was defaulted in,
// and a non-empty validation message when an explicit bare-form mode is invalid.
func resolveManagedDepMode(depType, depMode string) (mode string, defaulted bool, errMsg string) {
	if topology.HasDeploymentVariant(depType) || !topology.ServiceSupportsMode(depType) {
		return "", false, "" // variant authoritative, or a type that takes no mode
	}
	switch depMode {
	case "":
		return ModeNonHA, true, ""
	case ModeHA, ModeNonHA:
		return depMode, false, ""
	case strings.ToUpper(topology.VariantSingle):
		// One vocabulary: the stacks zcp lists name the variant ":single".
		return ModeNonHA, false, ""
	default:
		return depMode, false, fmt.Sprintf("mode %q must be HA or NON_HA", depMode)
	}
}

// ValidateBootstrapTargets validates a list of bootstrap targets against constraints.
// schemas may be nil — type existence checking is skipped when unavailable
// (managed detection then falls back to static topology).
// liveServices may be nil — CREATE/EXISTS checks are skipped when unavailable.
// Returns the list of dependency hostnames that had mode auto-defaulted to NON_HA.
//
// Composite of plan validation rules; each rule is independently extractable
// but the validation loop pattern is the cohesive shape — splitting would
// scatter the "iterate every target, iterate every dep, validate each
// constraint" structure across helpers.
func ValidateBootstrapTargets(targets []BootstrapTarget, schemas *schema.Schemas, liveServices []platform.ServiceStack) ([]string, error) {
	// Empty targets allowed for managed-only projects (no runtime services).
	if len(targets) == 0 {
		return nil, nil
	}

	var liveManaged map[string]bool
	if schemas != nil {
		liveManaged = schemas.ManagedBaseNames()
	}

	// Build set of live service hostnames for CREATE/EXISTS validation, and
	// each one's live type: a plan's type for a service that exists proves
	// nothing about it.
	liveServiceNames := make(map[string]bool, len(liveServices))
	liveTypes := make(map[string]string, len(liveServices))
	for _, svc := range liveServices {
		liveServiceNames[svc.Name] = true
		liveTypes[svc.Name] = svc.ServiceStackTypeInfo.ServiceStackTypeVersionName
	}

	// Collect all CREATE + EXISTS hostnames across targets for SHARED
	// validation. SHARED is the plan-level "this dep is shared across
	// targets, don't redefine it" marker — the OWNER target can be
	// either CREATE (greenfield) or EXISTS (adopt scenarios). Pre-fix
	// the validator required CREATE specifically, which broke adopt-
	// only plans where multiple existing runtimes share live managed
	// deps (a maintainer's Laravel showcase: workerstage shares db/redis/
	// search/storage with appdev pair — all four targets IsExisting=
	// true, so no CREATE exists to anchor SHARED → 4 false-positive
	// validation errors).
	sharedAnchors := make(map[string]bool)
	for _, target := range targets {
		for _, dep := range target.Dependencies {
			if dep.Resolution == ResolutionCreate || dep.Resolution == ResolutionExists {
				sharedAnchors[dep.Hostname] = true
			}
		}
	}

	var errs []string
	var defaulted []string
	planned := make(map[string]bool, len(targets)*2)

	for _, target := range targets {
		rt := target.Runtime

		// Validate dev hostname.
		if err := ValidatePlanHostname(rt.DevHostname); err != nil {
			errs = append(errs, fmt.Sprintf("target %q: %v", rt.DevHostname, err))
			continue
		}

		// Validate bootstrap mode (required, no default).
		if rt.BootstrapMode == "" {
			errs = append(errs, fmt.Sprintf("target %q: runtime.bootstrapMode is required: dev, simple, or standard", rt.DevHostname))
			continue
		}
		if !validBootstrapModes[rt.BootstrapMode] {
			errs = append(errs, fmt.Sprintf("target %q: invalid bootstrapMode %q (must be standard, dev, or simple)", rt.DevHostname, rt.BootstrapMode))
			continue
		}

		// Validate publicAccess (§8 O3 PA-6). Extracted (like catalogTypeErrors)
		// to keep this loop under the maintainability-index lint threshold.
		if err := publicAccessPlanError(rt); err != "" {
			errs = append(errs, err)
			continue
		}

		// Validate runtime type(s) against the live catalog — the dev Type
		// plus the stage half's StageType when it differs (cross-type pair).
		if rt.Type == "" {
			errs = append(errs, fmt.Sprintf("target %q has empty type", rt.DevHostname))
			continue
		}
		if err := infrastructureKindError(rt); err != "" {
			errs = append(errs, err)
			continue
		}
		if typeErrs := catalogTypeErrors(rt, schemas); len(typeErrs) > 0 {
			errs = append(errs, typeErrs...)
			continue
		}

		// Standard-mode targets must carry explicit stages. Hostnames are
		// arbitrary strings; ZCP refuses to guess a stage pair from
		// dev-hostname structure. Extracted (like catalogTypeErrors) to keep
		// this loop under the maintainability-index lint threshold.
		if err := pairStagesError(rt); err != "" {
			errs = append(errs, err)
			continue
		}
		if err := plannedTwiceError(rt, planned); err != "" {
			errs = append(errs, err)
			continue
		}

		// Runtime hostname collision check — symmetric with the dependency
		// resolution check below. Extracted because inline-ing the two-pair
		// (dev + stage) × two-direction (classic/adopt) matrix pushes the
		// enclosing function over the maintainability-index lint threshold.
		if liveServices != nil {
			if collisionErr := runtimeCollisionError(rt, liveServiceNames); collisionErr != "" {
				errs = append(errs, collisionErr)
				continue
			}
			if err := liveInfrastructureError(rt, liveTypes); err != "" {
				errs = append(errs, err)
				continue
			}
		}

		// Validate dependencies. Extracted to validateTargetDependencies (see
		// its doc-comment) — the per-dependency resolution/mode switch alone
		// carried more branches than the rest of this loop combined. The
		// helper mutates target.Dependencies' backing array in place
		// (Resolution/Mode normalization), which IS targets[i].Dependencies'
		// backing array — both are the same slice header from this range.
		depErrs, depDefaulted := validateTargetDependencies(rt.DevHostname, target.Dependencies, schemas, liveServices, liveTypes, sharedAnchors, liveManaged)
		errs = append(errs, depErrs...)
		defaulted = append(defaulted, depDefaulted...)
	}

	if len(errs) > 0 {
		if len(errs) == 1 {
			return nil, fmt.Errorf("%s", errs[0])
		}
		return nil, fmt.Errorf("%d validation errors:\n- %s", len(errs), strings.Join(errs, "\n- "))
	}
	return defaulted, nil
}

// validateTargetDependencies validates one target's dependency list,
// normalizing Resolution/Mode case and defaulting managed HA mode IN PLACE
// on deps (the caller's target.Dependencies backing array), and returns
// per-dependency validation errors plus dependency hostnames whose mode was
// auto-defaulted to NON_HA. Extracted from ValidateBootstrapTargets — the
// resolution switch + mode-normalization + managed-mode-resolution block
// alone carried more branches than the rest of that loop combined, pushing
// it over the maintainability-index lint threshold.
func validateTargetDependencies(devHostname string, deps []Dependency, schemas *schema.Schemas, liveServices []platform.ServiceStack, liveTypes map[string]string, sharedAnchors, liveManaged map[string]bool) (errs []string, defaulted []string) {
	depSeen := make(map[string]bool, len(deps))
	for j, dep := range deps {
		if err := ValidatePlanHostname(dep.Hostname); err != nil {
			errs = append(errs, fmt.Sprintf("target %q dependency %q: %v", devHostname, dep.Hostname, err))
			continue
		}
		if depSeen[dep.Hostname] {
			errs = append(errs, fmt.Sprintf("target %q: duplicate dependency hostname %q", devHostname, dep.Hostname))
			continue
		}
		depSeen[dep.Hostname] = true

		if dep.Type == "" {
			errs = append(errs, fmt.Sprintf("target %q dependency %q has empty type", devHostname, dep.Hostname))
			continue
		}
		if err := poolDependencyError(devHostname, dep, liveTypes); err != "" {
			errs = append(errs, err)
			continue
		}
		if schemas != nil && !schemas.HasServiceType(dep.Type) {
			errs = append(errs, fmt.Sprintf("target %q dependency %q type %q not found in available service types", devHostname, dep.Hostname, dep.Type))
			continue
		}

		// Normalize resolution to uppercase (LLMs send mixed case).
		deps[j].Resolution = strings.ToUpper(dep.Resolution)
		dep = deps[j]

		// Resolution validation.
		switch dep.Resolution {
		case ResolutionCreate:
			if _, live := liveTypes[dep.Hostname]; liveServices != nil && live {
				errs = append(errs, fmt.Sprintf("target %q dependency %q: CREATE but service already exists", devHostname, dep.Hostname))
				continue
			}
		case ResolutionExists:
			if _, live := liveTypes[dep.Hostname]; liveServices != nil && !live {
				errs = append(errs, fmt.Sprintf("target %q dependency %q: EXISTS but service not found in project", devHostname, dep.Hostname))
				continue
			}
		case ResolutionShared:
			if !sharedAnchors[dep.Hostname] {
				errs = append(errs, fmt.Sprintf("target %q dependency %q: SHARED resolution requires another target to declare it (CREATE for greenfield, EXISTS for adopt)", devHostname, dep.Hostname))
				continue
			}
		default:
			errs = append(errs, fmt.Sprintf("target %q dependency %q: invalid resolution %q (must be CREATE, EXISTS, or SHARED)", devHostname, dep.Hostname, dep.Resolution))
			continue
		}

		// Normalize mode to uppercase (LLMs send mixed case).
		if dep.Mode != "" {
			deps[j].Mode = strings.ToUpper(dep.Mode)
			dep = deps[j]
		}

		// Mode resolution for managed services (see resolveManagedDepMode):
		// the deployment variant in the type is authoritative; the legacy
		// bare form still defaults to NON_HA for backward compatibility.
		if isManagedTypeWithLive(dep.Type, liveManaged) {
			mode, wasDefaulted, modeErr := resolveManagedDepMode(dep.Type, dep.Mode)
			if modeErr != "" {
				errs = append(errs, fmt.Sprintf("target %q dependency %q %s", devHostname, dep.Hostname, modeErr))
			} else {
				deps[j].Mode = mode
				if wasDefaulted {
					defaulted = append(defaulted, dep.Hostname)
				}
			}
		}
	}
	return errs, defaulted
}

// runtimeCollisionError returns a diagnostic string when a target's runtime
// hostnames conflict with (or disagree with) the project's live service set,
// or the empty string when the target is consistent. Pairs the dev and stage
// checks so callers only pay one cost.
//
// Classic plan + hostname already live → primary recovery is "pick a
// non-colliding hostname to create alongside"; adoption is the alternative
// when the user's intent is actually to attach to the running service.
// Adopt plan + hostname missing → "isExisting=true but not found". Recipe
// route: the discover-step guide (formatRecipeImportYAMLForGuide) carries the
// rename flow — the error wording stays generic because the same function
// serves all routes.
//
// Re-importing the existing service (`zerops_import override=true`) is
// intentionally NOT suggested here: it is destructive (replaces the running
// stack, deployed code, env vars, filesystem state) and reserved for
// explicit user requests, not a default conflict-recovery path.
func runtimeCollisionError(rt RuntimeTarget, liveServiceNames map[string]bool) string {
	if liveServiceNames[rt.DevHostname] && !rt.IsExisting {
		return fmt.Sprintf("target %q: runtime already exists in project — pick a non-colliding devHostname to create a parallel service (existing one stays running), or set isExisting=true to adopt (attach ZCP tracking to the running service, no infra change). Recipe route: ZCP rewrites the import YAML using your plan's hostnames.", rt.DevHostname)
	}
	if !liveServiceNames[rt.DevHostname] && rt.IsExisting {
		return fmt.Sprintf("target %q: isExisting=true but runtime not found in project", rt.DevHostname)
	}
	for _, stageHostname := range append(rt.StageHostnames(), rt.CodeVolume.DevServiceHostnames()...) {
		if liveServiceNames[stageHostname] && !rt.IsExisting {
			return fmt.Sprintf("target %q: stage runtime %q already exists — pick a non-colliding stageHostname to create a parallel pair (existing one stays running), or set isExisting=true to adopt (attach ZCP tracking to the running pair). Recipe route: ZCP rewrites the import YAML using your plan's hostnames.", rt.DevHostname, stageHostname)
		}
		if !liveServiceNames[stageHostname] && rt.IsExisting {
			return fmt.Sprintf("target %q: isExisting=true but stage runtime %q not found in project", rt.DevHostname, stageHostname)
		}
	}
	return ""
}

// pairStagesError validates a standard pair's stages: at least one, spelled
// one way (stageHostname or stages), each a valid hostname, none repeating
// another stage or the dev half. Returns "" when valid; non-standard targets
// carry no stages to check.
func pairStagesError(rt RuntimeTarget) string {
	if rt.EffectiveMode() != topology.PlanModeStandard {
		return ""
	}
	if rt.ExplicitStage != "" && len(rt.Stages) > 0 {
		return fmt.Sprintf("target %q: name the pair's stages with either stageHostname or stages, not both", rt.DevHostname)
	}
	stages := rt.StageRefs()
	if len(stages) == 0 {
		return fmt.Sprintf(`target %q: standard mode requires explicit stageHostname; for a single mutable dev container use bootstrapMode="dev"`, rt.DevHostname)
	}
	seen := map[string]bool{rt.DevHostname: true}
	for _, s := range stages {
		if err := ValidatePlanHostname(s.Hostname); err != nil {
			return fmt.Sprintf("target %q: stageHostname %q: %v", rt.DevHostname, s.Hostname, err)
		}
		if seen[s.Hostname] {
			return fmt.Sprintf("target %q: duplicate stage hostname %q — every stage of a pair needs its own hostname", rt.DevHostname, s.Hostname)
		}
		seen[s.Hostname] = true
	}
	return ""
}

// plannedTwiceError refuses a runtime hostname an earlier target already
// plans, recording the target's hostnames into planned. Returns "" when
// every hostname is new.
func plannedTwiceError(rt RuntimeTarget, planned map[string]bool) string {
	for _, h := range plannedRuntimeHostnames(rt) {
		if planned[h] {
			return fmt.Sprintf("target %q: runtime hostname %q is planned twice — every runtime in a plan needs its own hostname", rt.DevHostname, h)
		}
		planned[h] = true
	}
	return ""
}

// plannedRuntimeHostnames is every service a target plans: its dev half, its
// stages and, under variant B, its further dev services and code volume.
func plannedRuntimeHostnames(rt RuntimeTarget) []string {
	hosts := append([]string{rt.DevHostname}, rt.StageHostnames()...)
	if rt.CodeVolume != nil {
		hosts = append(hosts, rt.CodeVolume.DevServiceHostnames()...)
		hosts = append(hosts, rt.CodeVolume.Hostname)
	}
	return hosts
}

// plannedCodeVolumeError refuses an agent's plan whose runtime carries a
// code volume: zcp sets up no new one (docs/spec-mate.md §2.8a.4a). Every
// part ends on a dev pool of its own: the pair is planned as one dev service
// with a stage per part, and pool-migrate moves each part onto its pool; a
// variant-B pair zcp already records keeps working, and pool-migrate moves
// it onto one dev pool per part. nil when no target carries one.
func plannedCodeVolumeError(targets []BootstrapTarget) error {
	for _, t := range targets {
		if t.Runtime.CodeVolume != nil {
			return fmt.Errorf("target %q: codeVolume is not accepted — zcp no longer sets up a shared code volume. Plan the pair without it: one dev service holding the repository with a stage per part, then zerops_workflow workflow=\"pool-migrate\" service=\"<dev>\" gives each part a dev pool of its own (zerops_knowledge uri=\"zerops://playbooks/monorepo\"). A pair already keeping its repository on a code volume keeps working, and zerops_workflow workflow=\"pool-migrate\" service=\"<dev>\" moves it onto one dev pool per part", t.Runtime.DevHostname)
		}
	}
	return nil
}
