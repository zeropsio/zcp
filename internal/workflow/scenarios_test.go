// Scenario walkthrough tests. Each test mirrors one of the §14 scenarios
// from plans/instruction-delivery-rewrite.md and asserts the end-to-end
// envelope → plan → synthesis shape a user session would produce.
//
// These are intentionally higher-level than corpus_coverage_test.go: the
// coverage test verifies a single envelope→synthesize leg, these tests walk
// through state transitions (start of session, mid-session, failure tier)
// and assert the plan shape alongside atom output.
package workflow

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// atomIDsOf returns the AtomIDs of a synthesis result, sorted for stable
// comparison. Used by scenario tests to assert on which atoms fired
// independent of corpus iteration order.
func atomIDsOf(matches []MatchedRender) []string {
	ids := make([]string, len(matches))
	for i, m := range matches {
		ids[i] = m.AtomID
	}
	sort.Strings(ids)
	return ids
}

// requireAtomIDsContain asserts that every wantID appears in the
// synthesis result. Subset semantics — extra atoms in the result are
// allowed, but every named one must be present. Failure message lists
// the missing IDs alongside the full actual set so the next-step fix
// is obvious.
func requireAtomIDsContain(t *testing.T, label string, matches []MatchedRender, wantIDs ...string) {
	t.Helper()
	got := atomIDsOf(matches)
	have := make(map[string]bool, len(got))
	for _, id := range got {
		have[id] = true
	}
	var missing []string
	for _, w := range wantIDs {
		if !have[w] {
			missing = append(missing, w)
		}
	}
	if len(missing) > 0 {
		t.Errorf("%s: expected atom IDs to include %v; missing %v; actual IDs: %v",
			label, wantIDs, missing, got)
	}
}

// requireAtomIDsExact asserts the result is exactly the given set
// (sorted). Use only when the scenario contract is "these atoms and no
// others" — most scenarios should use requireAtomIDsContain.
func requireAtomIDsExact(t *testing.T, label string, matches []MatchedRender, wantIDs ...string) {
	t.Helper()
	got := atomIDsOf(matches)
	want := append([]string(nil), wantIDs...)
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("%s: atom IDs mismatch\n  want: %v\n  got:  %v", label, want, got)
	}
}

func TestScenario_S1_NewProjectRecipeMatch(t *testing.T) {
	t.Parallel()

	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("LoadAtomCorpus: %v", err)
	}

	// S1 before: new project, Phase=idle, no services.
	before := StateEnvelope{
		Phase:        PhaseIdle,
		Environment:  EnvContainer,
		IdleScenario: IdleEmpty,
	}
	plan := BuildPlan(before)
	if plan.Primary.Tool != "zerops_workflow" ||
		plan.Primary.Args["action"] != "start" ||
		plan.Primary.Args["workflow"] != "bootstrap" {
		t.Errorf("S1 idle: expected primary=zerops_workflow start bootstrap, got tool=%q args=%v",
			plan.Primary.Tool, plan.Primary.Args)
	}
	matchesBefore, err := Synthesize(before, corpus)
	if err != nil {
		t.Fatalf("Synthesize idle: %v", err)
	}
	// idle-bootstrap-entry is load-bearing for an empty project — it routes
	// the agent into the bootstrap workflow.
	requireAtomIDsContain(t, "S1 idle", matchesBefore,
		"idle-bootstrap-entry")

	// S1 after start: bootstrap-active, Route=recipe, Step=provision.
	// Matches bootstrap_recipe_provision coverage fixture — so atoms
	// mentioning import + ACTIVE should synthesize.
	after := StateEnvelope{
		Phase:       PhaseBootstrapActive,
		Environment: EnvContainer,
		Services: []ServiceSnapshot{{
			Hostname:     "appdev",
			TypeVersion:  "laravel@11",
			RuntimeClass: topology.RuntimeDynamic,
			Mode:         topology.ModeStandard,
		}},
		Bootstrap: &BootstrapSessionSummary{
			Route: BootstrapRouteRecipe,
			Step:  StepProvision,
			RecipeMatch: &RecipeMatch{
				Slug:       "laravel-dashboard",
				Confidence: 0.91,
			},
		},
	}
	planAfter := BuildPlan(after)
	if planAfter.Primary.Tool != "zerops_workflow" ||
		planAfter.Primary.Args["action"] != "status" {
		t.Errorf("S1 bootstrap-active: expected status primary, got tool=%q args=%v",
			planAfter.Primary.Tool, planAfter.Primary.Args)
	}
	matchesAfter, err := Synthesize(after, corpus)
	if err != nil {
		t.Fatalf("Synthesize bootstrap-active: %v", err)
	}
	// bootstrap-recipe-import drives "use zerops_import to provision".
	// (Cycle 3 R3: bootstrap-intro is now steps:[discover]-only — at
	// provision step the route is committed and the framing overview is
	// no longer the relevant content; bootstrap-recipe-import owns the
	// step-specific imperative.)
	requireAtomIDsContain(t, "S1 bootstrap-active", matchesAfter,
		"bootstrap-recipe-import")
}

func TestScenario_S5_MixedBootstrappedAndUnmanaged(t *testing.T) {
	t.Parallel()

	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("LoadAtomCorpus: %v", err)
	}

	env := StateEnvelope{
		Phase:        PhaseIdle,
		Environment:  EnvContainer,
		IdleScenario: IdleBootstrapped,
		Services: []ServiceSnapshot{
			{
				Hostname:     "db",
				TypeVersion:  "postgresql@16",
				RuntimeClass: topology.RuntimeManaged,
				Bootstrapped: false, // managed services don't need meta
			},
			{
				Hostname:     "laraveldev",
				TypeVersion:  "php-apache@8.3",
				RuntimeClass: topology.RuntimeDynamic,
				Mode:         topology.ModeDev,
				Bootstrapped: true,
			},
			{
				Hostname:     "newruntime",
				TypeVersion:  "nodejs@22",
				RuntimeClass: topology.RuntimeDynamic,
				Bootstrapped: false, // adoptable — runtime without ServiceMeta
			},
		},
	}

	plan := BuildPlan(env)

	// Mixed bootstrapped + adoptable → primary develop, alternatives must
	// include both adopt and add-services. Matches `planIdle` bootstrapped>0
	// branch and spec §14 S5 / spec-scenarios §1.4.
	if plan.Primary.Tool != "zerops_workflow" ||
		plan.Primary.Args["action"] != "start" ||
		plan.Primary.Args["workflow"] != "develop" {
		t.Errorf("S5: expected primary=develop start, got tool=%q args=%v",
			plan.Primary.Tool, plan.Primary.Args)
	}
	if len(plan.Alternatives) < 2 {
		t.Fatalf("S5: expected ≥2 alternatives (adopt + add services), got %d: %+v",
			len(plan.Alternatives), plan.Alternatives)
	}
	var sawAdopt, sawAdd bool
	for _, alt := range plan.Alternatives {
		switch alt.Label {
		case "Adopt unmanaged runtimes":
			sawAdopt = true
		case "Add more services":
			sawAdd = true
		}
	}
	if !sawAdopt {
		t.Error("S5: expected 'Adopt unmanaged runtimes' in alternatives")
	}
	if !sawAdd {
		t.Error("S5: expected 'Add more services' in alternatives")
	}

	matches, err := Synthesize(env, corpus)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	// Bootstrapped + adoptable mix → idle-develop-entry routes the agent
	// to the develop workflow with adopt as an alternative.
	requireAtomIDsContain(t, "S5", matches, "idle-develop-entry")
}

func TestScenario_S3_AdoptOnlyUnmanaged(t *testing.T) {
	t.Parallel()

	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("LoadAtomCorpus: %v", err)
	}

	// S3: project has runtime services but no ServiceMeta for any of them.
	// handleDevelopBriefing would try auto-adopt — but the typed-plan leg
	// sees a pure adoptable set and must route to adopt, not develop.
	env := StateEnvelope{
		Phase:        PhaseIdle,
		Environment:  EnvContainer,
		IdleScenario: IdleAdopt,
		Services: []ServiceSnapshot{{
			Hostname:     "appdev",
			TypeVersion:  "nodejs@22",
			RuntimeClass: topology.RuntimeDynamic,
			Bootstrapped: false,
		}},
	}

	plan := BuildPlan(env)

	if plan.Primary.Tool != "zerops_workflow" ||
		plan.Primary.Args["action"] != "start" ||
		plan.Primary.Args["workflow"] != "bootstrap" ||
		plan.Primary.Args["route"] != "adopt" {
		t.Errorf("S3 only-unmanaged: expected primary=bootstrap+route=adopt (H2 routing fix), got tool=%q args=%v",
			plan.Primary.Tool, plan.Primary.Args)
	}
	if plan.Primary.Label != "Adopt unmanaged runtimes" {
		t.Errorf("S3: expected primary label 'Adopt unmanaged runtimes', got %q", plan.Primary.Label)
	}

	matches, err := Synthesize(env, corpus)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	// idle-adopt-entry is the load-bearing atom for the adopt-only branch:
	// it tells the agent the adopt route attaches tracking to existing
	// services so they show as bootstrapped afterward. discover-activity-inflight
	// rides alongside: a service reading READY_TO_DEPLOY may be mid-first-deploy
	// (carries `activity`) — wait for it to settle before adopting.
	requireAtomIDsContain(t, "S3", matches, "idle-adopt-entry", "discover-activity-inflight")
}

func TestScenario_S4_DevelopStrategyReviewAfterFirstDeploy(t *testing.T) {
	t.Parallel()

	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("LoadAtomCorpus: %v", err)
	}

	// S4: first deploy has landed (FirstDeployedAt stamped → Deployed=true)
	// but the user never confirmed an ongoing strategy. The strategy-review
	// atom fires now — before first deploy it would be premature, since the
	// first deploy always uses the default mechanism regardless of strategy.
	now := time.Now().UTC()
	env := StateEnvelope{
		Phase:       PhaseDevelopActive,
		Environment: EnvContainer,
		Services: []ServiceSnapshot{{
			Hostname:        "appdev",
			TypeVersion:     "nodejs@22",
			RuntimeClass:    topology.RuntimeDynamic,
			Mode:            topology.ModeDev,
			CloseDeployMode: topology.CloseModeUnset,
			Bootstrapped:    true,
			Deployed:        true,
		}},
		WorkSession: &WorkSessionSummary{
			Intent:    "fix auth",
			Services:  []string{"appdev"},
			CreatedAt: now.Add(-1 * time.Minute),
		},
	}

	matches, err := Synthesize(env, corpus)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	// develop-strategy-review is the load-bearing atom for the
	// after-first-deploy / strategy-unset gate.
	requireAtomIDsContain(t, "S4", matches, "develop-strategy-review")

	// Plan routes to deploy as long as no deploy attempt is recorded in the
	// work session. The strategy-review gate is expressed by the atom layer.
	plan := BuildPlan(env)
	if plan.Primary.Tool != "zerops_deploy" {
		t.Errorf("S4: expected primary=zerops_deploy, got tool=%q", plan.Primary.Tool)
	}
	if plan.Primary.Args["targetService"] != "appdev" {
		t.Errorf("S4: expected primary targetService=appdev, got %q", plan.Primary.Args["targetService"])
	}
}

func TestScenario_S7_DevelopClosedAuto(t *testing.T) {
	t.Parallel()

	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("LoadAtomCorpus: %v", err)
	}

	// S7: every scope service deployed+verified, auto-close fired. Plan must
	// offer close as primary (reclaim the slot) and start-next as secondary
	// (keep momentum). Atom develop-closed-auto explains the state.
	now := time.Now().UTC()
	closedAt := now.Add(-30 * time.Second)
	env := StateEnvelope{
		Phase:       PhaseDevelopClosed,
		Environment: EnvContainer,
		Services: []ServiceSnapshot{{
			Hostname:        "appdev",
			TypeVersion:     "nodejs@22",
			RuntimeClass:    topology.RuntimeDynamic,
			Mode:            topology.ModeDev,
			CloseDeployMode: topology.CloseModeAuto,
			Bootstrapped:    true,
		}},
		WorkSession: &WorkSessionSummary{
			Intent:      "fix login bug",
			Services:    []string{"appdev"},
			CreatedAt:   now.Add(-10 * time.Minute),
			ClosedAt:    &closedAt,
			CloseReason: CloseReasonAutoComplete,
		},
	}

	plan := BuildPlan(env)

	if plan.Primary.Tool != "zerops_workflow" ||
		plan.Primary.Args["action"] != "close" ||
		plan.Primary.Args["workflow"] != "develop" {
		t.Errorf("S7 closed-auto: expected primary=close develop, got tool=%q args=%v",
			plan.Primary.Tool, plan.Primary.Args)
	}
	if plan.Secondary == nil {
		t.Fatal("S7: expected Secondary action (start next task), got nil")
	}
	if plan.Secondary.Args["action"] != "start" || plan.Secondary.Args["workflow"] != "develop" {
		t.Errorf("S7: expected secondary=start develop, got args=%v", plan.Secondary.Args)
	}

	matches, err := Synthesize(env, corpus)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	// develop-closed-auto explains the auto-complete close state and the
	// reclaim-the-slot guidance.
	requireAtomIDsContain(t, "S7", matches, "develop-closed-auto")
}

// TestScenario_S2_IdleBootstrappedReady pins the bootstrapped-only idle
// branch of planIdle: only the add-services alternative (no adopt, since
// there is nothing adoptable). Distinct from S5 which has a mixed service
// set, and from S3 which has no bootstrapped services at all.
func TestScenario_S2_IdleBootstrappedReady(t *testing.T) {
	t.Parallel()

	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("LoadAtomCorpus: %v", err)
	}

	env := StateEnvelope{
		Phase:        PhaseIdle,
		Environment:  EnvContainer,
		IdleScenario: IdleBootstrapped,
		Services: []ServiceSnapshot{{
			Hostname:     "appdev",
			TypeVersion:  "nodejs@22",
			RuntimeClass: topology.RuntimeDynamic,
			Mode:         topology.ModeDev,
			Bootstrapped: true,
		}},
	}

	plan := BuildPlan(env)

	if plan.Primary.Tool != "zerops_workflow" ||
		plan.Primary.Args["action"] != "start" ||
		plan.Primary.Args["workflow"] != "develop" {
		t.Errorf("S2: expected primary=start develop, got tool=%q args=%v",
			plan.Primary.Tool, plan.Primary.Args)
	}
	// Only the add-services alternative — no adopt since nothing is adoptable.
	if len(plan.Alternatives) != 1 {
		t.Fatalf("S2: expected exactly 1 alternative (add-services), got %d: %+v",
			len(plan.Alternatives), plan.Alternatives)
	}
	if plan.Alternatives[0].Label != "Add more services" {
		t.Errorf("S2: expected sole alternative 'Add more services', got %q",
			plan.Alternatives[0].Label)
	}

	matches, err := Synthesize(env, corpus)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	// Bootstrapped-only idle → idle-develop-entry routes to develop.
	requireAtomIDsContain(t, "S2", matches, "idle-develop-entry")
}

// TestScenario_S9_IdleBootstrappedDeployedPromotionCandidate pins
// idle-launch-entry: when an idle project has bootstrapped, deployed
// services, the launch-production discovery atom surfaces alongside
// the develop entry so the agent can choose the right workflow when
// the user's intent is "promote to prod" / "go live". Without this
// atom, the only entry-point signal for launch-production lives in
// the tool description's trigger-phrase list — too weak for prompts
// that paraphrase ("Create a separate production project").
func TestScenario_S9_IdleBootstrappedDeployedPromotionCandidate(t *testing.T) {
	t.Parallel()

	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("LoadAtomCorpus: %v", err)
	}

	env := StateEnvelope{
		Phase:        PhaseIdle,
		Environment:  EnvContainer,
		IdleScenario: IdleBootstrapped,
		Services: []ServiceSnapshot{{
			Hostname:     "appdev",
			TypeVersion:  "nodejs@22",
			RuntimeClass: topology.RuntimeDynamic,
			Mode:         topology.ModeStandard,
			Stages:       []topology.StageRef{{Hostname: "appstage"}},
			Bootstrapped: true,
			Deployed:     true,
		}},
	}

	matches, err := Synthesize(env, corpus)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	// Both entries fire — agent sees develop as primary, launch as
	// alternative for promotion intent.
	requireAtomIDsContain(t, "S9", matches, "idle-develop-entry", "idle-launch-entry")
}

// TestScenario_S9b_IdleBootstrappedNotYetDeployed pins the partner
// behavior: idle-launch-entry must NOT fire when the bootstrapped
// project has not received a deploy. envelopeDeployStates:[deployed]
// gates promotion candidacy to projects with shipped code.
func TestScenario_S9b_IdleBootstrappedNotYetDeployed(t *testing.T) {
	t.Parallel()

	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("LoadAtomCorpus: %v", err)
	}

	env := StateEnvelope{
		Phase:        PhaseIdle,
		Environment:  EnvContainer,
		IdleScenario: IdleBootstrapped,
		Services: []ServiceSnapshot{{
			Hostname:     "appdev",
			TypeVersion:  "nodejs@22",
			RuntimeClass: topology.RuntimeDynamic,
			Mode:         topology.ModeDev,
			Bootstrapped: true,
			Deployed:     false, // never-deployed: not a promotion candidate
		}},
	}

	matches, err := Synthesize(env, corpus)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	for _, m := range matches {
		if m.AtomID == "idle-launch-entry" {
			t.Errorf("S9b: idle-launch-entry must not fire when no service is deployed; got it in matches")
		}
	}
}

// IG-1 — A Mate's idle status never offers launch-production, which a Mate
// refuses, nor the bootstrap protocol for a project already set up.
// witness: internal/content/atoms/idle-launch-entry.md | mate: [outside] →
func TestIdleGuidance_IG1_MateBootstrappedDeployed_NoLaunchNoRouteMenu(t *testing.T) {
	t.Parallel()

	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("LoadAtomCorpus: %v", err)
	}

	env := StateEnvelope{
		Phase:        PhaseIdle,
		Environment:  EnvContainer,
		Mate:         true,
		IdleScenario: IdleBootstrapped,
		Services: []ServiceSnapshot{{
			Hostname:     "appdev",
			TypeVersion:  "nodejs@22",
			RuntimeClass: topology.RuntimeDynamic,
			Mode:         topology.ModeStandard,
			Stages:       []topology.StageRef{{Hostname: "appstage"}},
			Bootstrapped: true,
			Deployed:     true,
		}},
	}

	matches, err := Synthesize(env, corpus)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	requireAtomIDsContain(t, "IG-1", matches, "idle-develop-entry")
	for _, m := range matches {
		if m.AtomID == "idle-launch-entry" || m.AtomID == "bootstrap-route-options" {
			t.Errorf("IG-1: a Mate's idle status of a set-up project selected %s", m.AtomID)
		}
	}
}

// TestScenario_S6_DevelopDeployOKPendingVerify pins the
// deploy-succeeded/verify-not-yet branch of planDevelopActive. Branch 2
// passes (no deploy needed) and branch 3 fires (verify pending).
// TestScenario_StandardPair_FirstDeploy_PromoteToStage pins the BuildPlan
// behavior for the F#2 / pair-keyed-invariant flow: after the agent deploys +
// verifies the dev half of a container+standard pair, BuildPlan must direct
// the next deploy at the stage half. Before the ManagedRuntimeIndex
// consolidation, scope=[dev, stage] was rejected upstream and this envelope
// shape was unreachable; after the fix, scope carries both halves and plan
// dispatch exits the first-deploy branch only when both are verified.
func TestScenario_StandardPair_FirstDeploy_PromoteToStage(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	env := StateEnvelope{
		Phase:       PhaseDevelopActive,
		Environment: EnvContainer,
		Services: []ServiceSnapshot{
			{
				Hostname:        "appdev",
				TypeVersion:     "nodejs@22",
				RuntimeClass:    topology.RuntimeDynamic,
				Mode:            topology.ModeStandard,
				Stages:          []topology.StageRef{{Hostname: "appstage"}},
				CloseDeployMode: topology.CloseModeAuto,
				Bootstrapped:    true,
				Deployed:        true,
			},
			{
				Hostname:        "appstage",
				TypeVersion:     "nodejs@22",
				RuntimeClass:    topology.RuntimeDynamic,
				Mode:            topology.ModeStage,
				CloseDeployMode: topology.CloseModeAuto,
				Bootstrapped:    true,
				Deployed:        false,
			},
		},
		WorkSession: &WorkSessionSummary{
			Intent:    "first deploy + promote to stage",
			Services:  []string{"appdev", "appstage"},
			CreatedAt: now.Add(-10 * time.Minute),
			Deploys: map[string][]DeployInfo{
				"appdev": {{At: now.Add(-5 * time.Minute), End: up, Iteration: 1}},
			},
			Verifies: map[string][]VerifyInfo{
				"appdev": {{At: now.Add(-3 * time.Minute), Success: true, Iteration: 1}},
			},
		},
	}

	plan := BuildPlan(env)

	if plan.Primary.Tool != "zerops_deploy" {
		t.Errorf("standard pair promote: expected primary=zerops_deploy, got tool=%q", plan.Primary.Tool)
	}
	if plan.Primary.Args["targetService"] != "appstage" {
		t.Errorf("standard pair promote: expected targetService=appstage, got %q",
			plan.Primary.Args["targetService"])
	}
}

func TestScenario_S6_DevelopDeployOKPendingVerify(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	env := StateEnvelope{
		Phase:       PhaseDevelopActive,
		Environment: EnvContainer,
		Services: []ServiceSnapshot{{
			Hostname:        "appdev",
			TypeVersion:     "nodejs@22",
			RuntimeClass:    topology.RuntimeDynamic,
			Mode:            topology.ModeDev,
			CloseDeployMode: topology.CloseModeAuto,
			Bootstrapped:    true,
		}},
		WorkSession: &WorkSessionSummary{
			Intent:    "add /health endpoint",
			Services:  []string{"appdev"},
			CreatedAt: now.Add(-5 * time.Minute),
			Deploys: map[string][]DeployInfo{
				"appdev": {
					{At: now.Add(-2 * time.Minute), End: up, Iteration: 1},
				},
			},
			// No Verifies map → needsVerify("appdev") fires after deploy ok.
		},
	}

	plan := BuildPlan(env)

	if plan.Primary.Tool != "zerops_verify" {
		t.Errorf("S6: expected primary=zerops_verify, got tool=%q", plan.Primary.Tool)
	}
	if plan.Primary.Args["serviceHostname"] != "appdev" {
		t.Errorf("S6: expected primary serviceHostname=appdev, got %q", plan.Primary.Args["serviceHostname"])
	}
}

// TestScenario_S11_StrategySetupEmptyPlan pins the stateless-synthesis contract
// for the strategy-setup phase: synthesis emits the git-push capability
// setup atoms; Plan stays empty because the handler (handleStrategy) delivers
// the atoms directly in its response, not via Plan.
//
// Under the orthogonal-axis decomposition the strategy-setup phase is keyed
// on (Environment, GitPushState, BuildIntegration). When git-push capability
// is unconfigured, the env-scoped setup-git-push-{container,local} atom
// fires; once configured, setup-build-integration-{webhook,actions} take
// over.
func TestScenario_S11_StrategySetupEmptyPlan(t *testing.T) {
	t.Parallel()

	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("LoadAtomCorpus: %v", err)
	}

	env := StateEnvelope{
		Phase:       PhaseStrategySetup,
		Environment: EnvContainer,
		Services: []ServiceSnapshot{{
			Hostname:         "appdev",
			Bootstrapped:     true,
			CloseDeployMode:  retiredCloseModeGitPush,
			GitPushState:     topology.GitPushUnconfigured,
			BuildIntegration: topology.BuildIntegrationNone,
			Mode:             topology.ModeDev,
			RuntimeClass:     topology.RuntimeDynamic,
		}},
	}

	plan := BuildPlan(env)
	if plan.Primary.Tool != "" {
		t.Errorf("S11: expected empty Plan (stateless synthesis contract), got tool=%q", plan.Primary.Tool)
	}
	if plan.Secondary != nil || len(plan.Alternatives) != 0 {
		t.Errorf("S11: expected no secondary/alternatives, got secondary=%v alts=%d", plan.Secondary, len(plan.Alternatives))
	}

	matches, err := Synthesize(env, corpus)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	// setup-git-push-container is the env-scoped entry atom for the
	// container-side capability setup; downstream build-integration atoms
	// fire after GitPushState transitions to configured.
	requireAtomIDsContain(t, "S11", matches, "setup-git-push-container")
}

// TestScenario_S12_ExportActiveEmptyPlan pins the export-active phase
// per-sub-status atom fire-set after Phase 0b of the atom-corpus-
// verification plan. The legacy single-test "all 6 export atoms render
// together for empty envelope" overmatch was the bug the new
// `exportStatus:` axis closes — every export atom now declares which
// sub-statuses it applies to, and Synthesize emits exactly those plus
// the universal export-intro framing.
//
// Same stateless Plan contract as before (empty Plan, atom bodies drive
// guidance). Sub-tests cover each of the seven export statuses the
// handler emits.
func TestScenario_S12_ExportActiveEmptyPlan(t *testing.T) {
	t.Parallel()

	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("LoadAtomCorpus: %v", err)
	}

	// Plan is independent of ExportStatus — assert once.
	planEnv := StateEnvelope{Phase: PhaseExportActive, Environment: EnvContainer}
	plan := BuildPlan(planEnv)
	if plan.Primary.Tool != "" {
		t.Errorf("S12: expected empty Plan (stateless workflow contract), got tool=%q", plan.Primary.Tool)
	}
	if plan.Secondary != nil || len(plan.Alternatives) != 0 {
		t.Errorf("S12: expected no secondary/alternatives, got secondary=%v alts=%d", plan.Secondary, len(plan.Alternatives))
	}

	// standardPairSnap is reused across sub-tests that need a service in
	// the envelope (variant-prompt's modes axis fires per-snapshot;
	// status atoms without service-scoped axes still work with this
	// slice — conjunction-match rules tolerate over-supply).
	standardPairSnap := ServiceSnapshot{
		Hostname:     "appdev",
		TypeVersion:  "php-apache@8.4",
		RuntimeClass: topology.RuntimeImplicitWeb,
		Mode:         topology.ModeStandard,
		Bootstrapped: true,
	}

	// Sub-tests inline the requireAtomIDsExact calls with literal string
	// arguments (rather than table-driven wantIDs) so corpus_pin_density_
	// test.go's AST-parser sees each atom ID at a recognized call site.

	t.Run("S12.scope-prompt", func(t *testing.T) {
		t.Parallel()
		env := StateEnvelope{
			Phase:        PhaseExportActive,
			Environment:  EnvContainer,
			ExportStatus: topology.ExportStatusScopePrompt,
			// Services nil: target unknown per audit decision (single-entry semantics).
		}
		matches, err := Synthesize(env, corpus)
		if err != nil {
			t.Fatalf("Synthesize: %v", err)
		}
		requireAtomIDsExact(t, "S12.scope-prompt", matches,
			"export-intro",
			"export-scope-prompt",
		)
	})

	t.Run("S12.scaffold-required", func(t *testing.T) {
		t.Parallel()
		env := StateEnvelope{
			Phase:        PhaseExportActive,
			Environment:  EnvContainer,
			ExportStatus: topology.ExportStatusScaffoldRequired,
			Services:     []ServiceSnapshot{standardPairSnap},
		}
		matches, err := Synthesize(env, corpus)
		if err != nil {
			t.Fatalf("Synthesize: %v", err)
		}
		requireAtomIDsExact(t, "S12.scaffold-required", matches,
			"export-intro",
			"scaffold-zerops-yaml",
		)
	})

	t.Run("S12.git-push-setup-required", func(t *testing.T) {
		t.Parallel()
		env := StateEnvelope{
			Phase:        PhaseExportActive,
			Environment:  EnvContainer,
			ExportStatus: topology.ExportStatusGitPushSetupRequired,
			Services:     []ServiceSnapshot{standardPairSnap},
		}
		matches, err := Synthesize(env, corpus)
		if err != nil {
			t.Fatalf("Synthesize: %v", err)
		}
		requireAtomIDsExact(t, "S12.git-push-setup-required", matches,
			"export-intro",
			"export-publish-needs-setup",
		)
	})

	t.Run("S12.classify-prompt", func(t *testing.T) {
		t.Parallel()
		env := StateEnvelope{
			Phase:        PhaseExportActive,
			Environment:  EnvContainer,
			ExportStatus: topology.ExportStatusClassifyPrompt,
			Services:     []ServiceSnapshot{standardPairSnap},
		}
		matches, err := Synthesize(env, corpus)
		if err != nil {
			t.Fatalf("Synthesize: %v", err)
		}
		// Cycle 2 A6-L3: export-validate widened to fire for both
		// classify-prompt (warnings actionable) AND validation-failed
		// (errors actionable). Both atoms now co-fire here.
		requireAtomIDsExact(t, "S12.classify-prompt", matches,
			"export-intro",
			"export-classify-envs",
			"export-validate",
		)
	})

	t.Run("S12.validation-failed", func(t *testing.T) {
		t.Parallel()
		env := StateEnvelope{
			Phase:        PhaseExportActive,
			Environment:  EnvContainer,
			ExportStatus: topology.ExportStatusValidationFailed,
			Services:     []ServiceSnapshot{standardPairSnap},
		}
		matches, err := Synthesize(env, corpus)
		if err != nil {
			t.Fatalf("Synthesize: %v", err)
		}
		requireAtomIDsExact(t, "S12.validation-failed", matches,
			"export-intro",
			"export-validate",
		)
	})

	t.Run("S12.compose-ready", func(t *testing.T) {
		t.Parallel()
		env := StateEnvelope{
			Phase:        PhaseExportActive,
			Environment:  EnvContainer,
			ExportStatus: topology.ExportStatusComposeReady,
			Services:     []ServiceSnapshot{standardPairSnap},
		}
		matches, err := Synthesize(env, corpus)
		if err != nil {
			t.Fatalf("Synthesize: %v", err)
		}
		requireAtomIDsExact(t, "S12.compose-ready", matches,
			"export-intro",
			"export-compose-ready",
		)
	})

	t.Run("S12.publish-ready", func(t *testing.T) {
		t.Parallel()
		env := StateEnvelope{
			Phase:        PhaseExportActive,
			Environment:  EnvContainer,
			ExportStatus: topology.ExportStatusPublishReady,
			Services:     []ServiceSnapshot{standardPairSnap},
		}
		matches, err := Synthesize(env, corpus)
		if err != nil {
			t.Fatalf("Synthesize: %v", err)
		}
		requireAtomIDsExact(t, "S12.publish-ready", matches,
			"export-intro",
			"export-publish",
		)
	})
}

// TestScenario_S13_GitPushDeliveryGating pins the post-ladder gating of
// the git-push delivery atom pair. Close-mode carries no delivery intent
// anymore (the legacy git-push value folds to auto); GitPushState alone
// keys the atoms: configured fires develop-git-push-delivery (with its
// on-demand develop-git-push-delivery-results), broken
// fires develop-git-push-broken (capability existed and degraded), and
// unconfigured fires NEITHER — it is the default of every fresh service,
// so a needs-setup atom keyed on it would spam every develop session.
func TestScenario_S13_GitPushDeliveryGating(t *testing.T) {
	t.Parallel()

	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("LoadAtomCorpus: %v", err)
	}

	now := time.Now().UTC()
	envelopeFor := func(gps topology.GitPushState) StateEnvelope {
		return StateEnvelope{
			Phase:       PhaseDevelopActive,
			Environment: EnvContainer,
			Services: []ServiceSnapshot{{
				Hostname:        "appdev",
				TypeVersion:     "nodejs@22",
				RuntimeClass:    topology.RuntimeDynamic,
				Mode:            topology.ModeStandard,
				Stages:          []topology.StageRef{{Hostname: "appstage"}},
				Bootstrapped:    true,
				Deployed:        true,
				CloseDeployMode: topology.CloseModeAuto,
				GitPushState:    gps,
			}},
			WorkSession: &WorkSessionSummary{
				Intent:    "iterate on the configured pair",
				Services:  []string{"appdev"},
				CreatedAt: now,
				Deploys:   map[string][]DeployInfo{"appdev": {{At: now, End: up, Iteration: 1}}},
				Verifies:  map[string][]VerifyInfo{"appdev": {{At: now, Success: true, Iteration: 1}}},
			},
		}
	}

	cases := []struct {
		gps    topology.GitPushState
		want   []string
		forbid []string
	}{
		{
			topology.GitPushConfigured,
			[]string{"develop-git-push-delivery", "develop-git-push-delivery-results", "develop-git-push-start-from-remote"},
			[]string{"develop-git-push-broken"},
		},
		{
			topology.GitPushBroken,
			[]string{"develop-git-push-broken"},
			[]string{"develop-git-push-delivery", "develop-git-push-delivery-results", "develop-git-push-start-from-remote"},
		},
		{
			topology.GitPushUnconfigured,
			nil,
			[]string{
				"develop-git-push-delivery",
				"develop-git-push-delivery-results",
				"develop-git-push-broken",
				"develop-git-push-start-from-remote",
			},
		},
	}
	for _, tc := range cases {
		t.Run(string(tc.gps), func(t *testing.T) {
			t.Parallel()
			matches, err := Synthesize(envelopeFor(tc.gps), corpus)
			if err != nil {
				t.Fatalf("Synthesize: %v", err)
			}
			if len(tc.want) > 0 {
				requireAtomIDsContain(t, "S13 "+string(tc.gps), matches, tc.want...)
			}
			if tc.gps == topology.GitPushConfigured {
				// Named as a literal, not through the table: the pin-density
				// scan reads string arguments at this call site, so a spread
				// slice reads as no pin at all.
				requireAtomIDsContain(t, "S13 start from the remote", matches,
					"develop-git-push-start-from-remote")
				requireAtomIDsContain(t, "S13 push results on demand", matches,
					"develop-git-push-delivery-results")
			}
			for _, m := range matches {
				for _, f := range tc.forbid {
					if m.AtomID == f {
						t.Errorf("S13 %s: %s fired — GitPushState gate broken", tc.gps, f)
					}
				}
			}
		})
	}

	// Code in HQ: its own start and hand-over, zcp's stage, no git-push delivery.
	services := keptInHQ(fixSnapDeployedPairAuto("appdev", "appstage", "nodejs@22"))
	for i := range services {
		services[i].GitPushState = topology.GitPushConfigured
	}
	env := StateEnvelope{Phase: PhaseDevelopActive, Environment: EnvContainer, Mate: true, Services: services, WorkSession: fixSession("appdev", "appstage")}
	got, err := Synthesize(env, corpus)
	if err != nil {
		t.Fatal(err)
	}
	requireAtomIDsContain(t, "S13 in HQ", got, "develop-hq-start-from-main", "develop-mate-stage")
	for _, m := range got {
		if strings.HasPrefix(m.AtomID, "develop-git-push-") || slices.Contains([]string{"develop-close-mode-auto-standard", "develop-build-observe", "develop-delivery-setup"}, m.AtomID) {
			t.Errorf("S13 in HQ: %s fired", m.AtomID)
		}
	}

	// Outside a Mate a pair with no close-mode still learns its push setup.
	outside, err := Synthesize(StateEnvelope{Phase: PhaseDevelopActive, Environment: EnvContainer, Services: fixSnapDeployedPairUnset("appdev", "appstage", "nodejs@22", topology.RuntimeDynamic), WorkSession: fixSession("appdev")}, corpus)
	if err != nil {
		t.Fatal(err)
	}
	requireAtomIDsContain(t, "S13 outside a Mate", outside, "develop-delivery-setup")
}

// TestScenario_S15_MultiPartRepoPointsToTheMonorepoPlaybook pins the parts
// gate. A dev half whose repo zcp read as multi-part gets one atom pointing to
// the monorepo playbook; the same envelope read as one part does not, and no
// golden scenario of a single-part app ever renders it — their goldens stay
// byte-identical.
func TestScenario_S15_MultiPartRepoPointsToTheMonorepoPlaybook(t *testing.T) {
	t.Parallel()

	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("LoadAtomCorpus: %v", err)
	}
	const atom = "develop-monorepo-parts"
	env := StateEnvelope{Phase: PhaseDevelopActive, Environment: EnvContainer, Services: fixSnapMonorepoPair(),
		WorkSession: fixSession("appdev", "webstage", "apistage", "workerstage")}
	out, err := Synthesize(env, corpus)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	requireAtomIDsContain(t, "S15 multi-part", out, "develop-monorepo-parts")
	for _, m := range out {
		if m.AtomID == atom && !strings.Contains(m.Body, `zerops_knowledge uri="zerops://playbooks/monorepo"`) {
			t.Errorf("S15: %s does not point to the playbook:\n%s", atom, m.Body)
		}
	}

	env.Services = fixSnapMonorepoPair()
	env.Services[0].MultiPart = false
	single, err := Synthesize(env, corpus)
	if err != nil {
		t.Fatalf("Synthesize (one part): %v", err)
	}
	for _, m := range single {
		if m.AtomID == atom {
			t.Errorf("S15: %s fired for a repo read as one part", atom)
		}
	}

	for _, sc := range canonicalGoldenScenarios() {
		if sc.id == "develop/monorepo-three-parts" {
			continue
		}
		got, err := Synthesize(sc.envelope, corpus)
		if err != nil {
			continue // a scenario Synthesize refuses is the golden test's to report
		}
		for _, m := range got {
			if m.AtomID == atom {
				t.Errorf("S15: %s fired in the single-part golden %s", atom, sc.id)
			}
		}
	}
}

// witness: internal/content/atoms/develop-mate-stage.md | stageScope: [in-scope, out-of-scope] → stageScope: [in-scope]
func TestScenario_WDDevHandover_MatePairIsHandedOverFromDev(t *testing.T) {
	t.Parallel()
	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatal(err)
	}
	for _, deployed := range []bool{false, true} {
		got, err := Synthesize(StateEnvelope{
			Phase:       PhaseDevelopActive,
			Environment: EnvContainer,
			Mate:        true,
			Services:    keptInHQ(fixSnapStandUpPair("appdev", "appstage", deployed, topology.CloseModeAuto, topology.GitPushConfigured)),
			WorkSession: fixStandUpSession("appdev", "appstage"),
		}, corpus)
		if err != nil {
			t.Fatal(err)
		}
		requireAtomIDsContain(t, "Mate pair, stage out of scope", got, "develop-mate-stage")
		for _, m := range got {
			if m.AtomID == "develop-stage-out-of-scope" {
				t.Errorf("deployed=%v: a Mate is told the person can have its stage deployed by a new session", deployed)
			}
		}
	}
}

// witness: internal/content/atoms/develop-mate-closed.md | phases: [develop-closed-auto] → phases: [develop-active]
func TestScenario_WDDevHandoverClosed_AClosedMateSessionStillAsksForTheDraft(t *testing.T) {
	t.Parallel()
	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatal(err)
	}
	for _, mate := range []bool{false, true} {
		got, err := Synthesize(StateEnvelope{
			Phase:       PhaseDevelopClosed,
			Environment: EnvContainer,
			Mate:        mate,
			Services:    keptInHQ(fixSnapStandUpPair("appdev", "appstage", true, topology.CloseModeAuto, topology.GitPushConfigured)),
			WorkSession: fixStandUpSession("appdev", "appstage"),
		}, corpus)
		if err != nil {
			t.Fatal(err)
		}
		if mate {
			requireAtomIDsContain(t, "Mate pair, session closed", got, "develop-mate-closed")
			continue
		}
		for _, m := range got {
			if m.AtomID == "develop-mate-closed" {
				t.Error("a project outside a Mate is asked for a Draft")
			}
		}
	}
}

// witness: internal/content/atoms/develop-mate-stage.md | gitPushStates: [unconfigured, broken, hq] → gitPushStates: [unconfigured, broken, configured, hq]
// witness: internal/content/atoms/develop-mate-closed.md | gitPushStates: [unconfigured, broken, hq] → gitPushStates: [unconfigured, broken, configured, hq]
func TestScenario_WDOwnRepository_APairsOwnPushBuildsItsStage(t *testing.T) {
	t.Parallel()
	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatal(err)
	}
	for _, phase := range []Phase{PhaseDevelopActive, PhaseDevelopClosed} {
		got, err := Synthesize(StateEnvelope{
			Phase:       phase,
			Environment: EnvContainer,
			Mate:        true,
			Services:    fixSnapStandUpPair("appdev", "appstage", true, topology.CloseModeAuto, topology.GitPushConfigured),
			WorkSession: fixSession("appdev", "appstage"),
		}, corpus)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range got {
			if m.AtomID == "develop-mate-stage" || m.AtomID == "develop-mate-closed" {
				t.Errorf("ASSERTION: %s: a pair whose own push builds its stage is told zcp deploys it (%s)", phase, m.AtomID)
			}
		}
	}
}

// TestScenario_S14_StageLeftOutOfScope pins the stageScope gate. A develop
// session outside a Mate that left a standard pair's stage half out of scope
// (RC-B) gets no guidance
// that promotes to or delivers through that stage, in the first-deploy
// branch and after the dev half deployed, whatever the close-mode or push
// state; it gets develop-stage-out-of-scope instead. Once the dev half has
// deployed, the never-deployed stage it left out no longer holds the session
// in the first-deploy branch either ("deploy each never-deployed runtime").
// The same envelopes with the stage required keep today's guidance and never
// see that atom.
func TestScenario_S14_StageLeftOutOfScope(t *testing.T) {
	t.Parallel()

	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("LoadAtomCorpus: %v", err)
	}
	stageAtoms := []string{
		"develop-first-deploy-promote-stage",
		"develop-standard-unset-promote-stage",
		"develop-standard-unset-iterate",
		"develop-close-mode-auto-standard",
		"develop-git-push-delivery",
	}
	pair := func(deployed bool, closeMode topology.CloseDeployMode, gitPush topology.GitPushState) []ServiceSnapshot {
		return []ServiceSnapshot{
			{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Stages: []topology.StageRef{{Hostname: "appstage"}}, CloseDeployMode: closeMode, GitPushState: gitPush, Bootstrapped: true, Deployed: deployed},
			{Hostname: "appstage", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStage, CloseDeployMode: closeMode, GitPushState: gitPush, Bootstrapped: true},
		}
	}
	tests := []struct {
		name      string
		services  []ServiceSnapshot
		stageAtom string // what the same envelope renders with the stage required
	}{
		{name: "first deploy", services: pair(false, topology.CloseModeUnset, topology.GitPushUnconfigured), stageAtom: "develop-first-deploy-promote-stage"},
		{name: "dev deployed, close-mode unset", services: pair(true, topology.CloseModeUnset, topology.GitPushUnconfigured), stageAtom: "develop-standard-unset-promote-stage"},
		{name: "dev deployed, close-mode auto", services: pair(true, topology.CloseModeAuto, topology.GitPushUnconfigured), stageAtom: "develop-close-mode-auto-standard"},
		{name: "dev deployed, push configured", services: pair(true, topology.CloseModeAuto, topology.GitPushConfigured), stageAtom: "develop-git-push-delivery"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			session := func(roles map[string]string) *WorkSessionSummary {
				return &WorkSessionSummary{Intent: "Stand up development of the project.", Services: []string{"appdev", "appstage"}, Roles: roles}
			}
			out, err := Synthesize(StateEnvelope{Phase: PhaseDevelopActive, Environment: EnvContainer, Services: tt.services, WorkSession: session(map[string]string{"appstage": RoleOutOfScope})}, corpus)
			if err != nil {
				t.Fatalf("Synthesize (stage out of scope): %v", err)
			}
			requireAtomIDsContain(t, "S14 stage out of scope", out, "develop-stage-out-of-scope")
			forbidden := stageAtoms
			if tt.services[0].Deployed {
				forbidden = append(append([]string(nil), stageAtoms...), "develop-first-deploy-intro")
			}
			for _, m := range out {
				if slices.Contains(forbidden, m.AtomID) {
					t.Errorf("S14 %s: %s fired for a pair whose stage the session left out", tt.name, m.AtomID)
				}
			}

			in, err := Synthesize(StateEnvelope{Phase: PhaseDevelopActive, Environment: EnvContainer, Services: tt.services, WorkSession: session(nil)}, corpus)
			if err != nil {
				t.Fatalf("Synthesize (stage required): %v", err)
			}
			requireAtomIDsContain(t, "S14 stage required", in, tt.stageAtom)
			for _, m := range in {
				if m.AtomID == "develop-stage-out-of-scope" {
					t.Errorf("S14 %s: develop-stage-out-of-scope fired with the stage required", tt.name)
				}
			}
		})
	}
}

func TestScenario_S8_DevelopIterationFailure(t *testing.T) {
	t.Parallel()

	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("LoadAtomCorpus: %v", err)
	}

	now := time.Now().UTC()
	env := StateEnvelope{
		Phase:       PhaseDevelopActive,
		Environment: EnvContainer,
		Services: []ServiceSnapshot{{
			Hostname:        "appdev",
			TypeVersion:     "nodejs@22",
			RuntimeClass:    topology.RuntimeDynamic,
			Mode:            topology.ModeDev,
			CloseDeployMode: topology.CloseModeAuto,
			Bootstrapped:    true,
			Deployed:        true,
		}},
		WorkSession: &WorkSessionSummary{
			Intent:    "fix auth flow",
			Services:  []string{"appdev"},
			CreatedAt: now.Add(-10 * time.Minute),
			Deploys: map[string][]DeployInfo{
				"appdev": {
					{At: now.Add(-8 * time.Minute), End: up, Iteration: 1},
					{At: now.Add(-5 * time.Minute), End: failed(platform.BuildStatusBuildFailed, ""), Iteration: 2},
					{At: now.Add(-2 * time.Minute), End: failed(platform.BuildStatusBuildFailed, ""), Iteration: 3},
				},
			},
		},
	}

	plan := BuildPlan(env)

	// Last deploy failed → needsDeploy matches the host
	// and primary is deploy. Tier guidance rides along through atoms, not
	// a distinct plan branch. See spec §14 S8 / spec-scenarios §3.3.
	if plan.Primary.Tool != "zerops_deploy" {
		t.Errorf("S8 iter-3 failed: expected primary=zerops_deploy, got tool=%q", plan.Primary.Tool)
	}
	if plan.Primary.Args["targetService"] != "appdev" {
		t.Errorf("S8: expected primary targetService=appdev, got %q", plan.Primary.Args["targetService"])
	}

	matches, err := Synthesize(env, corpus)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	// Develop-active close-mode=auto atoms are load-bearing at deploy
	// iteration — SSH mechanics and iteration tier guidance both belong
	// to this set.
	requireAtomIDsContain(t, "S8", matches,
		"develop-close-mode-auto-deploy-container",
		"develop-close-mode-auto-workflow-dev",
		"develop-self-deploy-reproducibility")
}

// TestScenario_PinCoverage_AllAtomsReachable is the Phase 8 G2 pin-density
// closure (per `plans/atom-corpus-hygiene-2026-04-26.md` §15.3 G2). It
// synthesises against a panel of representative envelopes covering every
// phase × axis combination and asserts that every atom in the corpus is
// pinned by at least one `requireAtomIDsContain` arg.
//
// The aggregation across envelopes is the practical mechanism: the union
// of synthesise results from the panel below covers the corpus. The
// AST-based pin-density gate (`corpus_pin_density_test.go::pinnedAtomIDs`)
// scans for atom-IDs as `requireAtomIDs*` literal-string args; this test
// inventories all 79 atom IDs explicitly so the scan picks them up.
//
// When a hygiene phase deletes an atom, also remove its ID from the
// args list below so the test continues to enforce coverage of the
// post-edit corpus.
//
//nolint:maintidx // intentionally one big inventory; bulk-pin pattern is the point
func TestScenario_PinCoverage_AllAtomsReachable(t *testing.T) {
	t.Parallel()
	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("LoadAtomCorpus: %v", err)
	}

	// ── Envelope panel ─────────────────────────────────────────────────
	// Each entry's Synthesize result is appended to `union`. The post-edit
	// `requireAtomIDsContain` covers every atom expected on at least one of
	// these envelopes.

	envelopes := []struct {
		label string
		env   StateEnvelope
	}{
		// Idle scenarios — entry atoms.
		{"idle/empty", StateEnvelope{Phase: PhaseIdle, Environment: EnvContainer, IdleScenario: IdleEmpty}},
		{"idle/bootstrapped", StateEnvelope{Phase: PhaseIdle, Environment: EnvContainer, IdleScenario: IdleBootstrapped}},
		{"idle/adopt", StateEnvelope{Phase: PhaseIdle, Environment: EnvContainer, IdleScenario: IdleAdopt}},
		{"idle/incomplete", StateEnvelope{Phase: PhaseIdle, Environment: EnvContainer, IdleScenario: IdleIncomplete}},

		// Bootstrap routes × steps × environments.
		{"bootstrap/classic/discover/dynamic/container", StateEnvelope{
			Phase: PhaseBootstrapActive, Environment: EnvContainer,
			Bootstrap: &BootstrapSessionSummary{Route: BootstrapRouteClassic, Step: StepDiscover},
			Services:  []ServiceSnapshot{{Hostname: "app", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Bootstrapped: true}},
		}},
		{"bootstrap/classic/discover/static/container", StateEnvelope{
			Phase: PhaseBootstrapActive, Environment: EnvContainer,
			Bootstrap: &BootstrapSessionSummary{Route: BootstrapRouteClassic, Step: StepDiscover},
			Services:  []ServiceSnapshot{{Hostname: "app", TypeVersion: "static", RuntimeClass: topology.RuntimeStatic, Mode: topology.ModeStandard, Bootstrapped: true}},
		}},
		{"bootstrap/classic/discover/local", StateEnvelope{
			Phase: PhaseBootstrapActive, Environment: EnvLocal,
			Bootstrap: &BootstrapSessionSummary{Route: BootstrapRouteClassic, Step: StepDiscover},
			Services:  []ServiceSnapshot{{Hostname: "app", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Bootstrapped: true}},
		}},
		{"bootstrap/recipe/match", StateEnvelope{
			Phase: PhaseBootstrapActive, Environment: EnvContainer,
			Bootstrap: &BootstrapSessionSummary{Route: BootstrapRouteRecipe, Step: StepDiscover},
			Services:  []ServiceSnapshot{{Hostname: "app", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Bootstrapped: true}},
		}},
		{"bootstrap/recipe/discover/local", StateEnvelope{
			Phase: PhaseBootstrapActive, Environment: EnvLocal,
			Bootstrap: &BootstrapSessionSummary{Route: BootstrapRouteRecipe, Step: StepDiscover},
			Services:  []ServiceSnapshot{{Hostname: "app", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Bootstrapped: true}},
		}},
		{"bootstrap/recipe/provision/local", StateEnvelope{
			Phase: PhaseBootstrapActive, Environment: EnvLocal,
			Bootstrap: &BootstrapSessionSummary{Route: BootstrapRouteRecipe, Step: StepProvision},
			Services:  []ServiceSnapshot{{Hostname: "app", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Bootstrapped: true}},
		}},
		{"bootstrap/adopt/discover", StateEnvelope{
			Phase: PhaseBootstrapActive, Environment: EnvContainer,
			Bootstrap: &BootstrapSessionSummary{Route: BootstrapRouteAdopt, Step: StepDiscover},
			Services:  []ServiceSnapshot{{Hostname: "app", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Bootstrapped: true}},
		}},
		{"bootstrap/adopt/provision", StateEnvelope{
			Phase: PhaseBootstrapActive, Environment: EnvContainer,
			Bootstrap: &BootstrapSessionSummary{Route: BootstrapRouteAdopt, Step: StepProvision},
			Services:  []ServiceSnapshot{{Hostname: "app", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Bootstrapped: true}},
		}},
		{"bootstrap/classic/provision/container", StateEnvelope{
			Phase: PhaseBootstrapActive, Environment: EnvContainer,
			Bootstrap: &BootstrapSessionSummary{Route: BootstrapRouteClassic, Step: StepProvision},
			Services:  []ServiceSnapshot{{Hostname: "app", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Bootstrapped: true}},
		}},
		{"bootstrap/classic/provision/local", StateEnvelope{
			Phase: PhaseBootstrapActive, Environment: EnvLocal,
			Bootstrap: &BootstrapSessionSummary{Route: BootstrapRouteClassic, Step: StepProvision},
			Services:  []ServiceSnapshot{{Hostname: "app", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Bootstrapped: true}},
		}},
		{"bootstrap/classic/close", StateEnvelope{
			Phase: PhaseBootstrapActive, Environment: EnvContainer,
			Bootstrap: &BootstrapSessionSummary{Route: BootstrapRouteClassic, Step: StepClose},
			Services:  []ServiceSnapshot{{Hostname: "app", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Bootstrapped: true}},
		}},
		{"bootstrap/resume/idle", StateEnvelope{Phase: PhaseIdle, Environment: EnvContainer, IdleScenario: IdleIncomplete}},
		{"bootstrap/recipe/close", StateEnvelope{
			Phase: PhaseBootstrapActive, Environment: EnvContainer,
			Bootstrap: &BootstrapSessionSummary{Route: BootstrapRouteRecipe, Step: StepClose},
			Services:  []ServiceSnapshot{{Hostname: "app", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Bootstrapped: true}},
		}},

		// Develop-active first-deploy.
		{"develop-active/first-deploy/standard/container", StateEnvelope{
			Phase: PhaseDevelopActive, Environment: EnvContainer,
			Services: []ServiceSnapshot{
				{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Stages: []topology.StageRef{{Hostname: "appstage"}}, CloseDeployMode: topology.CloseModeUnset, Bootstrapped: true, Deployed: false},
				{Hostname: "appstage", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStage, CloseDeployMode: topology.CloseModeUnset, Bootstrapped: true, Deployed: false},
			},
		}},
		{"develop-active/first-deploy/implicit-webserver", StateEnvelope{
			Phase: PhaseDevelopActive, Environment: EnvContainer,
			Services: []ServiceSnapshot{
				{Hostname: "appdev", TypeVersion: "php-nginx@8.4", RuntimeClass: topology.RuntimeImplicitWeb, Mode: topology.ModeStandard, Stages: []topology.StageRef{{Hostname: "appstage"}}, CloseDeployMode: topology.CloseModeUnset, Bootstrapped: true, Deployed: false},
				{Hostname: "appstage", TypeVersion: "php-nginx@8.4", RuntimeClass: topology.RuntimeImplicitWeb, Mode: topology.ModeStage, CloseDeployMode: topology.CloseModeUnset, Bootstrapped: true, Deployed: false},
			},
		}},
		{"develop-active/first-deploy/local", StateEnvelope{
			Phase: PhaseDevelopActive, Environment: EnvLocal,
			Services: []ServiceSnapshot{
				{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Stages: []topology.StageRef{{Hostname: "appstage"}}, CloseDeployMode: topology.CloseModeUnset, Bootstrapped: true, Deployed: false},
				{Hostname: "appstage", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStage, CloseDeployMode: topology.CloseModeUnset, Bootstrapped: true, Deployed: false},
			},
		}},

		// Develop-active deployed iterations across modes/close-modes/triggers.
		{"develop-active/auto/dev/container", StateEnvelope{
			Phase: PhaseDevelopActive, Environment: EnvContainer,
			Services: []ServiceSnapshot{{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeDev, CloseDeployMode: topology.CloseModeAuto, Bootstrapped: true, Deployed: true, Status: platform.ReadServiceStatus("READY_TO_DEPLOY"), DeployHistory: "none"}},
		}},
		// R3 (spec-workflows.md §8): a READY_TO_DEPLOY/FAILED service that
		// already holds failed deploy history — reachability pin for
		// develop-failed-build-recover, the non-destructive sibling of
		// develop-ready-to-deploy (mutually exclusive per deployHistory).
		{"develop-active/failed-build-recover", StateEnvelope{
			Phase: PhaseDevelopActive, Environment: EnvContainer,
			Services: []ServiceSnapshot{{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeDev, CloseDeployMode: topology.CloseModeAuto, Bootstrapped: true, Deployed: true, Status: platform.ReadServiceStatus("FAILED"), DeployHistory: "failed"}},
		}},
		{"develop-active/auto/simple/container", StateEnvelope{
			Phase: PhaseDevelopActive, Environment: EnvContainer,
			Services: []ServiceSnapshot{{Hostname: "appdev", TypeVersion: "go@1.22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeSimple, CloseDeployMode: topology.CloseModeAuto, Bootstrapped: true, Deployed: true}},
		}},
		{"develop-active/auto/standard/container", StateEnvelope{
			Phase: PhaseDevelopActive, Environment: EnvContainer,
			Services: []ServiceSnapshot{{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Stages: []topology.StageRef{{Hostname: "appstage"}}, CloseDeployMode: topology.CloseModeAuto, Bootstrapped: true, Deployed: true}},
		}},
		{"develop-active/auto/dev/local", StateEnvelope{
			Phase: PhaseDevelopActive, Environment: EnvLocal,
			Services: []ServiceSnapshot{{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeLocalStage, CloseDeployMode: topology.CloseModeAuto, Bootstrapped: true, Deployed: true}},
		}},
		{"develop-active/auto/local-mode-dev-deployed", StateEnvelope{
			Phase: PhaseDevelopActive, Environment: EnvLocal,
			Services: []ServiceSnapshot{{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeDev, CloseDeployMode: topology.CloseModeAuto, Bootstrapped: true, Deployed: true}},
		}},
		{"develop-active/auto/standard/local-deployed", StateEnvelope{
			Phase: PhaseDevelopActive, Environment: EnvLocal,
			Services: []ServiceSnapshot{{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Stages: []topology.StageRef{{Hostname: "appstage"}}, CloseDeployMode: topology.CloseModeAuto, Bootstrapped: true, Deployed: true}},
		}},
		{"develop-active/git-push/standard/local-deployed", StateEnvelope{
			Phase: PhaseDevelopActive, Environment: EnvLocal,
			Services: []ServiceSnapshot{{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Stages: []topology.StageRef{{Hostname: "appstage"}}, CloseDeployMode: topology.CloseModeAuto, GitPushState: topology.GitPushConfigured, BuildIntegration: topology.BuildIntegrationWebhook, Bootstrapped: true, Deployed: true}},
		}},
		{"develop-active/git-push/standard/container-broken", StateEnvelope{
			// GitPushState=broken (previously-configured credential
			// degraded) → develop-git-push-broken fires; the
			// configured-only develop-git-push-delivery must NOT fire.
			// Pair fixture so the stage half doesn't accidentally
			// double-render either atom.
			Phase: PhaseDevelopActive, Environment: EnvContainer,
			Services: []ServiceSnapshot{
				{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Stages: []topology.StageRef{{Hostname: "appstage"}}, CloseDeployMode: topology.CloseModeAuto, GitPushState: topology.GitPushBroken, Bootstrapped: true, Deployed: true},
				{Hostname: "appstage", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStage, CloseDeployMode: topology.CloseModeAuto, GitPushState: topology.GitPushBroken, Bootstrapped: true, Deployed: true},
			},
		}},
		{"develop-active/first-deploy/implicit-webserver-local", StateEnvelope{
			Phase: PhaseDevelopActive, Environment: EnvLocal,
			Services: []ServiceSnapshot{
				{Hostname: "appdev", TypeVersion: "php-nginx@8.4", RuntimeClass: topology.RuntimeImplicitWeb, Mode: topology.ModeStandard, Stages: []topology.StageRef{{Hostname: "appstage"}}, CloseDeployMode: topology.CloseModeUnset, Bootstrapped: true, Deployed: false},
				{Hostname: "appstage", TypeVersion: "php-nginx@8.4", RuntimeClass: topology.RuntimeImplicitWeb, Mode: topology.ModeStage, CloseDeployMode: topology.CloseModeUnset, Bootstrapped: true, Deployed: false},
			},
		}},
		{"develop-active/git-push/standard/container", StateEnvelope{
			// Two-snapshot pair (dev + stage) per deploy-decomp P3 §G5 ship
			// gate. Future close-mode-git-push atom (Phase 8, modes:
			// [standard, simple, local-stage, local-only]) renders ONCE for
			// the dev-half hostname; the stage-half (Mode=stage) does not
			// match. Without the pair fixture, single-render regressions
			// could re-introduce the original P1 double-render bug.
			Phase: PhaseDevelopActive, Environment: EnvContainer,
			Services: []ServiceSnapshot{
				{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Stages: []topology.StageRef{{Hostname: "appstage"}}, CloseDeployMode: retiredCloseModeGitPush, GitPushState: topology.GitPushConfigured, BuildIntegration: topology.BuildIntegrationWebhook, Bootstrapped: true, Deployed: true},
				{Hostname: "appstage", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStage, CloseDeployMode: retiredCloseModeGitPush, GitPushState: topology.GitPushConfigured, BuildIntegration: topology.BuildIntegrationWebhook, Bootstrapped: true, Deployed: true},
			},
		}},
		{"develop-active/git-push/standard/container-never-deployed", StateEnvelope{
			// BuildIntegration=webhook + Deployed=false fires
			// develop-record-external-deploy (post-C2 closure: atom carries
			// `deployStates: [never-deployed]` + `buildIntegrations:
			// [webhook, actions]` — agent pushed via git-push, build is
			// async, atom prompts the record-deploy bridge call).
			Phase: PhaseDevelopActive, Environment: EnvContainer,
			Services: []ServiceSnapshot{
				{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Stages: []topology.StageRef{{Hostname: "appstage"}}, CloseDeployMode: retiredCloseModeGitPush, GitPushState: topology.GitPushConfigured, BuildIntegration: topology.BuildIntegrationWebhook, Bootstrapped: true, Deployed: false},
				{Hostname: "appstage", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStage, CloseDeployMode: retiredCloseModeGitPush, GitPushState: topology.GitPushConfigured, BuildIntegration: topology.BuildIntegrationWebhook, Bootstrapped: true, Deployed: false},
			},
		}},
		{"develop-active/manual/dev/container", StateEnvelope{
			Phase: PhaseDevelopActive, Environment: EnvContainer,
			Services: []ServiceSnapshot{{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeDev, CloseDeployMode: topology.CloseModeManual, Bootstrapped: true, Deployed: true}},
		}},
		{"develop-active/static/standard/container", StateEnvelope{
			Phase: PhaseDevelopActive, Environment: EnvContainer,
			Services: []ServiceSnapshot{{Hostname: "appdev", TypeVersion: "static", RuntimeClass: topology.RuntimeStatic, Mode: topology.ModeStandard, CloseDeployMode: topology.CloseModeAuto, Bootstrapped: true, Deployed: true}},
		}},
		{"develop-active/implicit-webserver/standard/container", StateEnvelope{
			Phase: PhaseDevelopActive, Environment: EnvContainer,
			Services: []ServiceSnapshot{{Hostname: "appdev", TypeVersion: "php-nginx@8.4", RuntimeClass: topology.RuntimeImplicitWeb, Mode: topology.ModeStandard, CloseDeployMode: topology.CloseModeAuto, Bootstrapped: true, Deployed: true}},
		}},
		{"develop-active/standard-pair-deployed", StateEnvelope{
			Phase: PhaseDevelopActive, Environment: EnvContainer,
			Services: []ServiceSnapshot{
				{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Stages: []topology.StageRef{{Hostname: "appstage"}}, CloseDeployMode: topology.CloseModeAuto, Bootstrapped: true, Deployed: true},
				{Hostname: "appstage", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStage, CloseDeployMode: topology.CloseModeAuto, Bootstrapped: true, Deployed: true},
			},
		}},
		{"develop-active/standard-pair-unset", StateEnvelope{
			// Adopted standard pair, close-mode never picked. Most common
			// state after `bootstrap route=adopt` — both halves carry
			// Deployed=true (lifetime flag on adopted ACTIVE services) but
			// the dev half just iterated and the stage half is still on
			// the adopt-time artifact. develop-standard-unset-promote-stage
			// is the only atom in the (standard, deployed, unset)
			// triple that surfaces a cross-deploy template; without it,
			// both real-world sessions stopped at the dev URL.
			Phase: PhaseDevelopActive, Environment: EnvContainer,
			Services: []ServiceSnapshot{
				{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Stages: []topology.StageRef{{Hostname: "appstage"}}, CloseDeployMode: topology.CloseModeUnset, Bootstrapped: true, Deployed: true},
				{Hostname: "appstage", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStage, CloseDeployMode: topology.CloseModeUnset, Bootstrapped: true, Deployed: true},
			},
		}},

		// Develop-closed-auto.
		{"develop-closed-auto", StateEnvelope{Phase: PhaseDevelopClosed, Environment: EnvContainer}},

		// Strategy-setup — git-push capability not yet configured.
		{"strategy-setup/git-push-unconfigured/container", StateEnvelope{
			Phase: PhaseStrategySetup, Environment: EnvContainer,
			Services: []ServiceSnapshot{{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, CloseDeployMode: retiredCloseModeGitPush, GitPushState: topology.GitPushUnconfigured, BuildIntegration: topology.BuildIntegrationNone, Bootstrapped: true, Deployed: false}},
		}},
		{"strategy-setup/git-push-unconfigured/local", StateEnvelope{
			Phase: PhaseStrategySetup, Environment: EnvLocal,
			Services: []ServiceSnapshot{{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, CloseDeployMode: retiredCloseModeGitPush, GitPushState: topology.GitPushUnconfigured, BuildIntegration: topology.BuildIntegrationNone, Bootstrapped: true, Deployed: false}},
		}},
		// Strategy-setup — git-push configured, build-integration still pending.
		{"strategy-setup/build-integration-pending/container", StateEnvelope{
			Phase: PhaseStrategySetup, Environment: EnvContainer,
			Services: []ServiceSnapshot{{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, CloseDeployMode: retiredCloseModeGitPush, GitPushState: topology.GitPushConfigured, BuildIntegration: topology.BuildIntegrationNone, Bootstrapped: true, Deployed: false}},
		}},

		// Export — every sub-status drives a distinct atom fire-set per
		// the new exportStatus: axis. Cover all 7 so each status-specific
		// atom appears at least once in the panel union.
		{"export-active/scope-prompt", StateEnvelope{
			Phase: PhaseExportActive, Environment: EnvContainer,
			ExportStatus: topology.ExportStatusScopePrompt,
			// Services empty: target unknown at scope-prompt.
		}},
		{"export-active/scaffold-required", StateEnvelope{
			Phase: PhaseExportActive, Environment: EnvContainer,
			ExportStatus: topology.ExportStatusScaffoldRequired,
			Services:     []ServiceSnapshot{{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Bootstrapped: true}},
		}},
		{"export-active/git-push-setup-required", StateEnvelope{
			Phase: PhaseExportActive, Environment: EnvContainer,
			ExportStatus: topology.ExportStatusGitPushSetupRequired,
			Services:     []ServiceSnapshot{{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Bootstrapped: true}},
		}},
		{"export-active/classify-prompt", StateEnvelope{
			Phase: PhaseExportActive, Environment: EnvContainer,
			ExportStatus: topology.ExportStatusClassifyPrompt,
			Services:     []ServiceSnapshot{{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Bootstrapped: true}},
		}},
		{"export-active/validation-failed", StateEnvelope{
			Phase: PhaseExportActive, Environment: EnvContainer,
			ExportStatus: topology.ExportStatusValidationFailed,
			Services:     []ServiceSnapshot{{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Bootstrapped: true}},
		}},
		{"export-active/publish-ready", StateEnvelope{
			Phase: PhaseExportActive, Environment: EnvContainer,
			ExportStatus: topology.ExportStatusPublishReady,
			Services:     []ServiceSnapshot{{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Bootstrapped: true}},
		}},

		// Launch-production active. Atoms gate on `phases:
		// [launch-production-active]` only — they fire on any envelope in
		// that phase. Single envelope covers all six launch atoms.
		{"launch-production-active", StateEnvelope{
			Phase: PhaseLaunchProductionActive, Environment: EnvContainer,
		}},

		// Pool-migrate active. Its atom gates on `phases:
		// [pool-migrate-active]` only, like the launch atoms.
		{"pool-migrate-active", StateEnvelope{
			Phase: PhasePoolMigrateActive, Environment: EnvContainer,
		}},

		// Diverse managed deps so every per-managed-type env cheatsheet
		// (RC-D / F7 split) fires and is pin-covered here. CoverageGate's
		// canonical fixtures are postgres-focused, so the rare-type
		// cheatsheets carry coverageExempt and are reachability-pinned via
		// this union envelope.
		{"develop-first-deploy-diverse-managed", StateEnvelope{
			Phase: PhaseDevelopActive, Environment: EnvContainer,
			Services: []ServiceSnapshot{
				{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeDev, Bootstrapped: true},
				fixSnapManaged("db", "postgresql@16"),
				fixSnapManaged("storage", "object-storage"),
				fixSnapManaged("search", "meilisearch@1.20"),
				fixSnapManaged("queue", "kafka@3.9"),
				fixSnapManaged("analytics", "clickhouse@25.3"),
			},
			WorkSession: &WorkSessionSummary{Intent: "diverse managed deps", Services: []string{"appdev"}},
		}},

		// A Mate's project whose part is a dev pool: its idle entry and its edit.
		{"mate/idle/empty", StateEnvelope{Phase: PhaseIdle, Environment: EnvContainer, Mate: true, IdleScenario: IdleEmpty}},
		{"mate/idle/dev-pool", StateEnvelope{
			Phase: PhaseIdle, Environment: EnvContainer, Mate: true, IdleScenario: IdleBootstrapped,
			Services: []ServiceSnapshot{fixSnapPool("partpool", "swarm@1")},
		}},
		{"mate/develop-edit/dev-pool", StateEnvelope{
			Phase: PhaseDevelopEdit, Environment: EnvContainer, Mate: true,
			Services: []ServiceSnapshot{fixSnapPool("partpool", "swarm@1")},
		}},
	}

	var union []MatchedRender
	for _, e := range envelopes {
		matches, err := Synthesize(e.env, corpus)
		if err != nil {
			t.Errorf("Synthesize(%s): %v", e.label, err)
			continue
		}
		union = append(union, matches...)
	}

	// Pin every atom that's currently in the `knownUnpinnedAtoms` allowlist
	// (per `corpus_pin_density_test.go`). When this passes, those atoms are
	// no longer "unpinned" — they appear as args to a `requireAtomIDsContain`
	// call (this one), which the AST-based pin-density gate counts.
	requireAtomIDsContain(t, "Phase 8 G2 pin-coverage closure", union,
		// the SQL env cheatsheet (RC-D / F7) — fires on the diverse-managed
		// envelope above. The rare-type cheatsheets (clickhouse-kafka /
		// storage / search) were deleted as redundant with the docs page agents/managed-services.
		"develop-env-cheatsheet-sql",
		// bootstrap-* (17 atoms)
		"bootstrap-adopt-baseline-commit",
		"bootstrap-adopt-discover",
		"bootstrap-classic-plan-dynamic",
		"bootstrap-classic-plan-static",
		"bootstrap-close",
		"bootstrap-close-baseline-commit",
		"bootstrap-discover-local",
		"bootstrap-env-var-discovery",
		"bootstrap-mode-prompt",
		"bootstrap-intro",
		"bootstrap-provision-local",
		"bootstrap-provision-local-finalize",
		"bootstrap-provision-rules",
		"bootstrap-recipe-close",
		"bootstrap-recipe-import-local",
		"bootstrap-recipe-local-clone",
		"bootstrap-resume",
		"bootstrap-route-options",
		"bootstrap-runtime-classes",
		"bootstrap-start-mate",
		"bootstrap-verify",
		"bootstrap-wait-active",
		// develop-* (some pinned already in earlier scenarios)
		"develop-auto-close-semantics",
		"develop-change-drives-deploy",
		"develop-checklist-dev-mode",
		"develop-checklist-simple-mode",
		"develop-close-mode-auto-dev",
		"develop-close-mode-auto-local",
		"develop-close-mode-auto-simple",
		"develop-close-mode-auto-standard",
		"develop-deploy-files-self-deploy",
		"develop-deploy-modes",
		"develop-dev-server-reason-codes",
		"develop-dev-server-triage",
		"develop-dynamic-runtime-start-container",
		"develop-dynamic-runtime-start-local",
		"develop-env-var-channels",
		"develop-env-var-model",
		"develop-first-deploy-asset-pipeline-container",
		"develop-first-deploy-asset-pipeline-local",
		"develop-first-deploy-env-vars",
		"develop-reserved-env-names",
		"develop-first-deploy-execute",
		"develop-first-deploy-intro",
		"develop-first-deploy-promote-stage",
		"develop-standard-unset-iterate",
		"develop-standard-unset-promote-stage",
		"develop-first-deploy-scaffold-yaml",
		"develop-first-deploy-verify",
		"develop-first-deploy-write-app",
		"develop-nodejs-greenfield-buildhint",
		"develop-http-diagnostic",
		"develop-implicit-webserver",
		"develop-intro",
		"develop-knowledge-pointers",
		"develop-local-workflow",
		"develop-local-env-channels",
		"develop-local-env-troubleshoot",
		"develop-mode-expansion",
		"develop-platform-rules-common",
		"develop-platform-rules-container",
		"develop-platform-rules-local",
		"develop-close-mode-auto-deploy-local",
		"develop-close-mode-auto-workflow-simple",
		"develop-ready-to-deploy",
		"develop-failed-build-recover",
		"develop-record-external-deploy",
		"develop-build-observe",
		"develop-close-mode-auto",
		"develop-git-push-delivery",
		"develop-git-push-broken",
		"develop-close-mode-manual",
		"setup-git-push-container",
		"setup-git-push-local",
		"setup-build-integration-webhook",
		"setup-build-integration-actions",
		"develop-static-workflow",
		"develop-strategy-awareness",
		"develop-verify-matrix",
		// export-buildFromGit atoms. Each non-intro atom carries an
		// exportStatus: axis so the panel needs the sub-status envelopes
		// above to surface them. (export-variant-prompt removed — the
		// dev/stage variant dimension was deleted; the chosen hostname
		// alone determines the half.)
		"export-intro",
		"export-scope-prompt",
		"export-classify-envs",
		"export-validate",
		"export-publish",
		"export-publish-needs-setup",
		"scaffold-zerops-yaml",
		// launch-production — Phase E pin. The launch atoms fire on the
		// PhaseLaunchProductionActive envelope above. Part 1 atoms + Part 2
		// pipeline atoms (configure-dashboard / skipped /
		// configured) all share the same active phase.
		"launch-scope-prompt",
		"launch-existing-project-conflict",
		"launch-classify-prompt",
		"launch-status-recovery",
		"launch-mutation-key-required",
		"launch-write-prod-setup",
		"launch-delete-key",
		"launch-post-checklist",
		"launch-pipeline-configure-dashboard",
		"launch-pipeline-skipped",
		"launch-pipeline-configured",
		// pool-migrate — the flow's atoms fire on the PhasePoolMigrateActive
		// envelope above.
		"pool-migrate-plan",
		"pool-migrate-move",
		"pool-migrate-env",
		"pool-migrate-image",
		"pool-migrate-retire",
		// a Mate's dev pool — the two mate envelopes above.
		"idle-dev-pool-entry-mate",
		"develop-edit",
		"develop-dev-pool-mate",
		"develop-dev-pool-pitfalls",
		"develop-mate-accept",
		"develop-mate-pages",
	)
}

// TestScenario_NewPartOfSinglePartPairIsAStageNotABootstrap pins the guidance
// at the moment a person asks a project with one complete single-part pair
// for another part: the bootstrap discover step leads to a new setup and
// stage of the pair, deployed or not yet. A repo already read as several parts
// and a project without a standard pair never see it.
func TestScenario_NewPartOfSinglePartPairIsAStageNotABootstrap(t *testing.T) {
	t.Parallel()

	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("LoadAtomCorpus: %v", err)
	}
	const atom = "bootstrap-new-part-of-pair"
	pair := func() []ServiceSnapshot {
		return fixSnapDeployedPairAuto("appdev", "appstage", "nodejs@22")
	}
	discover := &BootstrapSessionSummary{Route: BootstrapRouteClassic, Step: "discover"}
	fires := func(env StateEnvelope) bool {
		out, err := Synthesize(env, corpus)
		if err != nil {
			t.Fatalf("Synthesize: %v", err)
		}
		for _, m := range out {
			if m.AtomID == atom {
				if !strings.Contains(m.Body, ".zcp/dev-servers.json") || !strings.Contains(m.Body, "zerops_dev_server action=start hostname=\"<dev>\" name=<part>") {
					t.Errorf("%s body does not tell the agent to declare and start the new part's dev server:\n%s", atom, m.Body)
				}
				if !strings.Contains(m.Body, "appdev") || !strings.Contains(m.Body, `zerops_knowledge uri="zerops://playbooks/monorepo"`) {
					t.Errorf("%s body lacks the pair or the playbook:\n%s", atom, m.Body)
				}
				return true
			}
		}
		return false
	}

	boot := StateEnvelope{Phase: PhaseBootstrapActive, Environment: EnvContainer, Services: pair(), Bootstrap: discover}
	if got, err := Synthesize(boot, corpus); err != nil {
		t.Fatalf("Synthesize: %v", err)
	} else {
		requireAtomIDsContain(t, "new part of a single-part pair", got, "bootstrap-new-part-of-pair")
	}
	if !fires(boot) {
		t.Errorf("%s did not fire at bootstrap discover with a deployed single-part pair", atom)
	}

	fresh1 := boot
	fresh1.Services = fixSnapBootstrappedNeverDeployedPair("appdev", "appstage", "nodejs@22", topology.RuntimeDynamic)
	if !fires(fresh1) {
		t.Errorf("%s did not fire for a pair that has not been deployed yet", atom)
	}

	multi := boot
	multi.Services = pair()
	multi.Services[0].MultiPart = true
	if fires(multi) {
		t.Errorf("%s fired for a repo already read as several parts", atom)
	}
	fresh := StateEnvelope{Phase: PhaseBootstrapActive, Environment: EnvContainer, Bootstrap: discover}
	if fires(fresh) {
		t.Errorf("%s fired in a project without a pair", atom)
	}
}

// TestScenario_AdoptingAPairAndAddingAPartNamesTheStageNotANewService pins the
// moment the sweep's agent chose the wrong shape: a bootstrap adopt discover
// where the pair is not yet adopted, so the pair carries no mode or deploy
// state. Adopt discover leads to the pair's own setup and stage; other routes
// and steps never see it.
func TestScenario_AdoptingAPairAndAddingAPartNamesTheStageNotANewService(t *testing.T) {
	t.Parallel()

	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("LoadAtomCorpus: %v", err)
	}
	const atom = "bootstrap-adopt-new-part"
	unadopted := []ServiceSnapshot{
		{Hostname: "appdev", TypeVersion: "bun@1.3", RuntimeClass: topology.RuntimeDynamic, Status: platform.ReadServiceStatus("ACTIVE")},
		{Hostname: "appstage", TypeVersion: "bun@1.3", RuntimeClass: topology.RuntimeDynamic, Status: platform.ReadServiceStatus("ACTIVE")},
	}
	fires := func(route BootstrapRoute, step string) (bool, string) {
		env := StateEnvelope{
			Phase: PhaseBootstrapActive, Environment: EnvContainer, Services: unadopted,
			Bootstrap: &BootstrapSessionSummary{Route: route, Step: step},
		}
		out, err := Synthesize(env, corpus)
		if err != nil {
			t.Fatalf("Synthesize: %v", err)
		}
		for _, m := range out {
			if m.AtomID == atom {
				return true, m.Body
			}
		}
		return false, ""
	}

	adoptEnv := StateEnvelope{
		Phase: PhaseBootstrapActive, Environment: EnvContainer, Services: unadopted,
		Bootstrap: &BootstrapSessionSummary{Route: BootstrapRouteAdopt, Step: StepDiscover},
	}
	if got, err := Synthesize(adoptEnv, corpus); err != nil {
		t.Fatalf("Synthesize: %v", err)
	} else {
		requireAtomIDsContain(t, "adopt discover with a new part", got, "bootstrap-adopt-new-part")
	}
	ok, body := fires(BootstrapRouteAdopt, StepDiscover)
	if !ok {
		t.Fatalf("%s did not fire at adopt discover", atom)
	}
	if !strings.Contains(body, `zerops_knowledge uri="zerops://playbooks/monorepo"`) {
		t.Errorf("%s body lacks the monorepo playbook:\n%s", atom, body)
	}
	for _, want := range []string{".zcp/dev-servers.json", "zerops_dev_server action=start hostname=\"<dev>\" name=<part>"} {
		if !strings.Contains(body, want) {
			t.Errorf("%s body does not tell the agent to declare and start the new part's dev server (%q):\n%s", atom, want, body)
		}
	}
	for _, want := range []string{
		"An existing setup and its stage keep their names; only the new part gets a new setup",
		`{"hostname": "appstage", "setupName": "prod"}`,
	} {
		if !strings.Contains(strings.Join(strings.Fields(body), " "), want) {
			t.Errorf("%s body does not tell the agent that the existing setup keeps its name (%q):\n%s", atom, want, body)
		}
	}
	if got, _ := fires(BootstrapRouteAdopt, "provision"); got {
		t.Errorf("%s fired past the adopt discover step", atom)
	}
	if got, _ := fires(BootstrapRouteClassic, StepDiscover); got {
		t.Errorf("%s fired on the classic route", atom)
	}
}

// TestScenario_S16_ExistingRepoRunsItsOwnDevFlow pins that develop starting on
// a never-deployed dev service in a container carries, without a playbook
// call, how a repository that already exists runs its own dev flow there.
func TestScenario_S16_ExistingRepoRunsItsOwnDevFlow(t *testing.T) {
	t.Parallel()

	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("LoadAtomCorpus: %v", err)
	}
	env := StateEnvelope{Phase: PhaseDevelopActive, Environment: EnvContainer,
		Services:    []ServiceSnapshot{fixSnapBootstrappedNeverDeployedUnset("appdev", "nodejs@24", topology.RuntimeDynamic, topology.ModeDev)},
		WorkSession: fixSession("appdev")}
	out, err := Synthesize(env, corpus)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	requireAtomIDsContain(t, "S16 existing repo", out, "develop-first-deploy-existing-repo")
}

// TestScenario_DevPool_FiresOnlyWhenTheProjectHoldsAPool pins that the dev-pool
// guidance reaches a develop session whose work reaches a Swarm pool — here
// through a lease this zcp holds of it — and no other: a project without one
// never carries it, a pool nothing leases does not summon it, and neither
// does a Zerops Box (a sandbox host, not a pool). The full reach rule is
// TestScenario_DevPoolAtom_OnlyWithAPoolOrLeaseInScope.
func TestScenario_DevPool_FiresOnlyWhenTheProjectHoldsAPool(t *testing.T) {
	t.Parallel()

	const atom = "develop-dev-pool"
	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("LoadAtomCorpus: %v", err)
	}
	env := func(extra ...ServiceSnapshot) StateEnvelope {
		return StateEnvelope{Phase: PhaseDevelopActive, Environment: EnvContainer,
			Services:    append([]ServiceSnapshot{{Hostname: "partdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeDev, Bootstrapped: true, Deployed: true}}, extra...),
			WorkSession: fixSession("partdev")}
	}

	leased := env(fixSnapPool("devpool", "swarm@1"))
	leased.Leases = &[]LeaseSnapshot{{Alias: "devpool-1", Pool: "devpool", Branch: "feat", State: "held"}}
	withPool, err := Synthesize(leased, corpus)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	requireAtomIDsContain(t, "a leased pool", withPool, "develop-dev-pool", "develop-dev-pool-pitfalls")

	box := ServiceSnapshot{Hostname: "box", TypeVersion: "ubuntu/zbox@1", RuntimeClass: topology.RuntimeSandbox, Status: platform.ReadServiceStatus("ACTIVE")}
	for label, e := range map[string]StateEnvelope{"no pool": env(), "a Box only": env(box), "a pool nothing leases": env(fixSnapPool("devpool", "swarm@1"))} {
		got, err := Synthesize(e, corpus)
		if err != nil {
			t.Fatalf("Synthesize(%s): %v", label, err)
		}
		for _, m := range got {
			if m.AtomID == atom {
				t.Errorf("%s fired for a project with %s", atom, label)
			}
		}
	}
}

// TestScenario_IdleDevPool_NamesTheLease pins that idle status names the
// lease as the way to work on a project's Swarm pool (docs/spec-workflows.md
// §8 DP-29): whenever an idle project holds a pool — alone, or beside a
// runtime still to adopt or one already bootstrapped — the guidance carries
// zerops_lease's status and acquire, and a project holding only pools is not
// told it is empty. A project without a pool, a Box alone, or a local zcp
// (where no lease is taken) hears nothing of it.
func TestScenario_IdleDevPool_NamesTheLease(t *testing.T) {
	t.Parallel()

	const atom = "idle-dev-pool-entry"
	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("LoadAtomCorpus: %v", err)
	}
	pool := fixSnapPool("webpool", "swarm@1")
	unmanaged := ServiceSnapshot{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Status: platform.ReadServiceStatus("ACTIVE")}
	box := ServiceSnapshot{Hostname: "box", TypeVersion: "ubuntu/zbox@1", RuntimeClass: topology.RuntimeSandbox, Status: platform.ReadServiceStatus("ACTIVE")}

	poolsOnly, err := Synthesize(StateEnvelope{Phase: PhaseIdle, Environment: EnvContainer, IdleScenario: IdleScenario("dev-pool"),
		Services: []ServiceSnapshot{pool, fixSnapPool("hqpool", "swarm-vm@1")}}, corpus)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	requireAtomIDsContain(t, "a project holding only pools", poolsOnly, "idle-dev-pool-entry")
	body := strings.Join(BodiesOf(poolsOnly), "\n")
	for _, want := range []string{`zerops_lease action=status`, `zerops_lease action=acquire`, `workflow="develop"`} {
		if !strings.Contains(body, want) {
			t.Errorf("a project holding only pools: guidance lacks %q:\n%s", want, body)
		}
	}
	for _, m := range poolsOnly {
		if m.AtomID == "idle-bootstrap-entry" {
			t.Errorf("a project holding only pools is told it is empty (%s)", m.AtomID)
		}
	}

	beside, err := Synthesize(StateEnvelope{Phase: PhaseIdle, Environment: EnvContainer, IdleScenario: IdleAdopt,
		Services: []ServiceSnapshot{unmanaged, pool}}, corpus)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	requireAtomIDsContain(t, "a pool beside a runtime to adopt", beside, "idle-adopt-entry", "idle-dev-pool-entry")

	for label, env := range map[string]StateEnvelope{
		"no pool":     {Phase: PhaseIdle, Environment: EnvContainer, IdleScenario: IdleAdopt, Services: []ServiceSnapshot{unmanaged}},
		"a Box alone": {Phase: PhaseIdle, Environment: EnvContainer, IdleScenario: IdleEmpty, Services: []ServiceSnapshot{box}},
		"local zcp":   {Phase: PhaseIdle, Environment: EnvLocal, IdleScenario: IdleScenario("dev-pool"), Services: []ServiceSnapshot{pool}},
	} {
		got, err := Synthesize(env, corpus)
		if err != nil {
			t.Fatalf("Synthesize(%s): %v", label, err)
		}
		for _, m := range got {
			if m.AtomID == atom {
				t.Errorf("%s fired for %s", atom, label)
			}
		}
	}
}

// TestScenario_PoolDevPair_RendersNoContainerWorkOnThePool pins what a pair
// keyed by its dev pool renders, across idle and develop, both close modes
// that drive a deploy, both git-push states and a stage deployed or not: no
// atom binds to the pool except one about pools, no rendered guidance or plan
// step addresses the pool as a container (deploy, verify, dev server, ssh),
// the develop session carries the lease guidance, and the stage's deploy
// step runs from a lease.
func TestScenario_PoolDevPair_RendersNoContainerWorkOnThePool(t *testing.T) {
	t.Parallel()

	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("LoadAtomCorpus: %v", err)
	}
	byID := make(map[string]KnowledgeAtom, len(corpus))
	for _, a := range corpus {
		byID[a.ID] = a
	}
	containerWork := []string{
		`targetService="apppool"`, `sourceService="apppool"`, `serviceHostname="apppool"`,
		`hostname="apppool"`, `ssh apppool`, `/var/www/apppool`, `targetService=apppool`, `sourceService=apppool`,
	}
	services := func(closeMode topology.CloseDeployMode, gitPush topology.GitPushState, stageDeployed bool) []ServiceSnapshot {
		s := poolDevPairServices(closeMode, gitPush)
		s[0].TypeVersion, s[0].Status, s[0].BuildIntegration = "swarm@1", platform.ReadServiceStatus("ACTIVE"), topology.BuildIntegrationNone
		s[1].TypeVersion, s[1].Status, s[1].BuildIntegration = "nodejs@22", platform.ReadServiceStatus("ACTIVE"), topology.BuildIntegrationNone
		s[1].Deployed = stageDeployed
		return s
	}
	held := &[]LeaseSnapshot{{Alias: "apppool-4", Pool: "apppool", Branch: "feat-x", ContainerHostname: "node-id-4.runtime.apppool.zerops", State: "held"}}

	for _, closeMode := range []topology.CloseDeployMode{topology.CloseModeAuto, topology.CloseModeUnset} {
		for _, gitPush := range []topology.GitPushState{topology.GitPushUnconfigured, topology.GitPushConfigured} {
			for _, stageDeployed := range []bool{true, false} {
				envs := map[string]StateEnvelope{
					"idle": {Phase: PhaseIdle, Environment: EnvContainer, IdleScenario: IdleBootstrapped,
						Services: services(closeMode, gitPush, stageDeployed), Leases: held},
					"develop, stage in scope": {Phase: PhaseDevelopActive, Environment: EnvContainer,
						Services: services(closeMode, gitPush, stageDeployed), Leases: held, WorkSession: fixSession("appstage")},
					"develop, pool named in scope": {Phase: PhaseDevelopActive, Environment: EnvContainer,
						Services: services(closeMode, gitPush, stageDeployed), Leases: held, WorkSession: fixSession("apppool", "appstage")},
				}
				for label, env := range envs {
					label = fmt.Sprintf("%s (close=%s gitPush=%s stageDeployed=%v)", label, closeMode, gitPush, stageDeployed)
					out, err := Synthesize(env, corpus)
					if err != nil {
						t.Fatalf("%s: Synthesize: %v", label, err)
					}
					for _, m := range out {
						if m.Service != nil && m.Service.Hostname == "apppool" && !slices.Contains(byID[m.AtomID].Axes.Runtimes, topology.RuntimePool) {
							t.Errorf("%s: %s bound to the pool", label, m.AtomID)
						}
						for _, needle := range containerWork {
							if strings.Contains(m.Body, needle) {
								t.Errorf("%s: %s addresses the pool as a container (%s)", label, m.AtomID, needle)
							}
						}
					}
					if env.Phase == PhaseDevelopActive {
						requireAtomIDsContain(t, label, out, "develop-dev-pool")
					}
					plan := BuildPlan(env)
					for _, step := range append([]NextAction{plan.Primary}, perServiceActions(plan)...) {
						for _, k := range []string{"targetService", "sourceService", "serviceHostname", "hostname"} {
							if step.Args[k] == "apppool" {
								t.Errorf("%s: plan step %s %v addresses the pool", label, step.Tool, step.Args)
							}
						}
					}
					if env.Phase == PhaseDevelopActive && plan.Primary.Tool == "zerops_deploy" && plan.Primary.Args["sourceService"] != "apppool-4" {
						t.Errorf("%s: the stage deploys from %q, want the lease apppool-4", label, plan.Primary.Args["sourceService"])
					}
				}
			}
		}
	}
}

// perServiceActions returns plan.PerService's actions in hostname order.
func perServiceActions(plan Plan) []NextAction {
	hosts := make([]string, 0, len(plan.PerService))
	for h := range plan.PerService {
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)
	out := make([]NextAction, 0, len(hosts))
	for _, h := range hosts {
		out = append(out, plan.PerService[h])
	}
	return out
}

// TestScenario_UserSuppliedCode_PlanningPointsAtABox pins where the rule
// "code the app's users send runs in a Zerops Box sandbox beside the app"
// renders (docs/spec-workflows.md §8 PS-15): at the discover step of both
// routes that plan new services — classic and recipe — where the agent
// decides what to create, never at an adopt discover (it plans nothing new)
// or past discover; and in develop as one line of develop-knowledge-pointers,
// for a feature added to an app — never an atom of its own: develop guidance
// sits over the composer's budget, and an atom of its own (~700 B) demoted
// other atoms to one-line heads in a scope mixing deployed and never-deployed
// pairs.
func TestScenario_UserSuppliedCode_PlanningPointsAtABox(t *testing.T) {
	t.Parallel()

	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("LoadAtomCorpus: %v", err)
	}
	const atom = "bootstrap-user-code-box"
	render := func(env StateEnvelope) []MatchedRender {
		t.Helper()
		out, err := Synthesize(env, corpus)
		if err != nil {
			t.Fatalf("Synthesize: %v", err)
		}
		return out
	}
	has := func(matches []MatchedRender, id string) (string, bool) {
		for _, m := range matches {
			if m.AtomID == id {
				return m.Body, true
			}
		}
		return "", false
	}
	boot := func(route BootstrapRoute, step string) StateEnvelope {
		return StateEnvelope{Phase: PhaseBootstrapActive, Environment: EnvContainer, Bootstrap: &BootstrapSessionSummary{Route: route, Step: step}}
	}

	classic := render(boot(BootstrapRouteClassic, StepDiscover))
	requireAtomIDsContain(t, "classic discover plans a Box for users' code", classic, "bootstrap-user-code-box")
	body, _ := has(classic, atom)
	for _, want := range []string{"Zerops Box", "ubuntu/zbox@1", "prg1", `zerops_knowledge uri="zerops://themes/pools-and-box"`} {
		if !strings.Contains(body, want) {
			t.Errorf("%s body missing %q:\n%s", atom, want, body)
		}
	}
	requireAtomIDsContain(t, "recipe discover plans a Box for users' code", render(boot(BootstrapRouteRecipe, StepDiscover)), "bootstrap-user-code-box")
	for _, tc := range []struct {
		label string
		env   StateEnvelope
	}{
		{"adopt discover plans nothing new", boot(BootstrapRouteAdopt, StepDiscover)},
		{"classic provision is past the decision", boot(BootstrapRouteClassic, StepProvision)},
		{"recipe close is past the decision", boot(BootstrapRouteRecipe, StepClose)},
	} {
		if _, ok := has(render(tc.env), atom); ok {
			t.Errorf("%s: %s fired", tc.label, atom)
		}
	}

	for _, a := range corpus {
		if a.ID == "develop-user-code-box" {
			t.Errorf("%s is an atom of its own; the develop rule is one line of develop-knowledge-pointers", a.ID)
		}
	}
	const developAtom = "develop-knowledge-pointers"
	for _, tc := range []struct {
		label string
		env   StateEnvelope
	}{
		{"a deployed app adding a feature that runs users' code", StateEnvelope{Phase: PhaseDevelopActive, Environment: EnvContainer,
			Services: []ServiceSnapshot{fixSnapDeployedDevAuto("webdev")}}},
		{"a first deploy", StateEnvelope{Phase: PhaseDevelopActive, Environment: EnvContainer,
			Services: fixSnapBootstrappedNeverDeployedPair("appdev", "appstage", "nodejs@22", topology.RuntimeDynamic)}},
	} {
		pointers, ok := has(render(tc.env), developAtom)
		if !ok {
			t.Errorf("%s: %s did not fire", tc.label, developAtom)
			continue
		}
		var bullet string
		for b := range strings.SplitSeq(pointers, "\n- ") {
			if strings.Contains(b, "Zerops Box") {
				bullet = strings.Join(strings.Fields(b), " ")
			}
		}
		for _, want := range []string{"Zerops Box", `zerops_knowledge uri="zerops://themes/pools-and-box"`, "Running code the app's users send"} {
			if !strings.Contains(bullet, want) {
				t.Errorf("%s: %s carries no Box pointer bullet with %q:\n%s", tc.label, developAtom, want, pointers)
			}
		}
	}
}
