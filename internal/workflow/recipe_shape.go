package workflow

import (
	"errors"
	"fmt"
	"strings"

	"github.com/zeropsio/zcp/internal/topology"
	"gopkg.in/yaml.v3"
)

// RecipeRuntimeRoleKind is the role a recipe runtime service plays, derived
// from its `zeropsSetup`. Orthogonal to envelope Mode — it says which half of
// the recipe shape a service is (build-side dev, serve-side stage, or a
// non-HTTP background worker), so the derived plan + the YAML rewrite key off
// one shape instead of re-matching plan slots back onto the YAML (R3).
type RecipeRuntimeRoleKind string

const (
	RecipeRuntimeRoleDev    RecipeRuntimeRoleKind = "dev"    // zeropsSetup: dev
	RecipeRuntimeRoleStage  RecipeRuntimeRoleKind = "stage"  // zeropsSetup: prod (and any non-dev/non-worker)
	RecipeRuntimeRoleWorker RecipeRuntimeRoleKind = "worker" // zeropsSetup: worker — background, no HTTP
)

// ErrRecipePlanMismatch is returned by reconcileRecipeOverrides when a
// submitted plan target (rename / managed-EXISTS-flip) does not map onto any
// runtime or managed dependency the ACTIVE recipe derives — wrong type,
// unmatched signature, an ambiguous same-signature submission with no
// identity anchor, or a rename attempt on a fixed managed hostname. This is
// the "recipe plan-type mismatch" root cause telemetry distinguishes from
// bootstrap's other plan-completion failure classes (ErrAdoptPairingChoice,
// ErrPlanShapeInvalid) via platform.SubcodePlanTypeMismatch — spec-telemetry.md
// §4.2 error_subcode, telemetry-production-readiness plan S4.
var ErrRecipePlanMismatch = errors.New("recipe: submitted plan does not match the recipe's derived shape")

// RecipeNarrowDevOnly is the opt-in token the agent passes (workflow="bootstrap"
// action="complete" step="discover", route=recipe) when the user EXPLICITLY
// asked for a dev-only provision of a standard recipe — provision the dev
// container + managed deps, skip the paid stage. Any other value (incl. empty)
// derives the recipe's full shape. See CanNarrowRecipeDevOnly.
const RecipeNarrowDevOnly = "dev-only"

// RecipeImportShape is the parsed, authoritative shape of a recipe's
// project-import YAML — the single owner the recipe route derives its plan AND
// its YAML rewrite from (R3). Replaces the lossy (mode, count) reduction with
// the full runtime + managed-dep enumeration, so workers and cross-type pairs
// are first-class instead of collapsing to an unrecognized shape.
// (Named *Import* to avoid the test-only RecipeShape fixture-enum.)
type RecipeImportShape struct {
	Runtimes    []RecipeRuntimeShape    `json:"runtimes,omitempty"`
	ManagedDeps []RecipeManagedDepShape `json:"managedDeps,omitempty"`
}

// RecipeRuntimeShape is one runtime service in the recipe (a service that
// declares `zeropsSetup`). Index is the position in the original services
// sequence so the rewrite can key by original identity.
type RecipeRuntimeShape struct {
	Hostname     string
	Type         string
	RoleKind     RecipeRuntimeRoleKind
	ZeropsSetup  string
	BuildFromGit string
	IsWorker     bool
	ServesHTTP   bool
	// Priority is the service's import `priority` — higher is built first.
	Priority int
	Index    int
}

// RecipeManagedDepShape is one managed dependency in the recipe (a service
// with no `zeropsSetup`). Resolution is empty (CREATE-implied) until a plan
// override sets EXISTS.
type RecipeManagedDepShape struct {
	Hostname   string
	Type       string
	Mode       string
	Resolution string
	Index      int
}

// recipeRoleKind reads a recipe runtime's role by zcp's convention for a
// pair's hostnames. A `worker` setup is a worker; a hostname ending in
// `stage` is the stage half (IsStageHostname); a `dev` setup, or a hostname
// ending in `dev`, the dev half; anything else (prod, staging, …) serves as
// the stage did in the historical non-dev→stage fold (recipe_override.go).
//
// The role used to come from the setup's literal name alone, which a group's
// own recipe does not follow: it names setups after the pair — `medusadev` /
// `medusaprod` — so both halves read as stage and the pair never formed. The
// corpus recipes read the same either way: every runtime there is `…dev`
// with setup `dev` or `…stage` with `prod` or `worker`.
func recipeRoleKind(hostname, zeropsSetup string) RecipeRuntimeRoleKind {
	switch {
	case zeropsSetup == RecipeSetupWorker:
		return RecipeRuntimeRoleWorker
	case IsStageHostname(hostname):
		return RecipeRuntimeRoleStage
	case zeropsSetup == RecipeSetupDev, isDevHostname(hostname):
		return RecipeRuntimeRoleDev
	default:
		return RecipeRuntimeRoleStage
	}
}

// stageHostnameSuffix and devHostnameSuffix are how zcp names a pair's
// halves: `appdev` and `appstage` (stageNameFor, GroupPromotedHostname).
const (
	stageHostnameSuffix = "stage"
	devHostnameSuffix   = "dev"
)

// IsStageHostname reports whether hostname names a pair's stage half by
// zcp's convention: it ends in `stage`, with a name before it.
func IsStageHostname(hostname string) bool {
	return len(hostname) > len(stageHostnameSuffix) && strings.HasSuffix(hostname, stageHostnameSuffix)
}

// isDevHostname reports whether hostname names a pair's dev half by the same
// convention.
func isDevHostname(hostname string) bool {
	return len(hostname) > len(devHostnameSuffix) && strings.HasSuffix(hostname, devHostnameSuffix)
}

// ParseRecipeImportShape parses a recipe's project-import YAML into the
// RecipeImportShape owner. Runtime services are those declaring `zeropsSetup`;
// everything else (no zeropsSetup) is a managed dependency. Returns an error
// only when the YAML is malformed.
func ParseRecipeImportShape(importYAML string) (RecipeImportShape, error) {
	var doc recipeImportDoc
	if err := yaml.Unmarshal([]byte(importYAML), &doc); err != nil {
		return RecipeImportShape{}, err
	}
	var shape RecipeImportShape
	for i, svc := range doc.Services {
		if svc.ZeropsSetup != "" {
			role := recipeRoleKind(svc.Hostname, svc.ZeropsSetup)
			shape.Runtimes = append(shape.Runtimes, RecipeRuntimeShape{
				Hostname:     svc.Hostname,
				Type:         svc.Type,
				RoleKind:     role,
				ZeropsSetup:  svc.ZeropsSetup,
				BuildFromGit: svc.BuildFromGit.URL,
				IsWorker:     role == RecipeRuntimeRoleWorker,
				ServesHTTP:   role != RecipeRuntimeRoleWorker,
				Priority:     svc.Priority,
				Index:        i,
			})
			continue
		}
		shape.ManagedDeps = append(shape.ManagedDeps, RecipeManagedDepShape{
			Hostname: svc.Hostname,
			Type:     svc.Type,
			Mode:     svc.Mode,
			Index:    i,
		})
	}
	return shape, nil
}

// recipeImportDoc is the single unmarshal target for a recipe import YAML —
// the corpus recipes the recipe route reads and a group's tiers the stand-up
// reads (ParseMateTier) alike.
type recipeImportDoc struct {
	Project struct {
		Vault        importVault    `yaml:"vault"`
		EnvVariables map[string]any `yaml:"envVariables"`
	} `yaml:"project"`
	Services []recipeImportService `yaml:"services"`
}

// recipeImportService is one services[] entry.
type recipeImportService struct {
	Hostname     string          `yaml:"hostname"`
	Type         string          `yaml:"type"`
	ZeropsSetup  string          `yaml:"zeropsSetup"`
	BuildFromGit recipeGitSource `yaml:"buildFromGit"`
	Mode         string          `yaml:"mode"`
	Priority     int             `yaml:"priority"`
	Vault        importVault     `yaml:"vault"`
	EnvVariables map[string]any  `yaml:"envVariables"`
	EnvSecrets   map[string]any  `yaml:"envSecrets"`
	// SubdomainAccess is nil where the document leaves it unsaid.
	SubdomainAccess *bool `yaml:"enableSubdomainAccess"`
}

// importVault is a `vault:` block's values, each item read in either form
// the import schema takes — `KEY: value` or `KEY: {value: …, sensitive: …}`.
// The flag is the platform's to apply; a reader here needs the value.
type importVault map[string]string

// UnmarshalYAML reads both forms.
func (v *importVault) UnmarshalYAML(node *yaml.Node) error {
	var raw map[string]yaml.Node
	if err := node.Decode(&raw); err != nil {
		return err
	}
	out := make(importVault, len(raw))
	for key, item := range raw {
		if item.Kind != yaml.MappingNode {
			out[key] = item.Value
			continue
		}
		var object struct {
			Value string `yaml:"value"`
		}
		if err := item.Decode(&object); err != nil {
			return fmt.Errorf("vault %s: %w", key, err)
		}
		out[key] = object.Value
	}
	*v = out
	return nil
}

// recipeGitSource is a service's `buildFromGit`, which a recipe writes either
// as the repository URL or as a block naming it in `url:` (with a `ref:`
// beside it). Both are a build from that repository; reading only the scalar
// failed the whole document on the block form.
type recipeGitSource struct {
	URL string
}

// UnmarshalYAML reads either form.
func (s *recipeGitSource) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		s.URL = strings.TrimSpace(node.Value)
		return nil
	case yaml.MappingNode:
		var block struct {
			URL string `yaml:"url"`
		}
		if err := node.Decode(&block); err != nil {
			return fmt.Errorf("buildFromGit: %w", err)
		}
		s.URL = strings.TrimSpace(block.URL)
		return nil
	case yaml.DocumentNode, yaml.SequenceNode, yaml.AliasNode:
	}
	return fmt.Errorf("buildFromGit: line %d: want a repository URL or a block with url", node.Line)
}

// RuntimeCount returns the number of runtime services (including workers),
// matching the historical InferRecipeShape count.
func (s RecipeImportShape) RuntimeCount() int { return len(s.Runtimes) }

// Mode derives the bootstrap mode from the dev/stage runtimes, IGNORING worker
// extras (a queue worker doesn't change whether the app is standard/simple/dev),
// so appdev+appstage+workerstage is "standard" rather than the old lossy "" —
// letting worker recipes stop collapsing to unrecognized. It reads each
// runtime's role (recipeRoleKind), the same read DeriveRecipePlan pairs by,
// so the shape a recipe is said to have is the plan it derives.
//
//	standard — one dev + one stage, or one dev + several stages of its repo
//	simple   — single stage
//	dev      — single dev
//	""       — managed-only, unknown pattern
func (s RecipeImportShape) Mode() topology.Mode {
	var roles []RecipeRuntimeRoleKind
	repos := map[string]bool{}
	for _, r := range s.Runtimes {
		if r.IsWorker {
			continue
		}
		roles = append(roles, r.RoleKind)
		repos[r.BuildFromGit] = true
	}
	if len(roles) > 2 && !repos[""] && len(repos) == 1 && countRole(roles, RecipeRuntimeRoleDev) == 1 {
		return topology.PlanModeStandard // one pair whose further stages joined it
	}
	switch len(roles) {
	case 1:
		if roles[0] == RecipeRuntimeRoleDev {
			return topology.PlanModeDev
		}
		return topology.PlanModeSimple
	case 2:
		hasDev := roles[0] == RecipeRuntimeRoleDev || roles[1] == RecipeRuntimeRoleDev
		hasStage := roles[0] == RecipeRuntimeRoleStage || roles[1] == RecipeRuntimeRoleStage
		if hasDev && hasStage {
			return topology.PlanModeStandard
		}
		return ""
	default:
		return ""
	}
}

// countRole counts the roles equal to kind.
func countRole(roles []RecipeRuntimeRoleKind, kind RecipeRuntimeRoleKind) int {
	n := 0
	for _, r := range roles {
		if r == kind {
			n++
		}
	}
	return n
}

// InferRecipeShape inspects a recipe's project-import YAML and returns the
// bootstrap mode it implies plus the runtime service count. BC shim over
// ParseRecipeShape + the derived Mode()/RuntimeCount() accessors (R3).
//
// Modes (roles read by recipeRoleKind):
//   - "standard" — two runtimes, a dev half + a stage half
//   - "simple"   — a single stage-role runtime (`zeropsSetup: prod`, …)
//   - "dev"      — a single dev-role runtime
//   - ""         — managed-only, unknown pattern, or invalid YAML
func InferRecipeShape(importYAML string) (mode topology.Mode, runtimeCount int) {
	shape, err := ParseRecipeImportShape(importYAML)
	if err != nil {
		return "", 0
	}
	return shape.Mode(), shape.RuntimeCount()
}

// RecipeShapeOverrides carries the choices the recipe import YAML can't hold:
// runtime hostname renames (keyed by the recipe's ORIGINAL hostname), managed-dep
// resolution flips (CREATE→EXISTS for a collision), and the dev-only narrowing
// opt-in. Empty = derive the recipe's default shape verbatim.
//
// DevOnly narrows a STANDARD recipe to its dev half: provision the dev container
// + managed deps, skip the paid stage (and any workers). It is opt-in only
// (CanNarrowRecipeDevOnly gates it; the agent sets it only when the user
// explicitly asked for dev-only) and NEVER a silent default — provisioning a
// billable stage against an explicit "dev only" request was the harm this fixes.
// A narrowed plan is PlanModeDev (no promote target), so launch/close see it as
// dev-only, not a pair awaiting promotion.
type RecipeShapeOverrides struct {
	RuntimeHostnameByOriginal map[string]string `json:"runtimeHostnameByOriginal,omitempty"`
	ManagedResolutionByHost   map[string]string `json:"managedResolutionByHost,omitempty"`
	DevOnly                   bool              `json:"devOnly,omitempty"`
	// PublicAccessNoneHosts (keyed by the recipe's ORIGINAL runtime
	// hostname) drops `enableSubdomainAccess: true` from that runtime's
	// import entry — the plan's public-access intent is `none`, so the
	// platform must not auto-carry a stale `true` from the recipe's own
	// YAML past the user's explicit opt-out (§8 O3 PA-6).
	PublicAccessNoneHosts map[string]bool `json:"publicAccessNoneHosts,omitempty"`
}

// CanNarrowRecipeDevOnly reports whether the recipe shape can be narrowed to a
// dev-only plan (provision the dev container + managed deps, skip the paid stage
// + workers). It is legal ONLY for a STANDARD recipe — one that HAS a dev/stage
// pair, so there is a dev half to keep and a stage half to skip. A simple recipe
// (single prod runtime) has no separate dev half; a dev recipe is already
// dev-only; a managed-only / multi-repo / unknown shape has no single standard
// pair to narrow. Returns a descriptive error the agent can relay verbatim so
// the user understands why their "dev only" request can't apply to this recipe.
func CanNarrowRecipeDevOnly(shape RecipeImportShape) error {
	// if/else (not switch) deliberately: narrowing keys ONLY on the standard
	// vs not-standard distinction, so an exhaustive Mode switch would be noise.
	mode := shape.Mode()
	if mode == topology.PlanModeStandard {
		return nil
	}
	if mode == topology.PlanModeSimple {
		return errors.New("recipe is simple (a single production runtime) — it already provisions exactly one runtime; there is no separate paid stage to skip")
	}
	if mode == topology.PlanModeDev {
		return errors.New("recipe is already dev-only — there is nothing to narrow")
	}
	return errors.New("recipe has no single standard dev/stage pair to narrow to dev-only")
}

// reconcileRecipeOverrides turns whatever plan the agent submitted into the
// override form (runtime renames + managed EXISTS flips), matching submitted
// targets to the recipe's derived targets by SIGNATURE (canonical primary type
// + mode), never by ordinal — so reordering the plan can't silently swap which
// runtime a rename lands on. An empty submission → empty overrides (verbatim
// derive). The recipe YAML owns type/mode/pairing/role; the only things the
// agent can change are hostnames and managed-dep resolution.
//
// It is deliberately TOLERANT of old-style agent plans (users' on-disk
// CLAUDE.md still says "set bootstrapMode"): the submitted mode/type are used
// only to match against the derived target; the derive owns the actual values.
// It REJECTS only genuine impossibility — a target count or signature set that
// can't bijection-match the recipe, or a managed dependency renamed (managed
// hostnames back ${host_*} env refs and cannot move). Rejection carries a
// diagnostic naming the derived shape so the agent re-submits in place.
func reconcileRecipeOverrides(shape RecipeImportShape, submitted []BootstrapTarget, devOnly bool) (RecipeShapeOverrides, error) {
	base := RecipeShapeOverrides{DevOnly: devOnly}
	if len(submitted) == 0 {
		return base, nil
	}
	// Match the submission against the DERIVED set under the same narrowing — so
	// a dev-only narrow + rename matches the narrowed (single dev) shape, not the
	// full pair (whose signatures would mis-bucket the lone dev target).
	derived, err := DeriveRecipePlan(shape, base)
	if err != nil {
		return RecipeShapeOverrides{}, err
	}

	// Match by (canonical type, paired?) — NOT by mode, so the agent can
	// rename a colliding hostname WITHOUT re-stating bootstrapMode (the mode
	// is the recipe's, derived). "paired" = the target carries a stage half
	// (standard / cross-type pair) vs a single runtime (simple / worker / dev).
	// Reorder-safe (signature, not ordinal). No recipe in the corpus has two
	// same-type pairs, so the signature is unambiguous.
	// "paired" = the target has a stage half — either an explicit stageHostname
	// OR bootstrapMode=standard (the agent may rename just the dev half of a
	// pair and rely on the mode). Without the mode check a partial rename of a
	// same-type app pair could match the worker's "single" bucket.
	sig := func(t BootstrapTarget) string {
		kind := "single"
		if t.Runtime.ExplicitStage != "" || t.Runtime.EffectiveMode() == topology.PlanModeStandard {
			kind = "pair"
		}
		return topology.CanonicalBareForm(t.Runtime.Type) + "|" + kind
	}
	derivedBySig := make(map[string][]BootstrapTarget, len(derived))
	for _, d := range derived {
		derivedBySig[sig(d)] = append(derivedBySig[sig(d)], d)
	}

	overrides := RecipeShapeOverrides{
		RuntimeHostnameByOriginal: map[string]string{},
		ManagedResolutionByHost:   map[string]string{},
		DevOnly:                   devOnly,
	}
	derivedHosts := derivedManagedHostSet(derived)

	// The agent may submit a PARTIAL plan — only the targets it wants to rename
	// / flip-EXISTS. Unmatched derived targets simply derive unchanged (the
	// plan stays complete); only a submitted target the recipe has no slot for,
	// or a managed rename, is an error.
	for _, s := range submitted {
		key := sig(s)
		bucket := derivedBySig[key]
		if len(bucket) == 0 {
			return RecipeShapeOverrides{}, fmt.Errorf(
				"%w: submitted target %q (%s) does not match any runtime the recipe derives — the recipe owns type/mode/pairing; rename a colliding hostname in place, don't add or retype targets. Derived shape: %s",
				ErrRecipePlanMismatch, s.Runtime.DevHostname, s.Runtime.Type, describeDerivedShape(derived))
		}
		// Prefer an identity match (submitted hostname == a recipe original):
		// unambiguous, the common "keep this one, rename that one" case. With
		// no identity match, a single-element bucket is the rename target; a
		// multi-element bucket (two same-signature runtimes — none in the
		// corpus today) is genuinely ambiguous → reject rather than guess.
		idx := 0
		identity := false
		for i, d := range bucket {
			if s.Runtime.DevHostname == d.Runtime.DevHostname {
				idx, identity = i, true
				break
			}
		}
		if !identity && len(bucket) > 1 {
			return RecipeShapeOverrides{}, fmt.Errorf(
				"%w: submitted target %q is ambiguous — the recipe has %d %s runtimes; submit the recipe's original hostname (rename in place) so the change maps unambiguously. Derived shape: %s",
				ErrRecipePlanMismatch, s.Runtime.DevHostname, len(bucket), key, describeDerivedShape(derived))
		}
		d := bucket[idx]
		derivedBySig[key] = append(bucket[:idx:idx], bucket[idx+1:]...) // consume — reorder-safe

		// Runtime rename: the derived hostname IS the recipe's original
		// (DeriveRecipePlan with empty overrides uses original hostnames).
		if s.Runtime.DevHostname != "" && s.Runtime.DevHostname != d.Runtime.DevHostname {
			overrides.RuntimeHostnameByOriginal[d.Runtime.DevHostname] = s.Runtime.DevHostname
		}
		if d.Runtime.ExplicitStage != "" && s.Runtime.ExplicitStage != "" && s.Runtime.ExplicitStage != d.Runtime.ExplicitStage {
			overrides.RuntimeHostnameByOriginal[d.Runtime.ExplicitStage] = s.Runtime.ExplicitStage
		}

		// §8 O3 PA-6: publicAccess=none drops enableSubdomainAccess from the
		// import yaml (RewriteRecipeImportYAMLFromShape reads this map).
		// Keyed by the recipe's ORIGINAL hostnames (matches setPlanPublicAccess
		// in bootstrap_outputs.go, which stamps ServiceMeta.PublicAccess for
		// BOTH halves of a target from one RuntimeTarget.PublicAccess value) —
		// both the dev half and, when present, the stage half.
		if s.Runtime.PublicAccess == string(topology.PublicAccessNone) {
			if overrides.PublicAccessNoneHosts == nil {
				overrides.PublicAccessNoneHosts = map[string]bool{}
			}
			overrides.PublicAccessNoneHosts[d.Runtime.DevHostname] = true
			if d.Runtime.ExplicitStage != "" {
				overrides.PublicAccessNoneHosts[d.Runtime.ExplicitStage] = true
			}
		}

		// Managed EXISTS flips — matched by hostname identity (managed
		// hostnames are fixed). A submitted managed hostname not in the
		// recipe is a rename attempt → reject. EqualFold: resolution
		// normalization runs in validation, AFTER reconcile, so accept a
		// lowercased "exists" here too.
		for _, dep := range s.Dependencies {
			if !derivedHosts[dep.Hostname] {
				return RecipeShapeOverrides{}, fmt.Errorf(
					"%w: submitted dependency %q is not a managed service the recipe declares — managed hostnames back ${%s_*} env refs and cannot be renamed; keep the recipe's hostname. Derived shape: %s",
					ErrRecipePlanMismatch, dep.Hostname, dep.Hostname, describeDerivedShape(derived))
			}
			if strings.EqualFold(dep.Resolution, ResolutionExists) {
				overrides.ManagedResolutionByHost[dep.Hostname] = ResolutionExists
			}
		}
	}

	if len(overrides.RuntimeHostnameByOriginal) == 0 {
		overrides.RuntimeHostnameByOriginal = nil
	}
	if len(overrides.ManagedResolutionByHost) == 0 {
		overrides.ManagedResolutionByHost = nil
	}
	return overrides, nil
}

// derivedManagedHostSet collects every managed-dep hostname across the derived
// targets so reconcile can reject a managed rename (unknown hostname).
func derivedManagedHostSet(derived []BootstrapTarget) map[string]bool {
	set := map[string]bool{}
	for _, t := range derived {
		for _, d := range t.Dependencies {
			set[d.Hostname] = true
		}
	}
	return set
}

// describeDerivedShape renders the derived plan as a compact one-line summary
// for reconcile-rejection diagnostics (so the agent sees the shape it must
// match): "appdev→appstage (php-nginx@8.4, standard); workerstage (php-nginx@8.4, simple)".
func describeDerivedShape(derived []BootstrapTarget) string {
	parts := make([]string, 0, len(derived))
	for _, t := range derived {
		host := t.Runtime.DevHostname
		if t.Runtime.ExplicitStage != "" {
			host += "→" + t.Runtime.ExplicitStage
		}
		parts = append(parts, fmt.Sprintf("%s (%s, %s)", host, t.Runtime.Type, t.Runtime.EffectiveMode()))
	}
	return strings.Join(parts, "; ")
}

// DeriveRecipePlan builds the bootstrap plan directly from the recipe import
// shape (the owner) plus explicit user overrides — the agent authors nothing
// in the happy path, mirroring the adopt route (InferServicePairing). EVERY
// runtime in the recipe becomes a declared target that earns a ServiceMeta;
// this is what stops a recipe runtime from being provisioned-but-untracked (R3).
//
// Runtimes are grouped by buildFromGit repo — one repo is one app codebase, and
// its dev/stage halves are one deployable. Per group:
//   - dev + stage(s) (non-worker) → ONE standard target; every further stage
//     of the same repo joins the pair as another stage (one per part of the
//     app). StageType is set when the stages share a type different from the
//     dev half (cross-type pair). dev-only → dev mode; stage-only → simple mode.
//   - each zeropsSetup:worker → a standalone simple target (its own ServiceMeta;
//     ServesHTTP=false is stamped at provision from the shape).
//
// Multi-repo recipes (zerops-showcase: a bun app repo + a python worker repo)
// therefore yield one target per repo, so the second pair is no longer dropped.
//
// Managed deps → CREATE deps (or EXISTS via override) attached to the PRIMARY
// app target only (the first repo's app target). Unlike adopt's shared
// EXISTS-on-both-halves (adopt.go), recipe managed deps are CREATE and must be
// created exactly once; every other runtime reaches them via ${host_*} env
// refs, not its own plan dep.
//
// Returns an error when the shape has no derivable runtime (managed-only).
func DeriveRecipePlan(shape RecipeImportShape, overrides RecipeShapeOverrides) ([]BootstrapTarget, error) {
	hostOf := func(original string) string {
		if overrides.RuntimeHostnameByOriginal != nil {
			if h, ok := overrides.RuntimeHostnameByOriginal[original]; ok && h != "" {
				return h
			}
		}
		return original
	}

	// repoGroup collects the runtimes that share one buildFromGit repo, in
	// first-seen order, splitting them into the dev/stage app pair + workers.
	type repoGroup struct {
		dev     *RecipeRuntimeShape
		stages  []RecipeRuntimeShape
		workers []RecipeRuntimeShape
	}
	var order []string
	groups := map[string]*repoGroup{}
	for i := range shape.Runtimes {
		r := &shape.Runtimes[i]
		key := r.BuildFromGit
		if key == "" {
			key = r.Hostname // no repo (rare) → its own group, never merged
		}
		g := groups[key]
		if g == nil {
			g = &repoGroup{}
			groups[key] = g
			order = append(order, key)
		}
		switch {
		case r.IsWorker:
			g.workers = append(g.workers, *r)
		case r.RoleKind == RecipeRuntimeRoleDev && g.dev == nil:
			g.dev = r
		case r.RoleKind == RecipeRuntimeRoleStage:
			g.stages = append(g.stages, *r)
		default:
			// Extra dev beyond the first in one repo (not present in any
			// current recipe). Treat as a standalone runtime rather than
			// silently drop it — completeness is the invariant R3 protects.
			g.workers = append(g.workers, *r)
		}
	}

	deps := deriveManagedDeps(shape, overrides)
	depsAssigned := false

	var targets []BootstrapTarget
	for _, key := range order {
		g := groups[key]
		if overrides.DevOnly {
			// Dev-only narrowing: keep ONLY the dev half as a PlanModeDev target
			// (no promote target); drop the stage half + workers (no paid stage
			// provisioned). Managed deps still attach to the first dev target.
			// A group with no dev half contributes nothing — CanNarrowRecipeDevOnly
			// gates this to standard recipes upstream, so at least one dev survives.
			if g.dev != nil {
				t := BootstrapTarget{Runtime: RuntimeTarget{
					DevHostname:      hostOf(g.dev.Hostname),
					Type:             g.dev.Type,
					BootstrapMode:    topology.PlanModeDev,
					BuildFromGit:     g.dev.BuildFromGit,
					ServesHTTP:       servesHTTPPtr(*g.dev),
					PrimarySetupName: g.dev.ZeropsSetup,
				}}
				if !depsAssigned {
					t.Dependencies = deps
					depsAssigned = true
				}
				targets = append(targets, t)
			}
			continue
		}
		switch {
		case g.dev != nil && len(g.stages) > 0:
			rt := RuntimeTarget{
				DevHostname:      hostOf(g.dev.Hostname),
				Type:             g.dev.Type,
				BootstrapMode:    topology.PlanModeStandard,
				BuildFromGit:     g.dev.BuildFromGit,
				ServesHTTP:       servesHTTPPtr(*g.dev),
				PrimarySetupName: g.dev.ZeropsSetup,
				StageType:        sharedStageType(g.dev.Type, g.stages),
			}
			// A one-stage pair keeps today's stageHostname/stageSetupName
			// spelling; a pair with more stages lists them all.
			if len(g.stages) == 1 {
				rt.ExplicitStage = hostOf(g.stages[0].Hostname)
				rt.StageSetupName = g.stages[0].ZeropsSetup
			} else {
				for _, st := range g.stages {
					rt.Stages = append(rt.Stages, topology.StageRef{Hostname: hostOf(st.Hostname), SetupName: st.ZeropsSetup})
				}
			}
			t := BootstrapTarget{Runtime: rt}
			if !depsAssigned {
				t.Dependencies = deps
				depsAssigned = true
			}
			targets = append(targets, t)
		case g.dev != nil:
			t := BootstrapTarget{Runtime: RuntimeTarget{DevHostname: hostOf(g.dev.Hostname), Type: g.dev.Type, BootstrapMode: topology.PlanModeDev, BuildFromGit: g.dev.BuildFromGit, ServesHTTP: servesHTTPPtr(*g.dev), PrimarySetupName: g.dev.ZeropsSetup}}
			if !depsAssigned {
				t.Dependencies = deps
				depsAssigned = true
			}
			targets = append(targets, t)
		case len(g.stages) > 0:
			// No dev half to pair with: every stage is a simple runtime.
			for _, st := range g.stages {
				t := BootstrapTarget{Runtime: RuntimeTarget{DevHostname: hostOf(st.Hostname), Type: st.Type, BootstrapMode: topology.PlanModeSimple, BuildFromGit: st.BuildFromGit, ServesHTTP: servesHTTPPtr(st), PrimarySetupName: st.ZeropsSetup}}
				if !depsAssigned {
					t.Dependencies = deps
					depsAssigned = true
				}
				targets = append(targets, t)
			}
		}
		for _, w := range g.workers {
			targets = append(targets, BootstrapTarget{
				Runtime: RuntimeTarget{DevHostname: hostOf(w.Hostname), Type: w.Type, BootstrapMode: topology.PlanModeSimple, BuildFromGit: w.BuildFromGit, ServesHTTP: servesHTTPPtr(w), PrimarySetupName: w.ZeropsSetup},
			})
		}
	}

	if len(targets) == 0 {
		return nil, fmt.Errorf("recipe import shape has no runtime services to derive a plan from")
	}

	return targets, nil
}

// sharedStageType is the pair's StageType: the type every stage shares when
// it differs from the dev half's (a cross-type pair), else empty.
func sharedStageType(devType string, stages []RecipeRuntimeShape) string {
	stageType := stages[0].Type
	for _, st := range stages[1:] {
		if !topology.TypesAreEquivalent(st.Type, stageType) {
			return ""
		}
	}
	if topology.TypesAreEquivalent(devType, stageType) {
		return ""
	}
	return stageType
}

// servesHTTPPtr returns the ServesHTTP hint for a derived runtime target.
//
// Only the WORKER case is stamped (false): a zeropsSetup:worker is a curated
// certainty the live port signal might not reveal before the first deploy, so
// the meta carries it early and verify skips http_root immediately.
//
// HTTP runtimes return nil (unknown) ON PURPOSE — verify's classifyRuntime then
// uses the UNIVERSAL signal (the service's actual HTTP ports, len(svc.Ports)>0)
// rather than a speculative true. A speculative true would OVERRIDE that signal
// and mis-classify a genuine non-HTTP service the worker-convention doesn't tag
// (e.g. zerops-showcase's python worker, authored as a prod pair, not
// zeropsSetup:worker) — the port fallback catches those correctly.
func servesHTTPPtr(r RecipeRuntimeShape) *bool {
	if r.IsWorker {
		f := false
		return &f
	}
	return nil
}

// deriveManagedDeps maps the recipe shape's managed deps to plan Dependencies,
// defaulting to CREATE (the recipe provisions them) unless an override flips a
// hostname to EXISTS (the service already exists — collision recovery).
func deriveManagedDeps(shape RecipeImportShape, overrides RecipeShapeOverrides) []Dependency {
	if len(shape.ManagedDeps) == 0 {
		return nil
	}
	deps := make([]Dependency, 0, len(shape.ManagedDeps))
	for _, m := range shape.ManagedDeps {
		res := ResolutionCreate
		if overrides.ManagedResolutionByHost != nil {
			if r, ok := overrides.ManagedResolutionByHost[m.Hostname]; ok && r != "" {
				res = r
			}
		}
		deps = append(deps, Dependency{Hostname: m.Hostname, Type: m.Type, Mode: m.Mode, Resolution: res})
	}
	return deps
}

// (ValidateBootstrapRecipeMode deleted in R3-P4.2: the recipe plan is now
// DERIVED from the recipe shape, so its mode cannot deviate from the recipe —
// there is no agent-authored mode to validate. It was the mode half of the
// slot-matcher pre-flight that rejected simple/cross-type recipes.)
