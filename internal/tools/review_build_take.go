package tools

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/inventory"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

type previewBinding struct {
	stage   hq.PreviewStage
	id      string
	pool    string
	dynamic bool
	public  bool
}

func preparePreviewBuild(ctx context.Context, d devGitDeps, hqc hq.Client, work previewWork) ([]previewBinding, error) {
	metas, err := workflow.ListServiceMetas(d.stateDir)
	if err != nil {
		return nil, fmt.Errorf("read the stage records: %w", err)
	}
	return preparePreviewBindings(ctx, d, hqc, work, metas)
}

func preparePreviewBindings(ctx context.Context, d devGitDeps, hqc hq.Client, work previewWork, metas []*workflow.ServiceMeta) ([]previewBinding, error) {
	stages := reviewStages(metas, work.app, work.build.Repo)
	parts := work.build.Parts
	if work.build.State == hq.PreviewBuildBuilding {
		stages = make([]topology.StageRef, 0, len(parts))
		for _, part := range parts {
			stages = append(stages, topology.StageRef{Hostname: part.Part, SetupName: part.Setup})
		}
	}
	if err := reviewResolveSetups(ctx, hqc, work, metas, stages); err != nil {
		return nil, fmt.Errorf("confirm the complete Preview stage set: %w", err)
	}
	bindings, err := previewBindings(ctx, d, stages, metas, work.app, work.build.Repo)
	if err != nil {
		return nil, fmt.Errorf("read the stage bindings: %w", err)
	}
	if work.build.State == hq.PreviewBuildBuilding {
		// Echo the taken identities even if the stage routes have moved.
		for i, part := range parts {
			bindings[i].stage = part.PreviewStage
		}
	}
	slices.SortFunc(bindings, func(a, b previewBinding) int { return strings.Compare(a.id, b.id) })
	return bindings, nil
}

func previewBindings(ctx context.Context, d devGitDeps, stages []topology.StageRef, metas []*workflow.ServiceMeta, app, repo string) ([]previewBinding, error) {
	bindings := make([]previewBinding, 0, len(stages))
	if len(stages) == 0 {
		return bindings, nil
	}
	services, err := ops.ListProjectServicesDirect(ctx, d.client, d.rt.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("read services: %w", err)
	}
	targets := make([]*platform.ServiceStack, 0, len(stages))
	for _, stage := range stages {
		svc, err := ops.FindService(services, stage.Hostname)
		if err != nil {
			return nil, fmt.Errorf("find stage %s: %w", stage.Hostname, err)
		}
		targets = append(targets, svc)
	}
	observed, err := ops.ObservePublicAccessAll(ctx, d.client, d.rt.ProjectID, targets)
	if err != nil {
		return nil, fmt.Errorf("read public stage access: %w", err)
	}
	for i, stage := range stages {
		svc := targets[i]
		access := observed[svc.Name]
		host := stage.Hostname
		if parsed, err := url.Parse(access.Address()); err == nil && parsed.Hostname() != "" {
			host = parsed.Hostname()
		}
		bindings = append(bindings, previewBinding{
			stage: hq.PreviewStage{Part: stage.Hostname, Setup: stage.SetupName, Stage: host},
			id:    svc.ID,
			pool:  reviewPoolForStage(metas, app, repo, stage.Hostname),
			dynamic: topology.RuntimeClassFor(
				svc.ServiceStackTypeInfo.ServiceStackTypeVersionName,
			) == topology.RuntimeDynamic,
			public: access.Observed.Subdomain == topology.SubdomainOn || len(access.Domains) > 0,
		})
	}
	return bindings, nil
}

type previewVaultRevision struct {
	scope, id string
	at        time.Time
}

func previewSnapshot(services []hq.PreviewBuildService, vault []previewVaultRevision) *hq.PreviewBuildSnapshot {
	slices.SortFunc(services, func(a, b hq.PreviewBuildService) int { return strings.Compare(a.Name, b.Name) })
	slices.SortFunc(vault, func(a, b previewVaultRevision) int {
		if a.scope != b.scope {
			return strings.Compare(a.scope, b.scope)
		}
		return strings.Compare(a.id, b.id)
	})
	digest := sha256.New()
	for _, row := range vault {
		_, _ = fmt.Fprintf(digest, "%q %q %s\n", row.scope, row.id, row.at.UTC().Format(time.RFC3339Nano))
	}
	return &hq.PreviewBuildSnapshot{Services: services, VaultDigest: fmt.Sprintf("%x", digest.Sum(nil))}
}

func readPreviewSnapshot(ctx context.Context, d devGitDeps) (*hq.PreviewBuildSnapshot, error) {
	services, err := ops.ListProjectServicesDirect(ctx, d.client, d.rt.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("read snapshot services: %w", err)
	}
	project, err := inventory.FetchProjectEnvs(ctx, d.client, d.rt.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("read Shared vault revisions: %w", err)
	}
	var revisions []previewVaultRevision
	for _, row := range project {
		if !row.IsSystem() {
			revisions = append(revisions, previewVaultRevision{scope: d.rt.ProjectID, id: row.ID, at: row.LastUpdate})
		}
	}
	serviceFacts := make([]hq.PreviewBuildService, 0, len(services))
	for _, svc := range services {
		if svc.IsSystem() {
			continue
		}
		typ, version, _ := strings.Cut(svc.ServiceStackTypeInfo.ServiceStackTypeVersionName, "@")
		serviceFacts = append(serviceFacts, hq.PreviewBuildService{Name: svc.Name, Type: typ, Version: version})
		// The Mate's own vault is private to it and the application cannot
		// use its values.
		if svc.ID == d.rt.ServiceID {
			continue
		}
		rows, err := ops.FetchServiceUserEnvs(ctx, d.client, svc.ID)
		if err != nil {
			return nil, fmt.Errorf("read service vault revisions: %w", err)
		}
		for _, row := range rows {
			revisions = append(revisions, previewVaultRevision{scope: svc.ID, id: row.ID, at: row.LastUpdate})
		}
	}
	return previewSnapshot(serviceFacts, revisions), nil
}

var errPreviewStagesHeld = errors.New("another writer holds a Preview stage")

// previewTryLockStages gives up at the first stage that is not free.
func previewTryLockStages(ctx context.Context, d devGitDeps, place *previewPlace, stages []previewBinding) (func(), error) {
	attempt, cancel := context.WithCancel(ctx)
	defer cancel()
	release, err := previewLockStages(attempt, d, place, stages, cancel, nil)
	if err != nil && attempt.Err() != nil {
		return nil, errPreviewStagesHeld
	}
	return release, err
}

// previewLockStages waits for the build's turn and then for each stage in
// service ID order until it holds them all or ctx ends, holding none then.
func previewLockStages(ctx context.Context, d devGitDeps, place *previewPlace, stages []previewBinding, onWait func(), onHeld func(string)) (func(), error) {
	if err := place.turn(ctx, onWait, onHeld); err != nil {
		return nil, fmt.Errorf("take the build's turn: %w", err)
	}
	var held []func()
	release := func() {
		for i := len(held) - 1; i >= 0; i-- {
			held[i]()
		}
	}
	for _, stage := range stages {
		if err := ctx.Err(); err != nil {
			release()
			return nil, fmt.Errorf("lock %s: %w", stage.stage.Part, err)
		}
		unlock, err := ops.LockStageUntil(ctx, d.stateDir, stage.id, onWait)
		if err != nil {
			release()
			return nil, fmt.Errorf("lock %s: %w", stage.stage.Part, err)
		}
		held = append(held, unlock)
	}
	return release, nil
}

func previewRepo(state *hq.MateState, repo string) *hq.MateRepo {
	for i := range state.Repos {
		if state.Repos[i].Name == repo {
			return &state.Repos[i]
		}
	}
	return nil
}

func previewMain(state *hq.MateState, repo string) string {
	if row := previewRepo(state, repo); row != nil && row.MainHead != nil {
		return *row.MainHead
	}
	return ""
}

// Include build ID so a new build can build the same source again. A name is
// at most 40 characters, so it fits the platform's commit-deploy name length,
// and its marker keeps it from being mistaken for a Git commit in the stage
// envelope.
func previewCandidateName(origin hq.PreviewBuildOrigin, buildID, main, head string) string {
	if origin == hq.PreviewBuildWork {
		build := sha256.Sum256([]byte(buildID))
		return previewWorkSource(main, head) + fmt.Sprintf("%x", build[:5])
	}
	sum := sha256.Sum256([]byte(buildID + "\x00" + main + "\x00" + head))
	return fmt.Sprintf("preview %x", sum[:16])
}

// previewWorkSource starts the name of every work build's candidate of one main
// and head. An Accept finds such a candidate by it, whatever its build ID.
func previewWorkSource(main, head string) string {
	source := sha256.Sum256([]byte(main + "\x00" + head))
	return fmt.Sprintf("work %x ", source[:12])
}

// The observer rereads the queue and main on each permitted attempt. The
// work caller holds the ID and its main and receives the single Take answer.
func previewTakeReceipt(ctx context.Context, hqc hq.Client, work *previewWork, take *hq.PreviewBuildTake) (hq.PreviewBuildReceipt, error) {
	for {
		if err := ctx.Err(); err != nil {
			return hq.PreviewBuildReceipt{}, fmt.Errorf("take Preview build: %w", err)
		}
		main := work.build.Main
		if work.build.Origin != hq.PreviewBuildWork {
			var err error
			main, err = previewQueuedMain(work)
			if err != nil {
				return hq.PreviewBuildReceipt{}, fmt.Errorf("confirm the Preview take: %w", err)
			}
			if main == "" {
				return hq.PreviewBuildReceipt{}, nil
			}
		}
		take.Main = main
		receipt, err := hqc.TakePreviewBuild(ctx, work.build.ID, *take)
		switch {
		case err == nil && previewTakeMatches(work.build.ID, *take, receipt):
			// The next Take follows this build in the stage line.
			work.joinLine(take.Stages)
			work.tookOnce()
			return receipt, nil
		case work.build.Origin == hq.PreviewBuildWork:
			if err != nil {
				return hq.PreviewBuildReceipt{}, fmt.Errorf("take Preview build: %w", err)
			}
			return hq.PreviewBuildReceipt{}, errors.New("take receipt does not match the work build")
		case previewTakeCanRetry(err):
			if err := work.waits.hqWait(ctx, err); err != nil {
				return hq.PreviewBuildReceipt{}, fmt.Errorf("retry Preview take: %w", err)
			}
		case platform.ClassOf(err) == platform.ClassRefused:
			work.tookOnce()
			return hq.PreviewBuildReceipt{}, fmt.Errorf("take Preview build: %w", err)
		default:
			// The request was sent. Later builds can take their turn while
			// this build waits for its own receipt on the link.
			work.tookOnce()
			return reconcilePreviewTake(ctx, work, *take)
		}
	}
}

func previewQueuedMain(work *previewWork) (string, error) {
	doc, err := work.read()
	if err != nil {
		return "", fmt.Errorf("read the Preview queue before Take: %w", err)
	}
	if doc.Link != hq.MateLinkLinked || doc.Mate == nil {
		return "", fmt.Errorf("the Preview queue is unavailable before Take")
	}
	current := previewBuildOn(doc.Mate, work.build.ID)
	if current == nil || current.Head != work.build.Head || previewAdmission(doc.Link, *current) != previewTake {
		return "", nil
	}
	main := previewMain(doc.Mate, work.build.Repo)
	if main == "" {
		return "", fmt.Errorf("the repository main is unavailable before Take")
	}
	return main, nil
}

func previewTakeMatches(id string, take hq.PreviewBuildTake, receipt hq.PreviewBuildReceipt) bool {
	want := hq.PreviewBuildBuilding
	if len(take.Stages) == 0 {
		want = hq.PreviewBuildPassed
	}
	return receipt.BuildID == id && receipt.TakeID != "" && receipt.State == want
}

// A 503 from HQ and main_moved are issued before the write. A refused
// connection never delivered the request. Other lost replies are ambiguous.
func previewTakeCanRetry(err error) bool {
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var unavailable *hq.UnavailableError
	if errors.As(err, &unavailable) {
		return unavailable.Err == nil
	}
	var refused *hq.RefusedError
	return errors.As(err, &refused) && refused.Status == http.StatusConflict && refused.Reason == "main_moved"
}

func reconcilePreviewTake(ctx context.Context, work *previewWork, take hq.PreviewBuildTake) (hq.PreviewBuildReceipt, error) {
	for {
		doc, readErr := work.read()
		if readErr == nil && doc.Link == hq.MateLinkLinked && doc.Mate != nil {
			current := previewBuildOn(doc.Mate, work.build.ID)
			if current != nil && current.Head == take.Head && current.Main == take.Main && current.State == hq.PreviewBuildBuilding && current.TakeID != "" && len(take.Stages) > 0 {
				return hq.PreviewBuildReceipt{BuildID: work.build.ID, TakeID: current.TakeID, State: current.State}, nil
			}
		}
		if err := previewChanged(ctx, work.changed); err != nil {
			return hq.PreviewBuildReceipt{}, fmt.Errorf("reconcile unanswered Preview take: %w", err)
		}
	}
}

func previewBuildOn(state *hq.MateState, id string) *hq.PreviewBuild {
	for i := range state.PreviewBuilds {
		if state.PreviewBuilds[i].ID == id {
			return &state.PreviewBuilds[i]
		}
	}
	return nil
}

func previewChanged(ctx context.Context, changed <-chan struct{}) error {
	select {
	case <-ctx.Done():
		return fmt.Errorf("watch the Preview build: %w", ctx.Err())
	case _, open := <-changed:
		if !open {
			return fmt.Errorf("the Preview state watch ended")
		}
		return nil
	}
}

var errPreviewRetriesSpent = errors.New("preview build unavailable after its retries")

// previewWaits are a build's waits for what does not answer. Each has its own
// tries, so one outage never pays for the other.
type previewWaits struct {
	retryAt   func(context.Context, time.Time) error // nil on a run with no retry clock
	giveUp    func()                                 // frees the taken build's stages and turn; nil before its run
	stage, hq int
}

// until sleeps to at, holding no stage and no turn.
func (w *previewWaits) until(ctx context.Context, at time.Time) error {
	if w.giveUp != nil {
		w.giveUp()
	}
	return w.retryAt(ctx, at)
}

// hqWait waits out one try of an HQ that does not answer.
func (w *previewWaits) hqWait(ctx context.Context, cause error) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("wait to retry Preview build: %w", err)
	}
	delay := reviewRetryDelay(w.hq)
	if delay == 0 || w.retryAt == nil {
		return fmt.Errorf("%w: %w", errPreviewRetriesSpent, cause)
	}
	w.hq++
	if err := w.until(ctx, time.Now().Add(delay)); err != nil {
		return fmt.Errorf("wait to retry Preview build: %w", err)
	}
	return nil
}

// Each Progress and Finish retry replays the same request on the observer's
// clock. HQ deduplicates it by take and sequence or terminal result.
func previewWrite(ctx context.Context, waits *previewWaits, send func() error) error {
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("write Preview build: %w", err)
		}
		err := send()
		if err == nil {
			return nil
		}
		if platform.ClassOf(err) != platform.ClassUnreachable {
			return fmt.Errorf("write Preview build: %w", err)
		}
		if err := waits.hqWait(ctx, err); err != nil {
			return fmt.Errorf("retry Preview write: %w", err)
		}
	}
}

func reviewResolveSetups(ctx context.Context, hqc hq.Client, work previewWork, metas []*workflow.ServiceMeta, stages []topology.StageRef) error {
	repo := work.build.Repo
	if work.build.State == hq.PreviewBuildBuilding {
		if len(work.build.Parts) == 0 {
			return fmt.Errorf("the taken stage set is missing")
		}
		return nil
	}
	tier, err := readStageTier(ctx, hqc, work.app, metas)
	if err != nil {
		return err
	}
	for _, pair := range tier.Pairs {
		if pair.RepoName != repo {
			continue
		}
		for _, stage := range pair.Stages {
			if !slices.ContainsFunc(stages, func(recorded topology.StageRef) bool { return recorded.Hostname == stage.Hostname }) {
				return fmt.Errorf("the stage record for %s has not been written", stage.Hostname)
			}
		}
	}
	return reviewStageSetups(stages, tier, repo)
}

// readStageTier reads the Mate tier whose rows reviewStageSetups fills an
// unrecorded stage setup from; an absent tier has no rows.
func readStageTier(ctx context.Context, hqc hq.Client, app string, metas []*workflow.ServiceMeta) (workflow.MateTier, error) {
	read, err := hqc.Once().RecipeTier(ctx, hq.RecipeTierMate)
	if err != nil {
		return workflow.MateTier{}, fmt.Errorf("read tier: %w", err)
	}
	switch read.State {
	case hq.RecipeAbsent:
		return workflow.MateTier{}, nil
	case hq.RecipePresent:
		tier, err := workflow.ParseMateTier(read.ImportYAML, hqc.Address(), app, metas...)
		if err != nil && !errors.Is(err, workflow.ErrMateTierNoPairs) {
			return workflow.MateTier{}, fmt.Errorf("read tier: %w", err)
		}
		return tier, nil
	default:
		return workflow.MateTier{}, fmt.Errorf("the Mate tier's standing is unknown")
	}
}
