package tools

import (
	"cmp"
	"fmt"
	"slices"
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
// repository: also from one launched under the same name into another project,
// or into the same project with other services.
func deliveryID(state *launchState) string {
	target := make([]string, 0, 1+len(state.ImportedServices))
	target = append(target, state.TargetProjectID)
	for _, svc := range state.ImportedServices {
		target = append(target, svc.ID)
	}
	slices.Sort(target[1:])
	return generateLaunchID(state.LaunchID, strings.Join(target, "::"))[:8]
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
	s.takeServices(s.ImportedServices)
}

// takeServices records what the launch imported into its production project.
// The delivery is named after it too.
func (s *launchState) takeServices(services []importedServiceEntry) {
	s.ImportedServices = services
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

// prodDelivery is how one production is delivered, for every text that says it:
// from which repository, by which workflow file and secret. What the record does
// not prove is told as unknown, with where to look, and nothing names a guess.
type prodDelivery struct {
	// repository is the owner/repo that delivers, "" when the record names none
	// or when the pair moved from one repository to the other: only the person
	// knows then which of the two delivers.
	repository, from, to string
	// names are the production's own; known, that it has no other ones. A
	// repository may still carry the ones an older zcp gave it.
	names prodPipeline
	known bool
	// deploysTo is what the production's workflow deploys to.
	deploysTo string
	// foreign are the launch's services that another repository delivers.
	foreign []string
}

func deliveryOf(meta *workflow.ServiceMeta, state *launchState) prodDelivery {
	d := prodDelivery{
		repository: ownerRepoOf(state.SourceRepoURL),
		names:      ownProdPipeline(state),
		known:      state.deliveryKnown(),
		deploysTo:  "production project " + state.TargetProjectID,
	}
	if to := ownerRepoOf(meta.RemoteURL); d.repository != "" && !strings.EqualFold(d.repository, to) {
		d.from, d.to, d.repository = d.repository, cmp.Or(to, "no GitHub repository"), ""
	}
	jobs := prodJobs(state)
	ids := make([]string, 0, len(jobs))
	for _, job := range jobs {
		ids = append(ids, job.ServiceID)
	}
	if len(ids) > 0 {
		d.deploysTo = "service id " + strings.Join(ids, " or ")
	}
	return d
}

// find has the agent look for the workflow an older zcp may have written, "" for
// a production that has its own names only.
func (d prodDelivery) find() string {
	if d.known {
		return ""
	}
	foreign := ""
	if len(d.foreign) > 0 {
		foreign = " But remove from it every step that deploys to service id " + strings.Join(d.foreign, " or ") + ": the code of that service is in another repository, which delivers it."
	}
	return fmt.Sprintf("First read every file in .github/workflows on the repository's release branch: an older zcp may have wired this production already, and zcp does not know under which names. If one deploys to %s, keep it, write no second one, and use the secret name it reads instead of %s.%s Only if none does, use %s and the secret %s. Leave a workflow that deploys to anything else, and its secret, alone. ",
		d.deploysTo, d.names.SecretName, foreign, d.names.WorkflowPath, d.names.SecretName)
}

// writeOnly is the condition on writing the production's workflow file.
func (d prodDelivery) writeOnly() string {
	return stringIf(!d.known, "Only if step 1 found no workflow of this production: ")
}

// moved asks which repository delivers a production whose pair moved, "" when
// it did not.
func (d prodDelivery) moved(state *launchState) string {
	if d.from == "" {
		return ""
	}
	return fmt.Sprintf("%q was launched from %s, and its source pair now pushes to %s. zcp does not know which repository delivers this production: ask the person, and convey its token to neither before they answer. To deliver it from %s, point the pair back with git-push-setup and call the launch again. To deliver it from the other one: %sthe person sets the repository secret themselves, by default %s, and a workflow on the release branch, by default %s, deploys the production's services with it. The secret's value is %s.",
		state.TargetProjectName, d.from, d.to, d.from, d.find(), d.names.SecretName, d.names.WorkflowPath, tokenWords(state))
}

// renewCommand is the user-run command that puts a regenerated token into the
// secret the production's workflow reads.
func (d prodDelivery) renewCommand() string {
	repo, name, where := cmp.Or(d.repository, ownerRepoPlaceholder), d.names.SecretName, ""
	if d.from != "" {
		where = "; " + repo + " is the repository that delivers this production, " + d.from + " or " + d.to + ": ask the person which"
	}
	if !d.known {
		name = "<secret name>"
		where += "; <secret name> is the one read by the workflow in .github/workflows that deploys to " + d.deploysTo
	}
	return fmt.Sprintf("gh secret set %s -b \"<the regenerated token value>\" -R %s  # user-run in their own terminal — the value must not enter this conversation; if this secret was moved into the repository's production environment, add --env production%s", name, repo, where)
}

// regenerateWarning goes with every advice to regenerate a token: nothing
// records which productions were given the same one.
const regenerateWarning = "Regenerating stops every production that was given the same token, so ask the user first whether another one was."

// tokenWords says which token is state's, as far as its record tells. The
// organisation's token list proves nothing: it does not say who uses a token.
// The words end without a full stop, for the caller to go on from.
func tokenWords(state *launchState) string {
	warning := strings.TrimSuffix(regenerateWarning, ".")
	switch {
	case state.MintedTokenName != "":
		return fmt.Sprintf("the one zcp made and named %q, unless the user has since given the launch call another one (a token given only to prod-ops or confirm-production does not replace it). The user never saw the one zcp made: they regenerate it in the Zerops app, %s, to have its value. %s", state.MintedTokenName, launchTokenDashboardURL, warning)
	case state.deliveryKnown():
		return "the one the user gave for this launch"
	default:
		reach := "create projects"
		if state.TargetProjectID != "" {
			reach = "reach project " + state.TargetProjectID
		}
		return fmt.Sprintf("not known to zcp, because this launch's record does not say which token it used. The user looks at %s for the tokens that can %s and says which one it is. %s", launchTokenDashboardURL, reach, warning)
	}
}

// besideNote names the repository's other productions, "" when no record of
// this project shows one.
func besideNote(stateDir string, state *launchState) string {
	repository := launchRepository(stateDir, state)
	others, _, _ := otherLaunches(stateDir, state.LaunchID)
	var names []string
	for _, other := range others {
		if repository != "" && other.hasProduction() && slices.ContainsFunc(launchParts(stateDir, other), func(p launchPart) bool { return launchRepository(stateDir, p.state) == repository }) {
			names = append(names, fmt.Sprintf("%q", other.TargetProjectName))
		}
	}
	if len(names) == 0 {
		return ""
	}
	return fmt.Sprintf("This repository was also launched to %s. The workflow file and secret of every other production stay as they are: %q has its own, and one release tag deploys every production of the repository. Only if the person says this launch replaces an earlier one, delete the earlier one's workflow file and secret once this production runs.",
		strings.Join(names, ", "), state.TargetProjectName)
}

// restageWords is how a launch whose own token is not staged gets it back.
func restageWords(state *launchState) string {
	return fmt.Sprintf("repeat the launch call for productionProjectName=%q with its same inputs and launchKey=<this production's token, from the user>; that token is %s", state.TargetProjectName, tokenWords(state))
}

// finishProdCDBlock adds what holds for every pair's delivery block: the
// repository's other productions, and that a closed launch has no staged token
// to convey.
func finishProdCDBlock(stateDir string, state *launchState, delivery prodDelivery, block map[string]any) map[string]any {
	if note := besideNote(stateDir, state); note != "" {
		block["otherProductions"] = note
	}
	if state.TargetClientID != "" {
		block["earlierWorkflows"] = "This project was given to the launch, so an earlier launch may have a zerops-prod-*.yml of its own for other services of it. Leave that file and its secret alone while a service it deploys to exists. Delete both only once every service it deploys to is gone."
	}
	if state.WindowClosedAt.IsZero() {
		return block
	}
	block["secret"] = map[string]any{
		"name":    delivery.names.SecretName,
		"source":  "The launch window is closed, so zcp holds no token for this production. The user sets the secret in their own terminal with this production's token; never ask them to paste it here. That token is " + tokenWords(state) + ".",
		"command": delivery.renewCommand(),
	}
	if steps, ok := block["steps"].([]string); ok {
		steps[0] = "1. " + delivery.find() + "If the repository has no such secret yet, the user runs secret.command in their own terminal."
	}
	return block
}
