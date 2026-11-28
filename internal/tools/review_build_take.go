package tools

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/inventory"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

type previewBinding struct {
	stage         hq.PreviewStage
	id, publicURL string
	public        bool
}

func preparePreviewBuild(ctx context.Context, d devGitDeps, hqc hq.Client, work previewWork) ([]previewBinding, error) {
	metas, err := workflow.ListServiceMetas(d.stateDir)
	if err != nil {
		return nil, fmt.Errorf("read the stage records: %w", err)
	}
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
	bindings, err := previewBindings(ctx, d, stages)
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

func previewBindings(ctx context.Context, d devGitDeps, stages []topology.StageRef) ([]previewBinding, error) {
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
		publicURL := access.URL
		if publicURL == "" && len(access.Domains) > 0 {
			scheme := "http://"
			if access.Domains[0].SSLEnabled {
				scheme = "https://"
			}
			publicURL = scheme + access.Domains[0].Name
		}
		host := stage.Hostname
		if parsed, err := url.Parse(publicURL); err == nil && parsed.Hostname() != "" {
			host = parsed.Hostname()
		}
		bindings = append(bindings, previewBinding{
			stage: hq.PreviewStage{Part: stage.Hostname, Setup: stage.SetupName, Stage: host},
			id:    svc.ID, publicURL: publicURL, public: svc.SubdomainAccess || len(access.Domains) > 0,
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

func previewLockStages(ctx context.Context, d devGitDeps, stages []previewBinding) (func(), error) {
	// The observer owns the retry time. Give up this acquisition immediately
	// on contention so the entire set is acquired anew in service ID order.
	attempt, cancel := context.WithCancel(ctx)
	defer cancel()
	var held []func()
	release := func() {
		for i := len(held) - 1; i >= 0; i-- {
			held[i]()
		}
	}
	for _, stage := range stages {
		if err := attempt.Err(); err != nil {
			release()
			return nil, fmt.Errorf("lock %s: %w", stage.stage.Part, err)
		}
		unlock, err := ops.LockStageUntil(attempt, d.stateDir, stage.id, cancel)
		if err != nil {
			release()
			return nil, fmt.Errorf("lock %s: %w", stage.stage.Part, err)
		}
		held = append(held, unlock)
	}
	return release, nil
}

func previewMain(state *hq.MateState, repo string) string {
	for _, r := range state.Repos {
		if r.Name == repo && r.MainHead != nil {
			return *r.MainHead
		}
	}
	return ""
}

// Include build ID so a new Rebuild can build the same source again. The
// marker and 32 hex digits fit the platform's commit-deploy name length and
// cannot be mistaken for a Git commit in the stage envelope.
func previewCandidateName(buildID, main, head string) string {
	sum := sha256.Sum256([]byte(buildID + "\x00" + main + "\x00" + head))
	return fmt.Sprintf("preview %x", sum[:16])
}

// previewTakeReceipt sends one Take. The only evidence that can replace an
// unanswered reply is the matching, taken build in the link state.
func previewTakeReceipt(ctx context.Context, hqc hq.Client, build hq.PreviewBuild, take hq.PreviewBuildTake, read func() (hq.MateStateDocument, error), changed <-chan struct{}) (hq.PreviewBuildReceipt, error) {
	receipt, err := hqc.TakePreviewBuild(ctx, build.ID, take)
	if err == nil && receipt.BuildID == build.ID && receipt.TakeID != "" {
		if len(take.Stages) == 0 && receipt.State == hq.PreviewBuildPassed || len(take.Stages) > 0 && receipt.State == hq.PreviewBuildBuilding {
			return receipt, nil
		}
	}
	if platform.ClassOf(err) == platform.ClassRefused {
		return hq.PreviewBuildReceipt{}, fmt.Errorf("take Preview build: %w", err)
	}
	for {
		doc, readErr := read()
		if readErr == nil && doc.Link == hq.MateLinkLinked && doc.Mate != nil {
			current := previewBuildOn(doc.Mate, build.ID)
			if current != nil && current.Head == take.Head && current.Main == take.Main && current.State == hq.PreviewBuildBuilding && current.TakeID != "" && len(take.Stages) > 0 {
				return hq.PreviewBuildReceipt{BuildID: build.ID, TakeID: current.TakeID, State: current.State}, nil
			}
		}
		if err := previewChanged(ctx, changed); err != nil {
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

// Progress and Finish are safe to replay with the exact same request. A link
// replacement is the recovery event after an uncertain answer.
func previewWrite(ctx context.Context, changed <-chan struct{}, send func() error) error {
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("write Preview build: %w", err)
		}
		err := send()
		if err == nil {
			return nil
		}
		if platform.ClassOf(err) == platform.ClassRefused {
			return fmt.Errorf("write Preview build: %w", err)
		}
		if waitErr := previewChanged(ctx, changed); waitErr != nil {
			return fmt.Errorf("await Preview build receipt: %w", waitErr)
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
	if repo == hq.RecipeRepo {
		return nil
	}
	read, err := hqc.Once().RecipeTier(ctx, hq.RecipeTierMate)
	if err != nil {
		return fmt.Errorf("read tier: %w", err)
	}
	var tier workflow.MateTier
	switch read.State {
	case hq.RecipeAbsent:
	case hq.RecipePresent:
		tier, err = workflow.ParseMateTier(read.ImportYAML, hqc.Address(), work.app, metas...)
		if err != nil && !errors.Is(err, workflow.ErrMateTierNoPairs) {
			return fmt.Errorf("read tier: %w", err)
		}
	default:
		return fmt.Errorf("the Mate tier's standing is unknown")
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
