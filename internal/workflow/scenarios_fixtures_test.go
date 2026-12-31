package workflow

// Canonical scenario envelope fixtures for atom-corpus-verification
// Phase 1 (plans/atom-corpus-verification-2026-05-02.md). Each fixture
// pins an envelope shape that drives one rendered golden file at
// testdata/atom-goldens/<scenario-id>.md.
//
// Service order is behavior — fixtures deliberately set
// `Services []ServiceSnapshot` and `WorkSession.Services` order to
// match the golden's expected render order. compute_envelope.go sorts
// services by hostname; build_plan.go iterates work-session order.
// Disagreement between fixture order and intended render is a fixture
// bug, not a synthesizer bug.
//
// New scenarios append at the bottom. Removed scenarios drop the fixture
// and the golden file in one commit.

import (
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// canonicalGoldenScenarios returns the canonical scenarios pinned by the
// golden corpus. The list is composed from per-phase
// helpers (idle/bootstrap/develop/strategy-setup/export) so the
// per-phase fixtures stay grouped and the parent function stays
// readable. Defined as a function (not a package-level slice) so the
// time-seeded fixtures below stay test-time only and don't leak into
// LoadAtomCorpus' init path.
func canonicalGoldenScenarios() []goldenScenario {
	out := make([]goldenScenario, 0, 30)
	out = append(out, idleGoldenScenarios()...)
	out = append(out, bootstrapGoldenScenarios()...)
	out = append(out, developGoldenScenarios()...)
	out = append(out, strategySetupGoldenScenarios()...)
	out = append(out, exportGoldenScenarios()...)
	out = append(out, launchProductionGoldenScenarios()...)
	out = append(out, poolMigrateGoldenScenarios()...)
	return out
}

// idleGoldenScenarios returns the 5 scenarios that pin atoms firing
// when no active workflow session exists (PhaseIdle).
func idleGoldenScenarios() []goldenScenario {
	return []goldenScenario{
		{
			id:          "idle/empty",
			description: "Fresh project, no services bootstrapped or adopted yet.",
			envelope: StateEnvelope{
				Phase:        PhaseIdle,
				Environment:  EnvContainer,
				IdleScenario: IdleEmpty,
			},
		},
		{
			id:          "idle/empty-mate",
			description: "Fresh Mate, no part of the app yet: the one call that starts it.",
			envelope: StateEnvelope{
				Phase:        PhaseIdle,
				Environment:  EnvContainer,
				Mate:         true,
				IdleScenario: IdleEmpty,
			},
		},
		{
			id:          "idle/bootstrapped-with-managed",
			description: "Idle project with one runtime + one managed dep, both bootstrapped and deployed.",
			envelope: StateEnvelope{
				Phase:        PhaseIdle,
				Environment:  EnvContainer,
				IdleScenario: IdleBootstrapped,
				Services: []ServiceSnapshot{
					fixSnapBootstrappedDeployed("appdev", "nodejs@22", topology.RuntimeDynamic, topology.ModeDev),
					fixSnapManaged("db", "postgresql@16"),
				},
			},
		},
		{
			id:          "idle/adopt-only",
			description: "Idle project with one unmanaged runtime — eligible for adoption.",
			envelope: StateEnvelope{
				Phase:        PhaseIdle,
				Environment:  EnvContainer,
				IdleScenario: IdleAdopt,
				Services: []ServiceSnapshot{
					{
						Hostname:     "appdev",
						TypeVersion:  "nodejs@22",
						RuntimeClass: topology.RuntimeDynamic,
						Status:       platform.ReadServiceStatus("ACTIVE"),
					},
				},
			},
		},
		{
			id:          "idle/dev-pool-only",
			description: "Idle project whose only runtimes are two parts' dev pools beside a managed database — nothing to bootstrap or adopt; each part is worked on in a leased container.",
			envelope: StateEnvelope{
				Phase:        PhaseIdle,
				Environment:  EnvContainer,
				IdleScenario: IdleScenario("dev-pool"),
				Services: []ServiceSnapshot{
					fixSnapManaged("db", "postgresql@18"),
					fixSnapPool("hqpool", "swarm@1"),
					fixSnapPool("webpool", "swarm@1"),
				},
			},
		},
		{
			id:          "idle/incomplete-resume",
			description: "Idle project with one resumable runtime — bootstrap session interrupted before completion.",
			envelope: StateEnvelope{
				Phase:        PhaseIdle,
				Environment:  EnvContainer,
				IdleScenario: IdleIncomplete,
				Services: []ServiceSnapshot{
					{
						Hostname:     "appdev",
						TypeVersion:  "nodejs@22",
						RuntimeClass: topology.RuntimeDynamic,
						Resumable:    true,
					},
				},
			},
		},
		{
			id:          "idle/mate-dev-pool",
			description: "A Mate's idle project whose part is a dev pool, worked on in a lease.",
			envelope: StateEnvelope{
				Phase:        PhaseIdle,
				Environment:  EnvContainer,
				Mate:         true,
				IdleScenario: IdleBootstrapped,
				Services:     []ServiceSnapshot{fixSnapPool("partpool", "swarm@1")},
			},
		},
	}
}

// bootstrapGoldenScenarios returns the 6 scenarios pinning atoms that
// fire across the recipe / classic / adopt routes during PhaseBootstrap
// Active.
func bootstrapGoldenScenarios() []goldenScenario {
	return []goldenScenario{
		{
			id:          "bootstrap/classic/new-part-of-pair",
			description: "Classic route, discover step, in a project whose single-part standard pair is deployed — a new part of that repo is a stage of the pair.",
			envelope: StateEnvelope{
				Phase:       PhaseBootstrapActive,
				Environment: EnvContainer,
				Bootstrap:   &BootstrapSessionSummary{Route: BootstrapRouteClassic, Step: StepDiscover},
				Services:    fixSnapDeployedPairAuto("appdev", "appstage", "nodejs@22"),
			},
		},
		{
			id:          "bootstrap/recipe/provision",
			description: "Recipe route, provision step in progress, target service ACTIVE awaiting first deploy.",
			envelope: StateEnvelope{
				Phase:       PhaseBootstrapActive,
				Environment: EnvContainer,
				Bootstrap: &BootstrapSessionSummary{
					Route: BootstrapRouteRecipe,
					Step:  StepProvision,
				},
				Services: []ServiceSnapshot{
					{
						Hostname:     "appdev",
						TypeVersion:  "nodejs@22",
						RuntimeClass: topology.RuntimeDynamic,
						Status:       platform.ReadServiceStatus("ACTIVE"),
						Bootstrapped: true,
					},
				},
			},
		},
		{
			id:          "bootstrap/recipe/close",
			description: "Recipe route, close step — bootstrap finishing, agent prompted for handoff to develop.",
			envelope: StateEnvelope{
				Phase:       PhaseBootstrapActive,
				Environment: EnvContainer,
				Bootstrap: &BootstrapSessionSummary{
					Route: BootstrapRouteRecipe,
					Step:  StepClose,
				},
				Services: []ServiceSnapshot{
					fixSnapBootstrappedDeployed("appdev", "nodejs@22", topology.RuntimeDynamic, topology.ModeDev),
				},
			},
		},
		{
			id:          "bootstrap/classic/discover-standard-dynamic",
			description: "Classic route, discover step — agent inspecting an empty project for a dynamic runtime in mode=standard.",
			envelope: StateEnvelope{
				Phase:       PhaseBootstrapActive,
				Environment: EnvContainer,
				Bootstrap: &BootstrapSessionSummary{
					Route: BootstrapRouteClassic,
					Step:  StepDiscover,
				},
			},
		},
		{
			id:          "bootstrap/classic/provision-local",
			description: "Classic route, provision step on a local-machine env (no Zerops container).",
			envelope: StateEnvelope{
				Phase:       PhaseBootstrapActive,
				Environment: EnvLocal,
				Bootstrap: &BootstrapSessionSummary{
					Route: BootstrapRouteClassic,
					Step:  StepProvision,
				},
			},
		},
		{
			id:          "bootstrap/adopt/discover-existing-pair",
			description: "Adopt route, discover step — pre-existing dev/stage pair present in the project, agent adopting.",
			envelope: StateEnvelope{
				Phase:       PhaseBootstrapActive,
				Environment: EnvContainer,
				Bootstrap: &BootstrapSessionSummary{
					Route: BootstrapRouteAdopt,
					Step:  StepDiscover,
				},
				Services: []ServiceSnapshot{
					{
						Hostname:     "appdev",
						TypeVersion:  "nodejs@22",
						RuntimeClass: topology.RuntimeDynamic,
						Status:       platform.ReadServiceStatus("ACTIVE"),
					},
					{
						Hostname:     "appstage",
						TypeVersion:  "nodejs@22",
						RuntimeClass: topology.RuntimeDynamic,
						Status:       platform.ReadServiceStatus("ACTIVE"),
					},
				},
			},
		},
		{
			id:          "bootstrap/adopt/provision",
			description: "Adopt route, provision step — complete step=provision just returned; agent checks the adopted runtime's repo state before reporting adopt done.",
			envelope: StateEnvelope{
				Phase:       PhaseBootstrapActive,
				Environment: EnvContainer,
				Bootstrap: &BootstrapSessionSummary{
					Route: BootstrapRouteAdopt,
					Step:  StepProvision,
				},
				Services: []ServiceSnapshot{
					{
						Hostname:     "appdev",
						TypeVersion:  "nodejs@22",
						RuntimeClass: topology.RuntimeDynamic,
						Status:       platform.ReadServiceStatus("ACTIVE"),
						Bootstrapped: true,
					},
				},
			},
		},
	}
}

// developGoldenScenarios returns the 12 scenarios pinning atoms across
// the develop-active and develop-closed-auto phases — first-deploy,
// steady-state, pair shapes, git-push variants, failure-tier, scope
// narrowing, and closure reasons.
func developGoldenScenarios() []goldenScenario {
	return []goldenScenario{
		{
			id:          "develop/first-deploy-dev-dynamic-container",
			description: "develop-active, dev mode, never-deployed dynamic runtime, in-container.",
			envelope: StateEnvelope{
				Phase:       PhaseDevelopActive,
				Environment: EnvContainer,
				Services: []ServiceSnapshot{
					fixSnapBootstrappedNeverDeployed("appdev", "nodejs@22", topology.RuntimeDynamic, topology.ModeDev),
				},
				WorkSession: fixSession("appdev"),
			},
		},
		{
			id:          "develop/first-deploy-unset-decision",
			description: "develop-active, dev mode, never-deployed dynamic runtime, close-mode UNSET — the dominant first-develop-start state. The DECISION atom must fire here (B5: deployStates axis removed).",
			envelope: StateEnvelope{
				Phase:       PhaseDevelopActive,
				Environment: EnvContainer,
				Services: []ServiceSnapshot{
					fixSnapBootstrappedNeverDeployedUnset("appdev", "nodejs@22", topology.RuntimeDynamic, topology.ModeDev),
				},
				WorkSession: fixSession("appdev"),
			},
		},
		{
			id:          "develop/first-deploy-recipe-implicit-standard",
			description: "develop-active, mode=standard pair, php-nginx implicit-webserver runtime + db, never-deployed; bootstrap arrived via recipe route.",
			envelope: StateEnvelope{
				Phase:       PhaseDevelopActive,
				Environment: EnvContainer,
				Services: append(
					fixSnapBootstrappedNeverDeployedPair("appdev", "appstage", "php-nginx@8.4", topology.RuntimeImplicitWeb),
					fixSnapManaged("db", "postgresql@16"),
				),
				// A3-F1 fix: production session-start auto-expands a standard
				// pair to BOTH halves (per workflow_develop.go:301-323; pinned
				// by workflow_develop_test.go:341-361). Fixture matches.
				WorkSession: fixSession("appdev", "appstage"),
			},
		},
		{
			id:          "develop/standup-stage-out-of-scope",
			description: "A Mate's stand-up: an adopted standard pair imported without code (never deployed, close-mode unset), develop started with the stage half out of scope — what a Mate's develop start does by itself. The dev half's first deploy, no promotion.",
			envelope: StateEnvelope{
				Phase:       PhaseDevelopActive,
				Environment: EnvContainer,
				Mate:        true,
				Services:    fixSnapStandUpPair("appdev", "appstage", false, topology.CloseModeUnset, topology.GitPushUnconfigured),
				WorkSession: fixStandUpSession("appdev", "appstage"),
			},
		},
		{
			id:          "develop/stage-out-of-scope",
			description: "Outside a Mate, a standard pair whose dev half deployed and whose stage half the session left out of scope: the work ends at dev and the person can ask for the stage next.",
			envelope: StateEnvelope{
				Phase:       PhaseDevelopActive,
				Environment: EnvContainer,
				Services:    fixSnapStandUpPair("appdev", "appstage", true, topology.CloseModeAuto, topology.GitPushUnconfigured),
				WorkSession: fixStandUpSession("appdev", "appstage"),
			},
		},
		{
			id:          "develop/standup-dev-deployed-wired",
			description: "A Mate's stand-up after its dev half deployed, in a Mate wired to its HQ (push configured, close-mode auto) with the stage half still out of scope and never deployed — no delivery, no promotion, no first-deploy branch held open by the stage.",
			envelope: StateEnvelope{
				Phase:       PhaseDevelopActive,
				Environment: EnvContainer,
				Mate:        true,
				Services:    keptInHQ(fixSnapStandUpPair("appdev", "appstage", true, topology.CloseModeAuto, topology.GitPushConfigured)),
				WorkSession: fixStandUpSession("appdev", "appstage"),
			},
		},
		{
			id:          "develop/mate-pair-in-hq",
			description: "A Mate's deployed standard pair with its code in HQ, both halves in scope: the dev half deploys itself, the code goes to HQ by plain git, zcp alone deploys the stage.",
			envelope: StateEnvelope{
				Phase:       PhaseDevelopActive,
				Environment: EnvContainer,
				Mate:        true,
				Services:    keptInHQ(fixSnapDeployedPairAuto("shopdev", "shopstage", "bun@1.2")),
				WorkSession: fixSession("shopdev", "shopstage"),
			},
		},
		{
			id:          "develop/monorepo-three-parts",
			description: "A standard pair whose repo holds three deployable parts (web, api, worker) — one dev service, three stages; the dev half deployed. The guidance points to the monorepo playbook.",
			envelope: StateEnvelope{
				Phase:       PhaseDevelopActive,
				Environment: EnvContainer,
				Services:    fixSnapMonorepoPair(),
				WorkSession: fixSession("appdev", "webstage", "apistage", "workerstage"),
			},
		},
		{
			id:          "develop/dev-pool-dev-service",
			description: "A deployed dev-mode service whose project also holds a Swarm pool the part's dev servers run in by lease, and this zcp holds a lease of it. The dev-pool guidance fires only because the work reaches that pool through its lease.",
			envelope: StateEnvelope{
				Phase:       PhaseDevelopActive,
				Environment: EnvContainer,
				Services: []ServiceSnapshot{
					{Hostname: "partdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeDev, Bootstrapped: true, Deployed: true},
					fixSnapPool("devpool", "swarm@1"),
				},
				Leases:      &[]LeaseSnapshot{{Alias: "devpool-1", Pool: "devpool", Branch: "feat", State: "held"}},
				WorkSession: fixSession("partdev"),
			},
		},
		{
			id:          "develop/post-adopt-standard-unset",
			description: "Adopted standard pair, both halves running, close-mode never picked.",
			envelope: StateEnvelope{
				Phase:       PhaseDevelopActive,
				Environment: EnvContainer,
				Services:    fixSnapDeployedPairUnset("appdev", "appstage", "nodejs@22", topology.RuntimeDynamic),
				WorkSession: fixSession("appdev"),
			},
		},
		{
			id:          "develop/mode-expansion-source",
			description: "Deployed simple-mode service running close-mode auto — single-slot non-mutating runtime, common starter shape for a worker / API before considering pair expansion. S8 differentiation: ModeSimple (vs steady-dev's ModeDev) covers the simple arm of develop-mode-expansion's modes:[dev,simple] axis.",
			envelope: StateEnvelope{
				Phase:       PhaseDevelopActive,
				Environment: EnvContainer,
				Services: []ServiceSnapshot{
					fixSnapDeployedSimpleAuto("appdev", "nodejs@22", topology.RuntimeDynamic),
				},
				WorkSession: fixSession("appdev"),
			},
		},
		{
			id:          "develop/steady-dev-auto-container",
			description: "Steady-state dev mode dynamic runtime, close-mode auto, deployed and active in container.",
			envelope: StateEnvelope{
				Phase:       PhaseDevelopActive,
				Environment: EnvContainer,
				Services: []ServiceSnapshot{
					fixSnapDeployedDevAuto("appdev"),
				},
				WorkSession: fixSession("appdev"),
			},
		},
		{
			id:          "develop/standard-auto-pair",
			description: "Standard dev+stage pair, close-mode auto on both halves, both deployed.",
			envelope: StateEnvelope{
				Phase:       PhaseDevelopActive,
				Environment: EnvContainer,
				Services:    fixSnapDeployedPairAuto("appdev", "appstage", "nodejs@22"),
				WorkSession: fixSession("appdev", "appstage"),
			},
		},
		{
			id:          "develop/git-push-configured-webhook",
			description: "Standard pair, GitPushState configured (push is the delivery), BuildIntegration webhook.",
			envelope: StateEnvelope{
				Phase:       PhaseDevelopActive,
				Environment: EnvContainer,
				Services:    fixSnapGitPushIntegration("appdev", "appstage", "nodejs@22", topology.RuntimeDynamic, topology.GitPushConfigured, topology.BuildIntegrationWebhook),
				WorkSession: fixSession("appdev", "appstage"),
			},
		},
		{
			id:          "develop/git-push-broken",
			description: "Standard pair, GitPushState broken — previously-configured credential degraded; agent must repair via git-push-setup before pushing.",
			envelope: StateEnvelope{
				Phase:       PhaseDevelopActive,
				Environment: EnvContainer,
				Services:    fixSnapGitPushIntegration("appdev", "appstage", "nodejs@22", topology.RuntimeDynamic, topology.GitPushBroken, topology.BuildIntegrationWebhook),
				WorkSession: fixSession("appdev", "appstage"),
			},
		},
		{
			id:          "develop/failure-tier-3",
			description: "Active session, third-iteration failure history — three failed deploy attempts on appdev (close-mode auto).",
			envelope: StateEnvelope{
				Phase:       PhaseDevelopActive,
				Environment: EnvContainer,
				Services: []ServiceSnapshot{
					fixSnapBootstrappedNeverDeployed("appdev", "nodejs@22", topology.RuntimeDynamic, topology.ModeDev),
				},
				WorkSession: &WorkSessionSummary{
					Intent:    "deploy",
					Services:  []string{"appdev"},
					CreatedAt: time.Date(2026, 5, 2, 10, 0, 0, 0, time.UTC),
					Deploys: map[string][]DeployInfo{
						"appdev": {
							{At: time.Date(2026, 5, 2, 10, 5, 0, 0, time.UTC), Iteration: 1, End: failed(platform.BuildStatusBuildFailed, "build failed")},
							{At: time.Date(2026, 5, 2, 10, 10, 0, 0, time.UTC), Iteration: 2, End: failed(platform.BuildStatusDeployFailed, "start failed")},
							{At: time.Date(2026, 5, 2, 10, 15, 0, 0, time.UTC), Iteration: 3, End: failed(platform.BuildStatusDeployFailed, "start failed")},
						},
					},
				},
			},
		},
		{
			id:          "develop/multi-service-scope-narrow",
			description: "Project has multiple runtimes; the active work session scopes to a single hostname so per-service axes only fire on that one.",
			envelope: StateEnvelope{
				Phase:       PhaseDevelopActive,
				Environment: EnvContainer,
				Services: []ServiceSnapshot{
					fixSnapDeployedDevAuto("appdev"),
					fixSnapDeployedDevAuto("workerdev"),
				},
				WorkSession: fixSession("appdev"),
			},
		},
		{
			id:          "develop/closed-auto-complete",
			description: "develop-closed-auto phase, close reason auto-complete (all services deployed and verified).",
			envelope: StateEnvelope{
				Phase:       PhaseDevelopClosed,
				Environment: EnvContainer,
				Services: []ServiceSnapshot{
					fixSnapDeployedDevAuto("appdev"),
				},
				WorkSession: &WorkSessionSummary{
					Intent:      "deploy",
					Services:    []string{"appdev"},
					CreatedAt:   time.Date(2026, 5, 2, 9, 0, 0, 0, time.UTC),
					ClosedAt:    fixTimePtr(2026, 5, 2, 9, 30, 0),
					CloseReason: CloseReasonAutoComplete,
				},
			},
		},
		{
			id:          "develop/mate-pair-closed",
			description: "A Mate's pair after its session closed by itself: the dev half is verified, the Draft may still be due.",
			envelope: StateEnvelope{
				Phase:       PhaseDevelopClosed,
				Environment: EnvContainer,
				Mate:        true,
				Services:    keptInHQ(fixSnapStandUpPair("appdev", "appstage", true, topology.CloseModeAuto, topology.GitPushConfigured)),
				WorkSession: &WorkSessionSummary{
					Intent:      "deploy",
					Services:    []string{"appdev"},
					CreatedAt:   time.Date(2026, 5, 2, 9, 0, 0, 0, time.UTC),
					ClosedAt:    fixTimePtr(2026, 5, 2, 9, 30, 0),
					CloseReason: CloseReasonAutoComplete,
				},
			},
		},
		{
			id:          "develop/closed-iteration-cap",
			description: "develop-closed-auto phase, close reason iteration-cap — workflow exhausted retry budget without success.",
			envelope: StateEnvelope{
				Phase:       PhaseDevelopClosed,
				Environment: EnvContainer,
				Services: []ServiceSnapshot{
					fixSnapBootstrappedNeverDeployed("appdev", "nodejs@22", topology.RuntimeDynamic, topology.ModeDev),
				},
				WorkSession: &WorkSessionSummary{
					Intent:      "deploy",
					Services:    []string{"appdev"},
					CreatedAt:   time.Date(2026, 5, 2, 9, 0, 0, 0, time.UTC),
					ClosedAt:    fixTimePtr(2026, 5, 2, 9, 45, 0),
					CloseReason: "iteration-cap",
				},
			},
		},
		{
			id:          "develop/mate-edit-dev-pool",
			description: "A Mate's edit of a part whose dev is a pool: lease, work, push, open a draft, release.",
			envelope: StateEnvelope{
				Phase:       PhaseDevelopEdit,
				Environment: EnvContainer,
				Mate:        true,
				Services:    []ServiceSnapshot{fixSnapPool("partpool", "swarm@1")},
			},
		},
	}
}

// strategySetupGoldenScenarios returns the 2 scenarios that pin
// strategy-setup-phase atoms (git-push provisioning + build-integration
// selection).
func strategySetupGoldenScenarios() []goldenScenario {
	return []goldenScenario{
		{
			id:          "strategy-setup/container-unconfigured",
			description: "strategy-setup phase, in-container, GitPushState unconfigured — agent walks through GIT_TOKEN/.netrc setup.",
			envelope: StateEnvelope{
				Phase:       PhaseStrategySetup,
				Environment: EnvContainer,
				Services: []ServiceSnapshot{
					{
						Hostname:         "appdev",
						TypeVersion:      "nodejs@22",
						RuntimeClass:     topology.RuntimeDynamic,
						Mode:             topology.ModeStandard,
						CloseDeployMode:  retiredCloseModeGitPush,
						GitPushState:     topology.GitPushUnconfigured,
						BuildIntegration: topology.BuildIntegrationNone,
						Bootstrapped:     true,
					},
				},
			},
		},
		{
			id:          "strategy-setup/configured-build-integration",
			description: "strategy-setup phase, GitPushState configured, BuildIntegration none — agent picks webhook vs actions.",
			envelope: StateEnvelope{
				Phase:       PhaseStrategySetup,
				Environment: EnvContainer,
				Services: []ServiceSnapshot{
					{
						Hostname:         "appdev",
						TypeVersion:      "nodejs@22",
						RuntimeClass:     topology.RuntimeDynamic,
						Mode:             topology.ModeStandard,
						CloseDeployMode:  retiredCloseModeGitPush,
						GitPushState:     topology.GitPushConfigured,
						BuildIntegration: topology.BuildIntegrationNone,
						Bootstrapped:     true,
						Deployed:         true,
					},
				},
			},
		},
	}
}

// exportGoldenScenarios returns the 7 scenarios pinning atoms across
// the export workflow's per-call sub-statuses (scope-prompt → variant-
// prompt → scaffold-required → git-push-setup-required → classify-
// prompt → validation-failed → publish-ready). Service shapes follow
// the audit decision in synthesize_export_audit.md (single-entry
// Services for known-target statuses, empty for scope-prompt).
func exportGoldenScenarios() []goldenScenario {
	return []goldenScenario{
		{
			id:          "export/scope-prompt",
			description: "Export workflow first call, no targetService selected — agent picks from runtimes list.",
			envelope: StateEnvelope{
				Phase:        PhaseExportActive,
				Environment:  EnvContainer,
				ExportStatus: topology.ExportStatusScopePrompt,
				// Services empty: target unknown.
			},
		},
		{
			id:          "export/scaffold-required",
			description: "Export workflow, /var/www/zerops.yaml missing — agent must scaffold a minimal yaml first.",
			envelope: StateEnvelope{
				Phase:        PhaseExportActive,
				Environment:  EnvContainer,
				ExportStatus: topology.ExportStatusScaffoldRequired,
				Services: []ServiceSnapshot{
					{
						Hostname:     "appdev",
						TypeVersion:  "nodejs@22",
						RuntimeClass: topology.RuntimeDynamic,
						Mode:         topology.ModeStandard,
						Bootstrapped: true,
					},
				},
			},
		},
		{
			id:          "export/git-push-setup-required",
			description: "Export workflow, GitPushState != configured — agent runs git-push-setup before publish.",
			envelope: StateEnvelope{
				Phase:        PhaseExportActive,
				Environment:  EnvContainer,
				ExportStatus: topology.ExportStatusGitPushSetupRequired,
				Services: []ServiceSnapshot{
					{
						Hostname:     "appdev",
						TypeVersion:  "nodejs@22",
						RuntimeClass: topology.RuntimeDynamic,
						Mode:         topology.ModeStandard,
						GitPushState: topology.GitPushUnconfigured,
						Bootstrapped: true,
					},
				},
			},
		},
		{
			id:          "export/classify-prompt",
			description: "Export workflow, project envs unclassified — agent buckets each env into infrastructure/auto-secret/external-secret/plain-config.",
			envelope: StateEnvelope{
				Phase:        PhaseExportActive,
				Environment:  EnvContainer,
				ExportStatus: topology.ExportStatusClassifyPrompt,
				Services: []ServiceSnapshot{
					{
						Hostname:     "appdev",
						TypeVersion:  "nodejs@22",
						RuntimeClass: topology.RuntimeDynamic,
						Mode:         topology.ModeStandard,
						GitPushState: topology.GitPushConfigured,
						Bootstrapped: true,
					},
				},
			},
		},
		{
			id:          "export/validation-failed",
			description: "Export workflow, schema validation surfaced blocking errors — agent fixes the failing field and re-calls.",
			envelope: StateEnvelope{
				Phase:        PhaseExportActive,
				Environment:  EnvContainer,
				ExportStatus: topology.ExportStatusValidationFailed,
				Services: []ServiceSnapshot{
					{
						Hostname:     "appdev",
						TypeVersion:  "nodejs@22",
						RuntimeClass: topology.RuntimeDynamic,
						Mode:         topology.ModeStandard,
						GitPushState: topology.GitPushConfigured,
						Bootstrapped: true,
					},
				},
			},
		},
		{
			id:          "export/compose-ready",
			description: "Export workflow, bundle composed clean but no probe-proven push capability — bundle handed over for the user to commit (the standalone recipe-repo terminal).",
			envelope: StateEnvelope{
				Phase:        PhaseExportActive,
				Environment:  EnvContainer,
				ExportStatus: topology.ExportStatusComposeReady,
				Services: []ServiceSnapshot{
					{
						Hostname:     "appdev",
						TypeVersion:  "nodejs@22",
						RuntimeClass: topology.RuntimeDynamic,
						Mode:         topology.ModeStandard,
						GitPushState: topology.GitPushUnconfigured,
						Bootstrapped: true,
						Deployed:     true,
					},
				},
			},
		},
		{
			id:          "export/publish-ready",
			description: "Export workflow, bundle composed and validation clean — agent writes yamls, commits, pushes via git-push.",
			envelope: StateEnvelope{
				Phase:        PhaseExportActive,
				Environment:  EnvContainer,
				ExportStatus: topology.ExportStatusPublishReady,
				Services: []ServiceSnapshot{
					{
						Hostname:     "appdev",
						TypeVersion:  "nodejs@22",
						RuntimeClass: topology.RuntimeDynamic,
						Mode:         topology.ModeStandard,
						GitPushState: topology.GitPushConfigured,
						Bootstrapped: true,
						Deployed:     true,
					},
				},
			},
		},
	}
}

// launchProductionGoldenScenarios returns the scenarios that pin the
// launch-production-active phase atom fire-set. The handler emits atoms
// per status, but the phase axis alone is sufficient to cover all six
// launch atoms in one envelope — they share the phase predicate with no
// finer status axis (kept simple for the v1 MVP).
//
// Future iteration: split into per-status fixtures once
// LaunchProductionStatus axis is added to the launch atoms.
func launchProductionGoldenScenarios() []goldenScenario {
	return []goldenScenario{
		{
			id:          "launch-production/active",
			description: "Launch-production workflow mid-flow on a source project — bundle composed, awaiting token acquisition (delegated mint or launch key) for the mutation pipeline.",
			envelope: StateEnvelope{
				Phase:       PhaseLaunchProductionActive,
				Environment: EnvContainer,
				Services: []ServiceSnapshot{
					{
						Hostname:     "appdev",
						TypeVersion:  "nodejs@22",
						RuntimeClass: topology.RuntimeDynamic,
						Mode:         topology.ModeStandard,
						GitPushState: topology.GitPushConfigured,
						Bootstrapped: true,
						Deployed:     true,
					},
				},
			},
		},
	}
}

// poolMigrateGoldenScenarios returns the scenario that pins the
// pool-migrate-active phase atom fire-set. The handler renders its atom per
// step; the phase axis alone selects it.
func poolMigrateGoldenScenarios() []goldenScenario {
	return []goldenScenario{
		{
			id:          "pool-migrate/active",
			description: "Pool-migrate workflow on a part's dev/stage pair — the read side names the provision step and renders the pool's import stanza.",
			envelope: StateEnvelope{
				Phase:       PhasePoolMigrateActive,
				Environment: EnvContainer,
				Services: []ServiceSnapshot{
					{
						Hostname:     "appdev",
						TypeVersion:  "nodejs@22",
						RuntimeClass: topology.RuntimeDynamic,
						Mode:         topology.ModeStandard,
						Stages:       []topology.StageRef{{Hostname: "appstage"}},
						GitPushState: topology.GitPushConfigured,
						Bootstrapped: true,
						Deployed:     true,
					},
				},
			},
		},
	}
}

// ── Fixture helpers ────────────────────────────────────────────────────
//
// Small constructors that compose ServiceSnapshot / WorkSessionSummary
// shapes used across multiple scenarios. They reduce per-scenario
// boilerplate without obscuring the per-fixture distinctions (mode,
// deploy state, close-mode, git-push state, etc.) that drive the
// rendered output.

// fixSnapBootstrappedDeployed returns a deployed bootstrapped runtime
// snapshot in close-mode auto — the post-bootstrap "happy path" shape.
func fixSnapBootstrappedDeployed(hostname, typeVersion string, rc topology.RuntimeClass, mode topology.Mode) ServiceSnapshot {
	return ServiceSnapshot{
		Hostname:        hostname,
		TypeVersion:     typeVersion,
		RuntimeClass:    rc,
		Mode:            mode,
		CloseDeployMode: topology.CloseModeAuto,
		Bootstrapped:    true,
		Deployed:        true,
	}
}

// fixSnapBootstrappedNeverDeployed returns a bootstrapped but never-
// deployed runtime snapshot — first-deploy branch shape.
func fixSnapBootstrappedNeverDeployed(hostname, typeVersion string, rc topology.RuntimeClass, mode topology.Mode) ServiceSnapshot {
	return ServiceSnapshot{
		Hostname:        hostname,
		TypeVersion:     typeVersion,
		RuntimeClass:    rc,
		Mode:            mode,
		CloseDeployMode: topology.CloseModeAuto,
		Bootstrapped:    true,
	}
}

// fixSnapBootstrappedNeverDeployedUnset is the DOMINANT real first-develop-start
// state: bootstrapped, never deployed, close-mode not yet chosen. The DECISION
// atom (develop-strategy-review) must fire here — B5 removed its
// deployStates:[deployed] axis so it no longer locks out exactly this moment.
func fixSnapBootstrappedNeverDeployedUnset(hostname, typeVersion string, rc topology.RuntimeClass, mode topology.Mode) ServiceSnapshot {
	return ServiceSnapshot{
		Hostname:        hostname,
		TypeVersion:     typeVersion,
		RuntimeClass:    rc,
		Mode:            mode,
		CloseDeployMode: topology.CloseModeUnset,
		Bootstrapped:    true,
	}
}

// fixSnapBootstrappedNeverDeployedPair returns BOTH halves of a
// never-deployed standard pair as separate snapshots, matching
// production buildServiceSnapshots which emits one snapshot per
// platform.ServiceStack. The dev half carries StageHostname (per
// buildOneSnapshot:217-219) — the stage half does not. Mode resolves
// to ModeStandard for the dev half and ModeStage for the stage half
// (per ServiceMeta.ModeFor).
func fixSnapBootstrappedNeverDeployedPair(devHost, stageHost, typeVersion string, rc topology.RuntimeClass) []ServiceSnapshot {
	return []ServiceSnapshot{
		{
			Hostname:        devHost,
			TypeVersion:     typeVersion,
			RuntimeClass:    rc,
			Mode:            topology.ModeStandard,
			CloseDeployMode: topology.CloseModeAuto,
			Stages:          []topology.StageRef{{Hostname: stageHost}},
			Bootstrapped:    true,
		},
		{
			Hostname:        stageHost,
			TypeVersion:     typeVersion,
			RuntimeClass:    rc,
			Mode:            topology.ModeStage,
			CloseDeployMode: topology.CloseModeAuto,
			Bootstrapped:    true,
		},
	}
}

// fixSnapDeployedDevAuto returns a deployed dev-mode close-auto snapshot
// (nodejs@22 dynamic runtime — every existing caller uses the same shape;
// inline a snapshot literal if a scenario needs to vary the stack).
func fixSnapDeployedDevAuto(hostname string) ServiceSnapshot {
	return ServiceSnapshot{
		Hostname:        hostname,
		TypeVersion:     "nodejs@22",
		RuntimeClass:    topology.RuntimeDynamic,
		Mode:            topology.ModeDev,
		CloseDeployMode: topology.CloseModeAuto,
		Bootstrapped:    true,
		Deployed:        true,
	}
}

// fixSnapDeployedSimpleAuto returns a deployed simple-mode close-auto
// snapshot. Simple is the single-slot non-mutating mode used for
// workers and immutable APIs; covers the simple arm of any
// modes:[dev, simple] axis (e.g. develop-mode-expansion).
func fixSnapDeployedSimpleAuto(hostname, typeVersion string, rc topology.RuntimeClass) ServiceSnapshot {
	return ServiceSnapshot{
		Hostname:        hostname,
		TypeVersion:     typeVersion,
		RuntimeClass:    rc,
		Mode:            topology.ModeSimple,
		CloseDeployMode: topology.CloseModeAuto,
		Bootstrapped:    true,
		Deployed:        true,
	}
}

// fixSnapDeployedPairAuto returns BOTH halves of a deployed standard
// pair in close-mode auto. Production emits one snapshot per
// ServiceStack; fixtures match that shape so atoms gated on
// modes:[stage] fire on the stage-half snapshot just as they would in
// the live envelope.
func fixSnapDeployedPairAuto(devHost, stageHost, typeVersion string) []ServiceSnapshot {
	return []ServiceSnapshot{
		{
			Hostname:        devHost,
			TypeVersion:     typeVersion,
			RuntimeClass:    topology.RuntimeDynamic,
			Mode:            topology.ModeStandard,
			CloseDeployMode: topology.CloseModeAuto,
			Stages:          []topology.StageRef{{Hostname: stageHost}},
			Bootstrapped:    true,
			Deployed:        true,
		},
		{
			Hostname:        stageHost,
			TypeVersion:     typeVersion,
			RuntimeClass:    topology.RuntimeDynamic,
			Mode:            topology.ModeStage,
			CloseDeployMode: topology.CloseModeAuto,
			Bootstrapped:    true,
			Deployed:        true,
		},
	}
}

// fixSnapDeployedPairUnset returns BOTH halves of a deployed standard
// pair with CloseDeployMode=unset — the post-adopt shape where the
// agent has not yet picked a close mode for either half.
func fixSnapDeployedPairUnset(devHost, stageHost, typeVersion string, rc topology.RuntimeClass) []ServiceSnapshot {
	return []ServiceSnapshot{
		{
			Hostname:        devHost,
			TypeVersion:     typeVersion,
			RuntimeClass:    rc,
			Mode:            topology.ModeStandard,
			CloseDeployMode: topology.CloseModeUnset,
			Stages:          []topology.StageRef{{Hostname: stageHost}},
			Bootstrapped:    true,
			Deployed:        true,
		},
		{
			Hostname:        stageHost,
			TypeVersion:     typeVersion,
			RuntimeClass:    rc,
			Mode:            topology.ModeStage,
			CloseDeployMode: topology.CloseModeUnset,
			Bootstrapped:    true,
			Deployed:        true,
		},
	}
}

// fixSnapGitPushIntegration returns BOTH halves of a standard pair
// with git-push delivery state, parameterized over GitPushState +
// BuildIntegration so a single helper covers configured/webhook and
// broken shapes. Close-mode is auto on both halves — production metas
// can never carry the legacy git-push close-mode (it folds to auto at
// parse), so fixtures must not either.
func fixSnapGitPushIntegration(devHost, stageHost, typeVersion string, rc topology.RuntimeClass, gps topology.GitPushState, bi topology.BuildIntegration) []ServiceSnapshot {
	return []ServiceSnapshot{
		{
			Hostname:         devHost,
			TypeVersion:      typeVersion,
			RuntimeClass:     rc,
			Mode:             topology.ModeStandard,
			CloseDeployMode:  topology.CloseModeAuto,
			GitPushState:     gps,
			BuildIntegration: bi,
			Stages:           []topology.StageRef{{Hostname: stageHost}},
			Bootstrapped:     true,
			Deployed:         true,
		},
		{
			Hostname:         stageHost,
			TypeVersion:      typeVersion,
			RuntimeClass:     rc,
			Mode:             topology.ModeStage,
			CloseDeployMode:  topology.CloseModeAuto,
			GitPushState:     gps,
			BuildIntegration: bi,
			Bootstrapped:     true,
			Deployed:         true,
		},
	}
}

// fixSnapStandUpPair returns both halves of a standard pair in a Mate's
// stand-up: adopted without code, the stage half never deployed, the dev half
// deployed or not as given, both halves carrying the given close-mode and push
// state (a wired Mate's pair reads gitPush=configured once its repository is
// wired; buildIntegration stays none — a push to HQ builds nothing).
func fixSnapStandUpPair(devHost, stageHost string, devDeployed bool, closeMode topology.CloseDeployMode, gitPush topology.GitPushState) []ServiceSnapshot {
	return []ServiceSnapshot{
		{
			Hostname:         devHost,
			TypeVersion:      "nodejs@22",
			RuntimeClass:     topology.RuntimeDynamic,
			Mode:             topology.ModeStandard,
			CloseDeployMode:  closeMode,
			GitPushState:     gitPush,
			BuildIntegration: topology.BuildIntegrationNone,
			Stages:           []topology.StageRef{{Hostname: stageHost}},
			Bootstrapped:     true,
			Deployed:         devDeployed,
		},
		{
			Hostname:         stageHost,
			TypeVersion:      "nodejs@22",
			RuntimeClass:     topology.RuntimeDynamic,
			Mode:             topology.ModeStage,
			CloseDeployMode:  closeMode,
			GitPushState:     gitPush,
			BuildIntegration: topology.BuildIntegrationNone,
			Bootstrapped:     true,
		},
	}
}

// keptInHQ is services with their code kept in a Mate's HQ.
func keptInHQ(services []ServiceSnapshot) []ServiceSnapshot {
	for i := range services {
		services[i].CodeInHQ = true
	}
	return services
}

// fixStandUpSession is a Mate's stand-up session over one pair: both halves
// declared, the stage half out of scope, the intent the Mate app sends.
func fixStandUpSession(devHost, stageHost string) *WorkSessionSummary {
	ws := fixSession(devHost, stageHost)
	ws.Intent = "Stand up development of the project."
	ws.Roles = map[string]string{stageHost: RoleOutOfScope}
	return ws
}

// fixSnapManaged returns a managed-service (DB / cache / etc.) snapshot.
// Bootstrapped=true with no deploy / mode fields — managed services
// don't carry runtime-specific metadata.
func fixSnapManaged(hostname, typeVersion string) ServiceSnapshot {
	return ServiceSnapshot{
		Hostname:     hostname,
		TypeVersion:  typeVersion,
		RuntimeClass: topology.RuntimeManaged,
		Bootstrapped: true,
	}
}

// fixSnapPool returns a Swarm pool snapshot: a pool is infrastructure the
// project holds (never bootstrapped or adopted as an app runtime).
func fixSnapPool(hostname, typeVersion string) ServiceSnapshot {
	return ServiceSnapshot{
		Hostname:     hostname,
		TypeVersion:  typeVersion,
		RuntimeClass: topology.RuntimePool,
		Status:       platform.ReadServiceStatus("ACTIVE"),
	}
}

// fixSession builds a deterministic WorkSessionSummary scoped to the
// supplied hostnames. CreatedAt is fixed at 2026-05-02 09:00 UTC so
// regenerated goldens stay byte-stable across runs (the test never
// uses time.Now via this helper).
func fixSession(hostnames ...string) *WorkSessionSummary {
	return &WorkSessionSummary{
		Intent:    "deploy",
		Services:  hostnames,
		CreatedAt: time.Date(2026, 5, 2, 9, 0, 0, 0, time.UTC),
	}
}

// fixTimePtr returns a *time.Time at the given UTC date for use in
// ClosedAt / similar optional time-pointer fields. Mirrors the
// time.Date constructor signature for inline readability.
func fixTimePtr(year int, month time.Month, day, hour, minute, second int) *time.Time {
	t := time.Date(year, month, day, hour, minute, second, 0, time.UTC)
	return &t
}

// fixSnapMonorepoPair is a standard pair over a repo with three parts: the dev
// half appdev (its repo read as multi-part) and the stages webstage, apistage
// and workerstage, all deployed, close-mode auto.
func fixSnapMonorepoPair() []ServiceSnapshot {
	stage := func(host, setup string) ServiceSnapshot {
		return ServiceSnapshot{Hostname: host, TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStage,
			CloseDeployMode: topology.CloseModeAuto, GitPushState: topology.GitPushUnconfigured, BuildIntegration: topology.BuildIntegrationNone,
			Bootstrapped: true, Deployed: true, SetupName: setup}
	}
	return []ServiceSnapshot{
		{
			Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard,
			CloseDeployMode: topology.CloseModeAuto, GitPushState: topology.GitPushUnconfigured, BuildIntegration: topology.BuildIntegrationNone,
			SetupName:    "dev",
			Stages:       []topology.StageRef{{Hostname: "webstage", SetupName: "web"}, {Hostname: "apistage", SetupName: "api"}, {Hostname: "workerstage", SetupName: "worker"}},
			Bootstrapped: true, Deployed: true, MultiPart: true,
		},
		stage("webstage", "web"),
		stage("apistage", "api"),
		stage("workerstage", "worker"),
	}
}
