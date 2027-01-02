package tools

import (
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// launchProcessIDs lists every process the launch recorded for its
// imported services, in their order.
func launchProcessIDs(state *launchState) []string {
	ids := make([]string, 0, len(state.ImportedServices))
	for _, svc := range state.ImportedServices {
		ids = append(ids, svc.ProcessIDs...)
	}
	return ids
}

// launchUnconfirmedWords says a launch is not confirmed yet: what was seen
// to end, which process ids still run, and that the agent follows them by
// id with zerops_process before publishing again. ended and runningSaid may
// be nil when no follow ran in this call.
func launchUnconfirmedWords(projectID string, ended, runningSaid, running []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Not confirmed yet: production project %s has its services imported, and Zerops still runs process %s.",
		projectID, strings.Join(running, ", "))
	if len(runningSaid) > 0 {
		fmt.Fprintf(&b, " (%s.)", strings.Join(runningSaid, "; "))
	}
	if len(ended) > 0 {
		fmt.Fprintf(&b, " Seen to end: %s.", strings.Join(ended, ", "))
	}
	fmt.Fprintf(&b, " Follow them by id with zerops_process (action=wait, processIds=[%s]), then call publish again: it follows the same processes and marks the launch launched only when every one was seen to end. Import or create nothing for this launch meanwhile.",
		strings.Join(running, ", "))
	return b.String()
}

// launchUnfollowedWords says a launch is not confirmed by a call that had no
// launch-window token to read the recorded processes with: whether they
// still run is not known.
func launchUnfollowedWords(projectID string, ids []string) string {
	said := strings.Join(ids, ", ")
	return fmt.Sprintf("Not confirmed yet: production project %s has its services imported. This call had no launch-window token, so whether process %s ended was not read. Follow them by id with zerops_process (action=wait, processIds=[%s]), then call publish again: it follows the same processes and marks the launch launched only when every one was seen to end. Import or create nothing for this launch meanwhile.",
		projectID, said, said)
}

// launchUnconfirmedResponse answers a launch with a process not seen to end:
// status launching, never launched.
func launchUnconfirmedResponse(state *launchState, seen launchFollowSeen) *mcp.CallToolResult {
	return jsonResult(launchProductionResponse{
		Workflow:            workflowLaunchProduction,
		Status:              topology.LaunchStatusLaunching,
		Phase:               workflow.PhaseLaunchProductionActive,
		Guidance:            launchUnconfirmedWords(state.TargetProjectID, seen.Ended, seen.RunningSaid, seen.Running),
		ProductionProjectID: state.TargetProjectID,
		ImportedServices:    state.ImportedServices,
	})
}

const (
	launchImportUnproved    = "The production project exists. Mate cannot verify that its import finished, and the same launch called again answers the same. Ask the person to check its services in Zerops. If they are all there, a person manages production in Zerops from here. If not, a reset of this launch deletes the project, once the person agrees. Mate will not create another project."
	launchReadUnavailable   = "Mate could not check the production project in Zerops. Call the same launch again when access is available. Mate will not create another project."
	launchRecordUnavailable = "Mate could not save the import result. Check the launch state directory, then call the same launch again. Mate will not create another project."
)

func (s *launchState) unansweredCreate() string {
	return fmt.Sprintf("Zerops did not answer whether it made %s. Call the same launch again shortly. Mate will look for it.", s.TargetProjectName)
}

func interruptedLaunchResponse(state *launchState, guidance string) *mcp.CallToolResult {
	return jsonResult(launchProductionResponse{
		Workflow:            workflowLaunchProduction,
		Status:              topology.LaunchStatusLaunching,
		Phase:               workflow.PhaseLaunchProductionActive,
		ProductionProjectID: state.TargetProjectID,
		Guidance:            guidance,
	})
}
