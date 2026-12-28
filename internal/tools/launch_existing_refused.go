package tools

import (
	"context"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/inventory"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// createdProjectEnv is a project variable this launch sent to a given
// project. processID is empty when Zerops did not answer the write, so
// nothing proves that a variable of that name is this launch's.
type createdProjectEnv struct{ key, processID string }

// endLaunchWithNothingImported ends a launch into a given project that was
// stopped before Zerops took its services: it removes the variables the
// launch created there and its staged token, and records it as failed
// without a target, which a corrected launch replaces. stopped says which
// write ended it, err why.
func endLaunchWithNothingImported(
	ctx context.Context,
	corpus []workflow.KnowledgeAtom,
	source, target platform.Client,
	stateDir string,
	state *launchState,
	created []createdProjectEnv,
	stopped string,
	err error,
) *mcp.CallToolResult {
	project := state.TargetProjectID
	ended := "This launch ended and imported no service."
	removed, left := deleteCreatedProjectEnvs(ctx, target, project, created)
	if len(removed) > 0 {
		ended += " The variables it created in the project are deleted: " + strings.Join(removed, ", ") + "."
	}
	if len(left) > 0 {
		ended += " Variables it may have left in the project: " + strings.Join(left, ", ") + "; the next launch keeps a variable that is already there."
	}
	releaseToken, busy := takeStagedToken(stateDir, state.SourceProjectID, state.tokenHost())
	if busy != nil {
		ended += " Its staged token is left, because another launch of the service is staging or clearing its own; action=\"reset\" deletes it."
	} else {
		defer releaseToken()
		end, unstageErr := unstageLaunchToken(ctx, source, stateDir, state)
		switch stays := end.stays(state.tokenHost()); {
		case unstageErr != nil:
			ended += fmt.Sprintf(" Its staged token could not be deleted (%v); the next launch replaces it and action=\"reset\" deletes it.", unstageErr)
		case stays != "":
			ended += " " + stays
		default:
			ended += " Its staged token is deleted."
		}
	}
	ended += fmt.Sprintf(" Everything else in project %s stays as it was. Fix the cause, then launch again with the same productionProjectName and existingProjectId, and an existingProdToken.", project)

	state.Status = topology.LaunchStatusFailed
	state.LastError = stopped + ": " + formatPlatformErrorForAudit(err)
	state.TargetProjectID = ""
	state.SourceSnapshot = ops.SourceSnapshot{}
	if writeErr := writeLaunchState(stateDir, state); writeErr != nil {
		ended += fmt.Sprintf(" Its record could not be written (%v): clear it with action=\"reset\" first.", writeErr)
	}
	return launchFailedFromPlatformError(corpus, err, topology.BlockerCategoryOther, "existing-project-launch-refused",
		strings.ReplaceAll(stopped, "%", "%%")+": %v. "+strings.ReplaceAll(ended, "%", "%%"))
}

// deleteCreatedProjectEnvs deletes the variables this launch created. A
// created variable is listed only once its process ends, so each is waited
// for first; left names those that may still be in the project.
func deleteCreatedProjectEnvs(ctx context.Context, target platform.Client, projectID string, created []createdProjectEnv) (removed, left []string) {
	mine := make([]string, 0, len(created))
	for _, env := range created {
		if env.processID == "" {
			left = append(left, env.key)
			continue
		}
		if _, err := ops.PollProcess(ctx, target, env.processID, nil); err != nil {
			left = append(left, env.key)
			continue
		}
		mine = append(mine, env.key)
	}
	if len(mine) == 0 {
		return nil, left
	}
	listed, err := inventory.FetchProjectEnvs(ctx, target, projectID)
	if err != nil {
		return nil, append(left, mine...)
	}
	ids := make(map[string]string, len(listed))
	for _, env := range listed {
		ids[env.Key] = env.ID
	}
	for _, key := range mine {
		if ids[key] == "" {
			continue
		}
		proc, err := target.DeleteProjectEnv(ctx, ids[key])
		if err == nil {
			_, err = ops.PollProcess(ctx, target, proc.ID, nil)
		}
		if err != nil {
			left = append(left, key)
			continue
		}
		removed = append(removed, key)
	}
	return removed, left
}

// givenRetryCall is the call that launches again after a launch into a given
// project ended with nothing imported.
func (s *launchState) givenRetryCall() string {
	return fmt.Sprintf(`zerops_workflow action="start" workflow="launch-production" productionProjectName=%q existingProjectId="<the project lastError names>" existingProdToken="<a token of that project>"`, s.TargetProjectName)
}

// importUnanswered says what a launch into a given project does when no
// answer to its import is on record: the reset frees it, and the next launch
// reads the project before it imports.
func (s *launchState) importUnanswered() string {
	return fmt.Sprintf(
		"Zerops may or may not have taken this launch's services into project %s: no answer to the import is recorded. Nothing was sent again. "+
			"To go on, clear this launch with zerops_workflow action=\"reset\" workflow=\"launch-production\" productionProjectName=%q, which removes only its record and its staged token. "+
			"Then launch again: a new launch reads the project's services before any new import and asks about each one whose name is taken.",
		s.TargetProjectID, s.TargetProjectName)
}
