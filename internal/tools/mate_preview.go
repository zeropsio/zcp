package tools

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"slices"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/platform/watch"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/workflow"
)

// matePreviewStages is every stage a Preview build of this Mate covers, each
// hostname once, by repository and then part.
func matePreviewStages(metas []*workflow.ServiceMeta) []mate.PreviewStage {
	stages := []mate.PreviewStage{}
	for _, meta := range metas {
		if meta == nil || meta.HQ == nil || !hasPreviewBuilds(meta.HQ.Repo) {
			continue
		}
		for _, stage := range meta.Stages {
			if stage.Hostname != "" {
				stages = append(stages, mate.PreviewStage{Repo: meta.HQ.Repo, Part: stage.Hostname})
			}
		}
	}
	slices.SortFunc(stages, func(a, b mate.PreviewStage) int {
		return cmp.Or(cmp.Compare(a.Repo, b.Repo), cmp.Compare(a.Part, b.Part))
	})
	seen := make(map[string]bool, len(stages))
	return slices.DeleteFunc(stages, func(stage mate.PreviewStage) bool {
		again := seen[stage.Part]
		seen[stage.Part] = true
		return again
	})
}

// matePreviewSet is what each Preview stage runs (docs/spec-mate.md §1.0a). A
// stage without deployed code has no entry. The version is nil where the read
// failed and where the stage is changing: a version process runs on it, or the
// caller did not see its own build (inFlight) end.
func matePreviewSet(metas []*workflow.ServiceMeta, services []platform.ServiceStack, processes []platform.Process, readErr error, inFlight []string) []mate.PreviewStage {
	stages := matePreviewStages(metas)
	if readErr != nil {
		return stages
	}
	set := make([]mate.PreviewStage, 0, len(stages))
	for _, stage := range stages {
		i := slices.IndexFunc(services, func(svc platform.ServiceStack) bool { return svc.Name == stage.Part })
		changing := slices.Contains(inFlight, stage.Part) || i >= 0 &&
			slices.ContainsFunc(processes, func(process platform.Process) bool { return ops.IsStageVersionProcess(process, services[i].ID) })
		switch {
		case changing:
		case i < 0 || !services[i].HasDeployedCode():
			continue
		default:
			id := services[i].ActiveAppVersion.ID
			stage.AppVersionID = &id
		}
		set = append(set, stage)
	}
	return set
}

// matePreview publishes what a Mate's Preview stages run.
type matePreview struct {
	client                          platform.Client
	unread                          error // why client cannot read
	projectID, stateDir, statusPath string
	log                             func(string)
}

// read reads the processes first: a version process that ends between the two
// reads has its version in the second.
func (p matePreview) read(ctx context.Context) ([]platform.ServiceStack, []platform.Process, error) {
	if p.unread != nil {
		return nil, nil, fmt.Errorf("the platform client: %w", p.unread)
	}
	processes, err := p.client.GetProjectProcessesDirect(ctx, p.projectID)
	if err != nil {
		return nil, nil, fmt.Errorf("read the stage processes: %w", err)
	}
	services, err := ops.ListProjectServicesDirect(ctx, p.client, p.projectID)
	if err != nil {
		return nil, nil, fmt.Errorf("read the stages: %w", err)
	}
	return services, processes, nil
}

// publish observes the Preview set with one read and publishes it. Its failure
// is only logged.
func (p matePreview) publish(ctx context.Context, inFlight []string) {
	ctx, cancel := context.WithTimeout(ctx, platform.DefaultAPITimeout)
	defer cancel()
	if err := ops.PublishMatePreview(ctx, p.stateDir, p.statusPath, func(ctx context.Context) ([]mate.PreviewStage, error) {
		metas, err := workflow.ListServiceMetas(p.stateDir)
		if err != nil {
			return nil, fmt.Errorf("read the stage records: %w", err)
		}
		services, processes, err := p.read(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[zcp] read what the Preview stages run: %v\n", err)
		}
		return matePreviewSet(metas, services, processes, err, inFlight), nil
	}); err != nil {
		p.log(fmt.Sprintf("publish what the Preview stages run: %v", err))
	}
}

// keep publishes again on each change Zerops pushes of the project's services
// and processes, whoever made it, and after each (re)connect, until ctx ends.
func (p matePreview) keep(ctx context.Context, pushes watch.Pushes) {
	wakes := pushes(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-wakes:
			p.publish(ctx, nil)
		}
	}
}

// publishMatePreview publishes what a Mate's stages run. It outlives the
// caller's cancellation and its failure is only logged: the work that ended
// keeps its own outcome.
func publishMatePreview(ctx context.Context, client platform.Client, projectID, stateDir string, rt runtime.Info, inFlight ...string) {
	if !rt.MateEnabled {
		return
	}
	ctx = context.WithoutCancel(ctx)
	p := matePreview{client: client, projectID: projectID, stateDir: stateDir, statusPath: mate.StatusFilePath(),
		log: func(line string) { fmt.Fprintf(os.Stderr, "[zcp] %s\n", line) }}
	p.publish(ctx, inFlight)
}

// publishDeployedStages publishes after deploys to targets, when one of them is
// a Preview stage. A deploy whose wait ran out is still in flight.
func publishDeployedStages(ctx context.Context, client platform.Client, projectID, stateDir string, rt runtime.Info, targets []string, inFlight ...string) {
	if !rt.MateEnabled {
		return
	}
	metas, err := workflow.ListServiceMetas(stateDir)
	if err == nil && !slices.ContainsFunc(matePreviewStages(metas), func(stage mate.PreviewStage) bool {
		return slices.Contains(targets, stage.Part)
	}) {
		return
	}
	publishMatePreview(ctx, client, projectID, stateDir, rt, inFlight...)
}

// publishDeployedStage is publishDeployedStages for one deploy and its result,
// nil for a deploy that did not start and for one Zerops did not answer: the
// processes it lists tell them apart.
func publishDeployedStage(ctx context.Context, client platform.Client, projectID, stateDir string, rt runtime.Info, target string, result *ops.DeployResult) {
	var inFlight []string
	if result != nil && result.TimedOut {
		inFlight = []string{target}
	}
	publishDeployedStages(ctx, client, projectID, stateDir, rt, []string{target}, inFlight...)
}

// PublishMatePreviewAtBoot replaces the set of the previous launch before the
// server starts, then keeps it while ctx lives (keep): Zerops pushes every
// version process, a redeploy made in its own GUI included, and zcp starts
// only some of them. A Zerops that does not answer leaves no version of it,
// and no keeper: the set then changes only at zcp's own publishes.
func PublishMatePreviewAtBoot(ctx context.Context, env func() func(string) string, stateDir, statusPath string, log func(string)) {
	lookup := env()
	rt := runtime.DetectFrom(lookup)
	if !rt.InContainer || !rt.MateEnabled {
		return
	}
	boot, cancel := context.WithTimeout(ctx, standupBootRead)
	defer cancel()
	apiHost := mate.ResolveAPIHost(lookup("ZCP_API_HOST"))
	client, err := platform.NewProjectClient(boot, lookup(hq.EnvKey), apiHost, rt.ProjectID)
	var orgID string
	if err == nil {
		orgID, err = client.OrgID(boot)
	}
	p := matePreview{client: client, unread: err, projectID: rt.ProjectID, stateDir: stateDir, statusPath: statusPath, log: log}
	p.publish(boot, nil)
	if err != nil {
		log(fmt.Sprintf("the Preview set is not kept: %v", err))
		return
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log(fmt.Sprintf("keeping the Preview set stopped: %v", r))
			}
		}()
		p.keep(ctx, watch.ProjectPushes(apiHost, func() string { return env()(hq.EnvKey) }, orgID))
	}()
}
