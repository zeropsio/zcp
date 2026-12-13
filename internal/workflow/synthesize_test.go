package workflow

import (
	"strings"
	"testing"
	"time"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
)

// corpus returns a small in-memory corpus for synthesizer tests. Keeps the
// tests independent of the embedded atoms whose content may drift.
func synthCorpus() []KnowledgeAtom {
	return []KnowledgeAtom{
		{
			ID: "idle-entry", Priority: 1,
			Axes: AxisVector{Phases: []Phase{PhaseIdle}},
			Body: "Start with status.",
		},
		{
			ID: "develop-dynamic-container", Priority: 2,
			Axes: AxisVector{
				Phases:       []Phase{PhaseDevelopActive},
				Runtimes:     []topology.RuntimeClass{topology.RuntimeDynamic},
				Environments: []Environment{EnvContainer},
			},
			Body: "SSH into {hostname} and run {start-command}.",
		},
		{
			ID: "develop-dynamic-local", Priority: 2,
			Axes: AxisVector{
				Phases:       []Phase{PhaseDevelopActive},
				Runtimes:     []topology.RuntimeClass{topology.RuntimeDynamic},
				Environments: []Environment{EnvLocal},
			},
			Body: "From local, SSH into {hostname}.",
		},
		{
			ID: "develop-push-git", Priority: 3,
			Axes: AxisVector{
				Phases:           []Phase{PhaseDevelopActive},
				CloseDeployModes: []topology.CloseDeployMode{topology.CloseModeGitPush},
			},
			Body: "Push to git.",
		},
		{
			ID: "develop-dev-mode", Priority: 4,
			Axes: AxisVector{
				Phases: []Phase{PhaseDevelopActive},
				Modes:  []topology.Mode{topology.ModeDev},
			},
			Body: "Dev mode rules.",
		},
	}
}

func developEnvelope(env Environment, mode topology.Mode, closeMode topology.CloseDeployMode, runtime topology.RuntimeClass) StateEnvelope {
	return StateEnvelope{
		Phase:       PhaseDevelopActive,
		Environment: env,
		Services: []ServiceSnapshot{{
			Hostname:        "appdev",
			RuntimeClass:    runtime,
			Mode:            mode,
			CloseDeployMode: closeMode,
		}},
		Generated: time.Date(2026, 4, 19, 0, 0, 0, 0, time.UTC),
	}
}

func TestSynthesize_AxisFiltering(t *testing.T) {
	t.Parallel()

	corpus := synthCorpus()
	cases := []struct {
		name     string
		env      StateEnvelope
		wantIDs  []string
		wantNone []string
	}{
		{
			name:    "idle_only",
			env:     StateEnvelope{Phase: PhaseIdle, Environment: EnvLocal},
			wantIDs: []string{"idle-entry"},
			wantNone: []string{
				"develop-dynamic-container", "develop-dynamic-local",
				"develop-push-git", "develop-dev-mode",
			},
		},
		{
			name:    "develop_container_dynamic_pushdev_dev",
			env:     developEnvelope(EnvContainer, topology.ModeDev, topology.CloseModeAuto, topology.RuntimeDynamic),
			wantIDs: []string{"develop-dynamic-container", "develop-dev-mode"},
			wantNone: []string{
				"idle-entry", "develop-dynamic-local", "develop-push-git",
			},
		},
		{
			name:    "develop_local_dynamic_pushgit_dev",
			env:     developEnvelope(EnvLocal, topology.ModeDev, topology.CloseModeGitPush, topology.RuntimeDynamic),
			wantIDs: []string{"develop-dynamic-local", "develop-push-git", "develop-dev-mode"},
			wantNone: []string{
				"idle-entry", "develop-dynamic-container",
			},
		},
		{
			name:    "develop_container_static_pushdev_stage",
			env:     developEnvelope(EnvContainer, topology.ModeStage, topology.CloseModeAuto, topology.RuntimeStatic),
			wantIDs: []string{},
			wantNone: []string{
				"idle-entry", "develop-dynamic-container", "develop-dynamic-local",
				"develop-push-git", "develop-dev-mode",
			},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := SynthesizeBodies(tt.env, corpus)
			if err != nil {
				t.Fatalf("Synthesize: %v", err)
			}
			joined := strings.Join(got, "\n---\n")
			for _, id := range tt.wantIDs {
				atom := findAtom(corpus, id)
				want := bodyAfterSub(atom, tt.env)
				if !strings.Contains(joined, want) {
					t.Errorf("expected atom %s body %q in output, got: %s", id, want, joined)
				}
			}
			for _, id := range tt.wantNone {
				atom := findAtom(corpus, id)
				want := bodyAfterSub(atom, tt.env)
				if strings.Contains(joined, want) {
					t.Errorf("atom %s should NOT appear, got: %s", id, joined)
				}
			}
		})
	}
}

// bodyAfterSub returns the atom body after the same placeholder substitution
// that Synthesize applies. Lets axis-filter assertions compare against what
// actually lands in the synthesized output.
func bodyAfterSub(atom KnowledgeAtom, env StateEnvelope) string {
	hostname, stageHostname := primaryHostnames(env.Services)
	replacer := strings.NewReplacer(
		"{hostname}", hostname,
		"{stage-hostname}", stageHostname,
		"{project-name}", env.Project.Name,
	)
	return firstLine(replacer.Replace(atom.Body))
}

// TestSynthesize_DeployStateFilter covers the never-deployed / deployed axis
// used by the develop first-deploy branch. An atom that declares
// deployStates: [never-deployed] must only fire when at least one bootstrapped
// service has not yet been deployed (no FirstDeployedAt). Deployed-only atoms
// mirror the inverse for the edit-loop branch.
func TestSynthesize_DeployStateFilter(t *testing.T) {
	t.Parallel()

	corpus := []KnowledgeAtom{
		{
			ID: "first-deploy-scaffold", Priority: 2,
			Axes: AxisVector{
				Phases:       []Phase{PhaseDevelopActive},
				DeployStates: []DeployState{DeployStateNeverDeployed},
			},
			Body: "Scaffold and first deploy.",
		},
		{
			ID: "edit-loop", Priority: 2,
			Axes: AxisVector{
				Phases:       []Phase{PhaseDevelopActive},
				DeployStates: []DeployState{DeployStateDeployed},
			},
			Body: "Edit-deploy-verify loop.",
		},
	}

	neverDeployed := StateEnvelope{
		Phase: PhaseDevelopActive,
		Services: []ServiceSnapshot{{
			Hostname:     "appdev",
			RuntimeClass: topology.RuntimeDynamic,
			Bootstrapped: true,
			Deployed:     false,
		}},
	}
	got, err := SynthesizeBodies(neverDeployed, corpus)
	if err != nil {
		t.Fatalf("Synthesize never-deployed: %v", err)
	}
	joined := strings.Join(got, "\n---\n")
	if !strings.Contains(joined, "Scaffold and first deploy.") {
		t.Errorf("never-deployed envelope: expected first-deploy atom, got: %s", joined)
	}
	if strings.Contains(joined, "Edit-deploy-verify loop.") {
		t.Errorf("never-deployed envelope: edit-loop atom should NOT appear, got: %s", joined)
	}

	deployed := StateEnvelope{
		Phase: PhaseDevelopActive,
		Services: []ServiceSnapshot{{
			Hostname:     "appdev",
			RuntimeClass: topology.RuntimeDynamic,
			Bootstrapped: true,
			Deployed:     true,
		}},
	}
	got, err = SynthesizeBodies(deployed, corpus)
	if err != nil {
		t.Fatalf("Synthesize deployed: %v", err)
	}
	joined = strings.Join(got, "\n---\n")
	if !strings.Contains(joined, "Edit-deploy-verify loop.") {
		t.Errorf("deployed envelope: expected edit-loop atom, got: %s", joined)
	}
	if strings.Contains(joined, "Scaffold and first deploy.") {
		t.Errorf("deployed envelope: first-deploy atom should NOT appear, got: %s", joined)
	}
}

// TestAtomSelection_DeployHistoryAxis_Table pins R3 (spec-workflows.md §8):
// atom selection carries a deployHistory axis (none/failed/ok, from R1) so
// override-first advice and non-destructive-recovery advice are mutually
// exclusive per recovery shape. An atom without the axis is unaffected
// (wildcard) regardless of the snapshot's classification.
func TestAtomSelection_DeployHistoryAxis_Table(t *testing.T) {
	t.Parallel()

	corpus := []KnowledgeAtom{
		{
			ID: "ready-to-deploy-fixture", Priority: 2,
			Axes: AxisVector{
				Phases:          []Phase{PhaseDevelopActive},
				ServiceStatuses: []string{"READY_TO_DEPLOY"},
				DeployHistories: []string{"none"},
			},
			Body: "Re-import override=true.",
		},
		{
			ID: "failed-build-recover-fixture", Priority: 2,
			Axes: AxisVector{
				Phases:          []Phase{PhaseDevelopActive},
				ServiceStatuses: []string{"READY_TO_DEPLOY", "FAILED"},
				DeployHistories: []string{"failed"},
			},
			Body: "Read zerops_events then zerops_deploy again.",
		},
		{
			ID: "no-deploy-history-axis-fixture", Priority: 3,
			Axes: AxisVector{
				Phases: []Phase{PhaseDevelopActive},
			},
			Body: "Applies regardless of deploy history.",
		},
	}

	tests := []struct {
		name          string
		deployHistory string
		wantIDs       []string
		notWantIDs    []string
	}{
		{
			name:          "none_selects_ready_to_deploy_not_failed_recover",
			deployHistory: "none",
			wantIDs:       []string{"ready-to-deploy-fixture", "no-deploy-history-axis-fixture"},
			notWantIDs:    []string{"failed-build-recover-fixture"},
		},
		{
			name:          "failed_selects_failed_recover_not_ready_to_deploy",
			deployHistory: "failed",
			wantIDs:       []string{"failed-build-recover-fixture", "no-deploy-history-axis-fixture"},
			notWantIDs:    []string{"ready-to-deploy-fixture"},
		},
		{
			name:          "ok_selects_neither_recovery_atom",
			deployHistory: "ok",
			wantIDs:       []string{"no-deploy-history-axis-fixture"},
			notWantIDs:    []string{"ready-to-deploy-fixture", "failed-build-recover-fixture"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			envelope := StateEnvelope{
				Phase: PhaseDevelopActive,
				Services: []ServiceSnapshot{{
					Hostname:      "appdev",
					RuntimeClass:  topology.RuntimeDynamic,
					Bootstrapped:  true,
					Status:        platform.ReadServiceStatus("READY_TO_DEPLOY"),
					DeployHistory: tt.deployHistory,
				}},
			}
			matches, err := Synthesize(envelope, corpus)
			if err != nil {
				t.Fatalf("Synthesize: %v", err)
			}
			got := make(map[string]bool, len(matches))
			for _, m := range matches {
				got[m.AtomID] = true
			}
			for _, id := range tt.wantIDs {
				if !got[id] {
					t.Errorf("deployHistory=%q: expected atom %q to match; matched=%v", tt.deployHistory, id, got)
				}
			}
			for _, id := range tt.notWantIDs {
				if got[id] {
					t.Errorf("deployHistory=%q: expected atom %q NOT to match; matched=%v", tt.deployHistory, id, got)
				}
			}
		})
	}
}

// TestComposedGuidance_FailedHistoryReadyToDeploy_NoOverrideAdvice is the
// independent-oracle counterpart to TestAtomSelection_DeployHistoryAxis_Table:
// it renders the REAL embedded corpus (not fixtures) for a READY_TO_DEPLOY
// service whose deploy history is "failed" and asserts the FINAL composed
// text — not just atom selection — never carries `override=true` alongside
// the non-destructive recovery advice. This is the exact contradiction R3
// exists to make impossible: develop-ready-to-deploy.md used to fire on
// serviceStatus alone, telling the agent to re-import+override even when
// the service held failed deploy history it would destroy.
func TestComposedGuidance_FailedHistoryReadyToDeploy_NoOverrideAdvice(t *testing.T) {
	t.Parallel()

	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("LoadAtomCorpus: %v", err)
	}
	envelope := StateEnvelope{
		Phase:       PhaseDevelopActive,
		Environment: EnvContainer,
		Services: []ServiceSnapshot{{
			Hostname:      "appdev",
			RuntimeClass:  topology.RuntimeDynamic,
			Mode:          topology.ModeDev,
			Bootstrapped:  true,
			Deployed:      true,
			Status:        platform.ReadServiceStatus("READY_TO_DEPLOY"),
			DeployHistory: "failed",
		}},
	}
	bodies, err := SynthesizeBodies(envelope, corpus)
	if err != nil {
		t.Fatalf("SynthesizeBodies: %v", err)
	}
	composed := strings.Join(bodies, "\n---\n")
	if strings.Contains(composed, "override=true") {
		t.Errorf("composed develop guidance for a failed-history READY_TO_DEPLOY service must never contain override=true, got:\n%s", composed)
	}
	if !strings.Contains(composed, "zerops_deploy") {
		t.Errorf("composed develop guidance must instruct zerops_deploy (non-destructive redeploy), got:\n%s", composed)
	}
	if !strings.Contains(composed, "zerops_events") {
		t.Errorf("composed develop guidance must instruct reading zerops_events for the failure diagnosis, got:\n%s", composed)
	}
}

// TestSynthesize_RenderTimeBodyDedup pins the post-substitution dedup
// added in Phase 4 of atom-corpus-context-trim. Two renders of the same
// atom that produce byte-identical bodies (e.g. service-scoped axis but
// no per-service placeholder in the body) collapse to one render. Atoms
// whose post-substitution bodies DIFFER per service render N× as before.
func TestSynthesize_RenderTimeBodyDedup(t *testing.T) {
	t.Parallel()

	corpus := []KnowledgeAtom{
		{
			// Service-scoped (runtimes) but body has NO {hostname} —
			// per-service substitution is a no-op, two renders identical.
			ID: "identical-rules", Priority: 1,
			Axes: AxisVector{
				Phases:   []Phase{PhaseDevelopActive},
				Runtimes: []topology.RuntimeClass{topology.RuntimeImplicitWeb},
			},
			Body: "Implicit-webserver guidance with no host placeholder.",
		},
		{
			// Service-scoped + per-service body — two renders MUST stay
			// distinct because each carries its host-specific command.
			ID: "host-specific", Priority: 2,
			Axes: AxisVector{
				Phases:       []Phase{PhaseDevelopActive},
				DeployStates: []DeployState{DeployStateNeverDeployed},
			},
			Body: "Run cmd for {hostname}.",
		},
	}

	twoServices := StateEnvelope{
		Phase: PhaseDevelopActive,
		Services: []ServiceSnapshot{
			{Hostname: "appdev", RuntimeClass: topology.RuntimeImplicitWeb, Bootstrapped: true, Deployed: false},
			{Hostname: "appstage", RuntimeClass: topology.RuntimeImplicitWeb, Bootstrapped: true, Deployed: false},
		},
	}
	matches, err := Synthesize(twoServices, corpus)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	var rulesCount, hostCount int
	for _, m := range matches {
		switch m.AtomID {
		case "identical-rules":
			rulesCount++
		case "host-specific":
			hostCount++
		}
	}
	if rulesCount != 1 {
		t.Errorf("identical-body atom rendered %d times, want 1 (dedup should collapse)", rulesCount)
	}
	if hostCount != 2 {
		t.Errorf("host-specific atom rendered %d times, want 2 (different bodies must NOT dedup)", hostCount)
	}
}

// TestSynthesize_EnvelopeDeployStateFilter pins the envelope-scoped twin
// of DeployStates: an atom with envelopeDeployStates: [never-deployed]
// renders ONCE per envelope (not per service) when at least one
// bootstrapped service is in that state. Per-service iteration is the
// trap that motivated this axis (per-service render duplication
// contributed ~10 KB to the standard first-deploy fixture's overflow,
// see plans/atom-corpus-context-trim-2026-04-26.md §4.4 / §17.3).
func TestSynthesize_EnvelopeDeployStateFilter(t *testing.T) {
	t.Parallel()

	corpus := []KnowledgeAtom{
		{
			ID: "rules-once", Priority: 1,
			Axes: AxisVector{
				Phases:               []Phase{PhaseDevelopActive},
				EnvelopeDeployStates: []DeployState{DeployStateNeverDeployed},
			},
			Body: "Envelope rules.",
		},
		{
			ID: "cmds-perservice", Priority: 2,
			Axes: AxisVector{
				Phases:       []Phase{PhaseDevelopActive},
				DeployStates: []DeployState{DeployStateNeverDeployed},
			},
			Body: "Per-service cmds for {hostname}.",
		},
	}

	// Two never-deployed services in the envelope. The rules atom must
	// render exactly once (envelope-scoped); the cmds atom must render
	// twice (per-service). Pre-fix Synthesize had no envelope-deploy-state
	// axis, so a rules atom declaring deployStates would have rendered 2×.
	twoServices := StateEnvelope{
		Phase: PhaseDevelopActive,
		Services: []ServiceSnapshot{
			{Hostname: "appdev", RuntimeClass: topology.RuntimeDynamic, Bootstrapped: true, Deployed: false},
			{Hostname: "appstage", RuntimeClass: topology.RuntimeDynamic, Bootstrapped: true, Deployed: false},
		},
	}
	matches, err := Synthesize(twoServices, corpus)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	var rulesCount, cmdsCount int
	var cmdsHosts []string
	for _, m := range matches {
		switch m.AtomID {
		case "rules-once":
			rulesCount++
		case "cmds-perservice":
			cmdsCount++
			if m.Service != nil {
				cmdsHosts = append(cmdsHosts, m.Service.Hostname)
			}
		}
	}
	if rulesCount != 1 {
		t.Errorf("envelope-scoped rules atom rendered %d times, want 1", rulesCount)
	}
	if cmdsCount != 2 {
		t.Errorf("service-scoped cmds atom rendered %d times, want 2", cmdsCount)
	}
	if len(cmdsHosts) != 2 || cmdsHosts[0] == cmdsHosts[1] {
		t.Errorf("service-scoped cmds atom should bind to both hostnames once each, got: %v", cmdsHosts)
	}

	// Envelope with only deployed services — rules atom must NOT fire.
	allDeployed := StateEnvelope{
		Phase: PhaseDevelopActive,
		Services: []ServiceSnapshot{
			{Hostname: "appdev", RuntimeClass: topology.RuntimeDynamic, Bootstrapped: true, Deployed: true},
		},
	}
	matches, err = Synthesize(allDeployed, corpus)
	if err != nil {
		t.Fatalf("Synthesize all-deployed: %v", err)
	}
	for _, m := range matches {
		if m.AtomID == "rules-once" {
			t.Errorf("envelope-scoped rules atom must not fire when no service is never-deployed")
		}
	}

	// Bootstrapped=false service is skipped (deploy state undefined).
	notBootstrapped := StateEnvelope{
		Phase: PhaseDevelopActive,
		Services: []ServiceSnapshot{
			{Hostname: "appdev", RuntimeClass: topology.RuntimeDynamic, Bootstrapped: false},
		},
	}
	matches, err = Synthesize(notBootstrapped, corpus)
	if err != nil {
		t.Fatalf("Synthesize not-bootstrapped: %v", err)
	}
	for _, m := range matches {
		if m.AtomID == "rules-once" {
			t.Errorf("envelope-scoped rules atom must not fire when no service is bootstrapped")
		}
	}
}

// TestSynthesize_ExportStatusFilter pins the new exportStatus: axis
// introduced by the atom-corpus-verification plan (Phase 0a). The axis
// is envelope-scoped — matches against StateEnvelope.ExportStatus
// directly. An atom declaring exportStatus: [publish-ready] fires only
// when env.ExportStatus == "publish-ready"; doesn't fire on other
// statuses or on a zero-value envelope.ExportStatus. Atoms without the
// axis are unaffected (no gate).
func TestSynthesize_ExportStatusFilter(t *testing.T) {
	t.Parallel()

	corpus := []KnowledgeAtom{
		{
			ID: "publish-only", Priority: 1,
			Axes: AxisVector{
				Phases:         []Phase{PhaseExportActive},
				ExportStatuses: []topology.ExportStatus{topology.ExportStatusPublishReady},
			},
			Body: "Publish-ready guidance.",
		},
		{
			ID: "scope-or-variant", Priority: 2,
			Axes: AxisVector{
				Phases: []Phase{PhaseExportActive},
				ExportStatuses: []topology.ExportStatus{
					topology.ExportStatusScopePrompt,
					topology.ExportStatusClassifyPrompt,
				},
			},
			Body: "Scope or variant prompt.",
		},
		{
			ID: "any-export", Priority: 3,
			Axes: AxisVector{
				Phases: []Phase{PhaseExportActive},
			},
			Body: "Universal export framing.",
		},
	}

	cases := []struct {
		name      string
		envStatus topology.ExportStatus
		wantIDs   []string
	}{
		{
			name:      "publish_ready_matches_publish_only",
			envStatus: topology.ExportStatusPublishReady,
			wantIDs:   []string{"publish-only", "any-export"},
		},
		{
			name:      "scope_prompt_matches_scope_or_variant",
			envStatus: topology.ExportStatusScopePrompt,
			wantIDs:   []string{"scope-or-variant", "any-export"},
		},
		{
			name:      "variant_prompt_matches_scope_or_variant",
			envStatus: topology.ExportStatusClassifyPrompt,
			wantIDs:   []string{"scope-or-variant", "any-export"},
		},
		{
			name:      "scaffold_required_matches_only_universal",
			envStatus: topology.ExportStatusScaffoldRequired,
			wantIDs:   []string{"any-export"},
		},
		{
			name:      "unset_env_status_matches_only_universal",
			envStatus: topology.ExportStatusUnset,
			wantIDs:   []string{"any-export"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := StateEnvelope{
				Phase:        PhaseExportActive,
				ExportStatus: tc.envStatus,
			}
			matches, err := Synthesize(env, corpus)
			if err != nil {
				t.Fatalf("Synthesize: %v", err)
			}
			gotIDs := make([]string, 0, len(matches))
			for _, m := range matches {
				gotIDs = append(gotIDs, m.AtomID)
			}
			if len(gotIDs) != len(tc.wantIDs) {
				t.Fatalf("matched %d atoms, want %d (got %v, want %v)", len(gotIDs), len(tc.wantIDs), gotIDs, tc.wantIDs)
			}
			for i, want := range tc.wantIDs {
				if gotIDs[i] != want {
					t.Errorf("match[%d] = %q, want %q (full got: %v, want: %v)", i, gotIDs[i], want, gotIDs, tc.wantIDs)
				}
			}
		})
	}

	// Atoms with exportStatus: gate but envelope is in a non-export phase
	// must NOT fire — the phases axis already rejects them, but pin the
	// behavior so a future refactor of atomEnvelopeAxesMatch ordering
	// doesn't accidentally surface non-export atoms by export status.
	t.Run("non_export_phase_blocks_atom", func(t *testing.T) {
		t.Parallel()
		env := StateEnvelope{
			Phase:        PhaseDevelopActive,
			ExportStatus: topology.ExportStatusPublishReady,
		}
		matches, err := Synthesize(env, corpus)
		if err != nil {
			t.Fatalf("Synthesize: %v", err)
		}
		for _, m := range matches {
			t.Errorf("export-active atom %q must not fire under PhaseDevelopActive (got match)", m.AtomID)
		}
	})
}

// TestParseAtom_DeployStatesAndEnvelopeDeployStatesMutuallyExclusive
// pins the parse-time guard: an atom declaring BOTH service-scoped
// deployStates and envelope-scoped envelopeDeployStates is ambiguous —
// service-scoped wants to render per-host, envelope-scoped wants to
// render once. The parser rejects so the conflict surfaces in the build,
// not as silent double-rendering at runtime.
func TestParseAtom_DeployStatesAndEnvelopeDeployStatesMutuallyExclusive(t *testing.T) {
	t.Parallel()
	src := "---\n" +
		"id: bad-atom\n" +
		"phases: [develop-active]\n" +
		"deployStates: [never-deployed]\n" +
		"envelopeDeployStates: [never-deployed]\n" +
		"---\n" +
		"body\n"
	if _, err := ParseAtom(src); err == nil {
		t.Fatal("ParseAtom: expected error for atom declaring both deployStates and envelopeDeployStates")
	}
}

// TestSynthesize_ServiceScopedAxesRequireSameService pins the conjunction
// invariant: an atom declaring multiple service-scoped axes (modes,
// strategies, runtimes, deployStates) fires only when ONE service satisfies
// all of them. Disjunction across services would fire atoms whose body
// references a service the atom isn't semantically about — e.g. strategy-
// review surfacing because service A is deployed and (different) service B
// has unset strategy.
// TestSynthesize_WorkSessionScopeFilter: when envelope.WorkSession
// has a non-empty Services list, per-service axis matching narrows to
// in-scope hostnames only — atoms with per-service axes only fire for
// scope services, not the project's full service list. Without the
// filter, status responses with scope=[1 service] in a 4-service project
// rendered atoms 4× when only 1× was relevant.
func TestSynthesize_WorkSessionScopeFilter(t *testing.T) {
	t.Parallel()

	corpus := []KnowledgeAtom{
		{
			ID:   "auto-only",
			Axes: AxisVector{Phases: []Phase{PhaseDevelopActive}, CloseDeployModes: []topology.CloseDeployMode{topology.CloseModeAuto}},
			Body: "auto atom for {hostname}",
		},
	}

	// Project has 3 services on closeMode=auto. Without scope, the atom
	// renders 3× (one per host).
	project := []ServiceSnapshot{
		{Hostname: "appdev", RuntimeClass: topology.RuntimeDynamic, Bootstrapped: true, Deployed: true, CloseDeployMode: topology.CloseModeAuto},
		{Hostname: "webdev", RuntimeClass: topology.RuntimeDynamic, Bootstrapped: true, Deployed: true, CloseDeployMode: topology.CloseModeAuto},
		{Hostname: "workerdev", RuntimeClass: topology.RuntimeDynamic, Bootstrapped: true, Deployed: true, CloseDeployMode: topology.CloseModeAuto},
	}

	// WorkSession=nil → full project, atom renders 3×.
	envIdle := StateEnvelope{Phase: PhaseDevelopActive, Services: project}
	gotIdle, err := SynthesizeBodies(envIdle, corpus)
	if err != nil {
		t.Fatalf("idle synthesize: %v", err)
	}
	matchesIdle := 0
	for _, b := range gotIdle {
		if strings.Contains(b, "auto atom for ") {
			matchesIdle++
		}
	}
	if matchesIdle != 3 {
		t.Errorf("idle (no work session): want 3 renders, got %d", matchesIdle)
	}

	// WorkSession scoped to 1 service → atom renders 1× and only for the
	// scope hostname.
	envScoped := StateEnvelope{
		Phase:    PhaseDevelopActive,
		Services: project,
		WorkSession: &WorkSessionSummary{
			Intent:   "fix appdev",
			Services: []string{"appdev"},
		},
	}
	gotScoped, err := SynthesizeBodies(envScoped, corpus)
	if err != nil {
		t.Fatalf("scoped synthesize: %v", err)
	}
	joined := strings.Join(gotScoped, "\n")
	if strings.Count(joined, "auto atom for ") != 1 {
		t.Errorf("scoped (work session 1 host): want 1 render, got %d in %q", strings.Count(joined, "auto atom for "), joined)
	}
	if !strings.Contains(joined, "auto atom for appdev") {
		t.Errorf("scoped: expected render for appdev, got %q", joined)
	}
	if strings.Contains(joined, "auto atom for webdev") || strings.Contains(joined, "auto atom for workerdev") {
		t.Errorf("scoped: must not render for out-of-scope services; got %q", joined)
	}
}

// TestSynthesize_WorkSessionScopeFilter_OutOfScopeExcluded pins that a
// service the agent declared out-of-scope (RoleOutOfScope) receives NO
// per-service COMMAND guidance, while a deferred service stays in scope.
// Wave-6 existing-standard-appdev-only-reminders: appstage (outOfScope) got
// a "Promote dev to stage" template + a per-service deploy Next — guidance
// telling the agent to act on a service the user declared off-limits.
func TestSynthesize_WorkSessionScopeFilter_OutOfScopeExcluded(t *testing.T) {
	t.Parallel()

	corpus := []KnowledgeAtom{
		{
			ID:   "auto-only",
			Axes: AxisVector{Phases: []Phase{PhaseDevelopActive}, CloseDeployModes: []topology.CloseDeployMode{topology.CloseModeAuto}},
			Body: "auto atom for {hostname}",
		},
	}
	project := []ServiceSnapshot{
		{Hostname: "appdev", RuntimeClass: topology.RuntimeDynamic, Bootstrapped: true, Deployed: true, CloseDeployMode: topology.CloseModeAuto},
		{Hostname: "appstage", RuntimeClass: topology.RuntimeDynamic, Bootstrapped: true, Deployed: true, CloseDeployMode: topology.CloseModeAuto},
		{Hostname: "workerdev", RuntimeClass: topology.RuntimeDynamic, Bootstrapped: true, Deployed: true, CloseDeployMode: topology.CloseModeAuto},
	}
	env := StateEnvelope{
		Phase:    PhaseDevelopActive,
		Services: project,
		WorkSession: &WorkSessionSummary{
			Intent:   "iterate appdev only",
			Services: []string{"appdev", "appstage", "workerdev"},
			Roles: map[string]string{
				"appstage":  RoleOutOfScope,
				"workerdev": RoleDeferred,
			},
		},
	}
	got, err := SynthesizeBodies(env, corpus)
	if err != nil {
		t.Fatalf("synthesize: %v", err)
	}
	joined := strings.Join(got, "\n")
	if !strings.Contains(joined, "auto atom for appdev") {
		t.Errorf("required appdev must render, got %q", joined)
	}
	if strings.Contains(joined, "auto atom for appstage") {
		t.Errorf("out-of-scope appstage must NOT get per-service command guidance, got %q", joined)
	}
	if !strings.Contains(joined, "auto atom for workerdev") {
		t.Errorf("deferred workerdev should still render (in-scope, just not gating close), got %q", joined)
	}
}

// TestSynthesize_WorkSessionScopeFilter_ServiceAgnosticUnaffected pins
// that atoms WITHOUT per-service axes (service-agnostic) keep firing
// once per envelope regardless of work session scope — they describe
// project-wide concepts, not per-service ones.
func TestSynthesize_WorkSessionScopeFilter_ServiceAgnosticUnaffected(t *testing.T) {
	t.Parallel()

	corpus := []KnowledgeAtom{
		{
			ID:   "project-wide",
			Axes: AxisVector{Phases: []Phase{PhaseDevelopActive}},
			Body: "global atom",
		},
	}
	env := StateEnvelope{
		Phase: PhaseDevelopActive,
		Services: []ServiceSnapshot{
			{Hostname: "appdev", RuntimeClass: topology.RuntimeDynamic, Bootstrapped: true, Deployed: true, CloseDeployMode: topology.CloseModeAuto},
		},
		WorkSession: &WorkSessionSummary{Intent: "x", Services: []string{"appdev"}},
	}
	got, err := SynthesizeBodies(env, corpus)
	if err != nil {
		t.Fatalf("synthesize: %v", err)
	}
	if strings.Count(strings.Join(got, "\n"), "global atom") != 1 {
		t.Errorf("service-agnostic atom: want 1 render, got %d", strings.Count(strings.Join(got, "\n"), "global atom"))
	}
}

func TestSynthesize_ServiceScopedAxesRequireSameService(t *testing.T) {
	t.Parallel()

	corpus := []KnowledgeAtom{
		{
			ID:   "two-axes",
			Axes: AxisVector{Phases: []Phase{PhaseDevelopActive}, DeployStates: []DeployState{DeployStateDeployed}, CloseDeployModes: []topology.CloseDeployMode{topology.CloseModeUnset}},
			Body: "Two-axis atom.",
		},
	}

	// Mixed envelope: A is deployed with push-dev, B is never-deployed with
	// unset. No single service satisfies deployed+unset → atom must NOT fire.
	mixed := StateEnvelope{
		Phase: PhaseDevelopActive,
		Services: []ServiceSnapshot{
			{Hostname: "a", RuntimeClass: topology.RuntimeDynamic, Bootstrapped: true, Deployed: true, CloseDeployMode: topology.CloseModeAuto},
			{Hostname: "b", RuntimeClass: topology.RuntimeDynamic, Bootstrapped: true, Deployed: false, CloseDeployMode: topology.CloseModeUnset},
		},
	}
	got, err := SynthesizeBodies(mixed, corpus)
	if err != nil {
		t.Fatalf("Synthesize mixed: %v", err)
	}
	if strings.Contains(strings.Join(got, "\n"), "Two-axis atom.") {
		t.Error("mixed envelope: two-axis atom must not fire when no single service satisfies both axes")
	}

	// Single service satisfying both axes → atom fires.
	match := StateEnvelope{
		Phase: PhaseDevelopActive,
		Services: []ServiceSnapshot{
			{Hostname: "a", RuntimeClass: topology.RuntimeDynamic, Bootstrapped: true, Deployed: true, CloseDeployMode: topology.CloseModeUnset},
		},
	}
	got, err = SynthesizeBodies(match, corpus)
	if err != nil {
		t.Fatalf("Synthesize match: %v", err)
	}
	if !strings.Contains(strings.Join(got, "\n"), "Two-axis atom.") {
		t.Error("match envelope: two-axis atom must fire when one service satisfies both axes")
	}
}

func TestSynthesize_PrioritySort(t *testing.T) {
	t.Parallel()

	env := developEnvelope(EnvContainer, topology.ModeDev, topology.CloseModeGitPush, topology.RuntimeDynamic)
	got, err := SynthesizeBodies(env, synthCorpus())
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	expectedOrder := []string{
		"SSH into appdev", // priority 2, container
		"Push to git.",    // priority 3
		"Dev mode rules.", // priority 4
	}
	if len(got) != len(expectedOrder) {
		t.Fatalf("want %d atoms, got %d: %v", len(expectedOrder), len(got), got)
	}
	for i, want := range expectedOrder {
		if !strings.Contains(got[i], want) {
			t.Errorf("position %d: expected %q, got %q", i, want, got[i])
		}
	}
}

func TestSynthesize_CompactionSafe(t *testing.T) {
	t.Parallel()

	env := developEnvelope(EnvContainer, topology.ModeDev, topology.CloseModeGitPush, topology.RuntimeDynamic)
	corpus := synthCorpus()
	first, err := SynthesizeBodies(env, corpus)
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	for i := range 10 {
		got, err := SynthesizeBodies(env, corpus)
		if err != nil {
			t.Fatalf("iter %d: %v", i, err)
		}
		if strings.Join(got, "|") != strings.Join(first, "|") {
			t.Fatalf("iter %d output differs; non-deterministic synthesize", i)
		}
	}
}

func TestSynthesize_PlaceholderSubstitution(t *testing.T) {
	t.Parallel()

	corpus := []KnowledgeAtom{
		{
			ID: "hostname-atom", Priority: 1,
			Axes: AxisVector{
				Phases:   []Phase{PhaseDevelopActive},
				Runtimes: []topology.RuntimeClass{topology.RuntimeDynamic},
			},
			Body: "Connect to {hostname}. Stage pair is {stage-hostname}.",
		},
	}
	env := StateEnvelope{
		Phase:       PhaseDevelopActive,
		Environment: EnvLocal,
		Services: []ServiceSnapshot{{
			Hostname: "appdev", RuntimeClass: topology.RuntimeDynamic, Stages: []topology.StageRef{{Hostname: "appstage"}}, Mode: topology.ModeDev,
		}},
	}
	got, err := SynthesizeBodies(env, corpus)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("want 1 atom, got %d", len(got))
	}
	if !strings.Contains(got[0], "Connect to appdev") {
		t.Errorf("hostname not substituted: %s", got[0])
	}
	if !strings.Contains(got[0], "Stage pair is appstage") {
		t.Errorf("stage hostname not substituted: %s", got[0])
	}
}

func TestSynthesize_RouteAxisFiltering(t *testing.T) {
	t.Parallel()

	corpus := []KnowledgeAtom{
		{
			ID: "recipe-only", Priority: 1,
			Axes: AxisVector{
				Phases: []Phase{PhaseBootstrapActive},
				Routes: []BootstrapRoute{BootstrapRouteRecipe},
			},
			Body: "Recipe-only guidance.",
		},
		{
			ID: "classic-or-adopt", Priority: 2,
			Axes: AxisVector{
				Phases: []Phase{PhaseBootstrapActive},
				Routes: []BootstrapRoute{BootstrapRouteClassic, BootstrapRouteAdopt},
			},
			Body: "Classic/adopt guidance.",
		},
		{
			ID: "route-wildcard", Priority: 3,
			Axes: AxisVector{Phases: []Phase{PhaseBootstrapActive}},
			Body: "Fires on any route.",
		},
	}

	cases := []struct {
		name       string
		bootstrap  *BootstrapSessionSummary
		wantIDs    []string
		wantNoneID []string
	}{
		{
			name:       "recipe_route_fires_recipe_and_wildcard",
			bootstrap:  &BootstrapSessionSummary{Route: BootstrapRouteRecipe},
			wantIDs:    []string{"recipe-only", "route-wildcard"},
			wantNoneID: []string{"classic-or-adopt"},
		},
		{
			name:       "classic_route_fires_classic_and_wildcard",
			bootstrap:  &BootstrapSessionSummary{Route: BootstrapRouteClassic},
			wantIDs:    []string{"classic-or-adopt", "route-wildcard"},
			wantNoneID: []string{"recipe-only"},
		},
		{
			name:       "adopt_route_fires_adopt_and_wildcard",
			bootstrap:  &BootstrapSessionSummary{Route: BootstrapRouteAdopt},
			wantIDs:    []string{"classic-or-adopt", "route-wildcard"},
			wantNoneID: []string{"recipe-only"},
		},
		{
			name:       "no_bootstrap_only_fires_wildcard",
			bootstrap:  nil,
			wantIDs:    []string{"route-wildcard"},
			wantNoneID: []string{"recipe-only", "classic-or-adopt"},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := StateEnvelope{
				Phase:       PhaseBootstrapActive,
				Environment: EnvLocal,
				Bootstrap:   tt.bootstrap,
			}
			got, err := SynthesizeBodies(env, corpus)
			if err != nil {
				t.Fatalf("Synthesize: %v", err)
			}
			joined := strings.Join(got, "\n")
			for _, id := range tt.wantIDs {
				atom := findAtom(corpus, id)
				if !strings.Contains(joined, atom.Body) {
					t.Errorf("expected atom %s in output, got: %s", id, joined)
				}
			}
			for _, id := range tt.wantNoneID {
				atom := findAtom(corpus, id)
				if strings.Contains(joined, atom.Body) {
					t.Errorf("atom %s should NOT appear, got: %s", id, joined)
				}
			}
		})
	}
}

// TestSynthesize_LocalDiscoverAtomFiresForAllRoutes pins that
// `bootstrap-discover-local` (the local-mode topology overview) fires
// across ALL three bootstrap routes (recipe / classic / adopt). The
// VPN + .env-bridge guidance in this atom is operational, not route-
// specific.
//
// Originally this test covered both bootstrap-discover-local AND
// bootstrap-provision-local — the latter was tightened to
// `routes: [classic]` per the atom-corpus-verification review (Cycle 1
// S5: bootstrap-provision-local body is classic-construction-specific
// — "Import shape depends on mode" + "Stage properties" don't apply
// to recipe/adopt). The provision-local route-agnostic-firing
// contract is INTENTIONALLY no longer pinned. See
// `internal/workflow/testdata/atom-goldens/_review-ledger.md` S5.
//
// This test fails if someone adds `routes:` back to bootstrap-discover-local.
func TestSynthesize_LocalDiscoverAtomFiresForAllRoutes(t *testing.T) {
	t.Parallel()

	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("LoadAtomCorpus: %v", err)
	}

	atom := findAtom(corpus, "bootstrap-discover-local")
	if atom.ID == "" {
		t.Fatal("atom bootstrap-discover-local missing from corpus")
	}
	if len(atom.Axes.Routes) > 0 {
		t.Errorf("bootstrap-discover-local has routes filter %v — local-mode discovery must stay route-agnostic",
			atom.Axes.Routes)
	}

	routes := []BootstrapRoute{
		BootstrapRouteClassic,
		BootstrapRouteRecipe,
		BootstrapRouteAdopt,
	}
	for _, route := range routes {
		t.Run("bootstrap-discover-local_"+string(route), func(t *testing.T) {
			t.Parallel()
			env := StateEnvelope{
				Phase:       PhaseBootstrapActive,
				Environment: EnvLocal,
				Bootstrap: &BootstrapSessionSummary{
					Route: route,
					Step:  StepDiscover,
				},
				Services: []ServiceSnapshot{{
					Hostname:     "appdev",
					RuntimeClass: topology.RuntimeDynamic,
					Mode:         topology.ModeDev,
				}},
			}
			got, err := SynthesizeBodies(env, corpus)
			if err != nil {
				t.Fatalf("Synthesize: %v", err)
			}
			joined := strings.Join(got, "\n")
			if !strings.Contains(joined, atom.Body[:min(60, len(atom.Body))]) {
				t.Errorf("bootstrap-discover-local not in synthesis output for local+%s — did someone re-add routes: filter?",
					route)
			}
		})
	}
}

// TestSynthesize_LocalProvisionAtomIsClassicOnly pins the post-S5
// behavior: bootstrap-provision-local fires ONLY for the classic route
// (its body is classic-construction-specific — see `_review-ledger.md`
// S5). Recipe + adopt routes get minimal local-mode provision content
// today; sibling adopt/recipe-provision-local atoms are a Cycle 2
// candidate.
func TestSynthesize_LocalProvisionAtomIsClassicOnly(t *testing.T) {
	t.Parallel()

	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("LoadAtomCorpus: %v", err)
	}
	atom := findAtom(corpus, "bootstrap-provision-local")
	if atom.ID == "" {
		t.Fatal("atom bootstrap-provision-local missing from corpus")
	}
	if len(atom.Axes.Routes) != 1 || atom.Axes.Routes[0] != BootstrapRouteClassic {
		t.Errorf("bootstrap-provision-local routes = %v, want [classic] (post-S5 tightening)", atom.Axes.Routes)
	}

	cases := []struct {
		route   BootstrapRoute
		wantHit bool
	}{
		{BootstrapRouteClassic, true},
		{BootstrapRouteRecipe, false},
		{BootstrapRouteAdopt, false},
	}
	for _, tc := range cases {
		t.Run("bootstrap-provision-local_"+string(tc.route), func(t *testing.T) {
			t.Parallel()
			env := StateEnvelope{
				Phase:       PhaseBootstrapActive,
				Environment: EnvLocal,
				Bootstrap: &BootstrapSessionSummary{
					Route: tc.route,
					Step:  StepProvision,
				},
				Services: []ServiceSnapshot{{
					Hostname:     "appdev",
					RuntimeClass: topology.RuntimeDynamic,
					Mode:         topology.ModeDev,
				}},
			}
			got, err := SynthesizeBodies(env, corpus)
			if err != nil {
				t.Fatalf("Synthesize: %v", err)
			}
			joined := strings.Join(got, "\n")
			present := strings.Contains(joined, atom.Body[:min(60, len(atom.Body))])
			if present != tc.wantHit {
				t.Errorf("bootstrap-provision-local present=%v for local+%s, want %v",
					present, tc.route, tc.wantHit)
			}
		})
	}
}

func TestSynthesize_UnknownPlaceholderErrors(t *testing.T) {
	t.Parallel()

	corpus := []KnowledgeAtom{
		{
			ID: "bad", Priority: 1,
			Axes: AxisVector{Phases: []Phase{PhaseIdle}},
			Body: "Unknown {weird-token} here.",
		},
	}
	env := StateEnvelope{Phase: PhaseIdle, Environment: EnvLocal}
	_, err := Synthesize(env, corpus)
	if err == nil {
		t.Fatal("expected error on unknown placeholder")
	}
	if !strings.Contains(err.Error(), "weird-token") {
		t.Errorf("error should name the bad token, got: %v", err)
	}
}

func TestSynthesize_AllowsStartCommandPlaceholder(t *testing.T) {
	t.Parallel()

	corpus := []KnowledgeAtom{
		{
			ID: "run", Priority: 1,
			Axes: AxisVector{
				Phases:   []Phase{PhaseDevelopActive},
				Runtimes: []topology.RuntimeClass{topology.RuntimeDynamic},
			},
			Body: "Run `{start-command}` on {hostname}.",
		},
	}
	env := StateEnvelope{
		Phase:       PhaseDevelopActive,
		Environment: EnvLocal,
		Services:    []ServiceSnapshot{{Hostname: "appdev", RuntimeClass: topology.RuntimeDynamic}},
	}
	got, err := SynthesizeBodies(env, corpus)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if !strings.Contains(got[0], "{start-command}") {
		t.Errorf("start-command should survive untouched: %s", got[0])
	}
	if !strings.Contains(got[0], "appdev") {
		t.Errorf("hostname still expected substituted: %s", got[0])
	}
}

// TestSynthesizeStrategySetup_LocalEnv pins the wrapper's behavior:
// hand it a runtime + snapshots, get back guidance built from a
// StateEnvelope{Phase=PhaseStrategySetup, Environment=local, Services}.
// The wrapper exists so tools/ don't construct envelopes inline; this
// test pins both halves of that contract — the envelope shape AND the
// non-empty atom output for the git-push capability setup case.
func TestSynthesizeStrategySetup_LocalEnv(t *testing.T) {
	t.Parallel()
	snaps := []ServiceSnapshot{{
		Hostname:         "appdev",
		Bootstrapped:     true,
		Mode:             topology.PlanModeDev,
		CloseDeployMode:  topology.CloseModeGitPush,
		GitPushState:     topology.GitPushUnconfigured,
		BuildIntegration: topology.BuildIntegrationNone,
	}}
	got, err := SynthesizeStrategySetup(runtime.Info{InContainer: false}, snaps)
	if err != nil {
		t.Fatalf("SynthesizeStrategySetup: %v", err)
	}
	if got == "" {
		t.Fatal("expected non-empty guidance for git-push setup on local env")
	}
}

// TestSynthesizeStrategySetup_ContainerEnv same wrapper, container env —
// a different set of atoms fires (container-specific push setup) so the
// output must differ from the local case. If both come back identical,
// the Environment axis isn't reaching the synthesizer.
func TestSynthesizeStrategySetup_ContainerEnv(t *testing.T) {
	t.Parallel()
	snaps := []ServiceSnapshot{{
		Hostname:         "appdev",
		Bootstrapped:     true,
		Mode:             topology.PlanModeDev,
		CloseDeployMode:  topology.CloseModeGitPush,
		GitPushState:     topology.GitPushUnconfigured,
		BuildIntegration: topology.BuildIntegrationNone,
	}}
	local, err := SynthesizeStrategySetup(runtime.Info{InContainer: false}, snaps)
	if err != nil {
		t.Fatalf("local: %v", err)
	}
	container, err := SynthesizeStrategySetup(runtime.Info{InContainer: true}, snaps)
	if err != nil {
		t.Fatalf("container: %v", err)
	}
	if local == container {
		t.Errorf("environment axis dropped: local and container guidance are identical")
	}
}

func TestLoadAtomCorpus_EmbeddedParses(t *testing.T) {
	t.Parallel()

	corpus, err := LoadAtomCorpus()
	if err != nil {
		t.Fatalf("LoadAtomCorpus: %v", err)
	}
	if len(corpus) == 0 {
		t.Fatal("expected at least one atom")
	}
	seen := make(map[string]bool, len(corpus))
	for _, atom := range corpus {
		if seen[atom.ID] {
			t.Errorf("duplicate atom id: %s", atom.ID)
		}
		seen[atom.ID] = true
		if len(atom.Axes.Phases) == 0 {
			t.Errorf("atom %s missing phases axis", atom.ID)
		}
	}
}

func findAtom(corpus []KnowledgeAtom, id string) KnowledgeAtom {
	for _, a := range corpus {
		if a.ID == id {
			return a
		}
	}
	return KnowledgeAtom{}
}

func firstLine(body string) string {
	if i := strings.IndexByte(body, '\n'); i > 0 {
		return body[:i]
	}
	return body
}

// TestExpandServicesListDirectives pins the engine ticket E1 placeholder
// expander: `{services-list:TEMPLATE}` directives are replaced with one
// rendering of TEMPLATE per service, joined with newlines, where TEMPLATE
// may itself contain `{hostname}` and `{stage-hostname}` tokens that the
// expander substitutes per service. Directives are top-level brace-matched
// (placeholder tokens like `{hostname}` increment depth and stop being a
// terminator) so TEMPLATE can carry arbitrary placeholder substitutions
// without escaping. Body fragments outside any directive pass through
// unchanged. Empty service list = empty expansion (no error).
func TestExpandServicesListDirectives(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		body     string
		services []ServiceSnapshot
		want     string
		wantErr  bool
	}{
		{
			name: "single_directive_two_services",
			body: "Run for each:\n{services-list:- `zerops_deploy targetService=\"{hostname}\"`}\nDone.",
			services: []ServiceSnapshot{
				{Hostname: "appdev"},
				{Hostname: "apidev"},
			},
			want: "Run for each:\n- `zerops_deploy targetService=\"appdev\"`\n- `zerops_deploy targetService=\"apidev\"`\nDone.",
		},
		{
			name: "stage_hostname_substituted",
			body: "{services-list:- `zerops_deploy sourceService=\"{hostname}\" targetService=\"{stage-hostname}\"`}",
			services: []ServiceSnapshot{
				{Hostname: "appdev", Stages: []topology.StageRef{{Hostname: "appstage"}}},
				{Hostname: "apidev", Stages: []topology.StageRef{{Hostname: "apistage"}}},
			},
			want: "- `zerops_deploy sourceService=\"appdev\" targetService=\"appstage\"`\n- `zerops_deploy sourceService=\"apidev\" targetService=\"apistage\"`",
		},
		{
			name:     "no_directive_passes_through",
			body:     "Plain prose with no directive.",
			services: []ServiceSnapshot{{Hostname: "appdev"}},
			want:     "Plain prose with no directive.",
		},
		{
			name:     "empty_services_yields_empty_expansion",
			body:     "before\n{services-list:- {hostname}}\nafter",
			services: nil,
			want:     "before\n\nafter",
		},
		{
			name: "two_directives_in_body",
			body: "deploy:\n{services-list:- {hostname}}\nverify:\n{services-list:- {hostname}!}",
			services: []ServiceSnapshot{
				{Hostname: "appdev"},
				{Hostname: "apidev"},
			},
			want: "deploy:\n- appdev\n- apidev\nverify:\n- appdev!\n- apidev!",
		},
		{
			name:    "unterminated_directive_errors",
			body:    "before {services-list:- {hostname} after",
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := expandServicesListDirectives(tc.body, tc.services)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil; output=%q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("expansion mismatch:\n got: %q\nwant: %q", got, tc.want)
			}
		})
	}
}

// TestSynthesize_MultiServiceAggregateRendersOnce pins engine ticket E1
// behavior: an atom declaring `multiService: aggregate` with multiple
// matching services produces a SINGLE MatchedRender (Service nil) whose
// body contains `{services-list:TEMPLATE}` expansions enumerating every
// matching service. The same axes-without-aggregate atom would render
// once per matching service (legacy behavior; pinned by
// TestSynthesize_MultiMatchRendersOncePerService). The two-pair fixture
// inherits this behavior — atoms migrated to aggregate render 1× instead
// of 2× per dev/stage pair.
func TestSynthesize_MultiServiceAggregateRendersOnce(t *testing.T) {
	t.Parallel()

	atom := KnowledgeAtom{
		ID:       "test-aggregate-promote",
		Priority: 5,
		Axes: AxisVector{
			Phases:       []Phase{PhaseDevelopActive},
			Modes:        []topology.Mode{topology.ModeStandard},
			DeployStates: []DeployState{DeployStateNeverDeployed},
			MultiService: MultiServiceAggregate,
		},
		Body: "Promote each pair:\n\n{services-list:- `zerops_deploy sourceService=\"{hostname}\" targetService=\"{stage-hostname}\"`}",
	}

	twoPairEnv := StateEnvelope{
		Phase: PhaseDevelopActive,
		Services: []ServiceSnapshot{
			{Hostname: "appdev", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Stages: []topology.StageRef{{Hostname: "appstage"}}, Bootstrapped: true, Deployed: false},
			{Hostname: "appstage", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStage, Bootstrapped: true, Deployed: false},
			{Hostname: "apidev", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Stages: []topology.StageRef{{Hostname: "apistage"}}, Bootstrapped: true, Deployed: false},
			{Hostname: "apistage", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStage, Bootstrapped: true, Deployed: false},
		},
	}

	matches, err := Synthesize(twoPairEnv, []KnowledgeAtom{atom})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if len(matches) != 1 {
		t.Fatalf("aggregate atom rendered %d times, want 1", len(matches))
	}
	if matches[0].Service != nil {
		t.Errorf("aggregate render should have nil Service, got %+v", matches[0].Service)
	}
	body := matches[0].Body
	for _, want := range []string{
		`sourceService="appdev" targetService="appstage"`,
		`sourceService="apidev" targetService="apistage"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("aggregate body missing %q, got:\n%s", want, body)
		}
	}
	// Stage-mode services don't satisfy modes:[standard], so they must
	// NOT appear as the "from" hostname (only dev hosts are listed).
	for _, unwanted := range []string{
		`sourceService="appstage"`,
		`sourceService="apistage"`,
	} {
		if strings.Contains(body, unwanted) {
			t.Errorf("aggregate body wrongly includes stage host as source: %q", unwanted)
		}
	}
}

// TestSynthesize_PerServicePlaceholderBinding pins Phase 2 (F3/C2) of
// the pipeline-repair plan: an atom with service-scoped axes binds
// `{hostname}` substitution to the service that satisfied the axes, not
// to the global primaryHostnames picker. Pre-fix multi-service projects
// could see commands targeted at the wrong service (atom matched via
// service B, rendered with service A's hostname).
//
// Alphabet-rotation: same scenario in two hostname orderings — `apidev`
// or `appdev` first by sort order. The atom must consistently render
// the matched service's hostname regardless of which sorts first.
func TestSynthesize_PerServicePlaceholderBinding(t *testing.T) {
	t.Parallel()

	atom := KnowledgeAtom{
		ID:       "test-first-deploy-write-app",
		Priority: 5,
		Axes: AxisVector{
			Phases:       []Phase{PhaseDevelopActive},
			Modes:        []topology.Mode{topology.ModeDev},
			DeployStates: []DeployState{DeployStateNeverDeployed},
		},
		Body: "Write code on {hostname} and deploy.",
	}

	cases := []struct {
		name          string
		services      []ServiceSnapshot
		wantHost      string
		wantNotInBody string
	}{
		{
			name: "apidev_never_deployed_appdev_deployed",
			services: []ServiceSnapshot{
				{Hostname: "apidev", RuntimeClass: topology.RuntimeDynamic, Bootstrapped: true, Deployed: false, Mode: topology.ModeDev},
				{Hostname: "appdev", RuntimeClass: topology.RuntimeDynamic, Bootstrapped: true, Deployed: true, Mode: topology.ModeDev},
			},
			wantHost:      "apidev",
			wantNotInBody: "appdev",
		},
		{
			name: "appdev_never_deployed_apidev_deployed",
			services: []ServiceSnapshot{
				{Hostname: "apidev", RuntimeClass: topology.RuntimeDynamic, Bootstrapped: true, Deployed: true, Mode: topology.ModeDev},
				{Hostname: "appdev", RuntimeClass: topology.RuntimeDynamic, Bootstrapped: true, Deployed: false, Mode: topology.ModeDev},
			},
			wantHost:      "appdev",
			wantNotInBody: "apidev",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := StateEnvelope{Phase: PhaseDevelopActive, Services: tc.services}
			matches, err := Synthesize(env, []KnowledgeAtom{atom})
			if err != nil {
				t.Fatalf("Synthesize: %v", err)
			}
			if len(matches) != 1 {
				t.Fatalf("expected 1 match (only never-deployed satisfies), got %d", len(matches))
			}
			body := matches[0].Body
			if !strings.Contains(body, tc.wantHost) {
				t.Errorf("body should mention %q, got: %s", tc.wantHost, body)
			}
			if strings.Contains(body, tc.wantNotInBody) {
				t.Errorf("body should NOT mention %q (would indicate global picker bug), got: %s", tc.wantNotInBody, body)
			}
			if matches[0].Service == nil {
				t.Errorf("MatchedRender.Service should be populated for service-scoped atom")
			} else if matches[0].Service.Hostname != tc.wantHost {
				t.Errorf("MatchedRender.Service.Hostname = %q, want %q", matches[0].Service.Hostname, tc.wantHost)
			}
		})
	}
}

// TestSynthesize_MultiMatchRendersOncePerService pins the multi-match
// policy: when multiple services satisfy an atom's service-scoped axes,
// the atom renders once per matching service. Each rendering binds
// `{hostname}` to that service.
func TestSynthesize_MultiMatchRendersOncePerService(t *testing.T) {
	t.Parallel()

	atom := KnowledgeAtom{
		ID:       "test-strategy-iter",
		Priority: 5,
		Axes: AxisVector{
			Phases:           []Phase{PhaseDevelopActive},
			CloseDeployModes: []topology.CloseDeployMode{topology.CloseModeAuto},
		},
		Body: "Push-dev on {hostname}.",
	}
	env := StateEnvelope{
		Phase: PhaseDevelopActive,
		Services: []ServiceSnapshot{
			{Hostname: "apidev", Bootstrapped: true, CloseDeployMode: topology.CloseModeAuto},
			{Hostname: "appdev", Bootstrapped: true, CloseDeployMode: topology.CloseModeAuto},
		},
	}
	matches, err := Synthesize(env, []KnowledgeAtom{atom})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if len(matches) != 2 {
		t.Fatalf("expected 2 matches (one per service), got %d", len(matches))
	}
	seen := map[string]bool{}
	for _, m := range matches {
		if m.Service == nil {
			t.Fatalf("MatchedRender.Service nil for service-scoped atom")
		}
		if !strings.Contains(m.Body, m.Service.Hostname) {
			t.Errorf("body for %s missing hostname: %s", m.Service.Hostname, m.Body)
		}
		seen[m.Service.Hostname] = true
	}
	for _, host := range []string{"apidev", "appdev"} {
		if !seen[host] {
			t.Errorf("expected match for %s, none found", host)
		}
	}
}

// TestSynthesize_StageScopeAxis pins the stageScope: axis. A standard pair's
// dev half reads out-of-scope only when the develop session left its stage
// half out of scope (RC-B); with the stage required, deferred, not listed, or
// no session at all it reads in-scope. A service that is not a pair's dev
// half reads none — so an atom declaring [in-scope, none] still reaches a
// simple-mode service.
func TestSynthesize_StageScopeAxis(t *testing.T) {
	t.Parallel()

	devHalf := ServiceSnapshot{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard, Stages: []topology.StageRef{{Hostname: "appstage"}}, Bootstrapped: true}
	simple := ServiceSnapshot{Hostname: "api", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeSimple, Bootstrapped: true}
	session := func(roles map[string]string, services ...string) *WorkSessionSummary {
		return &WorkSessionSummary{Intent: "work", Services: services, Roles: roles}
	}
	tests := []struct {
		name    string
		svc     ServiceSnapshot
		session *WorkSessionSummary
		want    StageScope
	}{
		{name: "stage left out of the session", svc: devHalf, session: session(map[string]string{"appstage": RoleOutOfScope}, "appdev", "appstage"), want: StageScopeOutOfScope},
		{name: "stage required", svc: devHalf, session: session(nil, "appdev", "appstage"), want: StageScopeInScope},
		{name: "stage deferred", svc: devHalf, session: session(map[string]string{"appstage": RoleDeferred}, "appdev", "appstage"), want: StageScopeInScope},
		{name: "stage not listed", svc: devHalf, session: session(nil, "appdev"), want: StageScopeInScope},
		{name: "no session", svc: devHalf, want: StageScopeInScope},
		{name: "not a pair's dev half", svc: simple, session: session(nil, "api"), want: StageScopeNone},
	}
	atomFor := func(scopes ...StageScope) KnowledgeAtom {
		return KnowledgeAtom{ID: "stage-scope-" + string(scopes[0]), Axes: AxisVector{Phases: []Phase{PhaseDevelopActive}, StageScopes: scopes}, Body: "stage scope " + string(scopes[0]) + " for {hostname}"}
	}
	corpus := []KnowledgeAtom{atomFor(StageScopeInScope), atomFor(StageScopeOutOfScope), atomFor(StageScopeNone)}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := StateEnvelope{Phase: PhaseDevelopActive, Environment: EnvContainer, Services: []ServiceSnapshot{tt.svc}, WorkSession: tt.session}
			matches, err := Synthesize(env, corpus)
			if err != nil {
				t.Fatalf("Synthesize: %v", err)
			}
			got := make([]string, 0, len(matches))
			for _, m := range matches {
				got = append(got, m.AtomID)
			}
			if len(got) != 1 || got[0] != "stage-scope-"+string(tt.want) {
				t.Errorf("matched %v, want only stage-scope-%s", got, tt.want)
			}
		})
	}
}

// TestSynthesize_RuntimeBasesAxis verifies the per-runtime-base axis filter
// (e.g. `runtimeBases: [nodejs]`) matches services whose canonical bare
// runtime base equals one of the listed values. Composite-form TypeVersions
// (`alpine/nodejs@22`, `ubuntu/python@3.12`) are canonicalized before
// comparison; `php-nginx@8.4` matches `[php-nginx]` but NOT `[php]` (family
// matching is a deliberately separate abstraction).
//
// Plan: plans/runtime-bases-axis-and-nodejs-buildhint-2026-05-20.md §3.2 / §5.1
// Codex review: must be added to both hasServiceScopedAxes + serviceSatisfiesAxes
// so the axis participates in same-service conjunction with deployStates.
func TestSynthesize_RuntimeBasesAxis(t *testing.T) {
	t.Parallel()

	type tc struct {
		name        string
		typeVersion string
		bases       []string
		wantMatch   bool
	}
	cases := []tc{
		{"nodejs_bare_match", "nodejs@22", []string{"nodejs"}, true},
		{"python_against_nodejs_no_match", "python@3.12", []string{"nodejs"}, false},
		{"alpine_nodejs_composite_match", "alpine/nodejs@22", []string{"nodejs"}, true},
		{"ubuntu_python_composite_no_match", "ubuntu/python@3.12", []string{"nodejs"}, false},
		{"nodejs_in_multi_base_list_match", "nodejs@22", []string{"nodejs", "python"}, true},
		{"go_against_nodejs_python_no_match", "go@1", []string{"nodejs", "python"}, false},
		{"empty_axis_means_no_gate", "nodejs@22", nil, true},
		{"nonexistent_base_parses_but_never_matches", "nodejs@22", []string{"nonexistent_runtime"}, false},
		// PHP family clarification (codex): `[php]` must NOT match `php-nginx`/`php-apache`.
		// Future PHP atoms enumerate explicitly: `runtimeBases: [php-nginx, php-apache]`.
		{"php_nginx_against_php_family_no_match", "php-nginx@8.4", []string{"php"}, false},
		{"php_nginx_against_php_nginx_match", "php-nginx@8.4", []string{"php-nginx"}, true},
		{"php_apache_in_explicit_list_match", "php-apache@8.4", []string{"php-nginx", "php-apache"}, true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			atom := KnowledgeAtom{
				ID: "runtime-base-test",
				Axes: AxisVector{
					Phases:       []Phase{PhaseDevelopActive},
					RuntimeBases: c.bases,
				},
				Body: "Runtime-base atom.",
			}
			env := StateEnvelope{
				Phase: PhaseDevelopActive,
				Services: []ServiceSnapshot{{
					Hostname:     "appdev",
					TypeVersion:  c.typeVersion,
					RuntimeClass: topology.RuntimeDynamic,
				}},
			}
			got, err := SynthesizeBodies(env, []KnowledgeAtom{atom})
			if err != nil {
				t.Fatalf("Synthesize: %v", err)
			}
			fired := false
			for _, body := range got {
				if strings.Contains(body, "Runtime-base atom.") {
					fired = true
					break
				}
			}
			if fired != c.wantMatch {
				t.Errorf("typeVersion=%q bases=%v: got fired=%v, want %v", c.typeVersion, c.bases, fired, c.wantMatch)
			}
		})
	}
}

// TestSynthesize_RuntimeBasesAxis_SameServiceConjunction verifies that
// `runtimeBases` is a service-scoped axis: when combined with
// `deployStates`, both must be satisfied by the SAME service for the atom
// to fire. The critical bug the plan's first draft would have shipped:
// envelope-scoped deployStates allows deployed Node + never-deployed Python
// to satisfy the atom even though no single service is "Node AND
// never-deployed".
//
// Plan: plans/runtime-bases-axis-and-nodejs-buildhint-2026-05-20.md §3.3
// Codex review: this is THE load-bearing test — without same-service
// conjunction the atom leaks into mixed-runtime mixed-deploy projects.
func TestSynthesize_RuntimeBasesAxis_SameServiceConjunction(t *testing.T) {
	t.Parallel()

	atom := KnowledgeAtom{
		ID: "nodejs-greenfield",
		Axes: AxisVector{
			Phases:       []Phase{PhaseDevelopActive},
			RuntimeBases: []string{"nodejs"},
			DeployStates: []DeployState{DeployStateNeverDeployed},
		},
		Body: "Node greenfield hint.",
	}

	// Mixed: Node DEPLOYED + Python NEVER-DEPLOYED. No single service is
	// "Node AND never-deployed" → atom must NOT fire.
	mixed := StateEnvelope{
		Phase: PhaseDevelopActive,
		Services: []ServiceSnapshot{
			{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Bootstrapped: true, Deployed: true},
			{Hostname: "pythondev", TypeVersion: "python@3.12", RuntimeClass: topology.RuntimeDynamic, Bootstrapped: true, Deployed: false},
		},
	}
	got, err := SynthesizeBodies(mixed, []KnowledgeAtom{atom})
	if err != nil {
		t.Fatalf("Synthesize mixed: %v", err)
	}
	if strings.Contains(strings.Join(got, "\n"), "Node greenfield hint.") {
		t.Error("mixed envelope: atom must NOT fire — no single service is Node+never-deployed (would leak per envelope-scoped misuse)")
	}

	// Match: Node service is itself never-deployed (other services managed
	// or unrelated). Atom MUST fire.
	matchEnv := StateEnvelope{
		Phase: PhaseDevelopActive,
		Services: []ServiceSnapshot{
			{Hostname: "appdev", TypeVersion: "nodejs@22", RuntimeClass: topology.RuntimeDynamic, Bootstrapped: true, Deployed: false},
			{Hostname: "db", TypeVersion: "postgresql@18", RuntimeClass: topology.RuntimeManaged, Bootstrapped: true, Deployed: true},
		},
	}
	got, err = SynthesizeBodies(matchEnv, []KnowledgeAtom{atom})
	if err != nil {
		t.Fatalf("Synthesize match: %v", err)
	}
	if !strings.Contains(strings.Join(got, "\n"), "Node greenfield hint.") {
		t.Error("match envelope: atom must fire — Node service is itself never-deployed")
	}

	// Managed-only services with runtimeBases=[nodejs] never match, even
	// if they happen to be never-deployed.
	managedOnly := StateEnvelope{
		Phase: PhaseDevelopActive,
		Services: []ServiceSnapshot{
			{Hostname: "db", TypeVersion: "postgresql@18", RuntimeClass: topology.RuntimeManaged, Bootstrapped: true, Deployed: false},
		},
	}
	got, err = SynthesizeBodies(managedOnly, []KnowledgeAtom{atom})
	if err != nil {
		t.Fatalf("Synthesize managedOnly: %v", err)
	}
	if strings.Contains(strings.Join(got, "\n"), "Node greenfield hint.") {
		t.Error("managed-only envelope: atom must NOT fire — postgresql is not nodejs runtime base")
	}
}

// --- Fix #18 / A3 (plans/multi-runtime-audit-followup.md section 5 A3):
// every atom rendered through Synthesize carries a visible
// `=== <id> ===\n` header so agents reference atoms by real name in
// self-eval reports instead of hallucinating IDs from semantic memory of
// body content (3 documented hallucination cases, plan section 3.5).
// Uniform, no opt-out (plan section 4 D3) - covers the per-service loop,
// the reference-stub pointer-render, and the aggregate-mode render, since
// all three build a MatchedRender.Body that flows to every Synthesize
// consumer (BodiesOf / SynthesizeBodies / renderGuidance / bootstrap
// guide / export / strategy push-git).

func TestSynthesize_PrependsAtomIDHeader(t *testing.T) {
	t.Parallel()

	corpus := []KnowledgeAtom{
		{
			ID:       "test-atom-one",
			Priority: 1,
			Axes:     AxisVector{Phases: []Phase{PhaseIdle}},
			Body:     "First atom body.",
		},
		{
			ID:       "test-atom-two",
			Priority: 2,
			Axes:     AxisVector{Phases: []Phase{PhaseIdle}},
			Body:     "Second atom body.",
		},
	}

	env := StateEnvelope{Phase: PhaseIdle}
	got, err := Synthesize(env, corpus)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}

	if len(got) != 2 {
		t.Fatalf("expected 2 atoms, got %d", len(got))
	}
	wantHeaders := []string{"=== test-atom-one ===", "=== test-atom-two ==="}
	for i, want := range wantHeaders {
		if !strings.HasPrefix(got[i].Body, want) {
			t.Errorf("atom %d: expected prefix %q, got start: %q", i, want, got[i].Body[:min(50, len(got[i].Body))])
		}
	}
	if !strings.Contains(got[0].Body, "First atom body.") {
		t.Errorf("atom 0: expected body content after header, got: %s", got[0].Body)
	}
	if !strings.Contains(got[1].Body, "Second atom body.") {
		t.Errorf("atom 1: expected body content after header, got: %s", got[1].Body)
	}
}

func TestSynthesize_EmptyBodyStillGetsHeader(t *testing.T) {
	t.Parallel()
	corpus := []KnowledgeAtom{
		{
			ID:       "empty-atom",
			Priority: 1,
			Axes:     AxisVector{Phases: []Phase{PhaseIdle}},
			Body:     "",
		},
	}
	env := StateEnvelope{Phase: PhaseIdle}
	got, err := Synthesize(env, corpus)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 atom, got %d", len(got))
	}
	if !strings.HasPrefix(got[0].Body, "=== empty-atom ===") {
		t.Errorf("empty body: expected header, got: %q", got[0].Body)
	}
}

func TestSynthesize_MultilineBodyPreservesFormatting(t *testing.T) {
	t.Parallel()
	corpus := []KnowledgeAtom{
		{
			ID:       "multiline-atom",
			Priority: 1,
			Axes:     AxisVector{Phases: []Phase{PhaseIdle}},
			Body:     "Line 1\nLine 2\n\nLine 3 after blank.",
		},
	}
	env := StateEnvelope{Phase: PhaseIdle}
	got, err := Synthesize(env, corpus)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if !strings.HasPrefix(got[0].Body, "=== multiline-atom ===\n") {
		t.Errorf("multiline: expected header, got start: %q", got[0].Body[:min(40, len(got[0].Body))])
	}
	if !strings.Contains(got[0].Body, "Line 1\nLine 2") {
		t.Errorf("multiline: internal formatting lost: %s", got[0].Body)
	}
}

// TestSynthesize_ReferenceStubGetsHeader pins the pointer-render branch -
// easy to miss when adapting D3's uniform-header requirement since the
// stub is built by referenceStub(), not the generic per-service replacer.
func TestSynthesize_ReferenceStubGetsHeader(t *testing.T) {
	t.Parallel()
	corpus := []KnowledgeAtom{
		{
			ID:        "ref-atom",
			Title:     "Ref Topic",
			Priority:  1,
			Axes:      AxisVector{Phases: []Phase{PhaseIdle}},
			Body:      "Deep-dive body with no envelope placeholders.",
			Reference: true,
		},
	}
	env := StateEnvelope{Phase: PhaseIdle}
	got, err := Synthesize(env, corpus)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 atom, got %d", len(got))
	}
	if !strings.HasPrefix(got[0].Body, "=== ref-atom ===\n") {
		t.Errorf("reference stub: expected header, got: %q", got[0].Body)
	}
	if !strings.Contains(got[0].Body, "pull on demand") {
		t.Errorf("reference stub: expected pointer text after header, got: %q", got[0].Body)
	}
}

// TestSynthesize_AggregateRenderGetsHeader pins the multiService:aggregate
// branch - the third distinct MatchedRender construction site.
func TestSynthesize_AggregateRenderGetsHeader(t *testing.T) {
	t.Parallel()
	atom := KnowledgeAtom{
		ID:       "aggregate-atom",
		Priority: 1,
		Axes: AxisVector{
			Phases:       []Phase{PhaseDevelopActive},
			Modes:        []topology.Mode{topology.ModeStandard},
			MultiService: MultiServiceAggregate,
		},
		Body: "Aggregate body for {services-list:`{hostname}`}.",
	}
	env := StateEnvelope{
		Phase: PhaseDevelopActive,
		Services: []ServiceSnapshot{
			{Hostname: "appdev", RuntimeClass: topology.RuntimeDynamic, Mode: topology.ModeStandard},
		},
	}
	got, err := Synthesize(env, []KnowledgeAtom{atom})
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 atom, got %d", len(got))
	}
	if !strings.HasPrefix(got[0].Body, "=== aggregate-atom ===\n") {
		t.Errorf("aggregate render: expected header, got: %q", got[0].Body)
	}
}

// TestBodiesOf_CarriesHeaderThrough guards the render-layer wiring: BodiesOf
// (consumed by SynthesizeBodies, tools/workflow.go, tools/workflow_develop.go)
// must not strip the header - every Response.Guidance call site relies on
// Synthesize being the SOLE place the header is added (plan section 5 A3
// locked decision: prepend in Synthesize, not render.go).
func TestBodiesOf_CarriesHeaderThrough(t *testing.T) {
	t.Parallel()
	corpus := []KnowledgeAtom{
		{ID: "bodies-of-atom", Priority: 1, Axes: AxisVector{Phases: []Phase{PhaseIdle}}, Body: "content"},
	}
	env := StateEnvelope{Phase: PhaseIdle}
	matches, err := Synthesize(env, corpus)
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	bodies := BodiesOf(matches)
	if len(bodies) != 1 || !strings.HasPrefix(bodies[0], "=== bodies-of-atom ===\n") {
		t.Errorf("BodiesOf must preserve the atom-ID header, got: %v", bodies)
	}
}
