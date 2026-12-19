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
