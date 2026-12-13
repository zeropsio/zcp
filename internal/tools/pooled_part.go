package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/schema"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// A part planned in a Mate is born pooled by its plan (docs/spec-mate.md
// §2.8b B-9): the plan's discover call ensures the repository all its parts
// share in HQ, seeds its `main` from the one pool template when it is HQ's
// empty first commit (B-10), or opens the Mate's setup change on a `main`
// holding code without the parts' setups, imports each part's dev
// pool and stage the project lacks, and then runs the stand-up's own pooled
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
	EnsureRepo(ctx context.Context, name string) (hq.Repo, error)
	OpenScratch(ctx context.Context, appID, repo string) (*hq.Scratch, error)
	OpenChange(ctx context.Context, repo, title, branch string) (hq.OpenedChange, error)
	OpenChangeOnBranch(ctx context.Context, repo, branch string) (*hq.Change, error)
	SeedChange(ctx context.Context, number int) (hq.Change, error)
	CloseChange(ctx context.Context, number int) (hq.Change, error)
	ReadMate(parts ...hq.MatePart) hq.MateRead
}

// pooledBirth is one call's way to create a Mate's plan's parts: the server's
// one stand-up and the call's progress, on the stand-up's status section.
type pooledBirth struct {
	d        standupDeps
	progress *standupProgress
	// timings is how long each phase of this call's birth took, filled as
	// the phases run and answered with the parts.
	timings pooledPlanTimings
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
func (s *Standup) birth(ctx context.Context, req *mcp.CallToolRequest) *pooledBirth {
	if s == nil {
		return nil
	}
	progress := newStandupProgress(buildProgressCallback(ctx, req))
	progress.status = s.deps.status
	return &pooledBirth{d: s.deps, progress: progress}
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
func handleMatePooledPlan(ctx context.Context, engine *workflow.Engine, client platform.Client, schemas *schema.Schemas, schemaCache *schema.Cache, input WorkflowInput, projectID string, sshDeployer ops.SSHDeployer, rt runtime.Info, birth *pooledBirth) *mcp.CallToolResult {
	if pe := matePooledPlanError(input.Plan, rt.MateEnabled); pe != nil {
		return convertError(pe, WithRecoveryStatus())
	}
	if _, err := workflow.ValidateBootstrapTargets(input.Plan, schemas, nil); err != nil {
		pe := platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("Plan validation failed: %v", err),
			"Provide valid plan: [{runtime: {devHostname: \"<part>pool\", stageHostname: \"<part>stage\", type, bootstrapMode: \"standard\"}, dependencies: [{hostname, type, resolution}]}]. Hostnames: lowercase a-z0-9, max 25 chars.")
		pe.Subcode = bootstrapPlanSubcode(err)
		return convertError(pe, WithRecoveryStatus())
	}
	parts := pooledPartsFromPlan(input.Plan)
	repository := strings.TrimSpace(input.Repository)
	if repository == "" && len(parts) == 1 {
		repository = parts[0].part
	}
	if repository == "" {
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			"Plan validation failed: the plan has several parts and names no repository: every part of a plan shares one HQ repository.",
			"Re-submit the same plan with repository=\"<name>\", the HQ repository its parts share; parts of different repositories are planned in separate bootstraps."), WithRecoveryStatus())
	}
	targets := pooledPlanTargets(input.Plan)
	state, err := engine.GetState()
	if err != nil || state.Bootstrap == nil || !state.Bootstrap.Active {
		return convertError(platform.NewPlatformError(
			platform.ErrBootstrapNotActive,
			"The plan is completed at the bootstrap's discover step, and this session has no bootstrap in progress.",
			"Start bootstrap with action=\"start\" workflow=\"bootstrap\" route=\"classic\", then send the plan at step=\"discover\"."), WithRecoveryStatus())
	}
	if state.Bootstrap.CurrentStepName() != workflow.StepDiscover {
		// A completed discover whose answer was lost: the same plan again is
		// answered where the bootstrap is, and nothing runs twice.
		if samePooledPlan(state.Bootstrap.Plan, targets, repository) {
			result, _, _ := handleBootstrapStatus(ctx, engine, client, projectID, rt, schemaCache)
			return result
		}
		return convertError(platform.NewPlatformError(
			platform.ErrInvalidParameter,
			fmt.Sprintf("Discover of this bootstrap is complete with its recorded plan, %s; a plan is taken only at discover.", recordedPlanWords(state.Bootstrap.Plan)),
			"To go on with the recorded plan, call zerops_workflow action=\"status\". To plan again, reset this bootstrap with zerops_workflow action=\"reset\" and start a new one."), WithRecoveryStatus())
	}
	if err := engine.BootstrapCheckPlan(targets, schemas); err != nil {
		return convertError(pooledPlanRefusal(err, "Nothing was touched."), WithRecoveryStatus())
	}
	if pe := explicitPlanPreflight(ctx, client, projectID, input.Plan, sshDeployer, rt); pe != nil {
		return convertError(pe, WithRecoveryStatus())
	}
	if birth == nil {
		return convertError(platform.NewPlatformError(
			platform.ErrPrerequisiteMissing,
			"This zcp has no stand-up to create the plan's parts with: it runs without an SSH deployer.",
			"Nothing was touched. Run the bootstrap from the Mate's zcp."), WithRecoveryStatus())
	}
	defer birth.progress.quiesce(ctx)

	begun := time.Now()
	stood, err := birth.ensurePooledParts(ctx, parts, pooledPlanToCreate(input.Plan), repository, schemas)
	if err != nil {
		return convertError(err, WithRecoveryStatus())
	}
	if headline := mate.StandupHeadline(stood.StandUp); headline != mate.HeadlineDone && headline != mate.HeadlineReady {
		return convertError(pooledPlanFailed(stood), WithRecoveryStatus())
	}

	resp, err := engine.BootstrapCompletePooledPlan(targets, repository, schemas)
	if err != nil {
		// What changed while the parts were born: the check above passed.
		return convertError(pooledPlanRefusal(err, "The parts stand, and nothing of the bootstrap was completed."), WithRecoveryStatus())
	}
	if needsStacks(resp) {
		populateStacks(ctx, resp, schemaCache)
	}
	rows := pooledPlanRows(stood)
	resp.Message = strings.TrimSpace(pooledPlanStoodLine(mate.StandupHeadline(stood.StandUp), rows, parts, stood.SetupChanges) + " " + resp.Message)
	return jsonResult(pooledPlanResponse{
		bootstrapResponse: bootstrapResponse{BootstrapResponse: resp, Envelope: freshEnvelope(ctx, engine.StateDir(), client, projectID, rt)},
		Parts:             rows,
		Timings:           birth.answeredTimings(ctx, stood, begun),
	})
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
			fmt.Sprintf("%s To continue that bootstrap, %s; then zerops_workflow action=\"status\", or the plan it recorded sent again, answers where it stopped. To abandon it, %s.", touched, resumeBootstrapWords(held.SessionID), abandonBootstrapWords))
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
// stand: the verdict and each row, what a stage that is not built means, and
// the lease that works in a part — on the setup change's branch first where
// the parts were built from it.
func pooledPlanStoodLine(headline mate.StandupHeadline, rows []pooledPlanRow, parts []pooledPlanPart, setups []standupSetupChange) string {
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
	pools := make([]string, 0, len(parts))
	for _, p := range parts {
		pools = append(pools, fmt.Sprintf("%q", p.pool))
	}
	var line strings.Builder
	fmt.Fprintf(&line, "The plan's parts stand, verdict %s: %s.", headline, strings.Join(said, ", "))
	if headline == mate.HeadlineReady {
		line.WriteString(" A stage that is not built has its row's cause; the person tries the draft in Mate.")
	}
	for _, c := range setups {
		line.WriteString(" " + setupChangeNext(c))
	}
	branch := "<your branch>"
	if len(setups) > 0 {
		branch = setups[0].Branch
	}
	fmt.Fprintf(&line, " Work in a part through a lease of its pool, a branch per lease: zerops_lease action=\"acquire\" pools=[%s] branch=%q.", strings.Join(pools, ", "), branch)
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
// (4, 5) under the project's one stand-up. A run already holding it answers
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
			runningStandupLine(d.statusPath), "Nothing was started. Send the same plan again once that run has ended.")
	}
	defer release()

	hqc, err := hq.Open(d.batch.httpClient, d.identity())
	if err != nil {
		return standupResponse{}, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("HQ cannot be asked for this Mate: %v. The plan needs HQ for its parts' repository.", err),
			"Nothing was touched. Send the same plan again once the Mate's HQ identity is in zcp's environment.")
	}
	phase := time.Now()
	appID, err := b.ensurePartRepository(ctx, hqc, repository)
	if err != nil {
		return standupResponse{}, err
	}
	b.timings.RepositoryMs, phase = time.Since(phase).Milliseconds(), time.Now()
	if err := b.seedOrCheckMain(ctx, hqc, appID, repository, parts, schemas); err != nil {
		return standupResponse{}, err
	}
	b.timings.SeedMs = time.Since(phase).Milliseconds()
	if err := b.importParts(ctx, parts, deps); err != nil {
		return standupResponse{}, err
	}
	repositoryURL, err := hqc.RepoURL(appID, repository)
	if err != nil {
		return standupResponse{}, platform.NewPlatformError(platform.ErrAPIError,
			fmt.Sprintf("Could not name %s/%s in HQ: %v.", appID, repository, err), "Send the same plan again; it continues from here.")
	}
	src := standupSource{appID: appID}
	for _, p := range parts {
		src.tier.Pairs = append(src.tier.Pairs, p.tierPair(repository, topology.CanonicalRepoURL(repositoryURL)))
	}
	var stood standupResponse
	phase = time.Now()
	d.runHeld(ctx, b.progress, func(ctx context.Context, d standupDeps) (*mcp.CallToolResult, string) {
		stood = d.standFrom(ctx, hqc, src, b.progress)
		return &mcp.CallToolResult{}, stood.StandUp
	})
	b.timings.StandUpMs = time.Since(phase).Milliseconds()
	return stood, nil
}

// pooledHQError is an HQ call of the birth that failed, before the import:
// its class and HQ's words, and the project untouched.
func pooledHQError(what string, err error) error {
	class := classOr(err)
	way := "Nothing was imported. Send the same plan again; it continues from here."
	if class == platform.ClassUnreachable {
		way = "Nothing was imported: HQ did not answer. Send the same plan again once it answers."
	}
	var refused *hq.RefusedError
	if errors.As(err, &refused) {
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
		repo, err = repos.EnsureRepo(ctx, repository)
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
// gets the Mate's setup change that adds them, which the parts are born
// from; a repository with no `main` is refused before any change is opened,
// for HQ lands a first change only onto its own empty first commit.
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
		if err := b.closeSeedsLeftOpen(ctx, repos, scratch, full, repository); err != nil {
			return err
		}
		held, err := readSetupFiles(ctx, scratch, head)
		if err != nil {
			return pooledHQError(fmt.Sprintf("Could not read %s at %s", full, shortCommit(head)), err)
		}
		if lacks := ops.CheckPoolSetups(held.zeropsYaml, held.declaration, b.poolParts(parts)); len(lacks) > 0 {
			return b.ensureSetupChange(ctx, repos, scratch, full, repository, head, parts, held, schemas)
		}
		return b.closeSetupLeftOpen(ctx, repos, scratch, full, repository)
	case ops.SeedMainUnborn:
		return unbornMainRefusal(repos, full, repository)
	case ops.SeedMainEmpty:
	}

	poolParts := b.poolParts(parts)
	if schemas == nil || schemas.ZeropsYml == nil || len(schemas.ZeropsYml.BuildBases) == 0 || len(schemas.ZeropsYml.RunBases) == 0 {
		schemas = schema.Embedded()
	}
	files, err := ops.SeedFiles(poolParts, schemas)
	if err != nil {
		var baseErr *ops.SeedBaseError
		if errors.As(err, &baseErr) {
			return platform.NewPlatformError(platform.ErrInvalidParameter, baseErr.Error(),
				fmt.Sprintf("Nothing was opened, written or imported. Choose a type whose bases Zerops lists, or have a person write main with the two setups %q and %q, then send the same plan again.", baseErr.Part+"pool", baseErr.Part))
		}
		return platform.NewPlatformError(platform.ErrAPIError, fmt.Sprintf("Could not write the seed: %v.", err), "Nothing was imported.")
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
		opened, err = repos.OpenChange(ctx, repository, ops.SeedTitle, "")
		return err
	}); err != nil {
		return pooledHQError("HQ did not open the seed in "+full, err)
	}
	change := opened.Change
	err = pushSeed(ctx, scratch, opened, tree, files)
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
		return nil
	}
	// A refused ask is not a failure by itself: whoever wrote main meanwhile
	// may have written the setups. main as it is now decides.
	refusal := pooledHQError(fmt.Sprintf("HQ did not take seed #%d of %s", change.Number, full), seedErr)
	head, state, err = b.readMain(ctx, scratch, full)
	if err != nil || state != ops.SeedMainWritten {
		return refusal
	}
	if err := b.closeOrphanedSeed(ctx, repos, scratch, change.Number, change.Branch); err != nil {
		return pooledHQError(fmt.Sprintf("%s's %s was written meanwhile, and seed #%d could not be closed", full, hqBase, change.Number), err)
	}
	return checkMainSetups(ctx, scratch, appID, repository, head, parts)
}

// ensureSetupChange gives a main at head holding code without the parts'
// setups (held, what it holds of them) the Mate's setup change that adds
// them (B-10): on ops.SetupBranch, opened unless it is open, one commit on
// main's head written unless its head holds the setups already. The parts
// are then born from that head (B-1), and the change is accepted and merged
// in Mate like any other. Setups a person wrote that a pool cannot run are
// refused before anything is opened: only a person rewrites them.
func (b *pooledBirth) ensureSetupChange(ctx context.Context, repos partRepositories, scratch *hq.Scratch, full, repository, head string, parts []pooledPlanPart, held setupFiles, schemas *schema.Schemas) error {
	var open *hq.Change
	if err := b.d.askHQ(ctx, b.progress, "the setup change", func(ctx context.Context) (err error) {
		open, err = repos.OpenChangeOnBranch(ctx, repository, ops.SetupBranch)
		return err
	}); err != nil {
		return pooledHQError("Could not read the setup change of "+full, err)
	}
	if open != nil && open.Title != ops.SetupTitle {
		return foreignSetupChange(full, open)
	}
	branchHead, branchFound, err := scratch.FetchTip(ctx, ops.SetupBranch)
	if err != nil {
		return pooledHQError("Could not read the setup change of "+full, err)
	}
	if open != nil && branchFound {
		onBranch, err := readSetupFiles(ctx, scratch, branchHead)
		if err != nil {
			return pooledHQError(fmt.Sprintf("Could not read setup change #%d of %s", open.Number, full), err)
		}
		if lacks := ops.CheckPoolSetups(onBranch.zeropsYaml, onBranch.declaration, b.poolParts(parts)); len(lacks) > 0 {
			return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
				fmt.Sprintf("Setup change #%d of %s, on branch %s, lacks what a dev pool needs (refused): %s", open.Number, full, ops.SetupBranch, strings.Join(lacks, " ")),
				fmt.Sprintf("Nothing was imported. Have the person close #%d in Mate, then send the same plan again: a new setup change is opened.", open.Number))
		}
		return nil
	}

	if schemas == nil || schemas.ZeropsYml == nil || len(schemas.ZeropsYml.BuildBases) == 0 || len(schemas.ZeropsYml.RunBases) == 0 {
		schemas = schema.Embedded()
	}
	files, err := ops.SetupFiles(b.poolParts(parts), schemas, held.name, held.zeropsYaml, held.declaration)
	var refused *ops.SetupRefusedError
	var baseErr *ops.SeedBaseError
	switch {
	case errors.As(err, &refused):
		return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("%s's %s at %s holds setups a dev pool cannot run, and zcp never rewrites what a person wrote (refused): %s", full, hqBase, shortCommit(head), refused.Error()),
			"Nothing was opened, written or imported. Tell the person what this names; once a change of theirs fixes it on main, send the same plan again.")
	case errors.As(err, &baseErr):
		return platform.NewPlatformError(platform.ErrInvalidParameter, baseErr.Error(),
			"Nothing was opened, written or imported. Choose a type whose bases Zerops lists, then send the plan again.")
	case err != nil:
		return platform.NewPlatformError(platform.ErrAPIError, fmt.Sprintf("Could not write the setup change of %s: %v.", full, err), "Nothing was imported.")
	}
	tree, err := scratch.TreeWith(ctx, head, files)
	if err != nil {
		return pooledHQError("Could not write the setup change's tree", err)
	}
	commit, err := scratch.Commit(ctx, hq.CommitSpec{Tree: tree, Parents: ops.SetupParents(head, branchHead),
		Message: setupCommitMessage(files),
		Name:    ops.DeployGitIdentity.Name, Email: ops.DeployGitIdentity.Email})
	if err != nil {
		return pooledHQError("Could not write the setup change's commit", err)
	}
	if open == nil {
		b.progress.say("opening the setup change of " + full)
		var opened hq.OpenedChange
		if err := b.d.askHQ(ctx, b.progress, "the setup change", func(ctx context.Context) (err error) {
			opened, err = repos.OpenChange(ctx, repository, ops.SetupTitle, ops.SetupBranch)
			return err
		}); err != nil {
			return pooledHQError("HQ did not open the setup change of "+full, err)
		}
		if !opened.Created && opened.Change.Title != ops.SetupTitle {
			return foreignSetupChange(full, &opened.Change)
		}
	}
	b.progress.say("writing the setup change of " + full)
	if err := scratch.Push(ctx, commit, ops.SetupBranch); err != nil {
		return pooledHQError("Could not push the setup change of "+full, err)
	}
	return nil
}

// setupCommitMessage is the setup commit's message: its title, then what
// each file gains, for the person who reviews it in Mate or on GitHub.
func setupCommitMessage(files map[string]string) string {
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	lines := []string{ops.SetupTitle, ""}
	for _, path := range paths {
		if path == devsup.DeclarationPath {
			lines = append(lines, "- "+path+": the dev pool's preview ports (previewPortBase) and its dev servers.")
		} else {
			lines = append(lines, "- "+path+": the dev pool's setup, which each branch's container runs, beside the stage's.")
		}
	}
	return strings.Join(append(lines, "", "Each branch Mate works on runs in a container of the dev pool; nothing else changes."), "\n") + "\n"
}

// foreignSetupChange refuses a change on the setup branch that is not the
// setup change: nothing is written onto another change's work.
func foreignSetupChange(full string, c *hq.Change) error {
	return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		fmt.Sprintf("%s's branch %s holds this Mate's change #%d (%q), not its setup change, so the setups are not written there.", full, ops.SetupBranch, c.Number, c.Title),
		fmt.Sprintf("Nothing was written to #%d and nothing was imported. Have the person settle #%d, then send the same plan again.", c.Number, c.Number))
}

// closeSetupLeftOpen closes, on a main holding the parts' setups, the
// Mate's open setup change that main does not hold: another change wrote
// the setups meanwhile. A setup change main holds is merged, never open.
func (b *pooledBirth) closeSetupLeftOpen(ctx context.Context, repos partRepositories, scratch *hq.Scratch, full, repository string) error {
	open, err := repos.OpenChangeOnBranch(ctx, repository, ops.SetupBranch)
	if err != nil {
		return pooledHQError("Could not read the setup change of "+full, err)
	}
	if open == nil || open.Title != ops.SetupTitle {
		return nil
	}
	if err := b.closeOrphanedSeed(ctx, repos, scratch, open.Number, open.Branch); err != nil {
		return pooledHQError(fmt.Sprintf("%s's %s holds the setups, and setup change #%d could not be closed", full, hqBase, open.Number), err)
	}
	return nil
}

// awaitOriginAnswer holds the seed and the setup change back while this
// Mate's ask of where repository's code is kept is open
// (workflow.ReadHQOriginAsk): Mate's own first commit landed before the code
// comes in leaves `main` a history the origin's never shares, which no
// mirror can follow and only a realignment brings back in step. The ask ends
// once HQ's state, read now, names the repository's origin — the person kept
// the code on GitHub or in Mate — and the record is cleared then; a state
// that does not read leaves it open.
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
	if originOf(rows, repository) != "" {
		if err := workflow.EndHQOriginAsk(stateDir, repository); err != nil {
			return platform.NewPlatformError(platform.ErrAPIError, err.Error(), "Nothing was opened, written or imported. Send the same plan again.")
		}
		return nil
	}
	return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		fmt.Sprintf("The person has not answered where %s's code is kept (asked about %s), so nothing lands in it (refused): Mate's own first commit landed before that code comes in would leave %s a history the code's own never shares", full, ask.URL, hqBase),
		fmt.Sprintf("Nothing was opened, written or imported. Wait for their answer, or remind them of the card in one sentence and end your turn; never land around it. Once they answered, send the same plan again. An answer of kept in Mate (declined), or code that no longer comes in, ends the ask only when you withdraw it (%s); then send the plan again.",
			fmt.Sprintf("`zerops_origin action=\"withdraw\" url=%q repo=%q`", ask.URL, repository)))
}

// unbornMainRefusal refuses a repository with no main: still being brought
// in from the origin connected to it, as the Mate's state names one, or
// made empty by a person.
func unbornMainRefusal(repos partRepositories, full, repository string) error {
	read := repos.ReadMate(hq.MatePartRepos)
	rows, err := read.Repos()
	if err != nil {
		return pooledHQError(fmt.Sprintf("%s has no %s and its origin is unknown. Nothing was opened, written or imported", full, hqBase), err)
	}
	if origin := originOf(rows, repository); origin != "" {
		return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("%s has no %s yet (refused): HQ brings it in from %s, the origin connected to it, which takes a moment after the person connects it — or that repository holds no commit yet", full, hqBase, origin),
			"Nothing was opened, written or imported. Send the same plan again once HQ holds main; if the repository at the origin is empty, a person pushes its first commit there.")
	}
	return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		fmt.Sprintf("%s has no %s (refused): a person made it empty, and HQ lands a Mate's first change only onto the empty first commit of a repository HQ made, so zcp cannot seed it", full, hqBase),
		"Nothing was opened, written or imported. A person writes main's first commit, holding the parts' pool setups, or the plan names a repository the Mate makes (repository=\"<new name>\"); then send the plan again.")
}

// originOf is the origin connected to repo among repos, the application's
// repositories as the Mate's state names them; "" for none.
func originOf(repos []hq.MateRepo, repo string) string {
	for _, r := range repos {
		if r.Name == repo && r.Origin != nil {
			return r.Origin.URL
		}
	}
	return ""
}

// poolPartsOf is the plan's parts as the pool template reads them.
// poolParts is the plan's parts as the pool template reads them, each image
// installing the supervisor of this zcp's own release (ops.DevsupReleaseURL),
// so the fallback a failed delivery leaves is a version zcp names.
func (b *pooledBirth) poolParts(parts []pooledPlanPart) []ops.PoolPart {
	out := poolPartsOf(parts)
	for i := range out {
		out[i].DevsupURL = ops.DevsupReleaseURL(b.d.batch.rtInfo.ZCPVersion)
	}
	return out
}

func poolPartsOf(parts []pooledPlanPart) []ops.PoolPart {
	out := make([]ops.PoolPart, 0, len(parts))
	for _, p := range parts {
		out = append(out, p.poolPart())
	}
	return out
}

// closeSeedsLeftOpen closes, on a `main` holding code, each seed change of
// the Mate an earlier run left open in repository (its ask refused or
// stopped while main was empty) that main does not hold: the Mate's changes
// as HQ lists them in its state are the one source of which are open.
func (b *pooledBirth) closeSeedsLeftOpen(ctx context.Context, repos partRepositories, scratch *hq.Scratch, full, repository string) error {
	read := repos.ReadMate(hq.MatePartChanges)
	changes, err := read.Changes(repository)
	if err != nil {
		return pooledHQError("Could not read this Mate's changes in "+full, err)
	}
	for _, c := range changes {
		if c.Title == nil || !ops.SeedLeftOpen(*c.Title, c.State) {
			continue
		}
		if err := b.closeOrphanedSeed(ctx, repos, scratch, c.Number, c.Branch); err != nil {
			return pooledHQError(fmt.Sprintf("%s's %s holds code, and seed #%d from an earlier run could not be closed", full, hqBase, c.Number), err)
		}
	}
	return nil
}

// closeOrphanedSeed closes the seed's change number, on branch, once main
// was written by another than the seed's landing: its head read against
// main's whole history, so a seed Core landed whose answer was lost — main
// its head, or a change landed on top of it since — is left as it is. HQ
// answering the change no longer open is the seed settled, not a failure.
func (b *pooledBirth) closeOrphanedSeed(ctx context.Context, repos partRepositories, scratch *hq.Scratch, number int, branch string) error {
	main, found, err := scratch.Fetch(ctx, hqBase)
	if err != nil {
		return fmt.Errorf("read main's history: %w", err)
	}
	head, headFound, err := scratch.Fetch(ctx, branch)
	if err != nil {
		return fmt.Errorf("read seed #%d's head: %w", number, err)
	}
	onMain := false
	if found && headFound {
		if onMain, err = scratch.IsAncestor(ctx, head, main); err != nil {
			return fmt.Errorf("read main's history: %w", err)
		}
	}
	if !ops.SeedOrphaned(found, onMain) {
		return nil
	}
	b.progress.say(fmt.Sprintf("closing seed #%d because main was written by another", number))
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
		lack, err := poolSetupLacks(ctx, scratch, head, sp, nil)
		if err != nil {
			return pooledHQError(fmt.Sprintf("Could not read %s at %s", full, shortCommit(head)), err)
		}
		lacks = append(lacks, lack...)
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

// pushSeed brings the seed change's branch to tree as ops.SeedOnto decides
// on the change HQ answered: a commit with no parent on a branch with no
// head, so the change is the first into an empty repository; a head that is
// the seed already (a plan sent again finds its own change) kept; a commit of
// tree on a head holding the seed's files; any other change refused, written
// nothing.
func pushSeed(ctx context.Context, scratch *hq.Scratch, opened hq.OpenedChange, tree string, files map[string]string) error {
	branch := opened.Change.Branch
	head, found, err := scratch.Fetch(ctx, branch)
	if err != nil {
		return err
	}
	c := ops.SeedChange{Created: opened.Created, Title: opened.Change.Title, HeadFound: found}
	if found {
		if c.HeadTree, err = scratch.Tree(ctx, head); err != nil {
			return err
		}
		if c.HeadPaths, err = scratch.Paths(ctx, head); err != nil {
			return err
		}
	}
	var parents []string
	switch ops.SeedOnto(c, tree, files) {
	case ops.SeedWriteRefused:
		if !c.Created && c.Title != ops.SeedTitle {
			return &foreignSeedChangeError{why: "is not the seed's"}
		}
		return &foreignSeedChangeError{why: "holds files besides the seed's"}
	case ops.SeedWriteNothing:
		return nil
	case ops.SeedWriteOnHead:
		parents = []string{head}
	case ops.SeedWriteRoot:
	}
	commit, err := scratch.Commit(ctx, hq.CommitSpec{Tree: tree, Parents: parents,
		Message: ops.SeedTitle + ": zerops.yaml and the dev-server declaration",
		Name:    ops.DeployGitIdentity.Name, Email: ops.DeployGitIdentity.Email})
	if err != nil {
		return err
	}
	return scratch.Push(ctx, commit, branch)
}

// importParts is step 3: one import, through ops.Import as zerops_import
// makes it, of every part's pool (the one PoolStanza, at the scale of the
// project's other part pools: siblingPoolScale) and stage (the part's
// type, with its memory minimum supplied by ops.Import). Its first build is
// the commit deploy.
// Services already there are left as they are.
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
	for _, p := range parts {
		if live[p.pool] == nil {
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
		if live[p.stage] == nil {
			services = append(services, map[string]any{"hostname": p.stage, "type": p.stageType})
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
	result, err := ops.Import(ctx, d.batch.client, d.batch.projectID, string(content), "", false, bearerService(d.batch.rtInfo))
	b.timings.ImportMs = time.Since(begun).Milliseconds()
	if err != nil {
		return fmt.Errorf("import %s: %w", strings.Join(names, ", "), err)
	}
	if len(result.ServiceErrors) > 0 {
		said := make([]string, 0, len(result.ServiceErrors))
		for _, e := range result.ServiceErrors {
			message := e.Message
			if words := platform.APIMetaWords(e.Meta); words != "" {
				message += " (" + words + ")"
			}
			said = append(said, fmt.Sprintf("%s: %s (%s)", e.Service, message, e.Code))
		}
		return platform.NewPlatformError(platform.ErrInvalidImportYml,
			fmt.Sprintf("The platform did not create every service of the import of %s: %s.", strings.Join(names, ", "), strings.Join(said, "; ")),
			"The repository and its main stay. Fix what the platform names, then send the same plan again; it continues from here.")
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
		if err == nil && waited.TimedOut {
			err = errors.New(waited.Message)
		}
		for i := 0; err == nil && i < len(waited.Processes); i++ {
			if endErr := ops.ProcessEndError(waited.Processes[i].Status, waited.Processes[i].FailReason); endErr != nil {
				err = fmt.Errorf("process %s: %w", waited.Processes[i].ProcessID, endErr)
			}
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
