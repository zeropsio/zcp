package workflow

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// buildGuide assembles a step guide by synthesizing knowledge atoms against a
// minimal StateEnvelope derived from the live BootstrapState.
//
// Under Option A bootstrap never iterates — infra verification hard-stops and
// escalates to the user on any retry. iteration>0 short-circuits atom synthesis
// and returns the hard-stop message so the agent surfaces it cleanly.
func (b *BootstrapState) buildGuide(step string, iteration int, env Environment) string {
	if iteration > 0 {
		return buildBootstrapHardStop(step, b.lastAttestation())
	}

	if step == StepClose && (b.Plan == nil || len(b.Plan.Targets) == 0) {
		return closeGuidance
	}

	// Errors here are build-time defects (corpus-load failure, malformed
	// atom, unknown placeholder). Surface them in the guidance text rather
	// than silently dropping to "" — silent empty guidance is
	// indistinguishable from intentional silence and masks defects until
	// they cause downstream LLM mis-decisions. Pinned by
	// TestBuildGuide_SynthesisErrorPropagates (plan §4 Phase 2 C3).
	corpus, err := LoadAtomCorpus()
	if err != nil {
		return fmt.Sprintf("## ERROR: failed to load atom corpus\n\n%v\n\nThis is a build-time defect — report it. Bootstrap guidance is unavailable until the corpus loads cleanly.", err)
	}
	envelope := b.synthesisEnvelope(step, env)
	matches, err := Synthesize(envelope, corpus)
	if err != nil {
		return fmt.Sprintf("## ERROR: atom synthesis failed for step %q\n\n%v\n\nThis is a build-time defect — report it. Run `make lint-local` to verify the corpus.", step, err)
	}
	// Budget backstop (R1): demote the lowest-relevance atoms to a head rather
	// than letting an oversized bootstrap-step payload hit the transport cap.
	matches = ComposeUnderBudget(matches, corpus, ComposeBodyBudget)
	var composition bootstrapGuideComposition
	for index, match := range matches {
		if index > 0 {
			composition.separator()
		}
		composition.append("atom", match.AtomID, match.Body)
	}

	// Env var catalog is dynamic data — not expressible as a static atom.
	// Injected at close so the develop handoff carries the authoritative key
	// list even if the provision attestation was lost to compaction. Develop
	// re-reads this from session state when writing zerops.yaml.
	if step == StepClose && len(b.DiscoveredEnvVars) > 0 {
		if composition.Len() > 0 {
			composition.separator()
		}
		composition.append("dynamic", "workflow.formatEnvVarsForGuide", formatEnvVarsForGuide(b.DiscoveredEnvVars))
	}

	// Recipe import YAML is dynamic data — it depends on the matched recipe.
	// Injected at discover (so the agent sees the shape ZCP will derive the
	// plan from — it confirms or renames, it does NOT author the plan) and at
	// provision (so the agent feeds it to zerops_import without scraping it out
	// of the atom body).
	//
	// At provision the YAML is REWRITTEN from the recipe shape + the overrides
	// reconciled at discover (RewriteRecipeImportYAMLFromShape) so a rename /
	// EXISTS-flip collision recovery flows end-to-end: ZCP rewrites the recipe
	// YAML, the agent copies the rewritten block into zerops_import, and the
	// services land with the intended hostnames. Discover shows the recipe
	// verbatim (the overrides aren't reconciled until the plan is submitted).
	if (step == StepDiscover || step == StepProvision) && b.Route == BootstrapRouteRecipe && b.RecipeMatch != nil && b.RecipeMatch.ImportYAML != "" {
		if composition.Len() > 0 {
			composition.separator()
		}
		match := b.RecipeMatch
		if step == StepProvision {
			// Rewrite the import YAML from the recipe shape + the overrides
			// reconciled at discover (hostname renames + managed EXISTS-drops).
			// Single owner: the derived plan and this YAML both come from
			// shape+overrides, so the import lands exactly the planned shape.
			var overrides RecipeShapeOverrides
			if b.RecipeOverrides != nil {
				overrides = *b.RecipeOverrides
			}
			if rewritten, err := RewriteRecipeImportYAMLFromShape(b.RecipeMatch.ImportYAML, overrides); err == nil {
				// Local mode (Theme 1): drop services declaring
				// zeropsSetup: dev. The agent's CWD replaces the SSH-in dev
				// runtime; provisioning a Zerops dev service is redundant.
				// buildFromGit on the remaining stage runtime is preserved —
				// Zerops API rejects pipelineConfig without the source URL.
				if env == EnvLocal {
					if localized, lerr := LocalizeRecipeImportYAML(rewritten); lerr == nil {
						rewritten = localized
					}
				}
				rewrittenMatch := *b.RecipeMatch
				rewrittenMatch.ImportYAML = rewritten
				match = &rewrittenMatch
			}
			// A rewrite failure on a valid corpus recipe is impossible
			// (BootstrapCompleteRecipePlan parsed the same YAML at discover);
			// the verbatim fallback still surfaces something actionable.
		}
		composition.append("dynamic", "workflow.formatRecipeImportYAMLForGuide", formatRecipeImportYAMLForGuide(match, step))
	}

	// Recipe close/ownership guidance: surface the recipe's GUI detail-page
	// link ready-made from RecipeMatch.GUISlug — the recipe's ORIGINAL
	// Strapi slug, which can differ from RecipeMatch.Slug (the corpus slug)
	// via `.sync.yaml`'s slug_remap. The agent copy-pastes this rather than
	// composing a URL from the corpus slug, which can be a dead link (RCO-7
	// pattern: data surfaced ready-made, never agent-composed).
	if step == StepClose && b.Route == BootstrapRouteRecipe && b.RecipeMatch != nil && b.RecipeMatch.GUISlug != "" {
		if composition.Len() > 0 {
			composition.separator()
		}
		composition.append("dynamic", "workflow.formatRecipeOwnershipLinkForGuide", formatRecipeOwnershipLinkForGuide(b.RecipeMatch))
	}
	composition.record()
	return composition.String()
}

// buildBootstrapHardStop returns the escalation message when bootstrap is
// retried. Infrastructure verification doesn't iterate — if discover or
// provision fails, the issue is in the plan or the API, not something that
// rerunning the step will fix. Surface to the user rather than looping.
func buildBootstrapHardStop(step, lastAttestation string) string {
	var sb strings.Builder
	sb.WriteString("STOP — bootstrap retry attempted.\n\n")
	sb.WriteString("Infrastructure verification does not iterate. Bootstrap owns provisioning and registration only; if the ")
	sb.WriteString(step)
	sb.WriteString(" step failed, something is wrong with the plan or the Zerops API — rerunning the same step will not fix it.\n\n")
	if lastAttestation != "" {
		sb.WriteString("Last attestation: ")
		sb.WriteString(lastAttestation)
		sb.WriteString("\n\n")
	}
	sb.WriteString("Report to the user:\n")
	sb.WriteString("1. The current error (from the CheckResult or recent API responses).\n")
	sb.WriteString("2. What you attempted in the failing step.\n")
	sb.WriteString("3. Ask whether to adjust the plan, debug the API failure, or escalate.\n\n")
	sb.WriteString("Do NOT rerun the step without user input.")
	return sb.String()
}

// synthesisEnvelope builds the minimal StateEnvelope that atom filtering
// needs during a bootstrap step. Phase is always bootstrap-active; route
// is taken from BootstrapState.Route when set (recipe) and otherwise
// inferred from the plan (adopt when every target pre-exists, classic
// otherwise). Each standard-mode runtime emits two snapshots (dev + stage)
// so stage-scoped atoms match.
//
// Per-hostname Status is populated from BootstrapState.DiscoveredStatuses
// (captured at the most recent provision check) so atoms gated on
// serviceStatus (e.g. develop-ready-to-deploy.md gated on READY_TO_DEPLOY)
// fire correctly during bootstrap-active phase. Map may be empty before the
// first provision check or in tests — snapshots then carry Status="" and
// status-gated atoms simply don't match, which is the safe default.
func (b *BootstrapState) synthesisEnvelope(step string, env Environment) StateEnvelope {
	services := make([]ServiceSnapshot, 0)
	if b.Plan != nil {
		for _, t := range b.Plan.Targets {
			services = append(services, planTargetSnapshots(t, b.DiscoveredStatuses, b.DiscoveredDeployHistory)...)
		}
	}
	route := b.Route
	if route == "" {
		route = BootstrapRouteClassic
		if b.Plan != nil && b.Plan.IsAllExisting() {
			route = BootstrapRouteAdopt
		}
	}
	summary := &BootstrapSessionSummary{Route: route, Step: step, RecipeMatch: b.RecipeMatch}
	return StateEnvelope{
		Phase:       PhaseBootstrapActive,
		Environment: env,
		Services:    services,
		Bootstrap:   summary,
	}
}

// planTargetSnapshots turns a plan target into one (dev/simple) or two
// (standard = dev + stage) service snapshots keyed by envelope Mode. The
// RuntimeClass assumes the target has ports (true for every dynamic or
// implicit-webserver runtime we bootstrap today); static plans keep the
// same classification because atoms filter on runtime presence, not shape.
//
// `statuses` carries per-hostname platform Status captured at the most recent
// provision check (BootstrapState.DiscoveredStatuses). Status is populated on
// each snapshot when the hostname is present in the map; absence yields
// Status="" which is the safe default (status-gated atoms simply don't match).
//
// `deployHistories` carries the per-hostname recovery-shape classification
// (BootstrapState.DiscoveredDeployHistory); see deployHistoryFor.
func planTargetSnapshots(t BootstrapTarget, statuses, deployHistories map[string]string) []ServiceSnapshot {
	mode := planModeToEnvelopeMode(t.Runtime.EffectiveMode())
	runtimeClass := classifyEnvelopeRuntime(t.Runtime.Type)
	devStatus := platform.ReadServiceStatus(statuses[t.Runtime.DevHostname])
	snaps := []ServiceSnapshot{{
		Hostname:      t.Runtime.DevHostname,
		TypeVersion:   t.Runtime.Type,
		RuntimeClass:  runtimeClass,
		Mode:          mode,
		Status:        devStatus,
		DeployHistory: deployHistoryFor(devStatus, deployHistories[t.Runtime.DevHostname]),
	}}
	if stages := t.Runtime.StageRefs(); mode == topology.ModeStandard && len(stages) > 0 {
		snaps[0].Stages = stages
		for _, ref := range stages {
			stage := ref.Hostname
			// Cross-type pair: the stage half may differ from the dev Type
			// (nodejs dev → static stage), so the stage snapshot carries the
			// stage's own type + class — not the dev runtimeClass computed above.
			stageType := t.Runtime.StageEffectiveType()
			stageStatus := platform.ReadServiceStatus(statuses[stage])
			snaps = append(snaps, ServiceSnapshot{
				Hostname:      stage,
				TypeVersion:   stageType,
				RuntimeClass:  classifyEnvelopeRuntime(stageType),
				Mode:          topology.ModeStage,
				Status:        stageStatus,
				DeployHistory: deployHistoryFor(stageStatus, deployHistories[stage]),
			})
		}
	}
	return snaps
}

// deployHistoryFor derives the deployHistory axis value for a bootstrap
// service snapshot. The axis is only meaningful for the two recovery
// statuses (READY_TO_DEPLOY, FAILED) that any recovery atom selects on
// (spec-workflows.md §8 R1/R3) — every other status is unconditionally
// "ok" so no recovery atom ever considers it. For a recovery status, the
// caller-supplied classification (from BootstrapState.DiscoveredDeployHistory,
// populated once the L4 caller runs ops.ComputeRecoveryState per hostname —
// not wired yet) is used verbatim; an empty classification (not yet
// computed) also defaults to "ok", mirroring effectiveDeployHistory in
// synthesize.go — the safe default for an override-gated atom.
// READY_TO_DEPLOY and FAILED are the two statuses deployHistoryFor treats as
// recovery-relevant (R1/R3).
func deployHistoryFor(status platform.ServiceStatus, discovered string) string {
	if !status.Is(platform.ServiceStatusReadyToDeploy, platform.ServiceStatusFailed) {
		return "ok"
	}
	if discovered == "" {
		return "ok"
	}
	return discovered
}

// planModeToEnvelopeMode translates the plan's mode into the envelope
// Mode enum. Standard's dev half gets ModeStandard; the stage half is emitted
// separately by planTargetSnapshots with ModeStage.
func planModeToEnvelopeMode(mode topology.Mode) topology.Mode {
	switch mode {
	case topology.PlanModeDev:
		return topology.ModeDev
	case topology.PlanModeSimple:
		return topology.ModeSimple
	case topology.PlanModeStandard, "":
		return topology.ModeStandard
	case topology.ModeStage, topology.PlanModeLocalStage, topology.PlanModeLocalOnly:
		// Local modes and the envelope-only ModeStage pass through
		// unchanged — the plan flow doesn't emit them (plan inputs only
		// carry standard/dev/simple), but an explicit case silences the
		// exhaustive linter and documents the boundary.
		return mode
	}
	return mode
}

// closeGuidance is the static guidance for the administrative close step
// when the plan is empty (managed-only bootstraps) — no atom corpus path
// covers that edge case, so we keep the short inline message.
const closeGuidance = `Bootstrap is complete. All managed services are provisioned and running.

Complete this step to finalize bootstrap:
→ zerops_workflow action="complete" step="close" attestation="Bootstrap finalized — managed services provisioned"

No runtime services to deploy. Start develop if you need to adopt a runtime, or stop here.`

// formatEnvVarsForGuide formats discovered env vars as a markdown catalog table
// for guide injection. Shape mirrors the attestation the provision step tells
// the agent to write (Phase 3 reshuffle): one row per service, raw keys in one
// column for attestation parity and cross-service reference forms in another
// column for direct copy-paste into run.envVariables.
func formatEnvVarsForGuide(envVars map[string][]string) string {
	hostnames := make([]string, 0, len(envVars))
	for h := range envVars {
		hostnames = append(hostnames, h)
	}
	sort.Strings(hostnames)

	var sb strings.Builder
	sb.WriteString("## Discovered Managed-Service Env Var Catalog\n\n")
	sb.WriteString("Recorded at provision via `zerops_discover includeEnvs=true`. **These are the authoritative names** — do not guess alternative spellings; unknown cross-service references resolve to literal strings at runtime and fail silently.\n\n")
	sb.WriteString("| Service | Keys | Cross-service reference shape |\n")
	sb.WriteString("|---|---|---|\n")
	for _, hostname := range hostnames {
		vars := envVars[hostname]
		keys := strings.Join(vars, ", ")
		refs := make([]string, len(vars))
		for i, v := range vars {
			refs[i] = "`${" + hostname + "_" + v + "}`"
		}
		fmt.Fprintf(&sb, "| `%s` | %s | %s |\n", hostname, keys, strings.Join(refs, " "))
	}
	sb.WriteString("\n**Usage**: reference these in `run.envVariables` of your app's zerops.yaml. They resolve at deploy time — they are NOT active as OS env vars on a dev container that was started with `startWithoutCode: true`.\n")
	return sb.String()
}

// formatRecipeImportYAMLForGuide renders the matched recipe's canonical
// import YAML as a fenced block with adjacent instructions.
//
// At discover the guide is derive-and-confirm: ZCP derives the plan from the
// recipe (the owner) and the agent authors nothing — it only adjusts what the
// recipe leaves open (collision rename, already-existing managed dep, or an
// explicit dev-only narrowing). The recipe's canonical YAML — `project:`
// block included — is shown verbatim for reference (RCO-5); nothing is
// submitted to zerops_import yet.
//
// At provision the fenced YAML is SERVICES-ONLY (RCO-6): any `project:` key
// is stripped before rendering, so the "services: section ONLY" instruction
// and the YAML beneath it always agree. `project.vault` (and the deprecated
// `project.envVariables`) are not dropped silently along with the rest of
// `project:` — they're extracted by
// splitRecipeProjectBlock and rendered as executable `zerops_env` pre-steps
// (key AND value) ahead of the import instruction, so a recipe-generated
// secret (e.g. Laravel's APP_KEY) is never lost.
func formatRecipeImportYAMLForGuide(match *RecipeMatch, step string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "## Recipe — %q\n\n", match.Slug)

	yamlToRender := match.ImportYAML

	if step == StepDiscover {
		// Derive-and-confirm: ZCP derives the plan from the recipe; the agent
		// authors nothing. It only adjusts what the recipe can't decide
		// (collision rename + already-existing managed dep + dev-only narrowing).
		// No bootstrapMode authoring — the mode is the recipe's, derived.
		sb.WriteString("ZCP derives the provisioning plan from this recipe — you do NOT author or mode-tag a plan. To accept the recipe as-is, complete the discover step with NO plan:\n\n")
		sb.WriteString("→ `zerops_workflow action=\"complete\" step=\"discover\"` (omit `plan`)\n\n")
		sb.WriteString("Submit a `plan` ONLY to adjust what the recipe leaves to you:\n")
		sb.WriteString("- rename a runtime hostname that collides with an existing service, or\n")
		sb.WriteString("- mark a managed dependency you already have as `resolution: \"EXISTS\"`.\n\n")
		sb.WriteString("Managed-service hostnames cannot be renamed (the app repo references them via `${hostname_*}`).\n\n")
		sb.WriteString("If the user EXPLICITLY asked for dev only (skip the paid staging service), narrow a standard recipe by adding `recipeNarrow=\"dev-only\"` to the same complete call — ZCP provisions the dev container + managed deps and skips the stage. Do NOT narrow by default.\n\nThe recipe's canonical import YAML, for reference:\n\n")
	} else {
		// RCO-6: strip project: entirely for display — a parse failure here is
		// impossible for YAML that already parsed upstream
		// (RewriteRecipeImportYAMLFromShape parsed the same document); the
		// verbatim fallback still surfaces something actionable rather than
		// an empty guide.
		if servicesOnly, envVars, err := splitRecipeProjectBlock(match.ImportYAML); err == nil {
			yamlToRender = servicesOnly

			sb.WriteString("Provision the recipe's services from the YAML below (already rewritten with any hostname/resolution choices from your plan):\n\n")
			if len(envVars) > 0 {
				sb.WriteString("1. **Project-level env vars.** Set these BEFORE `zerops_import` — extracted from the recipe's project vault as executable pre-steps so a generated secret (e.g. Laravel's `APP_KEY`) is never lost:\n\n")
				sb.WriteString("```\n")
				for _, ev := range envVars {
					fmt.Fprintf(&sb, "zerops_env action=\"set\" scope=\"project\" key=%q value=%q", ev.Key, ev.Value)
					if ev.Sensitive != nil {
						fmt.Fprintf(&sb, " sensitive=%t", *ev.Sensitive)
					}
					sb.WriteString("\n")
				}
				sb.WriteString("```\n\n")
				sb.WriteString("Values are passed literally — `zerops_env action=\"set\"` auto-expands `<@...>` generator expressions server-side. Need the actual generated value up front (e.g. a recipe gotcha depends on it)? Expand it via `zerops_preprocess` first.\n\n")
				sb.WriteString("2. Call `zerops_import` with the YAML below — services-only.\n")
				sb.WriteString("3. Poll `zerops_discover` until every service reports `ACTIVE`. Recipes build from `buildFromGit`, so first provision can take 2–5 minutes while Zerops clones and builds.\n\n")
			} else {
				sb.WriteString("1. Call `zerops_import` with the YAML below — services-only.\n")
				sb.WriteString("2. Poll `zerops_discover` until every service reports `ACTIVE`. Recipes build from `buildFromGit`, so first provision can take 2–5 minutes while Zerops clones and builds.\n\n")
			}
		} else {
			sb.WriteString("Provision the recipe's services from the YAML below (already rewritten with any hostname/resolution choices from your plan):\n\n")
			sb.WriteString("1. If the YAML has a `project:` block with a `vault` (or `envVariables`), set those at the project level FIRST: `zerops_env action=\"set\" scope=\"project\" ...`.\n")
			sb.WriteString("2. Call `zerops_import` with the `services:` section ONLY — the import tool rejects YAML that includes any other `project.*` key.\n")
			sb.WriteString("3. Poll `zerops_discover` until every service reports `ACTIVE`. Recipes build from `buildFromGit`, so first provision can take 2–5 minutes while Zerops clones and builds.\n\n")
		}
	}

	sb.WriteString("```yaml\n")
	sb.WriteString(yamlToRender)
	if !strings.HasSuffix(yamlToRender, "\n") {
		sb.WriteString("\n")
	}
	sb.WriteString("```\n")
	return sb.String()
}

// zeropsRecipeGUIBaseURL is the Zerops GUI's recipe detail-page route base.
// The single named location for this string — every recipe GUI link in the
// codebase must build off this const, never a second hardcoded literal.
const zeropsRecipeGUIBaseURL = "https://app.zerops.io/recipes/"

// formatRecipeOwnershipLinkForGuide renders the matched recipe's GUI
// detail-page URL as close-step guidance. Built from match.GUISlug — the
// recipe's ORIGINAL Strapi slug — never match.Slug (the corpus slug), since
// `.sync.yaml`'s slug_remap can make the two differ (e.g. corpus
// "nodejs-hello-world" vs Strapi "node-js-hello-world"); composing the URL
// from the corpus slug produces a dead link. The caller (the onboarding
// playbook) copy-pastes this URL rather than hand-composing one.
func formatRecipeOwnershipLinkForGuide(match *RecipeMatch) string {
	var sb strings.Builder
	sb.WriteString("## Recipe GUI page\n\n")
	sb.WriteString("Human-readable guide for this recipe — link this URL verbatim, never compose it from the corpus slug:\n\n")
	sb.WriteString(zeropsRecipeGUIBaseURL)
	sb.WriteString(match.GUISlug)
	sb.WriteString("\n")
	return sb.String()
}

// recipeEnvVar is one project value extracted from a recipe's import YAML by
// splitRecipeProjectBlock. Sensitive is the item's own flag; nil when it
// carries none.
type recipeEnvVar struct {
	Key       string
	Value     string
	Sensitive *bool
}

// splitRecipeProjectBlock separates a recipe import YAML's project-level
// section from the services-only YAML that the provision guide hands to
// zerops_import (RCO-6). The project's vault — and the deprecated
// envVariables — are pulled out and returned as key/value pairs, each
// vault item in either form with its own flag, in source order, for
// rendering as executable zerops_env pre-steps; the `project:` key itself
// is removed entirely from the returned YAML so the fenced
// block never disagrees with the "services-only" instruction next to it.
// Returns the input unchanged (with a nil envVars) when it carries no
// `project:` key.
func splitRecipeProjectBlock(recipeYAML string) (servicesOnlyYAML string, envVars []recipeEnvVar, err error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(recipeYAML), &doc); err != nil {
		return "", nil, fmt.Errorf("recipe YAML parse: %w", err)
	}
	root := documentRoot(&doc)
	if root == nil {
		return "", nil, errors.New("recipe YAML parse: empty document")
	}
	projectNode := mappingValue(root, "project")
	if projectNode == nil {
		return recipeYAML, nil, nil
	}
	for _, block := range []string{"vault", "envVariables"} {
		envNode := mappingValue(projectNode, block)
		if envNode == nil || envNode.Kind != yaml.MappingNode {
			continue
		}
		for i := 0; i+1 < len(envNode.Content); i += 2 {
			envVars = append(envVars, recipeVaultItem(envNode.Content[i].Value, envNode.Content[i+1]))
		}
	}
	removeMappingKey(root, "project")

	out, err := yaml.Marshal(&doc)
	if err != nil {
		return "", nil, fmt.Errorf("services-only YAML marshal: %w", err)
	}
	return string(out), envVars, nil
}

// recipeVaultItem reads one item of a project block: `KEY: value`, or
// `KEY: {value: …, sensitive: …}`.
func recipeVaultItem(key string, node *yaml.Node) recipeEnvVar {
	item := recipeEnvVar{Key: key, Value: node.Value}
	if node.Kind != yaml.MappingNode {
		return item
	}
	item.Value = ""
	if value := mappingValue(node, "value"); value != nil {
		item.Value = value.Value
	}
	if flag := mappingValue(node, "sensitive"); flag != nil {
		var sensitive bool
		if flag.Decode(&sensitive) == nil {
			item.Sensitive = &sensitive
		}
	}
	return item
}

// removeMappingKey deletes a key (and its value) from a yaml.Node mapping.
// No-op when the key is absent or mapNode is not a mapping.
func removeMappingKey(mapNode *yaml.Node, key string) {
	if mapNode == nil || mapNode.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(mapNode.Content); i += 2 {
		if mapNode.Content[i].Value == key {
			mapNode.Content = append(mapNode.Content[:i], mapNode.Content[i+2:]...)
			return
		}
	}
}

// FormatRuntimeURLsForGuide renders the structured runtime-URL collection
// (RCO-7) as Markdown guidance for the close step / status-during-close
// response. It is the SINGLE owner of this wording — the tools layer (L4)
// resolves the collection via ops.ResolveSubdomainURL (workflow must not
// import ops) and calls this pure function with the already-resolved
// result; it never hand-composes URL guidance itself.
//
// Standalone guidance calls out the handoff URL; a Mate names the stage and
// uses the stand-up's draft guidance instead. Resolution is best-effort: a
// hostname that couldn't be resolved is absent rather than fabricated.
func FormatRuntimeURLsForGuide(urls []RuntimeURL, mateEnabled bool, draftGuidance string) string {
	var sb strings.Builder
	sb.WriteString("## Runtime URLs\n\n")

	if mateEnabled {
		sb.WriteString(draftGuidance + "\n\n")
	}
	if len(urls) == 0 {
		sb.WriteString("No runtime URL could be resolved yet — subdomain access may still be propagating. Re-check via `zerops_workflow action=\"status\"` or `zerops_discover`.\n")
		return sb.String()
	}

	if !mateEnabled {
		for _, u := range urls {
			if u.Handoff {
				fmt.Fprintf(&sb, "**Hand this URL back to the user as their preview** — a copy with test data, never \"online\", \"live\" or \"stage\", nothing to install or share (stage half — the dev container is idle by design, do not hand that one back): %s\n\n", u.URL)
				break
			}
		}
	}

	sb.WriteString("| Hostname | Role | URL |\n")
	sb.WriteString("|---|---|---|\n")
	for _, u := range urls {
		role := u.Role
		if mateEnabled && u.Role == RuntimeURLRoleStage {
			role = "stage: main's preview, runs main"
		} else if !mateEnabled && u.Handoff {
			role += " (handoff)"
		}
		fmt.Fprintf(&sb, "| `%s` | %s | %s |\n", u.Hostname, role, u.URL)
	}
	sb.WriteString("\nA hostname not listed above could not be resolved yet — this never blocks close; re-check via `zerops_discover` if needed.\n")
	return sb.String()
}

const bootstrapCompleteMsg = "Bootstrap complete."

// BuildTransitionMessage creates a summary message when bootstrap completes.
// Includes service list, transition hint, and router offerings.
func BuildTransitionMessage(state *WorkflowState) string {
	if state == nil || state.Bootstrap == nil || state.Bootstrap.Plan == nil {
		return bootstrapCompleteMsg
	}

	// A Mate's pooled plan records its parts as existing targets, but its
	// discover built them from the repository: never an adoption.
	if state.Bootstrap.Plan.Repository != "" {
		return buildPooledTransitionMessage(state.Bootstrap.Plan)
	}

	// Adoption: all targets are existing services — no code was generated or deployed.
	if state.Bootstrap.Plan.IsAllExisting() {
		return buildAdoptionTransitionMessage(state)
	}

	// Managed-only: no runtime targets, just managed services.
	if len(state.Bootstrap.Plan.Targets) == 0 {
		return bootstrapCompleteMsg + "\n\nManaged services provisioned. No runtime services to deploy." +
			"\n\nAvailable operations:\n" +
			"- Scale: `zerops_scale serviceHostname=\"...\"`\n" +
			"- Env vars: `zerops_env action=\"set|delete\"` (reload after: `zerops_manage action=\"reload\"`)\n" +
			"- Investigate: `zerops_workflow action=\"start\" workflow=\"develop\"`"
	}

	var sb strings.Builder
	sb.WriteString(bootstrapCompleteMsg + "\n\n## Services\n\n")
	writeServiceList(&sb, state.Bootstrap.Plan)

	// A recipe whose import YAML declares buildFromGit is cloned, BUILT, and
	// DEPLOYED from the recipe repo AT IMPORT — its runtimes reach ACTIVE and
	// serve the curated code immediately. The classic "nothing deployed, go
	// scaffold" narrative below is false for them, and the agent faithfully
	// relayed it: declared the task done at bootstrap-close without surfacing
	// the live subdomain URLs or running verify (Wave-5 finding). The
	// buildFromGit-vs-startWithoutCode distinction is already in the recipe
	// import YAML the handler holds (line ~72 branches on the same source for
	// the discover guide) — derive the close tell from it too.
	if state.Bootstrap.Route == BootstrapRouteRecipe && state.Bootstrap.RecipeMatch != nil &&
		planHasBuildFromGit(state.Bootstrap.Plan) {
		sb.WriteString("\nThe recipe's app was cloned, built, and DEPLOYED from git at import — its runtimes reach ACTIVE and serve the curated code immediately (this is buildFromGit, NOT the startWithoutCode empty-container path; it is NOT awaiting a first deploy). Before declaring done: run `zerops_discover` to read each runtime's live subdomain URL, then `zerops_verify serviceHostname=\"<host>\"` to confirm it serves. (Local mode: the dev runtime lives in your working directory instead — develop owns it.)\n\n")
		sb.WriteString("Next: `zerops_workflow action=\"start\" workflow=\"develop\"` to iterate on the already-running app. Platform invariants surface via the develop-active atoms on the first call.\n")
		return sb.String()
	}

	sb.WriteString("\nInfrastructure is provisioned — runtimes are mounted and managed dependencies are running. No application code has been written yet, and nothing has been deployed. Dev-mode runtimes are idle (startWithoutCode); stage runtimes wait at READY_TO_DEPLOY for the first cross-deploy.\n\n")
	sb.WriteString("Next: `zerops_workflow action=\"start\" workflow=\"develop\"` — develop owns scaffolding, code, first deploy, and verify. Platform invariants (deploy-replaces-container, SSHFS mount path, sudo, build/run split) surface via the develop-active atoms on the first call.\n")

	return sb.String()
}

// planHasBuildFromGit reports whether any derived plan target is a
// buildFromGit recipe runtime. Replaces a brittle
// strings.Contains(ImportYAML, "buildFromGit") substring probe (B4): the
// derived plan carries the parsed-shape BuildFromGit per target, so the close
// tell derives from the same owner as the deployed-state stamp instead of a
// raw-YAML text match (which a comment could spoof).
func planHasBuildFromGit(plan *ServicePlan) bool {
	if plan == nil {
		return false
	}
	for _, t := range plan.Targets {
		if t.Runtime.BuildFromGit != "" {
			return true
		}
	}
	return false
}

// PooledMainURLGuidance is a Mate's runtime-URL guidance once a pooled plan's
// parts were built from main: there is no Draft to open.
const PooledMainURLGuidance = "There is no Draft to open: each stage below is its part's main's preview and runs main, the repository's merged code. Tell the person they can look at it there."

// buildPooledTransitionMessage is the closing summary of a Mate's pooled
// plan (docs/spec-mate.md §2.8b B-9): its discover built each part from the
// repository, so the summary says what runs where — from main, or from the
// head of the Draft the parts ride on while main lacks their setups.
func buildPooledTransitionMessage(plan *ServicePlan) string {
	var sb strings.Builder
	pools := make([]string, 0, len(plan.Targets))
	for _, t := range plan.Targets {
		pools = append(pools, fmt.Sprintf("%q", t.Runtime.DevHostname))
	}
	if plan.Draft == "" {
		fmt.Fprintf(&sb, "%s The plan's parts were built from repository %q at the head of its main, the merged code: nothing was adopted as it stood and nothing waits for a first deploy.\n\n## What runs where\n\n", bootstrapCompleteMsg, plan.Repository)
		for _, t := range plan.Targets {
			fmt.Fprintf(&sb, "- **%s**: the part's dev pool (%s toolchain), built from main; a lease takes one of its containers for a branch.\n", t.Runtime.DevHostname, t.Runtime.Type)
			for _, stage := range t.Runtime.StageHostnames() {
				fmt.Fprintf(&sb, "  - **%s** (%s): the part's main's preview, running main.\n", stage, t.Runtime.StageEffectiveType())
			}
			writeDependencies(&sb, t.Dependencies)
		}
		sb.WriteString("\nEach row of the discover answer's `parts` names the commit it was built at; a stage that row marks not built has its cause there.\n")
		sb.WriteString("\nThere is no Draft: the parts run main as it is, and nothing waits for the person to open. A release takes main to production. Tell the person in plain words what runs: each stage shows what main holds at the address below; a main holding only the setups this birth committed holds none of their code yet, which comes in through a lease's branch.\n")
		fmt.Fprintf(&sb, "\nNext: to change a part, take a lease of its pool on a branch of its own: `zerops_lease action=\"acquire\" pools=[%s] branch=\"<your branch>\"`. That branch's Draft is what the person opens in Mate.\n", strings.Join(pools, ", "))
		return sb.String()
	}
	fmt.Fprintf(&sb, "%s The plan's parts were built from repository %q at the head of the Draft's branch %q, which carries their setups while main lacks them: nothing was adopted as it stood.\n\n## What runs where\n\n", bootstrapCompleteMsg, plan.Repository, plan.Draft)
	for _, t := range plan.Targets {
		fmt.Fprintf(&sb, "- **%s**: the part's dev pool (%s toolchain), built from the Draft's branch; a lease takes one of its containers for a branch.\n", t.Runtime.DevHostname, t.Runtime.Type)
		for _, stage := range t.Runtime.StageHostnames() {
			fmt.Fprintf(&sb, "  - **%s** (%s): the part's main's preview, imported once the Draft merges.\n", stage, t.Runtime.StageEffectiveType())
		}
		writeDependencies(&sb, t.Dependencies)
	}
	sb.WriteString("\nThe person opens the Draft in Mate once it is ready; its merge brings the part into main and its stage.\n")
	fmt.Fprintf(&sb, "\nNext: work on the Draft's branch through a lease of its pool: `zerops_lease action=\"acquire\" pools=[%s] branch=%q`.\n", strings.Join(pools, ", "), plan.Draft)
	return sb.String()
}

func writeDependencies(sb *strings.Builder, deps []Dependency) {
	for _, d := range deps {
		fmt.Fprintf(sb, "  - %s (%s)\n", d.Hostname, d.Type)
	}
}

// buildAdoptionTransitionMessage creates a summary for pure-adoption bootstraps.
// Existing services keep their code and configuration — no hello-world was deployed.
func buildAdoptionTransitionMessage(state *WorkflowState) string {
	var sb strings.Builder
	sb.WriteString(bootstrapCompleteMsg + " Services adopted as they are — code and configuration untouched, a dev service set to one container, nothing deployed.\n\n## Services\n\n")
	writeServiceList(&sb, state.Bootstrap.Plan)
	sb.WriteString("\nBefore moving on, check each service's `repo` block in this response's envelope (`services[].repo` — the same block `zerops_workflow action=\"status\"` carries): `provenance: initialized` means that tree came back uncommitted, and it still needs a `.gitignore` and a baseline commit over SSH.\n")
	sb.WriteString("\nA service the envelope shows with deployed=false holds no deployed code — it was imported without any, even if source already sits in its working directory — so nothing is built or running there until its first deploy.\n")
	sb.WriteString("\nNext: `zerops_workflow action=\"start\" workflow=\"develop\"` — develop takes each service from where it is: the first deploy for one with deployed=false, the iterate-edit-deploy loop for the rest. Platform invariants surface via the develop-active atoms on the first call.\n")

	return sb.String()
}

func writeServiceList(sb *strings.Builder, plan *ServicePlan) {
	for _, t := range plan.Targets {
		mode := t.Runtime.EffectiveMode()
		fmt.Fprintf(sb, "- **%s** (%s, %s mode)\n", t.Runtime.DevHostname, t.Runtime.Type, mode)
		if mode == topology.PlanModeStandard {
			// Render the stage type when it differs (cross-type pair, e.g.
			// nodejs dev → static stage) so the summary doesn't imply the dev
			// type for a stage that is actually something else.
			for _, stage := range t.Runtime.StageHostnames() {
				if t.Runtime.StageType != "" {
					fmt.Fprintf(sb, "  Stage: **%s** (%s)\n", stage, t.Runtime.StageType)
				} else {
					fmt.Fprintf(sb, "  Stage: **%s**\n", stage)
				}
			}
		}
		writeDependencies(sb, t.Dependencies)
	}
}
