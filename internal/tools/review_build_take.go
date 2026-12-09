package tools

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/inventory"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// previewBinding is one part of a build's part set and what the run reads of
// it: the part's main's preview (its type and ports), its pool, and the main
// of its repository the part's preview is built against.
type previewBinding struct {
	part    hq.PreviewPart
	stage   *platform.ServiceStack
	pool    string
	dynamic bool
	// http: the part serves HTTP, so its preview gets a subdomain and a
	// private probe.
	http bool
	// main is the main of the part's repository the run builds against: the
	// build's for a part the change touches, its repository's at the take for
	// a caller.
	main string
}

func preparePreviewBuild(ctx context.Context, d devGitDeps, hqc hq.Client, work previewWork) ([]previewBinding, error) {
	metas, err := workflow.ListServiceMetas(d.stateDir)
	if err != nil {
		return nil, fmt.Errorf("read the stage records: %w", err)
	}
	return preparePreviewBindings(ctx, d, hqc, work, metas)
}

// preparePreviewBindings is a build's part set: a taken build's as HQ
// recorded it, else every part of its repository and every caller of one
// (docs/spec-mate.md §2.8e What a change touches), each with its setup.
func preparePreviewBindings(ctx context.Context, d devGitDeps, hqc hq.Client, work previewWork, metas []*workflow.ServiceMeta) ([]previewBinding, error) {
	build, read := work.build, work.read()
	var parts []hq.PreviewPart
	if build.State == hq.PreviewBuildBuilding {
		if len(build.Parts) == 0 {
			return nil, fmt.Errorf("confirm the complete Preview part set: the taken part set is missing")
		}
		for _, part := range build.Parts {
			parts = append(parts, part.PreviewPart)
		}
	} else {
		var tier *workflow.MateTier
		changed, err := previewRepoParts(ctx, hqc, work.app, build.Repo, metas, hq.PreviewPart{Repo: build.Repo, Role: topology.PreviewChanged}, &tier)
		if err != nil {
			return nil, fmt.Errorf("confirm the complete Preview part set: %w", err)
		}
		parts = changed
		callers, err := previewCallers(ctx, d, hqc, work.app, read, metas, changed, &tier)
		if err != nil {
			return nil, fmt.Errorf("read the parts that call this change's: %w", err)
		}
		parts = append(parts, callers...)
	}
	bindings, err := previewBindings(ctx, d, parts, metas, work.app, build.Main, read)
	if err != nil {
		return nil, fmt.Errorf("read the parts' main previews: %w", err)
	}
	slices.SortFunc(bindings, func(a, b previewBinding) int {
		return cmp.Or(cmp.Compare(a.part.Repo, b.part.Repo), cmp.Compare(a.part.Part, b.part.Part))
	})
	return bindings, nil
}

// previewRepoParts is every part of repo the Mate's pairs record, with its
// setup: its recorded one, else the one the Mate tier names (read once into
// tier). like gives each part's repository and role.
func previewRepoParts(ctx context.Context, hqc hq.Client, app, repo string, metas []*workflow.ServiceMeta, like hq.PreviewPart, tier **workflow.MateTier) ([]hq.PreviewPart, error) {
	stages := reviewStages(metas, app, repo)
	if *tier == nil {
		read, err := readStageTier(ctx, hqc, app, metas)
		if err != nil {
			return nil, err
		}
		*tier = &read
	}
	for _, pair := range (*tier).Pairs {
		if pair.RepoName != repo {
			continue
		}
		for _, stage := range pair.Stages {
			if !slices.ContainsFunc(stages, func(recorded topology.StageRef) bool { return recorded.Hostname == stage.Hostname }) {
				return nil, fmt.Errorf("the stage record for %s has not been written", stage.Hostname)
			}
		}
	}
	if err := reviewStageSetups(stages, **tier, repo); err != nil {
		return nil, err
	}
	parts := make([]hq.PreviewPart, 0, len(stages))
	for _, stage := range stages {
		part := like
		part.Part, part.Setup = stage.Hostname, stage.SetupName
		parts = append(parts, part)
	}
	return parts, nil
}

// previewCallers is every part of another repository of the application
// whose declaration on its repository's main names, in siblingEnv or
// siblingPreviewEnv, the pool of a part in changed: a direct caller only.
func previewCallers(ctx context.Context, d devGitDeps, hqc hq.Client, app string, read hq.MateRead, metas []*workflow.ServiceMeta, changed []hq.PreviewPart, tier **workflow.MateTier) ([]hq.PreviewPart, error) {
	touched := make(map[string]bool)
	for _, part := range changed {
		if pool := reviewPoolForStage(metas, app, part.Repo, part.Part); pool != "" {
			touched[pool] = true
		}
	}
	if len(touched) == 0 {
		return nil, nil
	}
	repos := map[string]bool{}
	for _, meta := range metas {
		if meta != nil && meta.HQ != nil && meta.HQ.AppID == app && hasPreviewBuilds(meta.HQ.Repo) && meta.HQ.Repo != changed[0].Repo {
			repos[meta.HQ.Repo] = true
		}
	}
	var callers []hq.PreviewPart
	source := ops.NewHQDeploySource(d.httpClient, hqIdentity(d.rt))
	for _, repo := range slices.Sorted(maps.Keys(repos)) {
		main := previewMain(read, repo)
		if main == "" {
			return nil, fmt.Errorf("the main of %s is unknown", repo)
		}
		opened, err := source.Open(ctx, app+"/"+repo, main)
		if err != nil {
			return nil, fmt.Errorf("read the declaration of %s's main: %w", repo, err)
		}
		_ = opened.Archive.Close()
		if !previewCalls(opened.DevServersJSON, touched) {
			continue
		}
		parts, err := previewRepoParts(ctx, hqc, app, repo, metas, hq.PreviewPart{Repo: repo, Role: topology.PreviewCaller}, tier)
		if err != nil {
			return nil, err
		}
		callers = append(callers, parts...)
	}
	return callers, nil
}

// previewCalls reports whether a repository's declaration names one of
// pools in siblingEnv or siblingPreviewEnv. A declaration that does not parse
// names none.
func previewCalls(declaration string, pools map[string]bool) bool {
	parsed, err := devsup.ParseDeclaration([]byte(declaration))
	if err != nil {
		return false
	}
	for _, wiring := range []map[string]string{parsed.SiblingEnv, parsed.SiblingPreviewEnv} {
		for _, pool := range wiring {
			if pools[pool] {
				return true
			}
		}
	}
	return false
}

// previewBindings reads each part's main's preview. A caller is built
// against its repository's main as the state names it now; a part the change
// touches against the build's main.
func previewBindings(ctx context.Context, d devGitDeps, parts []hq.PreviewPart, metas []*workflow.ServiceMeta, app, main string, read hq.MateRead) ([]previewBinding, error) {
	bindings := make([]previewBinding, 0, len(parts))
	if len(parts) == 0 {
		return bindings, nil
	}
	services, err := ops.ListProjectServicesDirect(ctx, d.client, d.rt.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("read services: %w", err)
	}
	for _, part := range parts {
		stage, err := ops.FindService(services, part.Part)
		if err != nil {
			return nil, fmt.Errorf("find the main's preview %s: %w", part.Part, err)
		}
		binding := previewBinding{part: part, stage: stage, main: main,
			pool:    reviewPoolForStage(metas, app, part.Repo, part.Part),
			dynamic: topology.RuntimeClassFor(stage.ServiceStackTypeInfo.ServiceStackTypeVersionName) == topology.RuntimeDynamic,
			http:    stage.SubdomainAccess || slices.ContainsFunc(stage.Ports, ops.IsHTTPPort)}
		if part.Role == topology.PreviewCaller {
			binding.main = previewMain(read, part.Repo)
			if binding.main == "" {
				return nil, fmt.Errorf("the main of %s is unknown", part.Repo)
			}
		}
		bindings = append(bindings, binding)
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
	previews, err := ops.ReadPreviewServices(ctx, d.client, services)
	if err != nil {
		return nil, fmt.Errorf("read which services are previews: %w", err)
	}
	marked := ops.PreviewHostnames(previews)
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
		if svc.IsSystem() || marked[svc.Name] {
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

func previewMain(read hq.MateRead, repo string) string {
	if row, known := read.Repo(repo); known && row != nil && row.MainHead != nil {
		return *row.MainHead
	}
	return ""
}

// Include build ID so a new build can build the same source again. A name is
// at most 40 characters, so it fits the platform's commit-deploy name length,
// and its marker keeps it from being mistaken for a Git commit in the stage
// envelope.
func previewCandidateName(buildID, main, head string) string {
	sum := sha256.Sum256([]byte(buildID + "\x00" + main + "\x00" + head))
	return fmt.Sprintf("preview %x", sum[:16])
}

// The observer rereads the queue and main on each permitted attempt.
func previewTakeReceipt(ctx context.Context, hqc hq.Client, work *previewWork, take *hq.PreviewBuildTake) (hq.PreviewBuildReceipt, error) {
	for {
		if err := ctx.Err(); err != nil {
			return hq.PreviewBuildReceipt{}, fmt.Errorf("take Preview build: %w", err)
		}
		main, err := previewQueuedMain(work)
		if err != nil {
			return hq.PreviewBuildReceipt{}, fmt.Errorf("confirm the Preview take: %w", err)
		}
		if main == "" {
			return hq.PreviewBuildReceipt{}, nil
		}
		take.Main = main
		receipt, err := hqc.TakePreviewBuild(ctx, work.build.ID, *take)
		switch {
		case err == nil && previewTakeMatches(work.build.ID, *take, receipt):
			work.tookOnce()
			return receipt, nil
		case previewTakeCanRetry(err):
			if err := work.waits.hqWait(ctx, err); err != nil {
				return hq.PreviewBuildReceipt{}, fmt.Errorf("retry Preview take: %w", err)
			}
		case platform.ClassOf(err) == platform.ClassRefused:
			work.tookOnce()
			return hq.PreviewBuildReceipt{}, fmt.Errorf("take Preview build: %w", err)
		default:
			// The request was sent. Later builds can take their turn while
			// this build waits for its own receipt in HQ's answer to the
			// Mate's state.
			work.tookOnce()
			return reconcilePreviewTake(ctx, work, *take)
		}
	}
}

func previewQueuedMain(work *previewWork) (string, error) {
	read := work.read()
	if read.Err() != nil {
		return "", fmt.Errorf("the Preview queue is unavailable before Take. %s", read.Standing())
	}
	builds, known := read.PreviewBuilds()
	if !known {
		return "", fmt.Errorf("read the Preview queue before Take: %w", read.FactError("previewBuilds"))
	}
	current := previewBuildOn(builds, work.build.ID)
	if current == nil || current.Head != work.build.Head || previewAdmission(*current) != previewTake {
		return "", nil
	}
	main := previewMain(read, work.build.Repo)
	if main == "" {
		return "", fmt.Errorf("the repository main is unavailable before Take")
	}
	return main, nil
}

func previewTakeMatches(id string, take hq.PreviewBuildTake, receipt hq.PreviewBuildReceipt) bool {
	want := hq.PreviewBuildBuilding
	if len(take.Parts) == 0 {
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
		read := work.read()
		if builds, known := read.PreviewBuilds(); known {
			current := previewBuildOn(builds, work.build.ID)
			if current != nil && current.Head == take.Head && current.Main == take.Main && current.State == hq.PreviewBuildBuilding && current.TakeID != "" && len(take.Parts) > 0 {
				return hq.PreviewBuildReceipt{BuildID: work.build.ID, TakeID: current.TakeID, State: current.State}, nil
			}
		}
		if err := previewChanged(ctx, work.changed); err != nil {
			return hq.PreviewBuildReceipt{}, fmt.Errorf("reconcile unanswered Preview take: %w", err)
		}
	}
}

func previewBuildOn(builds []hq.PreviewBuild, id string) *hq.PreviewBuild {
	for i := range builds {
		if builds[i].ID == id {
			return &builds[i]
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
	stage, hq int
}

// until sleeps to at.
func (w *previewWaits) until(ctx context.Context, at time.Time) error {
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
