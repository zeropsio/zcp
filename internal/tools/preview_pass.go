package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// PreviewMains orders each read's main's previews before its Preview builds'
// takes (docs/spec-mate.md §2.8e): the preview pass records the mains of each
// read it finished, its main's previews' deploys ended, and the Preview build
// observer takes a build only once a finished pass named the mains its own read
// names, so a build after a merge reaches every part it does not touch at the
// moved main.
type PreviewMains struct {
	mu       sync.Mutex
	finished map[string]string
	wake     chan struct{}
}

// NewPreviewMains is the order of one Mate's preview pass and build observer.
func NewPreviewMains() *PreviewMains { return &PreviewMains{wake: make(chan struct{}, 1)} }

// finish records that a pass over read ended and wakes the observer; a read
// whose repositories are unread keeps the mains recorded before.
func (p *PreviewMains) finish(read hq.MateRead) {
	p.mu.Lock()
	if mains, err := readMains(read); err == nil {
		p.finished = mains
	}
	p.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// settled is whether a finished pass brought the main's previews to the mains
// read names; mains it cannot read are not settled.
func (p *PreviewMains) settled(read hq.MateRead) bool {
	mains, err := readMains(read)
	if err != nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return mainsSettled(mains, p.finished)
}

// readMains is each repository read names a main of, with that main.
func readMains(read hq.MateRead) (map[string]string, error) {
	repos, err := read.Repos()
	if err != nil {
		return nil, err
	}
	mains := make(map[string]string, len(repos))
	for _, repo := range repos {
		if repo.MainHead != nil {
			mains[repo.Name] = *repo.MainHead
		}
	}
	return mains, nil
}

// mainsSettled is whether every repository's main in wanted is the one a
// finished pass brought its main's preview to.
func mainsSettled(wanted, finished map[string]string) bool {
	for repo, main := range wanted {
		if finished[repo] != main {
			return false
		}
	}
	return true
}

// KeepMatePreviews runs the preview pass (docs/spec-mate.md §2.8e) on each
// read of the Mate's state ShareMateState hands it: the service's start, each
// link opening and each delivery the state file names. The pass runs on no
// clock. It works each wake the state file names once while the service
// runs, the ones standing at its start included. Beside it, never at the
// same time, the sweep looks at every :00 and :30 UTC (sweepTicks) while the
// state file carries `wake` or `turn`, and puts unused previews and dev pools
// to sleep (Sleep and wake, §2.8f). The dev
// copies of an ended change are released by the dev git observer on the same
// read (KeepMateDevGit, DP-34). Each pass's end, whatever it could do, is
// recorded in mains.
func KeepMatePreviews(ctx context.Context, env func() func(string) string, stateRead <-chan hq.MateRead, mains *PreviewMains, log func(string)) {
	rt := runtime.DetectFrom(env())
	if !rt.InContainer || !rt.MateEnabled {
		return
	}
	keepMatePreviews(ctx, liveDevGitDeps(env, log), stateRead, mains, sweepTicks(ctx), log)
}

// keepMatePreviews runs the preview pass on each read from stateRead,
// recording each pass's end in mains, and the sweep on each tick, until ctx
// ends or stateRead closes. A tick while the state file carries neither
// `wake` nor `turn`, or without a platform client, sweeps nothing and says
// so.
func keepMatePreviews(ctx context.Context, deps func(context.Context) (devGitDeps, bool), stateRead <-chan hq.MateRead,
	mains *PreviewMains, ticks <-chan time.Time, log func(string)) {
	worked, tries := map[string]bool{}, map[string]int{}
	for {
		select {
		case <-ctx.Done():
			return
		case read, open := <-stateRead:
			if !open {
				return
			}
			if d, ok := deps(ctx); ok {
				published := func() { publishMateRuns(ctx, d.client, d.rt.ProjectID, d.stateDir, d.rt) }
				wakes := hqIdentity(d.rt).State.Named().Wakes()
				for _, line := range previewPass(ctx, d, read, wakes, worked, tries, published) {
					log("preview pass: " + line)
				}
				published()
			}
			mains.finish(read)
		case at := <-ticks:
			d, ok := deps(ctx)
			if !ok {
				log("preview sweep: nothing sleeps: zcp has no platform client for the Mate yet")
				continue
			}
			named := hqIdentity(d.rt).State.Named()
			if _, turns := named.Turn(); !named.CarriesWake() && !turns {
				log("preview sweep: nothing sleeps: the Mate's state file carries neither wake nor turn")
				continue
			}
			published := func() { publishMateRuns(ctx, d.client, d.rt.ProjectID, d.stateDir, d.rt) }
			for _, line := range sleepSweep(ctx, d, at, named, published) {
				log("preview sweep: " + line)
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
// a build of its change is queued or running (that run holds it), while a
// Preview build taken here holds it (held, ops.PreviewUnheld), or while
// its change is open with `previews: "run"`; stopped while it is open with
// `previews: "stop"`; deleted once its change is merged or closed, or not
// listed though every repository's changes were read whole: a number names
// one change in its application, whichever repository holds it. A read HQ
// did not answer decides nothing, and a change a patched read does not list
// (hq.MateRead.Patched) is kept: one opened since the read, as like as one
// gone.
func previewFateOf(read hq.MateRead, number int, live, held bool) previewFate {
	if held {
		return previewKeep
	}
	builds, err := read.PreviewBuilds()
	if err != nil || slices.ContainsFunc(builds, func(b hq.PreviewBuild) bool {
		return b.Number == number && (b.State == hq.PreviewBuildQueued || b.State == hq.PreviewBuildBuilding)
	}) {
		return previewKeep
	}
	change, err := read.Change(number)
	switch {
	case err != nil, change == nil && read.Patched():
		return previewKeep
	case change == nil, change.Settled():
		return previewDelete
	case change.Previews == hq.PreviewsStop && live:
		return previewStop
	}
	return previewKeep
}

// previewWakes is what the preview pass wakes for wakes, the wakes the state
// file names: every stopped preview service of each change a wake not yet
// worked names that read lists open with previews running, the Draft of each
// it lists open with previews stopped, by its branch (its open is the dev
// copy, whose pools wake, docs/spec-mate.md §2.8f), and the deliveries it
// works. A wake of any
// other change is worked as nothing. A wake whose change read cannot tell
// is not worked: it waits, said in waits, for a read that names its change.
func previewWakes(read hq.MateRead, wakes []hq.MateWake, worked map[string]bool, previews []ops.PreviewService) (start []platform.ServiceStack, drafts, works, waits []string) {
	for _, wake := range wakes {
		if worked[wake.Delivery] || slices.Contains(works, wake.Delivery) {
			continue
		}
		change, changeErr := read.Change(wake.Number)
		if changeErr != nil {
			waits = append(waits, fmt.Sprintf("the wake of change #%d waits for its change to be read: %v", wake.Number, changeErr))
			continue
		}
		works = append(works, wake.Delivery)
		switch {
		case change == nil || !hq.ChangeIsOpen(change.State):
			continue
		case change.Previews != hq.PreviewsRun:
			if branch := change.Branch; branch != "" && !slices.Contains(drafts, branch) {
				drafts = append(drafts, branch)
			}
			continue
		}
		for _, preview := range previews {
			svc := preview.Service
			if preview.Mark.Number == wake.Number && svc.Status == platform.ServiceStatusStopped &&
				!slices.ContainsFunc(start, func(s platform.ServiceStack) bool { return s.ID == svc.ID }) {
				start = append(start, svc)
			}
		}
	}
	return start, drafts, works, waits
}

// wakeTries is how many passes work a wake whose change's previews did not
// start before the wake is given up as done, and said.
const wakeTries = 3

// previewWakesDone are the deliveries among works whose wake is done, and a
// line for each given up. A wake is not done while a preview of its change is
// among unstarted, whose start did not finish, or reads starting, a start in
// flight whose end no pass has seen: the next pass works it again, counted in
// tries, until wakeTries passes have, when it is done and said.
func previewWakesDone(works []string, wakes []hq.MateWake, previews []ops.PreviewService, unstarted []string, tries map[string]int) (done, lines []string) {
	pending := map[int][]string{}
	for _, preview := range previews {
		svc := preview.Service
		if slices.Contains(unstarted, svc.ID) || svc.Status == "STARTING" || svc.Status == "SERVICE_STARTING" {
			pending[preview.Mark.Number] = append(pending[preview.Mark.Number], svc.Name)
		}
	}
	for _, delivery := range works {
		i := slices.IndexFunc(wakes, func(w hq.MateWake) bool { return w.Delivery == delivery })
		if i >= 0 && len(pending[wakes[i].Number]) > 0 {
			tries[delivery]++
			if tries[delivery] < wakeTries {
				continue
			}
			lines = append(lines, fmt.Sprintf("gave up waking change #%d after %d passes: %s did not start", wakes[i].Number, tries[delivery], strings.Join(pending[wakes[i].Number], ", ")))
		}
		delete(tries, delivery)
		done = append(done, delivery)
	}
	return done, lines
}

// previewProcesses asks act (verb) of every service at once, calls asked
// (when set) once every ask returned, and waits for the processes to end.
// It answers what it could not do, and the ids of the services whose verb
// did not finish: its ask refused, its process failed, canceled or not seen
// to end.
func previewProcesses(ctx context.Context, d devGitDeps, services []platform.ServiceStack, verb string,
	act func(context.Context, string) (*platform.Process, error), asked func()) (lines, unfinished []string) {
	var (
		mu    sync.Mutex
		group sync.WaitGroup
	)
	say := func(id, line string) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, line)
		unfinished = append(unfinished, id)
	}
	processes := make([]*platform.Process, len(services))
	for i, svc := range services {
		group.Go(func() {
			process, err := act(ctx, svc.ID)
			if err != nil {
				say(svc.ID, fmt.Sprintf("could not %s %s: %v", verb, svc.Name, err))
				return
			}
			processes[i] = process
		})
	}
	group.Wait()
	if asked != nil {
		asked()
	}
	for i, process := range processes {
		if process == nil || process.ID == "" {
			continue
		}
		group.Go(func() {
			svc := services[i]
			outcome, err := waitPreviewProcess(ctx, d.client, process.ID, processUntil, nil)
			switch {
			case err != nil:
				say(svc.ID, fmt.Sprintf("could not see %s's %s end: %v", svc.Name, verb, err))
			case outcome != ops.ProcessFinished:
				say(svc.ID, fmt.Sprintf("%s's %s %s", svc.Name, verb, outcome))
			}
		})
	}
	group.Wait()
	slices.Sort(lines)
	return lines, unfinished
}

// previewPass makes the project match one read of the Mate's state: each
// change's preview is kept, stopped or deleted as previewFateOf decides, and
// each change a wake names woken (previewWakes; worked holds the wakes
// worked before, and gains the ones this pass works). Once those stops and
// deletes ended and the starts were asked, what runs is written (published),
// again when the starts ended, before each main's preview is brought to its
// repository's main, whose upload can take minutes. It answers what it could
// not do.
func previewPass(ctx context.Context, d devGitDeps, read hq.MateRead, wakes []hq.MateWake, worked map[string]bool, tries map[string]int, published func()) []string {
	app, err := read.App()
	if err != nil {
		return []string{fmt.Sprintf("kept every preview as it is: %v", err)}
	}
	if app == nil {
		return nil
	}
	services, err := ops.ListProjectServicesDirect(ctx, d.client, d.rt.ProjectID)
	if err != nil {
		return []string{fmt.Sprintf("could not read the project's services: %v", err)}
	}
	var lines []string
	previews, previewsErr := ops.ReadPreviewServices(ctx, d.client, services)
	if previewsErr != nil {
		lines = append(lines, fmt.Sprintf("could not read which services are previews: %v", previewsErr))
	}
	// A stage check whose lease ended is a leftover: the check deletes its
	// service at its end and the release at the lease's, and a pass deletes
	// one both missed (docs/spec-mate.md §2.8e Stage check).
	lines = append(lines, ops.DeleteStageChecks(ctx, d.client, services, func(alias string) bool { return !isLease(d.stateDir, alias) })...)
	acted := false
	for _, preview := range previews {
		svc, mark := preview.Service, preview.Mark
		var (
			process *platform.Process
			err     error
		)
		fate := previewKeep
		if holdErr := ops.PreviewUnheld(d.stateDir, mark.Number, time.Now(), func(held bool) {
			switch fate = previewFateOf(read, mark.Number, svc.IsLive(), held); fate {
			case previewStop:
				process, err = d.client.StopService(ctx, svc.ID)
			case previewDelete:
				process, err = d.client.DeleteService(ctx, svc.ID)
			case previewKeep:
			}
		}); holdErr != nil {
			lines = append(lines, fmt.Sprintf("kept %s: %v", svc.Name, holdErr))
			continue
		}
		switch {
		case fate == previewKeep:
			continue
		case err != nil && fate == previewStop:
			lines = append(lines, fmt.Sprintf("could not stop %s: %v", svc.Name, err))
			continue
		case err != nil:
			lines = append(lines, fmt.Sprintf("could not delete %s: %v", svc.Name, err))
			continue
		case fate == previewDelete:
			_ = ops.RecordPreview(ctx, d.stateDir, svc.ID, nil)
		}
		acted = true
		if process != nil && process.ID != "" {
			outcome, err := waitPreviewProcess(ctx, d.client, process.ID, processUntil, nil)
			switch {
			case err != nil:
				lines = append(lines, fmt.Sprintf("could not see %s's stop or delete end: %v", svc.Name, err))
			case outcome != ops.ProcessFinished:
				lines = append(lines, fmt.Sprintf("%s's stop or delete %s", svc.Name, outcome))
			}
		}
	}
	// A wake is worked only on marks read whole: one that could not be read
	// may be a service of the woken change.
	if previewsErr == nil {
		start, drafts, works, waits := previewWakes(read, wakes, worked, previews)
		lines = append(lines, waits...)
		var unstarted []string
		if len(start) > 0 {
			var said []string
			said, unstarted = previewProcesses(ctx, d, start, "start", d.client.StartService, published)
			lines = append(lines, said...)
		}
		var pools []string
		for _, branch := range drafts {
			held, err := ops.LeasePoolsOfDraft(d.stateDir, *app, branch)
			if err != nil {
				lines = append(lines, fmt.Sprintf("could not read which pools hold %s: %v", branch, err))
				continue
			}
			for _, pool := range held {
				if !slices.Contains(pools, pool) {
					pools = append(pools, pool)
				}
			}
		}
		if len(pools) > 0 {
			lines = append(lines, ops.WakePools(ctx, d.leaseDeps(), pools)...)
		}
		acted = acted || len(start) > 0 || len(pools) > 0
		done, gaveUp := previewWakesDone(works, wakes, previews, unstarted, tries)
		lines = append(lines, gaveUp...)
		for _, id := range done {
			worked[id] = true
		}
	}
	if acted {
		published()
	}
	return append(lines, keepMainsOnMain(ctx, d, read, *app, services)...)
}

// keepMainsOnMain commit-deploys each born main's preview whose active version
// was not built from its repository's main, whatever deploy named it, and
// that builds or failed on no version of it (B-1's deploy, never built twice),
// and waits for those deploys to end, so the pass ends with main running.
// The stages are worked at once, at most buildsAtOnce of them from their
// checks to their deploy's end; what it could not do is answered in the
// stages' order, every deploy's own answer before any wait's.
// A stage with no build yet is the stand-up's to birth, and one whose active
// version's name zcp cannot read is left as it is.
func keepMainsOnMain(ctx context.Context, d devGitDeps, read hq.MateRead, app string, services []platform.ServiceStack) []string {
	metas, err := workflow.ListServiceMetas(d.stateDir)
	if err != nil {
		return []string{fmt.Sprintf("could not read the stage records: %v", err)}
	}
	source := ops.NewHQDeploySource(d.httpClient, hqIdentity(d.rt))
	var stages []mainStage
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
			stages = append(stages, mainStage{svc: &services[i], setup: stage.SetupName, repo: meta.HQ.Repo, main: main})
		}
	}
	deployed, waited := make([]string, len(stages)), make([]string, len(stages))
	slots := make(chan struct{}, buildsAtOnce)
	var group sync.WaitGroup
	for n, stage := range stages {
		group.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			deployed[n], waited[n] = stage.keepOnMain(ctx, d, source, app)
		})
	}
	group.Wait()
	var lines []string
	for _, line := range slices.Concat(deployed, waited) {
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// mainStage is a born main's preview the pass checks against its
// repository's main.
type mainStage struct {
	svc               *platform.ServiceStack
	setup, repo, main string
}

// keepOnMain commit-deploys main to the stage when it runs and builds no
// version of it, and waits for that deploy to end. It answers what it could
// not do: deployed for the check and the deploy, waited for the wait.
func (s mainStage) keepOnMain(ctx context.Context, d devGitDeps, source ops.DeploySource, app string) (deployed, waited string) {
	hostname := s.svc.Name
	runs, known := stageRunsCommit(ctx, d, s.svc, s.main)
	if !known {
		return fmt.Sprintf("could not tell which commit %s runs; it is left as it is", hostname), ""
	}
	if runs {
		return "", ""
	}
	if _, found, err := reviewReadStageVersion(ctx, d, s.svc.ID, s.main); err != nil || found.seen != seenAbsent {
		return "", ""
	}
	if err := ops.PrepareDeploy(ctx, d.client, d.rt.ProjectID, s.svc, true); err != nil {
		return fmt.Sprintf("could not prepare %s for main: %v", hostname, err), ""
	}
	result, err := ops.CommitDeploy(ctx, d.client, source, ops.CommitDeployRequest{
		ServiceID: s.svc.ID, Hostname: hostname, Setup: s.setup,
		Repository: app + "/" + s.repo, Commit: s.main,
	})
	if err != nil {
		return fmt.Sprintf("could not deploy main to %s: %v", hostname, err), ""
	}
	if result.ProcessID == "" {
		return "", ""
	}
	outcome, err := waitPreviewProcess(ctx, d.client, result.ProcessID, processUntil, nil)
	switch {
	case err != nil:
		return "", fmt.Sprintf("could not see main's deploy %s end: %v", result.ProcessID, err)
	case outcome != ops.ProcessFinished:
		return "", fmt.Sprintf("main's deploy %s to %s %s", result.ProcessID, hostname, outcome)
	}
	return "", ""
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
