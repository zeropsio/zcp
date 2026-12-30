package workflow

import (
	"slices"

	"github.com/zeropsio/zcp/internal/topology"
)

// DeployDelivery is the high-level delivery model for one resolved deploy.
//
//   - direct: zcli push from agent (synchronous, runs the build now)
//   - git-push: commit + push to remote, build runs async on a CI integration
//   - manual: ZCP does not initiate the deploy; agent yields to the user
//
// Distinct from `deploy_strategy_gate.go`'s wire-level `strategy=` param of
// `zerops_deploy` (only `""` / `"git-push"` are valid there) — Delivery is
// the workflow-side projection that also covers `manual` and the
// first-deploy-bypass override.
type DeployDelivery string

const (
	DeployDeliveryDirect  DeployDelivery = "direct"
	DeployDeliveryGitPush DeployDelivery = "git-push"
	DeployDeliveryManual  DeployDelivery = "manual"
)

// deployToolName is the MCP tool a direct or git-push delivery calls.
const deployToolName = "zerops_deploy"

// DeployIntent is the resolved projection of (ServiceSnapshot, target) onto
// the concrete deploy command shape. Centralizes the (mode, deploy-class,
// source, target, setup) inference that was previously scattered across
// build_plan.go::deployActionFor, workflow_build_integration handler
// responses, and various verify/record-deploy call sites.
//
// Constructed via Resolve(target, services). Pure function — no I/O, no
// platform calls; reads only ServiceSnapshot fields plus the surrounding
// services list (for paired-mode dev-half lookup when target is a stage).
//
// Wired through build_plan.go in this phase. Later phases route auto-close
// gate, build-integration targeting, verify, and record-deploy through the
// resolved fields. See plan
// `plans/git-push-deploy-flow-redesign-2026-05-19.md`.
type DeployIntent struct {
	// Delivery is the high-level delivery model.
	Delivery DeployDelivery

	// PushSource is the hostname that originates the push: the dev half of a
	// standard pair, a single-service mode (simple/dev/local-*), or the dev
	// half found by reverse-lookup when target is a stage half. Empty when
	// the target is a stage half whose paired dev is missing from services.
	// For a pair whose dev half is a pool it is the sole held lease's alias,
	// or empty when there is no unambiguous source (SourcePool).
	PushSource string

	// SourceChoices holds the leases reported held when more than one could
	// contain the work. An unverified choice must be checked before use.
	SourceChoices []LeaseSnapshot

	// SourcePool is set when the target's pair has a dev pool for its dev
	// half (ServiceSnapshot.DevIsPool) — on the stage and on the pool half
	// alike: the deploy's source is a lease of this pool, never the pool
	// itself (docs/spec-workflows.md §8 PS-3, §13).
	SourcePool string

	// BuildTarget is the hostname whose runtime actually receives the build:
	// stage half for a standard pair (cross-deploy), or the same as
	// PushSource for self-deploy modes. Empty for local-only with no linked
	// Zerops runtime.
	BuildTarget string

	// PushSetup is the zerops.yaml setup name used during the local push
	// pre-flight. Empty when the source/target share a setup (self-deploy)
	// — the deploy tool defaults to the target's hostname.
	PushSetup string

	// BuildSetup is the zerops.yaml setup name the builder consumes when
	// building BuildTarget. "prod" for standard-pair cross-deploy
	// (matches the develop-close-mode-auto-standard cadence); empty for
	// self-deploy (builder defaults to the hostname).
	BuildSetup string

	// StageBuilds is set only under git-push from the dev half of a pair
	// with more than one stage: every stage in Stages order, each with its
	// setup (one commit, all parts — spec-mate §2.8a). BuildTarget and
	// BuildSetup are its first entry. Read it through Builds.
	StageBuilds []topology.StageRef

	// DeployTool is the MCP tool name. Always "zerops_deploy" for direct /
	// git-push deliveries; empty for manual.
	DeployTool string

	// DeployArgs is the pre-rendered argument map matching DeployTool's
	// schema. Nil for manual delivery.
	DeployArgs map[string]string

	// EventsService is the hostname to pass to zerops_events for build /
	// runtime observation. Always BuildTarget when non-empty.
	EventsService string

	// RecordDeployTarget is the hostname to pass to action="record-deploy"
	// after an async build lands. Populated when RequiresAsyncAck=true;
	// empty for synchronous deliveries (no record-deploy required).
	RecordDeployTarget string

	// VerifyTarget is the hostname to pass to zerops_verify after deploy.
	// Always BuildTarget when non-empty.
	VerifyTarget string

	// RequiresAsyncAck is true when this delivery returns before the build
	// has landed and the agent must observe zerops_events + call
	// action="record-deploy" to advance the work-session. True for
	// git-push delivery; false for direct.
	RequiresAsyncAck bool

	// FirstDeployBypass selects direct delivery when planning a first deploy.
	FirstDeployBypass bool
}

// Resolve computes a DeployIntent for the target snapshot, using services as
// the lookup table for paired-mode info (the dev half of a stage target).
//
// Pure function. Caller passes the snapshot from envelope; resolver does no
// I/O.
//
// Behavior matrix (the delivery LADDER × closeMode × deployed —
// spec-git-delivery-target §2):
//
//	closeMode=manual                     → Delivery=manual (user owns the loop)
//	!deployed (any mode)                 → Delivery=direct (first-deploy bypass, D2a)
//	CodeInHQ (any git-push state)        → Delivery=direct (its push is plain git)
//	GitPushState=configured (L1/L2)      → Delivery=git-push — push is the
//	                                       terminal act for auto AND unset
//	                                       close-modes alike (S5 cell superseded)
//	GitPushState!=configured (L0)        → Delivery=direct (artifact flow)
//
// Push-vs-build mapping (by Mode):
//
//	ModeStandard (dev half) → PushSource=self, BuildTarget=FirstStage
//	                          (cross-deploy under direct; remote build
//	                          under git-push — both target the stage runtime)
//	ModeStage (build target) → PushSource=findDevHalfForStage, BuildTarget=self,
//	                           BuildSetup="prod"
//	ModeSimple / ModeDev    → PushSource=BuildTarget=self
//	ModeLocalStage          → PushSource=self (project name; local CWD),
//	                          BuildTarget=FirstStage
//	ModeLocalOnly           → PushSource=self, BuildTarget="" (no Zerops target)
//	unset/empty             → PushSource=BuildTarget=self (defensive default)
//
// Phase 1 wires this through build_plan only and preserves today's
// deployActionFor output 1:1; later phases activate the git-push delivery
// branch and the paired BuildTarget for standard dev halves.
//
// A pair whose dev half is a pool resolves through resolvePoolPair: Resolve
// knows no leases, so its stage names the pool to lease from
// (ResolveWithLeases fills the source).
func Resolve(target ServiceSnapshot, services []ServiceSnapshot) DeployIntent {
	return ResolveWithLeases(target, services, nil)
}

// ResolveWithLeases is Resolve knowing the leases zcp holds — the envelope's
// leases[] — so a stage whose pair's dev half is a pool takes its sole held
// lease as its source, or leaves the choice open. Every other target resolves
// as Resolve does.
func ResolveWithLeases(target ServiceSnapshot, services []ServiceSnapshot, leases []LeaseSnapshot) DeployIntent {
	return resolveIntent(target, services, leases, !target.Deployed)
}

// ResolveAfterDeploy identifies what the configured delivery builds.
// A missing live reading says nothing about whether this is a first deploy.
func ResolveAfterDeploy(target ServiceSnapshot, services []ServiceSnapshot) DeployIntent {
	return resolveIntent(target, services, nil, false)
}

func resolveIntent(target ServiceSnapshot, services []ServiceSnapshot, leases []LeaseSnapshot, firstDeployBypass bool) DeployIntent {
	if intent, ok := resolvePoolPair(target, services, leases, firstDeployBypass); ok {
		return intent
	}
	intent := DeployIntent{
		DeployTool:        deployToolName,
		FirstDeployBypass: firstDeployBypass,
	}

	intent.Delivery = resolveDelivery(target, intent.FirstDeployBypass)

	// Push-source / build-target computation. BuildTarget depends on
	// (Mode, Delivery): under direct delivery a standard-pair dev half
	// deploys to itself (the stage half receives its own cross-deploy as
	// a separate step), but under git-push delivery the dev half's push
	// causes the stage half to rebuild from the remote — no local
	// cross-deploy from dev. The stage half always builds on itself.
	switch target.Mode {
	case topology.ModeStage:
		intent.PushSource = findDevHalfForStage(target.Hostname, services)
		intent.BuildTarget = target.Hostname
		// WF-1: honor the canonical setup name recorded on the snapshot
		// (set-default-setup → meta.SetupNameFor(stage) → snap.SetupName);
		// fall back to the recipe convention only when unset.
		intent.BuildSetup = setupOrDefault(target.SetupName, RecipeSetupProd)
	case topology.ModeStandard, topology.ModeLocalStage:
		intent.PushSource = target.Hostname
		// PushSetup names the SOURCE-side setup block used by the local
		// push pre-flight (zerops.yaml validation before transmit).
		// Recipe-derived yamls use `dev` on the source half; legacy
		// single-runtime adoptions use the hostname. The deploy tool
		// defaults to hostname-as-setup when omitted, which fails on
		// recipe-style yamls — so always emit explicitly. WF-1: prefer the
		// canonical name recorded on the snapshot over the recipe default.
		intent.PushSetup = setupOrDefault(target.SetupName, RecipeSetupDev)
		if intent.Delivery == DeployDeliveryGitPush && target.FirstStage().Hostname != "" {
			// Remote push → the pair's builds run from git, the first being
			// the one the single-target fields name.
			builds := pushBuilds(target)
			intent.BuildTarget, intent.BuildSetup = builds[0].Hostname, builds[0].SetupName
			if len(builds) > 1 {
				intent.StageBuilds = builds
			}
		} else {
			// Direct delivery (or git-push without a paired stage):
			// dev half deploys to itself.
			intent.BuildTarget = target.Hostname
		}
	case topology.ModeLocalOnly:
		intent.PushSource = target.Hostname
		// No Zerops runtime linked — BuildTarget stays empty so callers
		// can branch on it (build-integration must refuse until
		// adopt-local links a stage).
	case topology.ModeDev, topology.ModeSimple:
		// Single-service shapes: dev container (legacy ModeDev) or simple
		// single-runtime; both self-deploy.
		intent.PushSource = target.Hostname
		intent.BuildTarget = target.Hostname
	default:
		// Empty Mode or any future variant: single-service fallback.
		intent.PushSource = target.Hostname
		intent.BuildTarget = target.Hostname
	}

	switch intent.Delivery {
	case DeployDeliveryDirect:
		// Phase 1 parity: emit the same args today's deployActionFor
		// emits. Cross-deploy when PushSource != BuildTarget AND the
		// target is the stage half (PushSource was reverse-looked-up);
		// self-deploy otherwise.
		if target.Mode == topology.ModeStage && intent.PushSource != "" {
			intent.DeployArgs = map[string]string{
				"sourceService": intent.PushSource,
				"targetService": intent.BuildTarget,
				"setup":         intent.BuildSetup,
			}
		} else {
			intent.DeployArgs = map[string]string{
				"targetService": target.Hostname,
			}
		}
		intent.EventsService = target.Hostname
		intent.VerifyTarget = target.Hostname
	case DeployDeliveryGitPush:
		// Emit setup=<PushSetup> so the local push pre-flight validates
		// against the source-side setup block (e.g. "dev" for recipe-
		// style standard pairs). Without this the deploy tool defaults
		// setup to the target hostname, which fails on recipe yamls
		// (setup blocks are `dev`/`prod`, not the hostname).
		intent.DeployArgs = map[string]string{
			"targetService": intent.PushSource,
			"strategy":      "git-push",
		}
		if intent.PushSetup != "" {
			intent.DeployArgs["setup"] = intent.PushSetup
		}
		intent.EventsService = intent.BuildTarget
		intent.RecordDeployTarget = intent.BuildTarget
		intent.VerifyTarget = intent.BuildTarget
		intent.RequiresAsyncAck = true
	case DeployDeliveryManual:
		intent.DeployTool = ""
		intent.DeployArgs = nil
	}

	return intent
}

// resolvePoolPair resolves a target of a pair whose dev half is a pool;
// false for every other target.
//
//   - The pool half builds nothing and is no push source: nothing deploys
//     from a pool, and a deploy to it (its image) is no develop step.
//   - The stage builds on itself from a held lease of the pool — a
//     cross-deploy from the alias — whatever the pair's git-push state: a
//     git-push from a lease is refused (DP-6), so the lease's cross-deploy is
//     the stage's deploy. With no lease held or several to choose from there
//     is no source: PushSource stays empty and no tool call is rendered. A
//     manual close mode stays the user's.
func resolvePoolPair(target ServiceSnapshot, services []ServiceSnapshot, leases []LeaseSnapshot, firstDeployBypass bool) (DeployIntent, bool) {
	if target.DevIsPool {
		return DeployIntent{
			Delivery:          resolveDelivery(target, firstDeployBypass),
			SourcePool:        target.Hostname,
			FirstDeployBypass: firstDeployBypass,
		}, true
	}
	if target.Mode != topology.ModeStage {
		return DeployIntent{}, false
	}
	dev, ok := pairDevHalf(target.Hostname, services)
	if !ok || !dev.DevIsPool {
		return DeployIntent{}, false
	}
	source, choices := heldLeaseOf(dev.Hostname, leases)
	intent := DeployIntent{
		Delivery:          DeployDeliveryDirect,
		PushSource:        source,
		SourceChoices:     choices,
		SourcePool:        dev.Hostname,
		BuildTarget:       target.Hostname,
		BuildSetup:        setupOrDefault(target.SetupName, RecipeSetupProd),
		EventsService:     target.Hostname,
		VerifyTarget:      target.Hostname,
		FirstDeployBypass: firstDeployBypass,
	}
	if target.CloseDeployMode == topology.CloseModeManual {
		intent.Delivery = DeployDeliveryManual
		return intent, true
	}
	if intent.PushSource != "" {
		intent.DeployTool = deployToolName
		intent.DeployArgs = map[string]string{
			"sourceService": intent.PushSource,
			"targetService": intent.BuildTarget,
			"setup":         intent.BuildSetup,
		}
	}
	return intent, true
}

// heldLeaseOf resolves a sole verified lease, or lists the leases reported
// held, in the envelope's order. It never guesses between them.
func heldLeaseOf(pool string, leases []LeaseSnapshot) (string, []LeaseSnapshot) {
	var held []LeaseSnapshot
	for _, l := range leases {
		// An unverified lease may be another holder's container by now: never
		// a deploy's source (docs/spec-workflows.md §8 DP-2).
		if l.Pool == pool && l.State == leaseStateHeld {
			held = append(held, l)
		}
	}
	if len(held) == 1 {
		if !held[0].Unverified {
			return held[0].Alias, nil
		}
		return "", nil
	}
	return "", held
}

// Builds is every runtime the deploy builds, each with its setup: every
// stage under git-push from a pair's dev half, otherwise the one BuildTarget;
// none when BuildTarget is empty.
func (i DeployIntent) Builds() []topology.StageRef {
	if len(i.StageBuilds) > 0 {
		return i.StageBuilds
	}
	if i.BuildTarget == "" {
		return nil
	}
	return []topology.StageRef{{Hostname: i.BuildTarget, SetupName: i.BuildSetup}}
}

// setupOrDefault returns the canonical setup-block name when the snapshot
// recorded one (via set-default-setup → meta.PrimarySetupName /
// StageSetupName), else the recipe-convention fallback. WF-1: Resolve used
// to hardcode the fallback unconditionally, so a renamed setup was honored
// by deployPreFlight (which reads meta.SetupNameFor) but NOT by the
// next-action DeployArgs or the committed .github/workflows/zerops.yml —
// baking a permanently-wrong `--setup prod` into CI. Omitting the arg on
// empty is unsafe (the deploy tool then defaults to hostname-as-setup,
// which fails recipe yamls whose blocks are `dev`/`prod`), so the recipe
// convention stays the fallback.
func setupOrDefault(canonical, fallback string) string {
	if canonical != "" {
		return canonical
	}
	return fallback
}

// resolveDelivery picks the delivery model from the LADDER
// (spec-git-delivery-target §2): once GitPushState=configured, the repo
// is the source of truth and PUSH is the terminal act — for EVERY
// close-mode except manual (which yields the whole loop to the user).
// This deliberately supersedes the S5 orthogonality cell ("configured
// push can coexist with auto-self-deploy close") — that cell was the
// bug factory: ZCP self-deploys minted never-pushed `deploy` commits, so
// the repo permanently trailed the container and head-not-pushed was the
// EXPECTED launch state (maintainer-confirmed 2026-06-10). CloseDeployMode is
// reduced to done-ness ownership; the legacy git-push value folds into
// auto at meta parse (foldLegacyCloseMode).
//
// First-deploy bypass still overrides (D2a): git-push needs committed
// code + a configured remote that don't exist before the first deploy.
//
// Code kept in a Mate's HQ is always direct: zerops_deploy refuses its
// git-push, and a push to HQ builds nothing.
func resolveDelivery(target ServiceSnapshot, firstDeployBypass bool) DeployDelivery {
	if target.CloseDeployMode == topology.CloseModeManual {
		return DeployDeliveryManual
	}
	if firstDeployBypass || target.CodeInHQ {
		return DeployDeliveryDirect
	}
	if target.Mode == topology.ModeStage && target.CIBuildTarget != "" && target.CIBuildTarget != target.Hostname {
		return DeployDeliveryDirect // CI builds another half: no push reaches this stage
	}
	if target.GitPushState == topology.GitPushConfigured {
		return DeployDeliveryGitPush
	}
	return DeployDeliveryDirect
}

// pushBuilds is what a push from a pair's dev half builds: every stage, each
// with its setup ("prod" by recipe convention when none is recorded), or the
// one half CI was told to build. The pair has a stage.
func pushBuilds(dev ServiceSnapshot) []topology.StageRef {
	stages := make([]topology.StageRef, 0, len(dev.Stages))
	for _, stage := range dev.Stages {
		stages = append(stages, topology.StageRef{Hostname: stage.Hostname, SetupName: setupOrDefault(stage.SetupName, RecipeSetupProd)})
	}
	if dev.CIBuildTarget == dev.Hostname {
		return []topology.StageRef{{Hostname: dev.Hostname, SetupName: setupOrDefault(dev.SetupName, stages[0].SetupName)}}
	}
	if i := slices.IndexFunc(stages, func(s topology.StageRef) bool { return s.Hostname == dev.CIBuildTarget }); i >= 0 {
		return stages[i : i+1]
	}
	return stages
}
