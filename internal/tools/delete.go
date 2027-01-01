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
	ConfirmDestructive *DestructiveAck `json:"confirmDestructive,omitempty" jsonschema:"Once the person agreed to lose the work a refusal named: its wouldDestroy.operation and .targets."`
	ServiceHostname    string          `json:"serviceHostname"              jsonschema:"Hostname of the service to delete."`
	Consent            string          `json:"consent,omitempty"            jsonschema:"serviceHostname again, only once the person agreed to delete it by name."`
}

// deleteResponse wraps the delete process with why its wait was cut short, so
// a delete whose end was not seen is not read as confirmed.
type deleteResponse struct {
	Process *platform.Process `json:"process,omitempty"`
	waitCut
	Warning string `json:"warning,omitempty"`
	// Production is what production runs of the part a deleted dev copy
	// belonged to, once main took that part out of the app (TakenOutPart).
	Production string `json:"production,omitempty"`
	// Setup says that the app's setup keeps the service, with the call that
	// takes it out of there (setupKeepsLine).
	Setup string `json:"setup,omitempty"`
}

// RegisterDelete registers the zerops_delete tool.
// stateDir is the workflow state directory; empty string disables service meta cleanup.
// mounter, when non-nil, enables best-effort SSHFS unmount of the deleted service.
// takenOut, when non-nil, says what production runs of a part main took out
// of the app once a dev copy of it is deleted (TakenOutPart).
func RegisterDelete(srv *mcp.Server, client platform.Client, projectID string, stateDir string, mounter ops.Mounter, rtInfo runtime.Info, takenOut TakenOutPart, opts ...DeleteOption) {
	var cfg deleteConfig
	for _, opt := range opts {
		opt(&cfg)
	}
	addFollowedTool(srv, &mcp.Tool{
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

		// Work only its containers hold is named first, and read again on the
		// confirmed call: what was written since makes the marks another
		// (docs/spec-workflows.md §8 DR-1).
		var saves ops.CopySaves
		defer saves.Close()
		var serviceID string
		checkCopies := cfg.copies != nil && input.ServiceHostname != ""
		if checkCopies {
			services, err := ops.ListProjectServicesDirect(ctx, client, projectID)
			if err != nil {
				return convertError(err), nil, nil
			}
			svc, err := ops.FindUserVisibleService(services, input.ServiceHostname)
			if err != nil {
				return convertError(err), nil, nil
			}
			serviceID = svc.ID
			loss, err := deletedCopies(ctx, saves.ReadWith(cfg.copies()), svc)
			if err != nil {
				return convertError(err), nil, nil
			}
			if len(loss.Loss.UnsavedWork) > 0 {
				if err := ValidateDestructiveAck(input.ConfirmDestructive, loss); err != nil {
					return convertError(err, WithWouldDestroy(&loss)), nil, nil
				}
			}
		}

		// What production runs of a part main took out is read while the
		// pair's record and its stages still stand, and said once the
		// delete is done.
		var production string
		if takenOut != nil {
			production = takenOut(ctx, input.ServiceHostname)
		}
		var setup string
		if rtInfo.MateEnabled && production == "" {
			setup = setupKeepsLine(stateDir, input.ServiceHostname)
		}

		// A person's close the record does not hold yet is read while the
		// service that shows it still stands (docs/spec-workflows.md §8 O3).
		if stateDir != "" {
			if _, _, err := recordMainsPublicAccess(ctx, client, projectID, stateDir, input.ServiceHostname); err != nil {
				return convertError(wrapStageErr("nothing was deleted, call zerops_delete again", err), WithRecoveryStatus()), nil, nil
			}
		}

		if err := saves.Save(ctx); err != nil {
			return convertError(err), nil, nil
		}
		// Unmount SSHFS before delete so the service still exists for a clean
		// unmount. A failure does not stop the delete; the result says so.
		var unmountWarning string
		if mounter != nil {
			if _, umErr := ops.UnmountService(ctx, client, projectID, mounter, input.ServiceHostname); umErr != nil {
				unmountWarning = fmt.Sprintf("its SSHFS mount could not be removed before the delete%s: %v", platform.ClassOf(umErr).Note(), umErr)
			}
		}

		var proc *platform.Process
		var err error
		if checkCopies {
			proc, err = ops.DeleteByID(ctx, client, serviceID)
		} else {
			proc, err = ops.Delete(ctx, client, projectID, input.ServiceHostname)
		}
		kept, err := saves.Sent(err)
		if err != nil {
			return convertError(err, WithRecoveryStatus()), nil, nil
		}
		var call *keptCall
		steps := deleteSteps{ServiceID: serviceID, Hostname: input.ServiceHostname, Process: proc, UnmountWarning: joinSentences(unmountWarning, kept), Production: production, Setup: setup}
		if stateDir != "" {
			ctx = context.WithoutCancel(ctx) // a caller gone leaves no step undone
			call = keepCall(ctx, keptDelete, steps, proc.ID)
			defer call.finish()
		}
		return finishDelete(ctx, client, projectID, stateDir, steps, call, buildProgressCallback(ctx, req)), nil, nil
	})
}

// keptDelete is the tool of a kept delete's record.
const keptDelete = "zerops_delete_by_id"

// deleteSteps is a delete once its process runs: what forgetting the service
// and the answer need.
type deleteSteps struct {
	ServiceID      string            `json:"serviceId,omitempty"`
	Hostname       string            `json:"hostname"`
	Process        *platform.Process `json:"process"`
	UnmountWarning string            `json:"unmountWarning,omitempty"`
	Production     string            `json:"production,omitempty"`
	// Setup says that the app's setup keeps the service (setupKeepsLine).
	Setup string `json:"setup,omitempty"`
}

func finishDelete(ctx context.Context, client platform.Client, projectID, stateDir string, steps deleteSteps, kept *keptCall, onProgress ops.ProgressCallback) *mcp.CallToolResult {
	finalProc, cut := pollManageProcess(ctx, client, steps.Process, onProgress)

	resp := deleteResponse{Process: finalProc, waitCut: cut, Warning: steps.UnmountWarning}
	if cut == (waitCut{}) && ops.ProcessOutcomeOf(finalProc.Status) == ops.ProcessFinished {
		if stateDir != "" {
			warning, again := deleteCheck(ctx, client, projectID, steps, finalProc)
			if warning != "" {
				if kept != nil {
					kept.again = again
				}
				resp.Warning = joinSentences(warning, steps.UnmountWarning)
				return processResult(resp, finalProc)
			}
			forgetStage(stateDir, steps.Hostname)
			if delErr := workflow.DeleteServiceMeta(stateDir, steps.Hostname); delErr != nil {
				fmt.Fprintf(os.Stderr, "zcp: delete service meta %s: %v\n", steps.Hostname, delErr)
			}
			if delErr := forgetHQPairState(stateDir, steps.Hostname); delErr != nil {
				fmt.Fprintf(os.Stderr, "zcp: %v\n", delErr)
			}
		}
		resp.Production = steps.Production
		resp.Setup = steps.Setup
	}
	if cut.TimedOut {
		resp.Warning = joinSentences("delete did not confirm within the poll window — verify with zerops_discover; the service may still be deleting.", steps.UnmountWarning)
	}
	var also []string
	if steps.UnmountWarning != "" {
		also = append(also, steps.UnmountWarning)
	}
	return processResult(resp, finalProc, also...)
}

// A replacement ends the check for good. A later absence of the name
// would say nothing about which service wrote its records.
func deleteCheck(ctx context.Context, client platform.Client, projectID string, steps deleteSteps, final *platform.Process) (warning string, again bool) {
	id := steps.ServiceID
	unknown := fmt.Sprintf("zcp could not verify the service ID for %s and kept its records.", steps.Hostname)
	for _, proc := range []*platform.Process{steps.Process, final} {
		for _, ref := range proc.ServiceStacks {
			if ref.Name != "" && ref.Name != steps.Hostname {
				continue
			}
			if ref.ID == "" {
				continue
			}
			if id != "" && ref.ID != id {
				return unknown, true
			}
			id = ref.ID
		}
	}
	if id == "" {
		return unknown, true
	}
	services, err := ops.ListProjectServicesDirect(ctx, client, projectID)
	if err != nil {
		return fmt.Sprintf("zcp could not read the service list and kept the records for %s.", steps.Hostname), true
	}
	for _, svc := range services {
		if svc.Name == steps.Hostname && svc.ID != "" && svc.ID != id {
			return fmt.Sprintf("Another service now uses %s. zcp kept its records.", steps.Hostname), false
		}
	}
	for _, svc := range services {
		if svc.ID == "" || svc.Name == "" {
			return unknown, true
		}
		if svc.ID == id {
			return fmt.Sprintf("Zerops still lists %s (%s). zcp kept its records until it can confirm deletion.", steps.Hostname, id), true
		}
	}
	return "", false
}

// forgetStage takes from the pair's record what was true of the deleted stage's
// service alone: the verified build integration and whether it answers HTTP. A
// stage of several leaves the pair too (spec-mate §2.8a.4), and a pair's only
// stage stays in it. The group recipe's
// tiers keep the part: the answer names the call that takes it out of them
// (setupKeepsLine).
func forgetStage(stateDir, hostname string) {
	meta, err := workflow.FindServiceMeta(stateDir, hostname)
	if err != nil || meta == nil || !slices.Contains(meta.StageHostnames(), hostname) {
		return
	}
	if err := workflow.UpdateServiceMeta(stateDir, meta.Hostname, func(m *workflow.ServiceMeta) error {
		m.BuildIntegrationVerifiedAt = ""
		delete(m.ServesHTTPByHost, hostname)
		if len(m.Stages) > 1 {
			m.Stages = slices.DeleteFunc(m.Stages, func(s topology.StageRef) bool { return s.Hostname == hostname })
		}
		return nil
	}); err != nil {
		fmt.Fprintf(os.Stderr, "zcp: forget stage %s of %s: %v\n", hostname, meta.Hostname, err)
	}
}
