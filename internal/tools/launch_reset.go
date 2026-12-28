// Package tools — handleLaunchReset closes the launch-production
// state-stuck loop surfaced by 5+ eval BLOCKED runs in suite 20260517 /
// 20260518.
//
// Failure mode the action closes:
//   - Launch reaches terminal `failed` (schema rejection, mutation error)
//     OR stays at `launching` past completion. State file persists at
//     .zcp/state/launch-production/<launchID>.json. launchID is
//     deterministic (sha256(sourceProjectID + "::" + targetProjectName))
//     so a blind retry with a fresh launchKey hits resume_response()
//     which echoes the cached state — new key burned without mutation.
//   - Operator workaround pre-FIX 1 PR 2: manually delete the state file.
//     FIX 1 PR 2 ships the supported action with diagnose-before-destruct
//     semantics matching the import-override gate.
//
// First call without `confirmDestructive`: returns ErrDiagnosisRequired
// + DiagnosedDestruction listing the state-file path, source/target
// project IDs, and current status. Second call with matching ack:
// deletes the state file and returns a structured report.
//
// P-LP-1 / P-LP-2 preserved — the token (explicit launchKey, or the
// staged ZCP_LAUNCH_TOKEN secret read in-request) flows only into the
// per-call admin client on the orphan-delete path and is never echoed
// or persisted; without a resolvable token reset is pure file-system
// mutation.
package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

// launchResetOperation names the destructive operation for the reset
// gate. Echoed in DiagnosedDestruction.Operation on first-call refusal
// and required to match in ConfirmDestructive.Operation on the second.
const launchResetOperation = "launch-production-reset"

// launchResetReport is the structured response after a successful reset.
type launchResetReport struct {
	Operation         string                          `json:"operation"`       // launch-production-reset
	LaunchID          string                          `json:"launchId"`        // deleted state's launchID
	SourceProjectID   string                          `json:"sourceProjectId"` // source whose state was cleared
	TargetProjectName string                          `json:"targetProjectName"`
	PriorStatus       topology.LaunchProductionStatus `json:"priorStatus"`
	DeletedStateFile  string                          `json:"deletedStateFile"`           // absolute path for audit
	DeletedProjectID  string                          `json:"deletedProjectId,omitempty"` // the project this launch made, deleted via the launch token
	DeleteProcessID   string                          `json:"deleteProcessId,omitempty"`  // platform delete process (async teardown)
	// StagedSecretDeleted reports whether the staged ZCP_LAUNCH_TOKEN
	// secret on the source push service was present and deleted by this
	// reset (false when no stage service was ever recorded, or the
	// secret was already absent).
	StagedSecretDeleted bool   `json:"stagedSecretDeleted"`
	Note                string `json:"note,omitempty"` // operator-facing follow-up
}

// deleteOrphanProjectConfirmed runs the orphan-delete leg of reset:
// construct the launch-window admin client, delete the target project,
// CONFIRM the async deletion process reached terminal success (live
// DeleteProject returns a process — call-success is only initiation,
// project_admin_api_test.go), and checkpoint the confirmed deletion
// into the state file (clears TargetProjectID) BEFORE the caller moves
// on to the staged-secret cleanup (2026-07-12 audit #3: without the
// checkpoint, a later secret-delete failure preserves a state that
// still claims the project exists, and every retry re-runs
// DeleteProject on the already-deleted project, errors, and never
// reaches the secret again). A deletion process that ends FAILED must
// NOT checkpoint — the project may still exist and stays tracked.
// Returns a non-nil refusal result on any non-confirmed outcome; the
// caller returns it verbatim (state file untouched in those cases).
func deleteOrphanProjectConfirmed(ctx context.Context, client platform.Client, launchKey, apiHost, stateDir string, state *launchState) (deletedProjectID, deleteProcessID string, refusal *mcp.CallToolResult) {
	admin, adminErr := newLaunchAdmin(ctx, client, state, launchKey, apiHost)
	if adminErr != nil {
		return "", "", convertError(platform.NewPlatformError(
			platform.ErrAPIError,
			fmt.Sprintf("launch token rejected — cannot delete production project %s: %v", state.TargetProjectID, adminErr),
			"If you already revoked the launch token, delete the project manually in the dashboard. Otherwise re-run reset with a valid launchKey. The launch's record is kept, so the project stays tracked.",
		), WithRecoveryStatus())
	}
	defer admin.Close()
	proc, delErr := admin.DeleteProject(ctx, state.TargetProjectID)
	if delErr != nil {
		return "", "", convertError(platform.NewPlatformError(
			platform.ErrAPIError,
			fmt.Sprintf("delete production project %s failed: %v", state.TargetProjectID, delErr),
			"Delete the project manually in the dashboard. The launch's record is kept, so the project stays tracked.",
		), WithRecoveryStatus())
	}
	// Live DeleteProject always returns the deletion process
	// (project_admin_api_test.go). A nil process means the deletion
	// cannot be confirmed — refuse rather than checkpoint an outcome
	// nothing can be observed for (no masking fallbacks).
	if proc == nil {
		return "", "", convertError(platform.NewPlatformError(
			platform.ErrAPIError,
			fmt.Sprintf("reset: deletion of project %s returned no trackable process — completion cannot be confirmed; state NOT cleared", state.TargetProjectID),
			"Re-call reset to re-attempt; check the dashboard if the project is already gone.",
		), WithRecoveryStatus())
	}
	deleteProcessID = proc.ID
	{
		final, pollErr := ops.PollProcess(ctx, admin, proc.ID, nil)
		if pollErr != nil {
			return "", "", convertError(platform.NewPlatformError(
				platform.ErrAPIError,
				fmt.Sprintf("reset: deletion of project %s initiated (process %s) but its completion could not be confirmed: %v — state NOT cleared", state.TargetProjectID, proc.ID, pollErr),
				"Re-call reset to re-attempt. If the retry's delete keeps failing, check the dashboard — the project may already be gone (the deletion had been initiated); then the state file is the only leftover to clean.",
			), WithRecoveryStatus())
		}
		if final == nil || !isProcessSuccess(final) {
			reason := "unknown"
			if final != nil {
				reason = final.Status
				if final.FailReason != nil {
					reason = *final.FailReason
				}
			}
			return "", "", convertError(platform.NewPlatformError(
				platform.ErrAPIError,
				fmt.Sprintf("reset: deletion of project %s did not succeed (process %s: %s) — the project may still exist; state NOT cleared", state.TargetProjectID, proc.ID, reason),
				"Re-call reset to re-attempt the deletion, or delete the project manually in the dashboard.",
			), WithRecoveryStatus())
		}
	}
	deletedProjectID = state.TargetProjectID
	state.TargetProjectID = ""
	state.LastError = "the production project this launch made, " + deletedProjectID + ", deleted by reset; staged-secret cleanup pending"
	if ckErr := writeLaunchState(stateDir, state); ckErr != nil {
		return "", "", convertError(platform.NewPlatformError(
			platform.ErrAPIError,
			fmt.Sprintf("reset: production project %s, which this launch made, WAS deleted, but recording that checkpoint failed: %v — state NOT cleared", deletedProjectID, ckErr),
			"Re-call reset once the state file is writable. If the retry's project delete then fails not-found, the project is already gone — the checkpoint write is what failed here.",
		), WithRecoveryStatus())
	}
	return deletedProjectID, deleteProcessID, nil
}

// handleLaunchReset is the dispatch target for `action="reset"` +
// `workflow="launch-production"`. Routed from workflow.go:300 alongside
// the generic handleReset (which stays session-scoped for bootstrap /
// develop / recipe). Launch-production state lives in its own
// directory; the generic handler would never touch it.
//
// Orphan-project cleanup: when a launch-window token is resolvable —
// explicit input.LaunchKey, or the staged ZCP_LAUNCH_TOKEN secret on
// the source push service (single-token lifecycle T2) — AND the launch's
// record proves that zcp made its target project (madeTarget), reset ALSO
// deletes that project via the token (which stays valid until the user
// revokes it, regardless of whether it was hand-generated or delegated-
// minted — a token itself never expires; only the one-time platform
// delegation that may have minted it is spent on use). Without a
// resolvable token, reset stays state-file-only and the billable orphan
// is left for manual dashboard deletion. There is NO re-mint logic in
// reset: a consumed delegation has nothing left to grant, so orphan
// cleanup here only ever resolves an ALREADY-acquired token.
//
// Parameters:
//   - ctx: for the cross-project DeleteProject call (orphan cleanup path).
//   - stateDir: ZCP state root (.zcp/state).
//   - sourceProjectID: current MCP-session project (the launch's source).
//     Used to find the state file via launchID derivation.
//   - client: source-project session client for the staged-secret read.
//   - input: WorkflowInput; reads ProductionProjectName + ConfirmDestructive
//   - LaunchKey.
func handleLaunchReset(ctx context.Context, stateDir, sourceProjectID string, client platform.Client, input WorkflowInput, apiHost string) (*mcp.CallToolResult, any, error) {
	if input.ProductionProjectName == "" {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			"launch-production reset requires productionProjectName",
			`Re-call with productionProjectName=<the same target name used on the original launch>. The state file is keyed on sha256(sourceProjectId+"::"+targetProjectName) so the name uniquely identifies which launch to clear.`,
		), WithRecoveryStatus()), nil, nil
	}

	launchID := generateLaunchID(sourceProjectID, input.ProductionProjectName)
	lock, refusal := takeLaunch(stateDir, launchID)
	if refusal != nil {
		return refusal, nil, nil
	}
	defer lock.release()
	state, readErr := readLaunchState(stateDir, launchID)
	if readErr != nil {
		// Missing state file = nothing to reset. Idempotent no-op rather
		// than error — agent calling reset on a launchID that was already
		// cleared (or never created) is a benign case.
		if errors.Is(readErr, ErrLaunchStateMissing) {
			return jsonResult(launchResetReport{
				Operation:         launchResetOperation,
				LaunchID:          launchID,
				SourceProjectID:   sourceProjectID,
				TargetProjectName: input.ProductionProjectName,
				Note:              "No launch state file exists for this launchID. Already clean — nothing to reset.",
			}), nil, nil
		}
		return convertError(platform.NewPlatformError(
			platform.ErrAPIError,
			fmt.Sprintf("read launch state for reset: %v", readErr),
			"Inspect "+filepath.Join(stateDir, launchStateDir, launchID+".json")+" manually.",
		), WithRecoveryStatus()), nil, nil
	}

	statePath := filepath.Join(stateDir, launchStateDir, launchID+".json")

	// Orphan-delete path: a launch-window token resolved (explicit
	// launchKey, or the staged secret) + the record proves that zcp made the
	// target project. The token stays valid until the user revokes it, so ZCP
	// can still reach the orphan and delete it (not just the state file).
	// Any other project belongs to a person and stays.
	stays := state.givenTargetStays()
	launchKey := ""
	if state.TargetProjectID != "" && state.madeTarget() {
		resolved, stageErr := resolveLaunchWindowToken(ctx, client, sourceProjectID, state, input.LaunchKey)
		if stageErr != nil {
			// A stage-READ failure (no explicit fallback) must NOT silently
			// degrade to the state-file-only delete: that drops the state that
			// tracks the orphan, leaving an undeletable billable project. Refuse
			// and preserve the state so the orphan-delete can still run on retry.
			return convertError(platform.NewPlatformError(
				platform.ErrAPIError,
				fmt.Sprintf("reset could not READ the staged %s secret on %q to reach production project %q, which this launch made: %v", ops.LaunchTokenEnvKey, state.tokenHost(), state.TargetProjectID, stageErr),
				"This is a read failure — the launch's record is kept, so reset can still delete the project; check the source service is reachable (SSH/VPN), then re-call. Pass launchKey=<the launch token> only if the staged secret is genuinely gone.",
			), WithRecoveryStatus()), nil, nil
		}
		launchKey = resolved
	}
	deleteProject := launchKey != ""

	// Build the destructive-ack expectation. Targets carries the target
	// project name (single-item set per launchID); Loss lists the state
	// file and — on the orphan-delete path — the project itself.
	//
	// On the orphan-delete path the project ID is ALSO added to Targets so
	// the ack is scope-bound: ValidateDestructiveAck compares Operation +
	// acknowledgedTargets, so without this an ack minted from a state-file-
	// only refusal (Targets=[name]) would clear a later launchKey call that
	// actually deletes a real Zerops project the agent never saw in any
	// wouldDestroy.projects[]. Adding the ID forces the agent through a fresh
	// refusal whose wouldDestroy lists the project before deletion.
	expected := DiagnosedDestruction{
		Operation: launchResetOperation,
		Targets:   []string{state.TargetProjectName},
		Loss: DestructionLoss{
			LocalFiles: []string{statePath},
		},
	}
	if deleteProject {
		expected.Loss.Projects = []string{state.TargetProjectID}
		expected.Targets = append(expected.Targets, state.TargetProjectID)
	}

	if validateErr := ValidateDestructiveAck(input.ConfirmDestructive, expected); validateErr != nil {
		first := stays
		if deleteProject {
			first = fmt.Sprintf("This deletes production project %s, which this launch made, with its databases and everything added to it since. Ask the person first and acknowledge only on their yes.", state.TargetProjectID)
		}
		var pe *platform.PlatformError
		if first != "" && errors.As(validateErr, &pe) {
			pe.Suggestion = first + " " + pe.Suggestion
		}
		return convertError(validateErr, WithWouldDestroy(&expected), WithRecoveryStatus()), nil, nil
	}

	// Second call with valid ack. Delete the orphan project FIRST (before
	// clearing state) so a failed delete leaves the orphan tracked for a
	// retry rather than stranded with its ID lost.
	var deletedProjectID, deleteProcessID string
	if deleteProject {
		var refusal *mcp.CallToolResult
		deletedProjectID, deleteProcessID, refusal = deleteOrphanProjectConfirmed(ctx, client, launchKey, apiHost, stateDir, state)
		if refusal != nil {
			return refusal, nil, nil
		}
	}

	// Reset means abandonment — delete the staged launch-window secret
	// BEFORE clearing state, mirroring confirm-production's delete-first
	// rule (launch_confirm.go): a failed delete leaves the window
	// honestly trackable (state preserved, completion refused) rather
	// than silently orphaning the secret. Runs regardless of whether a
	// target project was ever created — a no-target reset (e.g. a
	// delegated mint that staged successfully but CreateAndImportProject
	// never ran or failed) must not leave the staged secret behind
	// either; the pre-fix code only resolved/deleted staged credentials
	// on the orphan-delete path.
	var stagedSecretDeleted bool
	if state.tokenHost() != "" {
		// Partial-progress honesty: when the orphan project was already
		// deleted in THIS call, a refusal below must still report that —
		// the retry's wouldDestroy will no longer list the project, and
		// without this note the deletion would look like it never happened.
		progress := ""
		if deletedProjectID != "" {
			progress = fmt.Sprintf(" (production project %s WAS already deleted in this call)", deletedProjectID)
		}
		stageSvc, lookupErr := ops.LookupService(ctx, client, sourceProjectID, state.tokenHost())
		if lookupErr != nil {
			return convertError(platform.NewPlatformError(
				platform.ErrAPIError,
				fmt.Sprintf("reset: locate stage service %q to delete the staged %s secret: %v — state NOT cleared%s", state.tokenHost(), ops.LaunchTokenEnvKey, lookupErr, progress),
				"Fix the lookup cause (service reachable?) and re-call reset; the staged secret must be deleted before state clears.",
			), WithRecoveryStatus()), nil, nil
		}
		deleted, delErr := ops.EnvDeleteServiceKeyIfPresent(ctx, client, stageSvc.ID, ops.LaunchTokenEnvKey)
		if delErr != nil {
			return convertError(platform.NewPlatformError(
				platform.ErrAPIError,
				fmt.Sprintf("reset: delete staged %s secret on %q: %v — state NOT cleared%s", ops.LaunchTokenEnvKey, state.tokenHost(), delErr, progress),
				"Re-call once the env delete can succeed; state clears only after the staged secret is gone.",
			), WithRecoveryStatus()), nil, nil
		}
		stagedSecretDeleted = deleted
	}

	if rmErr := os.Remove(statePath); rmErr != nil && !os.IsNotExist(rmErr) {
		return convertError(platform.NewPlatformError(
			platform.ErrAPIError,
			fmt.Sprintf("delete launch state file: %v", rmErr),
			"Manual cleanup required: rm "+statePath,
		), WithRecoveryStatus()), nil, nil
	}

	note := "State file deleted. Next action=\"start\" workflow=\"launch-production\" will start fresh (the same productionProjectName is free to reuse)."
	switch {
	case deleteProject:
		note += fmt.Sprintf(" Production project %s, which this launch made, was deleted with the launch token (process %s).", deletedProjectID, deleteProcessID)
	case stays != "":
		note += " " + stays + " A new launch into the same project asks what to do with each service whose name is taken."
	case state.TargetProjectID != "":
		// State cleared without a resolvable token (no launchKey and the
		// staged secret is absent), so the project ID is now gone from
		// ZCP's view. The launch token stays valid until the user revokes
		// it — but reset can only delete the orphan when a token resolves
		// IN THE SAME call (before state is cleared).
		note += " The production project " + state.TargetProjectID + " still exists in your Zerops account (billable) — delete it manually in the dashboard. Reset deletes it for you when it can read the staged " + ops.LaunchTokenEnvKey + " secret on the source push service, or when the call passes launchKey=<the launch token>."
	}

	return jsonResult(launchResetReport{
		Operation:           launchResetOperation,
		LaunchID:            launchID,
		SourceProjectID:     sourceProjectID,
		TargetProjectName:   state.TargetProjectName,
		PriorStatus:         state.Status,
		DeletedStateFile:    statePath,
		DeletedProjectID:    deletedProjectID,
		DeleteProcessID:     deleteProcessID,
		StagedSecretDeleted: stagedSecretDeleted,
		Note:                note,
	}), nil, nil
}
