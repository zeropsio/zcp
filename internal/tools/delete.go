package tools

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// DeleteInput is the input type for zerops_delete.
type DeleteInput struct {
	ServiceHostname string `json:"serviceHostname"   jsonschema:"Hostname of the service to delete."`
	Consent         string `json:"consent,omitempty" jsonschema:"serviceHostname again, only once the person agreed to delete it by name."`
}

// deleteResponse wraps the delete process with a poll-timeout signal so a
// timed-out delete is not read as confirmed.
type deleteResponse struct {
	Process  *platform.Process `json:"process,omitempty"`
	TimedOut bool              `json:"timedOut,omitempty"`
	Warning  string            `json:"warning,omitempty"`
	// Production is what production runs of the part a deleted dev copy
	// belonged to, once main took that part out of the app (TakenOutPart).
	Production string `json:"production,omitempty"`
}

// RegisterDelete registers the zerops_delete tool.
// stateDir is the workflow state directory; empty string disables service meta cleanup.
// mounter, when non-nil, enables best-effort SSHFS unmount of the deleted service.
// takenOut, when non-nil, says what production runs of a part main took out
// of the app once a dev copy of it is deleted (TakenOutPart).
func RegisterDelete(srv *mcp.Server, client platform.Client, projectID string, stateDir string, mounter ops.Mounter, rtInfo runtime.Info, takenOut TakenOutPart) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "zerops_delete",
		Description: "Delete a service. This is destructive and permanent. " +
			"IMPORTANT: You MUST have explicit user approval in the current conversation to delete " +
			"THIS SPECIFIC service by name. Never delete proactively — only when the user explicitly asks. " +
			"Without consent naming the service, the call is refused.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Delete a service",
			DestructiveHint: boolPtr(true),
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest, input DeleteInput) (*mcp.CallToolResult, any, error) {
		// Guard: prevent self-deletion when running inside a Zerops container.
		if rtInfo.InContainer && strings.EqualFold(input.ServiceHostname, rtInfo.ServiceName) {
			return convertError(platform.NewPlatformError(
				platform.ErrSelfServiceBlocked,
				fmt.Sprintf("Cannot delete %q — ZCP is running on this service", input.ServiceHostname),
				"Delete this service manually via zcli or Zerops GUI.",
			), WithRecoveryStatus()), nil, nil
		}
		// A change's preview is deleted by the preview pass, never here.
		if err := refuseKeptService(ctx, client, projectID, stateDir, rtInfo.MateEnabled, input.ServiceHostname, ""); err != nil {
			return convertError(err), nil, nil
		}

		// A dev service the pool migration is retiring is deleted there, by
		// the id the retire recorded and after its bundle: a delete here
		// would drop its pair's meta mid-move (docs/spec-workflows.md §13
		// PM-7).
		// A variant-B pair's further dev services and its code volume go
		// with it, the volume last.
		rec, _ := readPoolRetireRecord(stateDir, input.ServiceHostname)
		if rec == nil || !poolRetireInFlight(rec.Phase) {
			rec = poolRetireRecordNaming(stateDir, input.ServiceHostname)
		}
		if rec != nil && poolRetireInFlight(rec.Phase) {
			return convertError(platform.NewPlatformError(
				platform.ErrInvalidUsage,
				fmt.Sprintf("%q is being retired by the pool migration of %s (phase %s): its delete runs there, by the id the retire read, after the bundle of its repository", input.ServiceHostname, rec.Dev, rec.Phase),
				fmt.Sprintf(`Call zerops_workflow workflow="pool-migrate" action="retire" service=%q to resume it.`, rec.Dev),
			), WithRecoveryStatus()), nil, nil
		}

		// zcp never deletes a service without the person's explicit consent
		// to deleting that service by name.
		if input.Consent != input.ServiceHostname {
			return convertError(platform.NewPlatformError(
				platform.ErrConsentRequired,
				fmt.Sprintf("Deleting %q is permanent and needs the person's explicit consent to deleting it by name", input.ServiceHostname),
				fmt.Sprintf("Ask the person whether to delete %q. Only after they agree, call zerops_delete serviceHostname=%q consent=%q.", input.ServiceHostname, input.ServiceHostname, input.ServiceHostname),
			)), nil, nil
		}

		// What production runs of a part main took out is read while the
		// pair's record and its stages still stand, and said once the
		// delete is done.
		var production string
		if takenOut != nil {
			production = takenOut(ctx, input.ServiceHostname)
		}

		// Unmount SSHFS before delete so the service still exists for a clean
		// unmount. A failure does not stop the delete; the result says so.
		var unmountWarning string
		if mounter != nil {
			if _, umErr := ops.UnmountService(ctx, client, projectID, mounter, input.ServiceHostname); umErr != nil {
				unmountWarning = fmt.Sprintf("its SSHFS mount could not be removed before the delete%s: %v", platform.ClassOf(umErr).Note(), umErr)
			}
		}

		proc, err := ops.Delete(ctx, client, projectID, input.ServiceHostname)
		if err != nil {
			return convertError(err, WithRecoveryStatus()), nil, nil
		}
		onProgress := buildProgressCallback(ctx, req)
		finalProc, timedOut := pollManageProcess(ctx, client, proc, onProgress)

		// Best-effort: clean up service meta after successful delete+poll.
		if stateDir != "" && ops.ProcessOutcomeOf(finalProc.Status) == ops.ProcessFinished {
			forgetStageOfSeveral(stateDir, input.ServiceHostname)
			if delErr := workflow.DeleteServiceMeta(stateDir, input.ServiceHostname); delErr != nil {
				fmt.Fprintf(os.Stderr, "zcp: delete service meta %s: %v\n", input.ServiceHostname, delErr)
			}
			if delErr := forgetHQPairState(stateDir, input.ServiceHostname); delErr != nil {
				fmt.Fprintf(os.Stderr, "zcp: %v\n", delErr)
			}
		}

		// Surface a poll timeout so the agent doesn't read a still-running
		// delete as confirmed (the ServiceMeta cleanup above is also skipped
		// on timeout, so the local state intentionally still references it).
		resp := deleteResponse{Process: finalProc, TimedOut: timedOut, Warning: unmountWarning}
		if ops.ProcessOutcomeOf(finalProc.Status) == ops.ProcessFinished {
			resp.Production = production
		}
		if timedOut {
			resp.Warning = joinSentences("delete did not confirm within the poll window — verify with zerops_discover; the service may still be deleting.", unmountWarning)
		}
		var also []string
		if unmountWarning != "" {
			also = append(also, unmountWarning)
		}
		return processResult(resp, finalProc, also...), nil, nil
	})
}

// forgetStageOfSeveral takes a deleted stage out of its pair when the pair
// has others: the pair stays, one part fewer (spec-mate §2.8a.4). A pair's
// only stage is left as it always was. Whether the group recipe's tiers still
// carry the part is the recipe pass's to say (recipePartSteer): status names
// the call while they do, and nothing once a change took it out.
func forgetStageOfSeveral(stateDir, hostname string) {
	meta, err := workflow.FindServiceMeta(stateDir, hostname)
	if err != nil || meta == nil || meta.Hostname == hostname || len(meta.Stages) < 2 {
		return
	}
	if err := workflow.UpdateServiceMeta(stateDir, meta.Hostname, func(m *workflow.ServiceMeta) error {
		m.Stages = slices.DeleteFunc(m.Stages, func(s topology.StageRef) bool { return s.Hostname == hostname })
		return nil
	}); err != nil {
		fmt.Fprintf(os.Stderr, "zcp: forget stage %s of %s: %v\n", hostname, meta.Hostname, err)
	}
}
