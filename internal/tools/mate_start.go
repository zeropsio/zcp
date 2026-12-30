package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// codeNew is the start's code value for code the agent writes itself.
const codeNew = "new"

// startsMatePlan is whether input is a Mate's start of new parts, which one
// call carries whole (docs/spec-mate.md §2.8b B-9). Adopting and resuming keep
// their own routes.
func startsMatePlan(input WorkflowInput, rt runtime.Info) bool {
	route := workflow.BootstrapRoute(input.Route)
	return rt.MateEnabled && input.Workflow == workflowBootstrap && (route == "" || route == workflow.BootstrapRouteClassic)
}

// mateStartGuide is the answer of a start that carries no plan: the one call
// that does, and what else this project has open. It starts no session.
type mateStartGuide struct {
	Kind            string   `json:"kind"`
	Message         string   `json:"message"`
	AvailableStacks string   `json:"availableStacks,omitempty"`
	AdoptServices   []string `json:"adoptServices,omitempty"`
	// Progress is a start with none of its steps done. The conversation reads an
	// answer without it as an app set up.
	Progress workflow.BootstrapProgress `json:"progress"`
}

// handleMateStart starts new parts in a Mate by one call: the plan in the
// start, its birth, and the steps after it. Whatever bootstrap this
// conversation or an ended one left for the same parts is taken over, so a
// call whose answer was lost, or whose process ended, is sent again as it was.
func handleMateStart(ctx context.Context, engine *workflow.Engine, input WorkflowInput, steps bootstrapSteps, birth *pooledBirth) *mcp.CallToolResult {
	if len(input.Plan) == 0 {
		return mateStartGuidance(ctx, engine, input, steps)
	}
	if strings.TrimSpace(input.Intent) == "" {
		return convertError(platform.NewPlatformError(platform.ErrInvalidParameter,
			"intent is required: it keeps the task and every address the person gave.",
			"Send the same call with intent=\"<the task in the person's words>\"."), WithRecoveryStatus())
	}
	var schemas *schema.Schemas
	if steps.schemaCache != nil {
		schemas = steps.schemaCache.Get(ctx)
	}
	input.Plan = completedMatePlan(input.Plan)
	_, repository, pe := checkPooledPlan(input, schemas, steps.rt.MateEnabled, engine.StateDir())
	if pe != nil {
		return convertError(pe, WithRecoveryStatus())
	}
	targets := pooledPlanTargets(input.Plan)

	state, err := engine.GetState()
	if err != nil && engine.SessionID() != "" {
		return convertError(platform.NewPlatformError(platform.ErrWorkflowActive,
			fmt.Sprintf("What this conversation has open did not read: %v. Nothing was opened, written or imported.", err),
			"Send the same call again. If it says this again, call zerops_workflow action=\"reset\" and then send it: parts that stand are kept."), WithRecoveryStatus())
	}
	if err == nil && state.Bootstrap != nil {
		classic := state.Bootstrap.Route == "" || state.Bootstrap.Route == workflow.BootstrapRouteClassic
		atDiscover := state.Bootstrap.Active && state.Bootstrap.CurrentStepName() == workflow.StepDiscover
		switch {
		case !state.Bootstrap.Active:
			// The answer of this very call was lost: nothing runs twice. Parts
			// deleted since are born again.
			same := samePooledPlan(state.Bootstrap.Plan, targets, repository)
			stand := false
			if same {
				if stand, err = plannedPartsStand(ctx, steps, targets, state.Bootstrap.Plan.Draft != ""); err != nil {
					return convertError(platform.NewPlatformError(platform.ErrAPIError,
						fmt.Sprintf("This start finished before, and whether its parts still stand did not read: %v", err),
						"Nothing was opened, written or imported. Send the same call again."), WithRecoveryStatus())
				}
			}
			said, empty := "", false
			if stand {
				said, empty = birth.codeBesideParts(ctx, state.Bootstrap.Plan, input.Code)
			}
			if stand && !empty {
				plan := state.Bootstrap.Plan
				if plan.Birth != nil {
					if repo, err := hqIdentity(steps.rt).ReadMate(hq.MatePartRepos).Repo(repository); err == nil && repo != nil {
						plan.Birth.GitHubStopped = repo.Origin.Stopped()
					}
				}
				resp := engine.CompletedBootstrap()
				resp.Message = strings.TrimSpace(said+"\n\n"+resp.Message) + "\n\n" + workflow.BuildTransitionMessage(state)
				return bootstrapResult(ctx, resp, engine, steps.client, steps.projectID, steps.rt)
			}
		case !classic && !atDiscover:
			return convertError(platform.NewPlatformError(platform.ErrWorkflowActive,
				fmt.Sprintf("This conversation is adopting services, at step %q; new parts start once that ends.", state.Bootstrap.CurrentStepName()),
				"Finish it as zerops_workflow action=\"status\" says, then send the same call again."), WithRecoveryStatus())
		case classic && (!atDiscover || state.Intent == input.Intent):
			return handleMatePooledPlan(ctx, engine, schemas, input, steps, birth)
		default:
			if err := engine.Reset(); err != nil {
				return convertError(mateStartFailed(err), WithRecoveryStatus())
			}
		}
	}
	if err := workflow.DropInterruptedBootstraps(engine.StateDir(), targets); err != nil {
		return convertError(mateStartFailed(err), WithRecoveryStatus())
	}
	pruneOrphanMetasBeforeBootstrap(ctx, steps.client, steps.projectID, engine.StateDir())
	if _, err := engine.BootstrapStartWithRoute(steps.projectID, input.Intent, workflow.BootstrapRouteClassic, ""); err != nil {
		return convertError(mateStartFailed(err), WithRecoveryStatus())
	}
	return handleMatePooledPlan(ctx, engine, schemas, input, steps, birth)
}

// plannedPartsStand is whether the project still holds every pool of targets,
// and every stage unless they were born on a Draft, whose merge brings it.
func plannedPartsStand(ctx context.Context, steps bootstrapSteps, targets []workflow.BootstrapTarget, onDraft bool) (bool, error) {
	services, err := listExistingServices(ctx, steps.client, steps.projectID, steps.rt)
	if err != nil {
		return false, err
	}
	live := make(map[string]bool, len(services))
	for _, s := range services {
		live[s.Name] = true
	}
	for _, t := range targets {
		if !live[t.Runtime.DevHostname] {
			return false, nil
		}
		for _, stage := range t.Runtime.StageHostnames() {
			if !live[stage] && !onDraft {
				return false, nil
			}
		}
	}
	return true, nil
}

// codeSourceOpenError is a start held back by where its code comes from, asked of
// the person or not said by the call: the bootstrap waits at its plan with
// nothing touched, so it is an answer and no failure.
type codeSourceOpenError struct{ *platform.PlatformError }

func (e codeSourceOpenError) Unwrap() error { return e.PlatformError }

func waitsForCode(why, next string) error {
	return codeSourceOpenError{platform.NewPlatformError(platform.ErrPrerequisiteMissing, why, next)}
}

// mateStartWaits answers a start that codeSourceOpenError holds back, nil for any
// other err: the bootstrap where it stands and what it waits for.
func mateStartWaits(engine *workflow.Engine, err error) *mcp.CallToolResult {
	var open codeSourceOpenError
	if !errors.As(err, &open) {
		return nil
	}
	resp, err := engine.BootstrapStatus()
	if err != nil {
		return nil
	}
	resp.Current, resp.AvailableStacks = nil, ""
	resp.Message = "The start waits. " + open.Message + ". " + open.Suggestion
	return jsonResult(resp)
}

func mateStartFailed(cause error) *platform.PlatformError {
	return platform.NewPlatformError(platform.ErrWorkflowActive,
		fmt.Sprintf("The app did not start: %v. Nothing was opened, written or imported.", cause),
		"Send the same call again; zerops_workflow action=\"status\" shows what is open.")
}

// mateStartGuidance answers a start without a plan: the call that carries it,
// the types it may name, and the services and interrupted bootstraps the
// project holds.
func mateStartGuidance(ctx context.Context, engine *workflow.Engine, input WorkflowInput, steps bootstrapSteps) *mcp.CallToolResult {
	guide, err := workflow.MateStartGuide()
	if err != nil {
		return convertError(platform.NewPlatformError(platform.ErrAPIError, err.Error(), ""), WithRecoveryStatus())
	}
	answer := mateStartGuide{Kind: "start-guide", Message: "Nothing has started: the start carries the plan.\n\n" + guide,
		Progress: workflow.NewBootstrapState().BuildResponse("", input.Intent, engine.Environment()).Progress}
	existing, err := listExistingServices(ctx, steps.client, steps.projectID, steps.rt)
	if err != nil {
		return convertError(platform.NewPlatformError(platform.ErrAPIError,
			fmt.Sprintf("What this project already holds did not read: %v", err), "Send the call again."), WithRecoveryStatus())
	}
	menu, err := engine.BootstrapDiscover(steps.projectID, input.Intent, existing, steps.rt) //nolint:contextcheck,nolintlint // synchronous discovery, as handleBootstrapStart
	if err != nil {
		return convertError(platform.NewPlatformError(platform.ErrAPIError, err.Error(), "Send the call again."), WithRecoveryStatus())
	}
	for _, option := range menu.RouteOptions {
		if option.Route == workflow.BootstrapRouteAdopt {
			answer.AdoptServices = option.AdoptServices
			answer.Message += fmt.Sprintf("\n\nThis project already runs %s without zcp's record. When the task is about them, adopt them instead: `zerops_workflow action=\"start\" workflow=\"bootstrap\" route=\"adopt\" intent=\"...\"`.", strings.Join(option.AdoptServices, ", "))
		}
	}
	for _, s := range workflow.InterruptedBootstraps(engine.StateDir()) {
		answer.Message += fmt.Sprintf("\n\nBootstrap %s (%q) was interrupted. A start that plans its parts takes it over; to go on with it as it was, %s.", s.SessionID, s.Intent, resumeBootstrapWords(s.SessionID))
	}
	stacks := &workflow.BootstrapResponse{}
	populateStacks(ctx, stacks, steps.schemaCache)
	answer.AvailableStacks = stacks.AvailableStacks
	return jsonResult(answer)
}

// codeAddresses is the repository addresses a plan's code may come from: what
// the call's code says, else every address the task names. Code the agent
// writes comes from none.
func codeAddresses(intent, code string) []namedAddress {
	if strings.TrimSpace(code) == "" {
		return repositoryAddresses(intent)
	}
	return repositoryAddresses(code)
}

// namesFile is whether a call's code is a file on this Mate, by its path.
func namesFile(code string) bool { return filepath.IsAbs(strings.TrimSpace(code)) }

// codeFile is the history file code names, with the branch after "#" when no
// file has the whole name.
func codeFile(code string) (path, ref string) {
	code = strings.TrimSpace(code)
	if _, err := os.Stat(code); err == nil {
		return code, ""
	}
	if i := strings.LastIndex(code, "#"); i > 0 {
		return code[:i], code[i+1:]
	}
	return code, ""
}

// historyFileRefusal says why path gives repository no history and what does.
func historyFileRefusal(path string, err error) error {
	next := "Send the same call with code=\"<the path of a git bundle, or of a zip that holds the project's .git folder>\"; a branch of it goes after \"#\". A repository in another form on this Mate becomes one with git bundle create /tmp/app.bundle HEAD, run in it. When the person has only this file, ask them for a whole one (git bundle create app.bundle --all), or, if they do not need the history, bring its files in with code=\"new\"."
	var file *hq.HistoryFileError
	if errors.As(err, &file) && file.NoHistory {
		next = "Send the same call with code=\"new\" and bring its files in as your own first change; tell the person the file held no history."
	}
	return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		fmt.Sprintf("The file %s %v.", filepath.Base(path), err), "Nothing was opened, written or imported. "+next)
}

// historyFile is the file a call says the code comes from: a git bundle or a
// zip with its .git, and the branch or tag of it to take ("" for its HEAD). It
// is the call's alone: a later call names it again.
type historyFile struct {
	path, ref string
	kind      hq.HistoryFileKind
}

func (f *historyFile) name() string { return "the file " + filepath.Base(f.path) }

// takeCode records what the call's code says of where repository's code comes
// from, "" for nothing said. An address outside GitHub can be kept in Mate
// only, so nobody is asked, and the parts' birth lands its history as main
// (keptOutsideGitHub); a history file is answered, for the birth to land; an
// address on GitHub waits for the person's answer (originNamedFirst). What
// zcp recorded for repository before without asking gives way to what this
// call says; a person's answer stays.
func takeCode(stateDir string, repos partRepositories, repository, code string) (*historyFile, error) {
	code = strings.TrimSpace(code)
	switch {
	case code == "":
		return nil, nil //nolint:nilnil // no code said is no file and no failure
	case namesFile(code):
		path, ref := codeFile(code)
		kind, err := hq.ReadHistoryFile(path)
		if err != nil {
			return nil, historyFileRefusal(path, err)
		}
		return &historyFile{path: path, ref: ref, kind: kind}, letGoOfUnasked(stateDir, repository, "")
	case code == codeNew:
		return nil, letGoOfUnasked(stateDir, repository, "")
	}
	named := repositoryAddresses(code)
	if len(named) != 1 {
		return nil, platform.NewPlatformError(platform.ErrInvalidParameter,
			fmt.Sprintf("code=%q is no repository's address.", code),
			"Nothing was opened, written or imported. Send the same call with code=\"new\" when you write the code, or with the https address of the one repository it comes from (one outside GitHub, GitLab, Bitbucket and Codeberg ends in .git), or the path of the git bundle or zip the person attached.")
	}
	if ops.IsGitHubRepository(named[0].URL) {
		return nil, letGoOfUnasked(stateDir, repository, "")
	}
	req, err := ops.NewOriginRequest(named[0].Page, "", repository, "the task names it")
	if err != nil {
		return nil, err
	}
	return nil, takeOutsideAddress(stateDir, repos, req)
}

// takeOutsideAddress records that the code of req's repository comes from its
// address outside GitHub, unless another repository already takes it.
func takeOutsideAddress(stateDir string, repos partRepositories, req ops.OriginRequest) error {
	kept, err := workflow.HQOriginsKept(stateDir, req.URL)
	if err != nil {
		return err
	}
	if len(kept) > 0 {
		rows, err := repos.ReadMate(hq.MatePartRepos).Repos()
		if err != nil {
			return pooledHQError(fmt.Sprintf("Whether the code at %s already comes into another repository is unknown: HQ's state did not read. Nothing was opened, written or imported", req.URL), err)
		}
		if holder := outsideHolder(kept, rows, req.Repo); holder != nil {
			next := fmt.Sprintf("Nothing was opened, written or imported. Send the same call with repository=%q, so the parts are built from that code.", holder.Repo)
			if holder.Unasked {
				next += fmt.Sprintf(" If that is the wrong repository for it and its code is not in yet, withdraw it (`zerops_origin action=\"withdraw\" url=%q repo=%q`) and send this call again.", req.URL, holder.Repo)
			}
			return waitsForCode(fmt.Sprintf("The code at %s already comes into repository %q, and one address comes into one repository, so nothing is built in %q", req.URL, holder.Repo, req.Repo), next)
		}
	}
	if err := letGoOfUnasked(stateDir, req.Repo, req.URL); err != nil {
		return err
	}
	ask, open, err := workflow.ReadHQOriginAsk(stateDir, req.Repo)
	if err != nil {
		return err
	}
	if open && topology.SameRepoURL(ask.URL, req.URL) {
		if err := workflow.EndHQOriginAsk(stateDir, req.Repo); err != nil {
			return err
		}
	}
	if slices.ContainsFunc(kept, func(k workflow.HQOriginKept) bool { return k.Repo == req.Repo && !k.Unasked }) {
		return nil
	}
	return workflow.RecordHQOriginKept(stateDir, workflow.HQOriginAsk{URL: req.URL, Repo: req.Repo, Ref: req.Ref})
}

// letGoOfUnasked takes back every address zcp recorded for repository without
// asking the person, but for the one at except.
func letGoOfUnasked(stateDir, repository, except string) error {
	records, err := workflow.HQOriginLetGo(stateDir, repository)
	if err != nil {
		return err
	}
	for _, l := range records {
		if !l.Unasked || topology.SameRepoURL(l.URL, except) {
			continue
		}
		if err := workflow.RecordHQOriginLetGo(stateDir, workflow.HQOriginAsk{URL: l.URL, Repo: repository, Ref: l.Ref}, true); err != nil {
			return err
		}
	}
	return nil
}
