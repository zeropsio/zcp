package tools

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/auth"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/httpc"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/platform/watch"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// A new Mate stands up from its recipe in one zcp call (docs/spec-mate.md,
// D32). By the time the person's client sends "Stand up development of the
// project.", their browser has imported the Mate's project from the
// application's AI Agent tier — managed services, then zcp, then the
// runtimes, every dev half running and empty (startWithoutCode) and every
// stage half waiting for its first deploy (READY_TO_DEPLOY) — and `zcp
// service mate` is linking the Mate to its HQ. What is left is zcp's:
// read the tier from HQ, adopt each
// pair, put the repository's main into its dev half,
// deploy every dev half at once and answer once they stand, then — on the
// model's second call — each stage once its dev half and the stages above it
// by the tier's priority stand. A part whose dev half is its dev pool is
// recorded as the pair keyed by the pool, its repository in HQ with it, and
// main's head is commit-deployed from zcp into its pool and every stage of it
// that has no build, beside the dev halves (standup_pooled.go). zcp runs that
// pooled path at its own start too (StandupAtBoot); one run at a time per
// project.
//
// Done by the model, that took sixteen minutes on a customer trial
// (2026-09-29): an improvised adopt, then one deploy after another, and a
// stage it could not place. Done here, the model makes one call and is left
// with the part only it can do — starting each dev server, whose command is
// recorded nowhere zcp can read — or, when something fails, with exactly what
// failed and the next call for it: the model is always the backup.
//
// It touches its own project only. The application's stage and production
// are HQ's, and the tier read is the Mate's own, `0 — AI Agent`.

const (
	// standupRuntimeWait bounds the wait for the runtimes the browser imports
	// right before the person signs the agent in: the first turn can arrive
	// while they are still being created.
	standupRuntimeWait = 5 * time.Minute
	// standupReflogIntent heads the stand-up's entry in AGENTS.md's reflog.
	standupReflogIntent = "Stand up development from the group's recipe"
)

// StandupInput is zerops_standup's input: none — the stand-up reads everything
// it needs from the project, the container and HQ.
type StandupInput struct{}

// standupDeps is what a stand-up needs: the batch deploy it shares with
// zerops_deploy_batch (and through it the client, SSH, auth and state), the
// mounter, and the Mate's HQ identity.
type standupDeps struct {
	batch   batchDeployer
	mounter ops.Mounter
	// identity is the Mate's HQ identity: the key it presents, the HQ it
	// addresses and the file its Git credential is read from.
	identity    func() hq.Identity
	runtimeWait time.Duration
	// runtimeContext lets tests expire discovery after a fixture observation.
	runtimeContext func(context.Context, time.Duration) (context.Context, context.CancelFunc)
	// pushes opens the project's push session (ZEROPS-079, ZEROPS-078).
	// session is the call's one session, which the wait for the runtimes and
	// tracking — the call's deploy tracking — read again at; run makes both.
	pushes   watch.Pushes
	session  *standupPushes
	tracking *standupTracking
	// statusPath is the setup status file the stand-up writes its section of
	// ("" writes nothing).
	statusPath string
	// status writes the stand-up's section of statusPath: one per server,
	// across its calls (registerStandup makes it when none is given).
	status *standupStatus
	// source is where a pooled part's commit deploys read main from.
	source ops.DeploySource
	// hqWait bounds the wait on an HQ that does not answer; zero means
	// hqAnswerWait.
	hqWait time.Duration
	// runBound bounds the whole run (zero: none); a row still building at
	// it is failed as unreachable, naming it.
	runBound time.Duration
	// warm tops a pool up to its warm target once it can serve
	// (ops.LeaseWarmPool); nil tops up none.
	warm func(ctx context.Context, pool string)
	// born is the Draft this conversation's plans opened without a lease, by
	// repository (pooled_draft.go); nil remembers none.
	born *bornDrafts
	// readBearer replaces ops.PoolBearer in tests; nil reads it.
	readBearer func(ctx context.Context, pool string) (string, error)
}

// poolWarmer is the top-up over the lease tool's own dependencies.
func poolWarmer(client platform.Client, projectID, stateDir string, mounter ops.Mounter, ssh ops.SSHDeployer, rt runtime.Info) func(ctx context.Context, pool string) {
	deps := LeaseDepsFor(client, projectID, stateDir, ops.NewSwarmFactory(httpc.Within(ops.LeaseCallTimeout)), mounter, ssh, rt)
	return func(ctx context.Context, pool string) { ops.LeaseWarmPool(ctx, deps, pool) }
}

// Standup is a Mate's stand-up as its server holds it: one set of deps and one
// status section, which zerops_standup and a Mate's plan (pooled_part.go)
// share, so both write one section and take one lock.
type Standup struct {
	deps standupDeps
}

// NewStandup is the server's one stand-up. The server makes it only in a
// Mate — a container with ZCP_MATE_ENABLED and an SSH deployer — since only a
// Mate has an application's recipe to stand up from (docs/spec-mate.md §2.0).
func NewStandup(
	client platform.Client,
	httpClient ops.HTTPDoer,
	projectID string,
	sshDeployer ops.SSHDeployer,
	mounter ops.Mounter,
	authInfo *auth.Info,
	logFetcher platform.LogFetcher,
	rtInfo runtime.Info,
	stateDir string,
	devsup DevsupSource,
) *Standup {
	d := standupDeps{
		born: &bornDrafts{},
		batch: batchDeployer{
			client: client, httpClient: httpClient, projectID: projectID, sshDeployer: sshDeployer,
			authInfo: authInfo, logFetcher: logFetcher, rtInfo: rtInfo, stateDir: stateDir, devsup: devsup,
		},
		mounter:     mounter,
		identity:    func() hq.Identity { return hqIdentity(rtInfo) },
		runtimeWait: standupRuntimeWait,
		pushes:      watch.ProjectPushes(authInfo.APIHost, authInfo.Key, platform.ProjectOrg(authInfo.APIHost, authInfo.Key, authInfo.ProjectID)),
		statusPath:  mate.StatusFilePath(),
		source:      ops.NewHQDeploySource(httpClient, hqIdentity(rtInfo)),
		warm:        poolWarmer(client, projectID, stateDir, mounter, sshDeployer, rtInfo),
	}
	d.status = newStandupStatus(d.statusPath)
	return &Standup{deps: d}
}

// RegisterStandup registers zerops_standup on the server's one stand-up.
func RegisterStandup(srv *mcp.Server, s *Standup) {
	registerStandup(srv, s.deps)
}

func registerStandup(srv *mcp.Server, d standupDeps) {
	if d.status == nil {
		d.status = newStandupStatus(d.statusPath)
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name: "zerops_standup",
		Description: "Stands up development from the recipe's AI Agent tier: adopts each dev/stage or pool/stage pair, " +
			"checks main into each dev half, deploys dev halves, stages on a second call; builds main into every unbuilt pool and stage, or failed stage. " +
			"Call it first when the person says \"Stand up development of the project.\" Idempotent: rerun after a fix.",
		Annotations: &mcp.ToolAnnotations{
			Title:           "Stand up development from the recipe",
			IdempotentHint:  true,
			DestructiveHint: boolPtr(true),
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ StandupInput) (*mcp.CallToolResult, any, error) {
		progress := newStandupProgress(buildProgressCallback(ctx, req))
		progress.status = d.status
		result := d.run(ctx, progress)
		progress.quiesce(ctx)
		return result, nil, nil
	})
}

// run is the whole stand-up. A refusal before anything is touched — no
// answer from HQ, no tier, a tier with no pair — is an error result
// naming the fallback; past that, the answer is the per-service report,
// whatever it holds.
// A call that stood development up with the stages queued leaves the
// stand-up running for the call that builds them (awaitStages).
func (d standupDeps) run(ctx context.Context, progress *standupProgress) *mcp.CallToolResult {
	release, held, err := holdStandup(d.batch.stateDir)
	switch {
	case err != nil:
		return standupRefusal(platform.ErrAPIError, fmt.Sprintf("Could not take the project's stand-up: %v.", err), "Nothing was touched. Call zerops_standup again.")
	case !held:
		return textResult(runningStandupLine(d.statusPath))
	}
	defer release()
	return d.runHeld(ctx, progress, func(ctx context.Context, d standupDeps) (*mcp.CallToolResult, string) {
		return d.stand(ctx, progress)
	})
}

// runHeld runs stand once the project's stand-up is held: with the call's
// push session and tracking, which end with it, and the run on the status
// section from its begin to how it ended. A Mate's plan runs its parts'
// birth through it too (pooled_part.go), so a run is one run whoever starts
// it.
func (d standupDeps) runHeld(ctx context.Context, progress *standupProgress, stand func(context.Context, standupDeps) (*mcp.CallToolResult, string)) *mcp.CallToolResult {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	d.session = newStandupPushes(d.pushes)
	d.tracking = newStandupTracking(d.batch, d.session, progress.st())
	progress.st().begin()
	result, standUp := stand(ctx, d)
	switch {
	case result.IsError:
		progress.st().end(refusalText(result))
	case standUp == standupDevelopment:
		progress.st().awaitStages()
	default:
		progress.st().end("")
	}
	return result
}

// stand is the stand-up's work and the report's standUp ("" for a
// refusal); run reports how it ended.
func (d standupDeps) stand(ctx context.Context, progress *standupProgress) (*mcp.CallToolResult, string) {
	// An HQ that does not answer is waited on, bounded (askHQ).
	hqc, src, stop := d.openTier(ctx, progress)
	if stop != nil {
		return stop.result(), ""
	}
	resp := d.standFrom(ctx, hqc, src, progress)
	return jsonResult(resp), resp.StandUp
}

// standFrom stands src's tier up: the pooled rows first, every pair prepared,
// the pooled parts built beside the classic pairs' deploys, and the report.
// The tier is the recipe's for zerops_standup, a plan's parts for a Mate's
// plan (pooled_part.go).
func (d standupDeps) standFrom(ctx context.Context, hqc hq.Client, src standupSource, progress *standupProgress) standupResponse {
	rows := d.startPooledRows(ctx, src)
	pairs, live := d.preparePairs(ctx, hqc, src, progress)
	classic, pooled := pooledPairs(pairs)
	var outcome pooledOutcome
	var wg sync.WaitGroup
	if len(pooled) > 0 {
		wg.Go(func() { outcome = d.buildPooled(ctx, hqc, pooled, live, rows, progress) })
	}
	d.deployAll(ctx, classic, live, src.tier.ProjectEnvs, progress)
	d.observeDevServers(ctx, classic)
	wg.Wait()
	publishMateRuns(ctx, d.batch.client, d.batch.projectID, d.batch.stateDir, d.batch.rtInfo)

	resp := buildStandupResponse(src, pairs, live, outcome)
	resp.Envelope = freshEnvelope(ctx, d.batch.stateDir, d.batch.client, d.batch.projectID, d.batch.rtInfo)
	return resp
}

// standupStop is a stand-up that stopped before touching anything: its words,
// their class, and the code and the way on the agent's answer carries.
type standupStop struct {
	code, message, suggestion string
	class                     platform.ErrorClass
	err                       error // the HQ call that failed, nil for a stop of zcp's own
}

// result is the stop as the agent's answer.
func (s *standupStop) result() *mcp.CallToolResult {
	return convertError(causedError(s.err, s.code, s.message, s.suggestion),
		WithRecovery(&RecoveryHint{Tool: "zerops_standup"}))
}

// openTier opens HQ under the Mate's key and reads the tier.
func (d standupDeps) openTier(ctx context.Context, progress *standupProgress) (hq.Client, standupSource, *standupStop) {
	hqc, err := hq.Open(d.batch.httpClient, d.identity())
	if err != nil {
		return hq.Client{}, standupSource{}, &standupStop{code: platform.ErrPrerequisiteMissing, class: platform.ClassRefused,
			message:    fmt.Sprintf("HQ cannot be asked for this Mate: %v. The stand-up needs HQ to read the recipe and the repositories.", err),
			suggestion: "Nothing was touched. Call zerops_standup again once the Mate's HQ identity is in zcp's environment."}
	}
	src, stop := d.readTier(ctx, hqc, progress)
	return hqc, src, stop
}

// standupSource is the tier a stand-up works from and where it came from:
// the recipe repository of the application appID.
type standupSource struct {
	appID     string
	groupRepo string
	tier      workflow.MateTier
	// tierYAML is the tier as HQ answered it, what a pooled part the project
	// lacks is imported from (importAbsentParts); "" for a plan's parts.
	tierYAML string
	// drafts are the Draft branches a plan's new parts ride on, by their
	// repository's name (docs/spec-mate.md §2.8b B-10): while main lacks the
	// parts' setups their pools are born from the branch's head, and their
	// stages wait for the Draft's merge, neither imported nor built.
	drafts map[string]string
	// foreign are the plan's pools that stood before it and that no record of
	// zcp's names: a person's, whatever becomes of the part (DR-10).
	foreign map[string]bool
}

// pair is p as the stand-up works it: a pair of a Draft's new parts names
// the Draft's branch.
func (s standupSource) pair(p workflow.MateTierPair) *standupPair {
	sp := newStandupPair(p, s.appID)
	sp.draft = s.drafts[p.RepoName]
	sp.foreign = s.foreign[p.Dev.Hostname]
	return sp
}

// noRecipeSuggestion is the way on from an application with no recipe yet
// (SR-NO-RECIPE): with no pair of this Mate's set up and wired to HQ there is
// nothing to compose a recipe from, so the bootstrap sets the parts up; with
// one, the recipe composes from the parts on main, proposed without asking
// once a change bringing a part merges, its merge stands the stages up from
// main — never a bootstrap again, which would set up a part the Mate has.
func noRecipeSuggestion(stateDir string) string {
	var metas []*workflow.ServiceMeta
	if stateDir != "" {
		metas, _ = workflow.ListServiceMetas(stateDir)
	}
	if slices.ContainsFunc(metas, recipeComposable) {
		return "Nothing was touched. The recipe is composed from the parts on main: once a change that brings a part merges, Mate proposes it to the recipe repository without asking, and its merge stands each stage up from main. Do not bootstrap the parts again. To propose the recipe now and read why it is not proposed: zerops_workflow action=\"group-recipe\"."
	}
	return "Nothing was touched. Set the application up from its code instead: zerops_workflow action=\"start\" workflow=\"bootstrap\" route=\"classic\" intent=\"<what the code is>\", whose plan creates each part as a dev pool beside its stage."
}

// recipeRepoHasMain is whether the application's recipe repository has a
// main, as the Mate's state names its repositories: false only when the
// state says it has none — an application made without a recipe — and true
// when the state cannot say.
func recipeRepoHasMain(hqc hq.Client, repo string) bool {
	repos, err := hqc.ReadMate(hq.MatePartRepos).Repos()
	return err != nil || repoHasMain(repos, repo)
}

// repoHasMain is whether repos, the application's repositories as the
// Mate's state names them, give repo a main: false only for a repo listed
// with none, true when the list does not say.
func repoHasMain(repos []hq.MateRepo, repo string) bool {
	for _, r := range repos {
		if r.Name == repo {
			return r.MainHead != nil
		}
	}
	return true
}

// readTier reads the AI Agent tier on main of the recipe repository of the
// application HQ holds the Mate in, and parses it. An HQ that does not answer
// is waited on, bounded (F1); a refusal stops at once with HQ's words (F12).
func (d standupDeps) readTier(ctx context.Context, hqc hq.Client, progress *standupProgress) (standupSource, *standupStop) {
	progress.say("reading the group's recipe")
	src := standupSource{groupRepo: hq.RecipeRepo}
	path := hq.RecipeTierPaths[hq.RecipeTierMate]
	stop := func(code string, err error, message string) *standupStop {
		class := platform.ClassRefused
		if err != nil {
			class = platform.ClassOf(err)
		}
		// With the tier unknown nothing says which path it takes, so the way
		// on is never the classic adopt: it is this stand-up again.
		suggestion := "Nothing was touched. Change what this names, then run zerops_standup again."
		switch {
		case class == platform.ClassUnreachable:
			suggestion = "Nothing was touched: HQ did not answer. Run zerops_standup again once it answers."
		case err != nil:
			suggestion = "Nothing was touched. Change what HQ's refusal names, then run zerops_standup again."
		}
		return &standupStop{code: code, class: class, message: message, suggestion: suggestion, err: err}
	}
	inNoApplication := stop(platform.ErrPrerequisiteMissing, nil,
		"HQ holds this Mate in no application yet, so there is no recipe repository to read the recipe from.")
	var read hq.RecipeTier
	err := d.askHQ(ctx, progress, "the recipe", func(ctx context.Context) (err error) {
		read, err = hqc.Once().RecipeTier(ctx, hq.RecipeTierMate)
		return err
	})
	var refused *hq.RefusedError
	switch {
	case errors.As(err, &refused) && refused.Reason == "mate_not_in_app":
		return standupSource{}, inNoApplication
	case errors.As(err, &refused) && refused.Code == "too_large":
		return standupSource{}, stop(platform.ErrInvalidImportYml, err,
			fmt.Sprintf("%s@%s:%s is larger than HQ reads (%s), so it cannot be stood up from.", src.groupRepo, hqBase, path, hqRefusalWords(refused)))
	case err != nil:
		return standupSource{}, stop(platform.ErrAPIError, err,
			fmt.Sprintf("Could not read %s@%s:%s from HQ: %v.", src.groupRepo, hqBase, path, err))
	}
	if read.State != hq.RecipePresent {
		if !recipeRepoHasMain(hqc, src.groupRepo) {
			s := stop(platform.ErrPrerequisiteMissing, nil,
				fmt.Sprintf("This application has no recipe: its recipe repository %s has no %s, so there is nothing to stand up from.", src.groupRepo, hqBase))
			s.suggestion = noRecipeSuggestion(d.batch.stateDir)
			return standupSource{}, s
		}
		return standupSource{}, stop(platform.ErrPrerequisiteMissing, nil,
			fmt.Sprintf("%s has no %s on %s: the project's recipe is not merged yet, so there is nothing to stand up from.",
				src.groupRepo, path, hqBase))
	}
	var appID string
	err = d.askHQ(ctx, progress, "the Mate's state", func(context.Context) (err error) {
		appID, err = standupApplication(hqc.ReadMate(hq.MatePartApp))
		return err
	})
	if err != nil {
		return standupSource{}, stop(platform.ErrAPIError, err,
			fmt.Sprintf("Could not read the application HQ holds this Mate in: %v.", err))
	}
	src.appID = appID
	// The pairs zcp already records: a variant-B pair among them is read as
	// that pair again, and no other tier sets up a code volume
	// (docs/spec-mate.md §2.8a.4a). Records that cannot be read keep none;
	// the adopt, reading them too, then records nothing (workflow.AdoptPair).
	var recorded []*workflow.ServiceMeta
	if d.batch.stateDir != "" {
		recorded, _ = workflow.ListServiceMetas(d.batch.stateDir)
	}
	tier, err := workflow.ParseMateTier(read.ImportYAML, hqc.Address(), src.appID, recorded...)
	if err != nil {
		s := stop(platform.ErrInvalidImportYml, nil,
			fmt.Sprintf("%s@%s:%s cannot be stood up: %v.", src.groupRepo, hqBase, path, err))
		s.suggestion = fmt.Sprintf("Nothing was touched. Correct %s on a change of your own: zerops_workflow action=\"group-recipe\" branch=\"<a branch of yours>\" title=\"<what it does>\" opens it, push your edit to that branch, and run zerops_standup again once it merged.", path)
		return standupSource{}, s
	}
	src.tier, src.tierYAML = tier, read.ImportYAML
	return src, nil
}

// standupApplication is the application HQ holds the Mate in, from HQ's
// answer to the Mate's state read. The recipe was just read from that
// application's recipe repository, so the repository exists and nothing is
// asked of HQ to make it.
func standupApplication(read hq.MateRead) (string, error) {
	app, err := read.App()
	switch {
	case err != nil:
		return "", err
	case app == nil || *app == "":
		return "", errors.New("HQ named no application")
	}
	return *app, nil
}

// standupRefusal is a stand-up that stopped before touching anything: an
// error result whose way on is the stand-up again once its cause is gone,
// never the classic adopt route, since the tier is not known.
func standupRefusal(code, message, suggestion string) *mcp.CallToolResult {
	return convertError(platform.NewPlatformError(code, message, suggestion),
		WithRecovery(&RecoveryHint{Tool: "zerops_standup"}))
}

// standupPair is one pair's way through the stand-up.
type standupPair struct {
	pair       workflow.MateTierPair
	repository string // appId/name
	dev        *platform.ServiceStack
	// stages are the pair's stages, as the tier orders them.
	stages []*standupStage
	// foreign is standupSource's word of the pair's pool.
	foreign bool
	adopted string // standupNow | standupAlready
	// containers is what holding the pair's dev services at one container
	// changed or could not change, one line each (holdDevContainers).
	containers []string
	wired      string
	// failed is what stopped the pair before any deploy, exactly; next is
	// the model's call for it; failedHost is the half it is about, when one.
	failed, next, failedHost string
	devDeploy                *standupDeploy
	devResult                *ops.DeployResult
	// devRanBefore is a dev half that ran code when the call began: its
	// stage deploys on this call, else on the next.
	devRanBefore bool
	devServer    *standupDevServer
	// codeVolume is a variant-B pair's code volume, nil for any other.
	codeVolume *standupCodeVolume
	// missing is a pair stopped because a half is not in the project: no
	// import created it (F3).
	missing bool
	// failClass is the class of what stopped the pair ("" reads as failed).
	failClass platform.ErrorClass
	// draft is the branch of the Draft whose new part the pair is, "" for a
	// part main holds: its pool is born from the branch's head and its
	// stages wait for the Draft's merge.
	draft string
}

// bornStages are the pair's stages the stand-up imports and builds: none
// for a Draft's new part, whose stage comes with its merge (B-10).
func (p *standupPair) bornStages() []workflow.MateTierRuntime {
	if p.draft != "" {
		return nil
	}
	return p.pair.Stages
}

// appID is the application the pair's repository is in.
func (p *standupPair) appID() string {
	app, _, _ := strings.Cut(p.repository, "/")
	return app
}

// failedClass is the class of what stopped the pair.
func (p *standupPair) failedClass() platform.ErrorClass {
	if p.failClass != "" {
		return p.failClass
	}
	return platform.ClassFailed
}

// standupStage is one stage of a pair through the stand-up.
type standupStage struct {
	rt     workflow.MateTierRuntime
	deploy *standupDeploy
}

// newStandupPair is a tier pair at the start of the stand-up.
func newStandupPair(p workflow.MateTierPair, appID string) *standupPair {
	sp := &standupPair{pair: p, repository: appID + "/" + p.RepoName}
	for _, rt := range p.Stages {
		sp.stages = append(sp.stages, &standupStage{rt: rt})
	}
	return sp
}

// stoodUp is a pair whose development and every stage run code.
func (p *standupPair) stoodUp() bool {
	if !p.devStands() {
		return false
	}
	for _, st := range p.stages {
		if !st.deploy.running() {
			return false
		}
	}
	return true
}

// stagesQueued is a pair still standing whose stages run code or wait for
// the next call, at least one of them waiting.
func (p *standupPair) stagesQueued() bool {
	queued := false
	for _, st := range p.stages {
		switch {
		case st.deploy.running():
		case st.deploy != nil && st.deploy.Status == standupQueued:
			queued = true
		default:
			return false
		}
	}
	return p.failed == "" && queued
}

// devStands is a pair whose development runs: its dev half, and for a
// variant-B pair every further dev service on the filled code volume.
func (p *standupPair) devStands() bool {
	return p.failed == "" && p.devDeploy.running() && p.codeVolume.devStands()
}

// fail stops the pair with what failed and the model's next step.
func (p *standupPair) fail(what, next string) {
	if p.failed == "" {
		p.failed, p.next = what, next
	}
}

// preparePairs takes every pair of the tier to the point it can deploy: its
// services settled and present, adopted, its dev half mounted, its
// repository's `main` checked out. A pair that cannot get there
// is stopped with what failed; the others go on.
func (d standupDeps) preparePairs(ctx context.Context, hqc hq.Client, src standupSource, progress *standupProgress) ([]*standupPair, map[string]*platform.ServiceStack) {
	pairs := make([]*standupPair, 0, len(src.tier.Pairs))
	for _, p := range src.tier.Pairs {
		pairs = append(pairs, src.pair(p))
	}
	d.importAbsentParts(ctx, src, pairs, progress)
	live, err := d.awaitRuntimes(ctx, src.tier, progress)
	if err != nil {
		for _, sp := range pairs {
			sp.fail(fmt.Sprintf("could not list this project's services: %v", err), "Retry zerops_standup; if it persists, check the API with zerops_discover.")
		}
		return pairs, live
	}
	if d.settle(ctx, src.tier, live, progress) {
		if fresh, err := d.liveServices(ctx); err == nil {
			live = fresh
		}
	}

	var adoptedNow []workflow.BootstrapTarget
	for _, sp := range pairs {
		sp.dev = live[sp.pair.Dev.Hostname]
		if sp.failed != "" || !d.presentAndRunning(sp, src, live) {
			continue
		}
		if target, now := d.adopt(sp, managedDependencies(src.tier, live)); now {
			adoptedNow = append(adoptedNow, target)
		}
		// A recorded dev half runs one container (§8 O7); a dev pool's
		// containers are leased, never held.
		if sp.failed == "" && !sp.pair.DevPool {
			hosts := []string{sp.pair.Dev.Hostname}
			for _, rt := range sp.pair.DevServices {
				hosts = append(hosts, rt.Hostname)
			}
			sp.containers = holdDevContainers(ctx, d.batch.client, d.batch.projectID, d.batch.stateDir, hosts)
		}
	}
	d.recordReflog(adoptedNow)

	// A pooled part has no container to check out into: its builds are
	// commit deploys (standup_pooled.go).
	for _, sp := range pairs {
		if sp.failed == "" && !sp.pair.DevPool {
			d.mountDevHalf(ctx, sp)
		}
	}

	var wg sync.WaitGroup
	for _, sp := range pairs {
		if sp.failed != "" {
			continue
		}
		wg.Go(func() { d.wire(ctx, hqc, src.appID, sp, progress) })
	}
	wg.Wait()
	for _, sp := range pairs {
		if sp.failed == "" && sp.pair.CodeVolume != "" {
			d.recordCodeVolumeMount(sp)
		}
	}
	for _, sp := range pairs {
		if sp.failed == "" || sp.pair.DevPool {
			continue
		}
		host := sp.failedHost
		if host == "" {
			host = sp.pair.Dev.Hostname
		}
		progress.st().step(host, mate.StepBuild, mate.StepFailed, "", sp.failed)
	}
	return pairs, live
}

// importAbsentParts imports, from the tier, each pooled part's pool and stage
// the project lacks — one import per part, so one part's refusal leaves the
// others theirs — the import a new Mate's birth gives the part
// (ops.TierServicesImport). A part added to the application after the Mate
// was made is the usual case: every Mate of an application carries every
// part. A service the project holds, one still being created among them, is
// never imported again. Before the first import, the tier's project
// variables the project lacks are added, once (ops.AddTierProjectVariables):
// the new part may read one that came into the tier with it, and one the
// project holds keeps its value. A refused import, or variables that could
// not be added, stop the part with the platform's words; the run's wait
// (awaitRuntimes) then takes what was imported from created to built, like
// the birth's own.
func (d standupDeps) importAbsentParts(ctx context.Context, src standupSource, pairs []*standupPair, progress *standupProgress) {
	if src.tierYAML == "" || !slices.ContainsFunc(src.tier.Pairs, func(p workflow.MateTierPair) bool { return p.DevPool }) {
		return
	}
	live, err := d.liveServices(ctx)
	if err != nil {
		return // awaitRuntimes reads the project again and stops every pair on it
	}
	var (
		variablesTried bool
		variablesErr   error
	)
	for _, sp := range pairs {
		absent := pooledServicesToImport(sp.pair, live)
		if len(absent) == 0 {
			continue
		}
		next := fmt.Sprintf("Fix what the platform names, then call zerops_standup again; it imports what the project still lacks from %s's %s.", src.groupRepo, hq.RecipeTierPaths[hq.RecipeTierMate])
		refuse := func(class platform.ErrorClass, cause string) {
			sp.failedHost, sp.failClass = absent[0], class
			sp.fail(cause, next)
		}
		if !variablesTried {
			variablesTried = true
			// What the new part reads may be a service or a variable that came into
			// the tier with it. A part that runs already may read the variable too:
			// the pass over main's previews restarts it from this record.
			client := gaining(d.batch.client, d.batch.stateDir, slices.Collect(maps.Keys(live)))
			var keys, added []string
			keys, added, variablesErr = addTierToProject(ctx, client, d.batch.projectID, d.batch.stateDir, bearerService(d.batch.rtInfo), src.tierYAML)
			if len(keys) > 0 {
				progress.say("added the tier's project variables " + strings.Join(keys, ", ") + ": this project lacked them")
			}
			if len(added) > 0 {
				progress.say("created " + strings.Join(added, ", ") + " from the tier: this project lacked them")
			}
		}
		if variablesErr != nil {
			refuse(platform.ClassOf(variablesErr), fmt.Sprintf("could not add the tier's services and project variables before importing %s: %s", strings.Join(absent, ", "), platform.WordsOf(variablesErr)))
			continue
		}
		content, err := ops.TierServicesImport(src.tierYAML, absent)
		if err != nil {
			refuse(platform.ClassFailed, fmt.Sprintf("could not write the import of %s from the tier: %v", strings.Join(absent, ", "), err))
			continue
		}
		progress.say("importing " + strings.Join(absent, ", ") + " from the tier: this project lacks them")
		if _, err := ops.Import(ctx, d.batch.client, d.batch.projectID, content, "", bearerService(d.batch.rtInfo)); err != nil {
			refuse(platform.ClassOf(err), fmt.Sprintf("the import of %s from the tier failed: %s", strings.Join(absent, ", "), platform.WordsOf(err)))
		}
	}
}

// pooledServicesToImport names a pooled pair's pool and stages the project
// lacks; a classic pair's halves are the birth's to import, and a service the
// project holds, whatever its state, is never imported again.
func pooledServicesToImport(p workflow.MateTierPair, live map[string]*platform.ServiceStack) []string {
	if !p.DevPool {
		return nil
	}
	var absent []string
	for _, rt := range append([]workflow.MateTierRuntime{p.Dev}, p.Stages...) {
		if live[rt.Hostname] == nil {
			absent = append(absent, rt.Hostname)
		}
	}
	return absent
}

// awaitRuntimes reads the project's services until every pair's halves are
// up, looking again by a wait's clock (watch.LookPause), sooner at each of the
// project's pushes — the call's session, opened at the wait's first look that
// finds a half not up — and once more when the wait is up, and answers the
// last look. A look Zerops did not answer is made again, as in every wait
// (BW-ASK); only the last one's error is the wait's.
func (d standupDeps) awaitRuntimes(ctx context.Context, tier workflow.MateTier, progress *standupProgress) (map[string]*platform.ServiceStack, error) {
	deadline := d.runtimeContext
	if deadline == nil {
		deadline = context.WithTimeout
	}
	waitCtx, stop := deadline(ctx, d.runtimeWait)
	defer stop()
	start := time.Now()
	var (
		wakes <-chan struct{}
		live  map[string]*platform.ServiceStack
	)
	for {
		look, err := d.liveServices(ctx)
		switch {
		case err != nil && (ctx.Err() != nil || platform.ClassOf(err) != platform.ClassUnreachable):
			return nil, err
		case err != nil:
			progress.say("waiting for the project's services: Zerops did not answer, asking again")
		default:
			live = look
			pending := runtimesNotUp(tier, live)
			if len(pending) == 0 {
				return live, nil
			}
			progress.say("waiting for the import to finish creating " + strings.Join(pending, ", "))
		}
		if wakes == nil {
			wakes = d.session.wake(ctx)
		}
		select {
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return d.liveServices(ctx)
		case <-wakes:
		case <-time.After(watch.LookPause(time.Since(start))):
		}
	}
}

// standupPushes is one stand-up call's push session (watch.Pushes): opened
// at the call's first wait on the project and held until the call's context
// ends (run cancels it as the call returns). Its readers take turns — the
// wait for the runtimes, then the call's deploy tracking — so a wake is never
// split between two.
type standupPushes struct {
	open  watch.Pushes
	once  sync.Once
	wakes <-chan struct{}
}

func newStandupPushes(open watch.Pushes) *standupPushes {
	return &standupPushes{open: open}
}

// wake answers the session's wakes, opening it at the call's first wait for
// as long as the call's ctx lives.
func (p *standupPushes) wake(ctx context.Context) <-chan struct{} {
	p.once.Do(func() { p.wakes = p.open(ctx) })
	return p.wakes
}

// runtimesNotUp names every half the stand-up still waits for: a dev half
// not running yet, or for a pooled part a pool or stage still being created
// (F2). A pool has no container until a lease asks for one, so nothing of it
// runs. A half the project does not hold is never waited for: an import
// creates every service it makes at its start, so one missing while zcp runs
// comes from no import in flight — a pooled part the project lacks is
// imported before the wait (importAbsentParts) — and presentAndRunning names
// the import of what is still missing.
func runtimesNotUp(tier workflow.MateTier, live map[string]*platform.ServiceStack) []string {
	var pending []string
	for _, p := range tier.Pairs {
		for _, dev := range append([]workflow.MateTierRuntime{p.Dev}, p.DevServices...) {
			if svc := live[dev.Hostname]; svc != nil && ((!p.DevPool && !svc.IsLive()) || (p.DevPool && serviceBeingCreated(svc.Status))) {
				pending = append(pending, dev.Hostname)
			}
		}
		for _, stage := range p.Stages {
			// A pooled part's stage takes a commit deploy only once created.
			if svc := live[stage.Hostname]; svc != nil && p.DevPool && serviceBeingCreated(svc.Status) {
				pending = append(pending, stage.Hostname)
			}
		}
	}
	return pending
}

// pairHosts is every service of the pair: its dev half, its further dev
// services, its stages.
func pairHosts(p workflow.MateTierPair) []string {
	hosts := make([]string, 0, 1+len(p.DevServices)+len(p.Stages))
	hosts = append(hosts, p.Dev.Hostname)
	for _, rt := range append(slices.Clone(p.DevServices), p.Stages...) {
		hosts = append(hosts, rt.Hostname)
	}
	return hosts
}

// liveServices reads the project's services straight from the database — the
// only read that tells a runtime imported empty from a deployed one. A
// change's preview is passed by: it never stands for a tier's half.
func (d standupDeps) liveServices(ctx context.Context) (map[string]*platform.ServiceStack, error) {
	services, err := ops.ListProjectServicesDirect(ctx, d.batch.client, d.batch.projectID)
	if err != nil {
		return nil, fmt.Errorf("list services: %w", err)
	}
	if services, err = passPreviews(ctx, d.batch.client, d.batch.rtInfo.MateEnabled, services); err != nil {
		return nil, fmt.Errorf("list services: %w", err)
	}
	live := make(map[string]*platform.ServiceStack, len(services))
	for i := range services {
		live[services[i].Name] = &services[i]
	}
	return live, nil
}

// settle waits for whatever is still in flight on the classic pairs' halves
// and the managed services the tier reaches, so no classic pair is adopted
// mid-import and no deploy runs its init commands against a database still
// starting. A pooled part is never waited on here: its own goroutine waits on
// its own build in flight (commitDeployOne), and the other parts go on.
// Reports whether it waited.
func (d standupDeps) settle(ctx context.Context, tier workflow.MateTier, live map[string]*platform.ServiceStack, progress *standupProgress) bool {
	idToHost := map[string]string{}
	add := func(hostname string) {
		if svc := live[hostname]; svc != nil {
			idToHost[svc.ID] = hostname
		}
	}
	for _, p := range tier.Pairs {
		if p.DevPool {
			continue
		}
		for _, host := range pairHosts(p) {
			add(host)
		}
	}
	for _, s := range tier.Skipped {
		if s.Reason == workflow.MateTierSkipManaged {
			add(s.Hostname)
		}
	}
	activity, err := ops.ProjectActivity(ctx, d.batch.client, d.batch.projectID, idToHost)
	if err != nil || len(activity) == 0 {
		return false
	}
	var ids, hosts []string
	for host, liveOps := range activity {
		hosts = append(hosts, host)
		for _, op := range liveOps {
			ids = append(ids, op.ProcessID)
		}
	}
	progress.say("waiting for the build or import in flight on " + strings.Join(hosts, ", "))
	if _, err := ops.WaitProcesses(ctx, d.batch.client, ids, progress.callback()); err != nil {
		fmt.Fprintf(os.Stderr, "zcp: stand-up: wait for the work in flight: %v\n", err)
	}
	return true
}

// presentAndRunning stops a pair a half of which the project does not hold,
// a pooled pair a half of which Zerops still creates, or a classic pair whose
// dev half is not running: the repository is checked out INTO the dev half, so
// it must be up, and a runtime imported without startWithoutCode is not. A
// missing half came from no import — the import that made the Mate left it
// out, or was refused — so the model imports it from the tier with zcp's own
// import, shaped the way the browser imports it.
func (d standupDeps) presentAndRunning(sp *standupPair, src standupSource, live map[string]*platform.ServiceStack) bool {
	p := sp.pair
	type half struct {
		rt  workflow.MateTierRuntime
		dev bool
	}
	halves := make([]half, 0, 1+len(p.DevServices)+len(p.Stages))
	halves = append(halves, half{p.Dev, true})
	for _, rt := range p.DevServices {
		halves = append(halves, half{rt, true})
	}
	for _, rt := range sp.bornStages() {
		halves = append(halves, half{rt, false})
	}
	for _, half := range halves {
		if svc := live[half.rt.Hostname]; svc != nil {
			if p.DevPool && serviceBeingCreated(svc.Status) {
				sp.failedHost, sp.failClass = half.rt.Hostname, platform.ClassUnreachable
				sp.fail(fmt.Sprintf("%s is still being created (%s) after %s", half.rt.Hostname, svc.Status, d.runtimeWait), standupCallAgain)
				return false
			}
			continue
		}
		shape := "a stage half is imported with no build, waiting for its first deploy"
		entry := fmt.Sprintf("services: [{hostname: %s, type: %s}]", half.rt.Hostname, half.rt.Type)
		switch {
		case half.dev && p.DevPool:
			shape = "a part's dev pool is imported with no build and no container until a lease asks for one"
			entry = fmt.Sprintf("services: [{hostname: %s, type: %s, minContainers: 0, maxContainers: 3}]", half.rt.Hostname, half.rt.Type)
		case half.dev:
			shape = "a dev half is imported running and empty, its build taken out"
			entry = fmt.Sprintf("services: [{hostname: %s, type: %s, startWithoutCode: true}]", half.rt.Hostname, half.rt.Type)
		}
		sp.failedHost, sp.missing = half.rt.Hostname, true
		sp.fail(fmt.Sprintf("%s is not in this project: no import created it", half.rt.Hostname),
			fmt.Sprintf("Import it from the tier with zerops_import content=%q (%s; add its vault and scaling from %s's %s entry), then call zerops_standup again.",
				entry, shape, src.groupRepo, hq.RecipeTierPaths[hq.RecipeTierMate]))
		return false
	}
	if !p.DevPool && !sp.dev.IsLive() {
		sp.failedHost = p.Dev.Hostname
		sp.fail(fmt.Sprintf("%s is %s, not running, after %s: a dev half is imported running and empty (startWithoutCode: true) so its repository can be checked out into it", p.Dev.Hostname, sp.dev.Status, d.runtimeWait),
			fmt.Sprintf("Start it (zerops_manage action=\"start\" serviceHostname=%q) or wait for its import to finish, then call zerops_standup again.", p.Dev.Hostname))
		return false
	}
	return true
}

// adopt records the pair as the adopt route would (workflow.AdoptPair).
// Returns the target and whether it was adopted by this call.
func (d standupDeps) adopt(sp *standupPair, deps []workflow.Dependency) (workflow.BootstrapTarget, bool) {
	p := sp.pair
	stages := make([]topology.StageRef, 0, len(p.Stages))
	for _, s := range p.Stages {
		stages = append(stages, topology.StageRef{Hostname: s.Hostname, SetupName: s.Setup})
	}
	target := workflow.BootstrapTarget{
		Runtime: workflow.RuntimeTarget{
			DevHostname:      p.Dev.Hostname,
			Stages:           stages,
			Type:             p.Dev.Type,
			BootstrapMode:    topology.PlanModeStandard,
			IsExisting:       true,
			PrimarySetupName: p.Dev.Setup,
			PublicAccess:     p.PublicAccess,
			ClosedHalves:     p.ClosedHalves(),
		},
		Dependencies: deps,
	}
	if first := p.FirstStage(); !topology.TypesAreEquivalent(p.Dev.Type, first.Type) {
		target.Runtime.StageType = first.Type
	}
	existing, _ := workflow.ReadServiceMeta(d.batch.stateDir, p.Dev.Hostname)
	target.Runtime.CodeVolume = tierCodeVolume(p, existing)
	already := existing != nil && existing.IsComplete() && existing.DevIsPool() == p.DevPool
	for _, s := range p.Stages {
		already = already && isStageOf(existing, s.Hostname)
	}
	date := time.Now().UTC().Format("2006-01-02")
	adoptPair := func() error { return workflow.AdoptPair(d.batch.stateDir, target, date) }
	if p.DevPool {
		id := sp.dev.ID
		if sp.foreign || existing != nil && existing.DevPool != nil && existing.DevPool.ServiceID == "" {
			id = ""
		}
		adoptPair = func() error { return workflow.AdoptPoolPair(d.batch.stateDir, target, id, date) }
	}
	if err := adoptPair(); err != nil {
		next := "Adopt the pair by hand with zerops_workflow action=\"start\" workflow=\"bootstrap\" route=\"adopt\" and an explicit standard plan for it."
		if p.DevPool {
			// The adopt route never keys a pair on a pool (PS-2).
			next = "Fix what the error names, then call zerops_standup again: only the stand-up records a part's dev pool with its stage, never the adopt route."
		}
		sp.fail(fmt.Sprintf("adopting %s→%s failed: %v", p.Dev.Hostname, strings.Join(stageHostnames(p), "+"), err), next)
		return target, false
	}
	if already {
		sp.adopted = standupAlready
		return target, false
	}
	sp.adopted = standupNow
	return target, true
}

// stageHostnames is the hostname of every stage of the pair, in order.
func stageHostnames(p workflow.MateTierPair) []string {
	out := make([]string, 0, len(p.Stages))
	for _, s := range p.Stages {
		out = append(out, s.Hostname)
	}
	return out
}

// managedDependencies are the tier's managed services the project holds, as
// the adopt route attaches them: shared, existing.
func managedDependencies(tier workflow.MateTier, live map[string]*platform.ServiceStack) []workflow.Dependency {
	var deps []workflow.Dependency
	for _, s := range tier.Skipped {
		if s.Reason == workflow.MateTierSkipManaged && live[s.Hostname] != nil {
			deps = append(deps, workflow.Dependency{Hostname: s.Hostname, Type: s.Type, Resolution: workflow.ResolutionExists})
		}
	}
	return deps
}

// recordReflog appends the pairs this call adopted to AGENTS.md's reflog,
// the record the adopt route's close leaves too. Best-effort.
func (d standupDeps) recordReflog(targets []workflow.BootstrapTarget) {
	if len(targets) == 0 || d.batch.stateDir == "" {
		return
	}
	agentsMD := filepath.Join(projectRootFromState(d.batch.stateDir), "AGENTS.md")
	if err := workflow.AppendReflogEntry(agentsMD, standupReflogIntent, targets, "zerops_standup", time.Now().UTC().Format("2006-01-02")); err != nil {
		fmt.Fprintf(os.Stderr, "zcp: stand-up reflog: %v\n", err)
	}
}

// mountDevHalf mounts the pair's dev half where the deploy's pre-flight
// reads its zerops.yaml and the Mate's app reads its files, and gives it the
// repository the checkout lands in — what the adopt route's provision does.
func (d standupDeps) mountDevHalf(ctx context.Context, sp *standupPair) {
	host := sp.pair.Dev.Hostname
	// A container the import only just started may not take SSH yet, and
	// every step from here on is SSH.
	if err := ops.WaitSSHReady(ctx, d.batch.sshDeployer, host); err != nil {
		// The probe's own words and class: refused, unreachable or failed
		// tell different causes apart.
		sp.failedHost, sp.failClass = host, platform.ClassOf(err)
		sp.fail(fmt.Sprintf("SSH into %s (%s): %v", host, sp.failClass, err),
			fmt.Sprintf("Fix what the error names (zerops_logs serviceHostname=%q shows the container), then call zerops_standup again.", host))
		return
	}
	if d.mounter != nil {
		if _, err := ops.MountService(ctx, d.batch.client, d.batch.projectID, d.mounter, host); err != nil {
			sp.failedHost = host
			sp.fail(fmt.Sprintf("could not mount %s: %v — its deploy reads zerops.yaml there", host, err),
				fmt.Sprintf("Mount it with zerops_mount action=\"mount\" serviceHostname=%q, then call zerops_standup again.", host))
			return
		}
	}
	if err := ops.InitServiceGit(ctx, d.batch.sshDeployer, host); err != nil {
		fmt.Fprintf(os.Stderr, "zcp: stand-up: InitServiceGit %s: %v\n", host, err)
	}
	if sp.adopted == standupNow {
		adoptRepoBaseline(ctx, d.batch.client, d.batch.projectID, d.batch.sshDeployer, d.batch.stateDir, host)
	}
}

// wire puts the recipe's repository into the pair's dev half on its `main` —
// the repository of the recipe's name in HQ, git-push to it, main fetched and
// checked out (wireHQPair, the reconcile's own
// wiring) — unless an earlier pass did; a pool pair's is recorded on the pool,
// which its commit deploys and every lease read (recordPoolRepository).
// A repository the recipe names that
// the application appID does not have is refused before HQ is asked for it:
// HQ makes what it is asked for. It holds the pair's checkout throughout
// (holdPairCheckout): a pass meeting it held leaves the pair to it.
func (d standupDeps) wire(ctx context.Context, hqc hq.Client, appID string, sp *standupPair, progress *standupProgress) {
	host := sp.pair.Dev.Hostname
	release, err := holdPairCheckout(ctx, d.batch.stateDir, host)
	if err != nil {
		sp.fail(fmt.Sprintf("checking %s out into %s did not run: %s", sp.repository, host, pairHeldReason(host, err)), "Call zerops_standup again; it continues from here.")
		return
	}
	defer release()
	meta, _ := workflow.FindServiceMeta(d.batch.stateDir, host)
	if meta == nil {
		sp.fail(fmt.Sprintf("%s has no record after its adoption", host), "Call zerops_standup again.")
		return
	}
	if meta.DevIsPool() {
		d.recordPoolRepository(ctx, hqc, appID, sp, meta, progress)
		return
	}
	if hqPairWiredThrough(meta) {
		sp.wired = standupAlready
		return
	}
	progress.say(fmt.Sprintf("checking %s out into %s", sp.repository, host))
	exists, err := hqc.RepoExists(ctx, appID, sp.pair.RepoName)
	if err != nil {
		sp.fail(fmt.Sprintf("could not read %s in HQ: %v", sp.repository, err), "Call zerops_standup again; it continues from here.")
		return
	}
	if !exists {
		sp.fail(fmt.Sprintf("%s is not in HQ: the recipe names a repository the application does not have, so there is no code to stand %s up from", sp.repository, host),
			"Tell the person the recipe's buildFromGit for this pair names a repository that does not exist; the recipe repository's AI Agent tier needs fixing before this pair can stand up.")
		return
	}
	outcome := rewireHQPair(ctx, d.batch.httpClient, d.batch.sshDeployer, d.batch.rtInfo, d.batch.stateDir, hqc, meta, sp.pair.RepoName)
	if !outcome.wired {
		next := "Call zerops_standup again; it continues from here."
		if outcome.remedy != "" {
			next = outcome.remedy + " Then call zerops_standup again."
		}
		sp.fail(fmt.Sprintf("checking %s out into %s failed: %s", sp.repository, host, outcome.line), next)
		return
	}
	sp.wired = standupNow
}

// recordPoolRepository verifies that the recipe's repository exists before
// recording it on the pool-keyed pair.
func (d standupDeps) recordPoolRepository(ctx context.Context, hqc hq.Client, appID string, sp *standupPair, meta *workflow.ServiceMeta, progress *standupProgress) {
	pool := meta.Hostname
	remote, err := hqc.RepoURL(appID, sp.pair.RepoName)
	if err != nil {
		sp.fail(fmt.Sprintf("could not name %s in HQ: %v", sp.repository, err), "Call zerops_standup again; it continues from here.")
		return
	}
	if hqPairWired(meta) && meta.HQ.AppID == appID && meta.HQ.Repo == sp.pair.RepoName {
		sp.wired = standupAlready
		return
	}
	progress.say(fmt.Sprintf("recording %s for the dev pool %s", sp.repository, pool))
	exists, err := hqc.RepoExists(ctx, appID, sp.pair.RepoName)
	if err != nil {
		sp.fail(fmt.Sprintf("could not read %s in HQ: %v", sp.repository, err), "Call zerops_standup again; it continues from here.")
		return
	}
	if !exists {
		sp.fail(fmt.Sprintf("%s is not in HQ: the recipe names a repository the application does not have, so there is no code for the dev pool %s to lease", sp.repository, pool),
			"Tell the person the recipe's buildFromGit for this part's stage names a repository that does not exist; the recipe repository's AI Agent tier needs fixing before this part can stand up.")
		return
	}
	if err := recordHQWiring(d.batch.stateDir, meta, hq.Repo{AppID: appID, Name: sp.pair.RepoName}, remote); err != nil {
		sp.fail(fmt.Sprintf("recording %s for the dev pool %s failed: %v", sp.repository, pool, err), "Call zerops_standup again; it continues from here.")
		return
	}
	sp.wired = standupNow
}

// standupProgress turns the stand-up's steps and its builds' polls into one
// stream of progress notifications. MCP wants a notification's progress to
// grow with every one; the build polls report their own percentages, so the
// stream counts notifications instead and passes each message through.
//
// A notification and the result must never share a chunk on the wire: Claude
// Code's MCP client then reads the progress token as unknown and tears the
// transport down (the race ops.PollBuild orders its returns around). A
// stand-up can refuse milliseconds after its last notification, so the
// answer waits out standupProgressGap after it (quiesce).
type standupProgress struct {
	mu   sync.Mutex
	n    float64
	last time.Time
	send ops.ProgressCallback
	// status is the stand-up's section of the setup status file, nil when
	// there is none to write.
	status *standupStatus
}

// standupProgressGap is the least time between the last notification and the
// result — a build poll's own first interval.
const standupProgressGap = time.Second

func newStandupProgress(send ops.ProgressCallback) *standupProgress {
	return &standupProgress{send: send}
}

func (p *standupProgress) say(message string) {
	if p == nil || p.send == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.n++
	p.last = time.Now()
	p.send(message, p.n, 0)
}

// st is the stream's status writer; nil-safe like the stream.
func (p *standupProgress) st() *standupStatus {
	if p == nil {
		return nil
	}
	return p.status
}

// quiesce holds the result until standupProgressGap has passed since the last
// notification; nothing when none was sent.
func (p *standupProgress) quiesce(ctx context.Context) {
	if p == nil {
		return
	}
	p.mu.Lock()
	last := p.last
	p.mu.Unlock()
	if last.IsZero() {
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(time.Until(last.Add(standupProgressGap))):
	}
}

// callback is the stream as an ops.ProgressCallback, for the polls.
func (p *standupProgress) callback() ops.ProgressCallback {
	if p == nil || p.send == nil {
		return nil
	}
	return func(message string, _, _ float64) { p.say(message) }
}
