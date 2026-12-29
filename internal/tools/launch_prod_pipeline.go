package tools

import (
	"cmp"
	"fmt"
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

// deliveryID tells one production's delivery from every other of its
// repository, also from one launched under the same name into another project.
func deliveryID(state *launchState) string {
	return generateLaunchID(state.LaunchID, state.TargetProjectID)[:8]
}

// ownProdPipeline is the names of state's production, known once its project
// is. The secret's name is not the staged one's (ops.LaunchTokenKey): Zerops
// refuses a variable with a ZEROPS_ prefix, and the repo secret outlives the
// launch window.
func ownProdPipeline(state *launchState) prodPipeline {
	id := deliveryID(state)
	return prodPipeline{
		WorkflowPath: ".github/workflows/zerops-prod-" + id + ".yml",
		SecretName:   "ZEROPS_TOKEN_PROD_" + strings.ToUpper(id),
	}
}

// takeProject records the launch's production project, and with it the names
// its delivery takes in the repository.
func (s *launchState) takeProject(projectID string) {
	s.TargetProjectID = projectID
	pipeline := ownProdPipeline(s)
	s.ProdPipeline = &pipeline
}

// deliveryKnown reports whether the launch was only ever told its own names.
// An older zcp could give it others, which its repository may still carry.
func (s *launchState) deliveryKnown() bool {
	return s.ProdPipeline != nil && *s.ProdPipeline == ownProdPipeline(s)
}

// hasProduction reports whether the launch has, or may have, a production.
func (s *launchState) hasProduction() bool {
	return s.TargetProjectID != "" || (s.CreateSent && s.Status != topology.LaunchStatusFailed)
}

// prodJob is one production service a release deploys to.
type prodJob struct{ Hostname, ServiceID, Setup string }

// prodJobs are the services of state's production that a release deploys to.
func prodJobs(state *launchState) []prodJob {
	idByName := make(map[string]string, len(state.ImportedServices))
	for _, svc := range state.ImportedServices {
		idByName[svc.Name] = svc.ID
	}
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
	return jobs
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
	return strings.ToLower(ownerRepoOf(remote))
}

// ownerRepoOf is the remote's owner/repo, "" when it names none.
func ownerRepoOf(remote string) string {
	owner, repo, ok := ops.ParseGitRemoteOwnerRepo(remote)
	if !ok {
		return ""
	}
	return owner + "/" + repo
}

// movedFrom are the repository state was launched from and the other one its
// pair pushes to now, "" twice when they are the same. Only the person knows
// which of the two delivers the production.
func movedFrom(meta *workflow.ServiceMeta, state *launchState) (from, to string) {
	from, to = ownerRepoOf(state.SourceRepoURL), ownerRepoOf(meta.RemoteURL)
	if from == "" || strings.EqualFold(from, to) {
		return "", ""
	}
	return from, cmp.Or(to, "no GitHub repository")
}

// movedRepository asks which repository delivers a production whose pair
// moved, "" when it did not.
func movedRepository(meta *workflow.ServiceMeta, state *launchState) string {
	from, to := movedFrom(meta, state)
	if from == "" {
		return ""
	}
	pipeline := ownProdPipeline(state)
	return fmt.Sprintf("%q was launched from %s, and its source pair now pushes to %s. Ask the person which repository delivers this production, and convey its token to neither before they answer. To deliver it from %s, point the pair back with git-push-setup and call the launch again. To deliver it from the other one, the person sets the repository secret %s there themselves, and a workflow at %s on its release branch deploys the production's services with it.",
		state.TargetProjectName, from, to, from, pipeline.SecretName, pipeline.WorkflowPath)
}

// movedDelivery is movedRepository for a launch whose pair delivers through
// GitHub Actions, "" for any other.
func movedDelivery(stateDir string, state *launchState) string {
	if stateDir == "" || state == nil || state.TargetServiceHostname == "" {
		return ""
	}
	meta, err := workflow.FindServiceMeta(stateDir, state.TargetServiceHostname)
	if err != nil || meta == nil || meta.BuildIntegration != topology.BuildIntegrationActions {
		return ""
	}
	return movedRepository(meta, state)
}

// besideNote names the repository's other productions, "" when no record of
// this project shows one.
func besideNote(stateDir string, state *launchState) string {
	repository := launchRepository(stateDir, state)
	others, _, _ := otherLaunches(stateDir, state.LaunchID)
	var names []string
	for _, other := range others {
		if repository != "" && other.hasProduction() && launchRepository(stateDir, other) == repository {
			names = append(names, fmt.Sprintf("%q", other.TargetProjectName))
		}
	}
	if len(names) == 0 {
		return ""
	}
	return fmt.Sprintf("This repository was also launched to %s. The workflow file and secret of every other production stay as they are: %q has its own, and one release tag deploys every production of the repository. Only if the person says this launch replaces an earlier one, delete the earlier one's workflow file and secret once this production runs.",
		strings.Join(names, ", "), state.TargetProjectName)
}

// takenStep has the agent look for the delivery an older zcp may have written
// before it writes one, "" when the launch was only told its own names.
func takenStep(state *launchState, pipeline prodPipeline) string {
	if state.deliveryKnown() {
		return ""
	}
	return fmt.Sprintf("First read every file in .github/workflows on the repository's release branch, because an older zcp may have wired this production already. If one deploys to the service ids in workflowFile.content, keep it, write no second one, and use the secret name it reads instead of %s in secret.command. If none does, use the path and the secret name given here. Leave a workflow that deploys to other service ids, and its secret, alone. ",
		pipeline.SecretName)
}

// restageWords is how a launch whose own token is not staged gets it back.
func restageWords(state *launchState) string {
	words := fmt.Sprintf("repeat the launch call for productionProjectName=%q with its same inputs and launchKey=<this production's token, from the user>", state.TargetProjectName)
	if state.MintedTokenName != "" {
		words += fmt.Sprintf(" (zcp made that token, so the user never saw it: they regenerate %q in the Zerops app, %s, and give the new value)", state.MintedTokenName, launchTokenDashboardURL)
	}
	return words
}

// finishProdCDBlock adds what holds for every pair's delivery block: the
// repository's other productions, and that a closed launch has no staged token
// to convey.
func finishProdCDBlock(stateDir string, state *launchState, pipeline prodPipeline, block map[string]any) map[string]any {
	if note := besideNote(stateDir, state); note != "" {
		block["otherProductions"] = note
	}
	if state.WindowClosedAt.IsZero() {
		return block
	}
	block["secret"] = map[string]any{
		"name":    pipeline.SecretName,
		"source":  "The launch window is closed, so zcp holds no token for this production. The user sets the secret in their own terminal with this production's token; never ask them to paste it here.",
		"command": launchSecretRefreshCommand(stateDir, state),
	}
	if steps, ok := block["steps"].([]string); ok {
		steps[0] = "1. " + takenStep(state, pipeline) + "If the repository has no such secret yet, the user runs secret.command in their own terminal."
	}
	return block
}
