package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/platform/watch"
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
	standup  chan<- struct{}
	pushes   watch.Pushes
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
// read of the Mate's state ShareMateState hands it: the service's start
// and each delivery the state file names. The pass runs on no
// clock but one: what Zerops or HQ left unanswered about main's previews is
// asked again (keepMainsBeside). It works each wake a read carries that its
// record in the state directory does not name worked (wakesWorked). Beside it,
// never at the same time, the sweep looks at every :00 and :30 UTC (sweepTicks)
// while the state file carries `wake` or `turn`, and puts unused previews and
// dev pools to sleep (Sleep and wake, §2.8f). The dev
// copies of an ended change are released by the dev git observer on the same
// read (KeepMateDevGit, DP-34). Each pass's end, whatever it could do, is
// recorded in mains.
func KeepMatePreviews(ctx context.Context, env func() func(string) string, stateRead <-chan hq.MateRead, mains *PreviewMains, standup chan<- struct{}, log func(string)) {
	rt := runtime.DetectFrom(env())
	if !rt.InContainer || !rt.MateEnabled {
		return
	}
	apiHost := mate.ResolveAPIHost(env()("ZCP_API_HOST"))
	key := func() string { return env()(hq.EnvKey) }
	mains.pushes = watch.ProjectPushes(apiHost, key, platform.ProjectOrg(apiHost, key, rt.ProjectID))
	mains.standup = standup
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

// previewFateOf selects the pass's action from HQ's answer. A patched read can omit a newly opened change.
// A preview of another application than the read's ends: the Mate has moved.
func previewFateOf(read hq.MateRead, mark topology.PreviewMark, live bool) previewFate {
	if app, err := read.App(); err == nil && app != nil && mark.Elsewhere(*app) {
		return previewDelete
	}
	number := mark.Number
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

type previewRequest struct {
	number  int
	service platform.ServiceStack
	process *platform.Process
	err     error
}

// A build can take a hold after either the pass or the sweep reads HQ.
// Keep the lock through every request so the build sees any stop or delete that went first.
func askPreviewChanges(ctx context.Context, d devGitDeps, fate previewFate, requests []previewRequest) ([]previewRequest, error) {
	if len(requests) == 0 {
		return nil, nil
	}
	var asked []previewRequest
	err := ops.PreviewUnheld(d.stateDir, time.Now(), func(held map[int]bool) {
		asked = slices.DeleteFunc(requests, func(r previewRequest) bool { return held[r.number] })
		switch fate {
		case previewStop:
			askPreviewProcesses(ctx, asked, d.client.StopService)
		case previewDelete:
			askPreviewProcesses(ctx, asked, d.client.DeleteService)
		case previewKeep:
			asked = nil
		}
	})
	return asked, err
}

func askPreviewProcesses(ctx context.Context, requests []previewRequest, act func(context.Context, string) (*platform.Process, error)) {
	var group sync.WaitGroup
	for i := range requests {
		group.Go(func() {
			r := &requests[i]
			r.process, r.err = act(ctx, r.service.ID)
		})
	}
	group.Wait()
}

// previewProcesses asks act (verb) of every service at once, calls asked
// (when set) once every ask returned, and waits for the processes to end.
// It answers what it could not do, and, by service id, why each service
// whose verb did not finish did not: its ask refused, or its process (named
// by id) failed, canceled or not seen to end.
func previewProcesses(ctx context.Context, d devGitDeps, services []platform.ServiceStack, verb string,
	act func(context.Context, string) (*platform.Process, error), asked func()) (lines []string, unfinished map[string]string) {
	requests := make([]previewRequest, len(services))
	for i, svc := range services {
		requests[i].service = svc
	}
	askPreviewProcesses(ctx, requests, act)
	if asked != nil {
		asked()
	}
	return waitPreviewProcesses(ctx, d, requests, verb)
}

func waitPreviewProcesses(ctx context.Context, d devGitDeps, requests []previewRequest, verb string) (lines []string, unfinished map[string]string) {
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
	for _, r := range requests {
		svc, process := r.service, r.process
		if r.err != nil {
			say(svc.ID, fmt.Sprintf("could not %s %s: %v", verb, svc.Name, r.err))
			continue
		}
		if process == nil || process.ID == "" {
			continue
		}
		group.Go(func() {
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
		fate := previewFateOf(read, mark, svc.IsLive())
		asked, holdErr := askPreviewChanges(ctx, d, fate, []previewRequest{{number: mark.Number, service: svc}})
		if holdErr != nil {
			lines = append(lines, fmt.Sprintf("kept %s: %v", svc.Name, holdErr))
			continue
		}
		if len(asked) == 0 {
			continue
		}
		process, err := asked[0].process, asked[0].err
		switch {
		case err != nil && fate == previewStop:
			lines = append(lines, fmt.Sprintf("could not stop %s: %v", svc.Name, err))
			continue
		case err != nil:
			lines = append(lines, fmt.Sprintf("could not delete %s: %v", svc.Name, err))
			continue
		case fate == previewDelete:
			_ = ops.RecordPreview(ctx, d.stateDir, svc.ID, nil)
			_ = ops.ForgetVersionPages(ctx, d.stateDir, svc.ID)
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

// mainsAskedFor is how long a main Zerops itself fails is built again in one
// read: each try holds a whole build, and Preview builds wait for all of them.
const mainsAskedFor = 30 * time.Minute

// keepMainsBeside brings main's previews to the mains of each read from
// reads, the newest waiting, and records each read's end in mains once the
// deploys it started or found running ended: a Preview build after a merge
// is taken only then (B1). It runs beside the preview pass, so a merged
// change's previews are deleted at its end while the stage still builds.
// What Zerops or HQ did not answer is asked again (reviewRetryDelay), and the
// read's end waits for it; a read that names other mains takes its place at
// once. After the last try the read ends all the same, and the log says so.
// It publishes the runs only after a pass that started or followed a deploy:
// one that finds each on main changed nothing.
func keepMainsBeside(ctx context.Context, deps func(context.Context) (devGitDeps, bool), reads <-chan hq.MateRead,
	mains *PreviewMains, log func(string)) {
	var (
		values  tierValues
		read    hq.MateRead
		done    []string
		tries   int
		began   time.Time
		again   <-chan time.Time
		pushes  <-chan struct{}
		stop    context.CancelFunc
		waiting []string
		refresh bool
	)
	defer func() {
		if stop != nil {
			stop()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case next, open := <-reads:
			if !open {
				return
			}
			if again != nil {
				wanted, err := readMains(next)
				if err != nil {
					continue
				}
				if asked, _ := readMains(read); maps.Equal(wanted, asked) {
					read = next
					continue
				}
			}
			read, done, tries, began = next, nil, 0, time.Now()
			refresh = false
		case <-again:
		case _, open := <-pushes:
			if !open {
				stop()
				stop, pushes = nil, nil
				continue
			}
			if d, ok := deps(ctx); ok {
				live, err := ops.ListProjectServicesDirect(ctx, d.client, d.rt.ProjectID)
				if err == nil && slices.Equal(waiting, tierServiceNames(live)) {
					continue
				}
			}
			done, tries, began = nil, 0, time.Now()
		}
		again = nil
		end := mainsEnd{unread: []string{"zcp has no platform client for the Mate yet"}}
		if d, ok := deps(ctx); ok {
			if refresh {
				fresh := hqIdentity(d.rt).ReadMate(hq.MatePartApp, hq.MatePartRepos)
				if err := fresh.Err(); err != nil {
					end = mainsEnd{unread: []string{err.Error()}, refresh: true}
				} else {
					read, done, refresh = fresh, nil, false
				}
			}
			if !refresh {
				end = previewMainsPass(ctx, d, read, &values, done)
			}
			refresh = end.refresh
			// What its deploys left: the keeper publishes on Zerops's pushes, but it runs only
			// where Zerops answered at boot.
			if end.followed {
				publishMateRuns(ctx, d.client, d.rt.ProjectID, d.stateDir, d.rt)
			}
		}
		if ctx.Err() != nil {
			return
		}
		for _, line := range end.lines {
			log("preview pass: " + line)
		}
		if unread := strings.Join(end.unread, "; "); unread != "" {
			if delay := reviewRetryDelay(tries); delay > 0 && (!end.zeropsFailed || time.Since(began) < mainsAskedFor) {
				log(fmt.Sprintf("preview pass: %s; zcp asks again in %s", unread, delay))
				done, tries, again = append(done, end.done...), tries+1, time.After(delay)
				continue
			}
			log(fmt.Sprintf("preview pass: %s; zcp asked %d times, so Preview builds no longer wait for main's previews", unread, tries+1))
		}
		if end.standup {
			select {
			case mains.standup <- struct{}{}:
			default:
			}
		}
		waiting = end.waiting
		if waiting != nil && pushes == nil && mains.pushes != nil {
			pushes, stop = mains.watchServices(ctx)
		} else if waiting == nil && stop != nil {
			stop()
			stop, pushes = nil, nil
		}
		mains.finish(read)
	}
}

func (p *PreviewMains) watchServices(ctx context.Context) (<-chan struct{}, context.CancelFunc) {
	watching, cancel := context.WithCancel(ctx)
	return p.pushes(watching), cancel
}

func tierServiceNames(services []platform.ServiceStack) []string {
	names := make([]string, 0, len(services))
	for _, svc := range services {
		names = append(names, svc.Name)
	}
	slices.Sort(names)
	return names
}

// mainsEnd is how one pass over main's previews ended: lines is what it did
// beside its deploys and what it left with the reason, unread what Zerops or
// HQ did not answer, done the stages that run main or were left, left those of
// them that do not run it, and followed whether it started or followed a deploy.
type mainsEnd struct {
	lines, unread, done, left []string
	followed                  bool
	waiting                   []string
	standup                   bool
	refresh                   bool
	zeropsFailed              bool // Zerops itself failed a build of main
}

// failed is the end with what the pass could not do: asked again when err
// is no answer, left otherwise.
func (e mainsEnd) failed(err error) mainsEnd {
	if unanswered(err) {
		e.unread = append(e.unread, err.Error())
		e.zeropsFailed = e.zeropsFailed || errors.Is(err, ops.ErrZeropsFailed)
	} else {
		e.lines = append(e.lines, err.Error())
	}
	return e
}

// unanswered is whether err leaves open what stands at Zerops or HQ, so only
// asking again tells: no answer, a write whose answer was lost, a version
// without its name, a build Zerops itself failed, or zcp's own end. A refusal
// is an answer.
func unanswered(err error) bool {
	if platform.ClassOf(err).WaitedOn() || platform.IsUncertain(err) || errors.Is(err, ops.ErrVersionNotNamed) || errors.Is(err, ops.ErrZeropsFailed) || errors.Is(err, context.Canceled) {
		return true
	}
	var joined interface{ Unwrap() []error }
	return errors.As(err, &joined) && slices.ContainsFunc(joined.Unwrap(), unanswered)
}

// previewMainsPass brings each main's preview to the main read names
// (keepMainsOnMain), the stages of done passed by; a read without the
// application brings none. The variables the recipe's main declares come first
// (values): while one could not be added, main's code is deployed nowhere here.
// One the running version's zerops.yaml still gives comes after main's deploy:
// a stage main runs on restarts with it, and one main failed on, as it may for
// the lack of it, is built once more.
func previewMainsPass(ctx context.Context, d devGitDeps, read hq.MateRead, values *tierValues, done []string) mainsEnd {
	app, err := read.App()
	if err != nil {
		return mainsEnd{}
	}
	if app == nil {
		*values = tierValues{}
		return clearServiceWait(ctx, d)
	}
	services, err := ops.ListProjectServicesDirect(ctx, d.client, d.rt.ProjectID)
	if err != nil {
		return mainsEnd{}.failed(fmt.Errorf("could not read the project's services for main's previews: %w", err))
	}
	gate, err := values.recipe(ctx, d, read, *app)
	if err != nil {
		return mainsEnd{unread: []string{err.Error()}}
	}
	if gate == nil {
		end := clearServiceWait(ctx, d)
		return deployMains(ctx, d, read, *app, services, values, done, end.lines)
	}
	var lines []string
	gate.live = tierLive(services)
	err = gate.check(ctx, values.source, read)
	if len(gate.report.Needs) > 0 {
		values.cleared = false
		values.head = ""
	}
	if err == nil {
		lines, err = gate.create(ctx)
	}
	if err != nil {
		values.mains = ""
		var refusal *hq.RefusedError
		return mainsEnd{lines: lines, unread: []string{err.Error()}, refresh: errors.As(err, &refusal) && refusal.Status == 409}
	}
	if len(gate.waiting) > 0 || len(gate.parts) > 0 {
		pending := slices.Concat(gate.waiting, gate.parts)
		slices.Sort(pending)
		lines = append(lines, "main's preview waits for "+strings.Join(slices.Compact(pending), ", "))
		return mainsEnd{lines: lines, waiting: tierServiceNames(services), standup: gate.permitsPart()}
	}
	if err := gate.waitServices(ctx); err != nil {
		return mainsEnd{lines: lines, unread: []string{err.Error()}}
	}
	for _, host := range gate.report.Needs {
		if svc := gate.live[host]; svc != nil {
			services = append(services, *svc)
		}
	}
	added, err := values.bring(ctx, d, gate, services)
	added = append(lines, added...)
	if err != nil {
		return mainsEnd{lines: added}.failed(fmt.Errorf("main is not deployed to its previews yet: could not add the services and variables the application's recipe declares: %w", err))
	}
	end := deployMains(ctx, d, read, *app, services, values, done, added)
	// A stand-up asks HQ too, in this process or an agent's: its record says HQ still holds an ask.
	asked, err := readServiceWait(d.stateDir)
	if err != nil {
		end.lines = append(end.lines, err.Error())
	}
	if (!values.cleared || asked != nil) && len(end.unread) == 0 {
		// A stage that waited for another service may still need its first build.
		for _, p := range values.source.tier.Pairs {
			if p.DevPool && slices.ContainsFunc(p.Stages, func(st workflow.MateTierRuntime) bool { return !hasBuild(gate.live, st.Hostname) }) {
				end.standup = true
				break
			}
		}
		report := gate.report
		report.Needs = nil
		if _, err := gate.hqc.Services(ctx, report); err != nil {
			end.lines = append(end.lines, "could not clear the service needs: "+err.Error())
			values.mains = ""
		} else if err := forgetServiceWait(d.stateDir); err != nil {
			end.lines = append(end.lines, err.Error())
		} else {
			values.cleared = true
		}
	}
	return end
}

func deployMains(ctx context.Context, d devGitDeps, read hq.MateRead, app string, services []platform.ServiceStack, values *tierValues, done, added []string) mainsEnd {
	end := keepMainsOnMain(ctx, d, read, app, services, done)
	end.lines = append(added, end.lines...)
	if len(values.moved) == 0 {
		return end
	}
	// A variable main moved from its zerops.yaml to the tier is free only once a build of main ended.
	var err error
	if services, err = ops.ListProjectServicesDirect(ctx, d.client, d.rt.ProjectID); err != nil {
		end.done = slices.DeleteFunc(end.done, func(name string) bool {
			_, waits := values.moved[name]
			return waits && slices.Contains(end.left, name)
		})
		return end.failed(fmt.Errorf("could not read the project's services for the variables main moved to the application's recipe: %w", err))
	}
	added, gained, again, err := values.addMoved(ctx, d, services, end.left)
	end.lines = append(end.lines, added...)
	if err != nil {
		end.done = slices.DeleteFunc(end.done, func(name string) bool { return slices.Contains(again, name) })
		end = end.failed(fmt.Errorf("could not add the variables main moved to the application's recipe: %w", err))
	}
	if len(gained) == 0 {
		return end
	}
	var others []string
	for _, svc := range services {
		if !slices.Contains(gained, svc.Name) {
			others = append(others, svc.Name)
		}
	}
	restarted := keepMainsOnMain(ctx, d, read, app, services, others)
	return mainsEnd{lines: append(end.lines, restarted.lines...), unread: append(end.unread, restarted.unread...),
		done:     append(slices.DeleteFunc(end.done, func(name string) bool { return slices.Contains(gained, name) }), restarted.done...),
		followed: end.followed || restarted.followed, zeropsFailed: end.zeropsFailed || restarted.zeropsFailed}
}

// keepMainsOnMain brings each main's preview not in done to its repository's
// main (keepOnMain). The stages are worked at once, at most buildsAtOnce of
// them, and answered in their order. One that ends with an answer is owed no
// restart for what it gained before its look, unless a step to it failed, and is
// looked at again while it gained a variable since (gainedStages).
func keepMainsOnMain(ctx context.Context, d devGitDeps, read hq.MateRead, app string, services []platform.ServiceStack, done []string) mainsEnd {
	metas, err := workflow.ListServiceMetas(d.stateDir)
	if err != nil {
		return mainsEnd{}.failed(fmt.Errorf("could not read the stage records: %w", err))
	}
	source := ops.NewHQDeploySource(d.httpClient, hqIdentity(d.rt))
	if err := migrateGained(d.stateDir); err != nil {
		return mainsEnd{}.failed(err)
	}
	gained := gainedIn(d.stateDir)
	var stages []mainStage
	for _, meta := range metas {
		if meta == nil || meta.HQ == nil || meta.HQ.AppID != app || !hasPreviewBuilds(meta.HQ.Repo) {
			continue
		}
		main := previewStage(read, meta.HQ.Repo)
		for _, stage := range meta.Stages {
			i := slices.IndexFunc(services, func(svc platform.ServiceStack) bool { return svc.Name == stage.Hostname })
			if main == "" || stage.SetupName == "" || i < 0 || slices.Contains(done, stage.Hostname) {
				continue
			}
			stages = append(stages, mainStage{svc: &services[i], setup: stage.SetupName, repo: meta.HQ.Repo, main: main, gained: gained})
		}
	}
	ends := make([]stageEnd, len(stages))
	slots := make(chan struct{}, buildsAtOnce)
	var group sync.WaitGroup
	for n, stage := range stages {
		group.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			for more := true; more; {
				end := stage.keepOnMain(ctx, d, source, app)
				end.followed = end.followed || ends[n].followed
				if ends[n] = end; end.step == mainAskAgain || end.owed {
					return
				}
				err := gained.settle(stage.svc.Name)
				if err == nil {
					more, err = gained.take(stage.svc.Name)
				}
				if err != nil {
					ends[n].step, ends[n].why = mainAskAgain, errors.Join(end.why, err)
					return
				}
			}
		})
	}
	group.Wait()
	var end mainsEnd
	for n, stage := range ends {
		end.followed = end.followed || stage.followed
		if stage.step != mainAskAgain {
			end.done = append(end.done, stages[n].svc.Name)
		}
		if stage.step == mainLeave {
			end.left = append(end.left, stages[n].svc.Name)
		}
		if stage.why != nil {
			end = end.failed(stage.why)
		}
	}
	return end
}

// mainSeen is what the pass saw of a main's preview.
type mainSeen uint8

const (
	mainUnread mainSeen = iota // no answer, or a version without its name
	mainRuns
	mainBuilds
	mainEnded // main's version on it failed, was stopped or gave way to one a person chose
	mainOther // another commit runs, and main was not there since
	mainNone  // no code yet: the stand-up births it
)

// mainStep is what the pass does next with a main's preview.
type mainStep uint8

const (
	mainAskAgain mainStep = iota
	mainKeep
	mainRestart
	mainOpen
	mainFollow
	mainDeploy
	mainLeave
)

// nextMainStep is the one answer to what the pass saw of a main's preview:
// gained is a variable it runs or was built without, addressed an address it
// has or needs not. Main is built again only for a variable it gained since:
// a build of it is followed, and one that ended without going active is left.
func nextMainStep(seen mainSeen, gained, addressed bool) mainStep {
	switch seen {
	case mainRuns:
		switch {
		case gained:
			return mainRestart
		case !addressed:
			return mainOpen
		}
		return mainKeep
	case mainBuilds:
		return mainFollow
	case mainEnded:
		if gained {
			return mainDeploy
		}
		return mainLeave
	case mainOther:
		return mainDeploy
	case mainNone:
		return mainKeep
	case mainUnread:
	}
	return mainAskAgain
}

// mainStage is a main's preview the pass checks against its repository's main.
type mainStage struct {
	svc               *platform.ServiceStack
	setup, repo, main string
	gained            gainedStages
}

// mainLook is one look at a main's preview: what nextMainStep asks, with the
// process that builds main or the version of main that ended.
type mainLook struct {
	seen              mainSeen
	gained, addressed bool
	build             string
	ended             error
}

// stageEnd is how the pass ended with one stage: mainKeep, or mainLeave or
// mainAskAgain with why, and whether it followed a build of main, its own or
// one a stopped zcp started.
type stageEnd struct {
	step     mainStep
	why      error
	followed bool
	owed     bool // it still runs without a variable it gained: the next pass goes on
}

// keepOnMain looks at the stage once and takes each next step (nextMainStep)
// until it runs main, a step is refused or one goes unanswered.
func (s mainStage) keepOnMain(ctx context.Context, d devGitDeps, source ops.DeploySource, app string) (end stageEnd) {
	at, err := s.look(ctx, d)
	for {
		switch {
		case unanswered(err):
			at.seen = mainUnread
		case err != nil:
			end.step, end.why, end.owed = mainLeave, err, at.gained
			return end
		}
		switch step := nextMainStep(at.seen, at.gained, at.addressed); step {
		case mainKeep, mainLeave, mainAskAgain:
			end.step, end.why = step, cmp.Or(err, at.ended)
			return end
		case mainRestart:
			err = s.restart(ctx, d)
			at.gained = err != nil
		case mainOpen:
			at.addressed, err = true, s.open(ctx, d)
		case mainFollow:
			end.followed = true
			if err = s.follow(ctx, d, at.build); err == nil {
				at = mainLook{seen: mainRuns}
			}
		case mainDeploy:
			at.seen = mainBuilds
			at.build, err = s.deploy(ctx, d, source, app)
			at.gained = at.gained && err != nil // this build has every variable it gained: its failure is main's own
		}
	}
}

// look reads what the stage runs and, when that is not main, what became of
// main's version on it, on a stage without code too once it gained a variable:
// its first build may have failed for the lack of it. A stopped stage starts
// with every variable it gained, so a stage that gained one is read again: the
// pass may have listed it before it started. One Zerops reloads or scales keeps
// what it started with.
func (s mainStage) look(ctx context.Context, d devGitDeps) (mainLook, error) {
	gained, err := s.gained.take(s.svc.Name)
	at := mainLook{gained: gained, addressed: s.svc.SubdomainAccess || mainNeedsNoAddress(d.stateDir, s.svc)}
	if err != nil {
		return at, err
	}
	if at.gained {
		if s.svc, err = d.client.GetService(ctx, s.svc.ID); err != nil {
			return at, fmt.Errorf("could not read a stage that gained a variable: %w", err)
		}
	}
	born := s.svc.HasDeployedCode()
	if !born && !at.gained {
		at.seen = mainNone
		return at, nil
	}
	if born {
		running, err := ops.RunningVersion(ctx, d.client, d.rt.ProjectID, s.svc)
		if err != nil {
			return at, fmt.Errorf("could not tell which commit %s runs: %w", s.svc.Name, err)
		}
		if topology.VersionBuiltFrom(running.Name, s.main) {
			at.seen, at.gained = mainRuns, at.gained && startedBefore(s.svc)
			return at, nil
		}
	}
	_, found, err := reviewReadStageVersion(ctx, d, s.svc.ID, s.main)
	switch {
	case err != nil:
		return at, fmt.Errorf("could not tell whether %s has a version of main: %w", s.svc.Name, err)
	case found.seen == seenLive:
		at.seen, at.build = mainBuilds, found.process
	case found.seen == seenActive:
		at.seen, at.gained = mainRuns, at.gained && startedBefore(s.svc)
	case found.seen == seenUnbuilt && reviewRetryDelay(found.zeropsFailed-1) == 0:
		at.seen = mainEnded
		at.ended = fmt.Errorf("Zerops itself failed main's build on %s %d times (last process %s): only zerops_standup or main's next commit builds it again", //nolint:staticcheck // Zerops is a name.
			s.svc.Name, found.zeropsFailed, found.process)
	case found.seen == seenUnbuilt, found.outrun:
		// Outrun: main moved back to a commit this preview ran before.
		at.seen = mainOther
	case found.seen == seenAbsent && !born:
		at.seen = mainNone
	case found.seen == seenAbsent:
		at.seen = mainOther
	default:
		// A version a person put another in place of, or stopped, lacked no variable: their choice stays.
		at.seen, at.gained = mainEnded, at.gained && found.seen == seenFailed && !found.status.Cancelled()
		at.ended = fmt.Errorf("main's version %s does not run on %s (%s), which keeps the commit it runs until main moves",
			found.id, s.svc.Name, cmp.Or(found.status.String(), "its build ended"))
		if found.unready > 0 {
			at.ended = fmt.Errorf("main on %s: %s", s.svc.Name, ops.UnreadyCause(found.unready))
		}
	}
	return at, nil
}

// startedBefore is whether svc may run on what it held at its last start: any
// but one that is stopped or goes, which reads its variables when it starts.
func startedBefore(svc *platform.ServiceStack) bool {
	word := svc.Status.Stands()
	return word != platform.RunStopping && word != platform.RunStopped && word != platform.RunGone
}

// deploy commit-deploys main to the stage and answers the build's process.
func (s mainStage) deploy(ctx context.Context, d devGitDeps, source ops.DeploySource, app string) (process string, err error) {
	if err := ops.PrepareDeploy(ctx, d.client, d.rt.ProjectID, s.svc, true); err != nil {
		return "", fmt.Errorf("could not prepare %s for main: %w", s.svc.Name, err)
	}
	if _, _, err := recordMainsPublicAccess(ctx, d.client, d.rt.ProjectID, d.stateDir, s.svc.Name); err != nil {
		return "", fmt.Errorf("did not deploy main to %s: %w", s.svc.Name, err)
	}
	result, err := ops.CommitDeploy(ctx, d.client, source, ops.CommitDeployRequest{
		ServiceID: s.svc.ID, Hostname: s.svc.Name, Setup: s.setup,
		Repository: app + "/" + s.repo, Commit: s.main,
	})
	if err != nil {
		return "", fmt.Errorf("could not deploy main to %s: %w", s.svc.Name, err)
	}
	if err := ops.RecordVersionPages(ctx, d.stateDir, s.svc.ID, s.setup, result); err != nil {
		fmt.Fprintf(os.Stderr, "zcp: main's deploy to %s: %v\n", s.svc.Name, err)
	}
	return result.ProcessID, nil
}

// followToEnd waits for process id to end, or until it runs past
// previewProcessLimit: no real process does, so what waits for main's previews
// goes on.
func followToEnd(ctx context.Context, client ops.ProcessGetter, id string) (ops.ProcessOutcome, error) {
	for {
		outcome, err := waitPreviewProcess(ctx, client, id, processUntil, nil)
		var runs *previewWaitBoundError
		if !errors.As(err, &runs) {
			return outcome, err
		}
		if runs.stuck {
			return outcome, err
		}
	}
}

// follow waits for main's build on the stage to end active. The stage then
// runs with every variable it gained.
func (s mainStage) follow(ctx context.Context, d devGitDeps, process string) error {
	outcome, err := followToEnd(ctx, d.client, process)
	switch {
	case err != nil:
		return fmt.Errorf("could not see main's deploy %s end: %w", process, err)
	case outcome != ops.ProcessFinished:
		if ended, err := d.client.GetProcess(ctx, process); err == nil && ended != nil {
			switch unready := ops.Unready(*ended); {
			case unready > 0:
				return fmt.Errorf("main's deploy %s to %s: %s", process, s.svc.Name, ops.UnreadyCause(unready))
			case ops.ZeropsFailed(*ended):
				return fmt.Errorf("main's deploy %s to %s: %w", process, s.svc.Name, ops.ErrZeropsFailed)
			}
		}
		return fmt.Errorf("main's deploy %s to %s %s", process, s.svc.Name, outcome)
	}
	return s.gained.settle(s.svc.Name)
}

// restart starts the stage again with the variables it gained: it runs main
// already, so no deploy of main comes to start it.
func (s mainStage) restart(ctx context.Context, d devGitDeps) error {
	process, err := d.client.RestartService(ctx, s.svc.ID)
	if err != nil {
		return fmt.Errorf("could not restart %s for its new variables: %w", s.svc.Name, err)
	}
	if process != nil && process.ID != "" {
		switch outcome, err := followToEnd(ctx, d.client, process.ID); {
		case err != nil:
			return fmt.Errorf("could not see %s's restart for its new variables end: %w", s.svc.Name, err)
		case outcome != ops.ProcessFinished:
			return fmt.Errorf("%s's restart for its new variables %s", s.svc.Name, outcome)
		}
	}
	return s.gained.settle(s.svc.Name)
}

// open is PA-1's hook on the stage once it runs main (openMainsAddress): its
// subdomain switched on once where its public-access intent allows.
func (s mainStage) open(ctx context.Context, d devGitDeps) error {
	warnings, err := openMainsAddress(ctx, d.client, d.httpClient, d.rt.ProjectID, d.stateDir, s.svc.Name)
	switch {
	case unanswered(err):
		return fmt.Errorf("%s runs main; its public address: %w", s.svc.Name, err)
	case len(warnings) > 0:
		return fmt.Errorf("%s runs main; its public address: %s", s.svc.Name, strings.Join(warnings, "; "))
	}
	return nil
}
