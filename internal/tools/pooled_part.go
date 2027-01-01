package tools

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gopkg.in/yaml.v3"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/bundle"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// A part planned in a Mate is born pooled by its plan (docs/spec-mate.md
// §2.8b B-9): the plan's discover call ensures the repository all its parts
// share in HQ, seeds its `main` from the one pool template when it is HQ's
// empty first commit (B-10), or writes the parts onto the agent's current
// Draft on a `main` holding code without their setups (pooled_draft.go),
// imports each part's dev pool and stage the project lacks — a Draft's new
// part its pool alone — and then runs the stand-up's own pooled
// build (standFrom) from the plan's parts in place of the recipe's tier —
// under the stand-up's one lock and status, with its rows and verdict. Every
// step is skipped where its fact holds, so the same plan again continues
// where a call stopped; a failure before the import leaves the project
// untouched. The engine then gets the parts as existing targets, the shape
// the adopt route hands it: their pool and stage exist and their meta is
// recorded complete.

// partRepositories is where a pooled part's repository is ensured and its
// `main` seeded: the Mate's HQ (hq.Client), under the Mate's own identity.
type partRepositories interface {
	Once() hq.Client
	OpenScratch(ctx context.Context, appID, repo string) (*hq.Scratch, error)
	SeedChange(ctx context.Context, number int) (hq.Change, error)
	CloseChange(ctx context.Context, number int) (hq.Change, error)
	ReadMate(parts ...hq.MatePart) hq.MateRead
	AppRepos(ctx context.Context, appID string) ([]hq.AppRepo, error)
}

// pooledBirth is one call's way to create a Mate's plan's parts: the server's
// one stand-up and the call's progress, on the stand-up's status section.
type pooledBirth struct {
	d        standupDeps
	progress *standupProgress
	// timings is how long each phase of this call's birth took, filled as
	// the phases run and answered with the parts.
	timings pooledPlanTimings
	// schemaCache validates the recipe a Draft's tier entries are composed
	// from (pooled_draft.go).
	schemaCache *schema.Cache
	// draft is the Draft the parts ride on, once the birth wrote them onto
	// it; nil while main holds their setups.
	draft *planDraft
	// worked is each seed an earlier run left open that holds work, which
	// stays open beside that Draft (closeOrphanedSeed).
	worked map[int]bool
	// history is the address outside GitHub, or the file, whose history this
	// birth brought in as main (landHistory); "" for none.
	history string
	// main is what the birth read of the repository's main, which the
	// person's first message is said from (birthOf).
	main birthMain
	// appID is the application the parts are born into: its other parts are
	// what theirs may call (mainStageCalls).
	appID string
	// named is the repository addresses the bootstrap's task names: their
	// code comes in before anything is built (originNamedFirst).
	named []namedAddress
	// code is what the call says of where the code comes from, and file the
	// history file it names, nil for none (takeCode).
	code string
	file *historyFile
	// seeded is a main this very birth wrote its first setups on, and status
	// the bootstrap as it stands: what a start may answer early by (handOver).
	seeded bool
	// setups is the zerops.yaml it wrote there.
	setups string
	// called is what became of the calls of the plan's parts by the stages
	// that ran before them (callNewParts), for the plan's answer.
	called string
	status func() (*workflow.BootstrapResponse, error)
	// imported runs once Zerops took the parts' import, before anything is
	// waited for.
	imported func([]ops.ImportProcessOutput)
	// foreign is standupSource's; made is the service id of each pool this
	// birth imported.
	foreign map[string]bool
	made    map[string]string
	// goRelease reads Go's current release (ops.GoRelease).
	goRelease func(context.Context) string
	// namedSince is when the bootstrap started: an address let go of
	// before it holds nothing back.
	namedSince time.Time
	// composeDraft replaces composeGroupRecipePass's composition of a
	// Draft's tier entries when set (tests).
	composeDraft func(ctx context.Context, draft []bundle.GroupRuntime) (draftComposition, error)
}

// birthMain is main as a birth onto it read it: zero for a main the birth
// seeded itself, which holds no code.
type birthMain struct {
	// head and zeropsYaml are main's head and its zerops file where main
	// holds every setup of the plan's parts.
	head, zeropsYaml string
	// empty is a main holding no code, the Draft cut from HQ's first commit.
	empty bool
	// firstSetup is a main Mate never set up: the Draft that carries the
	// parts is where the person's code runs for the first time.
	firstSetup bool
	github     *hq.RepoOrigin
	// stopped is whether merging waits for github's connection (gitHubOf).
	stopped bool
	// trunk is the repository's own name for its main branch, "" for "main".
	trunk string
}

// pooledPlanTimings is how long each phase of a plan's birth took, in
// milliseconds, so a slow first request names where its time went: the
// repository in HQ, its seed or setup check, the import with the wait for
// the plan's new managed services, the stand-up's builds, the whole call,
// and each build's own queue and run as the platform's process timed them.
type pooledPlanTimings struct {
	RepositoryMs   int64               `json:"repositoryMs"`
	SeedMs         int64               `json:"seedMs"`
	ImportMs       int64               `json:"importMs"`
	DependenciesMs int64               `json:"dependenciesMs,omitempty"`
	StandUpMs      int64               `json:"standUpMs"`
	TotalMs        int64               `json:"totalMs"`
	Builds         []pooledBuildTiming `json:"builds,omitempty"`
}

// pooledBuildTiming is one row's build as its process timed it: queued from
// the process's creation to its start, run from its start to its end.
type pooledBuildTiming struct {
	Hostname string `json:"hostname"`
	QueuedMs int64  `json:"queuedMs"`
	RunMs    int64  `json:"runMs"`
}

// processTiming is p's queue and run; false when p has not both started and
// finished or a time does not read.
func processTiming(p *platform.Process) (queued, run time.Duration, ok bool) {
	if p == nil || p.Started == nil || p.Finished == nil {
		return 0, 0, false
	}
	created, err1 := time.Parse(time.RFC3339Nano, p.Created)
	started, err2 := time.Parse(time.RFC3339Nano, *p.Started)
	finished, err3 := time.Parse(time.RFC3339Nano, *p.Finished)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, false
	}
	return started.Sub(created), finished.Sub(started), true
}

// buildTimings reads the process of each row stood that names one; a
// process that cannot be read is left out.
func (b *pooledBirth) buildTimings(ctx context.Context, stood standupResponse) []pooledBuildTiming {
	var out []pooledBuildTiming
	for _, s := range stood.Services {
		if s.Verdict == nil || s.Verdict.ProcessID == "" {
			continue
		}
		p, err := b.d.batch.client.GetProcess(ctx, s.Verdict.ProcessID)
		if err != nil {
			continue
		}
		if queued, run, ok := processTiming(p); ok {
			out = append(out, pooledBuildTiming{Hostname: s.Hostname, QueuedMs: queued.Milliseconds(), RunMs: run.Milliseconds()})
		}
	}
	return out
}

// birth is the call's pooledBirth; nil without a stand-up (outside a Mate).
func (s *Standup) birth(ctx context.Context, req *mcp.CallToolRequest, schemaCache *schema.Cache) *pooledBirth {
	if s == nil {
		return nil
	}
	progress := newStandupProgress(buildProgressCallback(ctx, req))
	progress.status = s.deps.status
	return &pooledBirth{d: s.deps, progress: progress, schemaCache: schemaCache, goRelease: ops.GoRelease}
}

// pooledPlanPart is one part of a Mate's plan.
type pooledPlanPart struct {
	part, pool, stage  string
	devType, stageType string
	// publicAccess is the plan's intent for the part's pool and stage (§8 O3
	// PA-6): none imports the pool without enableSubdomainAccess, and the
	// stand-up records it on both, so no acquire turns the subdomain on.
	publicAccess string
}

// pooledPartsFromPlan derives the parts from a validated pooled plan.
func pooledPartsFromPlan(plan []workflow.BootstrapTarget) []pooledPlanPart {
	parts := make([]pooledPlanPart, 0, len(plan))
	for _, target := range plan {
		rt := target.Runtime
		pool, stage, part, _ := matePooledPart(rt)
		parts = append(parts, pooledPlanPart{
			part: part, pool: pool, stage: stage,
			devType:      rt.Type,
			stageType:    rt.StageEffectiveType(),
			publicAccess: rt.PublicAccess,
		})
	}
	return parts
}

// poolPart is the part as the pool template reads it.
func (p pooledPlanPart) poolPart() ops.PoolPart {
	return ops.PoolPart{Part: p.part, Pool: p.pool, Stage: p.stage, DevType: p.devType, StageType: p.stageType, MaxContainers: devsup.PoolContainerCeiling}
}

// tierPair is the part as the stand-up's tier names it: the pool pair keyed
// by the pool, its setup the pool's hostname, the stage's the part's name.
func (p pooledPlanPart) tierPair(repository, repositoryURL string) workflow.MateTierPair {
	return workflow.MateTierPair{
		Repository: repositoryURL, RepoName: repository, DevPool: true, PublicAccess: p.publicAccess,
		Dev:    workflow.MateTierRuntime{Hostname: p.pool, Type: bundle.PoolType, Setup: p.pool},
		Stages: []workflow.MateTierRuntime{{Hostname: p.stage, Type: p.stageType, Setup: p.part}},
	}
}

// pooledPlanResponse is the plan's discover answer once its parts stand: the
// bootstrap's next step and each pool's and stage's verdict row.
type pooledPlanResponse struct {
	bootstrapResponse
	Parts   []pooledPlanRow   `json:"parts"`
	Timings pooledPlanTimings `json:"timings"`
}

// pooledPlanRow is one pool or stage of the plan's parts after its birth: its
// verdict row as the stand-up derived it, without the stand-up's next step
// (zerops_standup reads a recipe, which a plan's parts are not stood up from).
type pooledPlanRow struct {
	Hostname   string               `json:"hostname"`
	Role       string               `json:"role"`
	Repository string               `json:"repository,omitempty"`
	Setup      string               `json:"setup,omitempty"`
	State      mate.StandupRowState `json:"state"`
	Commit     string               `json:"commit,omitempty"`
	Class      platform.ErrorClass  `json:"class,omitempty"`
	Cause      string               `json:"cause,omitempty"`
	// Serves is what the stage's address shows: main's code as it is, or
	// the template's page. The Mate's web shows a stage serving main in the
	// answer it was born in.
	Serves workflow.StageShows `json:"serves,omitempty"`
}

// birthOf is what the birth learned of the person's code, and marks in rows
// what each stage shows: main's code where its own build of main's head is
// done with a setup that builds the part.
func (b *pooledBirth) birthOf(rows []pooledPlanRow, parts []pooledPlanPart) *workflow.PooledBirth {
	birth := &workflow.PooledBirth{OnGitHub: b.main.github != nil, GitHubStopped: b.main.stopped, Trunk: b.main.trunk}
	if b.draft != nil {
		if b.main.firstSetup {
			birth.Draft, birth.MainEmpty = b.draft.number, b.main.empty
		}
		return birth
	}
	for _, part := range parts {
		stage := workflow.PooledStage{Hostname: part.stage, Part: part.part}
		builds, err := ops.StageSetupBuildsPart(b.main.zeropsYaml, part.part)
		i := slices.IndexFunc(rows, func(r pooledPlanRow) bool { return r.Hostname == part.stage })
		switch {
		case b.main.head == "", err == nil && !builds:
			stage.Shows = workflow.StageShowsPlaceholder
		case i < 0:
			stage.Cause = "its stage has no build yet"
		case rows[i].State != mate.RowDone:
			stage.Cause = cmp.Or(rows[i].Cause, "its build is "+string(rows[i].State))
		case rows[i].Commit != b.main.head:
			stage.Cause = "it runs another commit than main holds now"
		case err == nil:
			stage.Shows = workflow.StageShowsMain
		}
		if i >= 0 && rows[i].State == mate.RowDone {
			rows[i].Serves = stage.Shows
		}
		birth.Stages = append(birth.Stages, stage)
	}
	return birth
}

// pooledPlanRows are the verdict rows of the stand-up's report.
func pooledPlanRows(stood standupResponse) []pooledPlanRow {
	rows := make([]pooledPlanRow, 0, len(stood.Services))
	for _, s := range stood.Services {
		if s.Verdict == nil {
			continue
		}
		rows = append(rows, pooledPlanRow{
			Hostname: s.Hostname, Role: s.Role, Repository: s.Repository, Setup: s.Setup,
			State: s.Verdict.State, Commit: s.Verdict.Commit, Class: s.Verdict.Class, Cause: s.Verdict.Cause,
		})
	}
	return rows
}

// handleMatePooledPlan is a Mate's classic discover with a plan: the pooled
// rule and the plan's validation; the plan this session's discover already
// recorded answered with the session's step as status gives it, running
// nothing, and another plan refused; past discover; the plan's own refusals
// and the preflight before any side effect; the parts' birth; and the
// discover step completed with the parts as existing targets once the
// verdict is done or ready. A verdict that failed completes nothing and
// answers the failed rows.
//
// zcp completes the steps after discover itself (finishPooledPlan): the
// birth already did their work, so one call answers the finished bootstrap.
func handleMatePooledPlan(ctx context.Context, engine *workflow.Engine, schemas *schema.Schemas, input WorkflowInput, steps bootstrapSteps, birth *pooledBirth) *mcp.CallToolResult {
	client, projectID, rt := steps.client, steps.projectID, steps.rt
	parts, repository, pe := checkPooledPlan(input, schemas, rt.MateEnabled, engine.StateDir())
	if pe != nil {
		return convertError(pe, WithRecoveryStatus())
	}
	targets := pooledPlanTargets(input.Plan)
	open := keepOpenParts(parts, targets, engine.StateDir())
	state, err := engine.GetState()
	if err != nil || state.Bootstrap == nil || !state.Bootstrap.Active {
		return convertError(platform.NewPlatformError(
			platform.ErrBootstrapNotActive,
			"The plan is completed at the bootstrap's discover step, and this session has no bootstrap in progress.",
			"Send the plan with action=\"start\" workflow=\"bootstrap\" route=\"classic\" intent=\"<the task>\": one call starts the parts."), WithRecoveryStatus())
	}
	if state.Bootstrap.CurrentStepName() != workflow.StepDiscover {
		// A completed discover whose answer was lost: the same plan again is
		// answered where the bootstrap is, and nothing runs twice.
		if samePooledPlan(state.Bootstrap.Plan, targets, repository) {
			said, empty := birth.codeBesideParts(ctx, state.Bootstrap.Plan, input.Code)
			if empty {
				said = "The code this call names is not looked at yet: send the same call again once this start has ended."
			}
			resp, err := steps.finishPooledPlan(ctx, engine)
			if err != nil {
				unfinished := pooledPlanUnfinished(err)
				unfinished.Suggestion = strings.TrimSpace(unfinished.Suggestion + " " + said)
				return convertError(unfinished, WithRecoveryStatus())
			}
			resp.Message = strings.TrimSpace(said + "\n\n" + resp.Message)
			return bootstrapResult(ctx, resp, engine, client, projectID, rt)
		}
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("Discover of this bootstrap is complete with its recorded plan, %s; a plan is taken only at discover.", recordedPlanWords(state.Bootstrap.Plan)),
			"To go on with the recorded plan, call zerops_workflow action=\"status\". To plan again, reset this bootstrap with zerops_workflow action=\"reset\" and start a new one."), WithRecoveryStatus())
	}
	if err := engine.BootstrapCheckPlan(targets, schemas); err != nil {
		return convertError(pooledPlanRefusal(err, "Nothing was touched."), WithRecoveryStatus())
	}
	if pe := explicitPlanPreflight(ctx, client, projectID, input.Plan, steps.sshDeployer, rt); pe != nil {
		return convertError(pe, WithRecoveryStatus())
	}
	if birth == nil {
		return convertError(platform.NewPlatformError(
			platform.ErrPrerequisiteMissing,
			"This zcp has no stand-up to create the plan's parts with: it runs without an SSH deployer.",
			"Nothing was touched. Run the bootstrap from the Mate's zcp."), WithRecoveryStatus())
	}
	defer birth.progress.quiesce(ctx)
	birth.named = codeAddresses(state.Intent, input.Code)
	birth.code = input.Code
	birth.status = engine.BootstrapStatus
	birth.namedSince, _ = time.Parse(time.RFC3339, state.CreatedAt)

	begun := time.Now()
	stood, err := birth.ensurePooledParts(ctx, parts, pooledPlanToCreate(input.Plan), repository, schemas)
	if err != nil {
		if waits := mateStartWaits(engine, err); waits != nil {
			return waits
		}
		return convertError(err, WithRecoveryStatus())
	}
	if headline := mate.StandupHeadline(stood.StandUp); headline != mate.HeadlineDone && headline != mate.HeadlineReady {
		return convertError(pooledPlanFailed(stood), WithRecoveryStatus())
	}

	var draft string
	if birth.draft != nil {
		draft = birth.draft.branch
	}
	rows := pooledPlanRows(stood)
	if _, err := engine.BootstrapCompletePooledPlan(targets, repository, draft, birth.birthOf(rows, parts), schemas); err != nil {
		// What changed while the parts were born: the check above passed.
		return convertError(pooledPlanRefusal(err, "The parts stand, and nothing of the bootstrap was completed."), WithRecoveryStatus())
	}
	resp, err := steps.finishPooledPlan(ctx, engine)
	if err != nil {
		return convertError(pooledPlanUnfinished(err), WithRecoveryStatus())
	}
	resp.Message = strings.TrimSpace(pooledPlanStoodLine(mate.StandupHeadline(stood.StandUp), rows, birth.draft) + closedLine(parts) + openLine(open) + birth.called + historyLandedLine(repository, birth.history, birth.file) + " " + resp.Message)
	return jsonResult(pooledPlanResponse{
		bootstrapResponse: bootstrapResponse{BootstrapResponse: resp, Envelope: freshEnvelope(ctx, engine.StateDir(), client, projectID, rt)},
		Parts:             rows,
		Timings:           birth.answeredTimings(ctx, stood, begun),
	})
}

// checkPooledPlan is a Mate's plan read before anything is recorded: its
// parts and the one HQ repository they share, or why it cannot be taken.
func checkPooledPlan(input WorkflowInput, schemas *schema.Schemas, inMate bool, stateDir string) (parts []pooledPlanPart, repository string, refused *platform.PlatformError) {
	if pe := matePooledPlanError(input.Plan, inMate); pe != nil {
		return nil, "", pe
	}
	if _, err := workflow.ValidateBootstrapTargets(input.Plan, schemas, nil); err != nil {
		pe := platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("Plan validation failed: %v", err),
			"Provide valid plan: [{runtime: {devHostname: \"<part>pool\", stageHostname: \"<part>stage\", type, bootstrapMode: \"standard\"}, dependencies: [{hostname, type, resolution}]}]. Hostnames: lowercase a-z0-9, max 25 chars.")
		pe.Subcode = bootstrapPlanSubcode(err)
		return nil, "", pe
	}
	parts = pooledPartsFromPlan(input.Plan)
	if pe := unsaidAccess(parts, stateDir); pe != nil {
		return nil, "", pe
	}
	repository = pooledPlanRepository(input.Repository, parts)
	if repository == "" {
		return nil, "", platform.NewPlatformError(
			platform.ErrInvalidParameter,
			"Plan validation failed: the plan has several parts and names no repository: every part of a plan shares one HQ repository.",
			"Re-submit the same plan with repository=\"<name>\", the HQ repository its parts share; parts of different repositories are planned in separate bootstraps.")
	}
	return parts, repository, nil
}

// unsaidAccess refuses a plan of parts beside each other that leaves open who
// calls one of them: a part with an HTTP port opens to the internet by
// default, so one only the others call would answer anybody because nobody
// said otherwise. A part alone in the project keeps the default, being what
// people open; records that do not read count as parts beside it.
func unsaidAccess(parts []pooledPlanPart, stateDir string) *platform.PlatformError {
	beside := len(parts) > 1
	if !beside {
		metas, err := workflow.ListServiceMetas(stateDir)
		beside = err != nil || slices.ContainsFunc(metas, func(m *workflow.ServiceMeta) bool {
			return m.Hostname != parts[0].pool && !slices.Contains(m.StageHostnames(), parts[0].stage)
		})
	}
	var unsaid []string
	for _, p := range parts {
		if p.publicAccess == "" || p.publicAccess == string(topology.PublicAccessAuto) {
			unsaid = append(unsaid, p.pool)
		}
	}
	if !beside || len(unsaid) == 0 {
		return nil
	}
	return platform.NewPlatformError(platform.ErrInvalidParameter,
		fmt.Sprintf("Plan validation failed: the app has several parts and the plan does not say who calls %s. Nothing was touched.", strings.Join(unsaid, ", ")),
		"Read in the code who calls each part, then send the same plan with publicAccess in its runtime: \"subdomain\" for one a browser or anything outside the project calls (a page, an API the page's own script calls, a webhook), \"none\" for one only the other parts' servers call and for a worker. Where neither the code nor the person says it, \"none\", and tell the person.")
}

// closedLine is what the plan's answer says of its parts with no public
// address; "" for none.
func closedLine(parts []pooledPlanPart) string {
	var closed []string
	for _, p := range parts {
		if p.publicAccess == string(topology.PublicAccessNone) {
			closed = append(closed, p.part)
		}
	}
	if len(closed) == 0 {
		return ""
	}
	return fmt.Sprintf(" No public address, as planned: %s. Where the code did not settle who calls it, the person must read in your message that nobody outside can open it and that you open it when they say so.", strings.Join(closed, ", "))
}

// keepOpenParts gives a part the plan closes, that a finished birth recorded
// open, its recorded access in parts and targets, and answers those: its record
// keeps it open, as somebody may use it from outside, so nothing may say it is
// closed.
func keepOpenParts(parts []pooledPlanPart, targets []workflow.BootstrapTarget, stateDir string) (open []string) {
	metas, err := workflow.ListServiceMetas(stateDir)
	if err != nil {
		return nil
	}
	for i, p := range parts {
		if p.publicAccess != string(topology.PublicAccessNone) {
			continue
		}
		for _, m := range metas {
			rec, said := m.PublicAccess[p.stage]
			if m.Hostname != p.pool || !m.IsComplete() || !said || rec.Intent == topology.PublicAccessNone {
				continue
			}
			parts[i].publicAccess = string(topology.PublicAccessSubdomain)
			targets[i].Runtime.PublicAccess = parts[i].publicAccess
			open = append(open, p.part)
		}
	}
	return open
}

// openLine is what the plan's answer says of the parts keepOpenParts kept
// open; "" for none.
func openLine(open []string) string {
	if len(open) == 0 {
		return ""
	}
	return fmt.Sprintf(" Still public, though the plan closes it: %s, which was open before and may be used from outside. Where the person wants it closed, zerops_subdomain action=\"disable\" does it.", strings.Join(open, ", "))
}

// finishPooledPlan completes the steps left after a pooled plan's discover,
// whose birth already did their work, and answers the last one: the finished
// bootstrap, or the step whose check did not pass, which the same plan sent
// again takes up.
func (s bootstrapSteps) finishPooledPlan(ctx context.Context, engine *workflow.Engine) (*workflow.BootstrapResponse, error) {
	var mounts []workflow.AutoMountInfo
	for {
		state, err := engine.GetState()
		if err != nil {
			return nil, err
		}
		step := state.Bootstrap.CurrentStepName()
		resp, _, err := s.complete(ctx, engine, step, "the plan's parts stand")
		if err != nil {
			return nil, err
		}
		mounts = append(mounts, resp.AutoMounts...)
		stopped := resp.CheckResult != nil && !resp.CheckResult.Passed
		if stopped {
			resp.Message = fmt.Sprintf("The parts stand, and the bootstrap waits at %q: %s. Fix what checkResult names, then send the same plan again.", step, resp.CheckResult.Summary)
		}
		if stopped || resp.Current == nil {
			resp.AutoMounts = mounts
			return resp, nil
		}
	}
}

// pooledPlanUnfinished is a birth whose parts stand and whose bootstrap did
// not end, cause why.
func pooledPlanUnfinished(cause error) *platform.PlatformError {
	return platform.NewPlatformError(platform.ErrBootstrapNotActive,
		fmt.Sprintf("The plan's parts stand, and the bootstrap did not end: %v", cause),
		"Send the same plan again: it goes on where this stopped.")
}

// pooledPlanRepository is the repository in HQ a plan's parts share: the one
// named, else a single part's own name, "" when several name none.
func pooledPlanRepository(named string, parts []pooledPlanPart) string {
	named = strings.TrimSpace(named)
	if named == "" && len(parts) == 1 {
		return parts[0].part
	}
	return named
}

// answeredTimings is the birth's timings as the answer carries them: the
// whole call since begun and each row's build.
func (b *pooledBirth) answeredTimings(ctx context.Context, stood standupResponse, begun time.Time) pooledPlanTimings {
	t := b.timings
	t.Builds = b.buildTimings(ctx, stood)
	t.TotalMs = time.Since(begun).Milliseconds()
	return t
}

// pooledPlanTargets is the plan as its discover records it: its parts as
// existing targets, the shape the adopt route hands the engine.
func pooledPlanTargets(plan []workflow.BootstrapTarget) []workflow.BootstrapTarget {
	targets := slices.Clone(plan)
	for i := range targets {
		targets[i].Runtime.IsExisting = true
	}
	return targets
}

// samePooledPlan is whether recorded is the plan of targets in repository,
// both validated as discover validates them.
func samePooledPlan(recorded *workflow.ServicePlan, targets []workflow.BootstrapTarget, repository string) bool {
	if recorded == nil || recorded.Repository != repository {
		return false
	}
	was, errWas := json.Marshal(recorded.Targets)
	is, errIs := json.Marshal(targets)
	return errWas == nil && errIs == nil && bytes.Equal(was, is)
}

// recordedPlanWords names a recorded plan's runtimes, their stages and
// dependencies, and the repository a pooled plan's parts share.
func recordedPlanWords(plan *workflow.ServicePlan) string {
	if plan == nil || len(plan.Targets) == 0 {
		return "which plans no runtime"
	}
	said := make([]string, 0, len(plan.Targets))
	for _, t := range plan.Targets {
		var row strings.Builder
		row.WriteString(t.Runtime.DevHostname)
		if stages := t.Runtime.StageHostnames(); len(stages) > 0 {
			row.WriteString(" → " + strings.Join(stages, " + "))
		}
		row.WriteString(" (" + t.Runtime.StageEffectiveType() + ")")
		for _, d := range t.Dependencies {
			fmt.Fprintf(&row, " with %s (%s)", d.Hostname, d.Type)
		}
		said = append(said, row.String())
	}
	words := strings.Join(said, ", ")
	if plan.Repository != "" {
		words += fmt.Sprintf(" in repository %q", plan.Repository)
	}
	return words
}

// pooledPlanRefusal is the plan's refusal by the engine's record, after what
// touched says of the project: a hostname an interrupted bootstrap holds
// names that session's resume, one a running bootstrap holds names it, and
// any other refusal is the plan's to fix.
func pooledPlanRefusal(err error, touched string) *platform.PlatformError {
	if held := (*workflow.HostnameHeldError)(nil); errors.As(err, &held) && held.Interrupted {
		return platform.NewPlatformError(platform.ErrWorkflowActive,
			fmt.Sprintf("The plan's %q is held by bootstrap session %s, interrupted when its process ended.", held.Hostname, held.SessionID),
			fmt.Sprintf("%s Send the plan with zerops_workflow action=\"start\" workflow=\"bootstrap\" route=\"classic\": it takes these parts over. To go on with that bootstrap as it was, %s.", touched, resumeBootstrapWords(held.SessionID)))
	}
	if held := (*workflow.HostnameHeldError)(nil); errors.As(err, &held) {
		return platform.NewPlatformError(platform.ErrWorkflowActive,
			fmt.Sprintf("The plan's %q is held by bootstrap session %s, which another conversation runs now (PID %d).", held.Hostname, held.SessionID, held.PID),
			touched+" Plan other hostnames, or plan these once that bootstrap has ended.")
	}
	pe := platform.NewPlatformError(platform.ErrInvalidParameter,
		fmt.Sprintf("Plan validation failed: %v", err),
		touched+" Fix what the refusal names, then send the plan again.")
	pe.Subcode = bootstrapPlanSubcode(err)
	return pe
}

// pooledPlanToCreate are the plan's dependencies it resolves CREATE, which
// the parts' birth imports with the pools and stages.
func pooledPlanToCreate(plan []workflow.BootstrapTarget) []workflow.Dependency {
	var deps []workflow.Dependency
	for _, t := range plan {
		for _, d := range t.Dependencies {
			if d.Resolution == workflow.ResolutionCreate {
				deps = append(deps, d)
			}
		}
	}
	return deps
}

// pooledPlanStoodLine is what the plan's answer says of its parts once they
// stand: the verdict and each row, what a stage that is not built means, the
// Draft the parts ride on when they are new to main. The lease that works in
// a part is the finished bootstrap's own word (BuildTransitionMessage).
func pooledPlanStoodLine(headline mate.StandupHeadline, rows []pooledPlanRow, draft *planDraft) string {
	said := make([]string, 0, len(rows))
	for _, r := range rows {
		row := fmt.Sprintf("%s %s", r.Hostname, r.State)
		if r.Commit != "" {
			row += " at " + shortCommit(r.Commit)
		}
		if r.Cause != "" {
			row += " (" + r.Cause + ")"
		}
		said = append(said, row)
	}
	var line strings.Builder
	fmt.Fprintf(&line, "The plan's parts stand, verdict %s: %s.", headline, strings.Join(said, ", "))
	if headline == mate.HeadlineReady {
		line.WriteString(" A stage that is not built has its row's cause.")
	}
	if draft != nil {
		line.WriteString(" The person tries the draft in Mate.")
		line.WriteString(" " + draft.words())
	}
	return line.String()
}

func standupBuildIDs(row *mate.StandupRow) string {
	var ids string
	if row.ProcessID != "" {
		ids += ", process " + row.ProcessID
	}
	if row.AppVersionID != "" {
		ids += ", app version " + row.AppVersionID
	}
	return ids
}

// pooledPlanFailed is the plan's answer when its parts did not stand: each
// failed row with its cause and next step; nothing was completed.
func pooledPlanFailed(stood standupResponse) *platform.PlatformError {
	var rows, diagnostics []string
	for _, s := range stood.Services {
		if s.Verdict == nil || s.Verdict.State == mate.RowDone {
			continue
		}
		row := strings.TrimSuffix(standupRowWords(s.Verdict), ".")
		if s.Verdict.Detail != "" {
			diagnostics = append(diagnostics, s.Verdict.Hostname+": "+s.Verdict.Detail)
		}
		// A row's own next step names zerops_standup, which reads a recipe
		// a plan's parts are not stood up from: the way on is this plan.
		if next := s.Verdict.Next; next != "" && !strings.Contains(next, "zerops_standup") {
			row += " — " + next
		}
		rows = append(rows, row)
	}
	failure := platform.NewPlatformError(platform.ErrDeployFailed,
		fmt.Sprintf("The plan's parts did not stand (verdict %s): %s.", stood.StandUp, strings.Join(rows, "; ")),
		"Nothing of the bootstrap was completed. Fix what each row names, then send the same plan again: it continues from here, keeps what was made and builds only what has no build.")
	failure.Diagnostic = strings.Join(diagnostics, "\n")
	return failure
}

// ensurePooledParts is the parts' whole birth, idempotent: the repository
// (1), its seed or the check of its setups (2), the import of what the
// project lacks (3), then the stand-up's pooled build from the plan's tier
// (4, 5) under the project's one stand-up, and the calls of the new parts by the
// stages that ran before them (callNewParts). A run already holding it answers
// with its start and its verdict so far, and nothing is started.
func (b *pooledBirth) ensurePooledParts(ctx context.Context, parts []pooledPlanPart, deps []workflow.Dependency, repository string, schemas *schema.Schemas) (standupResponse, error) {
	d := b.d
	release, held, err := holdStandup(d.batch.stateDir)
	switch {
	case err != nil:
		return standupResponse{}, platform.NewPlatformError(platform.ErrAPIError,
			fmt.Sprintf("Could not take the project's stand-up: %v.", err), "Nothing was touched. Send the same plan again.")
	case !held:
		return standupResponse{}, platform.NewPlatformError(platform.ErrWorkflowActive,
			runningStandupLine(d.statusPath, "Send the same plan again"), "Nothing was started.")
	}
	defer release()

	hqc, err := hq.Open(d.batch.httpClient, d.identity())
	if err != nil {
		return standupResponse{}, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("HQ cannot be asked for this Mate: %v. The plan needs HQ for its parts' repository.", err),
			"Nothing was touched. Send the same plan again once the Mate's HQ identity is in zcp's environment.")
	}
	if b.file, err = takeCode(d.batch.stateDir, hqc, repository, b.code); err != nil {
		return standupResponse{}, err
	}
	if err := originNamedFirst(d.batch.stateDir, hqc, repository, b.named, b.namedSince); err != nil {
		return standupResponse{}, err
	}
	phase := time.Now()
	appID, err := b.ensurePartRepository(ctx, hqc, repository)
	if err != nil {
		return standupResponse{}, err
	}
	b.appID = appID
	b.timings.RepositoryMs, phase = time.Since(phase).Milliseconds(), time.Now()
	if err := b.seedOrCheckMain(ctx, hqc, appID, repository, parts, schemas); err != nil {
		return standupResponse{}, err
	}
	b.main.readListed(ctx, hqc, appID, repository)
	b.timings.SeedMs = time.Since(phase).Milliseconds()
	b.imported = func(processes []ops.ImportProcessOutput) { b.handOver(ctx, hqc, appID, repository, parts, processes) }
	defer b.recordMadePools(context.WithoutCancel(ctx), parts, repository)
	if err := b.importParts(ctx, parts, deps); err != nil {
		return standupResponse{}, err
	}
	repositoryURL, err := hqc.RepoURL(appID, repository)
	if err != nil {
		return standupResponse{}, platform.NewPlatformError(platform.ErrAPIError,
			fmt.Sprintf("Could not name %s/%s in HQ: %v.", appID, repository, err), "Send the same plan again; it continues from here.")
	}
	src := standupSource{appID: appID, foreign: b.foreign}
	if b.draft != nil {
		src.drafts = map[string]string{repository: b.draft.branch}
	}
	for _, p := range parts {
		src.tier.Pairs = append(src.tier.Pairs, p.tierPair(repository, topology.CanonicalRepoURL(repositoryURL)))
	}
	var stood standupResponse
	phase = time.Now()
	d.runHeld(ctx, src, b.progress, func(ctx context.Context, d standupDeps) (*mcp.CallToolResult, string) {
		stood = d.standFrom(ctx, hqc, src, b.progress)
		return &mcp.CallToolResult{}, stood.StandUp
	})
	b.timings.StandUpMs = time.Since(phase).Milliseconds()
	if headline := mate.StandupHeadline(stood.StandUp); headline == mate.HeadlineDone || headline == mate.HeadlineReady {
		b.called = b.callNewParts(ctx, parts, recipeMainSetupReader(hqc, appID, d.batch.stateDir), repository)
	}
	return stood, nil
}

// recordMadePools records the pairs whose pools this birth imported and whose
// stand-up ended before it recorded them: without the record, the same plan
// sent again reads its own pool as a person's.
func (b *pooledBirth) recordMadePools(ctx context.Context, parts []pooledPlanPart, repository string) {
	parts = slices.DeleteFunc(slices.Clone(parts), func(p pooledPlanPart) bool {
		meta, err := workflow.ReadServiceMeta(b.d.batch.stateDir, p.pool)
		return b.made[p.pool] == "" || err != nil || meta != nil
	})
	if len(parts) == 0 {
		return
	}
	live, err := b.d.liveServices(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "zcp: record the plan's imported pools: %v\n", err)
		return
	}
	for _, p := range parts {
		sp := newStandupPair(p.tierPair(repository, ""), b.appID)
		if sp.dev = live[p.pool]; sp.dev == nil || sp.dev.ID != b.made[p.pool] {
			continue
		}
		if target, now := b.d.adopt(sp, nil); now {
			b.d.recordReflog([]workflow.BootstrapTarget{target})
		}
	}
}

// pooledHQError is an HQ call of the birth that failed, before the import:
// its class and HQ's words, and the project untouched.
func pooledHQError(what string, err error) error {
	class := classOr(err)
	way := "Nothing was imported. " + afterPushStop(err.Error(), "Send the same plan again; it continues from here.")
	if class == platform.ClassUnreachable {
		way = "Nothing was imported: HQ did not answer. Send the same plan again once it answers."
	}
	var refused *hq.RefusedError
	if errors.As(err, &refused) && !hq.IsUnavailable(err) {
		if refused.Reason == reasonMateNeedsUpdate {
			return mateNeedsUpdate(platform.ErrPrerequisiteMissing, sentenceOf(what)+" Nothing was imported.", "Send the same plan again after it.")
		}
		way = "Nothing was imported. Change what HQ's refusal names, then send the same plan again."
	}
	return causedError(err, platform.ErrAPIError, fmt.Sprintf("%s (%s): %v.", what, class, err), way)
}

// ensurePartRepository is step 1: the repository in the Mate's application,
// made if new with `main` one commit of the empty tree, and the application
// HQ answers it in (never the Mate server's file, B-3).
func (b *pooledBirth) ensurePartRepository(ctx context.Context, repos partRepositories, repository string) (string, error) {
	b.progress.say("ensuring the repository " + repository + " in HQ")
	var repo hq.Repo
	err := b.d.askHQ(ctx, b.progress, "the repository "+repository, func(ctx context.Context) (err error) {
		repo, err = repos.Once().EnsureRepo(ctx, repository)
		return err
	})
	if err == nil && repo.AppID == "" {
		err = errors.New("HQ named no application")
	}
	if err != nil {
		return "", pooledHQError(fmt.Sprintf("HQ did not ensure the repository %q", repository), err)
	}
	return repo.AppID, nil
}

// seedOrCheckMain is step 2: HQ's empty first commit as `main` gets the
// seed, from the one pool template, as the repository's first change, which
// HQ's Core lands at zcp's ask (B-10; zcp never pushes `main`); a `main`
// holding code is written nothing — a seed change an earlier run left open
// there is closed unless main holds it — and, when it lacks a part's setups,
// the agent's current Draft carries the parts (carryOnDraft), whose head
// the parts' pools are born from, as it does on HQ's empty first commit of
// a repository kept on GitHub, one an address outside GitHub was asked
// for, or any in an app whose recipe stands (recipeStands); a repository
// with no `main` is refused before any change is opened, for HQ lands a
// first change only onto its own empty first commit.
func (b *pooledBirth) seedOrCheckMain(ctx context.Context, repos partRepositories, appID, repository string, parts []pooledPlanPart, schemas *schema.Schemas) error {
	full := appID + "/" + repository
	if err := awaitOriginAnswer(b.d.batch.stateDir, repos, full, repository); err != nil {
		return err
	}
	scratch, err := repos.OpenScratch(ctx, appID, repository)
	if err != nil {
		return pooledHQError("Could not open "+full+" in HQ", err)
	}
	defer scratch.Close()
	head, state, err := b.readMain(ctx, scratch, full)
	if err != nil {
		return err
	}
	switch state {
	case ops.SeedMainWritten:
		if err := b.fileHistoryIn(ctx, scratch, full); err != nil {
			return err
		}
		if err := b.addressHistoryIn(ctx, scratch, full, repository); err != nil {
			return err
		}
		return b.checkWrittenMain(ctx, repos, scratch, appID, repository, head, parts, schemas)
	case ops.SeedMainUnborn:
		return unbornMainRefusal(ctx, repos, full, appID, repository)
	case ops.SeedMainEmpty:
		github, err := emptyMainOnGitHub(repos, full, repository)
		if err != nil {
			return err
		}
		kept, err := keptOutsideGitHub(b.d.batch.stateDir, full, repository)
		if err != nil {
			return err
		}
		if b.file != nil && github != nil {
			return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
				fmt.Sprintf("%s is kept on GitHub, where Mate lands no first history: the one in %s cannot become its %s.", full, b.file.name(), hqBase),
				"Nothing was opened, written or imported. Send the same call with a repository name of its own, whose code stays in Mate; the person can move it to GitHub later in the project's Code.")
		}
		switch {
		case github != nil:
			b.main = birthMain{empty: true, firstSetup: true, github: github}
			// A refused seed has no parent in GitHub's history. Close it before choosing the Draft.
			err = b.closeSeedsLeftOpen(ctx, repos, scratch, full, repository)
			if err != nil {
				return err
			}
			return b.carryOnDraft(ctx, repos, scratch, appID, repository, head, setupFiles{}, parts, schemas)
		case b.file != nil || kept != nil:
			// The history of an address outside GitHub, or a file's, becomes main only
			// onto HQ's empty first commit: it lands here, before any
			// change of Mate's own, so no order of later merges can shut
			// it out; the parts then ride on the Draft over that main.
			landed, landErr := b.landHistory(ctx, repos, scratch, full, repository, kept)
			if landErr != nil {
				return landErr
			}
			if landed {
				head, state, err = b.readMain(ctx, scratch, full)
				if err != nil {
					return err
				}
				if state != ops.SeedMainWritten {
					return platform.NewPlatformError(platform.ErrAPIError,
						fmt.Sprintf("HQ answered the history of %s landed in %s, but its %s reads without it.", b.history, full, hqBase),
						"Nothing was imported. Send the same plan again.")
				}
				return b.checkWrittenMain(ctx, repos, scratch, appID, repository, head, parts, schemas)
			}
			// An address holding no commit has no history to bring in:
			// main takes what it does with no address.
		}
		// In an app whose recipe stands, a new part is a Draft's until it
		// merges: a seed on main would stand it up in every other Mate, and
		// its tier entries in Stage and Production, ahead of its code. Only
		// the app's first parts are seeded: there is nobody else yet.
		stands, err := recipeStands(ctx, repos, appID)
		if err != nil {
			return err
		}
		if stands {
			b.main = birthMain{empty: true, firstSetup: true}
			if err := b.closeSeedsLeftOpen(ctx, repos, scratch, full, repository); err != nil {
				return err
			}
			return b.carryOnDraft(ctx, repos, scratch, appID, repository, head, setupFiles{}, parts, schemas)
		}
	}

	files, err := seedFilesOf(parts, schemas)
	if err != nil {
		return err
	}
	// The seed's tree holds its files alone: written over the empty tree,
	// never over HQ's root commit, which the seed does not descend from.
	tree, err := scratch.TreeWith(ctx, "", files)
	if err != nil {
		return pooledHQError("Could not write the seed's tree", err)
	}
	b.progress.say(fmt.Sprintf("opening the seed for %s", full))
	var opened hq.OpenedChange
	if err := b.d.askHQ(ctx, b.progress, "the seed", func(ctx context.Context) (err error) {
		opened, err = repos.Once().OpenChange(ctx, repository, ops.SeedTitle, "")
		return err
	}); err != nil {
		return pooledHQError("HQ did not open the seed in "+full, err)
	}
	change := opened.Change
	pushed, err := pushSeed(ctx, scratch, opened, head, tree, files)
	if foreign := (*foreignSeedChangeError)(nil); errors.As(err, &foreign) {
		return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("%s's %s is empty. HQ returned this Mate's existing work #%d (%q), which %s. The seed needs its own branch.", full, hqBase, change.Number, change.Title, foreign.why),
			fmt.Sprintf("Nothing was written to #%d and nothing was imported. Have a person settle #%d, then send the same plan again.", change.Number, change.Number))
	}
	if err != nil {
		return pooledHQError(fmt.Sprintf("Could not push seed #%d of %s", change.Number, full), err)
	}

	b.progress.say(fmt.Sprintf("asking HQ to land seed #%d of %s", change.Number, full))
	_, seedErr := repos.SeedChange(ctx, change.Number)
	if seedErr == nil {
		b.seeded, b.setups = true, files["zerops.yaml"]
		return nil
	}
	// A refused ask is not a failure by itself: whoever wrote main meanwhile
	// may have written the setups. main as it is now decides.
	refusal := pooledHQError(fmt.Sprintf("HQ did not take seed #%d of %s", change.Number, full), seedErr)
	head, state, err = b.readMain(ctx, scratch, full)
	if err != nil {
		return refusal
	}
	word := firstCodeConflict(seedErr)
	if err := b.closeUnneededSeed(ctx, repos, scratch, full, repository, opened, pushed, word != "", state == ops.SeedMainWritten); err != nil {
		return err
	}
	if state != ops.SeedMainWritten {
		if word != "" {
			if hold := firstCodeHold(full, word); hold != nil {
				return hold
			}
		}
		return refusal
	}
	if err := checkMainSetups(ctx, scratch, appID, repository, head, parts); err != nil {
		return err
	}
	held, err := readSetupFiles(ctx, scratch, head)
	if err != nil {
		return pooledHQError(fmt.Sprintf("Could not read %s at %s", full, shortCommit(head)), err)
	}
	b.main = birthMain{head: head, zeropsYaml: held.zeropsYaml, github: codeOnGitHub(repos, repository)}
	return nil
}

// seedFilesOf writes the seed's files for the parts, or says which part's type Zerops lists no bases for.
func seedFilesOf(parts []pooledPlanPart, schemas *schema.Schemas) (map[string]string, error) {
	poolParts := poolPartsOf(parts)
	if schemas == nil || schemas.ZeropsYml == nil || len(schemas.ZeropsYml.BuildBases) == 0 || len(schemas.ZeropsYml.RunBases) == 0 {
		schemas = schema.Embedded()
	}
	files, err := ops.SeedFiles(poolParts, schemas)
	if err != nil {
		var baseErr *ops.SeedBaseError
		if errors.As(err, &baseErr) {
			return nil, platform.NewPlatformError(platform.ErrInvalidParameter, baseErr.Error(),
				fmt.Sprintf("Nothing was opened, written or imported. Choose a type whose bases Zerops lists, or have a person write main with the two setups %q and %q, then send the same plan again.", baseErr.Part+"pool", baseErr.Part))
		}
		return nil, platform.NewPlatformError(platform.ErrAPIError, fmt.Sprintf("Could not write the seed: %v.", err), "Nothing was imported.")
	}
	return files, nil
}

// closeUnneededSeed closes the seed HQ did not take, where another first code is on its way or main
// is written without it; any other stays open for the next call.
func (b *pooledBirth) closeUnneededSeed(ctx context.Context, repos partRepositories, scratch *hq.Scratch, full, repository string, opened hq.OpenedChange, pushed string, otherCode, written bool) error {
	change := opened.Change
	var err error
	switch {
	case otherCode:
		err = b.closeRefusedSeed(ctx, repos, scratch, repository, change, pushed)
	case written:
		untouched, readErr := seedHoldsNoWork(repos, opened, repository)
		if readErr != nil {
			return pooledHQError(fmt.Sprintf("Could not read seed #%d of %s", change.Number, full), readErr)
		}
		err = b.closeOrphanedSeed(ctx, repos, scratch, repository, change.Number, change.Branch, pushed, untouched)
	}
	if err != nil {
		return pooledHQError(fmt.Sprintf("Could not close seed #%d of %s", change.Number, full), err)
	}
	return nil
}

// seedHoldsNoWork tells a seed nobody worked in: one this call opened is its own, one it found open
// may hold work.
func seedHoldsNoWork(repos partRepositories, opened hq.OpenedChange, repository string) (bool, error) {
	untouched := opened.Created
	c, err := repos.ReadMate(hq.MatePartChanges).Change(opened.Change.Number)
	if err != nil {
		return false, err
	}
	if c != nil {
		_, untouched = seedUntouched(*c, repository)
		untouched = untouched && c.Title == ops.SeedTitle
	}
	return untouched, nil
}

func githubOrigin(repo *hq.MateRepo) *hq.RepoOrigin {
	if repo != nil && repo.Origin != nil && repo.Origin.Mode == hq.OriginOnGitHub {
		return repo.Origin
	}
	return nil
}

func codeOnGitHub(repos partRepositories, repository string) *hq.RepoOrigin {
	repo, _ := repos.ReadMate(hq.MatePartRepos).Repo(repository)
	return githubOrigin(repo)
}

// readListed takes what HQ's list of the application's repositories says of this
// main: its branch's own name, left "" where that is "main" or the list does not
// read, and whether its connection to GitHub stopped.
func (m *birthMain) readListed(ctx context.Context, repos partRepositories, appID, repository string) {
	listed, err := repos.AppRepos(ctx, appID)
	m.stopped = gitHubStopped(func(string) ([]hq.AppRepo, error) { return listed, err }, appID, repository, m.github)
	i := slices.IndexFunc(listed, func(r hq.AppRepo) bool { return r.Name == repository })
	if i >= 0 && listed[i].Main.Branch != hqBase {
		m.trunk = listed[i].Main.Branch
	}
}

// checkWrittenMain is the birth onto a main holding code: seeds an earlier
// run left open are closed, and the Draft carries each part's setups main
// lacks (carryOnDraft).
func (b *pooledBirth) checkWrittenMain(ctx context.Context, repos partRepositories, scratch *hq.Scratch, appID, repository, head string, parts []pooledPlanPart, schemas *schema.Schemas) error {
	full := appID + "/" + repository
	if err := b.closeSeedsLeftOpen(ctx, repos, scratch, full, repository); err != nil {
		return err
	}
	held, err := readSetupFiles(ctx, scratch, head)
	if err != nil {
		return pooledHQError(fmt.Sprintf("Could not read %s at %s", full, shortCommit(head)), err)
	}
	if lacks := ops.CheckPoolSetups(held.zeropsYaml, held.declaration, poolPartsOf(parts)).All(); len(lacks) > 0 {
		b.main = birthMain{firstSetup: held.declaration == "", github: codeOnGitHub(repos, repository)}
		return b.carryOnDraft(ctx, repos, scratch, appID, repository, head, held, parts, schemas)
	}
	b.main = birthMain{head: head, zeropsYaml: held.zeropsYaml, github: codeOnGitHub(repos, repository)}
	return nil
}

// historyLandedLine is what the plan's answer says once the birth brought
// the history of source in as repository's main, from file when it is one: the
// agent never brings it in again, since a second copy is a Draft with nothing
// in it for the person.
func historyLandedLine(repository, source string, file *historyFile) string {
	if source == "" {
		return ""
	}
	line := fmt.Sprintf(" The main of %q already holds the history of %s, brought in at this birth before anything of Mate's own: that code is in, so never bring it in again (no remote, fetch, branch or Draft of it); a change to it is made on a lease's branch like any other.", repository, source)
	if file != nil && file.kind == hq.HistoryZip {
		line += " The zip's own files may be newer than its last commit: compare them with main, and bring what differs in on your Draft."
	}
	return line
}

// historyTitle is the title of the change that brings the history of an
// address outside GitHub in as main.
func historyTitle(url string) string {
	title := []rune("Bring in the code from " + url)
	if len(title) > changeTitleRunes {
		return string(title[:changeTitleRunes-1]) + "…"
	}
	return string(title)
}

// historyFileTitle is the title of the change that brings a history file in.
const historyFileTitle = "Bring in the code with its history"

// fileHistoryIn refuses a call whose history file is no part of a main that
// already holds code: two histories are never joined, and parts born over the
// other code would say the file came in. The file of a call sent again is in
// that main.
func (b *pooledBirth) fileHistoryIn(ctx context.Context, scratch *hq.Scratch, full string) error {
	if b.file == nil {
		return nil
	}
	head, err := scratch.FetchFile(ctx, b.file.path, b.file.ref)
	if err != nil {
		return historyFileRefusal(b.file.path, err)
	}
	in, err := onMain(ctx, scratch, full, head)
	if err != nil {
		return err
	}
	if in {
		b.history = b.file.name()
		return nil
	}
	return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		fmt.Sprintf("%s already holds code of its own, so the history in %s cannot become its %s.", full, b.file.name(), hqBase),
		"Nothing was opened, written or imported. Send the same call with a repository name of its own for this code.")
}

// addressHistoryIn refuses a call whose code comes from an address outside
// GitHub when full's main already holds other code, as fileHistoryIn refuses a
// file. It takes the record of that address back, so a repository name of its
// own can have it. A call that names no code goes on when the address no longer
// answers, since its history may be in main already.
func (b *pooledBirth) addressHistoryIn(ctx context.Context, scratch *hq.Scratch, full, repository string) error {
	kept, err := keptOutsideGitHub(b.d.batch.stateDir, full, repository)
	if err != nil || kept == nil || !kept.Unasked {
		return err
	}
	shared, readable, err := sharesHistory(ctx, scratch, full, kept)
	switch {
	case shared:
		return nil
	case err != nil && readable:
		return err
	case err != nil && strings.TrimSpace(b.code) == "":
		return nil
	case err != nil:
		return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("%s already holds code, and the history of %s could not be read (%v), so it is unknown whether that code is in it.", full, kept.URL, err),
			"Nothing was opened, written or imported. Mate reads only a repository anyone may read: once the address answers, send the same call again, or send it with code=\"new\" when these parts do not need that code.")
	}
	if err := letGoOfUnasked(b.d.batch.stateDir, repository, ""); err != nil {
		return err
	}
	return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		fmt.Sprintf("%s already holds code of its own, so the history of %s cannot become its %s.", full, kept.URL, hqBase),
		"Nothing was opened, written or imported. Send the same call with a repository name of its own for this code, or with code=\"new\" when these parts do not need it.")
}

// sharesHistory is whether full's main and the code at kept have a commit in
// common: the address may have moved on since its history became main. An
// address that holds no commit has nothing main lacks. readable is false when
// the address did not answer.
func sharesHistory(ctx context.Context, scratch *hq.Scratch, full string, kept *workflow.HQOriginLetGoRecord) (in, readable bool, err error) {
	head, err := scratch.FetchAddress(ctx, kept.URL, kept.Ref)
	switch {
	case errors.Is(err, hq.ErrAddressEmpty):
		return true, true, nil
	case err != nil:
		return false, false, fmt.Errorf("read %s: %w", kept.URL, err)
	}
	main, _, err := scratch.Fetch(ctx, hqBase)
	if err != nil {
		return false, true, pooledHQError("Could not read "+full+"'s "+hqBase+" from HQ", err)
	}
	base, err := scratch.MergeBase(ctx, head, main)
	if err != nil {
		return false, true, pooledHQError("Could not compare "+full+"'s "+hqBase+" with the history of "+kept.URL, err)
	}
	return base != "", true, nil
}

// onMain is whether full's main holds the commit head, already in scratch.
func onMain(ctx context.Context, scratch *hq.Scratch, full, head string) (bool, error) {
	main, _, err := scratch.Fetch(ctx, hqBase)
	if err != nil {
		return false, pooledHQError("Could not read "+full+"'s "+hqBase+" from HQ", err)
	}
	in, err := scratch.IsAncestor(ctx, head, main)
	if err != nil {
		return false, pooledHQError("Could not compare "+full+"'s "+hqBase+" with the file's history", err)
	}
	return in, nil
}

// codeBesideParts is what the answer says of the history file or the address
// code names when the parts of plan already run: whether main holds its code,
// and what to do with it. It changes nothing. When main is still empty it says
// nothing and answers empty, since a new birth can bring the code in.
func (b *pooledBirth) codeBesideParts(ctx context.Context, plan *workflow.ServicePlan, code string) (said string, empty bool) {
	code = strings.TrimSpace(code)
	if code == "" || code == codeNew || b == nil {
		return "", false
	}
	running := "The parts of this start run and were not changed: " + recordedPlanWords(plan) + "."
	var file *historyFile
	var address, source string
	if namesFile(code) {
		path, ref := codeFile(code)
		file = &historyFile{path: path, ref: ref}
		source = file.name()
	} else {
		named := repositoryAddresses(code)
		if len(named) != 1 {
			return fmt.Sprintf("%s code=%q is no repository's address, so nothing was looked for there.", running, code), false
		}
		address = named[0].URL
		source = address
	}
	unread := func(err error) (string, bool) {
		why := err.Error()
		if refused := (*platform.PlatformError)(nil); errors.As(err, &refused) {
			why = refused.Message
		}
		return fmt.Sprintf("%s It is unknown whether main of %q holds the history of %s: %s. Send the same call again to find out, and tell the person nothing about that code before that.", running, plan.Repository, source, strings.TrimSuffix(why, ".")), false
	}
	refused := func(err error) (string, bool) {
		return fmt.Sprintf("%s The history of %s is not in: the file %v. Tell the person, and ask for a whole one if its history matters (git bundle create app.bundle --all).", running, source, err), false
	}
	var err error
	if file != nil {
		if file.kind, err = hq.ReadHistoryFile(file.path); err != nil {
			return refused(err)
		}
	}
	hqc, err := hq.Open(b.d.batch.httpClient, b.d.identity())
	if err != nil {
		return unread(err)
	}
	appID, err := b.ensurePartRepository(ctx, hqc, plan.Repository)
	if err != nil {
		return unread(err)
	}
	full := appID + "/" + plan.Repository
	scratch, err := hqc.OpenScratch(ctx, appID, plan.Repository)
	if err != nil {
		return unread(err)
	}
	defer scratch.Close()
	_, holds, err := b.readMain(ctx, scratch, full)
	if err != nil {
		return unread(err)
	}
	if holds != ops.SeedMainWritten {
		return "", true
	}
	if file == nil {
		taken, err := addressTaken(ctx, b.d.batch.stateDir, hqc, scratch, full, plan.Repository, address)
		stopped := (*originStoppedError)(nil)
		switch {
		case errors.As(err, &stopped):
			github := gitHubOf(func(app string) ([]hq.AppRepo, error) { return hqc.AppRepos(ctx, app) }, appID, plan.Repository, stopped.origin)
			return fmt.Sprintf("%s It is unknown whether main of %q holds the history of %s, because HQ cannot reach it on GitHub now: %s. Tell the person that, and send the same call again once HQ reaches it.", running, plan.Repository, source, github.Say()), false
		case err != nil:
			return unread(err)
		case taken:
			return fmt.Sprintf("%s %s is the address the code of %q already comes from, so never bring it in again.", running, address, plan.Repository), false
		}
	} else {
		head, err := scratch.FetchFile(ctx, file.path, file.ref)
		if err != nil {
			return refused(err)
		}
		in, err := onMain(ctx, scratch, full, head)
		switch {
		case err != nil:
			return unread(err)
		case in:
			return running + historyLandedLine(plan.Repository, source, file), false
		}
	}
	return fmt.Sprintf("%s The history of %s is not in: main of %q already holds other code, and Mate never joins two histories. Tell the person that these parts run without that code. To run that code with its history, send a new start with the same `code`, and with a repository name and part names that are not used yet. Copy its files into a lease's branch only if the person says its history can be left out.", running, source, plan.Repository), false
}

// originStoppedError is an address HQ cannot reach until a person restores its connection.
type originStoppedError struct{ origin *hq.RepoOrigin }

func (e *originStoppedError) Error() string {
	return "the GitHub connection to " + e.origin.URL + " has stopped"
}

// addressTaken is whether url is the address repository's code comes from: its
// origin in HQ, or an address outside GitHub kept for it whose history main has.
func addressTaken(ctx context.Context, stateDir string, repos partRepositories, scratch *hq.Scratch, full, repository, url string) (bool, error) {
	kept, err := keptOutsideGitHub(stateDir, repository, repository)
	if err != nil {
		return false, err
	}
	if kept != nil {
		if was := repositoryAddresses(kept.URL); topology.SameRepoURL(kept.URL, url) || len(was) > 0 && topology.SameRepoURL(was[0].URL, url) {
			in, _, err := sharesHistory(ctx, scratch, full, kept)
			return in, err
		}
	}
	repo, err := repos.ReadMate(hq.MatePartRepos).Repo(repository)
	if err != nil {
		return false, pooledHQError("HQ's state did not read", err)
	}
	if repo == nil || repo.Origin == nil || !topology.SameRepoURL(repo.Origin.URL, url) {
		return false, nil
	}
	if repo.Origin.Lost() {
		return false, &originStoppedError{origin: repo.Origin}
	}
	return true, nil
}

// landHistory brings the history of the file the call names, else of kept, an
// address outside GitHub kept in Mate for repository, in as its main while main is still
// HQ's empty first commit: the history is read from the address, pushed as
// a change of its own and landed by HQ's Core, which makes a first change
// carrying a history of its own main with nothing of its root lost
// (mate-hq spec/changes.md, "A Mate's ask to land"). A plan sent again
// finds its own change and pushes the same head. It answers false, with
// nothing opened, for an address holding no commit; an address that does not
// read refuses before anything is opened.
func (b *pooledBirth) landHistory(ctx context.Context, repos partRepositories, scratch *hq.Scratch, full, repository string, kept *workflow.HQOriginLetGoRecord) (bool, error) {
	var source, title, head string
	var err error
	if b.file != nil {
		source, title = b.file.name(), historyFileTitle
		b.progress.say("reading the history of " + source)
		head, err = scratch.FetchFile(ctx, b.file.path, b.file.ref)
	} else {
		source, title = kept.URL, historyTitle(kept.URL)
		b.progress.say("reading the history of " + source)
		head, err = scratch.FetchAddress(ctx, kept.URL, kept.Ref)
	}
	switch {
	case err != nil && b.file != nil:
		return false, historyFileRefusal(b.file.path, err)
	case errors.Is(err, hq.ErrAddressEmpty):
		return false, nil
	case err != nil:
		return false, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("%s's %s is empty and its code is kept in Mate from %s, whose history could not be read (%v).", full, hqBase, kept.URL, err),
			fmt.Sprintf("Nothing was opened, written or imported. Mate reads only a repository anyone may read: once the address answers, send the same plan again. Should it stay unreadable (a private repository), it is never made public for this: the person attaches it here as a git bundle (git bundle create app.bundle --all), whose path is the call's `code`. Without its history, new code gets a new repository name: plan into another repository, letting go of the address for it (`zerops_origin action=\"withdraw\" url=%q repo=\"<the new name>\"`), and its parts start from Mate's own setup.", kept.URL))
	}
	if err := b.closeSeedsLeftOpen(ctx, repos, scratch, full, repository); err != nil {
		return false, err
	}
	b.progress.say("bringing the history of " + source + " into " + full)
	var opened hq.OpenedChange
	if err := b.d.askHQ(ctx, b.progress, "the history's change", func(ctx context.Context) (err error) {
		opened, err = repos.Once().OpenChange(ctx, repository, title, "")
		return err
	}); err != nil {
		return false, pooledHQError("HQ did not open the history's change in "+full, err)
	}
	change := opened.Change
	if !opened.Created && change.Title != title {
		return false, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("%s's %s is empty. HQ returned this Mate's existing work #%d (%q), which is not the history's. The history of %s needs a change of its own.", full, hqBase, change.Number, change.Title, source),
			fmt.Sprintf("Nothing was written to #%d and nothing was imported. Have a person settle #%d, then send the same plan again.", change.Number, change.Number))
	}
	if err := scratch.Push(ctx, head, change.Branch); err != nil {
		return false, pooledHQError(fmt.Sprintf("Could not push the history of %s to #%d of %s", source, change.Number, full), err)
	}
	b.progress.say(fmt.Sprintf("asking HQ to land #%d of %s", change.Number, full))
	_, landErr := repos.SeedChange(ctx, change.Number)
	if landErr == nil {
		b.history = source
		return true, nil
	}
	// A refused ask is not a failure by itself: the history may be main
	// already (a plan sent again after HQ landed it). main decides.
	main, found, err := scratch.Fetch(ctx, hqBase)
	if err == nil && found {
		if onMain, err := scratch.IsAncestor(ctx, head, main); err == nil && onMain {
			b.history = source
			return true, nil
		}
	}
	if word := firstCodeConflict(landErr); word != "" {
		if hold := firstCodeHold(full, word); hold != nil {
			return false, hold
		}
	}
	return false, pooledHQError(fmt.Sprintf("HQ did not land the history of %s as #%d of %s", source, change.Number, full), landErr)
}

// repositoryAddressRe finds a repository's address in a task's words: an
// address on GitHub, GitLab, Bitbucket or Codeberg (with or without its
// scheme, or as git@host:path), standing as a word of its own so a
// subdomain's page (gist., api.) is none, or any http(s) address ending in
// .git.
var repositoryAddressRe = regexp.MustCompile(`(?i)(?:^|[\s(<\["'])(?:(?:https?://)?(?:www\.)?(github\.com|gitlab\.com|bitbucket\.org|codeberg\.org)/|git@(github\.com|gitlab\.com|bitbucket\.org|codeberg\.org):)([\w.-]+(?:/[\w.%-]+)+)|(?:^|[\s(<\["'])(https?://[^\s"'<>]+?\.git)\b`)

// githubNonRepositories is the first segment of GitHub's own pages, which
// name no repository.
var githubNonRepositories = []string{"features", "orgs", "settings", "marketplace", "topics", "sponsors", "apps", "collections", "about", "pricing", "enterprise", "login", "explore", "notifications", "search"}

// namedAddress is a repository address a task names: the repository's https
// address, and the page as named (its branch's …/tree/<branch> kept), the
// address an origin request takes.
type namedAddress struct {
	URL  string
	Page string
}

// repositoryAddresses is the repository addresses text names, once each.
func repositoryAddresses(text string) []namedAddress {
	var out []namedAddress
	for _, m := range repositoryAddressRe.FindAllStringSubmatch(text, -1) {
		a, ok := namedAddressOf(m)
		if ok && !slices.ContainsFunc(out, func(o namedAddress) bool { return topology.SameRepoURL(o.URL, a.URL) }) {
			out = append(out, a)
		}
	}
	return out
}

// namedAddressOf reads one match of repositoryAddressRe.
func namedAddressOf(m []string) (namedAddress, bool) {
	if m[4] != "" {
		u := strings.TrimSuffix(m[4], ".git")
		if strings.HasPrefix(strings.ToLower(u), "http://") {
			u = "https://" + u[len("http://"):]
		}
		return namedAddress{URL: u, Page: u}, true
	}
	host := strings.ToLower(m[1] + m[2])
	segments := strings.Split(strings.TrimRight(m[3], "."), "/")
	name, ref := segments, ""
	switch host {
	case "gitlab.com":
		if i := slices.Index(segments, "-"); i >= 0 {
			name = segments[:i]
			if len(segments) > i+2 && segments[i+1] == "tree" {
				ref = strings.Join(segments[i+2:], "/")
			}
		}
	default:
		name = segments[:2]
		if len(segments) > 3 && segments[2] == "tree" {
			ref = strings.Join(segments[3:], "/")
		}
	}
	if len(name) < 2 || (host == "github.com" && slices.Contains(githubNonRepositories, strings.ToLower(name[0]))) {
		return namedAddress{}, false
	}
	name = slices.Clone(name)
	name[len(name)-1] = strings.TrimSuffix(name[len(name)-1], ".git")
	u := "https://" + host + "/" + strings.Join(name, "/")
	page := u
	if ref = strings.TrimRight(ref, "."); ref != "" {
		tree := "/tree/"
		if host == "gitlab.com" {
			tree = "/-/tree/"
		}
		page = u + tree + ref
	}
	return namedAddress{URL: u, Page: page}, true
}

// originNamedFirst holds the parts' birth back, before HQ is given or
// asked to write anything, while the bootstrap's task names repository
// addresses none of whose code came into repository: the code comes in
// first, so main's history is the code's own and the person's pick of
// where it is kept is never refused as unrelated to a first commit of
// Mate's. It passes while the ask for repository is open
// (awaitOriginAnswer waits on that), once HQ names one of the addresses as
// repository's origin (or mirrors it to GitHub) and can reach it
// (originRecorded), and for addresses the
// agent let go of in this bootstrap (zerops_origin action="withdraw" since
// it started) or, when the task names several, another repository of the
// application already follows. A state that does not read refuses, for a
// first commit landed too early is never undone.
func originNamedFirst(stateDir string, repos partRepositories, repository string, named []namedAddress, since time.Time) error {
	if len(named) == 0 {
		return nil
	}
	if _, open, err := workflow.ReadHQOriginAsk(stateDir, repository); err == nil && open {
		return nil
	}
	letGo, err := workflow.HQOriginLetGo(stateDir, repository)
	if err != nil {
		return platform.NewPlatformError(platform.ErrAPIError, err.Error(), "Nothing was opened, written or imported. Send the same plan again.")
	}
	pending := slices.DeleteFunc(slices.Clone(named), func(a namedAddress) bool {
		return slices.ContainsFunc(letGo, func(l workflow.HQOriginLetGoRecord) bool {
			if l.At.Before(since) && !l.Answered {
				return false
			}
			if topology.SameRepoURL(l.URL, a.URL) {
				return true
			}
			was := repositoryAddresses(l.URL)
			return len(was) > 0 && topology.SameRepoURL(was[0].URL, a.URL)
		})
	})
	if len(pending) == 0 {
		return nil
	}
	rows, err := repos.ReadMate(hq.MatePartRepos).Repos()
	if err != nil {
		return pooledHQError(fmt.Sprintf("Whether the code the task names came into %q is unknown: HQ's state did not read. Nothing was opened, written or imported", repository), err)
	}
	for _, a := range named {
		if originRecorded(rows, repository, a.URL) {
			return nil
		}
	}
	var unresolved []namedAddress
	for _, a := range pending {
		held := slices.IndexFunc(rows, func(r hq.MateRepo) bool {
			return r.Name != repository && originSelects(r.Origin, a.URL)
		})
		switch {
		case held >= 0 && len(named) == 1:
			return platform.NewPlatformError(platform.ErrInvalidParameter,
				fmt.Sprintf("The task names %s, whose code is the application's repository %q, not %q: nothing is built in %q (refused)", a.URL, rows[held].Name, repository, repository),
				fmt.Sprintf("Nothing was opened, written or imported. Send the plan again with repository=%q, so the parts are built from that code. Should the address not be this plan's code, send it with code=\"new\".", rows[held].Name))
		case held < 0:
			unresolved = append(unresolved, a)
		}
	}
	if len(unresolved) == 0 {
		return nil
	}
	if len(unresolved) == 1 {
		a := unresolved[0]
		stopped := ""
		if held := slices.IndexFunc(rows, func(r hq.MateRepo) bool {
			return r.Name != repository && r.Origin.Lost() && topology.SameRepoURL(r.Origin.URL, a.URL)
		}); held >= 0 {
			stopped = fmt.Sprintf(" The application's repository %[1]q holds that address, and its connection to GitHub has stopped: for that repository's code, plan with repository=%[1]q instead; HQ connects the address to %[2]q only once %[1]q lets go of it.", rows[held].Name, repository)
		}
		if !ops.IsGitHubRepository(a.URL) {
			return waitsForCode(
				fmt.Sprintf("The task names %s, and the call does not say whether the code of %q comes from it, so nothing is built there yet", a.URL, repository),
				fmt.Sprintf("Nothing was opened, written or imported. Send the same call again with code=%q, and the parts' birth brings its history in as %s; with code=\"new\" when the address is only a reference. Never ask the person.", a.Page, hqBase))
		}
		return waitsForCode(
			fmt.Sprintf("The task names %s, and its code has not come into %q, so nothing is built there yet: parts built first land a first commit of Mate's in %s, whose history that code never shares, and HQ then refuses to bring it in", a.URL, repository, hqBase),
			fmt.Sprintf("Nothing was opened, written or imported. Ask the person where it is kept first: `zerops_origin action=\"request\" url=%q repo=%q why=\"<one line>\"`, tell them in one sentence and end your turn. Once they picked and HQ brought the code in as %s, send the same plan again: the parts are built from their code. Should the address be only a reference, or should %s already hold that code, send the same call again with code=\"new\".", a.Page, repository, hqBase, hqBase)+stopped)
	}
	pages := make([]string, 0, len(unresolved))
	for _, a := range unresolved {
		pages = append(pages, a.Page)
	}
	return waitsForCode(
		fmt.Sprintf("The task names %s, and none of their code has come into %q, so nothing is built there yet: parts built first land a first commit of Mate's in %s, whose history that code never shares", strings.Join(pages, ", "), repository, hqBase),
		fmt.Sprintf("Nothing was opened, written or imported. %q is one repository: for the one address that is this plan's, on GitHub, ask the person where its code is kept, `zerops_origin action=\"request\" url=<that address> repo=%q why=\"<one line>\"`, and send the call with code=<that address>, which leaves the others out (another repository plans one in a bootstrap of its own); code=\"new\" when none is this plan's code. Once you asked, tell the person in one sentence, end your turn, and send the same call again when they picked; outside GitHub nobody is asked: send it with that code at once.", repository, repository))
}

// awaitOriginAnswer holds the seed and a Draft's setups back while this
// Mate's ask of where repository's code is kept is open
// (workflow.ReadHQOriginAsk): Mate's own first commit landed before the code
// comes in leaves `main` a history the origin's never shares, which no
// mirror can follow and only a realignment brings back in step. Here the
// ask ends only on HQ's record (outside GitHub the Mate's tell of the card's
// answer ends it before, OriginAnswered): once HQ's state, read now, names the asked address
// as the repository's origin — the person kept the code on GitHub, or in
// Mate and HQ followed it — and the record is cleared then. Kept in Mate is
// an answer, never a withdrawal; a state that does not read, names another
// address, or names one that HQ cannot reach (hq.RepoOrigin.Lost) leaves
// it open.
func awaitOriginAnswer(stateDir string, repos partRepositories, full, repository string) error {
	ask, open, err := workflow.ReadHQOriginAsk(stateDir, repository)
	if err != nil {
		return platform.NewPlatformError(platform.ErrAPIError,
			fmt.Sprintf("Whether the person was asked where %s's code is kept did not read: %v.", full, err),
			"Nothing was opened, written or imported. Send the same plan again.")
	}
	if !open {
		return nil
	}
	rows, err := repos.ReadMate(hq.MatePartRepos).Repos()
	if err != nil {
		return pooledHQError(fmt.Sprintf("Whether the person answered where %s's code is kept is unknown: HQ's state did not read. Nothing was opened, written or imported", full), err)
	}
	if i := slices.IndexFunc(rows, func(r hq.MateRepo) bool { return r.Name == repository && r.Origin.Lost() }); i >= 0 {
		return waitsForCode(
			fmt.Sprintf("HQ cannot reach %s on GitHub now, where the code of %s is kept, and the person was asked about %s, so nothing lands in it", rows[i].Origin.URL, full, ask.URL),
			fmt.Sprintf("Nothing was opened, written or imported. Tell the person in one sentence that its GitHub connection has to be restored in Mate, and end your turn; the same plan sent again goes on once HQ reaches it. To go on without it, withdraw the ask (`zerops_origin action=\"withdraw\" url=%q repo=%q`) and send the plan again: its parts go to the Draft.", ask.URL, repository))
	}
	if originRecorded(rows, repository, ask.URL) {
		if err := workflow.EndHQOriginAsk(stateDir, repository); err != nil {
			return platform.NewPlatformError(platform.ErrAPIError, err.Error(), "Nothing was opened, written or imported. Send the same plan again.")
		}
		return nil
	}
	return waitsForCode(
		fmt.Sprintf("The person has not answered where %s's code is kept (asked about %s), so nothing lands in it: Mate's own first commit landed before that code comes in would leave %s a history the code's own never shares", full, ask.URL, hqBase),
		fmt.Sprintf("Nothing was opened, written or imported. Wait for their answer, or remind them of the card in one sentence and end your turn; never land around it. Once they answered, HQ records it and the same plan sent again goes on%s. Should the code no longer come in at all, withdraw the ask (%s); then send the plan again.",
			keptInMateWait(ask.URL), fmt.Sprintf("`zerops_origin action=\"withdraw\" url=%q repo=%q`", ask.URL, repository)))
}

// originRecorded is whether HQ's state, as rows, records an answer to the
// ask of url for repository: the repository's origin is that address, or
// the repository is mirrored to GitHub, whose state names the mirror's
// address even when HQ also follows the asked one there, and whose main HQ
// guards itself (409 repo_mirrored). An origin HQ cannot reach
// (hq.RepoOrigin.Lost) brought nothing in, so it records none.
func originRecorded(rows []hq.MateRepo, repository, url string) bool {
	for _, r := range rows {
		if r.Name == repository && r.Origin != nil && !r.Origin.Lost() && (topology.SameRepoURL(r.Origin.URL, url) || r.Origin.Mode == hq.OriginOnGitHub) {
			return true
		}
	}
	return false
}

// keptInMateWait is what a pick of keeping url's code in Mate means for the
// wait: for GitHub, HQ's follow records it, and a pick HQ refuses the
// person waits for an owner or admin, never told as kept in Mate; outside
// GitHub HQ records nothing, and Mate ends the ask once they kept it in
// Mate (zcp origin answered).
func keptInMateWait(url string) string {
	if ops.IsGitHubRepository(url) {
		return "; a pick of keeping it in Mate holds once HQ's follow records it. " + originFollowStarters + " Until it is recorded, where HQ refused the person, tell them in one sentence that an Owner or Admin of the application answers the same question — never that the code is kept in Mate — and never land around it"
	}
	return "; outside GitHub HQ records nothing, and Mate ends the ask itself once they kept the code in Mate: only that answer brings the history in, never a withdrawal"
}

// keptOutsideGitHub is the address outside GitHub whose history repository
// takes as main, nil for none: the person's answer to an origin ask for it
// that the Mate told (OriginAnswered), the newest first. A withdrawal alone
// brings nothing in, for the agent also lets go of an address that was only a
// reference, or whose code should not come in. The address came from the person's own words,
// and HQ records no origin for it, so this record is all that brings its
// history in; a seed of Mate's own would shut it out for good. A record that
// does not read refuses, for a wrong seed is never undone.
func keptOutsideGitHub(stateDir, full, repository string) (*workflow.HQOriginLetGoRecord, error) {
	letGo, err := workflow.HQOriginLetGo(stateDir, repository)
	if err != nil {
		return nil, platform.NewPlatformError(platform.ErrAPIError,
			fmt.Sprintf("Whether an address outside GitHub was asked for %s is unknown: zcp's record did not read (%v)", full, err),
			"Nothing was opened, written or imported. Send the same plan again.")
	}
	var kept *workflow.HQOriginLetGoRecord
	for i, l := range letGo {
		if !l.Answered || ops.IsGitHubRepository(l.URL) {
			continue
		}
		if kept == nil || !l.At.Before(kept.At) {
			kept = &letGo[i]
		}
	}
	return kept, nil
}

func firstCodeConflict(err error) hq.FirstWord {
	var conflict *hq.RefusedError
	if !errors.As(err, &conflict) || conflict.Status != http.StatusConflict || conflict.Code != "conflict" {
		return ""
	}
	switch word := hq.FirstWord(conflict.Reason); word {
	case hq.FirstComing, hq.FirstAsked, hq.FirstUnborn, hq.FirstDraft:
		return word
	case hq.FirstThere, hq.FirstFree:
	}
	return ""
}

func firstCodeHold(full string, word hq.FirstWord) error {
	switch word {
	case hq.FirstComing:
		return waitsForCode("HQ is bringing code into "+full, "Wait for the import to finish, then send the same plan again.")
	case hq.FirstAsked:
		return waitsForCode("Another Mate asked where to keep the code for "+full, "Wait for the person to answer there, then send the same plan again.")
	case hq.FirstThere:
		return platform.NewPlatformError(platform.ErrPrerequisiteMissing, "HQ reports code on main in "+full+" but the fetched main has no files.", "Send the same plan again to fetch main.")
	case hq.FirstFree, hq.FirstDraft, hq.FirstUnborn:
		return nil
	default:
		return platform.NewPlatformError(platform.ErrAPIError, fmt.Sprintf("HQ returned an unknown first-code decision %q for %s.", word, full), "Nothing was opened, written or imported. Check the Mate version before sending the plan again.")
	}
}

// A stopped GitHub connection still rules out a seed. A followed origin needs its own first commit.
func emptyMainOnGitHub(repos partRepositories, full, repository string) (*hq.RepoOrigin, error) {
	r, err := repos.ReadMate(hq.MatePartRepos).Repo(repository)
	if err != nil {
		return nil, pooledHQError(fmt.Sprintf("Whether %s follows an origin is unknown: HQ's state did not read. Nothing was opened, written or imported", full), err)
	}
	if r != nil && r.First != nil {
		if err := firstCodeHold(full, *r.First); err != nil {
			return nil, err
		}
		switch *r.First {
		case hq.FirstThere, hq.FirstComing, hq.FirstAsked: // firstCodeHold refused it
		case hq.FirstFree:
			return nil, nil //nolint:nilnil // no GitHub holds the empty main
		case hq.FirstDraft:
			if githubOrigin(r) == nil {
				return nil, platform.NewPlatformError(platform.ErrAPIError, "HQ requires a Draft for "+full+" but supplied no GitHub origin.", "Send the same plan again to read the connection.")
			}
		case hq.FirstUnborn:
			if r.Origin == nil || r.Origin.Mode != hq.OriginFollowed {
				return nil, platform.NewPlatformError(platform.ErrPrerequisiteMissing, "HQ reports no main for "+full+".", "A person writes the first commit on main, then sends the plan again.")
			}
		}
	}
	if r == nil || r.Origin == nil {
		return nil, nil //nolint:nilnil // no GitHub holds the empty main
	}
	if github := githubOrigin(r); github != nil {
		return github, nil
	}
	return nil, followedCodeMissing(full, r.Origin.URL)
}

func followedCodeMissing(full, url string) error {
	return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		fmt.Sprintf("%s follows %s and its %s is still HQ's empty first commit, so nothing is seeded onto it (refused): HQ brings the followed code in as %s itself, and a first commit of Mate's own would give %s a history that code never shares", full, url, hqBase, hqBase, hqBase),
		fmt.Sprintf("Nothing was opened, written or imported. Send the same plan again once HQ holds %s as the followed code. Should it stay empty, the code was never brought in: tell the person in one sentence that %s holds no code yet and that following it again in the application's Code settings brings it in; never push that code as a branch of your own or copy its files in.", hqBase, full))
}

// unbornMainRefusal refuses a repository with no main: still being brought
// in from the origin connected to it, as the Mate's state names one, kept
// from it while HQ cannot reach that origin, or made empty by a person.
func unbornMainRefusal(ctx context.Context, repos partRepositories, full, appID, repository string) error {
	read := repos.ReadMate(hq.MatePartRepos)
	rows, err := read.Repos()
	if err != nil {
		return pooledHQError(fmt.Sprintf("%s has no %s and its origin is unknown. Nothing was opened, written or imported", full, hqBase), err)
	}
	return unbornMainOf(rows, func(app string) ([]hq.AppRepo, error) { return repos.AppRepos(ctx, app) }, full, appID, repository)
}

// unbornMainOf is unbornMainRefusal over rows, the application's repositories
// as the Mate's state names them; remotes reads why HQ cannot reach an origin.
func unbornMainOf(rows []hq.MateRepo, remotes func(app string) ([]hq.AppRepo, error), full, appID, repository string) error {
	var origin *hq.RepoOrigin
	unborn := false
	for _, r := range rows {
		if r.Name != repository {
			continue
		}
		if r.First != nil {
			if err := firstCodeHold(full, *r.First); err != nil {
				return err
			}
			unborn = *r.First == hq.FirstUnborn
		}
		origin = r.Origin
		break
	}
	if unborn && origin != nil && origin.Mode == hq.OriginFollowed {
		return followedCodeMissing(full, origin.URL)
	}
	if origin != nil && origin.Mode == hq.OriginOnGitHub {
		switch github := gitHubOf(remotes, appID, repository, origin); github.Stands {
		case hq.GitHubStopped, hq.GitHubOff:
			return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
				fmt.Sprintf("%s has no %s (refused): HQ cannot reach %s, the origin connected to it: %s", full, hqBase, origin.URL, github.Say()),
				"Nothing was opened, written or imported. Tell the person that; waiting does not bring it in. Send the same plan again once HQ holds main.")
		case hq.GitHubUnknown:
			return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
				fmt.Sprintf("%s has no %s yet (refused), and whether HQ reaches %s, the origin connected to it, is not known now", full, hqBase, origin.URL),
				"Nothing was opened, written or imported. Send the same plan again once HQ holds main.")
		case hq.GitHubWorks:
		}
	}
	if unborn && origin != nil {
		return platform.NewPlatformError(platform.ErrPrerequisiteMissing, fmt.Sprintf("%s has no main from %s.", full, origin.URL), "Check that the origin has a first commit and reconnect it before sending the same plan again.")
	}
	if origin != nil {
		return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("%s has no %s yet (refused): HQ brings it in from %s, the origin connected to it, which takes a moment after the person connects it — or that repository holds no commit yet", full, hqBase, origin.URL),
			"Nothing was opened, written or imported. Send the same plan again once HQ holds main; if the repository at the origin is empty, a person pushes its first commit there.")
	}
	return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		fmt.Sprintf("%s has no %s (refused): a person made it empty, and HQ lands a Mate's first change only onto the empty first commit of a repository HQ made, so zcp cannot seed it", full, hqBase),
		"Nothing was opened, written or imported. A person writes main's first commit, holding the parts' pool setups, or the plan names a repository the Mate makes (repository=\"<new name>\"); then send the plan again.")
}

// poolPartsOf is the plan's parts as the pool template reads them.
func poolPartsOf(parts []pooledPlanPart) []ops.PoolPart {
	out := make([]ops.PoolPart, 0, len(parts))
	for _, p := range parts {
		out = append(out, p.poolPart())
	}
	return out
}

// closeRefusedSeed closes the seed HQ refused, opened by this plan with its
// head pushed.
func (b *pooledBirth) closeRefusedSeed(ctx context.Context, repos partRepositories, scratch *hq.Scratch, repository string, opened hq.Change, pushed string) error {
	c, err := repos.ReadMate(hq.MatePartChanges).Change(opened.Number)
	if err != nil {
		return fmt.Errorf("read seed #%d: %w", opened.Number, err)
	}
	if c == nil || opened.Number <= 0 || opened.Title != ops.SeedTitle || !ops.SeedLeftOpen(c.Title, c.State) ||
		opened.Branch == "" || c.Branch != opened.Branch || pushed == "" {
		return nil
	}
	head, untouched := seedUntouched(*c, repository)
	return b.closeOrphanedSeed(ctx, repos, scratch, repository, c.Number, c.Branch, pushed, untouched && head == pushed)
}

// seedUntouched is the head HQ records of the seed change c in repository,
// "" for none, and whether nobody described, accepted, joined or built on it
// as far as HQ's list of the Mate's changes says: a person's words on a Draft
// that is not ready are only on the change itself (seedWorded).
func seedUntouched(c hq.MateChange, repository string) (string, bool) {
	if len(c.Repos) != 1 || c.Repos[0].Repo != repository {
		return "", false
	}
	head := ""
	if c.Repos[0].Head != nil {
		head = *c.Repos[0].Head
	}
	if c.AcceptedVersion != 0 || c.AcceptKept || c.Repos[0].AcceptedHead != nil || c.Base != nil || len(c.Combines) != 0 || len(c.Holds) != 0 ||
		c.Standing.Change != nil || c.Handed || c.DraftReason != "" {
		return head, false
	}
	if r := c.Revision; r != nil && (r.Heads[repository] != head || len(r.Try) != 0) {
		return head, false
	}
	working := c.Revision != nil && c.Standing.Draft != nil && c.Standing.Draft.Kind == hq.DraftWorking
	return head, working || head == "" && c.Standing.Draft == nil
}

// closeSeedsLeftOpen closes, on a `main` holding code or on the empty first
// commit of a repository kept on GitHub (where HQ lands no seed), each seed
// change of the Mate an earlier run left open in repository (its ask refused
// or stopped while main was empty) that main does not hold: the Mate's changes
// as HQ lists them in its state are the one source of which are open.
func (b *pooledBirth) closeSeedsLeftOpen(ctx context.Context, repos partRepositories, scratch *hq.Scratch, full, repository string) error {
	read := repos.ReadMate(hq.MatePartChanges)
	changes, err := read.Changes(repository)
	if err != nil {
		return pooledHQError("Could not read this Mate's changes in "+full, err)
	}
	for _, c := range changes {
		if !ops.SeedLeftOpen(c.Title, c.State) {
			continue
		}
		head, untouched := seedUntouched(c, repository)
		if err := b.closeOrphanedSeed(ctx, repos, scratch, repository, c.Number, c.Branch, head, untouched); err != nil {
			return pooledHQError(fmt.Sprintf("%s's %s holds code, and seed #%d from an earlier run could not be closed", full, hqBase, c.Number), err)
		}
	}
	return nil
}

// seedWorded tells whether anybody wrote on the seed: the words shown, and
// those HQ keeps beside a head they were not written for. HQ's list of the
// Mate's changes carries neither.
func seedWorded(whole hq.Change) bool {
	return whole.Body != "" || whole.Revision != nil && whole.Revision.HeldBody != ""
}

// closeOrphanedSeed closes the seed's change number, on branch, which HQ
// will not land: its head read against main's whole history, so a seed Core
// landed whose answer was lost — main its head, or a change landed on top of
// it since — is left as it is. One somebody touched, whose head is no more
// the recorded one or whose branch holds a commit zcp did not write stays
// open (b.worked). HQ answering the change no longer open is the seed
// settled, not a failure.
func (b *pooledBirth) closeOrphanedSeed(ctx context.Context, repos partRepositories, scratch *hq.Scratch, repository string, number int, branch, recorded string, untouched bool) error {
	main, found, err := scratch.Fetch(ctx, hqBase)
	if err != nil {
		return fmt.Errorf("read main's history: %w", err)
	}
	head, headFound, err := scratch.Fetch(ctx, branch)
	if err != nil {
		return fmt.Errorf("read seed #%d's head: %w", number, err)
	}
	onMain, own := false, true
	if found && headFound {
		if onMain, err = scratch.IsAncestor(ctx, head, main); err != nil {
			return fmt.Errorf("read main's history: %w", err)
		}
		commits, err := scratch.CommitsSince(ctx, main, head)
		if err != nil {
			return fmt.Errorf("read seed #%d's commits: %w", number, err)
		}
		own = seedCommitsOnly(commits)
	}
	if !ops.SeedOrphaned(found, onMain) {
		return nil
	}
	worked := !untouched || head != recorded || !own
	if !worked {
		whole, err := repos.Once().OpenChangeOnBranch(ctx, repository, branch)
		if err != nil {
			return fmt.Errorf("read seed #%d: %w", number, err)
		}
		if whole == nil || whole.Number != number {
			return nil
		}
		worked = seedWorded(*whole)
	}
	if worked {
		if b.worked == nil {
			b.worked = map[int]bool{}
		}
		b.worked[number] = true
		b.progress.say(fmt.Sprintf("seed #%d stays open: its branch %s or its description holds work besides the parts' setups", number, branch))
		return nil
	}
	b.progress.say(fmt.Sprintf("closing seed #%d, which cannot become main", number))
	if _, err := repos.CloseChange(ctx, number); !ops.SeedCloseDone(err) {
		return fmt.Errorf("close seed #%d: %w", number, err)
	}
	return nil
}

// readMain is full's `main` as HQ holds it now: its head and what it is to
// the seed.
func (b *pooledBirth) readMain(ctx context.Context, scratch *hq.Scratch, full string) (string, ops.SeedMain, error) {
	var head string
	var found bool
	if err := b.d.askHQ(ctx, b.progress, full+"'s "+hqBase, func(ctx context.Context) (err error) {
		head, found, err = scratch.FetchTip(ctx, hqBase)
		return err
	}); err != nil {
		return "", 0, pooledHQError("Could not read "+full+"'s "+hqBase+" from HQ", err)
	}
	var paths []string
	if found {
		var err error
		if paths, err = scratch.Paths(ctx, head); err != nil {
			return "", 0, pooledHQError("Could not read "+full+"'s "+hqBase, err)
		}
	}
	return head, ops.SeedMainOf(found, paths), nil
}

// checkMainSetups refuses a `main` at head that holds code without the
// parts' pool setups, naming each gap; nil when it holds them all.
func checkMainSetups(ctx context.Context, scratch *hq.Scratch, appID, repository, head string, parts []pooledPlanPart) error {
	full := appID + "/" + repository
	var lacks []string
	for _, p := range parts {
		sp := newStandupPair(p.tierPair(repository, ""), appID)
		setup, err := readPoolSetup(ctx, scratch, head, sp, nil)
		if err != nil {
			return pooledHQError(fmt.Sprintf("Could not read %s at %s", full, shortCommit(head)), err)
		}
		lacks = append(lacks, setup.gaps.All()...)
	}
	if len(lacks) > 0 {
		return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("%s's %s at %s holds code without the parts' pool setups (refused): %s", full, hqBase, shortCommit(head), strings.Join(lacks, " ")),
			"Nothing was imported and nothing was written to HQ. Add what this names to main through a change, then send the same plan again.")
	}
	return nil
}

// foreignSeedChangeError is a change HQ handed back that the seed is not
// written onto; why says what it is.
type foreignSeedChangeError struct{ why string }

func (e *foreignSeedChangeError) Error() string { return "the change " + e.why }

// seedMessage is the message of every commit pushSeed writes.
const seedMessage = ops.SeedTitle + ": zerops.yaml and the dev-server declaration"

// seedCommitsOnly tells whether zcp wrote every one of a seed's commits.
func seedCommitsOnly(commits []hq.BranchCommit) bool {
	return !slices.ContainsFunc(commits, func(c hq.BranchCommit) bool { return strings.TrimSpace(c.Message) != seedMessage })
}

// pushSeed brings the seed change's branch to tree as ops.SeedOnto decides
// on the change HQ answered: a commit with no parent on a branch with no
// head, so the change is the first into an empty repository; a head that is
// the seed already (a plan sent again finds its own change) kept; a commit of
// tree on a head holding the seed's files, nobody's work on it; any other
// change refused, written
// nothing.
func pushSeed(ctx context.Context, scratch *hq.Scratch, opened hq.OpenedChange, main, tree string, files map[string]string) (string, error) {
	branch := opened.Change.Branch
	head, found, err := scratch.Fetch(ctx, branch)
	if err != nil {
		return "", err
	}
	worked := seedWorded(opened.Change)
	if found && !worked {
		commits, err := scratch.CommitsSince(ctx, main, head)
		if err != nil {
			return "", err
		}
		worked = !seedCommitsOnly(commits)
	}
	c := ops.SeedChange{Created: opened.Created, Title: opened.Change.Title, Worked: worked, HeadFound: found}
	if found {
		if c.HeadTree, err = scratch.Tree(ctx, head); err != nil {
			return "", err
		}
		if c.HeadPaths, err = scratch.Paths(ctx, head); err != nil {
			return "", err
		}
	}
	var parents []string
	switch ops.SeedOnto(c, tree, files) {
	case ops.SeedWriteRefused:
		if !c.Created && c.Title != ops.SeedTitle {
			return "", &foreignSeedChangeError{why: "is not the seed's"}
		}
		if c.Worked {
			return "", &foreignSeedChangeError{why: "somebody worked on"}
		}
		return "", &foreignSeedChangeError{why: "holds files besides the seed's"}
	case ops.SeedWriteNothing:
		return head, nil
	case ops.SeedWriteOnHead:
		parents = []string{head}
	case ops.SeedWriteRoot:
	}
	commit, err := scratch.Commit(ctx, hq.CommitSpec{Tree: tree, Parents: parents,
		Message: seedMessage,
		Name:    ops.DeployGitIdentity.Name, Email: ops.DeployGitIdentity.Email})
	if err != nil {
		return "", err
	}
	return commit, scratch.Push(ctx, commit, branch)
}

// importParts is step 3: one import of every part's pool, at the scale of the
// project's other part pools (siblingPoolScale), and stage. Services already
// there are left as they are. A stage that main's own code runs on at once has
// the calls its pool's setup declares from its birth (mainStageCalls).
func (b *pooledBirth) importParts(ctx context.Context, parts []pooledPlanPart, deps []workflow.Dependency) error {
	d := b.d
	live, err := d.liveServices(ctx)
	if err != nil {
		return platform.NewPlatformError(platform.ErrAPIError, fmt.Sprintf("Could not list this project's services: %v.", err), "Nothing was imported. Send the same plan again.")
	}
	var services []any
	var names []string
	var vertical *bundle.Scaling
	if slices.ContainsFunc(parts, func(p pooledPlanPart) bool { return live[p.pool] == nil }) {
		vertical = b.siblingPoolScale(ctx, live)
	}
	calls, err := b.mainStageCalls(ctx, parts, live)
	if err != nil {
		return platform.NewPlatformError(platform.ErrAPIError, fmt.Sprintf("Could not tell what the parts call on main: %v.", err), "Nothing was imported. Send the same plan again.")
	}
	b.foreign, b.made = map[string]bool{}, map[string]string{}
	for _, p := range parts {
		if svc := live[p.pool]; svc != nil {
			meta, err := workflow.ReadServiceMeta(d.batch.stateDir, p.pool)
			if err != nil {
				return platform.NewPlatformError(platform.ErrAPIError, fmt.Sprintf("Could not read zcp's record of %s: %v.", p.pool, err), "Nothing was imported. Send the same plan again.")
			}
			b.foreign[p.pool] = meta == nil || meta.DevPool == nil || meta.DevPool.ServiceID != svc.ID
		} else {
			stanza, err := bundle.PoolStanza{Hostname: p.pool, EnableSubdomainAccess: p.publicAccess != string(topology.PublicAccessNone), Vertical: vertical, ZcpHostname: d.batch.rtInfo.ServiceName}.Render()
			if err != nil {
				return platform.NewPlatformError(platform.ErrAPIError, fmt.Sprintf("Could not write %s's import: %v.", p.pool, err), "Nothing was imported.")
			}
			var doc struct {
				Services []any `yaml:"services"`
			}
			if err := yaml.Unmarshal([]byte(stanza), &doc); err != nil {
				return platform.NewPlatformError(platform.ErrAPIError, fmt.Sprintf("Could not read %s's import: %v.", p.pool, err), "Nothing was imported.")
			}
			services = append(services, doc.Services...)
			names = append(names, p.pool)
		}
		// A Draft's new part has its pool alone: its stage comes with the
		// Draft's merge (B-10).
		if live[p.stage] == nil && b.draft == nil {
			stage := map[string]any{"hostname": p.stage, "type": p.stageType}
			if vault := calls[p.stage]; len(vault) > 0 {
				stage["vault"] = vault
			}
			services = append(services, stage)
			names = append(names, p.stage)
		}
	}
	// The plan's new managed services come in the same import and are waited
	// for before the stand-up builds a stage, whose start reads their
	// variables; the agent never imports them by hand.
	var created []string
	for _, dep := range deps {
		if dep.Resolution != workflow.ResolutionCreate || live[dep.Hostname] != nil {
			continue
		}
		services = append(services, bundle.NewManagedImportEntry(dep.Hostname, dep.Type, dep.Mode))
		names = append(names, dep.Hostname)
		created = append(created, dep.Hostname)
	}
	if len(services) == 0 {
		return nil
	}
	content, err := yaml.Marshal(map[string]any{"services": services})
	if err != nil {
		return platform.NewPlatformError(platform.ErrAPIError, fmt.Sprintf("Could not write the parts' import: %v.", err), "Nothing was imported.")
	}
	b.progress.say("importing " + strings.Join(names, ", "))
	begun := time.Now()
	result, err := ops.Import(ctx, d.batch.client, d.batch.projectID, string(content), "", bearerService(d.batch.rtInfo))
	b.timings.ImportMs = time.Since(begun).Milliseconds()
	if err != nil {
		return fmt.Errorf("import %s: %w", strings.Join(names, ", "), err)
	}
	for _, p := range result.Processes {
		if slices.ContainsFunc(parts, func(part pooledPlanPart) bool { return part.pool == p.Service }) {
			b.made[p.Service] = p.ServiceID
		}
	}
	if b.imported != nil {
		b.imported(result.Processes)
	}
	var waitFor []string
	for _, p := range result.Processes {
		if slices.Contains(created, p.Service) {
			waitFor = append(waitFor, p.ProcessID)
		}
	}
	if len(waitFor) > 0 {
		b.progress.say("waiting for " + strings.Join(created, ", "))
		begun := time.Now()
		waited, err := ops.WaitProcesses(ctx, d.batch.client, waitFor, b.progress.callback())
		b.timings.DependenciesMs = time.Since(begun).Milliseconds()
		for i := 0; err == nil && i < len(waited.Processes); i++ {
			if endErr := ops.ProcessEndError(waited.Processes[i].Status, waited.Processes[i].FailReason); endErr != nil {
				err = fmt.Errorf("process %s: %w", waited.Processes[i].ProcessID, endErr)
			}
		}
		if err == nil && waited.TimedOut {
			running := &ops.StillRunningError{ProcessIDs: waited.Pending, Cause: errors.New(waited.Message)}
			return causedError(running, platform.ErrAPITimeout,
				fmt.Sprintf("Zerops is still creating the plan's %s: %v", strings.Join(created, ", "), running),
				"Nothing failed. Send the same plan again once they end; it continues from here.")
		}
		if err != nil {
			return platform.NewPlatformError(platform.ErrAPIError,
				fmt.Sprintf("The plan's %s did not finish creating: %v.", strings.Join(created, ", "), err),
				"Send the same plan again; it continues from here.")
		}
	}
	return nil
}

// siblingPoolScale is the vertical scale a new part's pool is born with: that
// of the project's part pool (a container pool, never a Box) with the most
// memory, then CPU, read by id — the scale the application's parts are found
// to need, where the template's floor is too little for a real dev server and
// its checks. Nil when the project has no other pool, or none whose scale can
// be read: the pool takes the template's floor. A pool whose scale cannot be
// read is named in the call's progress and passed over.
func (b *pooledBirth) siblingPoolScale(ctx context.Context, live map[string]*platform.ServiceStack) *bundle.Scaling {
	hostnames := slices.Sorted(maps.Keys(live))
	var chosen *bundle.Scaling
	for _, hostname := range hostnames {
		svc := live[hostname]
		typ := svc.ServiceStackTypeInfo.ServiceStackTypeVersionName
		if !topology.IsPoolType(typ) || topology.IsPoolVMType(typ) {
			continue
		}
		scale, err := ops.FetchServiceScaling(ctx, b.d.batch.client, svc.ID)
		switch {
		case err != nil:
			b.progress.say(fmt.Sprintf("could not read %s's scale (%v); the new pool does not take it", hostname, err))
			continue
		case scale == nil:
			continue
		}
		if chosen == nil || scale.MinRAM > chosen.MinRAM || scale.MinRAM == chosen.MinRAM && scale.MinCPU > chosen.MinCPU {
			chosen = scale
		}
	}
	return chosen
}
