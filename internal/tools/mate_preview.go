package tools

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"slices"
	"time"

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
// failed and where the stage is changing: a version process runs on it, or the
// caller did not see its own build (inFlight) end. running is the ids of those
// processes.
func matePreviewSet(metas []*workflow.ServiceMeta, services []platform.ServiceStack, processes []platform.Process, readErr error, inFlight []string) (set []mate.PreviewStage, running []string) {
	stages := matePreviewStages(metas)
	if readErr != nil {
		return stages, nil
	}
	set = make([]mate.PreviewStage, 0, len(stages))
	for _, stage := range stages {
		i := slices.IndexFunc(services, func(svc platform.ServiceStack) bool { return svc.Name == stage.Part })
		changing := slices.Contains(inFlight, stage.Part)
		for _, process := range processes {
			if i >= 0 && ops.IsStageVersionProcess(process, services[i].ID) {
				running, changing = append(running, process.ID), true
			}
		}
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
	return set, running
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

// publish observes the Preview set with one read and publishes it. A process in
// ended was seen to end, whatever the list still says. It answers the version
// processes running on the stages. Its failure is only logged.
func (p matePreview) publish(ctx context.Context, inFlight []string, ended map[string]bool) (running []string) {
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
		processes = slices.DeleteFunc(slices.Clone(processes), func(process platform.Process) bool { return ended[process.ID] })
		var set []mate.PreviewStage
		set, running = matePreviewSet(metas, services, processes, err, inFlight)
		return set, nil
	}); err != nil {
		p.log(fmt.Sprintf("publish what the Preview stages run: %v", err))
	}
	return running
}

// follow publishes again when a version process of a stage ends, whoever
// started it, and follows each process once. A process that outlives
// previewFollowBound, or a failed wait, leaves its stage to the next publish.
func (p matePreview) follow(ctx context.Context, running []string) {
	type wait struct {
		process string
		err     error
	}
	done := make(chan wait)
	followed, ended := map[string]bool{}, map[string]bool{}
	for waiting := 0; ; {
		for _, process := range running {
			if followed[process] {
				continue
			}
			followed[process] = true
			waiting++
			go func() { done <- wait{process, p.waitEnd(ctx, process)} }()
		}
		if waiting == 0 {
			return
		}
		got := <-done
		waiting--
		running = nil
		if got.err != nil {
			p.log(fmt.Sprintf("follow stage process %s: %v", got.process, got.err))
			continue
		}
		ended[got.process] = true
		running = p.publish(ctx, nil, ended)
	}
}

// previewFollowBound is the longest a stage's process is followed.
const previewFollowBound = 20 * time.Minute

// waitEnd waits for a process past the budgets of ops' own wait.
func (p matePreview) waitEnd(ctx context.Context, process string) error {
	ctx, cancel := context.WithTimeout(ctx, previewFollowBound)
	defer cancel()
	for {
		waited, err := ops.WaitProcesses(ctx, p.client, []string{process}, nil)
		switch {
		case err != nil:
			return fmt.Errorf("wait for the process: %w", err)
		case !waited.TimedOut:
			return nil
		case ctx.Err() != nil:
			return fmt.Errorf("wait for the process: %w", ctx.Err())
		}
	}
}

// publishMatePreview publishes what a Mate's stages run and follows the stages
// still changing. It outlives the caller's cancellation and its failure is only
// logged: the work that ended keeps its own outcome.
func publishMatePreview(ctx context.Context, client platform.Client, projectID, stateDir string, rt runtime.Info, inFlight ...string) {
	if !rt.MateEnabled {
		return
	}
	ctx = context.WithoutCancel(ctx)
	p := matePreview{client: client, projectID: projectID, stateDir: stateDir, statusPath: mate.StatusFilePath(),
		log: func(line string) { fmt.Fprintf(os.Stderr, "[zcp] %s\n", line) }}
	running := p.publish(ctx, inFlight, nil)
	go func() {
		if len(inFlight) > 0 {
			// A build the caller did not see end is followed by its process. One
			// Zerops then lists no process of no longer changes its stage.
			running = p.publish(ctx, nil, nil)
		}
		p.follow(ctx, running)
	}()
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
// server starts. A Zerops that does not answer leaves no version of it.
func PublishMatePreviewAtBoot(ctx context.Context, env func() func(string) string, stateDir, statusPath string, log func(string)) {
	lookup := env()
	rt := runtime.DetectFrom(lookup)
	if !rt.InContainer || !rt.MateEnabled {
		return
	}
	boot, cancel := context.WithTimeout(ctx, standupBootRead)
	defer cancel()
	client, err := platform.NewProjectClient(boot, lookup(hq.EnvKey), mate.ResolveAPIHost(lookup("ZCP_API_HOST")), rt.ProjectID)
	p := matePreview{client: client, unread: err, projectID: rt.ProjectID, stateDir: stateDir, statusPath: statusPath, log: log}
	go p.follow(ctx, p.publish(boot, nil, nil))
}
