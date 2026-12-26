package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/ops/inventory"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// handleLaunchProduction orchestrates the launch-production workflow per
// plans/archive/production-lifecycle-2026-05-11.md §8.1. Stateless multi-call
// narrowing via per-request WorkflowInput fields:
//   - ProductionProjectName / Region / KeepNonHA — scope
//   - EnvClassifications — classify-prompt outputs
//   - ConfirmLaunch — delegated-mint publish trigger (mutation pipeline,
//     token-delegation-implementation-spec-2026-07-10.md §4): on the
//     user's explicit confirmation, ZCP mints the launch-window token
//     itself from a one-time platform delegation — no value crosses
//     the conversation. This is the PRIMARY acquisition path.
//   - LaunchKey — explicit launch-window token with project-creation
//     permission (mutation pipeline, Phase D.2). Takes precedence over
//     ConfirmLaunch when supplied, and is the FALLBACK when no
//     delegation is available.
//
// Top-level statuses (read-side narrowing → mutation pipeline):
//
//	scope-prompt              → ProductionProjectName / region / scope missing
//	source-control-required   → scope complete; a promoted runtime fails the git gate
//	classify-prompt           → source envs present, classifications incomplete
//	ready-to-launch           → scope + classifications complete, awaiting token acquisition (delegatedLaunch.available advertises the delegated path; LaunchKey is the fallback)
//	launching                 → token acquired (delegated mint or LaunchKey); mutation pipeline in flight
//	configuring-pipeline      → transient; per-runtime integration-status read
//	failed                    → mutation step failed (blockers[] describe recovery)
//	launched                  → terminal success; the app arrives with the first release
//
// The existing-project path adds existing-project-conflict-prompt (one blocker
// per colliding hostname, awaiting a per-host merge decision — P-LP-12).
//
// P-LP-1 is enforced at the OUTPUT boundary: no field on
// launchProductionResponse, launchState, or launchAuditEntry carries
// the LaunchKey value. The auth-failure error wrapper never echoes it.
// The input field accepts the value (json:"launchKey") so the mcp-go
// schema exposes the property — without this, every call returns
// "unexpected additional properties [launchKey]". Handler must still
// not log it, structured-log it (reflect-based loggers would expose
// it), or include it in error messages we author.
//
// P-LP-2: this is the ONLY file in internal/tools/ that may construct
// platform.ProjectAdminClient. Pinned by
// internal/platform/project_admin_imports_test.go.
//
// projectAdminClientFactory constructs a ProjectAdminClient from a
// launch-window key for the org (clientID) it acts in. Indirected so unit
// tests can inject a mock without hitting the real Zerops API.
// Package-level var so the launch handler can call it; tests override via
// setProjectAdminClientFactory. Callers reach it through newLaunchAdmin.
//
// Production default: platform.NewProjectAdminClientForClient.
//
//nolint:gochecknoglobals // test-injection point for the cross-project surface
var projectAdminClientFactory = platform.NewProjectAdminClientForClient

// newLaunchAdmin builds the launch admin client for the org that owns the
// launch's target project — never the launch key's first membership. An
// existing-project launch recorded its target's org (state.TargetClientID);
// a new-project launch creates its project in the source project's org,
// the one client is bound to (auth.Resolve), and grants the per-project
// role with that org's clientUser. state is nil before a launch records one.
func newLaunchAdmin(ctx context.Context, client platform.Client, state *launchState, launchKey, apiHost string) (platform.ProjectAdminClient, error) {
	if state != nil && state.TargetClientID != "" {
		return projectAdminClientFactory(launchKey, apiHost, state.TargetClientID)
	}
	orgID, err := client.OrgID(ctx)
	if err != nil {
		return nil, fmt.Errorf("launch admin: the source project's org: %w", err)
	}
	return projectAdminClientFactory(launchKey, apiHost, orgID)
}

// Core-package tier literals (single owner — goconst).
const (
	corePackageSerious = "SERIOUS"
	corePackageLight   = "LIGHT"
)

// setProjectAdminClientFactory swaps the factory for tests. Restore with
// the returned cleanup func via defer.
func setProjectAdminClientFactory(f func(launchKey, apiHost, clientID string) (platform.ProjectAdminClient, error)) func() {
	prev := projectAdminClientFactory
	projectAdminClientFactory = f
	return func() { projectAdminClientFactory = prev }
}

// handleLaunchProduction is the dispatch entry for action="start" workflow="launch-production".
// State machine has 7 statuses + 4-branch resume; the orchestrator
// necessarily reads linearly through them. Splitting into per-status
// sub-handlers was tried in plan v3 and produced 8 small functions that
// each had to re-extract the same input fields — net negative for
// readability. Cyclomatic complexity = state-machine size, not nested
// conditionals. Phase-aware resume (FIX 1 PR 2 of 2026-05-19 review)
// adds 4 branches but each is a single-condition early return.
//
//nolint:maintidx // see doc-comment above
func handleLaunchProduction(
	ctx context.Context,
	projectID string,
	client platform.Client,
	httpClient ops.HTTPDoer,
	schemaCache *schema.Cache,
	input WorkflowInput,
	stateDir string,
	rt runtime.Info,
	sshDeployer ops.SSHDeployer,
	apiHost string,
) (*mcp.CallToolResult, any, error) {
	// A pool-keyed part's origin is fetched once per call, whichever reader
	// asks first (§10 P-LP-20).
	ctx = withOriginReads(ctx)
	if client == nil {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			"Platform client unavailable — launch-production requires API access for source-project discovery",
			"Ensure ZCP is configured with a Zerops API key (ZCP_API_KEY) before invoking launch-production.",
		), WithRecoveryStatus()), nil, nil
	}
	if projectID == "" {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			"Project ID unavailable — launch-production requires a configured source-project context",
			"Ensure ZCP is bound to a Zerops project (ZCP_PROJECT_ID or zcp config).",
		), WithRecoveryStatus()), nil, nil
	}
	// The server's own client, threaded in: hqLaunchProductionRefusal needs
	// one to freshen a recorded change's outcome.
	// A Mate's production belongs to its application, never to this workflow
	// (hq_pair.go). Refuses unconditionally, ahead of scope/state/mutation
	// — nothing below has a case for an application's production either.
	if refusal := hqLaunchProductionRefusal(httpClient, rt, stateDir, rt.MateEnabled); refusal != nil {
		return refusal, nil, nil
	}

	corpus, err := workflow.LoadAtomCorpus()
	if err != nil {
		return convertError(err, WithRecoveryStatus()), nil, nil
	}

	// Region + core-package validation against the LIVE schema (the
	// region menu derives from the import schema's project.location enum
	// — the single source of truth; the embedded copy went stale at two
	// regions while the platform offered three). Empty inputs are fine
	// (composer defaults SERIOUS / eu-central); invalid values bounce
	// here with the actual menu, before any gate/SSH work.
	regions := launchAvailableRegions(ctx, schemaCache)
	if input.Region != "" && len(regions) > 0 && !slices.Contains(regions, input.Region) {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("region %q is not offered by the platform — available: %s", input.Region, strings.Join(regions, ", ")),
			"Pass one of the listed region codes (the menu derives from the live import schema).",
		), WithRecoveryStatus()), nil, nil
	}
	if cp := strings.TrimSpace(input.CorePackage); cp != "" && cp != corePackageSerious && cp != corePackageLight {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("corePackage %q is not a valid core tier — valid: SERIOUS (production default), LIGHT (cheaper shared core)", input.CorePackage),
			"Pass corePackage=\"SERIOUS\" (recommended for production) or corePackage=\"LIGHT\".",
		), WithRecoveryStatus()), nil, nil
	}

	// Source discovery (project name + service list) feeds the
	// scope-prompt SourceContext hint and the classify-prompt env table.
	// Best-effort: errors return nil and the response surfaces the
	// missing fields via blockers without the discovery hint.
	// stateDir + rt enable pair-keyed collapse and ZCP self-filter.
	sourceContext := gatherLaunchSourceContext(ctx, client, projectID, stateDir, rt)

	// Status 1 — scope-prompt: required scope fields incomplete.
	if missing := missingScopeFields(input, sourceContext); len(missing) > 0 {
		return launchScopePromptResponse(corpus, input, missing, sourceContext, regions), nil, nil
	}
	// Multi-runtime contract (F6): a Promotables-only call is valid scope
	// (missingScopeFields accepts it), but several downstream reads
	// (readAndValidateSourceState, state-file echoes) still key on
	// TargetService — normalize it to the FIRST promotable so the
	// multi-runtime path no longer passes scope+classify and then
	// hard-fails on a missing TargetService at publish.
	if input.TargetService == "" && len(input.Promotables) > 0 {
		input.TargetService = strings.TrimSpace(input.Promotables[0].Hostname)
	}
	// Accept either dev-half or stage-half of a standard pair as
	// targetService; normalize to the canonical dev-half (ServiceMeta
	// primary key) for downstream meta lookup + bundle composition.
	// Both halves share the same git source and setup blocks, so the
	// distinction is presentational — stage is the validated headline,
	// dev is the build key.
	input.TargetService = normalizeTargetServiceForLaunch(stateDir, input.TargetService)

	// Status 1.5 — source-control gate (P-LP-10). Fires after scope is
	// complete but before classify-prompt: refuse to advance the
	// workflow until every promoted runtime has a user-owned git
	// remote wired via ServiceMeta.GitPushState=configured AND the
	// live origin in /var/www matches the recorded RemoteURL.
	// Read-side gate — never audit-logs (writeAudit=false at this
	// site); the publish-side mutation pipeline re-runs the gate with
	// audit enabled so drift between the two surfaces appears in
	// launch-audit-log.json. Runs over EVERY promoted runtime (LAUNCH-3):
	// a multi-runtime launch must surface source-control-required for
	// runtime B here, before the launch token is acquired — not at
	// the publish-side gate after the key is spent.
	readSideRuntimes := resolveLaunchRuntimes(stateDir, input)
	// A part whose pair is keyed by its dev pool has no push source to read:
	// the gate reads its origin instead (§10 P-LP-17, P-LP-20).
	gateChecks, gateBlockers, gateErr := runReadSideSourceControlGate(
		ctx, client, sshDeployer, rt, stateDir, projectID,
		readSideRuntimes, input.SkipBuildIntegration,
	)
	if gateErr != nil {
		return convertError(platform.NewPlatformError(
			platform.ErrAPIError,
			fmt.Sprintf("source-control gate: %v", gateErr),
			"Inspect ZCP state directory + ServiceMeta files for the source project; re-run after fixing.",
		), WithRecoveryStatus()), nil, nil
	}
	if gateHasBlockingFailure(gateBlockers) {
		return launchSourceControlRequiredResponse(input, sourceContext, gateBlockers), nil, nil
	}
	// Warn-only blockers (build-integration-recommended) attached to the
	// classify-prompt response so the agent still sees them when scope is
	// otherwise green. Cleared once SkipBuildIntegration ack lists the
	// hostname.
	_ = gateChecks

	// Read source project envs (needed for both classify-prompt and
	// publish-time bundle composition). Layer-2 entry point via
	// inventory.FetchProjectEnvs keeps the SDK shape (Type/Sensitive/
	// Editable) so envclass (Layer 3) can drop SYSTEM-scoped envs at
	// the handler before they reach the prompt or the composer.
	sourceEnvs, err := inventory.FetchProjectEnvs(ctx, client, projectID)
	if err != nil {
		return convertError(err, WithRecoveryStatus()), nil, nil
	}

	// Reject typo'd classification buckets at the boundary before they reach
	// the composer's verbatim-on-unknown default (B12).
	if err := validateEnvClassifications(input.EnvClassifications); err != nil {
		return convertError(err, WithRecoveryStatus()), nil, nil
	}

	// Status 2 — classify-prompt: source envs present, not all
	// user-classified. SYSTEM-scoped envs (zeropsSubdomain*, CDN URLs,
	// envIsolation/sshIsolation) are envclass-Drop and excluded
	// upstream — the prompt only surfaces USER-scoped envs.
	if needsClassifyPrompt(input.EnvClassifications, sourceEnvs) {
		classifications := convertClassificationsInput(input.EnvClassifications)
		return launchClassifyPromptResponse(corpus, sourceEnvs, classifications, sourceContext, gateBlockers), nil, nil
	}

	// Effective classifications for bundle composition: user-supplied
	// classifications only. envclass-Drop envs never reach the
	// composer (filtered at bundleProjectEnvsFromSource boundary), so no
	// per-key auto-bucketing is needed here.
	classifications := convertClassificationsInput(input.EnvClassifications)

	// Status 3+ — ready-to-launch / mutation pipeline.
	// Check for existing launch state — if a prior publish already created
	// the target project, idempotent resume returns the current state
	// instead of re-importing.
	launchID := generateLaunchID(projectID, input.ProductionProjectName)
	// One call at a time per launch, from reading its state to its last write
	// (launchLock): a second call — here or in another zcp process — is
	// refused while this one runs, however long it takes.
	lock, err := tryLaunchLock(stateDir, launchID)
	if errors.Is(err, errLaunchHeld) {
		return launchInProgressResponse(), nil, nil
	}
	if err != nil {
		return convertError(platform.NewPlatformError(
			platform.ErrAPIError,
			fmt.Sprintf("take the launch's lock: %v", err),
			"Check that .zcp/state/"+launchLockDir+"/ is writable.",
		), WithRecoveryStatus()), nil, nil
	}
	defer lock.release()
	existing, err := readLaunchState(stateDir, launchID)
	if err != nil && !errors.Is(err, ErrLaunchStateMissing) {
		return convertError(platform.NewPlatformError(
			platform.ErrAPIError,
			fmt.Sprintf("read launch state: %v", err),
			"Inspect .zcp/state/launch-production/ and clean up corrupted state files if needed.",
		), WithRecoveryStatus()), nil, nil
	}

	// Phase-aware resume (FIX 1 PR 2 — eval root-cause review 2026-05-19).
	// Four resume branches based on (Status, TargetProjectID):
	//
	//   1. launching + TargetProjectID=="" — silent-double-mutation P0.
	//      This call holds the launch's lock, so the call that wrote it
	//      ended between the state-file persist and recording what
	//      CreateAndImportProject did (or Zerops did not answer it); a
	//      blind retry would create a SECOND project under the same name.
	//      Its handle is read first — the project by its name
	//      (readEndedLaunch).
	//
	//   2. failed + TargetProjectID=="" — safe to retry (delegated:
	//      confirmLaunch reuses the staged token when staging was
	//      reached; manual: a fresh user-supplied launchKey). No prod
	//      project exists; re-enter mutation phase after wiping the
	//      failed state-file entry by ALLOWING fall-through to the
	//      normal mutation gate. Stale-token protection: handled by ZP
	//      API rejection on bad token.
	//
	//   3. failed + TargetProjectID!="" — destructive retry refused.
	//      Project + partial services exist; blind re-import would
	//      create duplicate services or hit projectEnvDuplicateKey.
	//      Surface a Recovery hint pointing at action="reset" so the
	//      agent first cleans the state file (and a project zcp made),
	//      then re-attempts cleanly.
	//
	//   4. launched / launching-with-project — current idempotent resume
	//      (pipeline check rerun when launchKey supplied; else state-as-is).
	if existing != nil {
		if existing.TargetProjectID == "" {
			//exhaustive:ignore — only Launching and Failed need
			// resume-time treatment when TargetProjectID is empty; the
			// remaining statuses (Unset/ScopePrompt/ClassifyPrompt/
			// ReadyToLaunch/ConfiguringPipeline/Launched) flow through
			// the normal status machine below the resume gate.
			switch existing.Status {
			case topology.LaunchStatusLaunching:
				// The call that wrote it ended before recording what Zerops
				// did: read its handle. Nothing created falls through to the
				// mutation, which overwrites the state file.
				if resp := readEndedLaunch(ctx, client, projectID, stateDir, existing, input.LaunchKey, apiHost, corpus); resp != nil {
					return resp, nil, nil
				}
			case topology.LaunchStatusFailed:
				// Failed before target project was created → safe to
				// retry. Fall through to mutation gate.
			default:
				// scope-prompt / classify-prompt / ready-to-launch with
				// empty TargetProjectID are normal flow — handled by the
				// status machine below, not the resume gate.
			}
		} else {
			// TargetProjectID populated → project exists in Zerops.
			if existing.Status == topology.LaunchStatusFailed {
				// Refuse destructive retry; point at reset.
				return launchFailedWithProjectResponse(existing), nil, nil
			}
			// launched / launching-with-project / configuring-pipeline —
			// current idempotent resume. The pipeline re-check resolves
			// the launch-window token from the staged secret when the
			// call carries no launchKey (single-token lifecycle T2) —
			// the agent never re-sends the value.
			// A launch whose processes were not all seen to end follows the
			// recorded ones again; launched only when every one has ended.
			if existing.Status == topology.LaunchStatusLaunching && len(launchProcessIDs(existing)) > 0 {
				followKey, tokErr := resolveLaunchWindowToken(ctx, client, projectID, existing, cmp.Or(input.LaunchKey, input.ExistingProdToken))
				if tokErr == nil && followKey != "" {
					return executeLaunchFollowResume(ctx, client, followKey, input, corpus, stateDir, existing, apiHost)
				}
			}
			if existing.Status == topology.LaunchStatusLaunched &&
				(pendingPipelineConfigurations(existing) || (input.SkipPipelineSetup.Bool() && !pipelineSkipRecorded(existing))) {
				// Stage-first (P-LP-14): prefer the staged secret, explicit
				// launchKey only as fallback. A stage-read failure falls through
				// to the status view (same as no token) rather than re-asking.
				resumeKey, tokErr := resolveLaunchWindowToken(ctx, client, projectID, existing, input.LaunchKey)
				if tokErr == nil && resumeKey != "" {
					return executeLaunchPipelineResume(ctx, client, resumeKey, input, corpus, stateDir, existing, apiHost)
				}
			}
			return launchResumeResponse(corpus, existing, stateDir), nil, nil
		}
	}

	// P-LP-3 active compare gate: try to compute the current
	// SourceSnapshot from live source state so it can be persisted at
	// ready-to-launch (baseline) AND compared at launching (drift). The
	// snapshot is the immutability anchor; without it, the workflow has
	// no signal to detect mid-flight source mutations or state tampering.
	//
	// Soft-read at ready-to-launch: a DETERMINISTIC source prerequisite
	// (missing setup:prod, no remote, no zerops.yaml) is surfaced as its
	// blocker BEFORE the launch token is acquired (B6 — it carries the
	// derived setup proposal). A TRANSIENT read failure (SSH outage) still
	// falls through to ready-to-launch so the scope + classification summary
	// stays visible (resilience). Baseline persistence is skipped whenever the
	// bundle did not compose; drift detection only engages with a valid baseline.
	//
	// Hard-read at launching: the existing executeLaunchMutation gate
	// re-runs readAndValidateSourceState and surfaces source-control
	// blockers; nothing here changes that — current still calls it.
	var current ops.SourceSnapshot
	var haveCurrent bool
	var readyBundle *ops.LaunchBundle
	var readyBundleInputs ops.LaunchBundleInputs
	// readyComposeErr is the composer's refusal of the bundle publish would
	// build (P-LP-19): ready-to-launch answers it before any key is asked.
	var readyComposeErr error
	resolvedForBaseline := resolveLaunchRuntimes(stateDir, input)
	if len(resolvedForBaseline) > 0 {
		_, transientRead, sourceBlocker := readAndValidateSourceState(ctx, client, sshDeployer, rt, corpus, input, projectID, stateDir, launchID, false)
		// B6: a DETERMINISTIC source prerequisite (missing setup:prod block —
		// the response carries the derived proposal — or missing zerops.yaml /
		// unconfigured remote) is surfaced HERE, before the one-shot launch
		// token is asked at ready-to-launch → launching, so the agent fixes it
		// and re-calls rather than spending the token crossing on a mutation
		// that hard-fails at the publish-side read. A TRANSIENT read failure
		// (SSH outage) still falls through to ready-to-launch (soft-read
		// resilience — the scope + classification summary stays visible).
		if sourceBlocker != nil && !transientRead {
			return sourceBlocker, nil, nil
		}
		if sourceBlocker == nil {
			// Compose per-runtime inputs using the gate-validated RepoURL
			// (gateCheck already populated). For the baseline soft-read
			// path the gate ran above (gateCheck != nil only on read-side
			// pass); re-derive a fresh per-runtime gate result here so the
			// composer's per-runtime RepoURL discipline holds.
			gateChecks := make([]*LaunchSourceControlCheck, 0, len(resolvedForBaseline))
			gateClean := true
			for _, r := range resolvedForBaseline {
				ck, ckBlockers, ckErr := validateLaunchSourceControl(ctx, client, sshDeployer, rt, stateDir, projectID, r.ChoiceHostname, input.SkipBuildIntegration)
				if ckErr != nil || gateHasBlockingFailure(ckBlockers) || ck == nil {
					gateClean = false
					break
				}
				gateChecks = append(gateChecks, ck)
			}
			if gateClean {
				bundleInputs, _, composeErr := composeLaunchBundleInputs(
					ctx, client, sshDeployer, rt,
					projectID, input.ProductionProjectName,
					resolvedForBaseline, gateChecks,
					bundleProjectEnvsFromSource(sourceEnvs),
					input.KeepNonHA,
					managedDepsExclusions(input.ManagedDeps),
					input.RuntimeScaling,
					bundle.VariantLaunchNew,
				)
				bundleInputs.CorePackage = input.CorePackage
				bundleInputs.Location = input.Region
				bundleInputs.LaunchID = launchID
				if composeErr == nil {
					b, bundleErr := ops.BuildLaunchBundle(bundleInputs, classifications)
					if bundleErr == nil {
						current = b.SourceSnapshot
						haveCurrent = true
						readyBundle = b
						readyBundleInputs = bundleInputs
					}
					readyComposeErr = bundleErr
				} else if errors.Is(composeErr, errLaunchRuntimeGone) {
					readyComposeErr = composeErr
				}
			}
		}
	}

	// hasAnyExistingInput accepts a partial pair (one of the two fields
	// set) so the incomplete-pair refusal below can fire BEFORE any
	// delegation call — a confirmLaunch=true request carrying only one
	// existing-project field would otherwise silently fall through to
	// new-project delegated creation (token-delegation spec §4.2).
	hasAnyExistingInput := input.ExistingProjectID != "" || input.ExistingProdToken != ""
	hasExistingPair := input.ExistingProjectID != "" && input.ExistingProdToken != ""
	publishing := input.LaunchKey != "" || input.ConfirmLaunch.Bool() || hasExistingPair

	// Reject an incomplete existing-project pair: both fields are
	// required together, so a lone existingProjectId or existingProdToken
	// is either an agent mistake or a half-formed intent — fail closed
	// before it silently falls through to the new-project path.
	if hasAnyExistingInput && !hasExistingPair {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			"Incomplete existing-project credentials: existingProjectId and existingProdToken must both be supplied together",
			"Pass BOTH existingProjectId and existingProdToken to target an existing production project, or omit both to use the new-project path (launchKey or confirmLaunch).",
		), WithRecoveryStatus()), nil, nil
	}

	// Reject ambiguous publish input: caller MUST pick one mutation
	// path (new-project via LaunchKey/ConfirmLaunch, or existing-project
	// via ExistingProjectID+ExistingProdToken). Both supplied means the
	// agent is misclassifying the user's intent — fail closed.
	if (input.LaunchKey != "" || input.ConfirmLaunch.Bool()) && hasAnyExistingInput {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			"Mutually exclusive credentials: launchKey/confirmLaunch (new-project path) AND existingProjectId+existingProdToken (existing-project path) cannot both be supplied",
			"Pick one path: either launchKey/confirmLaunch for a fresh production project, or existingProjectId+existingProdToken to import services into a pre-existing project.",
		), WithRecoveryStatus()), nil, nil
	}

	// Drift gate: when a prior ready-to-launch transition persisted a
	// baseline and the user is now publishing (either path), recompute
	// current and refuse on mismatch. The existing state file is
	// preserved on refusal so operators can inspect the drift.
	var zeroSnapshot ops.SourceSnapshot
	if haveCurrent && publishing && existing != nil && existing.SourceSnapshot != zeroSnapshot && existing.SourceSnapshot != current {
		return launchSourceDriftResponse(corpus, existing.SourceSnapshot, current), nil, nil
	}

	if !publishing {
		// Nothing here asks for a key before a refusal that is certain
		// (spec-workflows.md §10.3 P-LP-19), and no baseline is written for
		// a bundle the composer refuses. The production project is not
		// chosen yet — an existing one comes only with existingProjectId +
		// existingProdToken, which publish straight away — so a read of a
		// service the bundle does not carry refuses a new project for
		// certain but not an existing project that runs it: warnings, the
		// existing-project path, and no new-project key or delegation.
		var closure *bundle.LaunchClosureError
		if errors.As(readyComposeErr, &closure) {
			return launchClosureGapResponse(input, sourceContext, closure), nil, nil
		}
		// Any other refusal — a Box outside its region, a setup the
		// zerops.yaml lacks — refuses every launch: it blocks HERE, with
		// the same blocker publish fails with.
		if readyComposeErr != nil {
			return launchSourceControlRequiredResponse(input, sourceContext,
				[]topology.Blocker{bundleComposeBlocker(readyComposeErr)}), nil, nil
		}
		// Persist the ready-to-launch baseline on first transition when
		// the source state was readable. Idempotent: subsequent calls
		// without publish credentials reuse the existing baseline rather
		// than refreshing it (baseline is fixed at the moment of
		// classification completion; user must abandon + re-start to
		// refresh).
		if haveCurrent && existing == nil {
			// The baseline records the runtime the launch promotes and the
			// service its token will be staged on, so a reset after a cut
			// publish deletes the token where it lands (§10 P-LP-17).
			runtimeHost, tokenHost := input.TargetService, input.TargetService
			if len(resolvedForBaseline) > 0 {
				first := firstResolvedRuntime(resolvedForBaseline)
				runtimeHost, tokenHost = launchRuntimeHost(first), launchTokenHost(first, rt)
			}
			_ = writeLaunchState(stateDir, &launchState{
				LaunchID:              launchID,
				SourceProjectID:       projectID,
				TargetProjectName:     input.ProductionProjectName,
				TargetServiceHostname: runtimeHost,
				TokenStagedOn:         tokenStagedOnField(runtimeHost, tokenHost),
				SourceSnapshot:        current,
				Classifications:       classifications,
				Status:                topology.LaunchStatusReadyToLaunch,
			})
		}
		evidenceSources := make([]readinessEvidenceSource, 0, len(resolvedForBaseline))
		for _, r := range resolvedForBaseline {
			evidenceSources = append(evidenceSources, readinessEvidenceSource{
				PushHostname: r.PushHostname,
				SetupName:    r.SetupName,
			})
		}
		payload := buildLaunchReadyToLaunchPayload(corpus, input, sourceEnvs, sourceContext,
			runReadinessRubric(readyBundle, readyBundleInputs, readinessEvidenceInput{StateDir: stateDir, Sources: evidenceSources}),
			launchBundlePreviewFrom(readyBundle, readyBundleInputs))

		// Delegated-launch availability (token-delegation spec §4.3): a
		// fresh platform read at decision time (D-1), new-project
		// ready-to-launch only. A list-read error fails OPEN to the
		// manual path (D-6) — never surfaces as a launch blocker, stderr
		// log only.
		delegations, delegationListErr := client.ListOwnTokenDelegations(ctx)
		if delegationListErr != nil {
			fmt.Fprintf(os.Stderr, "zcp: list own token delegations: %v\n", delegationListErr)
		}
		available := delegationListErr == nil && delegationsUsable(delegations)
		payload.DelegatedLaunch = &delegatedLaunchAvailability{Available: available}
		if available {
			payload.Guidance = delegatedLaunchGuidance
		}
		return jsonResult(payload), nil, nil
	}

	// Existing-project mutation path takes priority — the user has
	// explicitly identified the target project via ExistingProjectID.
	if hasExistingPair {
		return executeExistingProjectMutation(ctx, projectID, client, sshDeployer, rt, input, sourceEnvs, classifications, corpus, stateDir, launchID, apiHost), nil, nil
	}

	// Mutation pipeline (new-project path) — LaunchKey or ConfirmLaunch
	// supplied, no existing target, baseline matches current.
	return executeLaunchMutation(ctx, projectID, client, sshDeployer, rt, input, sourceEnvs, classifications, corpus, stateDir, launchID, apiHost)
}

// launchInProgressResponse refuses a call while another holds the launch.
func launchInProgressResponse() *mcp.CallToolResult {
	return convertError(platform.NewPlatformError(
		platform.ErrAPIError,
		"launch-production already in progress: another call holds this launch; refusing concurrent mutation",
		`Another zerops_workflow invocation is mid-mutation. Wait for it to finish (action="status" surfaces progress); the launch is free again the moment that call ends.`,
	), WithRecoveryStatus())
}

// launchFailedWithProjectResponse refuses a blind retry of a failed launch
// whose production project exists, pointing at reset.
func launchFailedWithProjectResponse(state *launchState) *mcp.CallToolResult {
	reset := `action="reset" workflow="launch-production" productionProjectName="` + state.TargetProjectName + `"`
	if stays := state.givenTargetStays(); stays != "" {
		return convertError(platform.NewPlatformError(
			platform.ErrAPIError,
			fmt.Sprintf(
				"launch-production for %q failed with targetProjectId=%s; it cannot be retried blindly, because its services may already be in that project",
				state.TargetProjectName, state.TargetProjectID,
			),
			"Clear the launch, then start it again: "+reset+" removes this launch's record and the staged "+ops.LaunchTokenEnvKey+" secret, nothing else. "+stays+" Then re-run start with the SAME productionProjectName, existingProjectId and existingProdToken: it asks what to do with each service whose name is taken.",
		), WithRecoveryStatus())
	}
	return convertError(platform.NewPlatformError(
		platform.ErrAPIError,
		fmt.Sprintf(
			"launch-production for %q is in terminal failed state with targetProjectId=%s, the project zcp made for it; cannot blindly retry",
			state.TargetProjectName, state.TargetProjectID,
		),
		"Clean up + retry: "+reset+` — the launch token resolves from the staged `+ops.LaunchTokenEnvKey+` secret (no launchKey re-send), and the diagnose-before-destruct refusal lists exactly what gets deleted: the production project this launch made AND the state file. Then re-run start with the SAME productionProjectName. (When the staged secret is gone, pass launchKey=<the launch token> explicitly; without any token, reset only clears local state and leaves the billable project for manual dashboard deletion.)`,
	), WithRecoveryStatus())
}

// createRefused is whether the error of a launch's write to Zerops — the
// project's create, a variable, the services import — is an answer that
// nothing was done: Zerops refusing what it carried (a 4xx, the rate limit
// among them), or a failure before any request went out (not a
// PlatformError). A lost answer (platform.IsUncertain), the network, a
// cancelled call or Zerops' own 5xx leave it unknown.
func createRefused(err error) bool {
	var pe *platform.PlatformError
	if !errors.As(err, &pe) {
		return true
	}
	if platform.IsUncertain(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return pe.Code == platform.ErrAPIRateLimited || !platform.IsTransient(err)
}

// readEndedLaunch reads the handle of a launch whose call ended between
// writing `launching` and recording what CreateAndImportProject did, or
// whose create Zerops did not answer (createRefused): its production project,
// found with the staged launch token by its name AND the launch's own marker
// (bundle.LaunchMarker, the description it creates the project with) — never
// by name alone, for a launch key may read every project of its org. One
// such project is recorded as the one zcp made for the launch, the state
// failed, and the reset refusal returned. None found: nil — the launch runs again — unless
// its create was sent (CreateSent), when the project may exist unseen yet
// (the search trails a create by seconds) or under a marker someone changed:
// refused, naming any project of the name it cannot tell, never adopted.
func readEndedLaunch(
	ctx context.Context,
	client platform.Client,
	projectID, stateDir string,
	state *launchState,
	launchKey, apiHost string,
	corpus []workflow.KnowledgeAtom,
) *mcp.CallToolResult {
	token, err := resolveLaunchWindowToken(ctx, client, projectID, state, launchKey)
	if err != nil {
		return convertError(platform.NewPlatformError(
			platform.ErrAPIError,
			fmt.Sprintf("the call that launched %q ended before it recorded whether the production project was created, and the staged launch token could not be read to find out: %v", state.TargetProjectName, err),
			"Re-call once the source project's env can be read; nothing is created before then.",
		), WithRecoveryStatus())
	}
	if token == "" {
		if state.CreateSent {
			return launchMaybeCreatedResponse(state, nil)
		}
		return nil
	}
	admin, err := newLaunchAdmin(ctx, client, state, token, apiHost)
	if err != nil {
		return launchFailedAuthResponse(corpus, err)
	}
	defer admin.Close()
	projects, err := admin.ListProjects(ctx)
	if err != nil {
		return convertError(platform.NewPlatformError(
			platform.ErrAPIError,
			fmt.Sprintf("the call that launched %q ended before it recorded whether the production project was created, and the projects could not be read to find out: %v", state.TargetProjectName, err),
			"Re-call once Zerops answers; nothing is created before then.",
		), WithRecoveryStatus())
	}
	marker := bundle.LaunchMarker(state.LaunchID)
	var own, others []string
	for _, p := range projects {
		switch {
		case p.Name != state.TargetProjectName:
		case p.Description == marker:
			own = append(own, p.ID)
		default:
			others = append(others, p.ID)
		}
	}
	switch {
	case len(own) == 1:
		state.TargetProjectID = own[0]
		state.Status = topology.LaunchStatusFailed
		state.LastError = "the call that created the production project ended before it recorded its import"
		_ = writeLaunchState(stateDir, state)
		return launchFailedWithProjectResponse(state)
	case len(own) > 1:
		return launchMaybeCreatedResponse(state, append(own, others...))
	case state.CreateSent:
		return launchMaybeCreatedResponse(state, others)
	}
	return nil
}

// launchMaybeCreatedResponse refuses to create again a production project
// an ended launch may have created: it names the projects of the name it
// cannot tell for the launch's own, and adopts none of them.
func launchMaybeCreatedResponse(state *launchState, unidentified []string) *mcp.CallToolResult {
	seen := "no project of this launch is listed yet"
	if len(unidentified) > 0 {
		seen = fmt.Sprintf("projects named %q that cannot be told for this launch's own: %s", state.TargetProjectName, strings.Join(unidentified, ", "))
	}
	return convertError(platform.NewPlatformError(
		platform.ErrAPIError,
		fmt.Sprintf("a launch may have created the production project %q — its call ended after sending the create, before recording it; %s", state.TargetProjectName, seen),
		`Check Zerops for the project. Re-call shortly if it is not listed yet: a project it made is found and recorded. To start over, delete the project this launch made in the Zerops dashboard if there is one, then action="reset" workflow="launch-production" productionProjectName="`+state.TargetProjectName+`".`,
	), WithRecoveryStatus())
}

// launchSourceDriftResponse builds the structured refusal response
// for the P-LP-3 active-compare gate. The response carries:
//   - status="failed"
//   - blocker carrying the structured "source-drift" identifier
//   - both baseline + current snapshots so the agent can diff and
//     decide whether to abandon the ready-to-launch (re-classify
//     against new source) or revert source to match baseline.
//
// State file is NOT modified by this response — caller preserves the
// existing baseline so operators can inspect the drift after the fact.
func launchSourceDriftResponse(corpus []workflow.KnowledgeAtom, baseline, current ops.SourceSnapshot) *mcp.CallToolResult {
	msg := fmt.Sprintf(
		"Source state changed since the ready-to-launch baseline was captured. "+
			"Refusing publish to protect the immutability gate.\n"+
			"baseline.commitSha=%s current.commitSha=%s\n"+
			"baseline.zeropsYamlSha256=%s current.zeropsYamlSha256=%s\n"+
			"baseline.projectEnvsDigest=%s current.projectEnvsDigest=%s\n"+
			"baseline.serviceListDigest=%s current.serviceListDigest=%s\n"+
			"To proceed: either revert source to baseline (git checkout) "+
			"or abandon this launch via zerops_workflow action=\"reset\" "+
			"workflow=\"launch-production\" productionProjectName=\"<name>\" "+
			"(the supported reset path — it clears the state file after the "+
			"diagnose-before-destruct ack) and restart the workflow to "+
			"capture a fresh baseline against the current source.",
		baseline.GitCommitSHA, current.GitCommitSHA,
		baseline.ZeropsYAMLSHA256, current.ZeropsYAMLSHA256,
		baseline.ProjectEnvsDigest, current.ProjectEnvsDigest,
		baseline.ServiceListDigest, current.ServiceListDigest,
	)
	return launchFailedResponse(corpus, topology.BlockerCategoryOther, "source-drift", msg)
}

// pipelineSkipRecorded returns true when state.PipelineConfigurations
// already has entries with SkipReason=pipelineSkipReasonOptedOut — so we
// don't re-run the skip on every resume.
func pipelineSkipRecorded(state *launchState) bool {
	for _, entry := range state.PipelineConfigurations {
		if entry.SkipReason == pipelineSkipReasonOptedOut {
			return true
		}
	}
	return false
}

// executeLaunchPipelineResume re-runs the pipeline check on an existing
// launched state. Constructs a fresh ProjectAdminClient from the
// resolved launch-window token (staged secret or explicit launchKey —
// the caller resolves; in-request only), runs executeLaunchPipelineCheck,
// writes the updated state, and returns the launched response with
// refreshed blockers. ZCP never PUTs (Path B); this is GetStatus-only.
func executeLaunchPipelineResume(
	ctx context.Context,
	client platform.Client,
	launchKey string,
	input WorkflowInput,
	corpus []workflow.KnowledgeAtom,
	stateDir string,
	state *launchState,
	apiHost string,
) (*mcp.CallToolResult, any, error) {
	admin, err := newLaunchAdmin(ctx, client, state, launchKey, apiHost)
	if err != nil {
		return launchFailedAuthResponse(corpus, err), nil, nil
	}
	defer admin.Close()

	checkInputs := pipelineCheckInputs{
		SkipPipelineSetup: input.SkipPipelineSetup.Bool(),
		TagRegexOverride:  input.PipelineTagRegex,
		Runtimes:          pipelineRuntimesForState(stateDir, input, state),
	}
	executeLaunchPipelineCheck(ctx, admin, state, checkInputs)
	_ = writeLaunchState(stateDir, state)
	_ = appendAuditLog(stateDir, launchAuditEntry{
		LaunchID:          state.LaunchID,
		Action:            "pipeline-recheck",
		SourceProjectID:   state.SourceProjectID,
		TargetProjectID:   state.TargetProjectID,
		TargetProjectName: state.TargetProjectName,
		Result:            "success",
	})
	return launchLaunchedResponse(corpus, state, stateDir), nil, nil
}

// executeLaunchFollowResume follows a launching launch's recorded processes
// again with the launch-window token, and finishes it the way the first
// publish would have: failed, still not confirmed, or launched.
func executeLaunchFollowResume(
	ctx context.Context,
	client platform.Client,
	launchKey string,
	input WorkflowInput,
	corpus []workflow.KnowledgeAtom,
	stateDir string,
	state *launchState,
	apiHost string,
) (*mcp.CallToolResult, any, error) {
	admin, err := newLaunchAdmin(ctx, client, state, launchKey, apiHost)
	if err != nil {
		return launchFailedAuthResponse(corpus, err), nil, nil
	}
	defer admin.Close()

	outcome, seen := finalizeImportedRuntimes(ctx, admin, admin, state, pipelineCheckInputs{
		SkipPipelineSetup: input.SkipPipelineSetup.Bool(),
		TagRegexOverride:  input.PipelineTagRegex,
		Runtimes:          pipelineRuntimesForState(stateDir, input, state),
	})
	_ = writeLaunchState(stateDir, state)
	_ = appendAuditLog(stateDir, launchAuditEntry{
		LaunchID:          state.LaunchID,
		Action:            "follow-recheck",
		SourceProjectID:   state.SourceProjectID,
		TargetProjectID:   state.TargetProjectID,
		TargetProjectName: state.TargetProjectName,
		Result:            launchOutcomeResult(outcome),
		ErrorMessage:      stringIf(outcome == launchFinalizePollFailed, state.LastError),
	})
	switch outcome {
	case launchFinalizePollFailed:
		return launchFirstDeployFailedResponse(state, state.TargetProjectID), nil, nil
	case launchFinalizeUnconfirmed:
		return launchUnconfirmedResponse(state, seen), nil, nil
	case launchFinalizeLaunched:
	}
	return launchLaunchedResponse(corpus, state, stateDir), nil, nil
}

// executeLaunchMutation runs the read-modify-write mutation pipeline:
//  1. Construct ProjectAdminClient from launchKey (validates key).
//  2. Build LaunchBundle from source state.
//  3. Call CreateAndImportProject.
//  4. Write state file with results.
//  5. Append audit log entry.
//  6. Return launching/launched/failed status.
//
// The launchKey lives inside admin's SDK handler — never copied to local
// vars. defer admin.Close() zeros it before return.
//
// P-LP-1: no field on the response or state file carries the key.
//
//nolint:maintidx // linear state-machine mutation pipeline (gate → compose → create-import → finalize → audit → respond); the maintainability index is dominated by Halstead volume (sequential steps + audit field plumbing), not nested control flow. The post-import tail is already extracted (finalizeImportedRuntimes).
func executeLaunchMutation(
	ctx context.Context,
	sourceProjectID string,
	client platform.Client,
	sshDeployer ops.SSHDeployer,
	rt runtime.Info,
	input WorkflowInput,
	sourceEnvs []platform.ProjectEnvVar,
	classifications map[string]topology.SecretClassification,
	corpus []workflow.KnowledgeAtom,
	stateDir string,
	launchID string,
	apiHost string,
) (*mcp.CallToolResult, any, error) {
	// Admin-client construction per D-3/D-5: the explicit-launchKey path
	// constructs it here at the function head, UNCHANGED — the value is
	// already the user's consented credential, so there is nothing to
	// protect by deferring. The delegated path (ConfirmLaunch, no
	// LaunchKey) defers construction until AFTER every refusal gate
	// below (see the block immediately before stageLaunchToken): a
	// successful mint burns the one-time delegation even if the flow
	// fails later, so mundane refusals (missing zerops.yaml, source
	// drift, schema errors) must never cost the user their delegation
	// (token-delegation spec D-3). admin is provably unused between head
	// construction and CreateAndImportProject on the explicit-key path
	// (only defer admin.Close() sits in between), so this asymmetry is
	// safe.
	var admin platform.ProjectAdminClient
	if input.LaunchKey != "" {
		var adminErr error
		admin, adminErr = newLaunchAdmin(ctx, client, nil, input.LaunchKey, apiHost)
		if adminErr != nil {
			// Don't leak the key value in the error — wrap via the typed error.
			return launchFailedAuthResponse(corpus, adminErr), nil, nil
		}
		defer admin.Close()
	}

	// Source-state validation + read. Returns a blocker response when
	// any check fails (target service missing, zerops.yaml missing,
	// setup: prod block missing, git remote missing). Otherwise returns
	// the fully-populated source state for bundle composition. This is
	// the new-project mutation path's hard-read — every failure is a
	// real publish attempt and SHOULD persist a publish-rejected audit
	// entry (writeAudit=true).
	_, _, blocker := readAndValidateSourceState(ctx, client, sshDeployer, rt, corpus, input, sourceProjectID, stateDir, launchID, true)
	if blocker != nil {
		return blocker, nil, nil
	}
	// Per-runtime sources are read inside composeLaunchBundleInputs.

	resolved := resolveLaunchRuntimes(stateDir, input)
	// primaryRuntime is resolved here (not at its historical position
	// just before staging) because the delegated-path token-acquisition
	// block, positioned immediately before staging, needs it to probe
	// for an already-staged token from a prior attempt (§4.5 retry).
	primaryRuntime := firstResolvedRuntime(resolved)

	// Publish-side source-control gate (P-LP-10 hard re-check). Shared
	// helper with executeExistingProjectMutation — drift between read-
	// side OK and publish-side fail is a real publish refusal operators
	// want logged (writeAudit semantics handled inside the helper).
	// Returns one LaunchSourceControlCheck per resolved runtime; the
	// composer reads the gate-validated MetaRemoteURL from each.
	gateResult := runPublishSideSourceControlGate(
		ctx, client, sshDeployer, rt, input,
		sourceProjectID, stateDir, launchID, resolved,
	)
	if gateResult.Response != nil {
		return gateResult.Response, nil, nil
	}

	bundleInputs, composeWarnings, composeErr := composeLaunchBundleInputs(
		ctx, client, sshDeployer, rt,
		sourceProjectID, input.ProductionProjectName,
		resolved, gateResult.Checks,
		bundleProjectEnvsFromSource(sourceEnvs),
		input.KeepNonHA,
		managedDepsExclusions(input.ManagedDeps),
		input.RuntimeScaling,
		bundle.VariantLaunchNew,
	)
	bundleInputs.CorePackage = input.CorePackage
	bundleInputs.Location = input.Region
	bundleInputs.LaunchID = launchID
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
			"Launch bundle input composition failed: "+composeErr.Error()), nil, nil
	}

	// Bundle composition — uses ops.BuildLaunchBundle (Phase C).
	launchBundle, err := ops.BuildLaunchBundle(bundleInputs, classifications)
	if err != nil {
		_ = appendAuditLog(stateDir, launchAuditEntry{
			LaunchID:          launchID,
			Action:            "publish-rejected",
			SourceProjectID:   sourceProjectID,
			TargetProjectName: input.ProductionProjectName,
			Result:            "failure",
			ErrorMessage:      "bundle compose: " + err.Error(),
		})
		blocker := bundleComposeBlocker(err)
		return launchFailedResponse(corpus, blocker.Category, blocker.ID, blocker.Message), nil, nil
	}
	launchBundle.Warnings = append(launchBundle.Warnings, composeWarnings...)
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
			fmt.Sprintf("Import yaml schema validation failed: %v", launchBundle.Errors)), nil, nil
	}

	// Delegated-path token acquisition (token-delegation spec §4.4): runs
	// ONLY when no explicit launchKey was supplied — D-5 keeps the
	// explicit-launchKey path (admin already constructed at the function
	// head) at zero delegation API calls. Positioned immediately before
	// staging, AFTER every refusal gate above (D-3): a successful mint
	// burns the one-time delegation even on a later failure, so it must
	// be the LAST thing that can still legitimately refuse the launch.
	launchToken := input.LaunchKey
	mintedName := ""
	if launchToken == "" {
		resolvedToken, resolvedMintedName, delegatedResp := resolveDelegatedLaunchToken(
			ctx, client, sourceProjectID, corpus, input, stateDir, launchID, primaryRuntime,
			sourceEnvs, launchBundle, bundleInputs, resolved, rt,
		)
		if delegatedResp != nil {
			return delegatedResp, nil, nil
		}
		launchToken = resolvedToken
		mintedName = resolvedMintedName

		var adminErr error
		admin, adminErr = newLaunchAdmin(ctx, client, nil, launchToken, apiHost)
		if adminErr != nil {
			if mintedName == "" {
				// Staged-retry path: launchToken came from a PRIOR
				// attempt's already-staged secret (the staged-token-first
				// branch of resolveDelegatedLaunchToken), not a mint THIS
				// call performed — nothing was consumed here, so the D-7
				// consumed-delegation narrative (which names a just-minted
				// token) would misrepresent what happened. Likely cause:
				// the staged token was revoked or regenerated in the
				// dashboard since the prior attempt staged it. No state
				// write needed — the existing state (failed / stale
				// launching, both already retry-eligible per the resume
				// gate) is untouched by this call.
				_ = appendAuditLog(stateDir, launchAuditEntry{
					LaunchID:          launchID,
					Action:            "publish-rejected",
					SourceProjectID:   sourceProjectID,
					TargetProjectName: input.ProductionProjectName,
					Result:            "failure",
					ErrorMessage:      "staged launch token rejected constructing launch-window client",
				})
				return launchFailedResponse(corpus, topology.BlockerCategoryAuth, "staged-token-rejected",
					fmt.Sprintf(
						"The staged launch token from a prior attempt was rejected while constructing the launch-window client: %v. "+
							"It was likely revoked or regenerated in the Zerops dashboard since it was staged. "+
							"If a token named %q still exists there, regenerate it and re-call this workflow with launchKey=<the regenerated value>; "+
							"or run action=\"reset\" workflow=\"launch-production\" to clear the stale staged secret and start over.",
						adminErr, delegatedTokenName(input.ProductionProjectName)),
				), nil, nil
			}
			// Minted path: the platform accepted the mint but the admin
			// client rejects the value — D-7 consumed-delegation narrative
			// applies (NOT the generic launchFailedAuthResponse, which
			// assumes a user-held token the user can just fix).
			abortDelegatedMint(stateDir, launchID, sourceProjectID, input.ProductionProjectName,
				"delegated admin client construction failed", mintedName, stagedToken{})
			_ = appendAuditLog(stateDir, launchAuditEntry{
				LaunchID:          launchID,
				Action:            "publish-rejected",
				SourceProjectID:   sourceProjectID,
				TargetProjectName: input.ProductionProjectName,
				Result:            "failure",
				ErrorMessage:      "delegated admin client construction failed",
			})
			return launchFailedResponse(corpus, topology.BlockerCategoryAuth, "delegation-consumed",
				delegationConsumedNarrative(mintedName, fmt.Sprintf("constructing the launch-window client from the minted token failed: %v", adminErr))), nil, nil
		}
		defer admin.Close()
	}

	// Stage the launch token as the single working copy BEFORE the
	// irreversible create (single-token lifecycle T1): every later
	// launch-window operation reads the staged secret instead of
	// re-asking for the value, and the prodCD conveyance reads it over
	// ssh. A staging failure aborts here. On the explicit-key path
	// (mintedName == "") nothing was created — the same launchKey can be
	// re-supplied. On the delegated path (mintedName != "") the
	// delegation was ALREADY consumed by the mint above — the message
	// carries the D-7 consumed-delegation narrative instead (see
	// launchTokenStageFailedMessage). The token is staged on the runtime the
	// launch promotes — for a part keyed by its dev pool on zcp's own
	// service, never the pool or the stage, which run code a lease deploys
	// (§10 P-LP-17).
	runtimeHost := launchRuntimeHost(primaryRuntime)
	stagedOn := launchTokenHost(primaryRuntime, rt)
	if stageErr := stageLaunchToken(ctx, client, sourceProjectID, stagedOn, launchToken); stageErr != nil {
		_ = appendAuditLog(stateDir, launchAuditEntry{
			LaunchID:          launchID,
			Action:            "publish-rejected",
			SourceProjectID:   sourceProjectID,
			TargetProjectName: input.ProductionProjectName,
			Result:            "failure",
			ErrorMessage:      "stage launch token: " + stageErr.Error(),
		})
		if mintedName != "" {
			abortDelegatedMint(stateDir, launchID, sourceProjectID, input.ProductionProjectName,
				"staging the delegated token was not confirmed", mintedName, stagedToken{runtime: runtimeHost, on: stagedOn})
		}
		return launchFailedResponse(corpus, topology.BlockerCategoryOther,
			"launch-token-stage-failed",
			launchTokenStageFailedMessage(stageErr, stagedOn, mintedName)), nil, nil
	}

	// Persist initial state pre-mutation — if CreateAndImport panics or
	// the process dies before completion, the state file shows the
	// attempt and the source-snapshot for forensics. Records the first
	// promoted runtime's push hostname + gate-validated RepoURL for
	// forensic correlation; multi-runtime SourceRepoURL is captured in
	// SourceSnapshot via the composer's digest.
	primaryRepoURL := ""
	if len(gateResult.Checks) > 0 && gateResult.Checks[0] != nil {
		primaryRepoURL = gateResult.Checks[0].MetaRemoteURL
	}
	state := &launchState{
		LaunchID:              launchID,
		SourceProjectID:       sourceProjectID,
		SourceRepoURL:         primaryRepoURL,
		TargetProjectName:     input.ProductionProjectName,
		TargetServiceHostname: runtimeHost,
		TokenStagedOn:         tokenStagedOnField(runtimeHost, stagedOn),
		SourceSnapshot:        launchBundle.SourceSnapshot,
		Classifications:       classifications,
		Status:                topology.LaunchStatusLaunching,
		TokenAcquisition:      stringIf(mintedName != "", tokenAcquisitionDelegated),
		MintedTokenName:       mintedName,
		CreateSent:            true,
		// Persist the prod-side runtime identities (one per promoted
		// runtime) so the pipeline check matches imported services by
		// prod hostname, and a resume can re-run the check (LAUNCH-1).
		RuntimeProds: runtimeProdsFromBundleInputs(bundleInputs),
	}
	// Written before the create goes out, or nothing is created: a call that
	// ends from here on leaves CreateSent behind, and the next call reads the
	// launch's project before creating anything (readEndedLaunch).
	if err := writeLaunchState(stateDir, state); err != nil {
		_ = appendAuditLog(stateDir, launchAuditEntry{
			LaunchID:          launchID,
			Action:            "publish-rejected",
			SourceProjectID:   sourceProjectID,
			TargetProjectName: input.ProductionProjectName,
			Result:            "failure",
			ErrorMessage:      "write launch state before the create: " + err.Error(),
		})
		return launchFailedResponse(corpus, topology.BlockerCategoryOther,
			"launch-state-write-failed",
			fmt.Sprintf("Recording the launch before creating the production project failed: %v. Nothing was created; the launch token stays staged — re-call once the state directory is writable.", err)), nil, nil
	}

	// Mutation: CreateAndImportProject. This is the irreversible step.
	result, err := admin.CreateAndImportProject(ctx, launchBundle.ImportYAML)
	if err != nil && !createRefused(err) {
		// Unanswered: the project may exist. The launch stays `launching`, and
		// the next call reads its handle (readEndedLaunch) before creating
		// anything.
		state.LastError = "Zerops did not answer whether it created the production project: " + formatPlatformErrorForAudit(err)
		_ = writeLaunchState(stateDir, state)
		_ = appendAuditLog(stateDir, launchAuditEntry{
			LaunchID:          launchID,
			Action:            "create-and-import",
			SourceProjectID:   sourceProjectID,
			TargetProjectName: input.ProductionProjectName,
			SourceCommitSHA:   launchBundle.SourceSnapshot.GitCommitSHA,
			SourceYAMLSHA256:  launchBundle.SourceSnapshot.ZeropsYAMLSHA256,
			Classifications:   classifications,
			HAOptOut:          input.KeepNonHA,
			Result:            launchAuditUnknown,
			ErrorMessage:      state.LastError,
		})
		return convertError(platform.NewPlatformError(
			platform.ErrAPIError,
			fmt.Sprintf("Zerops did not answer whether it created the production project %q: %s", input.ProductionProjectName, formatPlatformErrorForAudit(err)),
			"Re-call the same publish: it first looks the project up by its name, records it if Zerops made it, and launches again only if it did not.",
		), WithRecoveryStatus()), nil, nil
	}
	if err != nil {
		state.Status = topology.LaunchStatusFailed
		state.LastError = formatPlatformErrorForAudit(err)
		_ = writeLaunchState(stateDir, state)
		_ = appendAuditLog(stateDir, launchAuditEntry{
			LaunchID:          launchID,
			Action:            "create-and-import",
			SourceProjectID:   sourceProjectID,
			TargetProjectName: input.ProductionProjectName,
			SourceCommitSHA:   launchBundle.SourceSnapshot.GitCommitSHA,
			SourceYAMLSHA256:  launchBundle.SourceSnapshot.ZeropsYAMLSHA256,
			Classifications:   classifications,
			HAOptOut:          input.KeepNonHA,
			Result:            "failure",
			ErrorMessage:      formatPlatformErrorForAudit(err),
		})
		// Fallback category=Other so the blocker doesn't mislead the
		// agent into a token-regeneration loop when the actual cause is
		// schema validation, project-name collision, or rate limiting.
		// launchFailedFromPlatformError will override with a derived
		// category when pe.Code is in the typed-mapping table.
		return launchFailedFromPlatformError(corpus, err,
			topology.BlockerCategoryOther,
			"create-import-failed",
			"CreateAndImportProject failed: %v"), nil, nil
	}

	// Success — the project is the launch's handle: recorded before the next
	// call to Zerops, so a call that ends from here on leaves it behind.
	state.TargetProjectID = result.ProjectID
	_ = writeLaunchState(stateDir, state)

	// Grant launching clientUser ADMIN on the new project. For the
	// canonical INTEGRATION token this ALWAYS fails ("Insufficient
	// permissions" — integration tokens cannot manage roles,
	// live-verified 2026-06-11) and that is FINE: the token holds
	// creator access to projects it creates, which carries every
	// launch-window read/mutation (prod-ops listed the new project's
	// services through the same token in the live lifecycle e2e). The
	// grant serves a token that may manage roles; failure is
	// non-fatal and the warning names the expected shape.
	if err := admin.GrantSelfRole(ctx, result.ProjectID, "ADMIN"); err != nil {
		launchBundle.Warnings = append(launchBundle.Warnings,
			fmt.Sprintf("grant self ADMIN role on %s: %v (expected for integration tokens — role management is forbidden there; creator access carries the launch-window operations, prod-ops verifies)", result.ProjectID, err))
	}
	// Persist the accumulated bundle warnings (compose notes, unreferenced
	// managed deps, grant-role/state-write fallbacks) so the launched and
	// resume responses surface them instead of dropping them.
	state.Warnings = launchBundle.Warnings
	state.ImportedServices = make([]importedServiceEntry, 0, len(result.ServiceStacks))
	for _, s := range result.ServiceStacks {
		entry := importedServiceEntry{
			ID:   s.ID,
			Name: s.Name,
		}
		for _, p := range s.Processes {
			entry.ProcessIDs = append(entry.ProcessIDs, p.ID)
		}
		state.ImportedServices = append(state.ImportedServices, entry)
	}
	_ = writeLaunchState(stateDir, state) // pre-finalize snapshot for resume

	// Shared post-import tail: poll → pipeline check. Same helper the existing-project path uses (LAUNCH-2 parity).
	outcome, seen := finalizeImportedRuntimes(ctx, admin, admin, state, pipelineCheckInputs{
		SkipPipelineSetup: input.SkipPipelineSetup.Bool(),
		TagRegexOverride:  input.PipelineTagRegex,
		Runtimes:          state.RuntimeProds,
	})
	_ = writeLaunchState(stateDir, state)

	_ = appendAuditLog(stateDir, launchAuditEntry{
		LaunchID:          launchID,
		Action:            "create-and-import",
		SourceProjectID:   sourceProjectID,
		TargetProjectID:   result.ProjectID,
		TargetProjectName: result.ProjectName,
		SourceCommitSHA:   launchBundle.SourceSnapshot.GitCommitSHA,
		SourceYAMLSHA256:  launchBundle.SourceSnapshot.ZeropsYAMLSHA256,
		Classifications:   classifications,
		HAOptOut:          input.KeepNonHA,
		Result:            launchOutcomeResult(outcome),
		ErrorMessage:      stringIf(outcome == launchFinalizePollFailed, state.LastError),
	})

	switch outcome {
	case launchFinalizePollFailed:
		_ = corpus // launchFirstDeployFailedResponse is corpus-independent
		return launchFirstDeployFailedResponse(state, result.ProjectID), nil, nil
	case launchFinalizeUnconfirmed:
		// The project and its services exist either way: the back-reference
		// says so, and is idempotent for the publish that confirms them.
		recordProdLaunchBackRefs(stateDir, state, resolved)
		return launchUnconfirmedResponse(state, seen), nil, nil
	case launchFinalizeLaunched:
		recordProdLaunchBackRefs(stateDir, state, resolved)
		return launchLaunchedResponse(corpus, state, stateDir), nil, nil
	}
	// Unreachable: launchFinalizeOutcome is exhaustively handled above.
	return launchLaunchedResponse(corpus, state, stateDir), nil, nil
}

// recordProdLaunchBackRefs writes the post-launch back-reference onto
// every promoted runtime's source meta (F4 ledger completion): the prod
// project ID/name + prod hostname + launch time, append-if-new keyed on
// (ProdProjectID, ProdHostname), plus the ProdSetupName identity the
// promotion used. Develop-side surfaces read it to say "this stage feeds
// production X"; a later session (or another operator) at least knows
// the production project exists. Non-fatal best-effort — the launch
// already succeeded; a meta-write failure must not fail the response.
func recordProdLaunchBackRefs(stateDir string, state *launchState, runtimes []resolvedLaunchRuntime) {
	if state == nil || state.TargetProjectID == "" {
		return
	}
	launchedAt := time.Now().UTC().Format(time.RFC3339)
	for _, r := range runtimes {
		ref := workflow.ProdLaunchRef{
			ProdProjectID:   state.TargetProjectID,
			ProdProjectName: state.TargetProjectName,
			ProdHostname:    r.ProdHostname,
			LaunchedAt:      launchedAt,
		}
		setup := r.SetupName
		_ = workflow.UpdateServiceMeta(stateDir, r.PushHostname, func(m *workflow.ServiceMeta) error {
			for _, existing := range m.ProdLaunches {
				if existing.ProdProjectID == ref.ProdProjectID && existing.ProdHostname == ref.ProdHostname {
					return nil // already recorded — idempotent resume
				}
			}
			m.ProdLaunches = append(m.ProdLaunches, ref)
			if setup != "" {
				m.ProdSetupName = setup
			}
			return nil
		})
	}
}

// launchFollowSeen is what one follow of a launch's imported processes saw:
// each process seen to end, and each one still running when the follow
// stopped (ops.StillRunningError). Nothing of it is stored: a later publish
// follows the recorded ProcessIDs again.
type launchFollowSeen struct {
	Ended       []string // "<process id> (<service>)"
	Running     []string // process ids
	RunningSaid []string // "<service>: <the follow's words>"
}

// pollImportedServices follows every recorded service-stack process to
// its end. Any FAILED process surfaces as an error with the offending
// process ID + reason. A follow that stopped while a process may still run
// is no failure and no success: the process is returned as running, and the
// launch is not confirmed yet.
//
// Uses ops.PollProcess via the ProcessGetter interface — same poll
// machinery as deploy_ssh / deploy_local / scale / manage, including
// the "no progress notification before response" race-avoidance pattern.
// Launch passes nil onProgress because the launch workflow returns a
// summary response per call, not interactive progress.
func pollImportedServices(ctx context.Context, admin ops.ProcessGetter, state *launchState) (launchFollowSeen, error) {
	var seen launchFollowSeen
	for _, svc := range state.ImportedServices {
		for _, pid := range svc.ProcessIDs {
			proc, err := ops.FollowProcess(ctx, admin, pid, nil)
			var running *ops.StillRunningError
			if errors.As(err, &running) {
				seen.Running = append(seen.Running, pid)
				seen.RunningSaid = append(seen.RunningSaid, fmt.Sprintf("%s: %v", svc.Name, running))
				continue
			}
			if err != nil {
				return seen, fmt.Errorf("poll process %s (service %s): %w", pid, svc.Name, err)
			}
			if proc == nil {
				continue
			}
			// Treat non-FINISHED terminal statuses as failure. Reuse
			// the export workflow's terminal-status semantics: FAILED,
			// CANCELED, etc. all mean "did not succeed".
			if !isProcessSuccess(proc) {
				reason := proc.Status
				if proc.FailReason != nil {
					reason = *proc.FailReason
				}
				return seen, fmt.Errorf("service %s: process %s terminal status %s (%s)", svc.Name, pid, proc.Status, reason)
			}
			seen.Ended = append(seen.Ended, fmt.Sprintf("%s (%s)", pid, svc.Name))
		}
	}
	return seen, nil
}

// isProcessSuccess reports whether the process finished (ops.ProcessOutcome).
func isProcessSuccess(proc *platform.Process) bool {
	return ops.ProcessOutcomeOf(proc.Status) == ops.ProcessFinished
}

// launchFinalizeOutcome classifies the result of the shared post-import
// tail so each mutation path renders the right response + audit.
type launchFinalizeOutcome int

const (
	launchFinalizeLaunched    launchFinalizeOutcome = iota // all services imported + deployed
	launchFinalizePollFailed                               // import OK but a build/start process failed
	launchFinalizeUnconfirmed                              // a process was not seen to end: still launching
)

// launchAuditUnknown is the audit Result of a write whose outcome is not
// known: Zerops may or may not have done it.
const launchAuditUnknown = "unknown"

// launchOutcomeResult is the audit Result of a finalize outcome: a launch
// with a process not seen to end is neither success nor failure.
func launchOutcomeResult(outcome launchFinalizeOutcome) string {
	switch outcome {
	case launchFinalizeLaunched:
		return "success"
	case launchFinalizeUnconfirmed:
		return launchAuditUnknown
	case launchFinalizePollFailed:
	}
	return "failure"
}

// finalizeImportedRuntimes runs the post-import tail shared by the new-
// and existing-project mutation paths. LAUNCH-2: the existing-project
// path used to skip this entirely — set Launched + audit success and never
// poll the build/start processes. It polls every imported process to
// terminal (a refused service ends its import process FAILED), and (on success) runs the per-runtime pipeline-config check.
// Mutates state.Status / state.LastError / state.PipelineConfigurations;
// the caller persists state, writes the audit entry (Result derived from
// the outcome), and selects the response.
func finalizeImportedRuntimes(
	ctx context.Context,
	prober ops.ProcessGetter,
	integ pipelineIntegrationReader,
	state *launchState,
	pipelineInputs pipelineCheckInputs,
) (launchFinalizeOutcome, launchFollowSeen) {
	state.Status = topology.LaunchStatusLaunching
	seen, err := pollImportedServices(ctx, prober, state)
	if err != nil {
		state.Status = topology.LaunchStatusFailed
		state.LastError = formatPlatformErrorForAudit(err)
		return launchFinalizePollFailed, seen
	}
	// Launched is set only when every process was seen to end; one still
	// running keeps the launch at launching, and a later publish follows
	// the recorded processes again.
	if len(seen.Running) > 0 {
		return launchFinalizeUnconfirmed, seen
	}
	state.Status = topology.LaunchStatusConfiguringPipeline
	executeLaunchPipelineCheck(ctx, integ, state, pipelineInputs)
	state.Status = topology.LaunchStatusLaunched
	return launchFinalizeLaunched, seen
}

// readAndValidateSourceState runs source-control gate before the
// mutation pipeline:
//  1. Require targetService input (runtime hostname).
//  2. Call readSourceState (SSH/local FS env-aware).
//  3. Validate source zerops.yaml present + contains `setup: prod` block.
//  4. Validate git remote configured.
//
// Each failure path appends an audit log entry and returns a blocker
// response. On success returns the populated LaunchSourceState + nil
// blocker. The middle bool is transientReadFailure: true ONLY when the
// source READ itself failed (transport/SSH outage), false for the
// deterministic prerequisites (missing setup:prod block, missing
// zerops.yaml, unconfigured remote). The ready-to-launch soft-read
// tolerates the transient case (resilience) but surfaces the
// deterministic ones before the launch token is acquired (B6).
//
// Pulled out of executeLaunchMutation to keep that function under
// maintainability-index threshold; the call sites are otherwise
// straight-line.
//
// writeAudit selects whether failure paths persist a `publish-rejected`
// entry to launch-audit-log.json. Mutation callers (executeLaunchMutation,
// executeExistingProjectMutation) pass true — every refusal is a real
// publish attempt that operators want logged. The ready-to-launch
// baseline probe (workflow_launch_production.go:193) passes false; it
// runs on every poll regardless of publish intent, and persisting an
// audit entry per poll would spam the log with refusals the user never
// authored (bug_008).
func readAndValidateSourceState(
	ctx context.Context,
	client platform.Client,
	sshDeployer ops.SSHDeployer,
	rt runtime.Info,
	corpus []workflow.KnowledgeAtom,
	input WorkflowInput,
	sourceProjectID string,
	stateDir string,
	launchID string,
	writeAudit bool,
) (*LaunchSourceState, bool, *mcp.CallToolResult) {
	auditFail := func(reason string) {
		if !writeAudit {
			return
		}
		_ = appendAuditLog(stateDir, launchAuditEntry{
			LaunchID:          launchID,
			Action:            "publish-rejected",
			SourceProjectID:   sourceProjectID,
			TargetProjectName: input.ProductionProjectName,
			Result:            "failure",
			ErrorMessage:      reason,
		})
	}

	if input.TargetService == "" {
		auditFail("TargetService (runtime hostname) required for launch publish")
		return nil, false, launchSourceControlBlockerResponse(corpus,
			"TargetService input required — launch needs the source-runtime hostname. Pass targetService=<hostname> from the source project.",
		)
	}

	// Every promoted runtime is read and checked with the setup it promotes,
	// resolved once by resolveLaunchRuntimes (its per-promotable override
	// included) — the setup the composer builds production with.
	var first *LaunchSourceState
	for _, r := range resolveLaunchRuntimes(stateDir, input) {
		source, transient, blocker := readAndValidateRuntimeSource(ctx, client, sshDeployer, rt, corpus, sourceProjectID, stateDir, r, auditFail)
		if blocker != nil {
			return nil, transient, blocker
		}
		if first == nil {
			first = source
		}
	}
	return first, false, nil
}

// readAndValidateRuntimeSource reads one promoted runtime's source and checks
// the prerequisites its launch needs: a zerops.yaml carrying the setup the
// runtime promotes, and a git remote. A part whose pair is keyed by its dev
// pool is read from its origin and its stage, never the pool (§10 P-LP-17,
// P-LP-20).
func readAndValidateRuntimeSource(
	ctx context.Context,
	client platform.Client,
	sshDeployer ops.SSHDeployer,
	rt runtime.Info,
	corpus []workflow.KnowledgeAtom,
	sourceProjectID string,
	stateDir string,
	r resolvedLaunchRuntime,
	auditFail func(string),
) (*LaunchSourceState, bool, *mcp.CallToolResult) {
	var source *LaunchSourceState
	var err error
	if meta, _ := workflow.FindServiceMeta(stateDir, r.ChoiceHostname); r.DevIsPool && meta != nil {
		source, err = readPoolPartSourceState(ctx, client, rt, sourceProjectID, meta, r.ChoiceHostname)
	} else {
		source, err = readSourceState(ctx, client, sshDeployer, rt, sourceProjectID, launchRuntimeHost(r), "")
	}
	if err != nil {
		auditFail("read source state: " + err.Error())
		// transientReadFailure=true: a transport/read failure (SSH outage,
		// unreachable repo) is non-deterministic — the soft-read at
		// ready-to-launch tolerates it (resilience), unlike the deterministic
		// missing-setup/yaml prerequisites below.
		return nil, true, convertError(err, WithRecoveryStatus())
	}
	if strings.TrimSpace(source.ZeropsYAMLBody) == "" {
		auditFail("source zerops.yaml missing")
		return nil, false, launchSourceControlBlockerResponse(corpus,
			"Source zerops.yaml is missing — write it (with the production setup block), commit, push, then re-call the launch workflow.",
		)
	}
	wantSetup := r.SetupName
	if !hasSetupNamed(source.ZeropsYAMLBody, wantSetup) {
		availableNames, _ := listSetupNames(source.ZeropsYAMLBody)
		auditFail(fmt.Sprintf("%s: source zerops.yaml lacks `setup: %s` block (found: %s)", r.PushHostname, wantSetup, strings.Join(availableNames, ", ")))
		// Item #6: derive a concrete proposed block from the source's
		// existing dev/stage setup. Agent applies + tweaks instead of
		// guessing from a generic template. Falls back to the generic
		// message if derivation fails (malformed yaml, no template).
		proposed, framed, derr := deriveProdSetupBlock(source.ZeropsYAMLBody, wantSetup)
		if derr != nil {
			return nil, false, launchSourceControlBlockerResponse(corpus,
				r.PushHostname+": "+prodSetupMissingGenericMessage(wantSetup, availableNames),
			)
		}
		return nil, false, launchSourceControlBlockerResponse(corpus,
			r.PushHostname+": "+prodSetupGuidanceWithBlock(wantSetup, availableNames, proposed, framed),
		)
	}
	if source.RepoURL == "" {
		auditFail("source git remote not configured")
		return nil, false, launchSourceControlBlockerResponse(corpus,
			"Source git remote `origin` is empty — configure git remote (see zerops_workflow action=\"git-push-setup\"), then re-call the launch workflow.",
		)
	}
	return source, false, nil
}

// boolStr returns t when cond, f otherwise.
func boolStr(cond bool, t, f string) string {
	if cond {
		return t
	}
	return f
}

// stringIf returns s when cond, "" otherwise.
func stringIf(cond bool, s string) string {
	if cond {
		return s
	}
	return ""
}

// launchProductionResponse is the wire shape returned by every status of
// the launch-production workflow.
//
// Top-level status drives agent dispatch; blockers[] + checks[] carry
// structured per-status detail per plan v2 §8.1 design.
//
// LaunchKey intentionally absent — P-LP-1 invariant. No field on this
// struct or its members carries the key.
type launchProductionResponse struct {
	Workflow string                          `json:"workflow"`
	Status   topology.LaunchProductionStatus `json:"status"`
	Phase    workflow.Phase                  `json:"phase"`
	Guidance string                          `json:"guidance"`
	Blockers []topology.Blocker              `json:"blockers,omitempty"`
	Inputs   *launchInputsEcho               `json:"inputs,omitempty"`
	// AvailableRegions is the live region menu (import schema
	// project.location enum) — attached on scope-prompt so the agent
	// offers the user the REAL choice set instead of a hardcoded subset.
	AvailableRegions []string `json:"availableRegions,omitempty"`
	// ReadinessChecks carries the prod-readiness rubric on ready-to-launch
	// (informed consent: the user sees what will be created BEFORE being
	// asked to mint the irreversible launchKey).
	ReadinessChecks []readinessCheck `json:"readinessChecks,omitempty"`
	// BundlePreview is the compact what-will-be-created summary on
	// ready-to-launch. Deliberately NOT the full import yaml (response-size
	// discipline) — services + tiers + env counts + warnings.
	BundlePreview *launchBundlePreview `json:"bundlePreview,omitempty"`
	// ProdCD carries the tag→prod Actions track when the source declared
	// integration=actions (spec-git-delivery-target FP-5).
	ProdCD map[string]any `json:"prodCd,omitempty"`
	// FirstRelease is the pipeline-first truth block on the launched
	// response: runtimes are ACTIVE with EMPTY containers
	// (startWithoutCode); the app arrives with the first release.
	FirstRelease *launchFirstReleaseBlock `json:"firstRelease,omitempty"`
	// StageRecommendation is the no-stage consent block on scope-prompt
	// (gap plan P1.2): recommend-create-stage-first with the prefilled
	// expansion call + the proceed-with-ack alternative.
	StageRecommendation map[string]any `json:"stageRecommendation,omitempty"`
	// CredentialsRequired is the typed wait-for-user ask block attached
	// when a blocker chains into a credential-bearing call (LP-2).
	CredentialsRequired []launchCredentialAsk `json:"credentialsRequired,omitempty"`
	// PipelineSummary is the per-runtime CD observation on the launched/
	// resume responses (F43/J3): configured | not-configured | skipped,
	// derived from state.PipelineConfigurations. Sorted by hostname.
	PipelineSummary []launchPipelineSummaryEntry `json:"pipelineSummary,omitempty"`
	// ProductionProjectID is the launch's production project, made by zcp or
	// given to the launch, on every answer of a launch that has one.
	ProductionProjectID string `json:"productionProjectId,omitempty"`
	// Classifications is the classify-prompt review table — emitted when
	// status is classify-prompt. Per-env rows omit values per P-LP-5.
	Classifications []launchClassifyRow `json:"classifications,omitempty"`
	// SourceContext carries discovery hints about the source dev/stage
	// project: derived production-project name, available runtimes,
	// suggested runtime when source has exactly one. Best-effort —
	// populated on scope/classify/ready responses when source discovery
	// succeeded. The agent SHOULD apply `suggestedTargetName` and
	// `promotionHeadline` rather than ask the user when populated.
	SourceContext *launchSourceContext `json:"sourceContext,omitempty"`
	// ImportedServices lists each imported service with its process IDs, so
	// the agent sees which services a failed first deploy left behind.
	ImportedServices []importedServiceEntry `json:"importedServices,omitempty"`
	// Warnings surfaces non-fatal launch-time advisories from bundle
	// composition (e.g. a promoted managed dep no runtime references via
	// ${host_*}, which is unreachable under the default service isolation).
	// Carried from launchState.Warnings so the success/resume responses
	// don't silently drop them.
	Warnings []string `json:"warnings,omitempty"`
	// DelegatedLaunch advertises whether the token's platform delegation
	// (token-delegation spec §4.3) is available to mint a launch token
	// without asking the user for one. Attached on the new-project
	// ready-to-launch response only — a fresh ListOwnTokenDelegations
	// read at decision time (D-1); never persisted, never inferred.
	DelegatedLaunch *delegatedLaunchAvailability `json:"delegatedLaunch,omitempty"`
}

// launchInputsEcho echoes the scope inputs the workflow saw on the call,
// for agent forensics. Excludes LaunchKey unconditionally. ConfirmLaunch
// is not a secret (see echoInputs) so it echoes alongside the rest.
type launchInputsEcho struct {
	ProductionProjectName string   `json:"productionProjectName,omitempty"`
	Region                string   `json:"region,omitempty"`
	KeepNonHA             []string `json:"keepNonHa,omitempty"`
	ConfirmLaunch         bool     `json:"confirmLaunch,omitempty"`
}

// launchClassifyRow is one row of the classify-prompt review table.
// Mirrors export's classify-prompt row shape but explicitly omits raw
// values — agent fetches them separately via zerops_discover and
// re-calls with the populated EnvClassifications.
//
// SuggestedBucket + Rationale carry server-computed hints derived from
// the env key NAME only (never the value, per the no-leak invariant):
// envclass.ClassifyProjectEnv supplies the credentialPattern-vs-default
// bias; topology.IsClassifyInfrastructure overrides for ZCP control-
// plane keys that always bucket as infrastructure. The agent treats
// these as a starting point — the four-bucket atom guidance applies
// when the agent overrides.
type launchClassifyRow struct {
	Key             string                        `json:"key"`
	CurrentBucket   topology.SecretClassification `json:"currentBucket"`
	SuggestedBucket topology.SecretClassification `json:"suggestedBucket,omitempty"`
	Rationale       string                        `json:"rationale,omitempty"`
}

// missingScopeFields returns the names of scope fields that are still
// missing. Empty result = scope complete enough to advance.
//
// Surfaces TargetService here (not late in executeLaunchMutation) so
// the scope-prompt response carries the agent the full picture in one
// pass. sourceContext is read-only: when it carries a PromotionHeadline
// the agent can fill TargetService on the next call without prompting
// the user (single-runtime case); the field is still listed missing so
// the agent acts on the suggestion rather than silently defaulting.
func missingScopeFields(input WorkflowInput, _ *launchSourceContext) []string {
	var missing []string
	if input.ProductionProjectName == "" {
		missing = append(missing, "productionProjectName")
	}
	// Accept either a single targetService OR a Promotables[] list
	// (multi-runtime launch). Only flag the field missing when BOTH are
	// absent (LAUNCH-3/4: a Promotables-only call is a valid scope).
	if input.TargetService == "" && len(input.Promotables) == 0 {
		missing = append(missing, "targetService")
	}
	// Region defaults to eu-central at compose-time if empty — don't
	// require it from the agent.
	return missing
}

// launchScopePromptResponse builds the scope-prompt response.
// SourceContext (when populated) gives the agent the suggested
// productionProjectName + suggested runtime — agent applies without
// asking the user when single-runtime, asks the user when multi-runtime.
func launchScopePromptResponse(corpus []workflow.KnowledgeAtom, input WorkflowInput, missing []string, sourceCtx *launchSourceContext, availableRegions []string) *mcp.CallToolResult {
	guidance := atomBody(corpus, "launch-scope-prompt")
	if guidance == "" {
		// Fallback when corpus load left the atom out — shouldn't happen
		// in practice, but better than a silent empty response.
		guidance = "Provide productionProjectName + targetService (runtime hostname). Region defaults to eu-central. Use sourceContext.suggestedTargetName + sourceContext.promotionHeadline when populated."
	}

	blockers := make([]topology.Blocker, 0, len(missing))
	for _, name := range missing {
		blockers = append(blockers, topology.Blocker{
			ID:       "scope-missing-" + name,
			Severity: topology.BlockerSeverityBlock,
			Category: topology.BlockerCategoryScope,
			Message:  fmt.Sprintf("workflow input %q required to advance to classify-prompt", name),
		})
	}

	return jsonResult(launchProductionResponse{
		Workflow:            workflowLaunchProduction,
		Status:              topology.LaunchStatusScopePrompt,
		Phase:               workflow.PhaseLaunchProductionActive,
		Guidance:            guidance,
		Blockers:            blockers,
		Inputs:              echoInputs(input),
		SourceContext:       sourceCtx,
		AvailableRegions:    availableRegions,
		StageRecommendation: stageRecommendationBlock(input, sourceCtx),
	})
}

// stageRecommendationBlock surfaces the no-stage consent question: when
// the chosen (or only) runtime has no stage half, recommend creating one —
// the stage half is the structurally safe topology (its push source is
// never CI-replaced, and its verified setup becomes the promotion basis).
// Dismissible: choices carry the stage-first call AND the proceed-with-ack
// re-call; the ack (skipStageRecommendation) self-extinguishes the block.
//
// A simple runtime is expanded on
// the classic bootstrap route, which validates the plan without the live
// service list and so may name a stage half that does not exist yet —
// bootstrap creates it (the adopt route refuses an isExisting target whose
// stage is not live). A laptop with no stage linked gets no recommendation:
// the source-control gate refuses it (unlinkedLocalBlocker).
func stageRecommendationBlock(input WorkflowInput, sourceCtx *launchSourceContext) map[string]any {
	if input.SkipStageRecommendation.Bool() || sourceCtx == nil {
		return nil
	}
	// Resolve the runtime the launch is about: explicit targetService, or
	// the single available runtime.
	var choice *runtimeChoice
	for i := range sourceCtx.AvailableRuntimes {
		rt := &sourceCtx.AvailableRuntimes[i]
		if input.TargetService != "" && (rt.Hostname == input.TargetService || rt.DevHostname == input.TargetService) {
			choice = rt
			break
		}
	}
	if choice == nil && len(sourceCtx.AvailableRuntimes) == 1 {
		choice = &sourceCtx.AvailableRuntimes[0]
	}
	if choice == nil {
		return nil
	}
	// Pairs already have the verified-stage basis; only no-stage
	// push-capable shapes get the recommendation.
	var stageFirstArgs map[string]string
	var stageFirstNote string
	switch choice.Mode {
	case string(topology.PlanModeSimple):
		stageFirstArgs = map[string]string{"action": "start", "workflow": "bootstrap", "route": "classic"}
		stageFirstNote = fmt.Sprintf("Plan target: devHostname %q, isExisting=true, bootstrapMode=\"standard\" and a new stageHostname, which bootstrap creates (see the develop-mode-expansion atom). Then develop → push → verify on stage, and re-enter launch.", choice.Hostname)
	default:
		return nil
	}
	return map[string]any{
		"recommendation": fmt.Sprintf("Runtime %q has NO stage half — production would promote the live development service directly. Recommended: create a stage half first, verify the app there, and promote from that verified basis. Ask the user.", choice.Hostname),
		"why":            "A stage half is the structurally safe promotion basis: its push source is never replaced by CI builds, the stage setup is the validated last-known-good the production setup derives from, and verify evidence accumulates on a runtime that mirrors production.",
		"choices": []map[string]any{
			{
				"label": "create stage first (recommended)",
				"call": map[string]any{
					"tool": "zerops_workflow",
					"args": stageFirstArgs,
				},
				"note": stageFirstNote,
			},
			{
				"label": "proceed with direct promotion",
				"call": map[string]any{
					"tool": "zerops_workflow",
					"args": map[string]string{"action": "start", "workflow": "launch-production", "skipStageRecommendation": "true"},
				},
				"note": "Carry ALL previously-accepted inputs forward plus skipStageRecommendation=true; the recommendation will not re-surface.",
			},
		},
	}
}

// launchClassifyPromptResponse builds the classify-prompt response.
// warnBlockers carry warn-only source-control gate failures (e.g.
// build-integration-recommended) so the agent surfaces them alongside
// the classify-prompt without losing visibility — the gate advanced
// past block-severity failures but still wants the agent to ask the
// user whether to set up the warn-level prerequisite.
func launchClassifyPromptResponse(
	corpus []workflow.KnowledgeAtom,
	sourceEnvs []platform.ProjectEnvVar,
	classifications map[string]topology.SecretClassification,
	sourceCtx *launchSourceContext,
	warnBlockers []topology.Blocker,
) *mcp.CallToolResult {
	guidance := atomBody(corpus, "launch-classify-prompt")
	if guidance == "" {
		// Reuse export's classify-prompt guidance shape — same protocol,
		// same buckets. Atom alias planned for Phase E.
		guidance = atomBody(corpus, "export-classify-envs")
	}
	if guidance == "" {
		guidance = "Classify each source env into infrastructure / auto-secret / external-secret / plain-config / exclude buckets."
	}

	// Hide envclass-Drop envs (project SYSTEM scope: zeropsSubdomain*,
	// CDN URLs, envIsolation, sshIsolation) from the prompt rows. The
	// agent only sees USER-scoped envs that need its judgment; the
	// target project regenerates SYSTEM envs on import.
	userEnvs := envsForClassifyPrompt(sourceEnvs)
	rows := make([]launchClassifyRow, 0, len(userEnvs))
	for _, env := range userEnvs {
		suggested, rationale := suggestBucketForKey(env)
		rows = append(rows, launchClassifyRow{
			Key:             env.Key,
			CurrentBucket:   classifications[env.Key],
			SuggestedBucket: suggested,
			Rationale:       rationale,
		})
	}

	return jsonResult(launchProductionResponse{
		Workflow:        workflowLaunchProduction,
		Status:          topology.LaunchStatusClassifyPrompt,
		Phase:           workflow.PhaseLaunchProductionActive,
		Guidance:        guidance,
		Classifications: rows,
		SourceContext:   sourceCtx,
		Blockers:        warnBlockers,
	})
}

// launchSourceControlRequiredResponse builds the response for the new
// source-control gate failure status. Carries one or more blockers
// (one per failing check, top-down order) with structured Recovery
// hints pointing the agent at the existing workflow actions that
// resolve each blocker. Stateless — no state file written.
func launchSourceControlRequiredResponse(
	input WorkflowInput,
	sourceCtx *launchSourceContext,
	blockers []topology.Blocker,
) *mcp.CallToolResult {
	// Present the ACTIVE subset, not the full catalog. Each blocker below
	// already carries its own launch-context Message + structured Recovery, so
	// the active blockers[] ARE the actionable content. The 6-row blocker-type
	// reference (every blocker ZCP can ever emit) is the validation set, not the
	// presentation set, so it stays out.
	guidance := "Source-side prerequisites for production promotion are not all in place. Each ACTIVE blocker below carries its own Message + Recovery — resolve them top-down: run the blocker's Recovery call, then re-call launch-production between each."
	resp := launchProductionResponse{
		Workflow:      workflowLaunchProduction,
		Status:        topology.LaunchStatusSourceControlRequired,
		Phase:         workflow.PhaseLaunchProductionActive,
		Guidance:      guidance,
		Blockers:      blockers,
		Inputs:        echoInputs(input),
		SourceContext: sourceCtx,
	}
	// LP-2 proactive credential discipline: when any blocker chains into
	// git-push-setup, the repo URL + PAT are USER-OWNED inputs. The typed
	// block is the wait-for-user contract (parity with the launchKey ask
	// and the error-side credential contract in errwire) — agents
	// fabricated tokens after generic instructions in 4 observed runs.
	for _, b := range blockers {
		if b.Recovery != nil && b.Recovery.Action == actionGitPushSetup {
			resp.CredentialsRequired = []launchCredentialAsk{
				{
					Name:        "remoteUrl",
					Label:       "Git remote URL (HTTPS)",
					FromUser:    true,
					Description: "The repository production will clone from. " + credentialUserOwnedAskContract,
				},
				{
					Name:        "gitToken",
					Label:       "Fine-grained PAT for the repo",
					Secret:      true,
					FromUser:    true,
					Description: "This launch promotes via the GitHub Actions track, which REQUIRES " + ghPATScopeRecommendation("", true) + " (git-push only would need just `" + topology.GHPATPushMinScope + "`). " + credentialUserOwnedAskContract,
				},
			}
			break
		}
	}
	return jsonResult(resp)
}

// credentialUserOwnedAskContract is the PROACTIVE wait-for-user
// discipline on credential asks (blocker side) — sibling of errwire's
// credentialUserOwnedContract (error side). One sentence, same intent:
// the value comes FROM THE USER, never from the model.
const credentialUserOwnedAskContract = "This value is user-owned: ask the user (" + credentialAskMechanism + ") and WAIT for their answer — NEVER invent, guess, or reuse a value from another repo."

// launchReadyToLaunchResponse builds the ready-to-launch preview. Phase D.1
// emits a minimal preview that echoes inputs + classified-env summary +
// directs the agent to obtain the one-shot launch key. Phase D.2 extended
// this with the LaunchBundle preview, source-snapshot hashes, and cost
// estimate. Thin compatibility wrapper over buildLaunchReadyToLaunchPayload
// (token-delegation spec §4.3) — kept so the 4 existing call sites in
// launch_ready_consent_test.go stay untouched; handleLaunchProduction's
// own ready-to-launch branch calls the payload builder directly so it can
// decorate DelegatedLaunch before marshaling exactly once. Every
// production call site is gone (moved to buildLaunchReadyToLaunchPayload),
// so unparam sees "always nil/zero-value" from the surviving test call
// sites — expected, not a signal to prune the params of a function tests
// still call with varying args.
//
//nolint:unparam // production call sites moved to buildLaunchReadyToLaunchPayload; wrapper is intentionally test-only now
func launchReadyToLaunchResponse(
	corpus []workflow.KnowledgeAtom,
	input WorkflowInput,
	sourceEnvs []platform.ProjectEnvVar,
	sourceCtx *launchSourceContext,
	checks []readinessCheck,
	preview *launchBundlePreview,
) *mcp.CallToolResult {
	return jsonResult(buildLaunchReadyToLaunchPayload(corpus, input, sourceEnvs, sourceCtx, checks, preview))
}

// buildLaunchReadyToLaunchPayload constructs the typed ready-to-launch
// response body. Extracted from launchReadyToLaunchResponse (token-
// delegation spec §4.3) so handleLaunchProduction can attach the
// DelegatedLaunch availability block before the single jsonResult
// marshal — decode-and-rewrite of the already-marshaled TextContent is
// not an option (there is no typed object left after marshaling).
func buildLaunchReadyToLaunchPayload(
	corpus []workflow.KnowledgeAtom,
	input WorkflowInput,
	sourceEnvs []platform.ProjectEnvVar,
	sourceCtx *launchSourceContext,
	checks []readinessCheck,
	preview *launchBundlePreview,
) launchProductionResponse {
	guidance := atomBody(corpus, "launch-mutation-key-required")
	if guidance == "" {
		guidance = "Scope and classifications complete. Have the user generate the launch integration token (Custom access per project + 'Allow creating projects' toggle ON) and re-call with launchKey set to advance to publish — the value is passed ONCE; later launch-window calls read the staged secret."
	}
	_ = sourceEnvs // env summary folded into BundlePreview

	return launchProductionResponse{
		Workflow:        workflowLaunchProduction,
		Status:          topology.LaunchStatusReadyToLaunch,
		Phase:           workflow.PhaseLaunchProductionActive,
		Guidance:        guidance,
		Inputs:          echoInputs(input),
		SourceContext:   sourceCtx,
		ReadinessChecks: checks,
		BundlePreview:   preview,
	}
}

// delegatedLaunchAvailability advertises whether a fresh platform read
// found a usable token delegation. Available=true means the agent may
// advance the delegated path (confirmLaunch=true) instead of asking the
// user for a launchKey.
type delegatedLaunchAvailability struct {
	Available bool `json:"available"`
}

// delegationsUsable reports whether any delegation in the list grants
// project-creation — the shape ZCP requests via MintDelegatedLaunchToken.
// Mirrors the mock's F4 one-shot semantics: an empty list (never
// granted / already consumed / revoked) is unavailable.
func delegationsUsable(delegations []platform.TokenDelegation) bool {
	for _, d := range delegations {
		if d.CanCreateProjects {
			return true
		}
	}
	return false
}

// delegatedLaunchGuidance is the ready-to-launch guidance line when a
// usable delegation is available — makes the delegated path PRIMARY
// (token-delegation spec §4.3): on explicit confirmation ZCP mints the
// launch token itself, no value crosses the conversation. The manual
// launchKey path is mentioned as the fallback alternative.
const delegatedLaunchGuidance = "A one-time delegation from the token owner is available — on your explicit confirmation ZCP mints the launch token itself; no token value will cross the conversation. Confirm with the user, then re-call with confirmLaunch=true to publish. (Alternative: supply launchKey from a manually-generated dashboard token.)"

// launchBundlePreview is the compact informed-consent summary attached to
// ready-to-launch: WHAT will be created when the launchKey is spent.
// Compact by design — full yaml stays out of the response (the
// 23.6KB-classify-turn lesson); the operator can inspect details in the
// dashboard after create.
type launchBundlePreview struct {
	TargetProjectName string                 `json:"targetProjectName"`
	CorePackage       string                 `json:"corePackage"`
	Location          string                 `json:"location"`
	Services          []launchPreviewService `json:"services"`
	ProjectEnvCount   int                    `json:"projectEnvCount"`
	// ManagedDepHint names the exact exclusion re-call when any managed
	// dep shows referenced=false — the decision belongs BEFORE the
	// launchKey is spent (the prod.txt session learned about an
	// unwanted dep from the invoice).
	ManagedDepHint string `json:"managedDepHint,omitempty"`
	// SetupProvenanceHint raises the confirm question when a runtime's
	// production setup resolved from the dev iteration setup or the
	// legacy default — the operator must see WHICH zerops.yaml recipe
	// production will build with before spending the launchKey.
	SetupProvenanceHint string   `json:"setupProvenanceHint,omitempty"`
	Warnings            []string `json:"warnings,omitempty"`
}

type launchPreviewService struct {
	Hostname string `json:"hostname"`
	Type     string `json:"type"`
	Role     string `json:"role"` // runtime | managed | box
	Mode     string `json:"mode,omitempty"`
	Setup    string `json:"setup,omitempty"`
	// SetupProvenance (runtime role only) names which cascade source
	// produced Setup: override | recorded-prod | stage-setup |
	// dev-setup-promoted | default-prod.
	SetupProvenance string `json:"setupProvenance,omitempty"`
	// Referenced (managed role only) reports whether anything in the
	// bundle references ${<host>_*} — an unreferenced dep is unreachable
	// from the promoted runtimes under the default service isolation.
	// Nil for runtimes (the concept doesn't apply).
	Referenced *bool `json:"referenced,omitempty"`
	// Containers renders the production container range ("2", "2–3",
	// "1 (consented)") — the consent screen used to hide the count
	// entirely (gap plan P2.4; the prod.txt session learned about the
	// 2-container floor from the invoice).
	Containers string `json:"containers,omitempty"`
}

// launchBundlePreviewFrom derives the preview from the already-composed
// baseline bundle. Nil bundle (source not yet readable) yields nil — the
// response degrades to today's minimal shape.
func launchBundlePreviewFrom(b *ops.LaunchBundle, inputs ops.LaunchBundleInputs) *launchBundlePreview {
	if b == nil {
		return nil
	}
	corePackage := strings.TrimSpace(inputs.CorePackage)
	if corePackage == "" {
		corePackage = corePackageSerious
	}
	location := strings.TrimSpace(inputs.Location)
	if location == "" {
		location = "eu-central"
	}
	preview := &launchBundlePreview{
		TargetProjectName: inputs.TargetProjectName,
		CorePackage:       corePackage,
		Location:          location,
		ProjectEnvCount:   len(inputs.ProjectEnvs),
		Warnings:          b.Warnings,
	}
	keepNonHA := make(map[string]bool, len(inputs.KeepNonHA))
	for _, h := range inputs.KeepNonHA {
		keepNonHA[h] = true
	}
	var unconfirmedSetups []string
	for _, r := range inputs.Runtimes {
		preview.Services = append(preview.Services, launchPreviewService{
			Hostname:        r.ProdHostname,
			Type:            r.ServiceType,
			Role:            "runtime",
			Mode:            "NON_HA",
			Setup:           r.SetupName,
			SetupProvenance: r.SetupProvenance,
			Containers:      previewContainers(r),
		})
		if r.SetupProvenance == setupProvenanceDevPromoted || r.SetupProvenance == setupProvenanceDefault {
			unconfirmedSetups = append(unconfirmedSetups, fmt.Sprintf("%s (setup %q, %s)", r.ProdHostname, r.SetupName, r.SetupProvenance))
		}
	}
	if len(unconfirmedSetups) > 0 {
		preview.SetupProvenanceHint = fmt.Sprintf(
			"Production build recipe was NOT explicitly chosen for: %s. dev-setup-promoted means the dev iteration setup becomes the production build; default-prod means nothing was recorded and the literal \"prod\" setup name is assumed. Confirm with the user which zerops.yaml setup production should build with — to override, re-call with prodSetupNameOverride=<name> (or per-promotable promotables[].prodSetupNameOverride) before supplying the launchKey.",
			strings.Join(unconfirmedSetups, ", "))
	}
	referenced := make(map[string]bool, len(b.ManagedDeps))
	for _, d := range b.ManagedDeps {
		referenced[d.Hostname] = d.Referenced
	}
	var unreferenced []string
	hasUnreferencedLocalStorage := false
	hasUnreferencedConnectionService := false
	carriedBoxes := make(map[string]bool, len(b.Boxes))
	for _, h := range b.Boxes {
		carriedBoxes[h] = true
	}
	for _, m := range inputs.ManagedServices {
		// A pool or a Box is no managed service the import creates: a Box the
		// bundle carries is listed as a Box (P-LP-19), once; a pool, or a Box
		// it leaves out, only in the warnings.
		if topology.IsPoolOrSandboxType(m.Type) {
			if carriedBoxes[m.Hostname] {
				preview.Services = append(preview.Services, launchPreviewService{Hostname: m.Hostname, Type: m.Type, Role: "box"})
				delete(carriedBoxes, m.Hostname)
			}
			continue
		}
		// Single owner with the import-yaml composer: the preview shows the
		// SAME resolved variant type the bundle emits (postgresql:ha@16), never
		// the old hand-paired raw-type + sibling mode (postgresql@16 + mode:HA,
		// a self-contradiction). Launch always promotes (launchPromote=true);
		// keepNonHA opts a dep down to :single.
		resolvedType := bundle.ResolvedManagedType(m.Type, m.Mode, true, keepNonHA[m.Hostname])
		entry := launchPreviewService{
			Hostname: m.Hostname,
			Type:     resolvedType,
			Role:     "managed",
		}
		if ref, ok := referenced[m.Hostname]; ok {
			entry.Referenced = &ref
			if !ref {
				unreferenced = append(unreferenced, m.Hostname)
				if topology.IsLocalStorageType(m.Type) {
					hasUnreferencedLocalStorage = true
				} else {
					hasUnreferencedConnectionService = true
				}
			}
		}
		preview.Services = append(preview.Services, entry)
	}
	if len(unreferenced) > 0 {
		hints := make([]string, 0, len(unreferenced))
		for _, h := range unreferenced {
			hints = append(hints, fmt.Sprintf("managedDeps={%q:%q}", h, "exclude"))
		}
		var wiring []string
		if hasUnreferencedLocalStorage {
			wiring = append(wiring, "For Local Storage, add run.volume.hostname: <host> to the consuming runtime's zerops.yaml")
		}
		if hasUnreferencedConnectionService {
			wiring = append(wiring, "For connection-oriented services, wire a ${<host>_*} reference into run.envVariables")
		}
		preview.ManagedDepHint = fmt.Sprintf(
			"Managed deps marked referenced=false are unreachable from the promoted runtimes — confirm with the user whether to drop them. To exclude, re-call with %s before supplying the launchKey; omitted deps stay included. To keep one: %s.",
			strings.Join(hints, " "), strings.Join(wiring, "; "))
	}
	return preview
}

// launchResumeResponse returns the current state of a launch that has
// already created the target project (idempotent resume). For launched
// state, delegates to launchLaunchedResponse so pipeline blockers
// surface consistently with first-call responses.
func launchResumeResponse(corpus []workflow.KnowledgeAtom, state *launchState, stateDir string) *mcp.CallToolResult {
	if state.Status == topology.LaunchStatusLaunched {
		return launchLaunchedResponse(corpus, state, stateDir)
	}
	resp := launchProductionResponse{
		Workflow: workflowLaunchProduction,
		Status:   state.Status,
		Phase:    workflow.PhaseLaunchProductionActive,
	}
	switch state.Status {
	case topology.LaunchStatusFailed:
		resp.Guidance = "Prior launch reached failed status. Inspect lastError in state file; retry by clearing the state file and re-calling publish."
		resp.Blockers = []topology.Blocker{{
			ID:       "prior-launch-failed",
			Severity: topology.BlockerSeverityBlock,
			Category: topology.BlockerCategoryOther,
			Message:  "previous launch failed: " + state.LastError,
		}}
	case topology.LaunchStatusUnset,
		topology.LaunchStatusScopePrompt,
		topology.LaunchStatusSourceControlRequired,
		topology.LaunchStatusExistingProjectConflictPrompt,
		topology.LaunchStatusClassifyPrompt,
		topology.LaunchStatusReadyToLaunch,
		topology.LaunchStatusLaunching,
		topology.LaunchStatusConfiguringPipeline:
		// Resume found state with a pre-terminal status — surface
		// in-progress guidance; agent re-polls via action="status".
		// source-control-required never persists state files (gate is
		// stateless), so this branch is defensive: any future writer
		// of the status to a state file lands here.
		resp.Guidance = "Launch in progress. State file shows targetProjectID " + state.TargetProjectID + "."
		if ids := launchProcessIDs(state); state.Status == topology.LaunchStatusLaunching && len(ids) > 0 {
			resp.Guidance = launchUnconfirmedWords(state.TargetProjectID, nil, nil, ids) +
				" This call had no launch-window token to follow them with."
			resp.ProductionProjectID = state.TargetProjectID
			resp.ImportedServices = state.ImportedServices
		} else if state.Status == topology.LaunchStatusLaunching && !state.madeTarget() {
			resp.Guidance = state.importUnanswered()
			resp.ProductionProjectID = state.TargetProjectID
		}
	case topology.LaunchStatusLaunched:
		// Handled by the early-return above; case kept for exhaustiveness.
	}
	return jsonResult(resp)
}

// launchFailedAuthResponse handles the case where the launch admin client
// fails to authenticate. The error from the constructor never contains
// the key value (per P-LP-1) — we just wrap its message.
func launchFailedAuthResponse(corpus []workflow.KnowledgeAtom, err error) *mcp.CallToolResult {
	return launchFailedFromPlatformError(corpus, err,
		topology.BlockerCategoryAuth,
		"launch-key-invalid",
		"ProjectAdminClient construction failed: %v")
}

// launchSourceControlBlockerResponse fires when source-control fields
// (zerops.yaml body, setup name, target hostname) are not supplied to
// the handler.
func launchSourceControlBlockerResponse(corpus []workflow.KnowledgeAtom, msg string) *mcp.CallToolResult {
	guidance := atomBody(corpus, "launch-write-prod-setup")
	if guidance == "" {
		guidance = "Append setup: prod block to source zerops.yaml, commit, and push before publish."
	}
	return jsonResult(launchProductionResponse{
		Workflow: workflowLaunchProduction,
		Status:   topology.LaunchStatusFailed,
		Phase:    workflow.PhaseLaunchProductionActive,
		Guidance: guidance,
		Blockers: []topology.Blocker{{
			ID:       "source-control-required",
			Severity: topology.BlockerSeverityBlock,
			Category: topology.BlockerCategorySourceControl,
			Message:  msg,
		}},
	})
}

// bundleComposeBlocker is a launch bundle the composer refuses, as the
// block-severity blocker that carries the composer's own message
// (spec-workflows.md §10.3 P-LP-19): ready-to-launch returns it before any
// key is asked, and publish fails with the same one.
func bundleComposeBlocker(err error) topology.Blocker {
	return topology.Blocker{
		ID:       "bundle-compose-failed",
		Severity: topology.BlockerSeverityBlock,
		Category: topology.BlockerCategoryOther,
		Message:  "Launch bundle composition failed: " + err.Error(),
	}
}

// launchClosureGapResponse is ready-to-launch for a bundle whose launched
// runtime reads a service it does not carry, while the production project
// is not chosen yet (spec-workflows.md §10.3 P-LP-19). A new project is
// certain to be refused, so it offers no key, no delegation and no preview
// of one; an existing project that runs each service under that name is
// not, so each service is a warning — the reads that name it, and that
// production must run it — and the guidance points at the existing-project
// path, whose publish counts the target's services and decides.
func launchClosureGapResponse(input WorkflowInput, sourceCtx *launchSourceContext, closure *bundle.LaunchClosureError) *mcp.CallToolResult {
	var services []string
	reads := map[string][]string{}
	for _, gap := range closure.Gaps {
		if _, seen := reads[gap.Service]; !seen {
			services = append(services, gap.Service)
		}
		read := gap.Read
		if gap.Why != "" {
			read += ", " + gap.Why
		}
		reads[gap.Service] = append(reads[gap.Service], read)
	}
	blockers := make([]topology.Blocker, 0, len(services))
	for _, svc := range services {
		blockers = append(blockers, topology.Blocker{
			ID:       "production-must-run-" + svc,
			Severity: topology.BlockerSeverityWarn,
			Category: topology.BlockerCategoryOther,
			Message: fmt.Sprintf(
				"%s: production must run %q under that name. A new production project will not, so a new-project launch is refused; an existing production project that already runs %q can take this launch.",
				strings.Join(reads[svc], "; "), svc, svc),
		})
	}
	return jsonResult(launchProductionResponse{
		Workflow:      workflowLaunchProduction,
		Status:        topology.LaunchStatusReadyToLaunch,
		Phase:         workflow.PhaseLaunchProductionActive,
		Guidance:      "A launched runtime reads a service this launch does not carry — each warning names the runtime, the variable and the service production must run under that name. A new production project would be refused for certain, so do NOT ask the person for a launch token and do NOT confirm a delegated launch. The launch can go ahead into an existing production project that already runs every named service: re-call with existingProjectId and existingProdToken — that path reads the project's services first and refuses before anything is imported if one is missing. Otherwise carry the service (include the managed dependency, launch the runtime that serves it) or stop the setup reading it, then re-call.",
		Blockers:      blockers,
		Inputs:        echoInputs(input),
		SourceContext: sourceCtx,
	})
}

// launchFailedResponse builds a generic failed-status response with a
// single blocker.
func launchFailedResponse(corpus []workflow.KnowledgeAtom, category topology.BlockerCategory, id, msg string) *mcp.CallToolResult {
	_ = corpus
	return jsonResult(launchProductionResponse{
		Workflow: workflowLaunchProduction,
		Status:   topology.LaunchStatusFailed,
		Phase:    workflow.PhaseLaunchProductionActive,
		Guidance: msg,
		Blockers: []topology.Blocker{{
			ID:       id,
			Severity: topology.BlockerSeverityBlock,
			Category: category,
			Message:  msg,
		}},
	})
}

// launchLaunchedResponse builds the terminal-success response with the
// mandatory delete-key atom (P-LP-4 invariant) + post-launch checklist.
// Attaches pipeline blockers when any runtime is unconfigured (P-LP-8)
// and the firstRelease truth block (pipeline-first: runtimes are ACTIVE
// with empty containers until the first release).
func launchLaunchedResponse(corpus []workflow.KnowledgeAtom, state *launchState, stateDir string) *mcp.CallToolResult {
	family := launchDeliveryFamily(stateDir, state)
	// Concatenate the mandatory delete-key atom + post-checklist for the
	// composite "what you do next" surface. Append the pipeline atom
	// when applicable (configured / configure-dashboard / skipped).
	deleteAtom := atomBody(corpus, "launch-delete-key")
	checklistAtom := atomBody(corpus, "launch-post-checklist")
	pipelineAtomID := pickPipelineAtomID(state, family)
	pipelineAtom := atomBody(corpus, pipelineAtomID)
	guidance := deleteAtom
	// J5: the delete-key step and the keep-the-key pipeline resume used
	// to contradict each other in one payload. The key-deletion atom
	// stays mandatory (P-LP-4), but with delivery wiring pending the
	// response leads with the explicit ordering: wire delivery + ship the
	// first release first, THEN revoke.
	switch {
	case family == topology.BuildIntegrationActions:
		guidance = "ORDER OF OPERATIONS: production is EMPTY until the first release — wire the actions track (prodCd block: staged-secret conveyance + workflow file), push the first release tag, and watch it reach the production runtimes (prod-ops) BEFORE closing the launch window. The confirm-production step below applies AFTER production is verified working.\n\n" + guidance
	case pendingPipelineConfigurations(state):
		guidance = "ORDER OF OPERATIONS: production is EMPTY until the first release — configure the pipeline (or explicitly skip it), push the first release tag, and watch it reach the production runtimes (prod-ops) BEFORE closing the launch window. The confirm-production step below applies AFTER production is verified working.\n\n" + guidance
	}
	if pipelineAtom != "" {
		if guidance != "" {
			guidance += "\n\n"
		}
		guidance += pipelineAtom
	}
	if checklistAtom != "" {
		if guidance != "" {
			guidance += "\n\n"
		}
		guidance += checklistAtom
	}
	if guidance == "" {
		// Fallback so the mandatory step is never silently dropped.
		guidance = "Production project " + state.TargetProjectID + " launched. Once production is verified fully functional, close the launch window: zerops_workflow action=\"confirm-production\" productionProjectName=\"" + state.TargetProjectName + "\" confirmFunctional=true — this deletes the staged " + ops.LaunchTokenEnvKey + " secret."
	}
	return jsonResult(launchProductionResponse{
		Workflow:            workflowLaunchProduction,
		Status:              topology.LaunchStatusLaunched,
		Phase:               workflow.PhaseLaunchProductionActive,
		Guidance:            guidance,
		Blockers:            pipelineBlockers(state, family),
		ProductionProjectID: state.TargetProjectID,
		Warnings:            state.Warnings,
		PipelineSummary:     pipelineSummaryFrom(state),
		ImportedServices:    state.ImportedServices,
		ProdCD:              prodCDActionsBlock(stateDir, state),
		FirstRelease:        composeFirstReleaseBlock(family, state),
		Inputs: &launchInputsEcho{
			ProductionProjectName: state.TargetProjectName,
		},
	})
}

// launchDeliveryFamily resolves the production delivery family from the
// source pair's declared BuildIntegration — the SINGLE owner of that
// read on the launched surface (prodCD block, pipeline atom pick,
// pipeline blockers, and the firstRelease block all key on it).
// Multi-runtime launches use the target service's pair (the same
// simplification prodCDActionsBlock always had). Empty/unknown → none.
func launchDeliveryFamily(stateDir string, state *launchState) topology.BuildIntegration {
	if stateDir == "" || state == nil || state.TargetServiceHostname == "" {
		return topology.BuildIntegrationNone
	}
	meta, err := workflow.FindServiceMeta(stateDir, state.TargetServiceHostname)
	if err != nil || meta == nil || meta.BuildIntegration == "" {
		return topology.BuildIntegrationNone
	}
	return meta.BuildIntegration
}

// launchFirstReleaseBlock is the structured pipeline-first truth on every
// launched response: the production runtimes are ACTIVE with EMPTY
// containers (startWithoutCode) and the application arrives with the
// FIRST RELEASE through the production pipeline.
type launchFirstReleaseBlock struct {
	Truth          string   `json:"truth"`
	DeliveryFamily string   `json:"deliveryFamily"` // actions | webhook | none
	NextSteps      []string `json:"nextSteps"`
	Watch          string   `json:"watch"`
}

// composeFirstReleaseBlock renders the per-family first-release steps.
// none family NEVER picks silently — the choice belongs to the user.
func composeFirstReleaseBlock(family topology.BuildIntegration, state *launchState) *launchFirstReleaseBlock {
	if state == nil {
		return nil
	}
	block := &launchFirstReleaseBlock{
		Truth:          "Production runtimes are ACTIVE with EMPTY containers (startWithoutCode) — the application is NOT running yet. The FIRST production build arrives through the production pipeline when the first release tag is pushed.",
		DeliveryFamily: string(family),
		Watch:          "Watch via prod-ops (action=\"prod-ops\") — the launch-window token is read from the staged " + ops.LaunchTokenEnvKey + " secret, no launchKey re-send needed. Verify HTTP exposure afterwards, then close the launch window per the post-launch checklist.",
	}
	releaseStep := "Release: zerops_workflow action=\"release\" service=\"" + state.TargetServiceHostname + "\" — tags + pushes; the pipeline builds production."
	switch family {
	case topology.BuildIntegrationActions:
		block.NextSteps = []string{
			"Wire the actions track NOW — prodCd block: run secret.command (it conveys the staged " + ops.LaunchTokenEnvKey + " secret to the GitHub repo secret; no value is pasted), write .github/workflows/zerops-prod.yml, commit + push.",
			releaseStep,
		}
	case topology.BuildIntegrationWebhook:
		block.NextSteps = []string{
			"Configure the dashboard TAG integration on each production runtime (see blockers: deep-link + recommended repositoryFullName/eventType/tagRegex).",
			releaseStep,
		}
	case topology.BuildIntegrationNone:
		fallthrough
	default:
		block.NextSteps = []string{
			"No delivery family is declared (the build-integration recommendation was skipped) — ASK THE USER which production delivery to wire: GitHub Actions (agent-drivable: repo secret + tag-triggered workflow file) or the dashboard TAG integration (GUI, no repo secret). Then wire it and release.",
			releaseStep,
		}
	}
	return block
}

// prodCDActionsBlock composes the tag→prod GitHub Actions track for
// sources whose declared BuildIntegration is `actions`
// (spec-git-delivery-target FP-5 — the F7 item that was silently cut):
// a complete second workflow file (`on: push: tags`) with CONCRETE prod
// service IDs from the import result, plus the two repo-secret commands.
// The dashboard TAG webhook remains the fully-supported alternative
// (Path B, P-LP-7 untouched) — the block names both, recommending the
// track that matches the declared integration. Nil when the source pair
// declared webhook/none (the pipeline atoms own that story).
func prodCDActionsBlock(stateDir string, state *launchState) map[string]any {
	if stateDir == "" || state == nil || state.TargetServiceHostname == "" {
		return nil
	}
	meta, err := workflow.FindServiceMeta(stateDir, state.TargetServiceHostname)
	if err != nil || meta == nil || meta.BuildIntegration != topology.BuildIntegrationActions {
		return nil
	}
	idByName := make(map[string]string, len(state.ImportedServices))
	for _, svc := range state.ImportedServices {
		idByName[svc.Name] = svc.ID
	}
	type prodJob struct{ Hostname, ServiceID, Setup string }
	var jobs []prodJob
	for _, rt := range state.RuntimeProds {
		id := idByName[rt.ProdHostname]
		if id == "" {
			continue
		}
		setup := rt.SetupName
		if setup == "" {
			setup = setupNameProd
		}
		jobs = append(jobs, prodJob{Hostname: rt.ProdHostname, ServiceID: id, Setup: setup})
	}
	if len(jobs) == 0 {
		return nil
	}
	var stepsB strings.Builder
	for _, j := range jobs {
		fmt.Fprintf(&stepsB, `      - name: Deploy %s to production
        run: |
          zcli login "$%[4]s"
          zcli push --service-id %[2]q --setup %[3]q
        env:
          %[4]s: ${{ secrets.%[4]s }}
`, j.Hostname, j.ServiceID, j.Setup, launchProdSecretName)
	}
	steps := stepsB.String()
	workflowYAML := `name: Zerops production release
on:
  push:
    tags: ['v*.*.*']
jobs:
  deploy-production:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - name: Install zcli
        run: |
          curl -sSL https://zerops.io/zcli/install.sh | sh
          echo "$HOME/.local/bin" >> "$GITHUB_PATH"
` + steps
	owner, repo, repoOK := ops.ParseGitRemoteOwnerRepo(meta.RemoteURL)
	ownerRepo := ownerRepoPlaceholder
	if repoOK {
		ownerRepo = owner + "/" + repo
	}
	// Single guarded builder (F9): conveys the STAGED launch token secret-to-secret
	// AND guards both GH_TOKEN auth + the staged value for emptiness, so a launch
	// token that didn't propagate no longer silently writes an empty repo secret.
	// A pair keyed by its dev pool has no push source to read GIT_TOKEN from
	// over ssh: its launch token is staged on zcp's own service, and GH_TOKEN
	// is the PAT the person gives (docs/spec-workflows.md §10 P-LP-21).
	if meta.DevIsPool() {
		return poolPartProdCDActionsBlock(meta, state, workflowYAML, ownerRepo)
	}
	tokenHost := meta.Hostname
	secretCmd := ghSecretSetFromStagedSecret(tokenHost, launchProdSecretName, ops.LaunchTokenEnvKey, ownerRepo)
	stagedOn := "the source push service"
	conveyed := "both values are read over ssh, so neither re-enters the conversation."
	firstStep := "Run secret.command"
	restage := "re-run the launch start (or git-push-setup)"
	patScope := "Pushing this workflow file + running secret.command needs the GIT_TOKEN configured at git-push-setup to be " + ghPATScopeRecommendation(ownerRepo, true) + " If git-push-setup ran with a Contents-only token, the .github/workflows/ push 403s on the missing Workflows scope — re-run git-push-setup with a re-scoped PAT first."
	if meta.Mode == topology.PlanModeLocalStage {
		// On a laptop the meta is named after the project, which is no
		// service: the token is staged on the linked stage, and zcp holds no
		// GitHub token to read.
		tokenHost = state.tokenHost()
		secretCmd = ghSecretSetFromStagedSecretWithPAT(tokenHost, launchProdSecretName, ops.LaunchTokenEnvKey, ownerRepo)
		stagedOn = "the linked service " + tokenHost
		conveyed = "the token is read over ssh, so it never re-enters the conversation. GH_TOKEN is the PAT the user provides (`Secrets: Read and write` on " + ownerRepo + "), because zcp on a laptop holds no GitHub token."
		firstStep = "Collect the PAT from the user, put it in secret.command in place of the placeholder, and run it"
		restage = "re-run the launch start"
		patScope = "The workflow file is pushed with the laptop's own git credentials. If GitHub refuses the push of .github/workflows/, a token among them lacks the Workflows permission: ask the user to add it."
	}
	return map[string]any{
		"track": "actions-tag",
		"why":   "Your source pair declared integration=actions, so production delivery is a TAG-triggered workflow in the SAME repo: `git push --tags` (or zerops_workflow action=\"release\") deploys production. This track delivers the FIRST production build too — the launched runtimes are empty (startWithoutCode) until the first release. The dashboard TAG integration remains a fully-supported alternative — see the pipeline guidance.",
		"workflowFile": map[string]any{
			"path":    ".github/workflows/zerops-prod.yml",
			"content": workflowYAML,
		},
		"secret": map[string]any{
			"name":    launchProdSecretName,
			"source":  "STAGED single token: the integration token this launch used for the production project is staged as the " + ops.LaunchTokenEnvKey + " service secret on " + stagedOn + ". The command below conveys it into the " + launchProdSecretName + " repo secret — " + conveyed + " Do NOT ask the user to paste the token again and NEVER fabricate one. The token stays valid for GitHub Actions after the launch window closes (confirm-production deletes only the staged service env); recommend regenerating it in the dashboard later for maximum hygiene.",
			"command": secretCmd,
		},
		"steps": []string{
			"1. " + firstStep + " — it reads the staged " + ops.LaunchTokenEnvKey + " secret from " + tokenHost + " and sets it as the " + launchProdSecretName + " GitHub repo secret (no value passes through the conversation). If it prints \"… empty on " + tokenHost + "\", the staged token didn't propagate — " + restage + " before retrying; do NOT proceed with an empty secret.",
			"2. Write workflowFile.content at .github/workflows/zerops-prod.yml in the source repo, commit, push.",
			"3. From then on: zerops_workflow action=\"release\" service=\"" + meta.Hostname + "\" tags + pushes — the workflow deploys production.",
		},
		"ghPatRecommendation": patScope,
		"hardening":           "Recommend to the user: a plain repo secret is effectively readable by any write-access collaborator (a workflow edit can exfiltrate it). Where the GitHub plan allows, move " + launchProdSecretName + " to a `production` ENVIRONMENT secret with required reviewers and pin the deploy job with `environment: production` (environments on private repos need Pro/Team; required reviewers on private need Enterprise; public repos get both on any plan).",
		"verification":        "A launch resume earns the actions track once the workflow file is present at the pushed HEAD; prod-ops status reflects it in the done boundary.",
	}
}

// poolPartProdCDActionsBlock is prodCDActionsBlock for a launched part whose
// pair is keyed by its dev pool (docs/spec-workflows.md §10 P-LP-21): the
// same workflow file; the secret command conveys the launch token from where
// it is staged — zcp's own service, read by `zcp self launch-token` in this
// container, no ssh (a launch outside a container staged it on the stage,
// read over ssh from there) — with GH_TOKEN the PAT the person gives, never
// read from the pool or a lease; the workflow file is committed on the
// agent's own working branch, in its lease of the pool, and lands on the
// tracked branch as every change does (commitVia) — never through a lease of
// that branch, which no acquire takes — and the release tags the origin's tip
// that holds it.
func poolPartProdCDActionsBlock(meta *workflow.ServiceMeta, state *launchState, workflowYAML, ownerRepo string) map[string]any {
	stage := state.TargetServiceHostname
	if stage == "" || stage == meta.Hostname {
		stage = meta.FirstStage().Hostname
	}
	const workflowPath = ".github/workflows/zerops-prod.yml"
	branch := trackedRefOrDefault(meta)
	stagedWhere := "on the stage " + stage + ". The command below conveys it into the " + launchProdSecretName + " repo secret, read over ssh from the stage,"
	readFrom := "from " + stage
	emptyOn := stage
	secretCmd := ghSecretSetFromStagedSecretWithPAT(stage, launchProdSecretName, ops.LaunchTokenEnvKey, ownerRepo)
	if own := state.TokenStagedOn; own != "" && own != stage {
		stagedWhere = "on zcp's own service " + own + " — never the pool or the stage, which run code a lease deploys. The command below conveys it into the " + launchProdSecretName + " repo secret, read by `zcp self launch-token` in this container,"
		readFrom = "on zcp's own service (`zcp self launch-token`)"
		emptyOn = "zcp's own service"
		secretCmd = ghSecretSetFromOwnLaunchTokenWithPAT(launchProdSecretName, ownerRepo)
	}
	return map[string]any{
		"track": "actions-tag",
		"why":   "Your source pair declared integration=actions, so production delivery is a TAG-triggered workflow in the SAME repo: zerops_workflow action=\"release\" tags the origin and the workflow deploys production. This track delivers the FIRST production build too — the launched runtimes are empty (startWithoutCode) until the first release. The dashboard TAG integration remains a fully-supported alternative — see the pipeline guidance.",
		"workflowFile": map[string]any{
			"path":    workflowPath,
			"content": workflowYAML,
		},
		"commitVia": fmt.Sprintf("Your working branch's lease (%s) — the part's dev half is the dev pool %q, which holds no checkout of its own: write %s in the lease's checkout (ssh to its alias), commit and push it on that branch, and land it on %s as every change lands (in a Mate, through its HQ change), before the release. Never acquire %s: no lease holds it.", poolPairLeaseAcquire(meta, "<your branch>"), meta.Hostname, workflowPath, branch, branch),
		"secret": map[string]any{
			"name":    launchProdSecretName,
			"source":  "STAGED single token: the integration token this launch used for the production project is staged as the " + ops.LaunchTokenEnvKey + " service secret " + stagedWhere + " so it never re-enters the conversation; do NOT ask the user to paste it and NEVER fabricate one. GH_TOKEN is the PAT the user provides (`Secrets: Read and write` on " + ownerRepo + ") — the part's dev half is a dev pool, which holds no container to read GIT_TOKEN from. The token stays valid for GitHub Actions after the launch window closes (confirm-production deletes only the staged service env); recommend regenerating it in the dashboard later for maximum hygiene.",
			"command": secretCmd,
		},
		"steps": []string{
			"1. Collect the PAT from the user, put it in secret.command in place of the placeholder, and run it — it reads the staged " + ops.LaunchTokenEnvKey + " secret " + readFrom + " and sets it as the " + launchProdSecretName + " GitHub repo secret. If it prints \"… empty on " + emptyOn + "\", the staged token didn't propagate — re-run the launch start before retrying; do NOT proceed with an empty secret.",
			"2. Commit workflowFile.content at " + workflowPath + " as commitVia says.",
			"3. From then on: zerops_workflow action=\"release\" service=\"" + stage + "\" tags the origin's tip — the workflow deploys production.",
		},
		"ghPatRecommendation": "Pushing this workflow file needs the pool's GIT_TOKEN to be " + ghPATScopeRecommendation(ownerRepo, true) + " A Contents-only token 403s the .github/workflows/ push on the missing Workflows scope.",
		"hardening":           "Recommend to the user: a plain repo secret is effectively readable by any write-access collaborator (a workflow edit can exfiltrate it). Where the GitHub plan allows, move " + launchProdSecretName + " to a `production` ENVIRONMENT secret with required reviewers and pin the deploy job with `environment: production` (environments on private repos need Pro/Team; required reviewers on private need Enterprise; public repos get both on any plan).",
	}
}

// launchPipelineSummaryEntry is one runtime's CD observation row.
type launchPipelineSummaryEntry struct {
	Hostname   string `json:"hostname"`
	State      string `json:"state"` // configured | not-configured | skipped | check-failed
	Provider   string `json:"provider,omitempty"`
	Repository string `json:"repository,omitempty"`
	Detail     string `json:"detail,omitempty"`
}

// pipelineSummaryFrom derives the sorted per-runtime CD summary from
// state.PipelineConfigurations (F43). Key-free by construction —
// the entries carry only observation data.
func pipelineSummaryFrom(state *launchState) []launchPipelineSummaryEntry {
	if state == nil || len(state.PipelineConfigurations) == 0 {
		return nil
	}
	hosts := make([]string, 0, len(state.PipelineConfigurations))
	for h := range state.PipelineConfigurations {
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)
	out := make([]launchPipelineSummaryEntry, 0, len(hosts))
	for _, h := range hosts {
		entry := state.PipelineConfigurations[h]
		row := launchPipelineSummaryEntry{Hostname: h}
		switch {
		case entry.SkipReason == pipelineSkipReasonOptedOut:
			row.State = "skipped"
			row.Detail = "user opted out (skipPipelineSetup)"
		case entry.SkipReason != "":
			row.State = "check-failed"
			row.Detail = entry.SkipReason
		case entry.Configured:
			row.State = "configured"
			if entry.CurrentConfig != nil {
				row.Provider = entry.CurrentConfig.Provider
				row.Repository = entry.CurrentConfig.RepositoryFullName
			}
		default:
			row.State = "not-configured"
			row.Detail = "wire CD in the dashboard (see the pipeline blocker recommendation)"
		}
		out = append(out, row)
	}
	return out
}

// launchProdSecretName is the GitHub repo-secret name the actions track
// uses (`zcli login "$ZEROPS_TOKEN_PROD"` in the generated workflow).
// Deliberately DISTINCT from ops.LaunchTokenEnvKey (the staged service
// secret): the platform forbids custom envs with a ZEROPS_ prefix, while
// the GitHub side keeps the descriptive Zerops-token name — the secret
// outlives the launch window as the durable CI credential.
const launchProdSecretName = "ZEROPS_TOKEN_PROD"

// launchPipelineConfigureDashboardAtom is the atom rendered when one or
// more promoted runtimes have no CD pipeline integration (the agent guides
// the user through dashboard setup).
const launchPipelineConfigureDashboardAtom = "launch-pipeline-configure-dashboard"

// pickPipelineAtomID selects which pipeline-related atom to render in
// the launched response based on the observed pipeline state. Empty
// string when no pipeline check has run yet (mutation pipeline came
// from a pre-Part2 state file).
func pickPipelineAtomID(state *launchState, family topology.BuildIntegration) string {
	if state.PipelineCheckedAt.IsZero() {
		return ""
	}
	// Actions family: the platform integration-status is EXPECTED
	// not-configured (GitHub Actions registers no Zerops webhook
	// integration) — the prodCD actions block owns the delivery story;
	// rendering the dashboard walkthrough next to it contradicted it.
	if family == topology.BuildIntegrationActions {
		return ""
	}
	if pendingPipelineConfigurations(state) {
		return launchPipelineConfigureDashboardAtom
	}
	if pipelineSkipRecorded(state) {
		return "launch-pipeline-skipped"
	}
	return "launch-pipeline-configured"
}

// echoInputs returns a sanitized snapshot of scope inputs — never
// includes LaunchKey. ConfirmLaunch is NOT a secret (it carries no
// credential value, just the user's go-ahead) so it echoes like every
// other non-secret field.
func echoInputs(input WorkflowInput) *launchInputsEcho {
	echo := &launchInputsEcho{
		ProductionProjectName: input.ProductionProjectName,
		Region:                input.Region,
		ConfirmLaunch:         input.ConfirmLaunch.Bool(),
	}
	if len(input.KeepNonHA) > 0 {
		echo.KeepNonHA = append(echo.KeepNonHA, input.KeepNonHA...)
	}
	return echo
}

// atomBody returns the body string for atom with the given ID. Empty
// when not found (caller falls back to inline guidance). Thin wrapper
// over workflow.LookupAtomBody so the discipline test
// (TestNoProductionAtomBodyReads) keeps the direct Body access at the
// parser boundary.
func atomBody(corpus []workflow.KnowledgeAtom, id string) string {
	return workflow.LookupAtomBody(corpus, id)
}

// launchAvailableRegions returns the live region menu — the import
// schema's project.location enum. Single source of truth for both the
// scope-prompt offer and the input validation; empty when the schema
// surface is unavailable (validation then defers to the platform).
func launchAvailableRegions(ctx context.Context, schemaCache *schema.Cache) []string {
	if schemaCache == nil {
		return nil
	}
	schemas := schemaCache.Get(ctx)
	if schemas == nil || schemas.ImportYml == nil {
		return nil
	}
	return schemas.ImportYml.Locations
}

// launchCredentialAsk is one user-owned input the agent must collect
// (and WAIT for) before the chained recovery call can run.
type launchCredentialAsk struct {
	Name        string `json:"name"`
	Label       string `json:"label"`
	Secret      bool   `json:"secret,omitempty"`
	FromUser    bool   `json:"fromUser"`
	Description string `json:"description"`
}

// previewContainers renders the runtime's production container range for
// the consent screen: the consented value when given, else the HA-floor
// default applied over the live source scaling.
func previewContainers(r bundle.LaunchRuntimeInput) string {
	minC := r.MinContainers
	maxC := r.MaxContainers
	consented := minC > 0
	if minC == 0 {
		minC = 2 // production HA floor default
		if r.Scaling != nil && r.Scaling.MinContainers > minC {
			minC = r.Scaling.MinContainers
		}
	}
	if maxC == 0 {
		if r.Scaling != nil && r.Scaling.MaxContainers > 0 {
			maxC = r.Scaling.MaxContainers
		}
		if maxC < minC {
			maxC = minC
		}
	}
	out := fmt.Sprintf("%d", minC)
	if maxC > minC {
		out = fmt.Sprintf("%d–%d", minC, maxC)
	}
	if consented {
		out += " (consented)"
	}
	return out
}
