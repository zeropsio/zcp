package tools

import (
	"context"
	"fmt"
	"slices"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// KeepMatePreviews runs the preview pass (docs/spec-mate.md §2.8e) on each
// read of the Mate's state ShareMateState hands it: the service's start, each
// link opening and each delivery the state file names. It runs on no clock.
// The dev copies of an ended change are released by the dev git observer on
// the same read (KeepMateDevGit, DP-34).
func KeepMatePreviews(ctx context.Context, env func() func(string) string, stateRead <-chan hq.MateRead, log func(string)) {
	rt := runtime.DetectFrom(env())
	if !rt.InContainer || !rt.MateEnabled {
		return
	}
	deps := liveDevGitDeps(env, log)
	for {
		select {
		case <-ctx.Done():
			return
		case read, open := <-stateRead:
			if !open {
				return
			}
			if d, ok := deps(ctx); ok {
				for _, line := range previewPass(ctx, d, read) {
					log("preview pass: " + line)
				}
				publishMateRuns(ctx, d.client, d.rt.ProjectID, d.stateDir, d.rt)
			}
		}
	}
}

// previewFate is what the preview pass does with one of the change's
// previews.
type previewFate uint8

const (
	previewKeep previewFate = iota
	previewStop
	previewDelete
)

// previewFateOf decides a marked service's fate from HQ's state: kept while
// a build of its change is queued or running (that run holds it), or while
// its change is open with `previews: "run"`; stopped while it is open with
// `previews: "stop"`; deleted once its change is merged or closed, or not
// listed though its repository's changes were read whole. A read HQ did not
// answer decides nothing.
func previewFateOf(read hq.MateRead, repo string, number int, live bool) previewFate {
	if _, heard := read.Heard(); !heard {
		return previewKeep
	}
	builds, known := read.PreviewBuilds()
	if !known || slices.ContainsFunc(builds, func(b hq.PreviewBuild) bool {
		return b.Repo == repo && b.Number == number && (b.State == hq.PreviewBuildQueued || b.State == hq.PreviewBuildBuilding)
	}) {
		return previewKeep
	}
	changes, whole := read.Changes(repo)
	i := slices.IndexFunc(changes, func(c hq.MateChange) bool { return c.Repo == repo && c.Number == number })
	switch {
	case i < 0 && whole:
		return previewDelete
	case i < 0:
		return previewKeep
	case changes[i].Settled():
		return previewDelete
	case changes[i].Previews == hq.PreviewsStop && live:
		return previewStop
	}
	return previewKeep
}

// previewPass makes the project match one read of the Mate's state: each
// main's preview runs its repository's main, and each change's preview is
// kept, stopped or deleted as previewFateOf decides. It answers what it
// could not do.
func previewPass(ctx context.Context, d devGitDeps, read hq.MateRead) []string {
	app, known := read.App()
	if _, heard := read.Heard(); !heard || !known || app == nil {
		return nil
	}
	services, err := ops.ListProjectServicesDirect(ctx, d.client, d.rt.ProjectID)
	if err != nil {
		return []string{fmt.Sprintf("could not read the project's services: %v", err)}
	}
	var lines []string
	lines = append(lines, keepMainsOnMain(ctx, d, read, *app, services)...)
	previews, err := ops.ReadPreviewServices(ctx, d.client, services)
	if err != nil {
		return append(lines, fmt.Sprintf("could not read which services are previews: %v", err))
	}
	for _, preview := range previews {
		svc, mark := preview.Service, preview.Mark
		switch previewFateOf(read, mark.Repo, mark.Number, svc.IsLive()) {
		case previewStop:
			if _, err := d.client.StopService(ctx, svc.ID); err != nil {
				lines = append(lines, fmt.Sprintf("could not stop %s: %v", svc.Name, err))
			}
		case previewDelete:
			if _, err := d.client.DeleteService(ctx, svc.ID); err != nil {
				lines = append(lines, fmt.Sprintf("could not delete %s: %v", svc.Name, err))
				continue
			}
			_ = ops.RecordPreview(ctx, d.stateDir, svc.ID, nil)
		case previewKeep:
		}
	}
	return lines
}

// keepMainsOnMain commit-deploys each born main's preview whose active version
// was not built from its repository's main, whatever deploy named it, and
// that builds or failed on no version of it (B-1's deploy, never built twice).
// A stage with no build yet is the stand-up's to birth, and one whose active
// version's name zcp cannot read is left as it is.
func keepMainsOnMain(ctx context.Context, d devGitDeps, read hq.MateRead, app string, services []platform.ServiceStack) []string {
	metas, err := workflow.ListServiceMetas(d.stateDir)
	if err != nil {
		return []string{fmt.Sprintf("could not read the stage records: %v", err)}
	}
	var lines []string
	source := ops.NewHQDeploySource(d.httpClient, hqIdentity(d.rt))
	for _, meta := range metas {
		if meta == nil || meta.HQ == nil || meta.HQ.AppID != app || !hasPreviewBuilds(meta.HQ.Repo) {
			continue
		}
		main := previewMain(read, meta.HQ.Repo)
		for _, stage := range meta.Stages {
			i := slices.IndexFunc(services, func(svc platform.ServiceStack) bool { return svc.Name == stage.Hostname })
			if main == "" || stage.SetupName == "" || i < 0 || !services[i].HasDeployedCode() {
				continue
			}
			runs, known := stageRunsCommit(ctx, d, &services[i], main)
			if !known {
				lines = append(lines, fmt.Sprintf("could not tell which commit %s runs; it is left as it is", stage.Hostname))
				continue
			}
			if runs {
				continue
			}
			if _, found, err := reviewReadStageVersion(ctx, d, services[i].ID, main); err != nil || found.seen != seenAbsent {
				continue
			}
			if err := ops.PrepareDeploy(ctx, d.client, d.rt.ProjectID, &services[i], true); err != nil {
				lines = append(lines, fmt.Sprintf("could not prepare %s for main: %v", stage.Hostname, err))
				continue
			}
			if _, err := ops.CommitDeploy(ctx, d.client, source, ops.CommitDeployRequest{
				ServiceID: services[i].ID, Hostname: stage.Hostname, Setup: stage.SetupName,
				Repository: app + "/" + meta.HQ.Repo, Commit: main,
			}); err != nil {
				lines = append(lines, fmt.Sprintf("could not deploy main to %s: %v", stage.Hostname, err))
			}
		}
	}
	return lines
}

// stageRunsCommit reports whether svc's active version was built from commit
// (topology.VersionBuiltFrom), and whether its name could be read: the direct
// read names no version, and the name search can lag a new one.
func stageRunsCommit(ctx context.Context, d devGitDeps, svc *platform.ServiceStack, commit string) (runs, known bool) {
	if svc.ActiveAppVersion == nil {
		return false, true
	}
	names, err := d.client.ListServiceAppVersionNames(ctx, d.rt.ProjectID, svc.ID)
	name, named := names[svc.ActiveAppVersion.ID]
	if err != nil || !named {
		return false, false
	}
	return topology.VersionBuiltFrom(name, commit), true
}
