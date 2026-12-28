package tools

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// prodPipeline names what one production's GitHub Actions delivery puts into
// the repository. Two productions of one repository never share either: the
// second would overwrite the service ids and the token of the first, whose
// releases then stop.
type prodPipeline struct {
	WorkflowPath string `json:"workflowPath"`
	SecretName   string `json:"secretName"`
}

// firstProdPipeline is the repository's only production, or its first. The
// secret's name is not the staged one's (ops.LaunchTokenEnvKey): Zerops
// refuses a variable with a ZEROPS_ prefix, and the repo secret outlives the
// launch window.
func firstProdPipeline() prodPipeline {
	return prodPipeline{WorkflowPath: ".github/workflows/zerops-prod.yml", SecretName: "ZEROPS_TOKEN_PROD"}
}

// ownProdPipeline is a production beside another one of its repository.
func ownProdPipeline(launchID string) prodPipeline {
	id := launchID[:min(8, len(launchID))]
	return prodPipeline{
		WorkflowPath: ".github/workflows/zerops-prod-" + id + ".yml",
		SecretName:   "ZEROPS_TOKEN_PROD_" + strings.ToUpper(id),
	}
}

// writeNewLaunch records a launch before its first write to Zerops, with the
// names its delivery takes in the repository. The first launch of a repository
// takes the plain ones. When that cannot be told, because another launch of
// the repository is starting or a record cannot be read, the launch takes its
// own, which collide with none.
func writeNewLaunch(stateDir string, state *launchState) error {
	pipeline := ownProdPipeline(state.LaunchID)
	if lock, err := tryLaunchLock(stateDir, "repo-"+generateLaunchID(launchRepository(stateDir, state), "")); err == nil {
		defer lock.release()
		if others, err := launchesOfRepository(stateDir, state); err == nil && len(others) == 0 {
			pipeline = firstProdPipeline()
		}
	}
	state.ProdPipeline = &pipeline
	return writeLaunchState(stateDir, state)
}

// prodPipelineOf is the launch's recorded names. A record of an older zcp has
// none: every launch wrote the plain names then, so the repository's newest
// holds them.
func prodPipelineOf(stateDir string, state *launchState) prodPipeline {
	if state.ProdPipeline != nil {
		return *state.ProdPipeline
	}
	others, _ := launchesOfRepository(stateDir, state)
	for _, other := range others {
		if other.ProdPipeline == nil && other.CreatedAt.After(state.CreatedAt) {
			return ownProdPipeline(state.LaunchID)
		}
	}
	return firstProdPipeline()
}

// launchesOfRepository are the other launches of state's repository that have,
// or may have, a production. The error says a record could not be read; the
// launches that could be are returned with it.
func launchesOfRepository(stateDir string, state *launchState) ([]*launchState, error) {
	repository := launchRepository(stateDir, state)
	if repository == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(filepath.Join(stateDir, launchStateDir))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read the launch records: %w", err)
	}
	var others []*launchState
	var unread error
	for _, entry := range entries {
		name := entry.Name()
		launchID := stripJSONSuffix(name)
		if !hasJSONSuffix(name) || name == launchAuditLogName || launchID == state.LaunchID {
			continue
		}
		other, err := readLaunchState(stateDir, launchID)
		if err != nil {
			unread = err
			continue
		}
		made := other.TargetProjectID != "" || (other.CreateSent && other.Status != topology.LaunchStatusFailed)
		if made && launchRepository(stateDir, other) == repository {
			others = append(others, other)
		}
	}
	return others, unread
}

// launchRepository is the owner/repo a launch delivers from, "" when unknown.
// GitHub reads both without case.
func launchRepository(stateDir string, state *launchState) string {
	remote := state.SourceRepoURL
	if remote == "" && state.TargetServiceHostname != "" {
		if meta, err := workflow.FindServiceMeta(stateDir, state.TargetServiceHostname); err == nil && meta != nil {
			remote = meta.RemoteURL
		}
	}
	owner, repo, ok := ops.ParseGitRemoteOwnerRepo(remote)
	if !ok {
		return ""
	}
	return strings.ToLower(owner + "/" + repo)
}

// besideNote names the repository's other productions to a launch that took
// names of its own, "" when there is nothing to say.
func besideNote(stateDir string, state *launchState, pipeline prodPipeline) string {
	others, _ := launchesOfRepository(stateDir, state)
	if pipeline == firstProdPipeline() || len(others) == 0 {
		return ""
	}
	names := make([]string, 0, len(others))
	for _, other := range others {
		theirs := prodPipelineOf(stateDir, other)
		names = append(names, fmt.Sprintf("%q (%s, secret %s)", other.TargetProjectName, theirs.WorkflowPath, theirs.SecretName))
	}
	return fmt.Sprintf("This repository was already launched to %s. Whatever workflow file and secret an earlier production has stay as they are: %q has its own, and one release tag deploys every production of the repository. Only if the person says this launch replaces an earlier one, delete the earlier one's workflow file and secret once this production runs.",
		strings.Join(names, ", "), state.TargetProjectName)
}

// takenStep has the agent look before it writes the plain names: a production
// launched from another Zerops project is in no record here.
func takenStep(state *launchState, pipeline prodPipeline) string {
	if pipeline != firstProdPipeline() {
		return ""
	}
	own := ownProdPipeline(state.LaunchID)
	return fmt.Sprintf("First read %s on the repository's release branch. If it is there and deploys to service ids other than those in workflowFile.content, another production uses it: leave it and its secret alone, and use %s and the secret name %s instead, in the file, in secret.command and in the steps below. ",
		pipeline.WorkflowPath, own.WorkflowPath, own.SecretName)
}
