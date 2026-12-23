package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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

// readMains is each repository read names a commit of for its main's
// preview, with that commit (MateRepo.Stage): its main unless its Mate holds
// its stage.
func readMains(read hq.MateRead) (map[string]string, error) {
	repos, err := read.Repos()
	if err != nil {
		return nil, err
	}
	mains := make(map[string]string, len(repos))
	for _, repo := range repos {
		if stage := repo.Stage(); stage != "" {
			mains[repo.Name] = stage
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
// clock. It works each wake a read carries that its record in the state
// directory does not name worked (wakesWorked). Beside it, never at the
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

// keepMatePreviews runs the preview pass on each read from stateRead and
// the sweep on each tick, until ctx ends or stateRead closes; beside them it
// brings main's previews to each read's mains (keepMainsBeside), so no
// read's stops, deletes and wakes wait for a stage's deploy. A tick while
// the state file carries neither `wake` nor `turn`, or without a platform
// client, sweeps nothing and says so.
func keepMatePreviews(ctx context.Context, deps func(context.Context) (devGitDeps, bool), stateRead <-chan hq.MateRead,
	mains *PreviewMains, ticks <-chan time.Time, log func(string)) {
	mainReads := make(chan hq.MateRead, 1)
	beside := make(chan struct{})
	go func() {
		defer close(beside)
		keepMainsBeside(ctx, deps, mainReads, mains, log)
	}()
	defer func() {
		close(mainReads)
		<-beside
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case read, open := <-stateRead:
			if !open {
				return
			}
			if d, ok := deps(ctx); ok {
				// No serve may run on the Mate for hours, and a closed address is public until its undo.
				(&HandedCalls{StateDir: d.stateDir, ProjectID: d.rt.ProjectID, Finishers: map[string]Finisher{
					keptSwitchOn: switchOnFinisher(d.client, d.rt.ProjectID, d.stateDir)}}).TakeUp(ctx)
				published := func() { publishMateRuns(ctx, d.client, d.rt.ProjectID, d.stateDir, d.rt) }
				worked := readWakesWorked(d.stateDir)
				lines, done := previewPass(ctx, d, read, worked.due(read.Wakes()), published)
				for _, wake := range done {
					lines = append(lines, wake.line)
				}
				if err := worked.record(d.stateDir, read.Wakes(), done); err != nil {
					lines = append(lines, err.Error())
				}
				for _, line := range lines {
					log("preview pass: " + line)
				}
				published()
			} else if len(read.Wakes()) > 0 {
				log("preview pass: the state file's wakes wait: zcp has no platform client for the Mate yet")
			}
			// The newest read waits for main's previews: one an older read left waiting is passed by.
			select {
			case mainReads <- read:
			default:
				select {
				case <-mainReads:
				default:
				}
				mainReads <- read
			}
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
	case change == nil:
		return previewDelete
	case change.Settled():
		// A merged change's previews answer the merge until main's
		// previews of its repositories run it, all of them together: a
		// web preview built against its API preview keeps it (DP-34).
		if _, wait := mergedMainWaits(read, change, time.Now()); wait {
			return previewKeep
		}
		return previewDelete
	case change.Previews == hq.PreviewsStop && live:
		return previewStop
	}
	return previewKeep
}

// previewProcesses asks act (verb) of every service at once, calls asked
// (when set) once every ask returned, and waits for the processes to end.
// It answers what it could not do, and, by service id, why each service
// whose verb did not finish did not: its ask refused, or its process (named
// by id) failed, canceled or not seen to end.
func previewProcesses(ctx context.Context, d devGitDeps, services []platform.ServiceStack, verb string,
	act func(context.Context, string) (*platform.Process, error), asked func()) (lines []string, unfinished map[string]string) {
	unfinished = map[string]string{}
	var (
		mu    sync.Mutex
		group sync.WaitGroup
	)
	say := func(id, line string) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, line)
		unfinished[id] = line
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
				say(svc.ID, fmt.Sprintf("could not see %s's %s end (process %s): %v", svc.Name, verb, process.ID, err))
			case outcome != ops.ProcessFinished:
				say(svc.ID, fmt.Sprintf("%s's %s %s (process %s)", svc.Name, verb, outcome, process.ID))
			}
		})
	}
	group.Wait()
	slices.Sort(lines)
	return lines, unfinished
}

// previewPass makes the project match one read of the Mate's state: each
// change's preview is kept, stopped or deleted as previewFateOf decides, and
// each of wakes worked by read (wakePreviews). Once those stops and
// deletes ended and the starts were asked, what runs is written (published),
// again when the starts ended, before each main's preview is brought to its
// repository's main, whose upload can take minutes. It answers what it could
// not do, and what it did with each wake.
func previewPass(ctx context.Context, d devGitDeps, read hq.MateRead, wakes []hq.MateWake, published func()) ([]string, []wakeDone) {
	app, err := read.App()
	if err != nil {
		return []string{fmt.Sprintf("kept every preview as it is: %v", err)}, wakesNotStarted(wakes, err.Error())
	}
	if app == nil {
		return nil, wakesNotStarted(wakes, "the Mate has no application")
	}
	services, err := ops.ListProjectServicesDirect(ctx, d.client, d.rt.ProjectID)
	if err != nil {
		return []string{fmt.Sprintf("could not read the project's services: %v", err)}, wakesNotStarted(wakes, "the project's services could not be read")
	}
	var lines []string
	var done []wakeDone
	previews, previewsErr := ops.ReadPreviewServices(ctx, d.client, services)
	if previewsErr != nil {
		lines = append(lines, fmt.Sprintf("could not read which services are previews: %v", previewsErr))
		done = wakesNotStarted(wakes, "which services are previews could not be read")
	}
	// The agent's stage check is gone: a service an earlier zcp left for one
	// is deleted by the next pass (docs/spec-mate.md §2.8e).
	lines = append(lines, ops.DeleteStageCheckLeftovers(ctx, d.client, services)...)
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
		var woke bool
		done, woke = wakePreviews(ctx, d, read, wakes, *app, previews, published)
		acted = acted || woke
	}
	if acted {
		published()
	}
	return lines, done
}

// keepMainsBeside brings main's previews to the mains of each read from
// reads, the newest waiting, and records each read's end in mains once the
// deploys it started or found running ended: a Preview build after a merge
// is taken only then (B1). It runs beside the preview pass, so a merged
// change's previews are deleted at its end while the stage still builds.
// It publishes the runs only after a read whose deploys it started or
// followed: a read that finds each on main changed nothing.
func keepMainsBeside(ctx context.Context, deps func(context.Context) (devGitDeps, bool), reads <-chan hq.MateRead,
	mains *PreviewMains, log func(string)) {
	var values tierValues
	for read := range reads {
		if d, ok := deps(ctx); ok {
			lines, deployed := previewMainsPass(ctx, d, read, &values)
			for _, line := range lines {
				log("preview pass: " + line)
			}
			// What its deploys left: the keeper publishes on Zerops's pushes, but it runs only
			// where Zerops answered at boot.
			if deployed {
				publishMateRuns(ctx, d.client, d.rt.ProjectID, d.stateDir, d.rt)
			}
		}
		mains.finish(read)
	}
}

// previewMainsPass brings each main's preview to the main read names
// (keepMainsOnMain), and says whether it started or followed a deploy; a read
// without the application or the project's services brings none. The variables
// the recipe's main declares come first (values): while one could not be
// added, main's code is deployed nowhere here.
func previewMainsPass(ctx context.Context, d devGitDeps, read hq.MateRead, values *tierValues) ([]string, bool) {
	app, err := read.App()
	if err != nil || app == nil {
		return nil, false
	}
	services, err := ops.ListProjectServicesDirect(ctx, d.client, d.rt.ProjectID)
	if err != nil {
		return []string{fmt.Sprintf("could not read the project's services for main's previews: %v", err)}, false
	}
	gained, added, err := values.bring(ctx, d, read, services)
	if err != nil {
		return append(added, fmt.Sprintf("main is not deployed to its previews yet: could not add the services and variables the application's recipe declares: %v", err)), false
	}
	lines, deployed := keepMainsOnMain(ctx, d, read, *app, services, gained)
	return append(added, lines...), deployed
}

// keepMainsOnMain commit-deploys each born main's preview whose active version
// was not built from its repository's main, whatever deploy named it, and
// that builds or failed on no version of it (B-1's deploy, never built twice),
// and waits for those deploys to end, and for each build of main it finds
// running (one a stopped zcp started), so the pass ends with main running.
// The stages are worked at once, at most buildsAtOnce of them from their
// checks to their deploy's end; what it could not do is answered in the
// stages' order, every deploy's own answer before any wait's.
// A stage with no build yet is the stand-up's to birth, and one whose active
// version's name zcp cannot read is left as it is. It says whether it started
// or followed a deploy. One that runs main already and gained a variable is
// restarted for it.
func keepMainsOnMain(ctx context.Context, d devGitDeps, read hq.MateRead, app string, services []platform.ServiceStack, gained map[string]bool) ([]string, bool) {
	metas, err := workflow.ListServiceMetas(d.stateDir)
	if err != nil {
		return []string{fmt.Sprintf("could not read the stage records: %v", err)}, false
	}
	source := ops.NewHQDeploySource(d.httpClient, hqIdentity(d.rt))
	var stages []mainStage
	for _, meta := range metas {
		if meta == nil || meta.HQ == nil || meta.HQ.AppID != app || !hasPreviewBuilds(meta.HQ.Repo) {
			continue
		}
		main := previewStage(read, meta.HQ.Repo)
		for _, stage := range meta.Stages {
			i := slices.IndexFunc(services, func(svc platform.ServiceStack) bool { return svc.Name == stage.Hostname })
			if main == "" || stage.SetupName == "" || i < 0 || !services[i].HasDeployedCode() {
				continue
			}
			stages = append(stages, mainStage{svc: &services[i], setup: stage.SetupName, repo: meta.HQ.Repo, main: main, gained: gained[stage.Hostname]})
		}
	}
	deployed, waited := make([]string, len(stages)), make([]string, len(stages))
	var followed atomic.Bool
	slots := make(chan struct{}, buildsAtOnce)
	var group sync.WaitGroup
	for n, stage := range stages {
		group.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			var deploys bool
			deployed[n], waited[n], deploys = stage.keepOnMain(ctx, d, source, app)
			if deploys {
				followed.Store(true)
			}
		})
	}
	group.Wait()
	var lines []string
	for _, line := range slices.Concat(deployed, waited) {
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines, followed.Load()
}

// mainStage is a born main's preview the pass checks against its
// repository's main.
type mainStage struct {
	svc               *platform.ServiceStack
	setup, repo, main string
	// gained is whether it has a variable since this pass began.
	gained bool
}

// keepOnMain commit-deploys main to the stage when it runs and builds no
// version of it, and waits for that deploy to end, or for the build of main
// it finds running. It answers what it could not do: deployed for the check
// and the deploy, waited for the wait; and whether it started or followed one.
func (s mainStage) keepOnMain(ctx context.Context, d devGitDeps, source ops.DeploySource, app string) (deployed, waited string, deploys bool) {
	hostname := s.svc.Name
	running, err := runningVersionName(ctx, d, s.svc)
	if err != nil {
		return fmt.Sprintf("could not tell which commit %s runs; it is left as it is: %v", hostname, err), "", false
	}
	if topology.VersionBuiltFrom(running, s.main) {
		if s.gained {
			if line := s.restartGained(ctx, d); line != "" {
				return line, "", false
			}
		}
		// A stage the stand-up made without an address, already on main,
		// gets it here rather than at main's next move.
		if !s.svc.SubdomainAccess && !mainNeedsNoAddress(d.stateDir, s.svc) {
			return s.open(ctx, d), "", false
		}
		return "", "", false
	}
	_, found, err := reviewReadStageVersion(ctx, d, s.svc.ID, s.main)
	switch {
	case err != nil:
		return "", "", false
	case found.seen == seenLive:
		// A build of main this pass did not start, one a stopped zcp left running, is followed to its
		// end as its own: never built again, and the pass still ends with main running.
		return "", s.waitMain(ctx, d, found.process), true
	case found.seen != seenAbsent:
		return "", "", false
	}
	if err := ops.PrepareDeploy(ctx, d.client, d.rt.ProjectID, s.svc, true); err != nil {
		return fmt.Sprintf("could not prepare %s for main: %v", hostname, err), "", false
	}
	if _, err := recordMainsPublicAccess(ctx, d.client, d.rt.ProjectID, d.stateDir, hostname); err != nil {
		return fmt.Sprintf("did not deploy main to %s: %v", hostname, err), "", false
	}
	result, err := ops.CommitDeploy(ctx, d.client, source, ops.CommitDeployRequest{
		ServiceID: s.svc.ID, Hostname: hostname, Setup: s.setup,
		Repository: app + "/" + s.repo, Commit: s.main,
	})
	if err != nil {
		return fmt.Sprintf("could not deploy main to %s: %v", hostname, err), "", false
	}
	if result.ProcessID == "" {
		return "", "", true
	}
	return "", s.waitMain(ctx, d, result.ProcessID), true
}

// waitMain waits for main's deploy process to the stage to end; it answers what it could not see.
func (s mainStage) waitMain(ctx context.Context, d devGitDeps, process string) string {
	outcome, err := waitPreviewProcess(ctx, d.client, process, processUntil, nil)
	switch {
	case err != nil:
		return fmt.Sprintf("could not see main's deploy %s end: %v", process, err)
	case outcome != ops.ProcessFinished:
		return fmt.Sprintf("main's deploy %s to %s %s", process, s.svc.Name, outcome)
	}
	return s.open(ctx, d) // the stage runs main: its address
}

// open is PA-1's hook on the stage once it runs main (openMainsPreview):
// its subdomain switched on once where its public-access intent allows,
// answering what it could not do.
func (s mainStage) open(ctx context.Context, d devGitDeps) string {
	if warnings := openMainsPreview(ctx, d.client, d.httpClient, d.rt.ProjectID, d.stateDir, s.svc.Name); len(warnings) > 0 {
		return fmt.Sprintf("%s runs main; its public address: %s", s.svc.Name, strings.Join(warnings, "; "))
	}
	return ""
}

// runningVersionName is the name of the version svc runs, "" when it runs none.
// svc's own read names it unless a newer version builds or failed to deploy.
func runningVersionName(ctx context.Context, d devGitDeps, svc *platform.ServiceStack) (string, error) {
	switch active := svc.ActiveAppVersion; {
	case active == nil:
		return "", nil
	case active.Name != nil:
		return *active.Name, nil
	}
	processes, err := d.client.GetProjectProcessesDirect(ctx, d.rt.ProjectID)
	if err != nil {
		return "", fmt.Errorf("read builds: %w", err)
	}
	return versionName(ctx, d.client, d.rt.ProjectID, svc.ID, svc.ActiveAppVersion.ID, processes)
}

// versionName is the name of a service's version its own read does not name:
// from the build process, while Zerops still lists it, else from the name
// search, the only read that has it then. The search's delay harms nobody: a
// version whose build is no longer listed was named long before, and one the
// search does not hold yet is an error, never a version without a name.
func versionName(ctx context.Context, client platform.Client, projectID, serviceID, versionID string, processes []platform.Process) (string, error) {
	if name := ops.BuildVersionNames(processes)[versionID]; name != "" {
		return name, nil
	}
	names, err := client.ListServiceAppVersionNames(ctx, projectID, serviceID)
	if err != nil {
		return "", fmt.Errorf("read version names: %w", err)
	}
	name, ok := names[versionID]
	if !ok {
		return "", fmt.Errorf("version %s is not in the name search yet", versionID)
	}
	return name, nil
}
