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
// failed and where a build zcp no longer waits for can still change it.
func matePreviewSet(metas []*workflow.ServiceMeta, services []platform.ServiceStack, readErr error, inFlight []string) []mate.PreviewStage {
	stages := matePreviewStages(metas)
	if readErr != nil {
		return stages
	}
	set := make([]mate.PreviewStage, 0, len(stages))
	for _, stage := range stages {
		i := slices.IndexFunc(services, func(svc platform.ServiceStack) bool { return svc.Name == stage.Part })
		switch {
		case slices.Contains(inFlight, stage.Part):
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

type serviceList func(context.Context) ([]platform.ServiceStack, error)

// writeMatePreview observes the Preview set with one service-list read and
// publishes it.
func writeMatePreview(ctx context.Context, stateDir, statusPath string, list serviceList, inFlight []string) error {
	if err := ops.PublishMatePreview(ctx, stateDir, statusPath, func(ctx context.Context) ([]mate.PreviewStage, error) {
		metas, err := workflow.ListServiceMetas(stateDir)
		if err != nil {
			return nil, fmt.Errorf("read the stage records: %w", err)
		}
		services, err := list(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[zcp] read what the Preview stages run: %v\n", err)
		}
		return matePreviewSet(metas, services, err, inFlight), nil
	}); err != nil {
		return fmt.Errorf("publish what the Preview stages run: %w", err)
	}
	return nil
}

// publishMatePreview publishes what a Mate's stages run. It outlives the
// caller's cancellation and its failure is only logged: the work that ended
// keeps its own outcome.
func publishMatePreview(ctx context.Context, client platform.Client, projectID, stateDir string, rt runtime.Info, inFlight ...string) {
	if !rt.MateEnabled {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), platform.DefaultAPITimeout)
	defer cancel()
	list := func(ctx context.Context) ([]platform.ServiceStack, error) {
		return ops.ListProjectServicesDirect(ctx, client, projectID)
	}
	if err := writeMatePreview(ctx, stateDir, mate.StatusFilePath(), list, inFlight); err != nil {
		fmt.Fprintf(os.Stderr, "[zcp] %v\n", err)
	}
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
// nil for a deploy that did not start.
func publishDeployedStage(ctx context.Context, client platform.Client, projectID, stateDir string, rt runtime.Info, target string, result *ops.DeployResult) {
	var inFlight []string
	if result != nil && result.TimedOut {
		inFlight = []string{target}
	}
	publishDeployedStages(ctx, client, projectID, stateDir, rt, []string{target}, inFlight...)
}

// PublishMatePreviewAtBoot replaces the set of the previous launch before the
// server starts. A Zerops that does not answer leaves no version of it.
func PublishMatePreviewAtBoot(ctx context.Context, env func() func(string) string, stateDir, statusPath string, log func(string)) {
	lookup := env()
	rt := runtime.DetectFrom(lookup)
	if !rt.InContainer || !rt.MateEnabled {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, standupBootRead)
	defer cancel()
	list := func(ctx context.Context) ([]platform.ServiceStack, error) {
		client, err := platform.NewProjectClient(ctx, lookup(hq.EnvKey), mate.ResolveAPIHost(lookup("ZCP_API_HOST")), rt.ProjectID)
		if err != nil {
			return nil, fmt.Errorf("the platform client: %w", err)
		}
		return ops.ListProjectServicesDirect(ctx, client, rt.ProjectID)
	}
	if err := writeMatePreview(ctx, stateDir, statusPath, list, nil); err != nil {
		log(err.Error())
	}
}
