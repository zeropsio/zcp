package bundle

import (
	"cmp"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/recipe"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/topology"
)

// The group-wide export: the whole app of one group, as the three tiers a
// published Zerops recipe is made of (guide 2.2 / A2, D12, D13).
//
// # Why this is not BuildExport and not BuildLaunch
//
// BuildExport packages ONE runtime building from its own origin — a
// single-repo snapshot. BuildLaunch composes N runtimes but for the platform's
// launch-production path, which is pipeline-first and therefore emits no
// `buildFromGit` and no `zeropsSetup` at all (the import API rejects
// `zeropsSetup` without a repo, and the platform's credential-less clone
// cannot read a private one).
//
// A recipe file is neither. It is a DOCUMENT in the group repo, read by the
// app and converted before it ever reaches the import API: guide 4.3 turns
// every `buildFromGit` + `zeropsSetup` into `startWithoutCode` and keeps the
// source map, so a Mate joining from the recipe knows which repository each
// runtime is built from (2.4). Dropping the pair here would throw away the
// only record of that mapping — which is exactly what the recipe exists to
// carry. So this composer emits the pair on every tier and leaves the
// pipeline-first transform to the reader.
//
// What it does take from BuildLaunch is the production TRANSFORM: the mode
// suffix stripped off each pair (`apidev`/`apistage` → `api`), the HA floor on
// containers, DEDICATED CPU, HA-promoted managed deps. Stage and Small
// Production run the same transform under two policies — a stage is the shape
// a person shows a client (guide 5.2/D16), so it keeps the single-node,
// SHARED, one-container form and production takes the floor of two.
//
// The project's variables and each runtime's own go into every tier, and a
// secret's value into none: the composer runs unattended, so it decides each
// variable itself (recipeSecret, group_env.go) — config as written, a secret
// as a generator every environment the tier creates expands for itself.

// GroupRuntime is one runtime of the group's app as the Mate's project holds
// it: a pair built from one service repository — one dev half and its
// stages, each stage a part of the app (spec-mate §2.8a.4). A monorepo whose
// every part has its own dev pool is one pair per part, all on one
// repository: each pool keys the pair of its part's stage.
type GroupRuntime struct {
	// DevHostname is the pair's dev half — the hostname the AI Agent tier
	// keeps: a dev service, or the part's dev pool.
	DevHostname string
	// DevPool marks a dev half that is a dev pool (swarm@1): the AI Agent
	// tier writes it as zcp imports a part's pool — no build and no setup
	// (its first image is deployed by the Mate's stand-up, never by an
	// import), no container until a lease asks, its own scale and service
	// variables — and nothing of it is typed, scaled or named after it: its
	// parts take their stages'.
	DevPool bool
	// Stages are the pair's stages in ServiceMeta.Stages order, none for a
	// mode that has no stage. They exist under their own hostnames only on
	// the AI Agent tier: the group's own stage is a different project
	// entirely (D12/D16), where each is one runtime of its part.
	Stages []GroupStage
	// ServiceType is the dev half's platform type tag, e.g. "nodejs@22" —
	// "swarm@1" for a dev pool. A part is typed by its own stage
	// (groupPartFacts), never by this unless it is the dev half's own.
	ServiceType string
	// RepoURL is the pair's repository in HQ, the address its buildFromGit
	// names (hq.RepoURLAt).
	RepoURL string
	// SetupName is the `setup:` block the dev half resolves at build time.
	SetupName string
	// ZeropsYAMLBody is the pair's zerops.yaml: it verifies the named setups
	// and names a lone stage's when no deploy recorded it.
	ZeropsYAMLBody string
	// ServiceEnvs is the dev half's user-set service variables, written as
	// its `vault:` — config as written, secrets generated (recipeSecret).
	ServiceEnvs []ProjectEnvVar
	// Scaling is the live autoscaling shape. The AI Agent tier reproduces it
	// verbatim; the two transformed tiers reflect it and then apply their
	// policy floors.
	Scaling *Scaling
	// SubdomainEnabled mirrors the pair's public access. A recipe whose app
	// is unreachable is not a recipe, so it is carried on every tier rather
	// than stripped the way launch-production strips it.
	SubdomainEnabled bool
	// SubdomainClosed: the dev half is kept closed on purpose, which every
	// entry that stands for it says (enableSubdomainAccess: false).
	SubdomainClosed bool
}

// GroupStage is one stage of a pair: a part of the app, which a group
// environment runs as one runtime building the stage's setup.
type GroupStage struct {
	Hostname string
	// ServiceType is the stage's own platform type as the live project runs
	// it, "" when the stage was not read (it does not run). Set, the stage's
	// Scaling is its own too; unset, the part is typed by its setup's run.base
	// and a dev service's scale stands in (groupPartFacts).
	ServiceType string
	// Scaling is the stage's live autoscaling shape, nil when unread.
	Scaling *Scaling
	// SubdomainEnabled says a tier opens the part to the internet, whether or
	// not the stage runs.
	SubdomainEnabled bool
	// SubdomainClosed says the part is kept closed on purpose: it serves HTTP
	// and its recorded access is none.
	SubdomainClosed bool
	// SetupName is the setup the stage builds, as zcp recorded it. Empty on a
	// pair's only stage is resolved from ZeropsYAMLBody (groupStageSetup) —
	// never taken from the dev half's on a guess; empty on one of several
	// stages withholds the tiers that need it.
	SetupName string
	// ServiceEnvs is the stage's user-set service variables. The AI Agent
	// tier's stage carries them, and so does its part's runtime in every
	// group environment, which runs what the stage runs; a pair with no stage
	// gives its dev half's. A hand-over adds the dev half's it lacks
	// (GroupRecipeInputs.DevValues).
	ServiceEnvs []ProjectEnvVar
}

// HeldRuntime is a runtime a group tier on main already carries: the part it
// builds — its repository and setup — under the hostname the tier gave it
// when the part first entered it. The tier holds that name; the composer
// reads it back and never derives it again.
type HeldRuntime struct {
	Hostname  string
	RepoURL   string
	SetupName string
}

// GroupRecipeInputs is the whole group's app in one value.
type GroupRecipeInputs struct {
	// Name is the recipe's identity in a deploy link — the group's slug.
	Name string
	// Title heads the top-level README; Name when empty.
	Title string
	// Intro is the paragraph the recipe pages lift out of that README.
	Intro string
	// MateProjectName is the name of the Mate's OWN project — the AI Agent
	// tier re-creates it, so it carries its name rather than the group's.
	MateProjectName string
	// MateProjectID is the Mate's own project id: every tier carries it in
	// zcp's mark (StampTier), which tells a tier zcp composed from this Mate
	// and nobody changed since from one a person or another Mate wrote. ""
	// writes no mark.
	MateProjectID string
	// MateSubdomainHost is the Mate's own project's subdomain host as the
	// platform names it (`a001.prg1.zerops.app`, or its first label alone):
	// every public address of one of its services is
	// `<hostname>-<first label>[-<port>].<region>.zerops.app`. "" names none.
	MateSubdomainHost string
	// MateOnly is the person's choice of what serves only this Mate, by
	// hostname — a utility, or a stage of a pair by the Mate's hostname:
	// true keeps it on the AI Agent tier, with a volume only it uses; false
	// carries it in every tier. Either wins over zcp's own rules (the
	// address rule, the dev tooling); a hostname it does not name is left to
	// them.
	MateOnly map[string]bool
	// DevValues also gives each stage the values its pair's dev half holds
	// and it lacks (carryDevValues): a hand-over's composition, whose Draft
	// takes of them what its code names.
	DevValues bool
	Runtimes  []GroupRuntime
	// DraftParts are the parts a Draft adds and main does not know yet, which
	// no tier carries: a value naming one is still written with the name it
	// gets there.
	DraftParts      []DraftPart
	ManagedServices []ManagedServiceEntry
	// ProjectEnvs is the project's user-set variables, the platform's own and
	// the control plane's already left out: every tier carries them in the
	// project's `vault:`, config as written, secrets generated (recipeSecret).
	ProjectEnvs []ProjectEnvVar
	// CorePackage is the project's live core package. Every tier's project
	// carries a LIGHT or a SERIOUS; anything else is left to the platform's
	// default.
	CorePackage string
	// Utilities are the runtimes the project builds from a public repository
	// and no pair — a mailpit, an adminer.
	Utilities []GroupUtility
	// Boxes are the Zerops Boxes the project runs (GroupBox).
	Boxes []GroupBox
	// ProjectHostnames are the hostnames of every service the Mate's project
	// runs — carried by the recipe or not: what a tier's runtimes may read.
	// A setup a tier builds that reads one the tier does not carry refuses
	// the recipe (groupTierClosure); none names nothing to refuse.
	ProjectHostnames []string
	// NameGaps composes every tier and names such a read (recipe.Layout.Gaps)
	// instead of refusing the recipe or holding a tier back: the composition
	// of a plan's new parts and of a hand-over, which nothing here may block
	// for a read another part makes.
	NameGaps bool
	// HAIncapable names the managed services whose type the platform ships no
	// `:ha` variant of: the tier that promotes the rest keeps them single-node.
	HAIncapable []string
	// Held is what the group tiers on main already carry (HeldRuntimes): a
	// part a tier holds keeps the hostname the tier gave it.
	Held []HeldRuntime
	// ReleasedHosts are the services Small Production on main already
	// carries. HQ's release review judges a service's code only where a
	// release creates it, so the tier keeps a utility it carries as written,
	// whatever it is built from: production may run it already.
	ReleasedHosts []string
	// OtherMates are the services other Mates of the application run, as main
	// tells them, and MainTiers what each tier on main lists, by its import
	// file (groupPlan.serviceIn).
	OtherMates []string
	MainTiers  map[string][]string
	// ImportServiceTypes are the service types the published import schema
	// lists: a stage that does not run is typed by its setup's run.base in
	// the spelling an import creates it with (stageTypeOfRunBase). None
	// keeps the run.base as written.
	ImportServiceTypes []string
}

// GroupUtility is a runtime the project builds from a public repository and
// no pair: a utility such as mailpit, which no Mate develops. Every tier
// writes it as the project runs it — its own hostname, its public build, its
// own scale — with no tier's transform: there is no pair to promote and no
// service repository to name.
type GroupUtility struct {
	Hostname    string
	ServiceType string
	// BuildFromGit is the public repository its active version was built
	// from. The tiers carry its repository alone; a URL that carries a user
	// names a private one, and the tiers name no build for it.
	BuildFromGit string
	// SetupName is the setup its build named; empty lets the platform build
	// the setup named after the hostname, as an import that named none did.
	SetupName        string
	SubdomainEnabled bool
	Scaling          *Scaling
	// ServiceEnvs is its user-set service variables (recipeSecret).
	ServiceEnvs []ProjectEnvVar
	// AppBuild is how a release builds it when its build is one of the
	// application's repositories — by the address HQ serves it at or the
	// origin HQ follows or mirrors for it; nil for any other repository.
	AppBuild *UtilityAppBuild
}

// UtilityAppBuild is a utility built from one of the application's
// repositories as Small Production writes it: the repository at the address
// HQ serves it to build from (hq.RepoURLAt), which a release pins, the setup
// its build names (the setup named after its hostname where it named none,
// as the platform built it), and main's zerops.yaml there ("" when main holds
// none), which must declare that setup.
type UtilityAppBuild struct {
	RepoURL        string
	Setup          string
	MainZeropsYAML string
}

// GroupBox is a Zerops Box the project runs (topology.IsSandboxType):
// infrastructure an app uses, never a part of it. A tier carries it where a
// runtime the tier carries reads it, and no tier carries one nothing reads —
// an agent's own Box is no part of the app.
type GroupBox struct {
	Hostname    string
	ServiceType string
	// SubdomainEnabled mirrors the Box's public access, which its sandboxes'
	// port URLs need.
	SubdomainEnabled bool
}

// groupTierPolicy is one tier's decision set. A tier is a decision, never an
// observation (see the package doc of internal/recipe), so every difference
// between the three is a field here rather than a branch in the composer.
type groupTierPolicy struct {
	index int
	title string
	slug  string
	// summary is the sentence the recipe page lifts for this tier.
	summary string
	// pairs emits both halves of every pair under their own hostnames. Only
	// the AI Agent tier does: it re-creates a Mate's project (D12).
	pairs bool
	// promoteHA resolves every HA-capable managed dep to its `:ha` variant.
	promoteHA bool
	// minContainers is the floor applied to the reflected source count.
	minContainers int
	// cpuMode overrides the reflected source mode when non-empty.
	cpuMode string
	// projectSuffix is appended to the group's name for the tier's project;
	// the AI Agent tier uses MateProjectName instead and leaves it empty.
	projectSuffix string
	// released is the tier HQ's release review creates production from: a
	// service it carries is managed, without code, or built from one of the
	// application's own repositories in HQ, which a release pins
	// (releasedTierSources); nothing else is ever written into it.
	released bool
}

// groupTiers is the published set, in the order and with the numbering the
// recipe layout already uses. Numbers 1 and 2 are the CDE tiers upstream
// recipes carry and a Mate has nothing to say about, so they are absent
// rather than renumbered — the number is part of the directory name.
var groupTiers = []groupTierPolicy{
	{
		index: 0, title: "AI Agent", slug: "ai-agent",
		summary: "The project a Zerops Mate works in: every part as its dev pool or dev service and its stage, with the services they share.",
		pairs:   true, minContainers: 0,
	},
	{
		index: 3, title: "Stage", slug: "stage",
		summary:       "One shared environment per group, fed by a branch — the shape a person shows a client.",
		minContainers: 1, cpuMode: "SHARED", projectSuffix: "stage",
	},
	{
		index: 4, title: "Small Production", slug: "small-production",
		summary:       "Production: every runtime replicated, every managed service highly available, shared CPU.",
		promoteHA:     true,
		minContainers: runtimeProductionMinContainers, cpuMode: runtimeProductionCPUMode,
		projectSuffix: "production", released: true,
	},
}

// importPath is the tier's import file in the recipe repository.
func (p groupTierPolicy) importPath() string {
	return recipe.Tier{Index: p.index, Title: p.title}.ImportPath()
}

// checkGroupRuntimes refuses runtimes, sorted by dev hostname, that lack
// what a tier entry is written from or name one dev half twice — a part
// keyed twice composes as neither, and every tier would lose it.
func checkGroupRuntimes(name string, runtimes []GroupRuntime) error {
	for i, r := range runtimes {
		switch {
		case i > 0 && r.DevHostname == runtimes[i-1].DevHostname:
			return fmt.Errorf("group recipe %q: runtime %q named twice", name, r.DevHostname)
		case strings.TrimSpace(r.DevHostname) == "":
			return fmt.Errorf("group recipe %q: runtime[%d]: DevHostname required", name, i)
		case strings.TrimSpace(r.ServiceType) == "":
			return fmt.Errorf("group recipe %q: runtime %q: ServiceType required", name, r.DevHostname)
		case strings.TrimSpace(r.RepoURL) == "":
			return fmt.Errorf("group recipe %q: runtime %q: RepoURL required (the pair's repository in HQ)", name, r.DevHostname)
		case strings.TrimSpace(r.SetupName) == "":
			return fmt.Errorf("group recipe %q: runtime %q: SetupName required", name, r.DevHostname)
		}
	}
	return nil
}

// BuildGroupRecipe composes the group's whole app into the published recipe
// layout. Pure composition — no I/O; the caller writes the files (A2's pull
// request) and owns where they land.
//
// Deterministic by construction: runtimes and managed services are sorted, and
// the same project always composes to the same bytes. The pull request this
// feeds is updated on every service change, so a composer that reordered a map
// would commit noise on every pass and make the diff worthless.
//
// Nothing here is fatal that a reconcile could not act on. An unreadable
// scaling shape, a reference cycle, a managed type with no HA variant — each
// is a warning against a tier that still composes, because this runs
// unattended with nobody to ask. The one thing never guessed is what a
// stage-shaped entry builds: a tier is withheld when nothing names the stage
// setup or the parsed zerops.yaml does not declare its recorded setup. A
// recipe with no tier left is an error the reconcile reports and retries — a tier that
// lands on the group repo stays there, so an absent one is proposed later
// and a wrong one never heals. So is a tier that reads a service it does not
// carry, which refuses the whole recipe as a *TierClosureError, or is named
// where the caller asks for that (GroupRecipeInputs.NameGaps).
func BuildGroupRecipe(inputs GroupRecipeInputs) (recipe.Layout, []string, error) {
	if strings.TrimSpace(inputs.Name) == "" {
		return recipe.Layout{}, nil, fmt.Errorf("group recipe: Name required (the group's slug)")
	}
	if len(inputs.Runtimes) == 0 {
		return recipe.Layout{}, nil, fmt.Errorf("group recipe %q: at least one runtime required", inputs.Name)
	}
	runtimes := append([]GroupRuntime(nil), inputs.Runtimes...)
	sort.SliceStable(runtimes, func(i, j int) bool { return runtimes[i].DevHostname < runtimes[j].DevHostname })
	if err := checkGroupRuntimes(inputs.Name, runtimes); err != nil {
		return recipe.Layout{}, nil, err
	}

	managed := dedupeManagedByHostname(inputs.ManagedServices)
	sort.SliceStable(managed, func(i, j int) bool { return managed[i].Hostname < managed[j].Hostname })

	parts := make(map[string][]groupPart, len(runtimes))
	unresolved := map[string]string{}
	undeclared := map[string]bool{}
	var frameWarnings []string
	for _, r := range runtimes {
		setups, why := groupPartSetups(r)
		if why != "" {
			unresolved[r.DevHostname] = why
			continue
		}
		why = groupUndeclaredStageSetup(r, setups)
		if why != "" {
			unresolved[r.DevHostname] = why
			undeclared[r.DevHostname] = true
			continue
		}
		var partWarnings []string
		parts[r.DevHostname], partWarnings = groupPartsOf(r, setups, inputs.ImportServiceTypes)
		frameWarnings = append(frameWarnings, partWarnings...)
	}
	// What serves only the Mate is the person's to say (MateOnly); where they
	// said nothing, a runtime whose own variables name the address of a
	// service no group environment runs — a dev half, the Mate's own
	// infrastructure, a utility already so wired — is the Mate's. A stage
	// that is gets no name in the group environments, a utility stays on the
	// AI Agent tier.
	mateLabel := mateSubdomainLabel(inputs.MateSubdomainHost)
	mateHosts := mateOwnHosts(inputs)
	utilityWires := wiredUtilities(inputs.Utilities, mateHosts, mateLabel, inputs.MateOnly)
	wiredStages, ruled, stageWarnings := markMateWiredStages(runtimes, parts, mateHosts, mateLabel, inputs.MateOnly)
	var devOnly []recipe.DevValue
	if inputs.DevValues {
		devOnly = carryDevValues(runtimes, parts, inputs.ProjectEnvs, mateHosts, mateLabel)
	}
	boxes, boxWarnings := groupBoxes(inputs.Boxes)
	// Every service the project runs is what a tier's runtimes may read: a
	// Box a tier carries where they read it, anything else it must carry
	// already (groupTierClosure).
	projectServices := map[string]bool{}
	for _, host := range append(boxHostnames(boxes), inputs.ProjectHostnames...) {
		if host = strings.TrimSpace(host); host != "" {
			projectServices[host] = true
		}
	}
	reader := newServiceReader(slices.Sorted(maps.Keys(projectServices)))
	// A public address of a service of the Mate's own project written out is
	// what every tier writes as the environment's own (tierAddresses).
	mate := mateAddressReader{label: mateLabel, hosts: mateServiceHosts(inputs, boxes)}
	nameWarnings := nameGroupParts(runtimes, parts, inputs.Held, managed, boxesAnyPartReads(reader, boxes, runtimes, parts, inputs.Utilities, mate))
	utilities, mateOnly, wired, utilityWarnings := groupUtilities(inputs.Utilities, runtimes, parts, utilityWires, inputs.MateOnly)
	for _, host := range wired {
		if !utilityWires[host].chosen {
			ruled = append(ruled, host)
		}
	}
	wired = append(wired, wiredStages...)
	sort.Strings(wired)
	utilityWarnings = append(utilityWarnings, stageWarnings...)
	utilityWarnings = append(utilityWarnings, markMateOwnVolumes(managed, runtimes, parts, utilities, inputs.ProjectEnvs, wired, mateOnly)...)
	// Where the address rule alone decided, the pass says so once: the
	// choice is the person's.
	if line := mateRuleLine(ruled); line != "" {
		utilityWarnings = append(utilityWarnings, line)
	}

	warnings := append([]string(nil), utilityWarnings...)
	warnings = append(warnings, boxWarnings...)
	warnings = append(warnings, frameWarnings...)
	warnings = append(warnings, groupStoragePolicyWarnings(managed)...)
	warnings = append(warnings, groupSetupWarnings(runtimes)...)
	warnings = append(warnings, nameWarnings...)
	ranking, priorityWarnings := rankGroupApps(groupApps(runtimes, parts, utilities), inputs.ProjectEnvs)
	warnings = append(warnings, priorityWarnings...)
	haIncapable := make(map[string]bool, len(inputs.HAIncapable))
	for _, host := range inputs.HAIncapable {
		haIncapable[host] = true
	}
	renames := pairRenames(runtimes, parts)
	otherMates := inputs.runElsewhere()
	addDraftRenames(renames, slices.Concat(inputs.DraftParts, inputs.promotedElsewhere(otherMates)), groupEnvironmentHosts(parts, managed, utilities, boxes))
	plan := groupPlan{
		inputs: inputs, runtimes: runtimes, utilities: utilities, mateOnly: mateOnly,
		managed: managed, haIncapable: haIncapable, parts: parts, ranking: ranking,
		promoter: newPairPromoter(renames),
		boxes:    boxes, reader: reader, projectServices: projectServices,
		mate: mate, releasedHosts: hostSet(inputs.ReleasedHosts), otherMates: otherMates,
	}

	layout := recipe.Layout{
		Name:  inputs.Name,
		Title: firstNonBlank(inputs.Title, inputs.Name),
		Intro: inputs.Intro,

		DevOnly: devOnly,
	}
	withheld := map[string][]string{}
	carriedBoxes := map[string]bool{}
	var gaps []recipe.Gap
	var kept []keptAddress
	var notes []orderNote
	for _, policy := range groupTiers {
		if blockers := groupTierBlockers(runtimes, policy, unresolved); len(blockers) > 0 {
			for _, host := range blockers {
				withheld[host] = append(withheld[host], policy.title)
			}
			continue
		}
		tier, err := composeGroupTierYAML(plan, policy)
		if err != nil {
			return recipe.Layout{}, nil, fmt.Errorf("group recipe %q: tier %q: %w", inputs.Name, policy.title, err)
		}
		if len(tier.heldBack) > 0 && !inputs.NameGaps {
			layout.HeldBack = append(layout.HeldBack, recipe.HeldTier{Title: policy.title, Why: plan.groupHeldBackWhy(tier)})
			continue
		}
		body, err := plan.tierBody(policy, tier)
		if err != nil {
			return recipe.Layout{}, nil, fmt.Errorf("group recipe %q: tier %q: %w", inputs.Name, policy.title, err)
		}
		warnings = append(warnings, tier.warnings...)
		for _, host := range tier.boxes {
			carriedBoxes[host] = true
		}
		gaps = append(gaps, plan.tierGaps(policy, slices.Concat(tier.unclosed, tier.heldBack))...)
		kept = append(kept, tier.kept...)
		notes = append(notes, tier.notes...)
		layout.Tiers = append(layout.Tiers, recipe.Tier{
			Index:      policy.index,
			Title:      policy.title,
			Slug:       policy.slug,
			ImportYAML: body,
			Summary:    policy.summary,
			Hostnames:  tier.hosts,
			LeftOut:    tier.leftOut,
			ToSet:      tier.toSet,
			Links:      tier.links,
			Without:    tier.without,
		})
	}

	if len(gaps) > 0 && !inputs.NameGaps {
		return recipe.Layout{}, nil, closureRefusal(inputs.Name, gaps)
	}
	layout.Gaps = gaps

	var reasons []string
	for _, r := range runtimes {
		if titles := withheld[r.DevHostname]; len(titles) > 0 {
			reasons = append(reasons, groupSetupWithheldReason(r, titles, unresolved[r.DevHostname], undeclared[r.DevHostname]))
		}
	}
	if len(layout.Tiers) == 0 {
		return recipe.Layout{}, nil, fmt.Errorf("group recipe %q: no tier composes: %s", inputs.Name, strings.Join(reasons, "; "))
	}
	warnings = append(warnings, groupBoxWarnings(boxes, carriedBoxes)...)
	warnings = append(warnings, keptAddressWarnings(kept)...)
	warnings = append(warnings, orderNoteWarnings(notes)...)
	return layout, append(warnings, reasons...), nil
}

// groupPart is one part of a pair: the stage that runs it in the Mate's
// project ("" for a pair with none), the setup it builds there, the setup a
// group environment builds (groupEnvironmentSetup: the stage's own, or the
// setup Mate's preview variant extends), the variables its runtime carries,
// what its runtime is (facts: its type, scale and access, from its own
// stage), and the hostname a group environment runs it under — "" while it
// has none it can use (nameGroupParts), no type (facts.serviceType ""), or
// its stage is wired to the Mate (mateWired: markMateWiredStages), which
// only the AI Agent tier carries.
type groupPart struct {
	stage, setup, environmentSetup, hostname string
	envs                                     []ProjectEnvVar
	facts                                    entryFacts
	mateWired                                bool
	// leftOut is why the group environments leave the part out by zcp's own
	// rule — nothing types it, its name is taken or no hostname, or zcp's
	// address rule read it as the Mate's — "" when they carry it or the
	// person said it serves only this Mate (recipe.Tier.LeftOut).
	leftOut string
}

// entryFacts is what one runtime entry of a tier is: its platform type, its
// live scale and its public access — each read from the service the entry
// stands for.
type entryFacts struct {
	serviceType string
	scaling     *Scaling
	subdomain   bool
	// closed is GroupStage.SubdomainClosed, or a dev half's own.
	closed bool
}

// devHalfFacts are a dev service's own facts.
func devHalfFacts(r GroupRuntime) entryFacts {
	return entryFacts{serviceType: r.ServiceType, scaling: r.Scaling, subdomain: r.SubdomainEnabled, closed: r.SubdomainClosed}
}

// groupPartFacts is what a part's runtime is, from its own part: a stage the
// live project runs gives its own type, scale and access; a stage not read is
// typed by its setup's run.base as an import creates it (stageTypeOfRunBase),
// opened as GroupStage.SubdomainEnabled says, a dev service's scale standing
// in (a pool's is a pool's, never a part's). A pair with no stage runs its
// part on its dev service. why is non-empty when nothing types the part
// without a guess — a pool's stage that does not run and whose setup names no
// run.base — and the part is left out of every tier then; warning says a
// part typed after its dev service as the last resort.
func groupPartFacts(r GroupRuntime, stage *GroupStage, setup string, importTypes []string) (facts entryFacts, warning, why string) {
	if stage != nil && strings.TrimSpace(stage.ServiceType) != "" {
		return entryFacts{serviceType: stage.ServiceType, scaling: stage.Scaling, subdomain: stage.SubdomainEnabled, closed: stage.SubdomainClosed}, "", ""
	}
	if stage == nil && !r.DevPool {
		return devHalfFacts(r), "", ""
	}
	facts.subdomain = stage != nil && stage.SubdomainEnabled
	facts.closed = stage != nil && stage.SubdomainClosed
	if !r.DevPool {
		facts.scaling = r.Scaling
	}
	if base, runOS := setupRunBase(r.ZeropsYAMLBody, setup); base != "" {
		facts.serviceType = stageTypeOfRunBase(base, runOS, importTypes)
		return facts, "", ""
	}
	part := r.DevHostname
	if stage != nil {
		part = stage.Hostname
	}
	if !r.DevPool {
		facts.serviceType = r.ServiceType
		return facts, fmt.Sprintf("part %q of %q is typed %s, as its dev service: its stage does not run and its setup %q names no run.base", part, r.DevHostname, r.ServiceType, setup), ""
	}
	return entryFacts{}, "", fmt.Sprintf("part %q of %q is left out of every tier: its stage does not run and its setup %q names no run.base, so nothing types it — deploy the stage, or give the setup a run.base", part, r.DevHostname, setup)
}

// stageTypeOfRunBase is the type an import creates a stage of run.base with,
// as the import schema spells it (importTypes): a base that names its OS, or
// one listed as written (`static`), as it is; a bare base with a version
// (`static@1.0`, which no import accepts) on the OS the setup's deprecated
// run.os names, else on Alpine, or Ubuntu where Alpine lacks it — the
// platform's own choice for a new service (zerops.yaml `os`). A base none of
// those spell, or no list to read, keeps it as written, and the tier's
// validation names it.
func stageTypeOfRunBase(base, runOS string, importTypes []string) string {
	if topology.OSPrefix(base) != "" || len(importTypes) == 0 || slices.Contains(importTypes, base) {
		return base
	}
	oses := []string{"alpine", "ubuntu"}
	if named := strings.ToLower(strings.TrimSpace(runOS)); named != "" {
		oses = []string{named}
	}
	for _, osName := range oses {
		if typ := osName + "/" + base; slices.Contains(importTypes, typ) {
			return typ
		}
	}
	return base
}

// setupRunBase is the run.base a zerops.yaml's setup names — its own, else
// that of the one setup it extends — "" when neither names one or the body
// does not parse; runOS is the deprecated run.os beside that run.base.
func setupRunBase(body, setup string) (base, runOS string) {
	entries := zeropsYAMLSetupEntries(body)
	for seen := map[string]bool{}; setup != "" && !seen[setup] && (base == "" || runOS == ""); {
		seen[setup] = true
		entry, ok := entries[setup]
		if !ok {
			break
		}
		// Each field is the nearest setup's that declares it: a child's
		// run.os over a parent's run.base, as the platform merges them.
		if run, ok := entry["run"].(map[string]any); ok {
			if b, ok := run["base"].(string); ok && base == "" {
				base = strings.TrimSpace(b)
			}
			if o, ok := run["os"].(string); ok && runOS == "" {
				runOS = strings.TrimSpace(o)
			}
		}
		bases := yamlExtendsNames(entry["extends"])
		if len(bases) != 1 {
			break
		}
		setup = bases[0]
	}
	if base == "" {
		return "", ""
	}
	return base, runOS
}

// PublicBuildSetup picks the setup of a public repository's zerops.yaml that
// built a running service: the one named like its hostname, which the platform
// takes by itself, else the only one, else the only one whose run.base is the
// service's type. known is false where none of them tells it, or the body
// declares none.
func PublicBuildSetup(body, hostname, serviceType string) (setup string, declared []string, known bool) {
	declared, _ = setupNamesInZeropsYAML(body)
	if slices.Contains(declared, hostname) {
		return hostname, declared, true
	}
	if len(declared) == 1 {
		return declared[0], declared, true
	}
	var typed []string
	for _, name := range declared {
		if base, runOS := setupRunBase(body, name); runBaseIsType(base, runOS, serviceType) {
			typed = append(typed, name)
		}
	}
	if len(typed) != 1 {
		return "", declared, false
	}
	return typed[0], declared, true
}

// runBaseIsType reports whether a setup of run.base, and of the deprecated
// run.os, runs on a live service of serviceType, as the platform spells it: on
// the OS the setup names, any where it names none, and of its version, any
// where it names none — `static` runs on `alpine/static@1.0`.
func runBaseIsType(base, runOS, serviceType string) bool {
	bare := func(typ string) (osName, name, version string) {
		osName = topology.OSPrefix(typ)
		name, version, _ = strings.Cut(strings.TrimPrefix(typ, osName+"/"), "@")
		return osName, name, version
	}
	osName, name, version := bare(strings.TrimSpace(base))
	if osName == "" {
		osName = strings.ToLower(strings.TrimSpace(runOS))
	}
	liveOS, liveName, liveVersion := bare(serviceType)
	return name != "" && name == liveName &&
		(osName == "" || liveOS == "" || osName == liveOS) &&
		(version == "" || version == "latest" || version == liveVersion)
}

// groupPartSetups names the setup of each of a runtime's parts, in Stages
// order: a pair with one stage or none has one part, whose setup
// groupStageSetup names; a pair of several takes each stage's recorded
// setup, since a zerops.yaml declaring several tells no stage which is its.
// why is non-empty when one is not named without a guess.
func groupPartSetups(r GroupRuntime) ([]string, string) {
	if len(r.Stages) <= 1 {
		setup, why := groupStageSetup(r)
		if why != "" {
			return nil, why
		}
		return []string{setup}, ""
	}
	setups := make([]string, 0, len(r.Stages))
	for _, stage := range r.Stages {
		if strings.TrimSpace(stage.SetupName) == "" {
			return nil, fmt.Sprintf("its stage %q is one of %d, which no zerops.yaml tells apart", stage.Hostname, len(r.Stages))
		}
		setups = append(setups, stage.SetupName)
	}
	return setups, ""
}

// groupPartsOf is a resolved runtime's parts: one per stage with its own
// variables and facts, or the dev half's one part, with its variables, for
// a pair with no stage — and the warnings for a part a group environment
// builds framed for Mate's preview pane, typed after its dev service, or
// left out for want of a type.
func groupPartsOf(r GroupRuntime, setups, importTypes []string) ([]groupPart, []string) {
	var warnings []string
	part := func(stage *GroupStage, setup string, envs []ProjectEnvVar) groupPart {
		environmentSetup, warning := groupEnvironmentSetup(r, setup)
		if warning != "" {
			warnings = append(warnings, warning)
		}
		facts, typedWarning, why := groupPartFacts(r, stage, environmentSetup, importTypes)
		for _, w := range []string{typedWarning, why} {
			if w != "" {
				warnings = append(warnings, w)
			}
		}
		p := groupPart{setup: setup, environmentSetup: environmentSetup, envs: envs, facts: facts, leftOut: why}
		if stage != nil {
			p.stage = stage.Hostname
		}
		return p
	}
	if len(r.Stages) == 0 {
		return []groupPart{part(nil, setups[0], r.ServiceEnvs)}, warnings
	}
	parts := make([]groupPart, 0, len(r.Stages))
	for i := range r.Stages {
		parts = append(parts, part(&r.Stages[i], setups[i], r.Stages[i].ServiceEnvs))
	}
	return parts, warnings
}

// nameGroupParts gives each part the hostname a group environment runs it
// under. A part a group tier on main holds keeps the tier's name — the first
// tier's in Held, when people renamed it in one — read back and never derived
// again; a part no tier holds yet is named once, by the rule a tier then
// keeps: the part's own name, its stage's stem (GroupPromotedHostname:
// `apistage` → `api`), or the dev half's stem for a pair with no stage —
// every part alike, never the repository's name for one of them. A part
// nothing types (groupPartFacts) gets no name, nor does one whose stage is
// wired to the Mate (mateWired), even one a tier holds. A new name that is no
// hostname, or that another service of the group environments already has —
// a managed service, or a Box a part reads (reserved) — is not changed on a
// guess: the part is left out of them and said.
func nameGroupParts(runtimes []GroupRuntime, parts map[string][]groupPart, held []HeldRuntime, managed []ManagedServiceEntry, reserved []string) []string {
	type partKey struct{ repo, setup string }
	heldBy := map[partKey]string{}
	for _, h := range held {
		repo, private := publicRepoURL(h.RepoURL)
		key := partKey{repo, h.SetupName}
		if _, named := heldBy[key]; !named && !private && h.SetupName != "" && h.Hostname != "" {
			heldBy[key] = h.Hostname
		}
	}
	taken := map[string]bool{}
	for _, m := range managed {
		taken[m.Hostname] = true
	}
	for _, host := range reserved {
		taken[host] = true
	}
	var fresh []*groupPart
	freshOwner := map[*groupPart]string{}
	for _, r := range runtimes {
		repo, private := publicRepoURL(r.RepoURL)
		list := parts[r.DevHostname]
		for i := range list {
			part := &list[i]
			if part.facts.serviceType == "" || part.mateWired {
				continue
			}
			if host, ok := heldBy[partKey{repo, part.environmentSetup}]; ok && !private {
				part.hostname = host
				taken[host] = true
				continue
			}
			part.hostname = GroupPromotedHostname(firstNonBlank(part.stage, r.DevHostname))
			fresh = append(fresh, part)
			freshOwner[part] = r.DevHostname
		}
	}
	var warnings []string
	for _, part := range fresh {
		name := part.hostname
		switch {
		case platform.ValidateHostname(name) != nil:
			part.leftOut = fmt.Sprintf(
				"part %q of %q is left out of the group environments: its name is no hostname (lowercase letters and digits, starting with a letter) — rename its setup, or add it to the tiers by hand",
				part.environmentSetup, freshOwner[part])
			warnings = append(warnings, part.leftOut)
			part.hostname = ""
		case taken[name]:
			part.leftOut = fmt.Sprintf(
				"part %q of %q is left out of the group environments: another of their services is already named %q — add it to the tiers by hand under a name of its own",
				part.environmentSetup, freshOwner[part], name)
			warnings = append(warnings, part.leftOut)
			part.hostname = ""
		default:
			taken[name] = true
		}
	}
	return warnings
}

// groupStageSetup names the setup a lone-stage runtime's stage-shaped entries
// build — the AI Agent tier's stage half and the one runtime of every group
// environment. why is non-empty when nothing names it without a guess.
//
// A stage setup is recorded only by a deploy of the stage half, and a Mate
// that joined the group's repositories may never make one. Falling back to
// the dev setup built production with the dev loop's `start: zsc noop` (the
// medusa group, 2026-09-26), so the fallback is the pair's own zerops.yaml:
// the one setup it declares beside the dev one, or its only setup, which
// then serves both halves.
func groupStageSetup(r GroupRuntime) (setup, why string) {
	if len(r.Stages) == 1 && strings.TrimSpace(r.Stages[0].SetupName) != "" {
		return strings.TrimSpace(r.Stages[0].SetupName), ""
	}
	if strings.TrimSpace(r.ZeropsYAMLBody) == "" {
		return "", "no zerops.yaml was read"
	}
	declared, err := setupNamesInZeropsYAML(r.ZeropsYAMLBody)
	if err != nil {
		return "", fmt.Sprintf("its zerops.yaml does not parse (%v)", err)
	}
	declared = dedupeStrings(declared)
	others := make([]string, 0, len(declared))
	for _, name := range declared {
		if name != r.SetupName {
			others = append(others, name)
		}
	}
	switch {
	case len(declared) == 0:
		return "", "its zerops.yaml declares no setup"
	case len(others) == 1:
		return others[0], ""
	case len(others) == 0:
		return declared[0], ""
	default:
		sort.Strings(others)
		return "", fmt.Sprintf("its zerops.yaml declares %s beside the dev setup %q", strings.Join(others, ", "), r.SetupName)
	}
}

// groupTierBlockers lists the runtimes a tier would need a stage setup for
// and has none: every runtime on a group environment, only those with a
// stage half on the AI Agent tier.
func groupTierBlockers(runtimes []GroupRuntime, policy groupTierPolicy, unresolved map[string]string) []string {
	var blockers []string
	for _, r := range runtimes {
		if _, missing := unresolved[r.DevHostname]; !missing {
			continue
		}
		if policy.pairs && len(r.Stages) == 0 {
			continue
		}
		blockers = append(blockers, r.DevHostname)
	}
	return blockers
}

// joinTitles reads a list of tier titles as a sentence does: "A", "A and B",
// "A, B and C" — followed by the verb it agrees with.
func joinTitles(titles []string) string {
	switch len(titles) {
	case 0:
		return ""
	case 1:
		return titles[0] + " is"
	default:
		return strings.Join(titles[:len(titles)-1], ", ") + " and " + titles[len(titles)-1] + " are"
	}
}

// groupPlan is what every tier is composed from, decided once.
type groupPlan struct {
	inputs    GroupRecipeInputs
	runtimes  []GroupRuntime
	utilities []GroupUtility
	// mateOnly names the utilities and managed services a group environment
	// does not carry: a utility whose hostname its runtime takes, and what
	// serves the Mate itself (groupUtilities, markMateOwnVolumes).
	mateOnly    map[string]bool
	managed     []ManagedServiceEntry
	haIncapable map[string]bool
	// parts are each resolved runtime's parts, by dev hostname.
	parts map[string][]groupPart
	// ranking is the priority the build reads give each app, and the reads
	// themselves, which each tier orders its public-address reads on top of
	// (orderSubdomainReads).
	ranking groupRanking
	// promoter names a group environment's own runtimes in a value.
	promoter *pairPromoter
	// boxes are the Boxes the project runs, sorted.
	boxes []GroupBox
	// projectServices are the hostnames of every service the project runs,
	// and reader reads them in a setup's variables.
	projectServices map[string]bool
	reader          *serviceReader
	// mate tells a public address of a service of the Mate's own project
	// written out in a value, which every tier writes as the environment's
	// own (tierAddresses).
	mate mateAddressReader
	// releasedHosts are the services Small Production on main carries
	// (GroupRecipeInputs.ReleasedHosts).
	releasedHosts map[string]bool
	// otherMates are the services only other Mates run (runElsewhere).
	otherMates []string
}

// groupTier is one composed tier: its import.yaml, its warnings, the Boxes
// it carries, each read of a service the project runs that it does not
// carry (groupTierClosure), each address of the Mate's own project it kept
// as written for a person to set (tierAddresses), and each public-address
// read it keeps that no priority orders (orderSubdomainReads).
type groupTier struct {
	body string
	// hosts maps each service of the Mate's project whose part this tier
	// runs under another name to that name (recipe.Tier.Hostnames).
	hosts map[string]string
	// leftOut is what it leaves out of the Mate's parts (recipe.Tier.LeftOut).
	leftOut map[string]string
	// outside are the utilities it leaves out for good, with why
	// (utilityOut): a warning, never a required step.
	outside map[string]string
	// toSet is what it leaves for a person to set (recipe.Tier.ToSet).
	toSet []recipe.Unset
	// links are the links to a page of the Mate's own it leaves out
	// (recipe.Tier.Links).
	links []recipe.Unset
	// without judges a value main's tier holds (recipe.Tier.Without).
	without  func(value string, runs []string) (rest, names string, public bool)
	warnings []string
	boxes    []string
	unclosed []closureGap
	// heldBack are the reads, by a runtime it carries, of a utility zcp's
	// rule leaves out of it (groupTierClosure): the tier is not proposed
	// while one stands (recipe.Layout.HeldBack), and no other tier waits.
	heldBack []closureGap
	kept     []keptAddress
	notes    []orderNote
}

// addressWriter is the writer of the Mate's own addresses for the tier
// policy names, promote naming a group environment's own runtimes (nil on
// the AI Agent tier): it knows what the tier carries and builds once the
// tier's services are composed.
func (plan groupPlan) addressWriter(policy groupTierPolicy, promote func(string) string) *tierAddresses {
	_, domain, _ := strings.Cut(strings.TrimSpace(plan.inputs.MateSubdomainHost), ".")
	t := &tierAddresses{
		mate: plan.mate, domain: domain, title: policy.title, promote: promote,
		builds: map[string]addressBuild{}, services: plan.reader,
	}
	if promote != nil {
		t.renames = plan.promoter.renames
	}
	own, _ := plan.inputs.projectValues()
	for _, u := range plan.utilities {
		own = append(own, u.Hostname)
	}
	for _, host := range slices.Concat(own, plan.otherMates) {
		if in := plan.serviceIn(policy, host); in.name == "" {
			t.leavesOut(host, in.mateOnly)
		}
	}
	if len(plan.otherMates) > 0 {
		t.elsewhere = plan.otherMates
		t.services = newServiceReader(slices.Concat(slices.Sorted(maps.Keys(plan.projectServices)), plan.otherMates))
	}
	return t
}

// mateServiceHosts is every service of the Mate's own project the inputs
// name, lowercase: each hostname the project runs, each pair's halves, the
// managed services, the utilities and the Boxes.
func mateServiceHosts(inputs GroupRecipeInputs, boxes []GroupBox) map[string]bool {
	hosts := map[string]bool{}
	add := func(host string) {
		if host = strings.ToLower(strings.TrimSpace(host)); host != "" {
			hosts[host] = true
		}
	}
	for _, host := range inputs.ProjectHostnames {
		add(host)
	}
	for _, r := range inputs.Runtimes {
		add(r.DevHostname)
		for _, stage := range r.Stages {
			add(stage.Hostname)
		}
	}
	for _, m := range inputs.ManagedServices {
		add(m.Hostname)
	}
	for _, u := range inputs.Utilities {
		add(u.Hostname)
	}
	for _, b := range boxes {
		add(b.Hostname)
	}
	return hosts
}

// composeGroupTierYAML renders one tier's whole-project import.yaml.
func composeGroupTierYAML(plan groupPlan, policy groupTierPolicy) (groupTier, error) {
	inputs, runtimes, priorities := plan.inputs, plan.runtimes, plan.ranking.priorities
	warnings := make([]string, 0, len(runtimes))
	source := firstNonBlank(inputs.MateProjectName, inputs.Name)
	// The AI Agent tier re-creates the Mate's pairs under their own names; a
	// group environment names its own runtimes. Both write an address of a
	// service of the Mate's own project as the address of the service in the
	// environment the tier makes (tierAddresses).
	var promote func(string) string
	if !policy.pairs {
		promote = plan.promoter.promote
	}
	addresses := plan.addressWriter(policy, promote)
	leftOut := map[string]string{}
	hosts := map[string]string{}

	// Every entry carries its priority, and the file lists the services in
	// the order the platform creates them: highest first, the composer's own
	// order kept among equals (tierEntry, rankTierEntries).
	ranked := make([]tierEntry, 0, 2*len(runtimes)+len(plan.utilities)+len(plan.managed)+len(plan.boxes))
	// readers are the tier's runtimes, pools and utilities and what they read
	// with (tierReader): the tier carries the Box they read, and must carry
	// what the setups it builds read (groupTierClosure). An address of the
	// Mate's own project written out reads nothing, so they read the values
	// as written, renamed.
	var readers []tierReader
	for _, r := range runtimes {
		type half struct {
			hostname, setup string
			envs            []ProjectEnvVar
			facts           entryFacts
		}
		var halves []half
		if policy.pairs {
			if r.DevPool {
				entry, comment := groupPoolEntry(r, priorities[r.DevHostname])
				ranked = append(ranked, tierEntry{
					priority: priorities[r.DevHostname], comment: comment, entry: entry,
					owner: fmt.Sprintf("dev pool %q", r.DevHostname), own: r.DevHostname, app: r.DevHostname,
					vault: func(write valueWriter) []yamlField { return groupPoolVault(r.ServiceEnvs, write) },
				})
				// Its leases deploy the setup its image is.
				readers = append(readers, tierReader{hostname: r.DevHostname, setup: r.SetupName, body: r.ZeropsYAMLBody, pool: true, vault: writtenValues(r.ServiceEnvs, nil, plan.mate)})
			} else {
				halves = append(halves, half{r.DevHostname, r.SetupName, r.ServiceEnvs, devHalfFacts(r)})
			}
			for _, part := range plan.parts[r.DevHostname] {
				switch {
				case part.stage != "" && part.facts.serviceType != "":
					halves = append(halves, half{part.stage, part.setup, part.envs, part.facts})
				case part.stage != "" && part.leftOut != "":
					// Nothing types it: every tier leaves it out, this one too.
					leftOut[part.stage] = part.leftOut
				}
			}
		} else {
			// A group environment runs what the pair's stages run, a runtime
			// per part: the dev half's setup is the dev loop's, never a
			// stage's, and a stage wired to the Mate serves the Mate alone.
			for _, part := range plan.parts[r.DevHostname] {
				if part.leftOut != "" {
					leftOut[firstNonBlank(part.stage, r.DevHostname)] = part.leftOut
				}
				if part.hostname != "" && !part.mateWired {
					halves = append(halves, half{part.hostname, part.environmentSetup, part.envs, part.facts})
					if source := partSource(r, part); source != "" && source != part.hostname {
						hosts[source] = part.hostname
					}
				}
			}
		}
		for _, half := range halves {
			readers = append(readers, tierReader{hostname: half.hostname, setup: half.setup, body: r.ZeropsYAMLBody, vault: writtenValues(half.envs, promote, plan.mate)})
			entry, entryWarnings := groupRuntimeEntry(r, half.facts, half.hostname, half.setup, policy)
			warnings = append(warnings, entryWarnings...)
			entry["priority"] = priorities[r.DevHostname]
			comment := ""
			if _, built := entry["buildFromGit"]; !built {
				comment = privateBuildComment(source)
			}
			addresses.builds[half.hostname] = addressBuild{body: r.ZeropsYAMLBody, setup: half.setup}
			ranked = append(ranked, tierEntry{
				priority: priorities[r.DevHostname], comment: comment, entry: entry,
				owner: fmt.Sprintf("runtime %q", half.hostname), own: half.hostname, app: r.DevHostname,
				vault: func(write valueWriter) []yamlField { return groupVaultFields(half.envs, write) },
			})
		}
	}
	// out are the utilities zcp's rule leaves out of this tier: a runtime the
	// tier carries that reads one holds the tier back (heldBack).
	outside := map[string]string{}
	utilities, utilityReaders, out := plan.tierUtilities(policy, priorities, source, promote, leftOut, outside)
	for _, host := range slices.Sorted(maps.Keys(outside)) {
		warnings = append(warnings, fmt.Sprintf("%s leaves %q out: %s", policy.title, host, outside[host]))
	}
	ranked, readers = append(ranked, utilities...), append(readers, utilityReaders...)
	for _, m := range plan.managed {
		if !policy.pairs && plan.mateOnly[m.Hostname] {
			continue
		}
		// A type with no HA variant stays single-node where the rest are
		// promoted: a fabricated `<type>:ha` fails the whole import.
		keepSingle := policy.promoteHA && plan.haIncapable[m.Hostname]
		if keepSingle {
			warnings = append(warnings, fmt.Sprintf(
				"managed service %q (%s) stays single-node on %s: the platform has no HA variant of its type",
				m.Hostname, m.Type, policy.title))
		}
		entry := managedEntryWithRules(m, policy.promoteHA, keepSingle)
		if vertical := managedVertical(m, policy); len(vertical) > 0 {
			entry["verticalAutoscaling"] = vertical
		}
		ranked = append(ranked, tierEntry{priority: managedPriority, entry: entry})
	}
	// A Box only where a runtime of this tier reads it.
	var carriedBoxes []string
	read := tierReads(plan.reader, readers)
	for _, b := range plan.boxes {
		if len(read[b.Hostname]) == 0 {
			continue
		}
		entry, comment := groupBoxEntry(b, read[b.Hostname])
		ranked = append(ranked, tierEntry{priority: managedPriority, comment: comment, entry: entry})
		carriedBoxes = append(carriedBoxes, b.Hostname)
	}
	// What the tier carries is now known: the closure check reads it from the
	// services as written, and so do the rewrite and the order.
	notes := rankTierEntries(plan, ranked, addresses, policy.title)
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].priority > ranked[j].priority })
	services := make([]yamlItem, 0, len(ranked))
	for _, r := range ranked {
		if r.vault != nil {
			if vault := r.vault(addresses.writer(r.owner, r.own)); len(vault) > 0 {
				r.entry["vault"] = vault
			}
		}
		services = append(services, yamlItem{comment: r.comment, fields: orderedFields(r.entry, serviceKeyOrder)})
	}
	unclosed, heldBack := groupTierClosure(plan.reader, readers, tierHostnames(services), plan.projectServices, out, addresses.renames)

	project := groupProjectFields(inputs, policy, addresses.writer("", ""))
	toSet := unsetValues(policy, addresses.unset)
	warnings = append(warnings, addresses.linkWarnings()...)
	body, err := tierDocument{
		header:   groupTierHeader(inputs, policy, addresses.unset),
		project:  project,
		services: services,
	}.render()
	if err != nil {
		return groupTier{}, err
	}
	return groupTier{body: body, without: addresses.withoutRunning, hosts: hosts, leftOut: leftOut, outside: outside, toSet: toSet, links: unsetValues(policy, addresses.linked), warnings: warnings, boxes: carriedBoxes, unclosed: unclosed, heldBack: heldBack, kept: addresses.kept, notes: notes}, nil
}

// groupProjectFields is a tier's project: its name, its core and its vault, the
// variables written through w.
func groupProjectFields(inputs GroupRecipeInputs, policy groupTierPolicy, w valueWriter) []yamlField {
	project := []yamlField{{key: "name", value: groupTierProjectName(inputs, policy)}}
	if core := strings.TrimSpace(inputs.CorePackage); core == "LIGHT" || core == "SERIOUS" {
		project = append(project, yamlField{key: "corePackage", value: core})
	}
	if vault := groupVaultFields(inputs.ProjectEnvs, w); len(vault) > 0 {
		project = append(project, yamlField{key: "vault", value: vault})
	}
	return project
}

// unsetValues are the values a group tier leaves for a person to set
// (recipe.Tier.ToSet): the header says them to whoever creates the
// environment, and the pass asks the agent for each the environment does not
// hold yet. The AI Agent tier's are those naming a service it cannot build.
func unsetValues(policy groupTierPolicy, unset []unsetValue) []recipe.Unset {
	values := make([]recipe.Unset, 0, len(unset))
	for _, u := range unset {
		if policy.pairs && u.names == "" {
			continue
		}
		values = append(values, recipe.Unset{Owner: u.owner, Host: u.host, Key: u.key, Names: u.names, Beside: u.beside})
	}
	return values
}

// tierEntry is one service of a tier as it is composed: its priority, the
// comment above it and its entry, and — for a runtime — the app it is of
// (groupApp.key), whose rank its priority starts from. Its own variables are
// written once the tier knows everything it carries — the Boxes its
// runtimes read among it — since an address names only what the tier
// carries (tierAddresses): vault writes them through the tier's writer for
// owner, whose own address is own's.
type tierEntry struct {
	priority   int
	comment    string
	entry      map[string]any
	owner, own string
	app        string
	vault      func(write valueWriter) []yamlField
}

// rankTierEntries gives a tier's entries their priorities once the tier
// knows what it carries: it records that (tierAddresses.carry), collects the
// public-address reads of every value the tier writes by a dry run of each
// entry's vault and the project's, and lifts each runtime above the
// runtimes reading its address (orderTierReads). It says each read the tier
// keeps that no priority orders.
func rankTierEntries(plan groupPlan, entries []tierEntry, addresses *tierAddresses, title string) []orderNote {
	carried := make([]string, 0, len(entries))
	for _, e := range entries {
		if host, ok := e.entry["hostname"].(string); ok {
			carried = append(carried, host)
		}
	}
	addresses.carry(carried)
	addresses.collecting = true
	ranks := make([]tierRank, 0, len(entries))
	for _, e := range entries {
		if e.vault != nil {
			e.vault(addresses.writer(e.owner, e.own))
		}
		if e.app != "" {
			ranks = append(ranks, tierRank{host: e.own, app: e.app, base: e.priority})
		}
	}
	groupVaultFields(plan.inputs.ProjectEnvs, addresses.writer("", ""))
	addresses.collecting = false
	priorityOf, notes := orderTierReads(plan.ranking, ranks, addresses, title)
	for i := range entries {
		if p, ok := priorityOf[entries[i].own]; ok && entries[i].app != "" {
			entries[i].priority = p
			entries[i].entry["priority"] = p
		}
	}
	return notes
}

// groupTierHeader is what a tier says about itself above its project: what
// the tier is, that zcp wrote it and from which Mate, what its mark means
// (StampTier), and that it is the group's to change — zcp adds only a whole tier the group repo's main lacks
// (D30), and into one main carries proposes nothing but a service's scale
// (D34), a managed service the Mate's project gained, for every app, and, for
// an app of several parts, a part's service added or removed and a link
// between its parts a runtime lacks (spec-mate §2.8a.5), as the Mate's
// change, so a person's edit is never written over.
// It says nothing of who lands that change: that is HQ's rule (D37), which a
// file on main outlives. Right after what the tier is, it names each value
// it left out for a person to set before the environment can work
// (unsetParagraph): the first thing a person or a client creating an
// environment from it reads.
func groupTierHeader(inputs GroupRecipeInputs, policy groupTierPolicy, unset []unsetValue) []string {
	proposes := "only a service's scale (group-recipe scaling=<hostname>) or a managed service added to the Mate's project (group-recipe service=<hostname>)"
	if groupHasSeveralParts(inputs.Runtimes) {
		proposes = "only a service's scale (group-recipe scaling=<hostname>), a managed service added to the Mate's project, a part's service added or removed (group-recipe service=<hostname>) or a link between the app's parts a runtime lacks"
	}
	marked := strings.TrimSpace(inputs.MateProjectID) != ""
	anew := ""
	if marked {
		anew = " — and this whole file anew while it stays exactly as zcp wrote it (the mark below)"
	}
	header := []string{"The " + policy.title + " tier. " + policy.summary}
	if line := unsetParagraph(unset, firstNonBlank(inputs.MateProjectName, inputs.Name)); line != "" {
		header = append(header, line)
	}
	header = append(header,
		fmt.Sprintf("zcp wrote this file from the Mate %q. It is the group's now: a person may edit it. zcp adds only a whole tier the group repo lacks; into a tier it already carries, zcp proposes %s, as the Mate's change%s.",
			firstNonBlank(inputs.MateProjectName, inputs.Name), proposes, anew),
		"Priority is the order services are created in, each wave deployed before the next starts: the managed services first, then every runtime before the runtimes whose build reads it or whose variables name its public address, which resolves only in a service started after it is deployed.",
	)
	if marked {
		header = append(header, "The line below is zcp's mark: the Mate's project this file was composed from and a digest of the file. While the file stays exactly as zcp wrote it, zcp proposes it anew when that Mate's project changes shape — a part added or removed, a dev pool, a runtime's type; an edit of any line makes the file the group's alone.")
	}
	return header
}

// groupHasSeveralParts reports an app of several parts: a repository whose
// pairs run more than one stage between them — one dev service with a stage
// per part, or a pool-keyed pair per part on one repository.
func groupHasSeveralParts(runtimes []GroupRuntime) bool {
	parts := map[string]int{}
	for _, r := range runtimes {
		repo, _ := publicRepoURL(r.RepoURL)
		if repo == "" {
			repo = r.DevHostname
		}
		parts[repo] += max(len(r.Stages), 1)
		if parts[repo] > 1 {
			return true
		}
	}
	return false
}

// groupApps is what the priorities rank: every runtime pair, by any name it
// goes by, with the values its build reads — its zerops.yaml's build
// variables and the runtime variables they lift, its own service variables
// among them — and every utility, whose build is the platform's from a
// public repository and reads nothing of the project's.
func groupApps(runtimes []GroupRuntime, parts map[string][]groupPart, utilities []GroupUtility) []groupApp {
	apps := make([]groupApp, 0, len(runtimes)+len(utilities))
	for _, u := range utilities {
		apps = append(apps, groupApp{key: u.Hostname, hostnames: []string{u.Hostname}})
	}
	for _, r := range runtimes {
		serviceEnvs := map[string]string{}
		envs := append([]ProjectEnvVar(nil), r.ServiceEnvs...)
		hostnames := make([]string, 0, 1+len(r.Stages)+len(parts[r.DevHostname]))
		hostnames = append(hostnames, r.DevHostname)
		for _, stage := range r.Stages {
			envs = append(envs, stage.ServiceEnvs...)
			hostnames = append(hostnames, stage.Hostname)
		}
		for _, env := range envs {
			serviceEnvs[env.Key] = env.Value
		}
		for _, part := range parts[r.DevHostname] {
			hostnames = append(hostnames, part.hostname)
		}
		sources := BuildReadValues(r.ZeropsYAMLBody, "", serviceEnvs)
		apps = append(apps, groupApp{key: r.DevHostname, hostnames: hostnames, sources: sources})
	}
	return apps
}

// groupUtilities is the utilities every tier writes, sorted, and those a
// group environment does not carry: one whose hostname its runtime takes,
// one the person chose as serving only this Mate, a Mate's own dev tooling
// (devOnlyUtility) and one wired to the Mate (wires, wiredUtilities) — the
// chosen and the wired it also names, sorted, in wired. One the person chose
// to carry (choices false) is carried whatever zcp's rules read. A utility
// the reader did not describe whole is left out and said.
func groupUtilities(in []GroupUtility, runtimes []GroupRuntime, parts map[string][]groupPart, wires map[string]mateWire, choices map[string]bool) (utilities []GroupUtility, mateOnly map[string]bool, wired, warnings []string) {
	promoted := make(map[string]string, len(runtimes))
	for _, r := range runtimes {
		for _, part := range parts[r.DevHostname] {
			if part.hostname != "" {
				promoted[part.hostname] = r.DevHostname
			}
		}
	}
	mateOnly = map[string]bool{}
	for _, u := range in {
		if strings.TrimSpace(u.Hostname) == "" || strings.TrimSpace(u.ServiceType) == "" || strings.TrimSpace(u.BuildFromGit) == "" {
			warnings = append(warnings, fmt.Sprintf("utility %q is left out of the recipe: its hostname, type or public build is unknown", u.Hostname))
			continue
		}
		wire, isWired := wires[u.Hostname]
		carry, said := choices[u.Hostname]
		carry = said && !carry
		switch pair, taken := promoted[u.Hostname]; {
		case taken:
			mateOnly[u.Hostname] = true
			warnings = append(warnings, fmt.Sprintf(
				"utility %q stays on the AI Agent tier only: the group environments name the runtime of %q %q too",
				u.Hostname, pair, u.Hostname))
		case carry:
		case isWired && wire.chosen:
			mateOnly[u.Hostname] = true
			wired = append(wired, u.Hostname)
			warnings = append(warnings, wire.warning(u.Hostname))
		case devOnlyUtility(u):
			mateOnly[u.Hostname] = true
			warnings = append(warnings, fmt.Sprintf(
				"utility %q stays on the AI Agent tier only: it is a Mate's own dev tooling (a mail catcher, a database admin UI), which a stage or a production does not run — a variable naming it is left there for a person to set",
				u.Hostname))
		case isWired:
			mateOnly[u.Hostname] = true
			wired = append(wired, u.Hostname)
			warnings = append(warnings, wire.warning(u.Hostname))
		}
		utilities = append(utilities, u)
	}
	sort.SliceStable(utilities, func(i, j int) bool { return utilities[i].Hostname < utilities[j].Hostname })
	sort.Strings(wired)
	return utilities, mateOnly, wired, warnings
}

// groupUtilityEntry writes a utility as the project runs it: its public build
// and its own scale, on every tier alike; the tier writes its own variables
// beside them. A build URL that carried a user carried a credential, so the
// repository is private: the entry names no build — nor the setup, which the
// platform builds only from a repository — and the comment it returns says
// the source is set by hand.
func groupUtilityEntry(u GroupUtility, priority int, source string) (map[string]any, string) {
	entry := map[string]any{
		"hostname": u.Hostname,
		"type":     u.ServiceType,
		"priority": priority,
	}
	var comment string
	if repo, private := publicRepoURL(u.BuildFromGit); private {
		comment = privateBuildComment(source)
	} else {
		entry["buildFromGit"] = repo
		if u.SetupName != "" {
			entry["zeropsSetup"] = u.SetupName
		}
	}
	if u.SubdomainEnabled {
		entry["enableSubdomainAccess"] = true
	}
	projectScaling(entry, u.Scaling)
	return entry, comment
}

// privateBuildComment heads an entry whose build the tiers do not name.
func privateBuildComment(source string) string {
	return fmt.Sprintf("Built from a private repository in %s; set its source by hand.", source)
}

// publicRepoURL is a repository URL as a recipe carries it: canonical, with
// no query and no fragment. private reports a URL that carried a user — a
// token, or a password beside one — or does not parse: a private repository
// the recipe names nowhere.
func publicRepoURL(raw string) (repo string, private bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.User != nil {
		return "", true
	}
	u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = "", false, "", ""
	return topology.CanonicalRepoURL(u.String()), false
}

// groupStoragePolicyWarnings says which object storage keeps a policy the
// tiers do not carry: a custom one — a document, which can hold a secret
// condition such as a Referer the bucket trusts — or one the platform does
// not name. managedEntryWithRules writes neither, so the tiers leave the
// platform's default, private.
func groupStoragePolicyWarnings(managed []ManagedServiceEntry) []string {
	var warnings []string
	for _, m := range managed {
		if m.ObjectStoragePolicy != "" && !namedObjectStoragePolicies[m.ObjectStoragePolicy] {
			warnings = append(warnings, fmt.Sprintf(
				"object storage %q: its %s access policy is not in the recipe, since a policy document can hold a secret condition — the tiers leave the platform's default, private; set its policy on them by hand",
				m.Hostname, m.ObjectStoragePolicy))
		}
	}
	return warnings
}

// managedVertical is the vertical scale a managed service is written with:
// as it runs, on every tier but the one that decides a profile-bearing
// service's scale — Small Production sets the production profile, and a
// dev-sized database's bounds beside it would cap production. An object
// storage has none; its size is objectStorageSize.
func managedVertical(m ManagedServiceEntry, policy groupTierPolicy) map[string]any {
	if RulesForType(m.Type).RequiresObjectStorageSize {
		return nil
	}
	if policy.promoteHA && topology.IsProfileBearing(m.Type) {
		return nil
	}
	if m.Scaling == nil {
		// A scale that could not be read writes no block: a floor alone
		// would read as the whole scale and drop the rest.
		return nil
	}
	shape := map[string]any{}
	projectScaling(shape, m.Scaling)
	vertical, _ := shape["verticalAutoscaling"].(map[string]any)
	return ApplyResourceFloor(m.Type, vertical)
}

// resourceFloor is the least a kind of service is written with: the minimal
// viable resources it needs to come up and do its work on a fresh project,
// not a size for its load.
type resourceFloor struct {
	minRAM       float64
	minFreeRAMGB float64
}

// resourceFloors are the kinds that get a floor, by canonical base name. A
// search engine reindexes in a burst that grows memory faster than vertical
// autoscaling reacts — a Meilisearch stood up from a group recipe at 1 GB ran
// out of memory reindexing — so it needs room up front and a buffer. A
// container pool's newborn container takes more than the platform's smallest
// minimum before the autoscaler reacts, and one the kernel kills there can
// leave the pool failed (docs/spec-workflows.md §8 DP-42). The application
// runtime minimum is shared with the authored recipe tiers.
var resourceFloors = map[string]resourceFloor{
	"meilisearch":   {minRAM: 2, minFreeRAMGB: 0.5},
	"elasticsearch": {minRAM: 2, minFreeRAMGB: 0.5},
	"typesense":     {minRAM: 2, minFreeRAMGB: 0.5},
	"swarm":         {minRAM: 0.5},
}

// RuntimeMinRAMFloor returns the memory minimum for a runtime that runs
// application code, or zero for other service types.
func RuntimeMinRAMFloor(serviceType string) float64 {
	class := topology.RuntimeClassFor(serviceType)
	if (class == topology.RuntimeDynamic || class == topology.RuntimeImplicitWeb) && !topology.IsUtilityType(serviceType) {
		return topology.RuntimeMinRAMGB
	}
	return 0
}

// MinRAMFloor is the least minRam, in GB, a service of serviceType runs with;
// 0 for a kind with no floor.
func MinRAMFloor(serviceType string) float64 {
	return max(resourceFloors[topology.CanonicalBaseName(serviceType)].minRAM, RuntimeMinRAMFloor(serviceType))
}

// ApplyRuntimeResourceFloor normalizes an import entry for an application
// runtime. It reports whether the entry needs to be written again.
func ApplyRuntimeResourceFloor(entry map[string]any) bool {
	serviceType, _ := entry["type"].(string)
	want := RuntimeMinRAMFloor(serviceType)
	if want == 0 {
		return false
	}
	raw := entry["verticalAutoscaling"]
	vertical, ok := raw.(map[string]any)
	if raw != nil && !ok {
		return false
	}
	if current, numeric := scalingNumber(vertical["minRam"]); !numeric || current >= want {
		return false
	}
	entry["verticalAutoscaling"] = ApplyResourceFloor(serviceType, vertical)
	return true
}

// ApplyResourceFloor raises a service's vertical scale to its kind's floor
// (resourceFloors): each value the max of the source and the floor, maxRam
// raised only when it would fall below minRam. It never lowers a value, and a
// kind with no floor is returned as it came.
func ApplyResourceFloor(serviceType string, vertical map[string]any) map[string]any {
	floor := resourceFloors[topology.CanonicalBaseName(serviceType)]
	floor.minRAM = max(floor.minRAM, RuntimeMinRAMFloor(serviceType))
	if floor.minRAM == 0 {
		return vertical
	}
	if vertical == nil {
		vertical = map[string]any{}
	}
	if minRAM, numeric := scalingNumber(vertical["minRam"]); numeric {
		if minRAM < floor.minRAM {
			minRAM = floor.minRAM
			vertical["minRam"] = minRAM
		}
		if maxRAM, numeric := scalingNumber(vertical["maxRam"]); numeric && vertical["maxRam"] != nil && maxRAM < minRAM {
			vertical["maxRam"] = minRAM
		}
	}
	if freeRAM, numeric := scalingNumber(vertical["minFreeRamGB"]); numeric && freeRAM < floor.minFreeRAMGB {
		vertical["minFreeRamGB"] = floor.minFreeRAMGB
	}
	return vertical
}

// scalingNumber reads a scaling value, treating an omitted bound as zero.
func scalingNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case nil:
		return 0, true
	case float64:
		return n, true
	case int:
		return float64(n), true
	}
	return 0, false
}

// groupRuntimeEntry composes one runtime's services[] entry under a policy:
// what it is — its type, scale and access — from facts, the service it
// stands for; what builds it from the pair.
func groupRuntimeEntry(
	r GroupRuntime,
	facts entryFacts,
	hostname, setupName string,
	policy groupTierPolicy,
) (map[string]any, []string) {
	var warnings []string
	// No `mode`: a runtime is always HA on the platform, so a mode/variant on
	// one is ignored — replica count is the minContainers axis below.
	entry := map[string]any{
		"hostname": hostname,
		"type":     facts.serviceType,
	}
	// A pair's URL comes from a git-push setup that refuses a user, and is
	// guarded the way a utility's is all the same: a user is a credential,
	// and the tier then names no build — nor the setup, which the platform
	// builds only from a repository.
	if repo, private := publicRepoURL(r.RepoURL); !private {
		entry["buildFromGit"] = repo
		entry["zeropsSetup"] = setupName
	}
	switch {
	case facts.subdomain:
		entry["enableSubdomainAccess"] = true
	case facts.closed:
		// Written: HQ opens a part with an HTTP port whose tier leaves the
		// field out, as its first release goes live.
		entry["enableSubdomainAccess"] = false
	}

	// Reflect the live scaling first (identity), then apply the tier's named
	// transforms — never a silent override.
	if w := projectScaling(entry, facts.scaling); w != "" && policy.index == 0 {
		// Only the identity tier loses information when the shape is
		// unreadable; the transformed tiers write their own floor anyway.
		warnings = append(warnings, fmt.Sprintf("%s: %s", hostname, w))
	}
	if policy.minContainers > 0 {
		minContainers := policy.minContainers
		if current, ok := entry["minContainers"].(int); ok && current > minContainers {
			minContainers = current
		}
		entry["minContainers"] = minContainers
		// A source maxContainers below the floored minimum is an interval the
		// platform rejects — raise it rather than emit min > max.
		if maxContainers, ok := entry["maxContainers"].(int); ok && maxContainers < minContainers {
			entry["maxContainers"] = minContainers
		}
	}
	if policy.cpuMode != "" {
		vertical, ok := entry["verticalAutoscaling"].(map[string]any)
		if !ok {
			vertical = map[string]any{}
			entry["verticalAutoscaling"] = vertical
		}
		vertical["cpuMode"] = policy.cpuMode
	}
	ApplyRuntimeResourceFloor(entry)
	return entry, warnings
}

// groupSetupWithheldReason tells what resolves the reason a runtime's tiers
// cannot compose, distinguishing a missing declaration from an unnamed setup.
func groupSetupWithheldReason(r GroupRuntime, titles []string, why string, undeclared bool) string {
	if !undeclared {
		return fmt.Sprintf(
			"runtime %q: its stage setup is not recorded and %s — %s withheld until it is (a deploy of its stage half records it, or set-default-setup names it as stageSetup)",
			r.DevHostname, why, joinTitles(titles))
	}
	wayOut := "once its zerops.yaml declares the setup"
	if r.DevPool {
		wayOut = "once main's zerops.yaml declares the setup, with the merge of the change that adds it"
	}
	return fmt.Sprintf("runtime %q: %s — %s withheld; main's tiers stay as they are and the pass composes again %s",
		r.DevHostname, why, joinTitles(titles), wayOut)
}

// groupUndeclaredStageSetup names a recorded stage setup absent from the
// pair's parsed zerops.yaml. Without a readable file the setup is unverified,
// not unresolved; an unrecorded setup was already resolved from that file.
func groupUndeclaredStageSetup(r GroupRuntime, setups []string) string {
	if strings.TrimSpace(r.ZeropsYAMLBody) == "" {
		return ""
	}
	declared, err := setupNamesInZeropsYAML(r.ZeropsYAMLBody)
	if err != nil {
		return ""
	}
	for i, stage := range r.Stages {
		if strings.TrimSpace(stage.SetupName) == "" || slices.Contains(declared, setups[i]) {
			continue
		}
		names := strings.Join(dedupeStrings(declared), ", ")
		if names == "" {
			names = "none"
		}
		return fmt.Sprintf("stage %q records setup %q, which the zerops.yaml read for the pair does not declare (declared: %s)",
			stage.Hostname, setups[i], names)
	}
	return ""
}

// groupSetupWarnings reports an unverified setup or a dev half's setup its
// zerops.yaml does not declare. A never-deployed pair can name its dev half
// by convention, so that mismatch remains a warning.
func groupSetupWarnings(runtimes []GroupRuntime) []string {
	var warnings []string
	for _, r := range runtimes {
		if strings.TrimSpace(r.ZeropsYAMLBody) == "" {
			warnings = append(warnings, fmt.Sprintf(
				"runtime %q: no zerops.yaml was read, so its setup %q is unverified in the recipe", r.DevHostname, r.SetupName))
			continue
		}
		declared, err := setupNamesInZeropsYAML(r.ZeropsYAMLBody)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("runtime %q: zerops.yaml does not parse (%v) — its setup is unverified", r.DevHostname, err))
			continue
		}
		if !slices.Contains(declared, r.SetupName) {
			warnings = append(warnings, fmt.Sprintf(
				"runtime %q: setup %q is not declared in its zerops.yaml (declared: %s) — the tier names it anyway; fix the yaml or the recorded setup",
				r.DevHostname, r.SetupName, strings.Join(declared, ", ")))
		}
	}
	return warnings
}

// partSource is the service of the Mate's project a group environment's
// runtime for part stands for — the one whose scale its entry is composed
// from (groupPartFacts): the part's stage, or the dev service of a pair with
// none. A pool's scale is a pool's, never a part's: "" then.
func partSource(r GroupRuntime, part groupPart) string {
	if part.stage != "" {
		return part.stage
	}
	if r.DevPool {
		return ""
	}
	return r.DevHostname
}

// groupTierProjectName names the project a tier creates. The AI Agent tier
// re-creates a MATE — a per-person project (D12) — so it carries the Mate's
// own name; the shared tiers are the group's and carry the group's.
func groupTierProjectName(inputs GroupRecipeInputs, policy groupTierPolicy) string {
	if policy.projectSuffix == "" {
		return firstNonBlank(inputs.MateProjectName, inputs.Name)
	}
	return inputs.Name + " " + policy.projectSuffix
}

// GroupPromotedHostname strips the pair's mode suffix: `apidev`/`apistage`/
// `apipool` → `api`. A shared environment has one runtime per app, not a pair — and it is
// the name a stage's or production's runtime has (measured 2026-09-17: a
// deploy naming `appdev` asked a stage whose runtime is `app`).
func GroupPromotedHostname(hostname string) string {
	for _, suffix := range []string{"-dev", "-stage", "-pool", "stage", "dev", "pool"} {
		if trimmed, ok := strings.CutSuffix(hostname, suffix); ok && trimmed != "" {
			return trimmed
		}
	}
	return hostname
}

func firstNonBlank(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func dedupeStrings(values []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}

// ValidateGroupTier checks the exact tier bytes against the cached publication.
// Composition and targeted edits share this verdict; the caller controls writes.
func ValidateGroupTier(validator *schema.ImportValidator, path, body string) error {
	if validator == nil {
		return fmt.Errorf("%s: validation unavailable; correction: restore access to the published Zerops import schema and retry", path)
	}
	var problems []string
	for _, finding := range validator.Validate(body) {
		where := "tier"
		if finding.Service != "" {
			where = "service " + finding.Service
		}
		problems = append(problems, fmt.Sprintf("%s, %s, instance path %s, schema path %s: %s; correction: %s", where, path, finding.Path, finding.SchemaPath, finding.Message, finding.Correction))
	}
	if len(problems) != 0 {
		return fmt.Errorf("published import schema %s (sha256=%s): %s", validator.SourceURL, validator.Digest, strings.Join(problems, "; "))
	}
	return nil
}

// tierUtilities are the entries the tier (policy) writes for the utilities
// and what each reads with, by priorities, source naming the Mate's project
// and promote naming the environment's runtimes; out are the utilities zcp's
// rule leaves out, each recorded with why: in leftOut where a step brings it
// back, in outside where none of the Mate's does (utilityOut).
func (plan groupPlan) tierUtilities(policy groupTierPolicy, priorities map[string]int, source string, promote func(string) string, leftOut, outside map[string]string) ([]tierEntry, []tierReader, map[string]bool) {
	var ranked []tierEntry
	var readers []tierReader
	out := map[string]bool{}
	for _, u := range plan.utilities {
		if left, why, lasting := plan.utilityOut(policy, u); left {
			switch {
			case why == "":
			case lasting:
				outside[u.Hostname], out[u.Hostname] = why, true
			default:
				leftOut[u.Hostname], out[u.Hostname] = why, true
			}
			continue
		}
		entry, comment := groupUtilityEntry(u, priorities[u.Hostname], source)
		entry, comment = plan.utilityRelease(policy, u, entry, comment)
		if policy.released {
			boundProductionContainers(entry)
		}
		ranked = append(ranked, tierEntry{
			priority: priorities[u.Hostname], comment: comment, entry: entry,
			owner: fmt.Sprintf("runtime %q", u.Hostname), own: u.Hostname, app: u.Hostname,
			vault: func(write valueWriter) []yamlField { return groupVaultFields(u.ServiceEnvs, write) },
		})
		// Its own variables are all the recipe reads of it.
		readers = append(readers, tierReader{hostname: u.Hostname, vault: writtenValues(u.ServiceEnvs, promote, plan.mate)})
	}
	return ranked, readers, out
}

// tierBody is the composed tier's import.yaml as written: a released tier's
// refused when it carries what a release cannot create, and stamped with
// zcp's mark for the Mate's project when one is named.
func (plan groupPlan) tierBody(policy groupTierPolicy, tier groupTier) (string, error) {
	if policy.released {
		if err := releasedTierSources(tier.body, plan.releaseCreates); err != nil {
			return "", err
		}
	}
	if mate := strings.TrimSpace(plan.inputs.MateProjectID); mate != "" {
		return StampTier(tier.body, mate), nil
	}
	return tier.body, nil
}

// hostSet is hosts as a set.
func hostSet(hosts []string) map[string]bool {
	set := make(map[string]bool, len(hosts))
	for _, host := range hosts {
		set[host] = true
	}
	return set
}

// groupHeldBackWhy is why tier is not proposed: each read, by a runtime it
// carries, of a utility it leaves out, and why that utility stays out
// (utilityOut). The way out is the person's: the helper built where a
// release can create it, or the setup reading it no more.
func (plan groupPlan) groupHeldBackWhy(tier groupTier) string {
	reads := make([]string, 0, len(tier.heldBack))
	var whys []string
	mail := ""
	seen := map[string]bool{}
	for _, gap := range tier.heldBack {
		if plan.catchesTestMail(gap.read.host) {
			mail = ". " + TestMailWords
		}
		reads = append(reads, gap.String())
		if host := gap.read.host; !seen[host] {
			seen[host] = true
			whys = append(whys, fmt.Sprintf("%q stays out of it because %s", host, cmp.Or(tier.leftOut[host], tier.outside[host])))
		}
	}
	return fmt.Sprintf("%s, and an environment made from it would start an app that cannot reach it; %s. Until the helper is built where a release can create it, or the setup reads it no more, production is made from the tier main holds%s",
		strings.Join(reads, "; "), strings.Join(whys, "; "), mail)
}

// releaseCreates reports whether HQ's release review creates the service
// host, built from build (its buildFromGit, "" for none) with setup, in
// production (zeropsio/mate-hq:spec/delivery.md, release review): a service
// main's Small Production carries already is no creation, and a managed
// service or one without code needs no build; any other service is built
// from one of the application's repositories in HQ — a part's, or one a
// utility is built from (UtilityAppBuild) — and names its setup.
func (plan groupPlan) releaseCreates(host, build, setup string) bool {
	build = strings.TrimSpace(build)
	if plan.releasedHosts[host] || build == "" {
		return true
	}
	repo, private := publicRepoURL(build)
	if private || repo == "" || strings.TrimSpace(setup) == "" {
		return false
	}
	own := func(raw string) bool {
		got, gotPrivate := publicRepoURL(raw)
		return !gotPrivate && got == repo
	}
	return slices.ContainsFunc(plan.runtimes, func(r GroupRuntime) bool { return own(r.RepoURL) }) ||
		slices.ContainsFunc(plan.utilities, func(u GroupUtility) bool { return u.AppBuild != nil && own(u.AppBuild.RepoURL) })
}

// utilityOut reports whether the tier (policy) leaves utility u out, and
// why where zcp's rule decides it — "" where the person said it serves only
// this Mate. The released tier writes a utility as a release builds it
// (utilityRelease) and leaves out one it could not create there
// (releaseCreates), whatever the person chose for Stage: one whose setup
// main of the app's repository does not declare yet, which committing the
// setup brings back (recipe.Tier.LeftOut, a required step), and one built
// from another repository, which is lasting — production uses the real
// service in its place, and nothing the Mate does changes it, so it is said
// once as a line and never asked again. A utility Small Production on main
// carries already stays as written.
func (plan groupPlan) utilityOut(policy groupTierPolicy, u GroupUtility) (left bool, why string, lasting bool) {
	if !policy.pairs && plan.mateOnly[u.Hostname] {
		return true, "", false
	}
	if !policy.released || plan.releasedHosts[u.Hostname] || strings.TrimSpace(u.BuildFromGit) == "" {
		return false, "", false
	}
	if u.AppBuild == nil {
		return true, fmt.Sprintf("a release creates production only from this app's own code, and %q is built from another repository (%s): production uses the real service in its place, and runs this helper only once it is built from one of this app's repositories",
			u.Hostname, u.BuildFromGit), true
	}
	declared, _ := setupNamesInZeropsYAML(u.AppBuild.MainZeropsYAML)
	if !slices.Contains(declared, u.AppBuild.Setup) {
		return true, fmt.Sprintf("a release builds %q from main of this app's repository %s with setup %q, which the zerops.yaml there does not declare yet: commit that setup to its main",
			u.Hostname, u.AppBuild.RepoURL, u.AppBuild.Setup), false
	}
	return false, "", false
}

// utilityRelease is entry, utility u's as the project runs it, as the
// released tier writes it: built from the application's repository in HQ
// with its setup, which a release pins, where u is built from one; as it is
// otherwise.
func (plan groupPlan) utilityRelease(policy groupTierPolicy, u GroupUtility, entry map[string]any, comment string) (map[string]any, string) {
	if !policy.released || u.AppBuild == nil || plan.releasedHosts[u.Hostname] {
		return entry, comment
	}
	entry["buildFromGit"] = u.AppBuild.RepoURL
	entry["zeropsSetup"] = u.AppBuild.Setup
	return entry, ""
}

// releasedTierSources refuses a released tier (body) carrying a service HQ's
// release review would refuse to create (releaseCreates), naming each, so
// nothing the review would stop is ever written.
func releasedTierSources(body string, creates func(host, build, setup string) bool) error {
	var doc struct {
		Services []struct {
			Hostname     string `yaml:"hostname"`
			BuildFromGit string `yaml:"buildFromGit"`
			ZeropsSetup  string `yaml:"zeropsSetup"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(body), &doc); err != nil {
		return fmt.Errorf("read the production tier: %w", err)
	}
	var refused []string
	for _, s := range doc.Services {
		if !creates(s.Hostname, s.BuildFromGit, s.ZeropsSetup) {
			refused = append(refused, s.Hostname)
		}
	}
	if len(refused) > 0 {
		return fmt.Errorf("it would carry %s, which a release cannot create (a release creates production only from managed services, services without code and this app's own repositories with the setup each names): left unwritten", strings.Join(refused, ", "))
	}
	return nil
}
