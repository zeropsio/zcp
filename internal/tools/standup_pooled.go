package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// A pooled part — a dev pool and its stages, keyed by the pool — is stood up
// by commit deploys from zcp (maintainer, 2026-11-16: birth by commit deploy from
// zcp): main's head as HQ holds it goes into every pool and stage of the part
// that has no build yet, all at once, through ops.CommitDeploy. No container
// holds a checkout for it and no lease is taken: a pool's first image needs
// none, and a stage's first build comes from the same commit. A service
// that has a build is never written, but for a stage left on older code by a
// failed deploy, which the agent's call builds again (stageDeployFailed).
//
// What happened is the verdict (mate.StandupVerdict): a row per pooled
// service, derived by ops.StandupRowOf from the service's app version named
// by the commit, its process, the pool's bearer and the class of a failure
// met on the way, and the headline mate.StandupHeadlineOf derives from them.
// The status file's stand-up section carries it as written; the run card
// shows it and the Mate server wakes the agent by it.
//
// The section's run state follows the verdict, so the two never disagree:
// running while the run lives (headline building or ready); at its end done
// when the headline is done, else failed. A row still building when the
// run's wait ends is failed as unreachable, naming the wait, so a run never
// ends with a row in flight.

const (
	// standupHQRetry is how often a pool's bearer is asked for again.
	standupHQRetry = 10 * time.Second
	// standupLockFile is the one-run-per-project lock, in the state dir.
	standupLockFile = "standup.lock"
)

// pooledService is one pool or stage of a pooled part through the run.
type pooledService struct {
	pair  *standupPair
	host  string
	kind  mate.StandupRowKind
	setup string
}

// pooledServices are the pooled pairs' services, pool first, then stages.
func pooledServices(pairs []*standupPair) []pooledService {
	out := make([]pooledService, 0, 2*len(pairs))
	for _, sp := range pairs {
		out = append(out, pooledService{pair: sp, host: sp.pair.Dev.Hostname, kind: mate.RowPool, setup: sp.pair.Dev.Setup})
		for _, st := range sp.bornStages() {
			out = append(out, pooledService{pair: sp, host: st.Hostname, kind: mate.RowStage, setup: st.Setup})
		}
	}
	return out
}

// pooledPairs are the pairs keyed by their part's dev pool.
func pooledPairs(pairs []*standupPair) (classic, pooled []*standupPair) {
	for _, sp := range pairs {
		if sp.pair.DevPool {
			pooled = append(pooled, sp)
		} else {
			classic = append(classic, sp)
		}
	}
	return classic, pooled
}

// standupVerdictRows holds the run's row inputs and writes the verdict at
// each change: rows only through ops.StandupRowOf, the headline only through
// mate.StandupHeadlineOf.
type standupVerdictRows struct {
	status  *standupStatus
	outside *mate.StandupVerdict
	mu      sync.Mutex
	order   []string
	inputs  map[string]ops.StandupRowInput
}

func newStandupVerdictRows(status *standupStatus, services []pooledService) *standupVerdictRows {
	r := &standupVerdictRows{status: status, inputs: map[string]ops.StandupRowInput{}}
	for _, s := range services {
		r.order = append(r.order, s.host)
		in := ops.StandupRowInput{Hostname: s.host, Kind: s.kind}
		if s.kind == mate.RowStage {
			in.Pool = s.pair.pair.Dev.Hostname
		}
		r.inputs[s.host] = in
	}
	return r
}

// set changes one service's input and writes the verdict, under the lock:
// the file never takes an older verdict after a newer one.
func (r *standupVerdictRows) set(host string, change func(*ops.StandupRowInput)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	in := r.inputs[host]
	change(&in)
	r.inputs[host] = in
	r.status.verdict(r.verdictLocked())
}

// failedByZerops is whether Zerops itself failed the service's last build.
func (r *standupVerdictRows) failedByZerops(host string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.inputs[host].ZeropsFailed
}

// endBuilding ends the run's verdict: every row still building is failed as
// unreachable — nothing is lost, the next run waits on what is in flight —
// in why's words, and the verdict is written once more.
func (r *standupVerdictRows) endBuilding(why func(ops.StandupRowInput) string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, host := range r.order {
		in := r.inputs[host]
		if ops.StandupRowOf(in).State == mate.RowBuilding {
			in.Class, in.Cause = platform.ClassUnreachable, why(in)
			r.inputs[host] = in
		}
	}
	r.status.verdict(r.verdictLocked())
}

// classOr is err's class, ClassFailed where it has none (a stop of its own
// is still a run that did not get there).
func classOr(err error) platform.ErrorClass {
	if class := platform.ClassOf(err); class != "" {
		return class
	}
	return platform.ClassFailed
}

// verdict is the verdict as the inputs now stand.
func (r *standupVerdictRows) verdict() mate.StandupVerdict {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.verdictLocked()
}

// own is the verdict on what the run itself judges.
func (r *standupVerdictRows) own() mate.StandupVerdict {
	r.mu.Lock()
	defer r.mu.Unlock()
	rows := r.rowsLocked()
	return mate.StandupVerdict{Headline: mate.StandupHeadlineOf(rows), Rows: rows}
}

func (r *standupVerdictRows) rowsLocked() []mate.StandupRow {
	inputs := make([]ops.StandupRowInput, 0, len(r.order))
	for _, host := range r.order {
		inputs = append(inputs, r.inputs[host])
	}
	return ops.StandupRowsOf(inputs)
}

func (r *standupVerdictRows) verdictLocked() mate.StandupVerdict {
	rows := r.rowsLocked()
	if r.outside != nil {
		rows = append(rows, r.outside.Rows...)
	}
	return mate.StandupVerdict{Headline: mate.StandupHeadlineOf(rows), Rows: rows}
}

// pooledOutcome is what the pooled run hands the answer: the verdict and what
// each part did, by repository, then pool.
type pooledOutcome struct {
	verdict mate.StandupVerdict
	parts   []pairOutcome
}

// pairOutcome is what one pooled part read, built and kept.
type pairOutcome struct {
	repository, pool string
	// commit is the head the part read, and ahead that branch's head where it
	// moved during the run after a build (F13).
	commit, ahead string
	// draft is the branch of the Draft read in main's place, while main lacks
	// the part's setups.
	draft    string
	services map[string]serviceBuild
}

type serviceBuild uint8

const (
	buildFailedBeforeRequest serviceBuild = iota
	buildFound
	buildJoined
	buildAsked
	buildOvertaken
	buildRequestFailed
	buildUnanswered
)

// startPooledRows writes the first verdict, before any wait: a row per
// pooled service, building, a service the import is still creating saying so
// (F2), and one the project lacks that the run imports it.
func (d standupDeps) startPooledRows(ctx context.Context, src standupSource, outside *mate.StandupVerdict) *standupVerdictRows {
	var pairs []*standupPair
	for _, p := range src.tier.Pairs {
		if p.DevPool {
			pairs = append(pairs, src.pair(p))
		}
	}
	if len(pairs) == 0 {
		return nil
	}
	rows := newStandupVerdictRows(d.status, pooledServices(pairs))
	rows.outside = outside
	live, _ := d.liveServices(ctx)
	for _, host := range rows.order {
		switch svc := live[host]; {
		case svc == nil:
			rows.set(host, func(in *ops.StandupRowInput) {
				in.Cause = host + " is not in this project yet: the run imports it from the tier"
			})
		case serviceBeingCreated(svc.Status):
			rows.set(host, func(in *ops.StandupRowInput) {
				in.Cause = host + " is still being created (" + svc.Status.String() + ")"
			})
		}
	}
	d.status.verdict(rows.verdict())
	return rows
}

// hasBuild reports a service of the project that has a build.
func hasBuild(live map[string]*platform.ServiceStack, host string) bool {
	svc := live[host]
	return svc != nil && svc.HasDeployedCode()
}

// serviceBeingCreated is a service the import has not finished creating.
func serviceBeingCreated(status platform.ServiceStatus) bool {
	return status.Is(platform.ServiceStatusNew, platform.ServiceStatusCreating)
}

// buildPooled builds every pooled service that has no build from main's head,
// in parallel, and confirms each pool's bearer. pairs went through
// preparePairs: a pair stopped there gets its rows failed with what stopped
// it; the others go on.
func (d standupDeps) buildPooled(ctx context.Context, hqc hq.Client, pairs []*standupPair, live map[string]*platform.ServiceStack, rows *standupVerdictRows, progress *standupProgress) pooledOutcome {
	var out pooledOutcome
	services := pooledServices(pairs)
	if fresh, err := d.liveServices(ctx); err == nil {
		live = fresh
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, sp := range pairs {
		if sp.failed != "" {
			cause := sp.failed
			if sp.missing {
				cause = "nothing to adopt: " + cause
			}
			for _, s := range services {
				if s.pair != sp {
					continue
				}
				own := cause
				if sp.failedHost != "" && s.host != sp.failedHost {
					own = fmt.Sprintf("%s waits on %s, which stopped its part: %s", s.host, sp.failedHost, cause)
				}
				rows.set(s.host, func(in *ops.StandupRowInput) { in.Class, in.Cause = sp.failedClass(), own })
			}
			continue
		}
		wg.Go(func() {
			pair := d.buildPooledPair(ctx, hqc, sp, services, live, rows, progress)
			mu.Lock()
			defer mu.Unlock()
			out.parts = append(out.parts, pair)
		})
	}
	wg.Wait()
	slices.SortFunc(out.parts, func(a, b pairOutcome) int {
		return cmp.Or(cmp.Compare(a.repository, b.repository), cmp.Compare(a.pool, b.pool))
	})
	rows.endBuilding(func(in ops.StandupRowInput) string {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) && d.runBound > 0 {
			return fmt.Sprintf("%s did not finish within the stand-up's %s", in.Hostname, d.runBound)
		}
		return fmt.Sprintf("%s was still %s when the stand-up ended", in.Hostname, cmp.Or(in.AppVersionStatus.String(), "building"))
	})
	out.verdict = rows.verdict()
	return out
}

// buildPooledPair builds one pooled part: reads main's head once, checks that
// the files at it hold the setup of each service (ops.CheckPoolSetups, F4),
// commit-deploys it to every service of the part with no build whose setup they
// hold, and to a stage left on older code
// (stageDeployFailed), waits for each build, and reads main again (F13).
func (d standupDeps) buildPooledPair(ctx context.Context, hqc hq.Client, sp *standupPair, services []pooledService, live map[string]*platform.ServiceStack, rows *standupVerdictRows, progress *standupProgress) pairOutcome {
	var mine []pooledService
	for _, s := range services {
		if s.pair == sp {
			mine = append(mine, s)
		}
	}
	out := pairOutcome{repository: sp.repository, pool: sp.pair.Dev.Hostname, services: make(map[string]serviceBuild, len(mine))}
	var toBuild []pooledService
	failAll := func(class platform.ErrorClass, cause string) {
		if class == "" {
			class = platform.ClassFailed
		}
		for _, s := range toBuild {
			rows.set(s.host, func(in *ops.StandupRowInput) { in.Class, in.Cause = class, cause })
		}
	}
	repos, stageRepo, repoErr := d.stageRepoOf(ctx, hqc, sp, mine, progress)
	for _, s := range mine {
		svc := live[s.host]
		if svc == nil {
			rows.set(s.host, func(in *ops.StandupRowInput) {
				in.Class, in.Cause = platform.ClassFailed, "nothing to adopt: "+s.host+" is not in this project"
			})
			continue
		}
		again := false
		if s.kind == mate.RowStage {
			var settled bool
			if again, settled = d.stageStanding(ctx, s, svc, stageRepo, repoErr, rows); settled {
				continue
			}
		}
		if svc.HasDeployedCode() && !again {
			d.keepBuilt(ctx, s, svc, rows)
			out.services[s.host] = buildFound
		} else {
			toBuild = append(toBuild, s)
		}
	}
	if len(toBuild) == 0 {
		return out
	}

	scratch, err := hqc.OpenScratch(ctx, sp.appID(), sp.pair.RepoName)
	if err != nil {
		failAll(platform.ClassOf(err), fmt.Sprintf("could not open %s in HQ: %s", sp.pair.RepoName, platform.WordsOf(err)))
		return out
	}
	defer scratch.Close()
	commit, found, err := scratch.FetchTip(ctx, hqBase)
	switch {
	case err != nil:
		failAll(platform.ClassOf(err), fmt.Sprintf("could not read %s's %s from HQ: %s", sp.pair.RepoName, hqBase, platform.WordsOf(err)))
		return out
	case !found:
		failAll(platform.ClassRefused, fmt.Sprintf("%s has no %s branch in HQ", sp.pair.RepoName, hqBase))
		return out
	}
	setup, err := readPoolSetup(ctx, scratch, commit, sp, live)
	if err != nil {
		failAll(classOr(err), fmt.Sprintf("The setup for %s on main could not be read: %s", sp.pair.RepoName, platform.WordsOf(err)))
		return out
	}
	source, draft := hqBase, ""
	if lacks := setup.gaps.All(); len(lacks) > 0 && sp.draft != "" {
		// main lacks the setups of a Draft's new part: the head of the
		// Draft's branch, which holds them, is built in its place (B-1, B-10).
		if head, headSetup, ok := d.draftHead(ctx, scratch, sp, live); ok {
			if birth, ok := ops.BirthHead(commit, lacks, head, headSetup.gaps.All()); ok {
				progress.say(fmt.Sprintf("%s's main lacks the part's setups; building the Draft's branch %s at %s", sp.repository, sp.draft, shortCommit(birth)))
				commit, setup, source, draft = birth, headSetup, sp.draft, sp.draft
			}
		}
	}
	// Each service is held back by its own setup alone.
	toBuild = slices.DeleteFunc(toBuild, func(s pooledService) bool {
		gaps := setup.gaps.Pool
		if s.kind == mate.RowStage {
			gaps = setup.gaps.Stage
		}
		if len(gaps) == 0 {
			return false
		}
		rows.set(s.host, func(in *ops.StandupRowInput) {
			in.Commit, in.Class = commit, platform.ClassRefused
			in.Cause = fmt.Sprintf("Its setup on the main branch of %s is missing or incomplete.", sp.pair.RepoName)
			in.Fix = "On a branch, merged to main through the HQ change, fix this: " + strings.Join(gaps, " ")
		})
		return true
	})
	if len(toBuild) == 0 {
		return out
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	out.commit, out.draft = commit, draft
	started := false
	history := sync.OnceValue(func() error { // the tip came without it
		return d.askHQ(ctx, progress, sp.repository+"'s history", func(ctx context.Context) error {
			_, _, err := scratch.Fetch(ctx, source)
			return err
		})
	})
	for _, s := range toBuild {
		if draft != "" && hasBuild(live, s.host) {
			d.keepBuilt(ctx, s, live[s.host], rows) // a stage with code never runs a Draft
			mu.Lock()
			out.services[s.host] = buildFound
			mu.Unlock()
			continue
		}
		target := rowTargetOf(s, draft, stageRepo, commit)
		if target == "" {
			rows.set(s.host, func(in *ops.StandupRowInput) {
				in.Class, in.Cause = platform.ClassRefused, stageWithoutCommit(s.host, repos)
			})
			continue
		}
		wg.Go(func() {
			if s.kind == mate.RowPool {
				// A pool left too large still builds; a lease status says which
				// of its containers have no preview (PS-17a).
				if err := ops.FitPoolToPorts(ctx, d.batch.client, live[s.host].ID, setup.previewPorts); err != nil {
					fmt.Fprintf(os.Stderr, "zcp: stand-up: hold %s at its %d preview ports: %v\n", s.host, setup.previewPorts, err)
				}
			}
			older := func(ctx context.Context, running string) bool {
				if history() != nil {
					return false
				}
				is, err := scratch.IsAncestor(ctx, running, target)
				return err == nil && is
			}
			end := d.commitDeployOne(ctx, sp, s, live[s.host], target, older, rows, progress)
			mu.Lock()
			defer mu.Unlock()
			out.services[s.host] = end.outcome
			started = started || end.started
		})
	}
	wg.Wait()
	if !started {
		return out
	}

	if head, found, err := scratch.RemoteHead(ctx, source); err == nil && found && head != commit {
		progress.say(fmt.Sprintf("%s's %s moved to %s during the stand-up, ahead of %s, which %s's part read", sp.repository, source, shortCommit(head), shortCommit(commit), out.pool))
		out.ahead = head
	}
	return out
}

// stageRepoOf reads the Mate's repositories when mine holds a stage, with the
// part's own among them, nil when HQ lists none of its name.
func (d standupDeps) stageRepoOf(ctx context.Context, hqc hq.Client, sp *standupPair, mine []pooledService, progress *standupProgress) (repos []hq.MateRepo, own *hq.MateRepo, err error) {
	if !slices.ContainsFunc(mine, func(s pooledService) bool { return s.kind == mate.RowStage }) {
		return nil, nil, nil
	}
	err = d.askHQ(ctx, progress, "the Mate's state", func(context.Context) (err error) {
		repos, err = hqc.ReadMate(hq.MatePartRepos).Repos()
		return err
	})
	if i := slices.IndexFunc(repos, func(repo hq.MateRepo) bool { return repo.Name == sp.pair.RepoName }); i >= 0 {
		own = &repos[i]
	}
	return repos, own, err
}

// stageStanding judges a stage by the deploy HQ names for it: again to build it
// although it runs older code, settled when its row already says why it is not
// built, neither when the code it runs decides.
func (d standupDeps) stageStanding(ctx context.Context, s pooledService, svc *platform.ServiceStack, repo *hq.MateRepo, repoErr error, rows *standupVerdictRows) (again, settled bool) {
	found, failed, err := d.stageDeployFailed(ctx, svc, repo)
	switch {
	case (repoErr != nil || err != nil) && svc.HasDeployedCode() && !d.failedBefore[s.host]:
		return false, false // A missed read is no failed deploy: the running code stands.
	case repoErr != nil || err != nil:
		err = cmp.Or(repoErr, err)
		rows.set(s.host, func(in *ops.StandupRowInput) {
			in.Class, in.Cause = classOr(err), "Could not read the stage deploy for "+s.host+": "+platform.WordsOf(err)
		})
		return false, true
	case failed && !d.retryFailedStage:
		rows.set(s.host, func(in *ops.StandupRowInput) {
			in.Commit, in.AppVersionID, in.AppVersionStatus = repo.Stage(), found.id, found.status
			in.ProcessID, in.ProcessStatus = found.process, platform.ProcessStatusFailed
			in.ZeropsFailed = found.seen == seenUnbuilt
			in.Unready = found.unready
		})
		return false, true
	default:
		return failed, false
	}
}

func (d standupDeps) stageDeployFailed(ctx context.Context, svc *platform.ServiceStack, repo *hq.MateRepo) (reviewVersion, bool, error) {
	if repo == nil || repo.Stage() == "" {
		return reviewVersion{}, false, nil
	}
	reads := devGitDeps{client: d.batch.client, rt: runtime.Info{ProjectID: d.batch.projectID}}
	found, err := reviewReadStageVersion(ctx, reads, svc.ID, repo.Stage())
	return found, found.seen == seenFailed || found.seen == seenUnbuilt, err
}

// rowTargetOf is the commit row s is built at: a pool's, and a Draft's new
// part's, the commit the stand-up read (main's head, or the Draft's); a stage's
// what HQ names for it (stageTargetOf).
func rowTargetOf(s pooledService, draft string, repo *hq.MateRepo, commit string) string {
	if s.kind != mate.RowStage || draft != "" {
		return commit
	}
	return stageTargetOf(repo, commit)
}

// stageTargetOf is the commit a stage still without code is built at, from
// HQ's decision for its repository's stage (hq.MateRepo.Stage, docs/spec-mate.md
// §2.8e Main's preview): main's head tip while it follows main (HQ naming main,
// or no stageHead, or HQ unread), the commit HQ pins while a person holds it,
// and "" while it is held with nothing pinned: only Update builds that one.
func stageTargetOf(repo *hq.MateRepo, tip string) string {
	if repo == nil || !repo.StageHead.Named {
		return tip
	}
	stage := repo.Stage()
	if stage != "" && repo.MainHead != nil && stage == *repo.MainHead {
		return tip
	}
	return stage
}

// stageWithoutCommit says why HQ names no commit for the stage host, from
// repos, the application's as HQ names them to this Mate. While a change is
// landing in any of them (hq.MateRepo.Landing) its Merge again comes first,
// for a stage that follows main and a held one alike: HQ refuses an Update
// until then, and a held one's next stand-up names the Update.
func stageWithoutCommit(host string, repos []hq.MateRepo) string {
	if slices.ContainsFunc(repos, func(repo hq.MateRepo) bool { return repo.Landing }) {
		return host + " waits for a change that is still landing: its merge has not reached all of its repositories. If it stopped, Merge again on that change finishes it; once it landed or is closed, zerops_standup builds " + host + " or says what it still waits for"
	}
	return host + " is held (After merge: Only manually) with no commit to run: Update on its merged app builds it"
}

// keepBuilt is a service that has a build: never written, its row read from
// the version it runs, and for a pool its bearer confirmed. The row names no
// commit when Zerops does not tell the version's name.
func (d standupDeps) keepBuilt(ctx context.Context, s pooledService, svc *platform.ServiceStack, rows *standupVerdictRows) {
	running, _ := ops.RunningVersion(ctx, d.batch.client, d.batch.projectID, svc)
	rows.set(s.host, func(in *ops.StandupRowInput) {
		in.AppVersionID, in.AppVersionStatus = svc.ActiveAppVersion.ID, platform.AppVersionStatusActive.Status()
		in.ProcessID, in.ProcessStatus, in.FailureLogs = "", platform.ProcessStatusFinished, nil
		in.Commit = running.Commit
	})
	if s.kind == mate.RowPool {
		d.confirmBearer(ctx, s.host, rows)
	}
}

// commitDeployOne submits one commit deploy and follows it to its end: the
// row building with its version and process, then done or failed from the
// version's status, a failure with its build log's last lines (F5). A zcp
// build of this commit already in flight is joined. A version newer than the
// commit that went live since svc was read is kept (ops.CommitDeploy), older
// telling an older commit from it. A build Zerops itself failed is made again
// after each of zeropsFailedWaits. A try Zerops does not answer keeps the
// failed row and is made again after the same waits, counted apart.
func (d standupDeps) commitDeployOne(ctx context.Context, sp *standupPair, s pooledService, svc *platform.ServiceStack, commit string, older func(context.Context, string) bool, rows *standupVerdictRows, progress *standupProgress) buildEnd {
	var again *ops.StandupRowInput // the row of the failed build a try repeats
	var previous buildEnd
	repeated, unasked := 0, 0
	for {
		end := d.commitDeployOnce(ctx, sp, s, svc, commit, older, again, rows, progress)
		next := 0
		switch {
		case again == nil:
		case end.unasked:
			end = previous
			next, unasked = unasked, unasked+1
		default:
			repeated++
			next = repeated
		}
		if next == len(zeropsFailedWaits) || !rows.failedByZerops(s.host) {
			return end
		}
		delay := zeropsFailedWaits[next]
		progress.say(fmt.Sprintf("Zerops itself failed the build of %s, which is built again in %s", s.host, delay))
		var failed ops.StandupRowInput
		rows.set(s.host, func(in *ops.StandupRowInput) {
			failed = *in
			in.AppVersionStatus, in.ProcessStatus, in.ZeropsFailed, in.Unready = platform.VersionStatus{}, "", false, 0
			in.Class, in.Cause = "", ""
		})
		select {
		case <-ctx.Done():
			rows.set(s.host, func(in *ops.StandupRowInput) { *in = failed })
			return end
		case <-time.After(delay):
		}
		previous, again = end, &failed
	}
}

type buildEnd struct {
	outcome serviceBuild
	started bool // A submitted or joined build warrants a fresh read of the branch.
	unasked bool // The retry restored the previous failed row.
}

// zeropsFailedWaits are the waits before a build Zerops itself failed is made
// again.
var zeropsFailedWaits = []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute}

// commitDeployOnce is one try of commitDeployOne.
func (d standupDeps) commitDeployOnce(ctx context.Context, sp *standupPair, s pooledService, svc *platform.ServiceStack, commit string, older func(context.Context, string) bool, again *ops.StandupRowInput, rows *standupVerdictRows, progress *standupProgress) buildEnd {
	progress.say(fmt.Sprintf("building %s at %s into %s", sp.repository, shortCommit(commit), s.host))
	rows.set(s.host, func(in *ops.StandupRowInput) { in.Commit, in.Class, in.Cause = commit, "", "" })
	over := ops.DeployedVersion(svc)
	req := ops.CommitDeployRequest{ServiceID: svc.ID, Hostname: s.host, Setup: s.setup, Repository: sp.repository, Commit: commit, Older: older}
	req.Over = &over
	res, err := ops.CommitDeploy(ctx, d.batch.client, d.source, req)
	var overtaken *ops.OvertakenError
	switch {
	case errors.As(err, &overtaken):
		d.keepBuilt(ctx, s, overtaken.Running, rows)
		return buildEnd{outcome: buildOvertaken}
	case err != nil && again != nil && !res.BuildRequested && platform.ClassOf(err) == platform.ClassUnreachable:
		rows.set(s.host, func(in *ops.StandupRowInput) { *in = *again })
		return buildEnd{unasked: true}
	case err != nil:
		unsure, said := res.BuildRequested && platform.IsUncertain(err), "did not start"
		outcome := buildFailedBeforeRequest
		if res.BuildRequested {
			outcome = buildRequestFailed
		}
		if unsure {
			outcome = buildUnanswered
			said = "may have started"
		}
		rows.set(s.host, func(in *ops.StandupRowInput) {
			in.Class, in.Cause = classOr(err), fmt.Sprintf("The deploy to %s %s: %s", s.host, said, platform.WordsOf(err))
		})
		return buildEnd{outcome: outcome}
	}
	end := buildEnd{started: true, outcome: buildJoined}
	if res.BuildRequested {
		end.outcome = buildAsked
	}
	if s.kind == mate.RowStage {
		if err := ops.RecordVersionPages(ctx, d.batch.stateDir, svc.ID, s.setup, res); err != nil {
			fmt.Fprintf(os.Stderr, "zcp: stand-up: %s: %v\n", s.host, err)
		}
	}
	rows.set(s.host, func(in *ops.StandupRowInput) {
		in.Commit, in.AppVersionID, in.ProcessID = res.Commit, res.AppVersionID, res.ProcessID
	})
	process, settled := d.waitBuild(ctx, s.host, svc.ID, res, rows, progress)
	if !settled {
		return end
	}
	version := d.appVersion(ctx, svc.ID, res.AppVersionID)
	var failureLogs []string
	if version != nil && ops.StandupRowOf(ops.StandupRowInput{AppVersionStatus: version.Status, ProcessStatus: process.Status}).State == mate.RowFailed {
		failureLogs = d.failedVersionLogs(ctx, svc, version)
	}
	rows.set(s.host, func(in *ops.StandupRowInput) {
		in.ProcessStatus, in.FailureLogs = process.Status, failureLogs
		in.ZeropsFailed = res.ProcessID != "" && process.ZeropsFailed
		in.Unready = process.Unready
		if version == nil {
			in.Class = platform.ClassUnreachable
			in.Cause = fmt.Sprintf("The deployed version of %s could not be read.", s.host)
			return
		}
		in.AppVersionStatus = version.Status
	})
	if version == nil || !version.Status.Runs() {
		return end
	}
	if _, _, err := workflow.RecordExternalDeploy(d.batch.stateDir, s.host); err != nil {
		fmt.Fprintf(os.Stderr, "zcp: stand-up: record the first deploy of %s: %v\n", s.host, err)
	}
	switch s.kind {
	case mate.RowPool:
		d.confirmBearer(ctx, s.host, rows)
	case mate.RowStage:
		for _, warning := range openMainsPreview(ctx, d.batch.client, d.batch.httpClient, d.batch.projectID, d.batch.stateDir, s.host) {
			fmt.Fprintf(os.Stderr, "zcp: stand-up: %s's public address: %s\n", s.host, warning)
		}
	}
	return end
}

// appVersion is the service's version id, read lag-free; nil when unread.
func (d standupDeps) appVersion(ctx context.Context, serviceID, id string) *platform.AppVersionEvent {
	versions, err := d.batch.client.ListServiceAppVersions(ctx, serviceID)
	if err != nil {
		return nil
	}
	for i := range versions {
		if versions[i].ID == id {
			return &versions[i]
		}
	}
	return nil
}

// standupBuildWait bounds the wait on one service's build in a run that has
// no bound of its own (a tool call); a run that has one (the boot's) waits
// on its builds until that bound, and no other.
const standupBuildWait = 20 * time.Minute

// waitBuild waits on one service's build to its end, under one bound: the
// run's, else standupBuildWait. ops' waits end at budgets of their own, which
// are not the stand-up's: one that ends first is waited again. A build the
// commit deploy started or joined is waited on by its process when known. Answers
// the process's last status and whether the build ended; a build that did
// not end within the bound, or a wait that failed, has its row failed with
// the bound or the error named.
func (d standupDeps) waitBuild(ctx context.Context, host, serviceID string, res ops.CommitDeployResult, rows *standupVerdictRows, progress *standupProgress) (ops.ProcessStatusResult, bool) {
	bound, whose := d.runBound, "the stand-up's"
	waitCtx := ctx
	var onProgress ops.ProgressCallback
	if bound <= 0 {
		if send := progress.callback(); send != nil {
			onProgress = func(message string, n, total float64) { send(host+": "+message, n, total) }
		}
		bound, whose = standupBuildWait, "the stand-up's wait for a build,"
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, bound)
		defer cancel()
	}
	for {
		var waited *ops.WaitResult
		var err error
		if res.ProcessID != "" {
			waited, err = ops.WaitProcesses(waitCtx, d.batch.client, []string{res.ProcessID}, onProgress)
		} else {
			waited, err = ops.WaitServiceSettled(waitCtx, d.batch.client, d.batch.projectID, host, onProgress)
		}
		switch {
		case errors.Is(waitCtx.Err(), context.DeadlineExceeded):
			// The bound ended the wait: name it, with where the build stood.
			read, cancel := context.WithTimeout(context.WithoutCancel(ctx), standupBootRead)
			var status platform.VersionStatus
			if v := d.appVersion(read, serviceID, res.AppVersionID); v != nil {
				status = v.Status
			}
			cancel()
			rows.set(host, func(in *ops.StandupRowInput) {
				in.AppVersionStatus = status
				in.Class = platform.ClassUnreachable
				in.Cause = fmt.Sprintf("%s was still %s after %s %s; the build goes on in Zerops", host, cmp.Or(status.String(), "building"), whose, bound)
			})
			return ops.ProcessStatusResult{}, false
		case waitCtx.Err() != nil:
			return ops.ProcessStatusResult{}, false // the run was stopped: its end says so (endBuilding)
		case err != nil:
			rows.set(host, func(in *ops.StandupRowInput) {
				in.Class, in.Cause = classOr(err), fmt.Sprintf("waiting on %s's build failed: %s", host, platform.WordsOf(err))
			})
			return ops.ProcessStatusResult{}, false
		case waited.TimedOut:
			continue // ops' own budget, not the stand-up's bound
		}
		if len(waited.Processes) > 0 {
			return waited.Processes[0], true
		}
		return ops.ProcessStatusResult{}, true
	}
}

// standupBearerAsks bounds how often the bearer's writer is asked after the
// pool's first build, while it answers "written, not resolved yet" — a pool
// whose status still lags the build it just finished.
const standupBearerAsks = 3

// confirmBearer reads the pool's bearer through its one writer, which waits a
// bounded time for the reference to resolve (F10): the row is done only once
// it does. An answer of no bearer and no error is the reference written and
// not resolved yet: the row stays building while it is asked again, and is
// failed naming the variable when it still has not resolved. "" is never
// taken for a bearer.
func (d standupDeps) confirmBearer(ctx context.Context, pool string, rows *standupVerdictRows) {
	for ask := 1; ; ask++ {
		bearer, err := d.bearerOf(ctx, pool)
		pending := err == nil && bearer == ""
		last := ask >= standupBearerAsks || ctx.Err() != nil
		rows.set(pool, func(in *ops.StandupRowInput) {
			in.BearerResolves = err == nil && bearer != ""
			switch {
			case err != nil:
				in.Class, in.Cause = classOr(err), platform.WordsOf(err)
			case pending && last:
				in.Class = platform.ClassUnreachable
				in.Cause = "still literal after " + pool + "'s build"
			}
		})
		if !pending || last {
			// A pool whose bearer resolves can serve: it is topped up to
			// its warm target now, not at its first acquire (DP-27).
			if err == nil && bearer != "" && d.warm != nil {
				d.warm(ctx, pool)
			}
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(standupHQRetry):
		}
	}
}

// failedVersionLogs reads the failed phase's log. Only redacted log lines
// enter the verdict, which the Mate sends to people and HQ.
func (d standupDeps) failedVersionLogs(ctx context.Context, svc *platform.ServiceStack, version *platform.AppVersionEvent) []string {
	const limit = 200
	if d.batch.logFetcher == nil {
		return nil
	}
	var lines []string
	if version.Status.Is(platform.BuildStatusDeployFailed) {
		lines = ops.FetchDeployRuntimeErrors(ctx, d.batch.client, d.batch.logFetcher, d.batch.projectID, svc.ID, version, limit)
	} else {
		lines = ops.FetchBuildLogs(ctx, d.batch.client, d.batch.logFetcher, d.batch.projectID, version, limit)
	}
	if len(lines) == 0 {
		return nil
	}
	log := ops.RedactEnvLogLine(ctx, d.batch.client, d.batch.projectID, svc, strings.Join(lines, "\n"), reasonRedaction, maskReviewLogCredentials)
	if log == "" {
		return nil
	}
	return strings.Split(log, "\n")
}

// bearerOf is the pool's bearer as this container's live env carries it
// (ops.PoolBearer; the import that created the pool or zcp's start wrote its
// reference), or the test's read in its place.
func (d standupDeps) bearerOf(ctx context.Context, pool string) (string, error) {
	if d.readBearer != nil {
		return d.readBearer(ctx, pool)
	}
	return ops.PoolBearer(ops.LeaseDeps{}, pool)
}

// poolSetup is what a commit holds of a pooled pair's setups: what they lack
// (ops.CheckPoolSetups) and the preview ports the pool's opens.
type poolSetup struct {
	gaps         ops.SetupGaps
	previewPorts int
}

// readPoolSetup reads sp's setups at commit from HQ, each part named by its
// stage's setup, against the pool's live maxContainers. An error is a read's
// own.
func readPoolSetup(ctx context.Context, scratch *hq.Scratch, commit string, sp *standupPair, live map[string]*platform.ServiceStack) (poolSetup, error) {
	held, err := readSetupFiles(ctx, scratch, commit)
	if err != nil {
		return poolSetup{}, err
	}
	pool := sp.pair.Dev
	maxContainers := devsup.PoolContainerCeiling
	if svc := live[pool.Hostname]; svc != nil {
		maxContainers = ops.PoolMaxContainers(*svc, maxContainers)
	}
	parts := make([]ops.PoolPart, 0, len(sp.pair.Stages))
	for _, st := range sp.pair.Stages {
		parts = append(parts, ops.PoolPart{Part: st.Setup, Pool: pool.Hostname, Stage: st.Hostname, MaxContainers: maxContainers})
	}
	return poolSetup{
		gaps:         ops.CheckPoolSetups(held.zeropsYaml, held.declaration, parts),
		previewPorts: ops.SetupPreviewPorts(held.zeropsYaml, held.declaration, pool.Hostname),
	}, nil
}

// draftHead is the head of the Draft's branch sp's new part rides on, as
// HQ answers for it, and what that head holds of the part's setups; ok
// false while the branch cannot be read or holds no commit, and the part is
// not built.
func (d standupDeps) draftHead(ctx context.Context, scratch *hq.Scratch, sp *standupPair, live map[string]*platform.ServiceStack) (head string, setup poolSetup, ok bool) {
	head, found, err := scratch.FetchTip(ctx, sp.draft)
	if err != nil || !found {
		return "", poolSetup{}, false
	}
	if setup, err = readPoolSetup(ctx, scratch, head, sp, live); err != nil {
		return "", poolSetup{}, false
	}
	return head, setup, true
}

// setupFiles is what a commit holds of a pooled part's setup: its root's
// zerops.yaml, else its zerops.yml (name the one it holds, both "" for
// neither), and its dev-server declaration ("" for none).
type setupFiles struct {
	name, zeropsYaml, declaration string
}

// readSetupFiles reads the setup files of commit from HQ. An error is a
// read's own, never an absent file.
func readSetupFiles(ctx context.Context, scratch *hq.Scratch, commit string) (setupFiles, error) {
	var held setupFiles
	for _, name := range []string{"zerops.yaml", "zerops.yml"} {
		body, found, err := scratch.File(ctx, commit, name)
		if err != nil {
			return setupFiles{}, fmt.Errorf("could not read %s: %w", name, err)
		}
		if found {
			held.name, held.zeropsYaml = name, body
			break
		}
	}
	declaration, _, err := scratch.File(ctx, commit, devsup.DeclarationPath)
	if err != nil {
		return setupFiles{}, fmt.Errorf("could not read %s: %w", devsup.DeclarationPath, err)
	}
	held.declaration = declaration
	return held, nil
}

// askHQ makes one HQ call until HQ answers it, for up to hqAnswerWait (F1);
// a refusal is answered at once (F12).
func (d standupDeps) askHQ(ctx context.Context, progress *standupProgress, what string, call func(context.Context) error) error {
	return untilHQAnswers(ctx, cmp.Or(d.hqWait, hqAnswerWait), func(err error) {
		progress.say(fmt.Sprintf("HQ does not answer %s yet (%v); asking again", what, err))
	}, call)
}

// holdStandup takes the project's one stand-up (F9): false when another run —
// zcp's boot run, or an agent's call — holds it.
func holdStandup(stateDir string) (release func(), held bool, err error) {
	if stateDir == "" {
		return func() {}, true, nil
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return nil, false, fmt.Errorf("stand-up lock: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(stateDir, standupLockFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, fmt.Errorf("stand-up lock: %w", err)
	}
	ok, err := tryLockFile(f)
	if err != nil || !ok {
		_ = f.Close()
		return nil, false, err
	}
	return func() {
		_ = unlockFile(f)
		_ = f.Close()
	}, true, nil
}

// runningStandupLine is what a second run says of the first, from the status
// file: when it started and its verdict so far. One that only reads whether
// there is anything to do has written nothing there yet. again is what the
// caller is to do after it.
func runningStandupLine(statusPath, again string) string {
	line := "A stand-up already runs in this project — the one zcp starts at its boot, or another call — so this call started none."
	st, err := mate.ReadStatus(statusPath)
	if err != nil {
		return line + " " + again + " once it has ended."
	}
	if st.Standup.State != mate.StandupRunning {
		return "zcp is just checking what this project's stand-up still has to do, so this call started none. " + again + " in a moment."
	}
	parts := []string{}
	if at := cmp.Or(st.Standup.CallStartedAt, st.Standup.StartedAt); at != "" {
		parts = append(parts, "It started at "+at)
	}
	if v := st.Standup.Verdict; v != nil {
		var rows []string
		for _, r := range v.Rows {
			row := r.Hostname + " " + string(r.State)
			if r.Cause != "" {
				row += " (" + r.Cause + ")"
			}
			rows = append(rows, row)
		}
		parts = append(parts, fmt.Sprintf("Its verdict so far is %s: %s", v.Headline, strings.Join(rows, ", ")))
	}
	if len(parts) > 0 {
		line += " " + strings.Join(parts, ". ") + "."
	}
	return line + " " + again + " once it has ended: it then answers with the finished result and builds nothing twice."
}

// bootstrapStandupNote describes this process's current build wait.
func bootstrapStandupNote(ctx context.Context, client ops.ProcessGetter) string {
	rows, waitID := bootstrapStandupRows(ctx, client)
	if rows == "" {
		return ""
	}
	wait := "Wait for that result"
	if waitID != "" {
		wait += fmt.Sprintf(` or use zerops_process action="wait" processId=%s`, waitID)
	}
	return fmt.Sprintf("%s\nThe step completes when the call that started it returns. %s. Start no other workflow and send no second plan meanwhile.", rows, wait)
}

// bootstrapStandupRows are the builds this process waits for, a line each, and
// a process of one of them. The verdict supplies the rows and IDs even when
// the live phase cannot be read.
func bootstrapStandupRows(ctx context.Context, client ops.ProcessGetter) (said, waitID string) {
	status, err := mate.ReadStatus(mate.StatusFilePath())
	st := status.Standup
	if err != nil || st.State != mate.StandupRunning || st.Process == nil || st.Verdict == nil {
		return "", ""
	}
	self := mate.StandupProcess{PID: os.Getpid(), Start: workflow.CurrentProcessStartTime()}
	if *st.Process != self {
		return "", ""
	}

	rows := make([]string, len(st.Verdict.Rows))
	var building bool
	for i, r := range st.Verdict.Rows {
		rows[i] = r.Hostname + " " + string(r.State)
		if r.State != mate.RowBuilding {
			continue
		}
		building = true
		rows[i] += standupBuildIDs(&r)
		if r.ProcessID == "" {
			continue
		}
		waitID = cmp.Or(waitID, r.ProcessID)
		proc, err := client.GetProcess(ctx, r.ProcessID)
		if err != nil {
			continue
		}
		if proc.AppVersion != nil {
			rows[i] += " " + proc.AppVersion.Status.String()
		}
		rows[i] += ops.ProcessElapsedSuffix(proc, time.Now())
	}
	if !building {
		return "", ""
	}

	since := st.CallStartedAt
	if started, err := time.Parse(time.RFC3339, since); err == nil {
		since += fmt.Sprintf(" (%d s elapsed)", max(0, time.Since(started)/time.Second))
	}
	return fmt.Sprintf("This step's stand-up has been running since %s.\n%s", since, strings.Join(rows, "\n")), waitID
}

// projectHasPool reports whether the project holds a Swarm pool — the only
// projects whose stand-up runs at boot.
func projectHasPool(live map[string]*platform.ServiceStack) bool {
	for _, svc := range live {
		if topology.IsPoolType(svc.ServiceStackTypeInfo.ServiceStackTypeVersionName) {
			return true
		}
	}
	return false
}
