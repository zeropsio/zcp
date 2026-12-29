package tools

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/ops/inventory"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// existingProdTokenClientFactory constructs the platform.Client used by
// the existing-project launch path. Token is the user-supplied
// project-scoped Zerops token (WorkflowInput.ExistingProdToken).
//
// Production default: wraps platform.NewZeropsClient. Tests inject a
// mock via setExistingProdTokenClientFactory (defer cleanup).
//
// P-LP-1 invariant: the token is held inside the SDK's authenticated
// transport, never copied to a separately-addressable field on the
// returned client.
//
//nolint:gochecknoglobals // test-injection point for the existing-project surface
var existingProdTokenClientFactory = func(token, apiHost string) (platform.Client, error) {
	c, err := platform.NewZeropsClient(token, apiHost)
	if err != nil {
		return nil, err
	}
	return c, nil
}

// setExistingProdTokenClientFactory swaps the factory for tests.
// Restore with the returned cleanup func via defer.
func setExistingProdTokenClientFactory(f func(token, apiHost string) (platform.Client, error)) func() {
	prev := existingProdTokenClientFactory
	existingProdTokenClientFactory = f
	return func() { existingProdTokenClientFactory = prev }
}

// validateExistingProdTokenScope confirms that a project-scoped token
// authenticates AND resolves to exactly one project AND that project's
// ID matches the user-supplied expectedProjectID — searching every org the
// token belongs to, and binding the client to the org that owns the match.
// Returns that org on success; returns a structured PlatformError on every failure mode:
//
//   - GetUserInfo failure → wraps with ErrAuthRequired equivalent
//   - ListProjects returns 0 → ErrTokenNoProject
//   - ListProjects returns >1 → ErrTokenMultiProject
//   - ListProjects returns 1, mismatched ID → ErrTokenScopeMismatch
//
// Caller wraps the response via convertError so the LLM sees a
// recovery-friendly status.
func validateExistingProdTokenScope(ctx context.Context, c platform.Client, expectedProjectID string) (string, error) {
	info, err := c.GetUserInfo(ctx)
	if err != nil {
		return "", fmt.Errorf("existing-project token: validate user info: %w", err)
	}
	if info == nil || len(info.Memberships) == 0 {
		return "", platform.NewPlatformError(
			platform.ErrAuthRequired,
			"Existing-project token did not resolve to a Zerops client; cannot continue",
			"Regenerate the project-scoped token on the target project's dashboard.",
		)
	}
	projects, err := platform.ListProjectsInEveryOrg(ctx, c, info.Memberships)
	if err != nil {
		return "", fmt.Errorf("existing-project token: list projects: %w", err)
	}
	switch len(projects) {
	case 0:
		return "", platform.NewPlatformError(
			platform.ErrTokenNoProject,
			"Existing-project token has no project access; cannot import into target",
			"Regenerate a project-scoped token on the target project's dashboard (Settings → Access Tokens Management).",
		)
	case 1:
		if projects[0].ID != expectedProjectID {
			return "", platform.NewPlatformError(
				platform.ErrTokenScopeMismatch,
				fmt.Sprintf("Existing-project token scoped to project %q but workflow expects %q",
					projects[0].ID, expectedProjectID),
				"Regenerate the project-scoped token on the EXPECTED target project's dashboard (Settings → Access Tokens Management). The current token's project does not match existingProjectId.",
			)
		}
		c.BindOrg(projects[0].ClientID)
		return projects[0].ClientID, nil
	default:
		return "", platform.NewPlatformError(
			platform.ErrTokenMultiProject,
			fmt.Sprintf("Existing-project token resolves to %d projects; ZCP requires single-project scope", len(projects)),
			"Regenerate the project-scoped token on the target project's dashboard (Settings → Access Tokens Management). Account-wide tokens are not accepted for the existing-project import path.",
		)
	}
}

// executeExistingProjectMutation runs the launch-production existing-
// project mutation path per plan §6.6:
//
//  1. Construct project-scoped client from ExistingProdToken.
//  2. Validate token scope (single project + matches ExistingProjectID).
//  3. P-LP-3 source snapshot compare (re-uses the same gate as the
//     new-project path; baseline persisted at ready-to-launch).
//  4. Hostname conflict preflight against target's current services.
//  5. CreateProjectEnv per classified USER-scope env.
//  6. ImportServices with services-only yaml (VariantLaunchExisting).
//  7. Audit log entry; emit launched response.
//
// On any structured failure between step 1 and step 4, no mutation
// occurs (read-only checks). Mutation begins at step 5 — partial-
// success states (some envs created, some failed; envs created but
// ImportServices failed) surface via the audit log + last-error
// fields. Resume idempotency is deferred to Phase 4b state promotion.
//
//nolint:maintidx // state-machine size + P4 merge-resolution logic; conflict-prompt + replace ack + skip recompose live in launch_existing_conflict.go helpers so this function stays linear despite the cyclomatic count
func executeExistingProjectMutation(
	ctx context.Context,
	sourceProjectID string,
	sourceClient platform.Client,
	sshDeployer ops.SSHDeployer,
	rt runtime.Info,
	input WorkflowInput,
	sourceEnvs []platform.ProjectEnvVar,
	classifications map[string]topology.SecretClassification,
	existing *launchState,
	corpus []workflow.KnowledgeAtom,
	stateDir string,
	launchID string,
	apiHost string,
) *mcp.CallToolResult {
	// 1. Construct project-scoped client from the user-supplied token.
	target, err := existingProdTokenClientFactory(input.ExistingProdToken, apiHost)
	if err != nil {
		return launchFailedAuthResponse(corpus, err)
	}

	// 2. Token scope validation. Errors return structured codes that
	// the convertError boundary surfaces with recovery hints.
	targetOrg, scopeErr := validateExistingProdTokenScope(ctx, target, input.ExistingProjectID)
	if scopeErr != nil {
		_ = appendAuditLog(stateDir, launchAuditEntry{
			LaunchID:          launchID,
			Action:            "publish-rejected",
			SourceProjectID:   sourceProjectID,
			TargetProjectName: input.ProductionProjectName,
			Result:            "failure",
			ErrorMessage:      "existing-project token scope validation: " + scopeErr.Error(),
		})
		return convertError(scopeErr, WithRecoveryStatus())
	}

	// 3. Read + validate source state, compute the bundle (carries
	// SourceSnapshot for P-LP-3 compare). Source reads use the
	// source-project client (sourceClient), not the target client. This
	// is the existing-project mutation path's hard-read — failures land
	// in launch-audit-log.json (writeAudit=true).
	source, _, blocker := readAndValidateSourceState(ctx, sourceClient, sshDeployer, rt, corpus, input, sourceProjectID, stateDir, launchID, true)
	if blocker != nil {
		return blocker
	}

	resolved := launchAgainRuntimes(stateDir, input, existing)

	// Publish-side source-control gate (P-LP-10 hard re-check) — shared
	// helper with executeLaunchMutation.
	gateResult := runPublishSideSourceControlGate(
		ctx, sourceClient, sshDeployer, rt, input,
		sourceProjectID, stateDir, launchID, resolved,
	)
	if gateResult.Response != nil {
		return gateResult.Response
	}

	bundleInputs, composeWarnings, composeErr := composeLaunchBundleInputs(
		ctx, sourceClient, sshDeployer, rt,
		sourceProjectID, input.ProductionProjectName,
		resolved, gateResult.Checks,
		bundleProjectEnvsFromSource(sourceEnvs),
		input.KeepNonHA,
		managedDepsExclusions(input.ManagedDeps),
		input.RuntimeScaling,
		bundle.VariantLaunchExisting,
	)
	if composeErr != nil {
		_ = appendAuditLog(stateDir, launchAuditEntry{
			LaunchID:          launchID,
			Action:            "publish-rejected",
			SourceProjectID:   sourceProjectID,
			TargetProjectName: input.ProductionProjectName,
			Result:            "failure",
			ErrorMessage:      "compose bundle inputs: " + composeErr.Error(),
		})
		return launchFailedResponse(corpus, topology.BlockerCategoryOther,
			"compose-inputs-failed",
			"Launch bundle input composition failed: "+composeErr.Error())
	}

	// 4a. The target's current services, read once: the conflict preflight
	// below matches them against the bundle, and the composer counts what
	// production already runs as carried, so a launched runtime reading one
	// is not refused (P-LP-19). Routed through ops.ListProjectServicesDirect to
	// satisfy the architecture invariant (CLAUDE.md "tools/eval reach
	// platform via ops" — single cache/retry/instrumentation site).
	existingServices, err := ops.ListProjectServicesDirect(ctx, target, input.ExistingProjectID)
	if err != nil {
		return convertError(fmt.Errorf("existing-project preflight: list services: %w", err), WithRecoveryStatus())
	}
	for _, svc := range existingServices {
		bundleInputs.TargetHostnames = append(bundleInputs.TargetHostnames, svc.Name)
	}

	launchBundle, err := ops.BuildLaunchBundle(bundleInputs, classifications)
	if launchBundle != nil {
		launchBundle.Warnings = append(launchBundle.Warnings, composeWarnings...)
	}
	if err != nil {
		_ = appendAuditLog(stateDir, launchAuditEntry{
			LaunchID:          launchID,
			Action:            "publish-rejected",
			SourceProjectID:   sourceProjectID,
			TargetProjectName: input.ProductionProjectName,
			Result:            "failure",
			ErrorMessage:      "bundle compose: " + err.Error(),
		})
		// Graceful refusal — bundle-compose error is packaged into the
		// MCP tool response so the structured payload reaches the client.
		// Mirrors the new-project path's executeLaunchMutation pattern.
		blocker := bundleComposeBlocker(err)
		return launchFailedResponse(corpus, blocker.Category, blocker.ID, blocker.Message)
	}
	// Compare the full source before a skip removes a service from the import.
	if drift := launchSourceDriftResponse(corpus, existing, launchBundle); drift != nil {
		return drift
	}
	if len(launchBundle.Errors) > 0 {
		_ = appendAuditLog(stateDir, launchAuditEntry{
			LaunchID:          launchID,
			Action:            "publish-rejected",
			SourceProjectID:   sourceProjectID,
			TargetProjectName: input.ProductionProjectName,
			Result:            "failure",
			ErrorMessage:      "schema validation failed",
		})
		return launchFailedResponse(corpus, topology.BlockerCategorySchema,
			"schema-validation-failed",
			fmt.Sprintf("Import yaml schema validation failed: %v", launchBundle.Errors))
	}

	// 4. Hostname conflict preflight against the target's current services
	// (read at 4a).
	// A service of the given project is never replaced: a conflict the caller
	// has not answered with skip surfaces the conflict-prompt, and a skipped
	// one drops the matching runtime / managed dep from the composed bundle.
	promotedHosts := make([]string, 0, len(bundleInputs.Runtimes))
	for _, r := range bundleInputs.Runtimes {
		promotedHosts = append(promotedHosts, r.ProdHostname)
	}
	detectedConflicts := detectExistingProjectConflicts(promotedHosts,
		slices.Concat(launchBundle.ManagedHostnames, launchBundle.Boxes), existingServices)
	skippedConflicts, unresolvedConflicts := resolveExistingProjectStrategies(detectedConflicts, input.MergeStrategy)
	if len(unresolvedConflicts) > 0 {
		// No audit on the read-side conflict-prompt; the agent
		// will re-call with strategies populated and the publish
		// audit fires on the actual mutation.
		return existingProjectConflictPromptResponse(corpus, input, unresolvedConflicts)
	}
	reviewed := launchBundle.Baseline()
	if len(skippedConflicts) > 0 {
		launched := func(i int) bool {
			return !slices.ContainsFunc(skippedConflicts, func(c existingProjectConflict) bool { return c.Hostname == resolved[i].ProdHostname })
		}
		resolved, gateResult.Checks = keepAt(resolved, launched), keepAt(gateResult.Checks, launched)
		bundleInputs = dropSkippedFromBundle(bundleInputs, skippedConflicts)
		launchBundle, err = ops.BuildLaunchBundle(bundleInputs, classifications)
		if err != nil {
			return launchFailedResponse(corpus, topology.BlockerCategoryOther,
				"bundle-recompose-after-merge-failed",
				"Re-composing bundle after merge-resolution failed: "+err.Error())
		}
	}

	// Stage the prod token as the single working copy BEFORE the first
	// mutation (single-token lifecycle T1, new-project parity): the
	// existing-project window has the same recovery needs — prod-ops,
	// reset and confirm-production read the staged secret instead of
	// re-asking for the value. Abort on failure: nothing mutated yet.
	runtimeHost := launchRuntimeHost(firstResolvedRuntime(resolved))
	stageHost := launchTokenHost(firstResolvedRuntime(resolved), rt)
	releaseToken, busy := takeStagedToken(stateDir, sourceProjectID, stageHost)
	if busy != nil {
		return busy
	}
	defer releaseToken()
	releaseEarlier, refusal := clearEarlierToken(ctx, sourceClient, stateDir, corpus, existing, stageHost)
	if refusal != nil {
		return refusal
	}
	defer releaseEarlier()
	// The record comes before the token and names where it goes, so a reset
	// finds the token whatever becomes of this call. The production project is
	// recorded only once the token is staged: until then nothing is there to
	// resume, and the next call launches again.
	//
	// M6 parity: the state records the SAME service the token was staged on
	// (stageHost = launchTokenHost(firstResolvedRuntime)) — NOT the raw
	// input.TargetService — so launchKeyFromStage reads the staged secret
	// from the right service: the runtime the launch promotes, or, for a
	// part keyed by its dev pool, zcp's own service (TokenStagedOn) while
	// TargetServiceHostname names its stage (new-project does the same).
	// Recording the resolved value is robust by construction.
	// SourceRepoURL likewise uses the gate-validated
	// remote for forensic parity.
	existingRepoURL := source.RepoURL
	if len(gateResult.Checks) > 0 && gateResult.Checks[0] != nil {
		existingRepoURL = gateResult.Checks[0].MetaRemoteURL
	}
	state := &launchState{
		LaunchID:              launchID,
		SourceProjectID:       sourceProjectID,
		SourceRepoURL:         existingRepoURL,
		TargetProjectName:     input.ProductionProjectName,
		TargetClientID:        targetOrg,
		TargetServiceHostname: runtimeHost,
		TokenStagedOn:         tokenStagedOnField(runtimeHost, stageHost),
		SourceSnapshot:        reviewed,
		Classifications:       classifications,
		Status:                topology.LaunchStatusLaunching,
	}
	if writeErr := writeLaunchState(stateDir, state); writeErr != nil {
		return unrecordedLaunch(corpus, stateDir, state, "staging its token", "Nothing was changed", writeErr)
	}
	releaseEarlier()
	if stageErr := stageLaunchToken(ctx, sourceClient, sourceProjectID, stageHost, launchID, input.ExistingProdToken); stageErr != nil {
		_ = appendAuditLog(stateDir, launchAuditEntry{
			LaunchID:          launchID,
			Action:            "publish-rejected",
			SourceProjectID:   sourceProjectID,
			TargetProjectName: input.ProductionProjectName,
			Result:            "failure",
			ErrorMessage:      "stage launch token: " + stageErr.Error(),
		})
		state.Status = topology.LaunchStatusFailed
		state.LastError = "staging the launch token for project " + input.ExistingProjectID + " was not confirmed"
		_ = writeLaunchState(stateDir, state)
		return launchFailedResponse(corpus, topology.BlockerCategoryOther,
			"launch-token-stage-failed",
			launchTokenStageFailedMessage(stageErr, stageHost, launchID, ""))
	}

	state.takeProject(input.ExistingProjectID)
	if writeErr := writeLaunchState(stateDir, state); writeErr != nil {
		launchBundle.Warnings = append(launchBundle.Warnings,
			fmt.Sprintf("write launch state: %v (proceeding; resume after restart may not work)", writeErr))
	}
	releaseToken()

	// 5. Per-env mutation — apply classifications to composer envs and
	// drive CreateProjectEnv per emission. Extracted to keep this
	// function under the maintainability-index ceiling.
	emitWarnings, createdEnvs, stopped, envErr := mutateProjectEnvs(
		ctx, target, stateDir, launchID, sourceProjectID, input, bundleInputs.ProjectEnvs, classifications,
	)
	if envErr != nil {
		return endLaunchWithNothingImported(ctx, corpus, sourceClient, target, stateDir, state, createdEnvs, stopped, envErr)
	}
	launchBundle.Warnings = append(launchBundle.Warnings, emitWarnings...)

	// 6. Services-only import. VariantLaunchExisting omits the project
	// block; the API rejects yaml with project: blocks on this endpoint.
	importResult, err := target.ImportServices(ctx, input.ExistingProjectID, launchBundle.ImportYAML)
	if err != nil {
		uncertain := !createRefused(err)
		_ = appendAuditLog(stateDir, launchAuditEntry{
			LaunchID:          launchID,
			Action:            "import-services-failed",
			SourceProjectID:   sourceProjectID,
			TargetProjectName: input.ProductionProjectName,
			Result:            boolStr(uncertain, launchAuditUnknown, "failure"),
			ErrorMessage:      fmt.Sprintf("ImportServices: %v", err),
		})
		if uncertain {
			return convertError(platform.NewPlatformError(platform.ErrZeropsWriteUncertain,
				fmt.Sprintf("The import of this launch's services into project %s is not confirmed: %v", input.ExistingProjectID, err),
				state.importUnanswered()),
				WithRecovery(&RecoveryHint{Tool: "zerops_workflow", Action: "reset", Args: map[string]string{
					"workflow": workflowLaunchProduction, "productionProjectName": input.ProductionProjectName,
				}}))
		}
		return endLaunchWithNothingImported(ctx, corpus, sourceClient, target, stateDir, state, createdEnvs,
			"Zerops refused to import this launch's services into project "+input.ExistingProjectID, err)
	}

	// 7. Record imported services + finalize. ExistingProjectID is the
	// TargetProjectID for the audit trail.
	importedServices := make([]importedServiceEntry, 0, len(importResult.ServiceStacks))
	for _, svc := range importResult.ServiceStacks {
		entry := importedServiceEntry{
			ID:   svc.ID,
			Name: svc.Name,
		}
		for _, p := range svc.Processes {
			entry.ProcessIDs = append(entry.ProcessIDs, p.ID)
		}
		importedServices = append(importedServices, entry)
	}
	state.takeServices(importedServices)
	// Persist accumulated bundle warnings (compose notes, unreferenced managed
	// deps, external-secret REPLACE_ME advisories, env-mutation fallbacks) so the
	// launched + resume responses surface them — parity with the new-project path
	// (workflow_launch_production.go). Without this they are silently dropped (F1).
	state.Warnings = launchBundle.Warnings
	// Persist the prod-runtime identities so the pipeline check matches
	// imported services by prod hostname (LAUNCH-1) + a resume re-checks.
	state.RuntimeProds = runtimeProdsFromBundleInputs(bundleInputs)
	_ = writeLaunchState(stateDir, state) // pre-finalize snapshot for resume

	// Shared post-import tail (LAUNCH-2): the existing-project path used to
	// set Launched + audit success unconditionally and never polled the
	// build/start processes. Route through
	// the same finalize helper the new-project path uses. `target` (the
	// existing-project-scoped client) satisfies both ops.ProcessGetter and
	// pipelineIntegrationReader.
	outcome, seen := finalizeImportedRuntimes(ctx, target, target, state, pipelineCheckInputs{
		SkipPipelineSetup: input.SkipPipelineSetup.Bool(),
		TagRegexOverride:  input.PipelineTagRegex,
		Runtimes:          state.RuntimeProds,
		StateDir:          stateDir,
	})
	if writeErr := writeLaunchState(stateDir, state); writeErr != nil {
		launchBundle.Warnings = append(launchBundle.Warnings,
			fmt.Sprintf("write launched state: %v", writeErr))
	}

	if outcome == launchFinalizeUnconfirmed {
		_ = appendAuditLog(stateDir, launchAuditEntry{
			LaunchID:          launchID,
			Action:            "publish-unconfirmed",
			SourceProjectID:   sourceProjectID,
			TargetProjectName: input.ProductionProjectName,
			TargetProjectID:   input.ExistingProjectID,
			Result:            launchOutcomeResult(outcome),
		})
		recordProdLaunchBackRefs(stateDir, state, resolved)
		return launchUnconfirmedResponse(state, seen)
	}
	if outcome != launchFinalizeLaunched {
		_ = appendAuditLog(stateDir, launchAuditEntry{
			LaunchID:          launchID,
			Action:            "publish-failed",
			SourceProjectID:   sourceProjectID,
			TargetProjectName: input.ProductionProjectName,
			TargetProjectID:   input.ExistingProjectID,
			Result:            "failure",
			ErrorMessage:      state.LastError,
		})
		return launchFirstDeployFailedResponse(state, input.ExistingProjectID)
	}

	_ = appendAuditLog(stateDir, launchAuditEntry{
		LaunchID:          launchID,
		Action:            "publish-success",
		SourceProjectID:   sourceProjectID,
		TargetProjectName: input.ProductionProjectName,
		TargetProjectID:   input.ExistingProjectID,
		Result:            "success",
	})

	recordProdLaunchBackRefs(stateDir, state, resolved)
	return launchLaunchedResponse(corpus, state, stateDir)
}

// projectEnvEmission is one (Key, Value, Sensitive) tuple that the
// existing-project mutation path feeds to CreateProjectEnv. Output of
// applyClassificationToProjectEnvs; intentionally distinct from
// platform.ProjectEnvVar so the per-env-API path doesn't accidentally
// carry the source-side `Content` field through unmodified.
type projectEnvEmission struct {
	Key       string
	Value     string
	Sensitive bool
}

// mutateProjectEnvs runs step 5 of executeExistingProjectMutation:
// apply classifications to the composer envs, then drive
// CreateProjectEnv for each emission. It answers the variables it sent,
// and on a failure which write stopped it (stopped) and why, for the
// caller to end the launch with. Extracted from
// executeExistingProjectMutation so that function stays under the
// maintainability-index ceiling; mirrors mutate* helper shapes
// elsewhere in this package.
//
// applyClassificationToProjectEnvs handles the bucket semantics
// (Infrastructure → drop, AutoSecret → fresh random, ExternalSecret →
// REPLACE_ME, PlainConfig → verbatim). The transform is necessary
// because CreateProjectEnv bypasses the platform preprocessor — the
// new-project path's `<@generateRandomString(<32>)>` directive in
// project.vault would land here as a literal string. Without
// the transform, dev/stage secrets leaked verbatim to prod.
func mutateProjectEnvs(
	ctx context.Context,
	target platform.Client,
	stateDir string,
	launchID string,
	sourceProjectID string,
	input WorkflowInput,
	composerEnvs []bundle.ProjectEnvVar,
	classifications map[string]topology.SecretClassification,
) (emissionWarnings []string, created []createdProjectEnv, stopped string, err error) {
	emissions, emissionWarnings, applyErr := applyClassificationToProjectEnvs(composerEnvs, classifications)
	if applyErr != nil {
		_ = appendAuditLog(stateDir, launchAuditEntry{
			LaunchID:          launchID,
			Action:            "apply-classification-failed",
			SourceProjectID:   sourceProjectID,
			TargetProjectName: input.ProductionProjectName,
			Result:            "failure",
			ErrorMessage:      applyErr.Error(),
		})
		return nil, nil, "zcp could not generate the values of this launch's variables", applyErr
	}

	// FIX 1 PR 3 — preflight existing envs so a partial-success retry
	// doesn't hit `projectEnvDuplicateKey` from the platform side.
	// Eval evidence (launch-to-existing-prod-project 20260517-185653):
	// first call created SESSION_SECRET etc.; second call hit dup-key on
	// the same env; agent deleted services thinking they were stale, but
	// project-level envs persist independently of service deletion, so
	// the retry loop continued failing. Pre-reading the live env set and
	// skipping already-present keys turns the mutation idempotent.
	existing, existingErr := inventory.FetchProjectEnvs(ctx, target, input.ExistingProjectID)
	existingKeys := make(map[string]bool, len(existing))
	if existingErr == nil {
		for _, e := range existing {
			existingKeys[e.Key] = true
		}
	}
	// Failure to read existing envs degrades gracefully — the mutation
	// proceeds with no skip set; CreateProjectEnv will surface
	// projectEnvDuplicateKey as before. We surface a warning so the
	// operator knows preflight didn't run.
	if existingErr != nil {
		emissionWarnings = append(emissionWarnings,
			fmt.Sprintf("preflight GetProjectEnv failed (%v) — idempotency check skipped; dup-key errors will surface from the platform", existingErr))
	}

	for _, e := range emissions {
		if existingKeys[e.Key] {
			// Already present in the target — skip to keep the mutation
			// idempotent. Surfaces in warnings so the operator can audit
			// whether the existing value matches their intent. Note: we
			// do NOT compare values (CreateProjectEnv returns sensitive
			// values as a discriminator placeholder, not the literal),
			// so the warning emphasizes "verify don't overwrite".
			emissionWarnings = append(emissionWarnings,
				fmt.Sprintf("env %q already exists in target project — skipped to avoid duplicate-key; verify the existing value in Zerops dashboard matches intent", e.Key))
			continue
		}
		// e.Sensitive is sent as best-effort INTENT only: the platform does NOT
		// persist project-level sensitivity (a project env reads back as
		// type=USER, sensitive=false — spec-zerops-env-lifecycle.md §13 [LIVE]).
		// The service-level user-data/env-file is the real SECRET surface. We
		// still pass the flag as a hint; the operator must set true per-service
		// secrets in the dashboard (the launch-post-checklist surfaces this).
		proc, envErr := target.CreateProjectEnv(ctx, input.ExistingProjectID, e.Key, e.Value, e.Sensitive)
		if envErr != nil {
			_ = appendAuditLog(stateDir, launchAuditEntry{
				LaunchID:          launchID,
				Action:            "create-project-env-failed",
				SourceProjectID:   sourceProjectID,
				TargetProjectName: input.ProductionProjectName,
				Result:            "failure",
				ErrorMessage:      fmt.Sprintf("CreateProjectEnv %s: %v", e.Key, envErr),
			})
			if createRefused(envErr) {
				return nil, created, fmt.Sprintf("Zerops refused to create the variable %s in project %s", e.Key, input.ExistingProjectID), envErr
			}
			return nil, append(created, createdProjectEnv{key: e.Key}), fmt.Sprintf("Zerops did not answer whether it created the variable %s in project %s", e.Key, input.ExistingProjectID), envErr
		}
		created = append(created, createdProjectEnv{key: e.Key, processID: proc.ID})
	}
	return emissionWarnings, created, "", nil
}

// applyClassificationToProjectEnvs walks composer-supplied envs and
// produces the CreateProjectEnv-shaped emissions for the existing-
// project mutation path. Mirrors the bundle's project vault (which
// carries preprocessor directives in the project.vault yaml block for
// the new-project path) but with one critical difference:
// CreateProjectEnv bypasses the platform preprocessor, so the
// auto-secret directive `<@generateRandomString(<32>)>` would land as
// a literal string. Auto-secret values are therefore generated in-tool
// from crypto/rand.
//
// Bucket semantics:
//   - Infrastructure → entry dropped (managed services regenerate at
//     re-import; the ${db_*} ref still resolves against the target's
//     own managed service).
//   - AutoSecret     → fresh 32-char base64-url-safe random; entry
//     emitted with Sensitive=true.
//   - ExternalSecret → bundle.ExternalSecretPlaceholder literal;
//     Sensitive=true; warning instructs the operator to replace in
//     dashboard before runtime depends on it.
//   - PlainConfig    → source value verbatim; Sensitive=false (the
//     "literal copy" bucket is opt-in non-sensitive by design).
//   - Exclude        → dropped entirely (stale env, user-chosen).
//   - Unset / unknown → source value verbatim + warning.
//
// A hidden value is never copied verbatim (bundle.HeldBack).
//
// Returns the emissions, the per-env warnings, and an error if random
// generation itself fails (crypto/rand exhaustion — practically
// unreachable, but propagated rather than swallowed).
func applyClassificationToProjectEnvs(
	envs []bundle.ProjectEnvVar,
	classifications map[string]topology.SecretClassification,
) ([]projectEnvEmission, []string, error) {
	out := make([]projectEnvEmission, 0, len(envs))
	var warnings []string
	for _, env := range envs {
		bucket := classifications[env.Key]
		if warning, held := bundle.HeldBack("env", env, bucket); held {
			out = append(out, projectEnvEmission{Key: env.Key, Value: bundle.ExternalSecretPlaceholder, Sensitive: true})
			warnings = append(warnings, warning)
			continue
		}
		switch bucket {
		case topology.SecretClassInfrastructure, topology.SecretClassExclude:
			// Infrastructure re-emits from the target's managed services;
			// exclude is a stale env the user chose to drop entirely.
			continue
		case topology.SecretClassAutoSecret:
			v, err := generateAutoSecretValue()
			if err != nil {
				return nil, warnings, fmt.Errorf("env %s: %w", env.Key, err)
			}
			out = append(out, projectEnvEmission{Key: env.Key, Value: v, Sensitive: true})
		case topology.SecretClassExternalSecret:
			out = append(out, projectEnvEmission{
				Key:       env.Key,
				Value:     bundle.ExternalSecretPlaceholder,
				Sensitive: true,
			})
			warnings = append(warnings, fmt.Sprintf(
				"env %q: external-secret bucket — emitted as %q on the target; replace in Zerops dashboard (or via `zerops_env action=set`) before the runtime depends on it",
				env.Key, bundle.ExternalSecretPlaceholder))
		case topology.SecretClassPlainConfig:
			out = append(out, projectEnvEmission{Key: env.Key, Value: env.Value, Sensitive: false})
		case topology.SecretClassUnset:
			out = append(out, projectEnvEmission{Key: env.Key, Value: env.Value, Sensitive: false})
			warnings = append(warnings, fmt.Sprintf(
				"env %q: not classified — emitted as plain-config; classify before publish", env.Key))
		default:
			out = append(out, projectEnvEmission{Key: env.Key, Value: env.Value, Sensitive: false})
			warnings = append(warnings, fmt.Sprintf(
				"env %q: unknown classification %q — emitted as plain-config", env.Key, bucket))
		}
	}
	return out, warnings, nil
}

// generateAutoSecretValue returns a fresh cryptographically random
// 32-character secret using base64 URL-safe encoding without padding
// (24 random bytes → 32 chars). Matches the platform preprocessor's
// generateRandomString(<32>) visible length so AutoSecret values look
// the same regardless of whether the new-project (preprocessor) or
// existing-project (CreateProjectEnv) mutation path produced them.
func generateAutoSecretValue() (string, error) {
	const rawBytes = 24
	b := make([]byte, rawBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate auto-secret: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
