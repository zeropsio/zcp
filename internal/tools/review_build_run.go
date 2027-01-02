package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zeropsio/zcp/internal/devsup"
	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/wiring"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

type previewReport struct {
	hq      hq.Client
	buildID string
	waits   *previewWaits
	log     func(string)
	last    hq.PreviewBuildProgress
	// resumed is a take an earlier run may have reported.
	resumed   bool
	kept      map[string]string
	confirmed int
	taken     map[string]bool
	release   string
	// heard is when HQ last took a report of this run.
	heard time.Time
	// stateDir is where the end is kept until HQ answers it.
	stateDir string
	// seen is when the end was first written down.
	seen time.Time
}

// previewEndLate is how long after the run saw a pass its previews still count as answering: the sum of W3's tries.
const previewEndLate = 6*time.Minute + 10*time.Second

// late is an end seen too long ago, or at no known time, to act on the previews it saw.
func (p *previewReport) late() bool { return time.Since(p.seen) > previewEndLate }

var errPreviewProgressReceipt = errors.New("progress receipt does not match the Preview build")

// The next report carries every step, so a missed report costs no evidence.
// Only cancellation or loss of the take stops the run.
func (p *previewReport) send(ctx context.Context, report hq.PreviewBuildProgress) error {
	sequence, err := p.writeProgress(ctx, report)
	// Until HQ took a report of this run, it may hold later ones of the take. At
	// a resumed take an equal receipt is the earlier run's report.
	if err == nil && p.heard.IsZero() && (sequence > report.Sequence || p.resumed && sequence == report.Sequence) {
		report.Sequence = sequence + 1
		sequence, err = p.writeProgress(ctx, report)
	}
	p.last = report
	if err == nil && sequence != report.Sequence {
		err = fmt.Errorf("%w: HQ holds report %d, this is report %d", errPreviewProgressReceipt, sequence, report.Sequence)
	}
	if err == nil {
		p.heard = time.Now()
		return nil
	}
	err = fmt.Errorf("write Preview progress: %w", err)
	if ctx.Err() != nil || previewFinishBlocked(err) {
		return err
	}
	p.say(err)
	return nil
}

func (p *previewReport) writeProgress(ctx context.Context, report hq.PreviewBuildProgress) (int, error) {
	var sequence int
	var kept map[string]string
	if err := previewWrite(ctx, p.waits, func() error {
		answer, err := p.hq.ReportPreviewBuild(ctx, p.buildID, report)
		if err != nil {
			return fmt.Errorf("report progress: %w", err)
		}
		if answer.BuildID != p.buildID || answer.State != hq.PreviewBuildBuilding {
			return errPreviewProgressReceipt
		}
		sequence = answer.Sequence
		if p.completeMap(answer) {
			kept = answer.Kept
		}
		return nil
	}); err != nil {
		return 0, fmt.Errorf("receive Preview progress: %w", err)
	}
	if sequence > report.Sequence && kept != nil {
		p.kept = kept
	}
	if sequence == report.Sequence && kept != nil {
		p.kept, p.confirmed = kept, sequence
	}
	return sequence, nil
}

func (p *previewReport) step(ctx context.Context, part, phase, state string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("advance Preview step: %w", err)
	}
	next := previewNextReport(p.last, previewObservation{step: hq.PreviewBuildStep{Part: part, Phase: phase, State: state}})
	if next == nil {
		return nil
	}
	return p.send(ctx, *next)
}

func (p *previewReport) phase(part string) string {
	if index := previewLastStep(p.last.Steps, part); index >= 0 {
		return p.last.Steps[index].Phase
	}
	return ""
}

const previewReplacementRounds = 8

func (p *previewReport) unavailableWait(ctx context.Context, silent bool, replacements int) (bool, error) {
	w := p.waits
	if w.retryAt == nil {
		return false, nil
	}
	now := time.Now()
	delay := hqRetryDelay(replacements)
	if silent {
		if w.silentUntil.IsZero() {
			w.silentUntil = now.Add(time.Hour)
		}
		delay = min(hqRetryDelay(w.stage), w.silentUntil.Sub(now))
		w.stage++
	} else if replacements >= previewReplacementRounds {
		return false, nil
	}
	if delay <= 0 {
		return false, nil
	}
	at := now.Add(delay)
	next := previewNextReport(p.last, previewObservation{retryAt: at})
	p.event("", "", "wait unavailable until "+next.RetryAt)
	if err := p.send(ctx, *next); err != nil {
		return false, fmt.Errorf("report the wait: %w", err)
	}
	if err := w.until(ctx, at); err != nil {
		return false, fmt.Errorf("wait for the retry time: %w", err)
	}
	return true, nil
}

func (w *previewWork) progress(d devGitDeps, client hq.Client, take string) *previewReport {
	if w.report == nil {
		build := w.build
		w.report = &previewReport{hq: client, buildID: build.ID, waits: &w.waits, log: w.log, resumed: build.State == hq.PreviewBuildBuilding,
			stateDir: d.stateDir, release: d.rt.ZCPVersion, kept: previewKept(build.Parts), taken: map[string]bool{},
			last: hq.PreviewBuildProgress{TakeID: take, Steps: append([]hq.PreviewBuildStep{}, build.Steps...), Wait: build.Wait, RetryAt: build.RetryAt}}
		for _, part := range build.Parts {
			w.report.taken[part.Part] = true
		}
	}
	return w.report
}

func executePreviewBuild(ctx context.Context, d devGitDeps, hqc hq.Client, work *previewWork, prepared previewPrepared) error {
	if _, err := runPreviewBuild(ctx, d, hqc, work, prepared); err != nil {
		return fmt.Errorf("execute Preview build: %w", err)
	}
	return nil
}

// finishUnreadPreviewBuild ends a taken build whose parts could not be read.
func finishUnreadPreviewBuild(ctx context.Context, work *previewWork) error {
	build := work.build
	result := hq.PreviewBuildFinish{TakeID: build.TakeID, Repos: previewFinishRepos(build), Outcome: hq.PreviewBuildUnavailable,
		Reason: "the part set could not be read", Parts: make([]hq.PreviewBuildPart, len(build.Parts))}
	for i, part := range build.Parts {
		result.Parts[i] = hq.PreviewBuildPart{PreviewPart: part.PreviewPart, Outcome: previewNotRun}
	}
	if _, err := work.report.complete(ctx, result, nil); err != nil {
		return fmt.Errorf("finish Preview build: %w", err)
	}
	return nil
}

// A fresh read after a restart could give another result. Send the one this take already saw.
func resumePreviewEnd(ctx context.Context, d devGitDeps, hqc hq.Client, work *previewWork, end ops.PreviewEnd) error {
	build := work.build
	d.rt.OrgID = cmp.Or(d.rt.OrgID, end.OrgID)
	report := previewReport{hq: hqc, buildID: build.ID, waits: &work.waits, log: work.log, stateDir: d.stateDir,
		last: hq.PreviewBuildProgress{TakeID: build.TakeID}, release: d.rt.ZCPVersion, resumed: true, kept: previewKept(build.Parts),
		// Without a timestamp the previews may no longer answer.
		seen: cmp.Or(end.SeenAt, time.Unix(0, 0))}
	report.event("", "", "replay saved end")
	// The hold of the run that died ends with this one; sending needs none.
	release, holdErr := ops.HoldPreview(d.stateDir, build.Number, "build-"+build.ID, time.Now().Add(previewBuildHold))
	if holdErr == nil {
		defer release()
	}
	// A run stopped between its last part and its finish kept a pass without its trees.
	treeErr := report.fillTrees(ctx, previewSourcesOf(d, work.app, build.Repos), nil, &end.PreviewBuildFinish)
	// Once HQ records the pass, a preview of a part it dropped would stand beside the new revision.
	if treeErr == nil && holdErr == nil && d.client != nil && end.Outcome == hq.PreviewBuildPassed {
		report.deleteUntaken(ctx, d, work, end.PreviewBuildFinish)
	}
	finished, err := report.complete(ctx, end.PreviewBuildFinish, treeErr)
	if d.client != nil && work.published != nil {
		work.published()
	}
	if err != nil {
		return fmt.Errorf("send the kept end: %w", err)
	}
	if build.Origin == hq.PreviewBuildAccept {
		if d.client == nil {
			keepAcceptedCopies(ctx, d, work, "Zerops did not answer")
			return nil
		}
		owed, lines := takeAcceptRelease(context.WithoutCancel(ctx), d.stateDir, build, true)
		work.logLines(lines)
		settleAcceptedEnd(ctx, d, work, owed, report.late(), finished.Outcome)
	}
	return nil
}

func keepAcceptedCopies(ctx context.Context, d devGitDeps, work *previewWork, why string) {
	lines := []string{fmt.Sprintf("change #%d: %s, so its dev copies stay: a later accepting build that passes, or the change's merge or drop, ends them", work.build.Number, why)}
	if err := ops.FinishAcceptRelease(context.WithoutCancel(ctx), d.stateDir, work.build.ID); err != nil {
		lines = append(lines, err.Error())
	}
	work.logLines(lines)
}

// previewFinishRepos is each repository of build with its head, as a finish
// names them before any tree is built.
func previewFinishRepos(build hq.PreviewBuild) []hq.FinishRepo {
	repos := make([]hq.FinishRepo, len(build.Repos))
	for i, r := range build.Repos {
		repos[i] = hq.FinishRepo{Repo: r.Repo, Head: r.Head}
	}
	return repos
}

func runPreviewBuild(ctx context.Context, d devGitDeps, hqc hq.Client, work *previewWork, prepared previewPrepared) (hq.PreviewBuildFinish, error) {
	build, bindings := work.build, prepared.bindings
	result := hq.PreviewBuildFinish{Repos: previewFinishRepos(build), Parts: make([]hq.PreviewBuildPart, len(bindings))}
	receipt, repos, err := admitPreviewBuild(ctx, hqc, work, prepared)
	if err != nil {
		return hq.PreviewBuildFinish{}, fmt.Errorf("admit Preview build: %w", err)
	}
	for i := range bindings {
		result.Parts[i] = hq.PreviewBuildPart{PreviewPart: bindings[i].part, Outcome: previewNotRun}
	}
	var owed *acceptRelease
	if build.Origin == hq.PreviewBuildAccept && (receipt.State == hq.PreviewBuildBuilding || receipt.State == hq.PreviewBuildPassed) {
		// HQ answered the Accept's take: the change's dev copies end once
		// the build settles passed, so the person keeps an address to open
		// until its previews answer (DP-34).
		var lines []string
		owed, lines = takeAcceptRelease(ctx, d.stateDir, build, build.State != hq.PreviewBuildQueued)
		work.logLines(lines)
	}
	if receipt.State != hq.PreviewBuildBuilding {
		result.Outcome = receipt.State
		settleAcceptRelease(ctx, d, work, owed, result.Outcome)
		return result, nil
	}
	result.TakeID = receipt.TakeID

	report := work.progress(d, hqc, result.TakeID)
	for _, binding := range bindings {
		report.taken[binding.part.Part] = true
	}
	report.event("", "", "start")
	for i := range bindings {
		if r, ok := repoOf(repos, bindings[i].part.Repo); ok && bindings[i].part.Role == topology.PreviewChanged {
			bindings[i].main = r.Main
		}
	}
	release, err := ops.HoldPreview(d.stateDir, build.Number, "build-"+build.ID, time.Now().Add(previewBuildHold))
	if err != nil {
		return hq.PreviewBuildFinish{}, fmt.Errorf("hold the change's previews: %w", err)
	}
	defer release()
	run := previewRunOf(ctx, d, work, repos, report, prepared.values)
	finished, err := run.build(ctx, bindings, result)
	if err == nil {
		// HQ recorded the outcome and what runs is written: a release left
		// unrun here (a finish HQ did not answer) stays due for the resumed take.
		settleAcceptedEnd(ctx, d, work, owed, report.late(), finished.Outcome)
	}
	return finished, err
}

// settleAcceptedEnd settles what an Accept build owes its change's dev copies once HQ took its end, late or in time.
func settleAcceptedEnd(ctx context.Context, d devGitDeps, work *previewWork, owed *acceptRelease, late bool, outcome hq.PreviewBuildState) {
	if owed != nil && late && outcome == hq.PreviewBuildPassed {
		keepAcceptedCopies(ctx, d, work, "HQ took the end of the build late")
		return
	}
	settleAcceptRelease(ctx, d, work, owed, outcome)
}

// settleAcceptRelease runs what an Accept build owes its change's dev copies
// once HQ recorded the build's outcome. The observer withdraws a build's job
// as soon as a read names it settled, which cancels ctx: the settlement keeps
// ctx's values but not its cancellation, and is bounded on its own.
func settleAcceptRelease(ctx context.Context, d devGitDeps, work *previewWork, owed *acceptRelease, outcome hq.PreviewBuildState) {
	if owed == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), acceptReleaseBound)
	defer cancel()
	work.logLines(releaseAcceptedCopies(ctx, d.stateDir, work.app, owed, outcome, work.read(), d.release))
}

// acceptReleaseBound bounds a settled Accept's release: a read of the Mate's
// state and the branch guard over each copy.
const acceptReleaseBound = 10 * time.Minute

// If the worker dies, the preview pass and the sweep can resume after this limit.
const previewBuildHold = 2 * time.Hour

// repoOf is repos' entry for repo.
func repoOf(repos []hq.BuildRepo, repo string) (hq.BuildRepo, bool) {
	if i := slices.IndexFunc(repos, func(r hq.BuildRepo) bool { return r.Repo == repo }); i >= 0 {
		return repos[i], true
	}
	return hq.BuildRepo{}, false
}

// build runs a taken build to its finish, then writes what runs.
func (r *previewRun) build(ctx context.Context, bindings []previewBinding, result hq.PreviewBuildFinish) (hq.PreviewBuildFinish, error) {
	runErr := r.run(ctx, bindings, &result)
	finished, err := r.report.complete(ctx, result, runErr)
	if err != nil {
		r.withdraw(ctx, err)
	}
	if r.work.published != nil {
		r.work.published()
	}
	return finished, err
}

// admitPreviewBuild takes a queued build — each of its repositories with its
// queued head and its main as the state names it, and the part set — or
// resumes a building one at the repositories and mains it was taken with: the
// take as HQ answered it, and those repositories.
func admitPreviewBuild(ctx context.Context, hqc hq.Client, work *previewWork, prepared previewPrepared) (hq.PreviewBuildReceipt, []hq.BuildRepo, error) {
	build := work.build
	if build.State == hq.PreviewBuildBuilding {
		return hq.PreviewBuildReceipt{State: build.State, TakeID: build.TakeID}, build.Repos, nil
	}
	take := hq.PreviewBuildTake{Parts: make([]hq.PreviewTakePart, len(prepared.bindings))}
	for i, binding := range prepared.bindings {
		take.Parts[i].PreviewPart = binding.part
		if binding.part.Role == topology.PreviewCaller {
			take.Parts[i].Main = binding.main
		}
	}
	answer, err := previewTakeReceipt(ctx, hqc, work, &take, prepared.at)
	if err != nil {
		return hq.PreviewBuildReceipt{}, nil, fmt.Errorf("receive the Preview take: %w", err)
	}
	return answer, take.Repos, nil
}

func (r *previewRun) run(ctx context.Context, bindings []previewBinding, result *hq.PreviewBuildFinish) error {
	if r.report.resumed {
		if err := r.report.require(ctx, "", "", ""); err != nil {
			return fmt.Errorf("resume Preview progress: %w", err)
		}
	}
	parts := make([]previewPart, len(bindings))
	r.parts = parts
	r.result = result
	r.set, r.stages = make([]hq.PreviewPart, len(bindings)), map[string]*platform.ServiceStack{}
	for i := range parts {
		parts[i] = previewPart{binding: bindings[i], result: &result.Parts[i]}
		r.set[i], r.stages[bindings[i].part.Part] = bindings[i].part, bindings[i].stage
	}
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("before Preview pass: %w", err)
		}
		r.readKinds(ctx, parts)
		if err := r.pass(ctx, parts); err != nil {
			return err
		}
		if result.Outcome = previewOutcome(result.Parts); result.Outcome != hq.PreviewBuildUnavailable {
			break
		}
		if !slices.ContainsFunc(parts, func(part previewPart) bool { return !part.settled() }) {
			result.Reason = previewReason("HQ refused the preview version")
			break
		}
		silent := slices.ContainsFunc(parts, func(part previewPart) bool { return !part.settled() && !part.replace })
		retry, err := r.report.unavailableWait(ctx, silent, r.replacements)
		if err != nil {
			return fmt.Errorf("wait for Zerops: %w", err)
		}
		if !retry {
			result.Outcome = hq.PreviewBuildUnavailable
			result.Reason = previewUnansweredReason(parts)
			break
		}
	}
	// A failure beside a waiting part, or an exhausted wait, settles only after the pass.
	if r.report.seen.IsZero() {
		r.report.keep(ctx, *result)
	}
	if err := r.report.fillTrees(ctx, r.previewSources, r.trees, result); err != nil {
		return err
	}
	r.report.deleteUntaken(ctx, r.d, r.work, *result)
	return nil
}

// The last progress report may wait for HQ longer than this zcp lives.
func (r *previewRun) keepSettled(ctx context.Context) {
	if r.result == nil || slices.ContainsFunc(r.result.Parts, func(part hq.PreviewBuildPart) bool {
		return part.Outcome != previewOK && part.Outcome != reviewOutcomeFailed
	}) {
		return
	}
	r.result.Outcome = previewOutcome(r.result.Parts)
	if r.result.Outcome == hq.PreviewBuildPassed {
		for i, repo := range r.result.Repos {
			r.result.Repos[i].BuiltTree = r.trees[repo.Repo]
		}
	}
	r.report.keep(ctx, *r.result)
}

// pass reads the change's preview services, creates every missing one before
// it submits any part, then submits the ready parts before following their
// candidate processes.
func (r *previewRun) pass(ctx context.Context, parts []previewPart) error {
	r.replaced = false
	view := r.readPreviews(ctx)
	var created bool
	// unasked are the parts whose import this pass did not ask: their
	// reason is create's, which a read of the previews would only hide
	// behind "no preview yet".
	unasked := make([]bool, len(parts))
	for i := range parts {
		part := &parts[i]
		if part.settled() || part.imported || view.err != nil || view.of(part.binding.part) != nil {
			continue
		}
		if err := r.advance(ctx, part, seenMissing); err != nil {
			return fmt.Errorf("create the preview of %s: %w", part.result.Part, err)
		}
		created = created || part.imported
		unasked[i] = !part.imported
	}
	if created {
		view = r.readPreviews(ctx)
	}
	type observation struct {
		part *previewPart
		seen previewSeen
	}
	var observed []observation
	for i := range parts {
		part := &parts[i]
		if part.settled() || unasked[i] {
			continue
		}
		seen, err := r.observe(ctx, part, view)
		if err != nil {
			return fmt.Errorf("observe %s: %w", part.result.Part, err)
		}
		if nextPart(part.state, seen) != partToSubmit {
			observed = append(observed, observation{part: part, seen: seen})
			continue
		}
		if err := r.advance(ctx, part, seen); err != nil {
			return fmt.Errorf("run Preview part %s: %w", part.result.Part, err)
		}
	}
	for _, read := range observed {
		if err := r.advance(ctx, read.part, read.seen); err != nil {
			return fmt.Errorf("run Preview part %s: %w", read.part.result.Part, err)
		}
	}
	return r.follow(ctx, parts)
}

type previewProcessReceipt struct {
	part      *previewPart
	deploying bool
	outcome   ops.ProcessOutcome
	err       error
}

// Each waiter reads its own process. The run alone uses the receipts to update
// parts and report progress to HQ.
func (r *previewRun) follow(ctx context.Context, parts []previewPart) error {
	wait, cancel := context.WithCancel(ctx)
	var waiters sync.WaitGroup
	defer func() {
		cancel()
		waiters.Wait()
	}()
	// Each waiter can send one deploy receipt and one terminal receipt.
	receipts := make(chan previewProcessReceipt, 2*len(parts))
	pending := 0
	for i := range parts {
		part := &parts[i]
		if part.state != partBuilding {
			continue
		}
		id := part.found.process
		pending++
		waiters.Go(func() {
			outcome, err := waitPreviewProcess(wait, r.d.client, id, processUntil, func() {
				receipts <- previewProcessReceipt{part: part, deploying: true}
			})
			receipts <- previewProcessReceipt{part: part, outcome: outcome, err: err}
		})
	}
	for pending > 0 {
		select {
		case <-ctx.Done():
			return fmt.Errorf("follow Preview builds: %w", ctx.Err())
		case receipt := <-receipts:
			part := receipt.part
			if receipt.deploying {
				if err := r.advanceDeploy(ctx, part); err != nil {
					return fmt.Errorf("report candidate deploy for %s: %w", part.result.Part, err)
				}
				continue
			}
			pending--
			observed := r.readBuiltCandidate(ctx, part, receipt.outcome, receipt.err)
			if err := r.advance(ctx, part, observed); err != nil {
				return fmt.Errorf("run Preview part %s: %w", part.result.Part, err)
			}
		}
	}
	return nil
}

func (p *previewReport) complete(ctx context.Context, result hq.PreviewBuildFinish, runErr error) (hq.PreviewBuildFinish, error) {
	if runErr != nil {
		// Only a build this run may no longer end leaves its run by an error.
		if previewFinishBlocked(runErr) {
			p.forget()
		}
		return hq.PreviewBuildFinish{}, fmt.Errorf("stopped before its end: %w", runErr)
	}
	for _, part := range result.Parts {
		if kept := p.kept[part.Part]; (part.AppVersionID != "" || part.Outcome == previewOK) && kept != part.AppVersionID {
			p.event(part.Part, part.AppVersionID, "result differs from kept "+kept)
		}
	}
	ended, err := p.finish(ctx, result)
	if err != nil {
		return p.finishRefused(ctx, result, err)
	}
	result.Outcome = ended
	return result, nil
}

// If HQ refuses the evidence, retry with just the outcomes. Marking a pass failed would request a needless repair.
func (p *previewReport) finishRefused(ctx context.Context, result hq.PreviewBuildFinish, cause error) (hq.PreviewBuildFinish, error) {
	const reason = "could not finish the Preview build at HQ"
	reportErr := fmt.Errorf("%s: %w", reason, cause)
	if !previewFinishRefused(cause) || previewFinishBlocked(cause) {
		return hq.PreviewBuildFinish{}, reportErr
	}
	if result.Outcome == hq.PreviewBuildPassed {
		result.Outcome = hq.PreviewBuildUnavailable
	}
	result.Parts = slices.Clone(result.Parts)
	for i := range result.Parts {
		part := &result.Parts[i]
		if part.Outcome == previewNotRun && part.AppVersionID != "" {
			part.Outcome = reviewUnavailable
		}
		part.Reason, part.Probe = "", nil
	}
	p.say(reportErr)
	result.Reason = reason
	result.Repos = slices.Clone(result.Repos)
	for i := range result.Repos {
		result.Repos[i].BuiltTree = ""
	}
	for _, part := range result.Parts {
		if kept := p.kept[part.Part]; (part.AppVersionID != "" || part.Outcome == previewOK) && kept != part.AppVersionID {
			p.event(part.Part, part.AppVersionID, "result differs from kept "+kept)
		}
	}
	ended, err := p.finish(ctx, result)
	if err != nil {
		return hq.PreviewBuildFinish{}, fmt.Errorf("finish the Preview build without its evidence: %w (first refusal: %w)", err, reportErr)
	}
	result.Outcome = ended
	return result, nil
}

func previewFinishBlocked(err error) bool {
	var refused *hq.RefusedError
	if !errors.As(err, &refused) {
		return false
	}
	switch refused.Status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return true
	case http.StatusConflict:
		return refused.Reason == previewBuildEndedReason || refused.Reason == "take_moved" || refused.Code == "revision_moved"
	}
	return false
}

// previewFinishRefused is whether HQ's answer refuses the end itself; every other failure says nothing of it.
func previewFinishRefused(err error) bool {
	var refused *hq.RefusedError
	return errors.As(err, &refused) && refused.Status < http.StatusInternalServerError &&
		refused.Status != http.StatusRequestTimeout && refused.Status != http.StatusTooManyRequests &&
		!hqWaitsForMateUpdate(err)
}

// hqWaitsForMateUpdate is HQ refusing this zcp's version, which says nothing of what was sent.
func hqWaitsForMateUpdate(err error) bool {
	var refused *hq.RefusedError
	return errors.As(err, &refused) && refused.Reason == reasonMateNeedsUpdate
}

// finish sends one end until HQ answers it, and is how HQ ended the build.
func (p *previewReport) finish(ctx context.Context, result hq.PreviewBuildFinish) (hq.PreviewBuildState, error) {
	p.keep(ctx, result)
	for tries := 0; ; tries++ {
		if err := ctx.Err(); err != nil {
			return "", fmt.Errorf("write Preview build: %w", err)
		}
		answer, err := p.hq.FinishPreviewBuild(ctx, p.buildID, result)
		switch {
		case err == nil && answer.BuildID == p.buildID && answer.State != hq.PreviewBuildQueued && answer.State != hq.PreviewBuildBuilding && answer.State != "":
			p.forget()
			return answer.State, nil
		case err == nil:
			err = errors.New("finish receipt does not match the Preview build")
		case previewFinishRefused(err):
			if previewFinishBlocked(err) {
				p.forget()
			}
			return "", fmt.Errorf("write Preview build: finish Preview build: %w", err)
		}
		if err := p.waits.hqAgain(ctx, err, hqRetryDelay(tries)); err != nil {
			return "", fmt.Errorf("retry Preview write: %w", err)
		}
	}
}

// Shutdown may interrupt a read. Its error must never replace a saved result or reset its time.
func (p *previewReport) keep(ctx context.Context, end hq.PreviewBuildFinish) {
	if ctx.Err() != nil {
		return
	}
	if p.seen.IsZero() {
		p.seen = time.Now()
	}
	if p.stateDir == "" {
		return
	}
	if err := ops.KeepPreviewEnd(p.stateDir, p.buildID, ops.PreviewEnd{PreviewBuildFinish: end, SeenAt: p.seen, OrgID: p.hq.OrgID()}); err != nil {
		p.say(err)
	}
}

func (p *previewReport) forget() {
	if p.stateDir == "" {
		return
	}
	if err := ops.ForgetPreviewEnd(p.stateDir, p.buildID); err != nil {
		p.say(err)
	}
}

func (p *previewReport) say(err error) {
	if p.log != nil {
		p.log(fmt.Sprintf("Preview build %s: %v", p.buildID, err))
	}
}

// previewRun is one taken build's run over its part set.
type previewRun struct {
	previewSources
	d    devGitDeps
	work *previewWork
	// trees is the tree built in each repository, as a part of it read it.
	trees map[string]string
	// result is the end the run fills, nil outside run.
	result *hq.PreviewBuildFinish
	// values reads each part's own vault values and setup keys
	// (previewValues).
	values *previewValues
	report *previewReport
	// subdomainHost is the project's, label and domain where its services
	// tell the domain (ops.ProjectSubdomainHost), "" while unread: an address
	// is known before its service exists.
	subdomainHost string
	// view is the run's latest read of the change's preview services.
	view previewView
	// set is the run's part set, the parts its previews' table holds;
	// stages each one's main's preview by part, with the ports the part's
	// own setup serves on (previewBinding.own).
	set    []hq.PreviewPart
	stages map[string]*platform.ServiceStack
	// settleBound replaces previewSettleBound when set (tests).
	settleBound  time.Duration
	replacements int
	replaced     bool
	parts        []previewPart
}

// previewSources is where a build reads its change from: HQ's git alone.
type previewSources struct {
	app string
	// repos are the build's repositories with the heads and mains the take
	// named.
	repos []hq.BuildRepo
	// merged is the change's source in each of its repositories: its head
	// there merged onto that repository's main; plain reads a caller's
	// repository at its main.
	merged map[string]ops.DeploySource
	plain  ops.DeploySource
}

func previewSourcesOf(d devGitDeps, app string, repos []hq.BuildRepo) previewSources {
	sources := previewSources{app: app, repos: repos, merged: map[string]ops.DeploySource{},
		plain: ops.NewHQDeploySource(d.httpClient, hqIdentity(d.rt))}
	for _, r := range repos {
		if hasPreviewBuilds(r.Repo) {
			sources.merged[r.Repo] = ops.NewHQPreviewDeploySource(d.httpClient, hqIdentity(d.rt), r.Main, r.Head)
		}
	}
	return sources
}

// previewRunOf names the sources of a taken build.
func previewRunOf(ctx context.Context, d devGitDeps, work *previewWork, repos []hq.BuildRepo, report *previewReport, values *previewValues) previewRun {
	run := previewRun{previewSources: previewSourcesOf(d, work.app, repos), d: d, work: work, trees: map[string]string{}, report: report, values: values}
	if project, err := d.client.GetProject(ctx, d.rt.ProjectID); err == nil && project != nil {
		run.subdomainHost = project.SubdomainHost
		if !strings.Contains(run.subdomainHost, ".") {
			services, _ := ops.ListProjectServicesDirect(ctx, d.client, d.rt.ProjectID)
			run.subdomainHost = ops.ProjectSubdomainHost(ctx, d.client, run.subdomainHost, services)
		}
	}
	return run
}

// candidate is the name of the app version a part's preview is built as:
// for its build ID and its repository's main and head, a caller's for its
// build ID and its repository's main.
func (r *previewRun) candidate(b previewBinding) string {
	id := r.work.build.ID
	if b.part.Role == topology.PreviewCaller {
		return previewCandidateName(id, b.main, b.main)
	}
	own, _ := repoOf(r.repos, b.part.Repo)
	return previewCandidateName(id, own.Main, own.Head)
}

// commit is the commit a part's preview is built from: its repository's head
// for a part the change touches, its repository's main for a caller.
func (r *previewRun) commit(b previewBinding) string {
	if b.part.Role == topology.PreviewCaller {
		return b.main
	}
	repo, _ := repoOf(r.repos, b.part.Repo)
	return repo.Head
}

// source is where a part's preview is built from: its repository's head
// merged onto that repository's main for a part the change touches, its
// repository's main for a caller.
func (r *previewRun) source(b previewBinding) ops.DeploySource {
	if b.part.Role == topology.PreviewCaller {
		return pinnedSource{DeploySource: r.plain, commit: b.main}
	}
	return r.merged[b.part.Repo]
}

// pinnedSource reads commit whatever commit it is asked for: a caller's
// candidate is deployed under its candidate name, which is no commit, and
// built from its repository's main.
type pinnedSource struct {
	ops.DeploySource
	commit string
}

func (s pinnedSource) Open(ctx context.Context, repository, _ string) (ops.CommitSource, error) {
	return s.DeploySource.Open(ctx, repository, s.commit)
}

// HQ expires a take after this long without progress.
const previewSilenceEnds = 45 * time.Minute

func (p *previewReport) fillTrees(ctx context.Context, sources previewSources, read map[string]string, end *hq.PreviewBuildFinish) error {
	if end.Outcome != hq.PreviewBuildPassed {
		return nil
	}
	for tries := 0; ; tries++ {
		why, err := sources.builtTrees(ctx, read, end.Repos)
		if err != nil && ctx.Err() == nil {
			p.say(errors.New(maskReviewLogCredentials(err.Error())))
		}
		if why != "" {
			end.Outcome, end.Reason = hq.PreviewBuildUnavailable, why
			return nil
		}
		if err == nil {
			return nil
		}
		if ctx.Err() == nil && time.Since(cmp.Or(p.heard, p.seen)) >= previewSilenceEnds {
			end.Outcome, end.Reason = hq.PreviewBuildUnavailable, previewReason(maskReviewLogCredentials(err.Error()))
			return nil
		}
		if err := p.waits.hqAgain(ctx, err, hqRetryDelay(tries)); err != nil {
			return fmt.Errorf("wait for the built trees: %w", err)
		}
	}
}

// builtTrees uses the trees that the parts read and merges any remaining heads onto their taken mains.
// A reason ends the check. An error gives the journal the cause and, without a reason, calls for another read.
func (s previewSources) builtTrees(ctx context.Context, read map[string]string, repos []hq.FinishRepo) (string, error) {
	if len(repos) == 0 {
		return "the Preview build names no repository", nil
	}
	for i := range repos {
		if !hasPreviewBuilds(repos[i].Repo) || repos[i].BuiltTree != "" {
			continue
		}
		tree := read[repos[i].Repo]
		if tree == "" {
			var err error
			if tree, err = s.mergedTree(ctx, repos[i].Repo); err != nil {
				err = fmt.Errorf("read the built tree of %s: %w", repos[i].Repo, err)
				var treeConflict *ops.MergeConflictError
				switch {
				case errors.As(err, &treeConflict):
					return previewReason(treeConflict.Error()), err
				case platform.ClassOf(err) == platform.ClassRefused:
					return previewReason("HQ refused the built tree of " + repos[i].Repo), err
				}
				return "", err
			}
		}
		if tree == "" {
			return previewReason("the change removes the zerops.yaml of the repository " + repos[i].Repo), nil
		}
		repos[i].BuiltTree = tree
	}
	return "", nil
}

// An empty tree here means the change removes the configuration on main.
// If neither revision has a configuration, the repository builds no part but still has a merged tree.
func (s previewSources) mergedTree(ctx context.Context, repo string) (string, error) {
	source := s.merged[repo]
	if source == nil {
		return "", fmt.Errorf("the build names no source of %s", repo)
	}
	opened, err := source.Open(ctx, s.app+"/"+repo, "")
	var unconfigured *ops.MissingDeployConfigError
	switch {
	case err == nil:
		_ = opened.Archive.Close()
		return opened.Tree, nil
	case !errors.As(err, &unconfigured):
		return "", err
	}
	merged := unconfigured.Tree
	own, _ := repoOf(s.repos, repo)
	main, err := s.plain.Open(ctx, s.app+"/"+repo, own.Main)
	switch {
	case err == nil:
		_ = main.Archive.Close()
		return "", nil
	case errors.As(err, &unconfigured):
		return merged, nil
	}
	return "", err
}

// previewView is one read of the project's services and which of them are
// previews.
type previewView struct {
	services []platform.ServiceStack
	previews []ops.PreviewService
	err      error
	change   hq.PreviewBuild
	app      string
}

func (r *previewRun) readPreviews(ctx context.Context) previewView {
	r.view = readPreviewView(ctx, r.d, r.work)
	return r.view
}

func readPreviewView(ctx context.Context, d devGitDeps, work *previewWork) previewView {
	view := previewView{change: work.build, app: work.app}
	view.services, view.err = ops.ListProjectServicesDirect(ctx, d.client, d.rt.ProjectID)
	if view.err == nil {
		view.previews, view.err = ops.ReadPreviewMarks(ctx, d.client, view.services)
	}
	return view
}

// of is the change's preview of part, found by its mark.
func (v previewView) of(part hq.PreviewPart) *ops.PreviewService {
	for i := range v.previews {
		mark := v.previews[i].Mark
		if mark.Of(v.app, v.change.Number) && mark.Part == part.Part && mark.Role == part.Role {
			return &v.previews[i]
		}
	}
	return nil
}

// previewPart is one part of a run: its state, its preview service, its last
// read and its result.
type previewPart struct {
	binding previewBinding
	state   previewPartState
	// imported: this run asked for the part's service; it is never imported
	// again, only read for.
	imported bool
	replace  bool
	upload   string
	svc      *platform.ServiceStack
	mark     topology.PreviewMark
	found    reviewVersion
	source   reviewReadySource
	reason   string // why the part waits or failed
	// said is the error Zerops last gave the part's build request, and
	// saidTimes how many requests in a row it gave it to.
	said      string
	saidTimes int
	result    *hq.PreviewBuildPart
}

func (p *previewPart) settled() bool {
	return p.state == partPassed || p.state == partFailed || p.state == partUnavailable
}

// zeropsFailedBuild is why a part whose candidate's build Zerops itself failed
// waits to be built again.
const zeropsFailedBuild = "Zerops itself failed the build, not the change"

// previewUnansweredReason is the end of a build whose tries are spent: each
// part still waiting, why, and the Zerops process it waited on (RB-RETRY).
func previewUnansweredReason(parts []previewPart) string {
	// The parts and their processes come first, so the reason's length bound
	// cuts the whys, never a process id.
	var waiting, why []string
	lead := zeropsFailedBuild
	for i := range parts {
		part := &parts[i]
		if part.settled() || part.reason == "" {
			continue
		}
		line := part.result.Part
		if id := part.found.process; id != "" {
			line += " (Zerops process " + id + ")"
		}
		waiting = append(waiting, line)
		if part.reason != zeropsFailedBuild {
			lead = "a part's preview did not answer"
		}
		why = append(why, part.result.Part+": "+part.reason)
	}
	if len(waiting) == 0 {
		return "a part's preview did not answer"
	}
	if lead == zeropsFailedBuild {
		return previewReason(lead + ": " + strings.Join(waiting, ", "))
	}
	return previewReason(lead + ": " + strings.Join(waiting, ", ") + ". " + strings.Join(why, "; "))
}

// wait is an observation that leaves the part to another pass, and why.
func (p *previewPart) wait(seen previewSeen, reason string) previewSeen {
	p.reason = reason
	return seen
}

func (r *previewRun) readCandidate(ctx context.Context, part *previewPart) (*platform.ServiceStack, reviewVersion, error) {
	kept := r.report.kept[part.result.Part]
	choice, err := ops.ReadPreviewVersion(ctx, r.d.client, r.d.rt.ProjectID, part.svc.ID, r.candidate(part.binding), kept)
	if err != nil {
		return nil, reviewVersion{}, fmt.Errorf("read the candidate of %s: %w", part.result.Part, err)
	}
	found := previewChoice(choice)
	if part.binding.unconfirmedMain && kept != "" {
		confirmed, err := choice.Confirms(ctx, r.candidate(part.binding))
		if err != nil {
			return nil, reviewVersion{}, fmt.Errorf("read the caller of %s: %w", part.result.Part, err)
		}
		if !confirmed {
			return nil, reviewVersion{}, fmt.Errorf("the candidate of %s does not confirm version %s", part.binding.part.Part, kept)
		}
	}
	return choice.Service, found, nil
}

func previewChoice(choice ops.PreviewVersion) reviewVersion {
	v := choice.Version
	found := reviewVersion{seen: seenInactive, id: v.ID, process: choice.Process, status: v.Status, build: v.Build, unready: choice.Unready}
	switch choice.Action {
	case ops.PreviewCreate, ops.PreviewSettle:
		found.seen = seenAbsent
	case ops.PreviewAsk:
		found.seen = seenUploading
	case ops.PreviewFollow:
		found.seen = seenLive
	case ops.PreviewActive:
		found.seen = seenActive
	case ops.PreviewFailed:
		found.seen = seenFailed
	case ops.PreviewReplace:
		found.seen = seenUnbuilt
	case ops.PreviewWait:
	}
	return found
}

func (r *previewRun) namingError(ctx context.Context, part *previewPart, err error) (previewSeen, error) {
	if ctx.Err() != nil || previewFinishBlocked(err) || !previewFinishRefused(err) {
		return seenNothing, err
	}
	r.report.say(err)
	return part.wait(namingRefused, "HQ refused the preview version"), nil
}

func (r *previewRun) adopt(ctx context.Context, part *previewPart, found reviewVersion) error {
	name := part.result.Part
	previous := r.report.kept[name]
	if previous == found.id || previous == "" && found.seen == seenFailed {
		return nil
	}
	phase := reviewPhaseBuild
	if found.seen == seenActive && r.report.phase(name) == "" {
		phase = previewPhaseHealth
	}
	if err := r.report.confirm(ctx, name, phase); err != nil {
		return err
	}
	if r.report.kept[name] != previous {
		return nil
	}
	r.report.event(name, found.id, "adopt")
	return r.report.name(ctx, name, found.id, previous)
}

// observe is what one read shows of the part.
func (r *previewRun) observe(ctx context.Context, part *previewPart, view previewView) (previewSeen, error) {
	if view.err != nil {
		return part.wait(seenNothing, "could not read the change's preview services"), nil //nolint:nilerr // the part waits and says why
	}
	preview := view.of(part.binding.part)
	if preview == nil {
		// Only the pass's first step imports: a part whose import was not
		// asked, or whose service is not there yet, is read again later.
		return part.wait(seenNothing, "the change has no preview of the part yet"), nil
	}
	svc := &preview.Service
	part.svc, part.mark, part.result.Service = svc, preview.Mark, svc.Name
	part.source = r.readySource(part)
	read, found, err := r.readCandidate(ctx, part)
	if err != nil {
		return part.wait(seenNothing, "could not read the preview's candidate"), nil //nolint:nilerr // the part waits and says why
	}
	if (found.seen == seenActive || found.seen == seenLive || found.seen == seenUnbuilt) && r.report.kept[part.result.Part] == "" {
		if err := r.adopt(ctx, part, found); err != nil {
			return r.namingError(ctx, part, err)
		}
		if read, found, err = r.readCandidate(ctx, part); err != nil {
			return part.wait(seenNothing, "could not read the kept version"), nil //nolint:nilerr // the part waits and says why
		}
	}
	if found.seen == seenActive && part.state == partUnread {
		// The candidate is the active version (P5), but the preview pass, a
		// person or a stop still running may have stopped its service: wait
		// out its processes and start it, as P7 does, so the probe
		// checks the candidate rather than a stopped service (RB-CURRENT).
		part.svc = read
		if waited, err := r.settle(ctx, part, r.reportWaiting); err != nil || waited != submitAccepted {
			return waited, err
		}
		if stopped := part.svc.Status.Stands() == platform.RunStopped; stopped {
			if seen, started := r.start(ctx, part, read.ID); !started {
				return seen, nil
			}
		}
		// Read again whether or not it started: a deploy that ran during the
		// wait may have made another version active.
		if read, found, err = r.readCandidate(ctx, part); err != nil {
			return part.wait(seenNothing, "could not read the preview's candidate"), nil //nolint:nilerr // the part waits and says why
		}
	}
	part.svc, part.found = read, found
	part.result.AppVersionID, part.result.Probe = found.id, nil
	if found.seen == seenInactive {
		return part.wait(seenInactive, "the named candidate is neither serving nor building"), nil
	}
	if found.seen == seenUnbuilt {
		return part.wait(seenUnbuilt, zeropsFailedBuild), nil
	}
	return found.seen, nil
}

// readySource is where part's candidate is read and prepared from for its
// preview service, wired as this run wires it.
func (r *previewRun) readySource(part *previewPart) reviewReadySource {
	return reviewReadySource{source: r.source(part.binding), binding: part.binding,
		path: new(string), tree: new(string), check: &ops.ReviewReadiness{}, serves: new(int),
		wire: r.wire, shared: r.sharedInBuild}
}

// advance applies observations and leaves building parts for follow.
func (r *previewRun) advance(ctx context.Context, part *previewPart, seen previewSeen) error {
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("advance Preview part: %w", err)
		}
		part.state = nextPart(part.state, seen)
		var err error
		switch part.state {
		case partUnread, partSubmitted, partUnavailable:
			part.replace = seen == seenUnbuilt
			r.report.event(part.result.Part, r.report.kept[part.result.Part], "wait "+part.reason)
			part.result.Outcome, part.result.Phase, part.result.Reason = reviewUnavailable, "", part.reason
			return nil
		case partToCreate:
			seen = r.create(ctx, part)
		case partToSubmit:
			seen, err = r.submit(ctx, part)
		case partBuilding:
			r.report.event(part.result.Part, part.found.id, "follow "+part.found.process)
			return r.report.step(ctx, part.result.Part, reviewPhaseBuild, previewStarted)
		case partProbing:
			r.report.event(part.result.Part, part.found.id, "follow active version")
			seen, err = r.check(ctx, part)
		case partPassed:
			part.result.Outcome, part.result.Phase, part.result.Reason = previewOK, "", ""
			r.keepSettled(ctx)
			return r.report.step(ctx, part.result.Part, previewPhaseHealth, previewPassed)
		case partFailed:
			return r.fail(ctx, part, seen)
		}
		if err != nil {
			return err
		}
	}
}

// create imports the part's preview service under the first free name, the
// project's names read again first: the run chooses and imports one name at a
// time.
func (r *previewRun) create(ctx context.Context, part *previewPart) previewSeen {
	services, err := ops.ListProjectServicesDirect(ctx, r.d.client, r.d.rt.ProjectID)
	if err != nil {
		return part.wait(importUnasked, "could not read the project's services")
	}
	build := r.work.build
	name, free := topology.PreviewServiceName(part.binding.part.Part, build.Number, func(name string) bool {
		return slices.ContainsFunc(services, func(svc platform.ServiceStack) bool { return svc.Name == name })
	})
	if !free {
		return part.wait(importRefused, fmt.Sprintf("no hostname is free for the preview of %s: %sc%d and its nine variants are taken",
			part.binding.part.Part, strings.TrimSuffix(part.binding.part.Part, "stage"), build.Number))
	}
	vault, err := r.vault(ctx, part.binding)
	if err != nil {
		return part.wait(importUnasked, "could not read the part's own vault values: "+previewReason(err.Error()))
	}
	closed, err := partClosed(r.d.stateDir, part.binding.part.Part, services)
	if err != nil {
		return part.wait(importUnasked, "could not read the part's public access: "+previewReason(err.Error()))
	}
	mark := topology.PreviewMark{Number: build.Number, Part: part.binding.part.Part, Role: part.binding.part.Role, App: r.app}
	err = ops.ImportPreviewService(ctx, r.d.client, r.d.rt.ProjectID, name,
		part.binding.stage.ServiceStackTypeInfo.ServiceStackTypeVersionName, mark, vault, part.binding.http && !closed, max(1, part.binding.containers))
	if err == nil || platform.IsUncertain(err) || platform.ClassOf(err) == platform.ClassUnreachable {
		part.imported = true
		return part.wait(importAsked, "")
	}
	if platform.ClassOf(err) == platform.ClassRefused {
		return part.wait(importRefused, previewReason(err.Error()))
	}
	return part.wait(importUnasked, "could not import the preview service: "+previewReason(err.Error()))
}

func (r *previewRun) recordVersion(ctx context.Context, part *previewPart, res ops.CommitDeployResult) {
	record := ops.PreviewRecord{Part: part.binding.part.Part, AppVersionID: res.AppVersionID, Commit: r.commit(part.binding), Calls: part.binding.part.Calls}
	if err := ops.RecordPreview(ctx, r.d.stateDir, part.svc.ID, &record); err != nil && r.report.log != nil {
		r.report.log(fmt.Sprintf("Preview build %s: record %s: %v", r.report.buildID, part.svc.Name, err))
	}
	if err := ops.RecordVersionPages(ctx, r.d.stateDir, part.svc.ID, part.binding.part.Setup, res); err != nil && r.report.log != nil {
		r.report.log(fmt.Sprintf("Preview build %s: %s: %v", r.report.buildID, part.svc.Name, err))
	}
}

// submit starts the part's build into its preview service, started first
// where it was stopped.
func (r *previewRun) submit(ctx context.Context, part *previewPart) (previewSeen, error) {
	name := part.result.Part
	if err := r.report.confirm(ctx, name, reviewPhaseBuild); err != nil {
		return r.namingError(ctx, part, fmt.Errorf("report build start: %w", err))
	}
	waited := false
	if seen, err := r.settle(ctx, part, func(context.Context, *previewPart) error {
		waited = true
		return nil
	}); err != nil || seen != submitAccepted {
		return seen, err
	}
	if part.svc.Status.Stands() == platform.RunStopped {
		waited = true
		if seen, started := r.start(ctx, part, part.svc.ID); !started {
			return seen, nil
		}
	}
	if waited {
		svc, found, err := r.readCandidate(ctx, part)
		if err != nil {
			return part.wait(submitUnasked, "could not read the preview after the wait"), nil //nolint:nilerr // the part waits and says why
		}
		if found.seen == seenLive || found.seen == seenActive {
			if err := r.adopt(ctx, part, found); err != nil {
				return r.namingError(ctx, part, err)
			}
			if r.report.kept[name] != found.id {
				return part.wait(submitUnasked, "HQ keeps another preview version"), nil
			}
			part.svc, part.found = svc, found
			part.result.AppVersionID = found.id
			return found.seen, nil
		}
	}
	// Every build applies the part's own vault values again, so a vault edit
	// reaches the change's previews at their next build.
	vault, err := r.vault(ctx, part.binding)
	if err == nil {
		err = ops.ApplyPreviewVault(ctx, r.d.client, part.svc.ID, vault)
	}
	if err != nil {
		return part.wait(submitUnasked, "could not apply the part's own vault values to its preview: "+previewReason(err.Error())), nil
	}
	previous := r.report.kept[name]
	choice, opened, err := ops.PreparePreview(ctx, r.d.client, r.d.rt.ProjectID, part.source, ops.CommitDeployRequest{
		ServiceID: part.svc.ID, Hostname: part.svc.Name, Setup: part.binding.part.Setup,
		Repository: r.app + "/" + part.binding.part.Repo, Commit: r.candidate(part.binding),
	}, previous, r.replaced || r.replacements < previewReplacementRounds)

	if err == nil {
		id := choice.Version.ID
		switch choice.Action {
		case ops.PreviewCreate, ops.PreviewReplace:
			if choice.Action == ops.PreviewReplace && !r.replaced {
				r.replacements++
				r.replaced = true
			}
			part.upload = id
			if err := r.report.name(ctx, name, id, previous); err != nil {
				return r.namingError(ctx, part, err)
			}
		case ops.PreviewAsk:
		case ops.PreviewActive, ops.PreviewFollow, ops.PreviewFailed:
			if err := r.adopt(ctx, part, previewChoice(choice)); err != nil {
				return r.namingError(ctx, part, err)
			}
			return r.followVersion(ctx, part, opened.PageFile), nil
		case ops.PreviewWait, ops.PreviewSettle:
			if choice.Process != "" && r.replacements >= previewReplacementRounds {
				part.found = previewChoice(choice)
				return part.wait(seenUnbuilt, zeropsFailedBuild), nil
			}
			return part.wait(submitUnasked, "the preview version is unsettled"), nil
		}
		if r.report.kept[name] != id {
			return r.followVersion(ctx, part, opened.PageFile), nil
		}
		if err := ctx.Err(); err != nil {
			return seenNothing, fmt.Errorf("before asking for version %s: %w", id, err)
		}
		if choice.Action == ops.PreviewAsk {
			r.report.event(name, id, "ask again")
		} else {
			r.report.event(name, id, "ask")
		}
		part.result.AppVersionID, part.result.Commit, part.result.Main = id, r.commit(part.binding), part.binding.main

		var process *platform.Process
		process, err = r.d.client.BuildAndDeployAppVersion(ctx, id, opened.ZeropsYaml, part.binding.part.Setup)
		if err == nil && process != nil && process.ID != "" {
			part.found = reviewVersion{seen: seenLive, id: id, process: process.ID}
			r.recordVersion(ctx, part, ops.CommitDeployResult{AppVersionID: id, ProcessID: process.ID, PageFile: opened.PageFile})
			return submitAccepted, nil
		}
		if err == nil || platform.AppVersionRefusal(err) == platform.VersionAlreadyAsked || platform.AppVersionRefusal(err) == platform.VersionMissing || platform.ClassOf(err) != platform.ClassRefused {
			seen := r.followVersion(ctx, part, opened.PageFile)
			if said := platform.ServerAnswer(err); said != "" && seen == submitLost {
				return r.unstarted(part, said, opened.ZeropsYaml), nil
			}
			return seen, nil
		}
	}
	return r.unsubmitted(ctx, part, err), nil
}

// unsubmitted is a candidate that was not built for err: what it means for the
// part, in the words people read on the change's card.
func (r *previewRun) unsubmitted(ctx context.Context, part *previewPart, err error) previewSeen {
	var conflict *ops.MergeConflictError
	if errors.As(err, &conflict) {
		return part.wait(submitRefused, previewReason(conflict.Error()))
	}
	var unrelated *ops.UnrelatedHistoryError
	if errors.As(err, &unrelated) {
		return part.wait(submitRefused, previewReason(unrelated.Error()))
	}
	var setupErr *reviewSetupError
	if errors.As(err, &setupErr) {
		return part.wait(submitRefused, previewReason(setupErr.Error()))
	}
	if reason := r.fetchFailure(ctx, part.result.Part, err); reason != "" {
		if platform.ClassOf(err) == platform.ClassRefused {
			return part.wait(submitRefused, reason)
		}
		return part.wait(submitUnasked, reason)
	}
	said := maskReviewLogCredentials(platform.WordsOf(err))
	refused := platform.ClassOf(err) == platform.ClassRefused
	submitted := previewReason("could not start the Preview build: " + said)
	if refused && said != "" {
		// People read the reason on the change's card, which names the failed check.
		submitted = previewReason(strings.ToUpper(said[:1]) + said[1:])
	}
	if ctx.Err() == nil && r.report.log != nil {
		r.report.log(fmt.Sprintf("Preview build %s, part %s: %s", r.report.buildID, part.result.Part, said))
	}
	var source *ops.SourceError
	if ctx.Err() == nil && (refused || errors.As(err, &source) && platform.ClassOf(err) != platform.ClassUnreachable) {
		// The source cannot be built, or Zerops refused what the candidate
		// carried: no wait changes git's, the tree's or Zerops's answer.
		return part.wait(submitRefused, submitted)
	}

	return part.wait(submitUnasked, submitted)
}

// previewSameAnswers is how many times in a row Zerops gives the same error to
// a build request before the part fails with it: about four minutes of tries.
const previewSameAnswers = 6

// unstarted is a build request that Zerops answered with an error of its own,
// said, while its version still waits. Every other call of the pass was
// answered, so the same error again and again is about this build. Where the
// build's own yaml explains the error, the part fails with that at once.
func (r *previewRun) unstarted(part *previewPart, said, yaml string) previewSeen {
	said = maskReviewLogCredentials(said)
	if r.report.log != nil {
		r.report.log(fmt.Sprintf("Preview build %s, part %s: Zerops did not start the build: %s", r.report.buildID, part.result.Part, said))
	}
	if why := ops.TooManyRedirects(yaml, part.binding.part.Setup); why != "" {
		return part.wait(submitRefused, previewReason(why))
	}
	if part.said != said {
		part.said, part.saidTimes = said, 0
	}
	part.saidTimes++
	seen := submitLost
	if part.saidTimes >= previewSameAnswers {
		seen = submitRefused
	}
	return part.wait(seen, previewReason("Zerops did not start the build: "+said))
}

func (r *previewRun) followVersion(ctx context.Context, part *previewPart, pages *string) previewSeen {
	svc, found, err := r.readCandidate(ctx, part)
	if err != nil {
		return part.wait(submitLost, "could not read the kept preview version")
	}
	part.svc, part.found = svc, found
	part.result.AppVersionID = found.id
	if found.seen == seenLive || found.seen == seenActive {
		r.recordVersion(ctx, part, ops.CommitDeployResult{AppVersionID: found.id, PageFile: pages})
		return found.seen
	}
	if found.seen == seenFailed {
		return seenFailed
	}
	if found.seen == seenUnbuilt {
		return part.wait(seenUnbuilt, zeropsFailedBuild)
	}
	return part.wait(submitLost, "the kept version has not finished building")
}

// settle waits out the preview service's live processes, oldest first, then
// reads its status again. Zerops runs a service's processes one after
// another, so a build asked while a stop runs (the preview pass stops an idle
// preview) starts on the stopped service and never deploys; read once the
// stop ended (stopEnded: the service reads STOPPING past its process), the
// service is started first. The run holds the change's
// previews (ops.HoldPreview), so no stop of the pass begins after this read.
// waiting, when set, is told before the first wait: a part that has reported
// nothing yet reports then, so HQ's report deadline sees the run move.
func (r *previewRun) settle(ctx context.Context, part *previewPart, waiting func(context.Context, *previewPart) error) (previewSeen, error) {
	live, err := ops.ProjectActivity(ctx, r.d.client, r.d.rt.ProjectID, map[string]string{part.svc.ID: part.svc.Name})
	if err != nil {
		return part.wait(submitUnasked, "could not read the preview service's processes"), nil //nolint:nilerr // the part waits and says why
	}
	ops := live[part.svc.Name]
	if len(ops) > 0 && waiting != nil {
		if err := waiting(ctx, part); err != nil {
			return seenNothing, fmt.Errorf("report the wait for the preview service: %w", err)
		}
	}
	for i := len(ops) - 1; i >= 0; i-- {
		if _, err := waitPreviewProcess(ctx, r.d.client, ops[i].ProcessID, processUntil, nil); err != nil {
			var bound *previewWaitBoundError
			if errors.As(err, &bound) {
				return r.processBound(ctx, part, "the preview service's earlier process", bound), nil
			}
			return part.wait(submitUnasked, "Zerops did not answer about the preview service's processes"), nil
		}
	}
	svc, err := stopEnded(ctx, r.d.client, part.svc.ID)
	if err != nil {
		return part.wait(submitUnasked, previewReason("could not read the preview service: "+err.Error())), nil //nolint:nilerr // the part waits and says why
	}
	part.svc.Status = svc.Status
	return submitAccepted, nil
}

// reportWaiting reports the part's build started before a run waits out the
// processes of a preview whose candidate is active, as a submit does before
// its own wait; check then advances it to the candidate's deploy and health.
func (r *previewRun) reportWaiting(ctx context.Context, part *previewPart) error {
	return r.report.step(ctx, part.result.Part, reviewPhaseBuild, previewStarted)
}

// cancelStuck asks Zerops to cancel a process past its limit, so the service's
// later processes are not queued behind it, and says what came of it.
func (r *previewRun) cancelStuck(ctx context.Context, id string) string {
	if _, err := ops.CancelProcess(ctx, r.d.client, id); err != nil {
		return fmt.Sprintf("its cancel did not go through: %v", err)
	}
	return "zcp asked Zerops to cancel it"
}

// start starts a stopped preview service and waits for the start to end;
// a start that did not end answers what the part saw.
func (r *previewRun) start(ctx context.Context, part *previewPart, id string) (previewSeen, bool) {
	process, err := r.d.client.StartService(ctx, id)
	if err != nil {
		return part.wait(submitUnasked, "could not start the stopped preview service"), false
	}
	if process == nil || process.ID == "" {
		return submitAccepted, true
	}
	outcome, err := waitPreviewProcess(ctx, r.d.client, process.ID, processUntil, nil)
	if err != nil {
		var bound *previewWaitBoundError
		if errors.As(err, &bound) {
			return r.processBound(ctx, part, "the preview service's start", bound), false
		}
		return part.wait(submitUnasked, "could not start the stopped preview service"), false
	}
	if outcome != ops.ProcessFinished {
		return part.wait(submitUnasked, "the stopped preview service's start "+string(outcome)), false
	}
	return submitAccepted, true
}

// readBuiltCandidate reads the service after a terminal process receipt.
func (r *previewRun) readBuiltCandidate(ctx context.Context, part *previewPart, outcome ops.ProcessOutcome, waitErr error) previewSeen {
	if waitErr != nil {
		step := r.report.phase(part.result.Part)
		if step == "" {
			step = reviewPhaseBuild
		}
		var bound *previewWaitBoundError
		if errors.As(waitErr, &bound) {
			return r.processBound(ctx, part, "the candidate's "+step, bound)
		}
		return part.wait(seenNothing, fmt.Sprintf("Zerops did not answer about the candidate's %s", step))
	}
	svc, found, err := r.readCandidate(ctx, part)
	if err != nil {
		return part.wait(seenNothing, "could not read the deployed candidate")
	}
	if part.found.id != r.report.kept[part.result.Part] && r.report.kept[part.result.Part] != "" {
		return part.wait(seenInactive, "HQ keeps another preview version")
	}
	part.svc, part.found = svc, found
	switch {
	case found.seen == seenUnbuilt:
		return part.wait(seenUnbuilt, zeropsFailedBuild)
	case found.seen == seenFailed || outcome != ops.ProcessFinished:
		return seenFailed
	case found.seen == seenActive:
		return seenActive
	default:
		return part.wait(seenInactive, "the built candidate is not active")
	}
}

// check probes the active candidate. The service now runs this application's
// version, so a mark an earlier zcp wrote without an application names it.
func (r *previewRun) check(ctx context.Context, part *previewPart) (previewSeen, error) {
	name := part.result.Part
	if part.mark.App == "" {
		if err := ops.NamePreviewApp(ctx, r.d.client, part.svc.ID, r.app); err != nil {
			return part.wait(probeUnverified, "could not mark the preview as this application's: "+previewReason(err.Error())), nil
		}
	}
	if r.report.phase(name) == reviewPhaseBuild {
		if err := r.advanceDeploy(ctx, part); err != nil {
			return seenNothing, fmt.Errorf("report the observed deploy: %w", err)
		}
	}
	part.result.AppVersionID = part.found.id
	if part.result.Commit == "" {
		part.result.Commit, part.result.Main = r.commit(part.binding), part.binding.main
	}
	if err := r.report.step(ctx, name, reviewPhaseDeploy, previewPassed); err != nil {
		return seenNothing, fmt.Errorf("report deploy completion: %w", err)
	}
	if err := r.report.step(ctx, name, previewPhaseHealth, previewStarted); err != nil {
		return seenNothing, fmt.Errorf("report health check start: %w", err)
	}
	if kept := r.report.kept[name]; kept != "" && kept != part.result.AppVersionID {
		return part.wait(probeUnverified, "HQ keeps another preview version"), nil
	}
	outcome, reason := r.probe(ctx, part)
	switch outcome {
	case previewOK:
		return probeHealthy, nil
	case reviewOutcomeFailed:
		return part.wait(probeUnhealthy, previewReason(reason)), nil
	default:
		return part.wait(probeUnverified, reason), nil
	}
}

// advanceDeploy reports that the part's build passed and its deploy started.
func (r *previewRun) advanceDeploy(ctx context.Context, part *previewPart) error {
	if err := r.report.step(ctx, part.result.Part, reviewPhaseBuild, previewPassed); err != nil {
		return fmt.Errorf("report build completion: %w", err)
	}
	return r.report.step(ctx, part.result.Part, reviewPhaseDeploy, previewStarted)
}

// fail settles a part by the observation that failed it.
func (r *previewRun) fail(ctx context.Context, part *previewPart, seen previewSeen) error {
	name, phase := part.result.Part, reviewPhaseBuild
	if seen == probeUnhealthy {
		phase = previewPhaseHealth
	}
	reported := r.report.phase(name)
	if seen == importRefused {
		phase = reviewPhaseDeploy
	}
	if seen == seenStuck {
		phase = cmp.Or(reported, phase)
	}
	if seen == seenFailed {
		phase = reviewFailurePhase(part.found.status)
		if previewPhaseOrder(reported) > previewPhaseOrder(phase) {
			phase = reported
		}
		part.reason = r.failureReason(ctx, part, part.found.status)
	}
	// The failure is written down before HQ hears of the phases that led to it.
	part.result.Outcome, part.result.Phase, part.result.Reason = reviewOutcomeFailed, phase, part.reason
	r.keepSettled(ctx)
	if seen == importRefused {
		if err := r.report.step(ctx, name, reviewPhaseBuild, previewStarted); err != nil {
			return fmt.Errorf("report build start for the part without a service: %w", err)
		}
		if err := r.advanceDeploy(ctx, part); err != nil {
			return fmt.Errorf("report deploy start for the part without a service: %w", err)
		}
	}
	if seen == seenFailed {
		if phase == reviewPhaseDeploy && reported == reviewPhaseBuild {
			if err := r.advanceDeploy(ctx, part); err != nil {
				return fmt.Errorf("report deploy start for the failed candidate: %w", err)
			}
		}
		if err := r.report.step(ctx, name, phase, previewStarted); err != nil {
			return fmt.Errorf("report %s start for the failed candidate: %w", phase, err)
		}
	}
	return r.report.step(ctx, name, phase, reviewOutcomeFailed)
}

func (r *previewRun) fetchFailure(ctx context.Context, part string, err error) string {
	var fetch *ops.PreviewFetchError
	if !errors.As(err, &fetch) {
		return ""
	}
	if ctx.Err() == nil && r.report.log != nil {
		r.report.log(fmt.Sprintf("Preview build %s, part %s: %v", r.report.buildID, part, err))
	}
	return "could not fetch the Preview source from HQ"
}

// failureReason reads a failed version's reason from the owner of its failed
// phase. A version that failed to deploy was built: its container's runtime
// log and the readiness check it did not pass say why, not its build log.
func (r *previewRun) failureReason(ctx context.Context, part *previewPart, status platform.VersionStatus) string {
	if status.Cancelled() {
		return previewReason("the build was cancelled")
	}
	versionID := part.result.AppVersionID
	var line string
	if !status.Is(platform.BuildStatusDeployFailed) {
		lines, err := ops.FetchVersionBuildLogs(ctx, r.d.client, r.d.logFetcher, r.d.rt.ProjectID, part.svc.Name, versionID, 200)
		if err == nil {
			line = ops.BuildFailureLine(lines)
		}
	} else {
		created := containerCreationAnchor(&platform.AppVersionEvent{Build: part.found.build})
		lines, err := ops.FetchVersionRuntimeLogs(ctx, r.d.client, r.d.logFetcher, r.d.rt.ProjectID, part.svc.ID, created)
		if err == nil {
			line = ops.RuntimeFailureLine(lines)
		}
	}
	unready := ""
	if part.found.unready > 0 {
		unready = ops.UnreadyCause(part.found.unready)
	}
	if line != "" {
		redacted := ops.RedactEnvLogLine(ctx, r.d.client, r.d.rt.ProjectID, part.svc, line, reasonRedaction, maskReviewLogCredentials)
		if redacted != "" {
			return previewReason(unready + " " + redacted)
		}
	} else if status.Is(platform.BuildStatusDeployFailed) {
		if check, ok := part.source.readiness(ctx, r.app+"/"+part.binding.part.Repo, r.candidate(part.binding)); ok {
			line := fmt.Sprintf("the readiness check GET %s on port %d did not pass", check.Path, check.Port)
			return previewReason(unready + " " + maskReviewLogCredentials(line))
		}
	}
	if unready != "" {
		return previewReason(unready)
	}
	return previewReason(status.String())
}

// previewSettleBound is how long a probe waits for Zerops to push a settled
// status of a preview whose deploy ended while it still settles: past it the
// part waits (W2) and is read again.
const previewSettleBound = 5 * time.Minute

// probe checks the active candidate through its service's private hostname,
// its subdomain enabled first where the candidate serves HTTP and the part is
// not closed to the internet (partClosed), and disabled where it is. Whether it does
// is the candidate's own prepared setup's answer (servesHTTP), never its
// main's preview's. A part with no HTTP port passes on its active candidate
// and a running service, with no probe.
func (r *previewRun) probe(ctx context.Context, part *previewPart) (string, string) {
	svc, result, source := part.svc, part.result, part.source
	if !svc.IsLive() {
		if svc.Status.Settling() {
			settled, err := ops.AwaitServiceSettled(ctx, r.d.client, svc.ID, cmp.Or(r.settleBound, previewSettleBound))
			switch {
			case errors.Is(err, ops.ErrServiceSettling):
				return reviewUnavailable, fmt.Sprintf("Zerops did not settle the preview service: it still reads %s after the candidate's deploy ended", settled.Status)
			case err != nil:
				return reviewUnavailable, "could not read the preview service"
			}
			part.svc, svc = settled, settled
		}
		if !svc.IsLive() {
			return reviewOutcomeFailed, "the preview service is not running"
		}
	}
	repository, candidate := r.app+"/"+part.binding.part.Repo, r.candidate(part.binding)
	if *source.tree == "" {
		opened, err := source.Open(ctx, repository, candidate)
		if err != nil {
			if reason := r.fetchFailure(ctx, result.Part, err); reason != "" {
				if platform.ClassOf(err) == platform.ClassRefused {
					return reviewOutcomeFailed, reason
				}
				return reviewUnavailable, reason
			}
			return reviewUnavailable, "could not read the candidate's setup"
		}
		_ = opened.Archive.Close()
		// A restart can interrupt submit before it records the accepted version.
		r.recordVersion(ctx, part, ops.CommitDeployResult{AppVersionID: result.AppVersionID, PageFile: opened.PageFile})
	}
	if repo := part.binding.part.Repo; part.binding.part.Role == topology.PreviewChanged && r.trees[repo] == "" {
		r.trees[repo] = *source.tree
	}
	port, serves := *source.serves, source.servesHTTP()
	services, err := ops.ListProjectServicesDirect(ctx, r.d.client, r.d.rt.ProjectID)
	if err != nil {
		return reviewUnavailable, "could not read the project's services"
	}
	closed, err := partClosed(r.d.stateDir, part.binding.part.Part, services)
	switch {
	case err != nil:
		return reviewUnavailable, "could not read the part's public access"
	case closed && svc.SubdomainAccess:
		if _, err := switchPublicSubdomain(ctx, r.d.client, r.d.rt.ProjectID, svc.Name, actionDisable, nil); err != nil {
			return reviewUnavailable, "could not disable the preview's subdomain"
		}
	case serves && !closed:
		svc = ops.AwaitHTTPPort(ctx, r.d.client, svc)
		if _, err := switchPublicSubdomain(ctx, r.d.client, r.d.rt.ProjectID, svc.Name, actionEnable, nil); err != nil {
			return reviewUnavailable, "could not enable the preview's subdomain"
		}
	}
	private := "http://" + net.JoinHostPort(svc.Name, strconv.Itoa(port))
	probe := ops.ProbeStage(ctx, r.d.client, r.d.httpClient, svc.ID, result.AppVersionID, private, *source.path, serves)
	if !probe.At.IsZero() {
		if i := strings.IndexAny(probe.URL, "?#"); i >= 0 {
			probe.URL = probe.URL[:i]
		}
		result.Probe = &hq.PreviewBuildProbe{URL: probe.URL, At: probe.At.UTC().Format(time.RFC3339)}
		if probe.Status != 0 {
			result.Probe.Status = &probe.Status
		}
	}
	switch probe.Outcome {
	case previewOK:
		if !serves {
			active, err := r.d.client.GetService(ctx, svc.ID)
			if err != nil || active == nil || !active.IsLive() || active.ActiveAppVersion == nil || active.ActiveAppVersion.ID != result.AppVersionID {
				return reviewUnavailable, "could not verify the active preview version"
			}
		}
		if serves && !closed {
			result.Address = r.address(ctx, svc, port)
		}
		return previewOK, ""
	case reviewOutcomeFailed:
		reason := "the health probe failed"
		if probe.Status != 0 {
			reason = fmt.Sprintf("the health probe returned HTTP %d", probe.Status)
		}
		return reviewOutcomeFailed, reason
	default:
		return reviewUnavailable, "the named candidate could not be verified by its health probe"
	}
}

// address is svc's public address on port, the one the runs value names
// (ops.SubdomainAddress over the project's subdomain host read once per run).
func (r *previewRun) address(ctx context.Context, svc *platform.ServiceStack, port int) string {
	return ops.SubdomainAddress(ctx, r.d.client, r.subdomainHost, svc, port)
}

// place is the change's previews' table (docs/spec-mate.md §2.8e Wiring):
// each part of the run's set at the change's preview service of it, found by
// part and role as the run's latest read finds them, with its address there
// on each HTTP port its own setup serves (stages). A preview of a part the
// set no longer holds, or holds in another role, is no row: a passing build
// deletes it. A part whose preview the read lacks is not held either, so a
// value pointing at it keeps main's preview.
func (r *previewRun) place() (wiring.Names, wiring.Place) {
	names := wiring.Names{SubdomainHost: r.subdomainHost}
	place := wiring.Place{Rows: map[string]wiring.Row{}}
	for _, part := range r.set {
		names.Parts = append(names.Parts, part.Part)
	}
	for _, preview := range r.view.previews {
		mark := preview.Mark
		if !mark.Of(r.app, r.work.build.Number) || !slices.ContainsFunc(r.set, func(p hq.PreviewPart) bool { return p.Part == mark.Part && p.Role == mark.Role }) {
			continue
		}
		if _, held := place.Rows[mark.Part]; held {
			// The first, as the run's own part takes it (previewView.of).
			continue
		}
		row := wiring.Row{Host: preview.Service.Name, Addresses: map[int]string{}, Ports: map[int]int{}}
		var ports []platform.Port
		if stage := r.stages[mark.Part]; stage != nil {
			ports = stage.Ports
		}
		for _, port := range ports {
			if !ops.IsHTTPPort(port) {
				continue
			}
			row.Ports[port.Port] = port.Port
			if address := ops.BuildSubdomainURL(row.Host, r.subdomainHost, port.Port); address != "" {
				row.Addresses[port.Port] = address
			}
		}
		place.Rows[mark.Part] = row
	}
	return names, place
}

// wire is value as the change's previews get it (place).
func (r *previewRun) wire(value string) string {
	names, place := r.place()
	return names.Wire(value, place)
}

// from is what b's copy is built from: its repository's head merged onto its
// main where the change touches the part, else its main.
func (r *previewRun) from(b previewBinding) hq.BuildRepo {
	if b.part.Role == topology.PreviewChanged {
		from, _ := repoOf(r.repos, b.part.Repo)
		return from
	}
	return hq.BuildRepo{Repo: b.part.Repo, Main: b.main}
}

// readKinds gives each part the kind and ports of its own setup
// (previewBinding.own), read where its copy is built from, for the import and
// the previews' table. One it cannot read keeps its main's preview's until
// the next pass; its deploy reads the setup itself (reviewReadySource.Open).
func (r *previewRun) readKinds(ctx context.Context, parts []previewPart) {
	if r.values == nil {
		return
	}
	for i := range parts {
		binding := parts[i].binding
		body, err := r.values.zeropsYaml(ctx, r.from(binding))
		if err != nil {
			continue
		}
		parts[i].binding = binding.own(body)
		r.stages[binding.part.Part] = parts[i].binding.stage
	}
}

// vault is what b's preview gets of its part's own vault values, wired
// (ops.PreviewVault): its main's preview's variables, and those the change's
// merge brings it (previewValues.brought), beside the names its setup's
// run.envVariables gives where it is built from; of a part whose main's preview
// comes with the merge, the calls that one is born with too
// (previewValues.calls), and of any part the project's variables that point at a
// part of the change (previewValues.sharedCalls).
func (r *previewRun) vault(ctx context.Context, b previewBinding) ([]ops.PreviewVaultValue, error) {
	if r.values == nil {
		return nil, nil
	}
	rows, err := r.values.serviceVault(ctx, b.part.Part)
	if err != nil {
		return nil, err
	}
	keys, err := r.values.runKeys(ctx, r.from(b), b.part.Setup)
	if err != nil {
		return nil, err
	}
	vault := ops.PreviewVault(b.part.Part, rows, keys, r.wire)
	group, _ := repoOf(r.repos, hq.RecipeRepo)
	tier, err := r.values.mergeTier(ctx, b.part.Part, group.Head)
	if err != nil {
		return vault, err
	}
	if tier != "" {
		brought, err := r.values.brought(ctx, b.part.Part, tier, rows, keys, r.wire)
		if err != nil {
			return vault, err
		}
		vault = append(vault, brought...)
	}
	if r.values.standsIn[b.part.Part] {
		calls, err := r.values.calls(ctx, b.part, r.from(b), tier, r.subdomainHost, r.wire)
		if err != nil {
			return vault, err
		}
		vault = append(vault, calls...)
	}
	given := map[string]bool{}
	for key := range keys {
		given[key] = true
	}
	for _, value := range vault {
		given[value.Key] = true
	}
	shared, err := r.values.sharedCalls(ctx, given, r.wire)
	return append(vault, shared...), err
}

// deleteUntaken deletes the change's previews of parts a passing build did
// not take: the part set shrank. A build of any outcome deletes the previews of
// another application's change of its number, which its hold kept from the
// preview pass. A late end deletes nothing.
func (p *previewReport) deleteUntaken(ctx context.Context, d devGitDeps, work *previewWork, end hq.PreviewBuildFinish) {
	if p.late() {
		return
	}
	view := readPreviewView(ctx, d, work)
	if view.err != nil {
		return
	}
	for _, preview := range view.previews {
		mark := preview.Mark
		taken := end.Outcome != hq.PreviewBuildPassed || slices.ContainsFunc(end.Parts, func(part hq.PreviewBuildPart) bool {
			return part.Part == mark.Part && part.Role == mark.Role
		})
		if mark.Number != work.build.Number || taken && !mark.Elsewhere(work.app) {
			continue
		}
		if _, err := d.client.DeleteService(ctx, preview.Service.ID); err != nil {
			if p.log != nil {
				p.log(fmt.Sprintf("Preview build %s: delete %s, which it no longer takes: %v", p.buildID, preview.Service.Name, err))
			}
			continue
		}
		_ = ops.RecordPreview(ctx, d.stateDir, preview.Service.ID, nil)
		_ = ops.ForgetVersionPages(ctx, d.stateDir, preview.Service.ID)
	}
}

// Use the existing process wait's observation of deploy so it is visible even
// while the platform's build-and-deploy is still in flight.
type previewProcess struct {
	ops.ProcessGetter
	deploy func()
}

func (p *previewProcess) GetProcess(ctx context.Context, id string) (*platform.Process, error) {
	process, err := p.ProcessGetter.GetProcess(ctx, id)
	if p.deploy != nil && err == nil && process != nil && process.AppVersion != nil &&
		process.AppVersion.Status.Is(platform.BuildStatusDeploying, platform.BuildStatusDeployFailed, platform.BuildStatusPreparingRuntimeFail) {
		p.deploy()
		p.deploy = nil
	}
	return process, err
}

// previewProcessLimit is how long a Zerops process of a preview may run:
// Zerops ends a build pipeline an hour after it started (docs.zerops.io,
// "Build time limit"), and five minutes more let that end reach zcp. A process
// past it is stuck.
const previewProcessLimit = time.Hour + 5*time.Minute

// processSince is when a process began counting toward its limit: its start,
// or its creation while it is queued, as Zerops records them. It survives a
// restart of zcp, so a resumed or retried run never waits a process longer.
func processSince(p platform.Process) time.Time {
	at := p.Created
	if p.Started != nil && *p.Started != "" {
		at = *p.Started
	}
	if t, err := time.Parse(time.RFC3339Nano, at); err == nil {
		return t
	}
	return time.Now()
}

// processUntil bounds one wait on a process: standupBuildWait from now, so a
// run reports a process that runs on (W2) instead of going silent, and never
// past the process's limit.
func processUntil(p platform.Process) time.Time {
	next, limit := time.Now().Add(standupBuildWait), processSince(p).Add(previewProcessLimit)
	if limit.Before(next) {
		return limit
	}
	return next
}

// waitPreviewProcess waits for process id to end, at most until the time
// until names for it, and answers how it ended. A read that goes unanswered is
// asked again within that time. The process is read once more before the wait
// says it still runs, so an end whose push came late is not taken for a stuck
// one.
func waitPreviewProcess(ctx context.Context, client ops.ProcessGetter, id string, until func(platform.Process) time.Time, deploy func()) (ops.ProcessOutcome, error) {
	if id == "" {
		return "", fmt.Errorf("the candidate has no process id")
	}
	getter := &previewProcess{ProcessGetter: client, deploy: deploy}
	read := func(ctx context.Context) (*platform.Process, error) {
		process, err := getter.GetProcess(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("read process %s: %w", id, err)
		}
		if process == nil {
			return nil, fmt.Errorf("the candidate process was not returned")
		}
		return process, nil
	}
	process, err := read(ctx)
	switch {
	case ctx.Err() == nil && platform.ClassOf(err).WaitedOn():
		process = &platform.Process{ID: id}
	case err != nil:
		return "", err
	}
	if outcome := ops.ProcessOutcomeOf(process.Status); outcome.Ended() {
		return outcome, nil
	}
	wait, cancel := context.WithDeadline(ctx, until(*process))
	defer cancel()
	for {
		result, err := ops.WaitProcesses(wait, getter, []string{id}, nil)
		if err != nil {
			return "", fmt.Errorf("wait for candidate: %w", err)
		}
		if wait.Err() != nil {
			if ctx.Err() != nil {
				return "", fmt.Errorf("wait for candidate: %w", wait.Err())
			}
			if process, err = read(ctx); err != nil {
				return "", err
			}
			if outcome := ops.ProcessOutcomeOf(process.Status); outcome.Ended() {
				return outcome, nil
			}
			since := processSince(*process)
			return "", &previewWaitBoundError{process: id, action: process.ActionName, running: time.Since(since),
				stuck: !time.Now().Before(since.Add(previewProcessLimit))}
		}
		if !result.TimedOut {
			if len(result.Processes) == 0 {
				return "", fmt.Errorf("the candidate process was not returned")
			}
			return ops.ProcessOutcomeOf(result.Processes[0].Status), nil
		}
	}
}

// previewWaitBoundError is a process still running when its wait's bound
// ended: its id, its action, how long since it began counting toward its
// limit, and whether it is past that limit.
type previewWaitBoundError struct {
	process, action string
	running         time.Duration
	stuck           bool
}

func (e *previewWaitBoundError) Error() string {
	return fmt.Sprintf("Zerops process %s (%s) was still running %s after it started", e.process, e.action, e.running.Round(time.Minute))
}

// processBound is what a part saw of a process its wait's bound ended on:
// past its limit the part fails with the process named (seenStuck) and zcp
// asks Zerops to cancel it; before that the part waits (W2) with the process
// named.
func (r *previewRun) processBound(ctx context.Context, part *previewPart, what string, bound *previewWaitBoundError) previewSeen {
	if bound.stuck {
		return part.wait(seenStuck, fmt.Sprintf("%s: %s, past Zerops's own limit; %s", what, bound.Error(), r.cancelStuck(ctx, bound.process)))
	}
	return part.wait(seenNothing, fmt.Sprintf("%s: %s", what, bound.Error()))
}

func reviewReadStageVersion(ctx context.Context, d devGitDeps, serviceID, head string) (reviewVersion, error) {
	svc, err := d.client.GetService(ctx, serviceID)
	if err != nil {
		return reviewVersion{}, fmt.Errorf("read stage: %w", err)
	}
	if svc == nil {
		return reviewVersion{}, fmt.Errorf("stage not returned")
	}
	versions, err := d.client.ListServiceAppVersions(ctx, serviceID)
	if err != nil {
		return reviewVersion{}, fmt.Errorf("read stage versions: %w", err)
	}
	processes, err := d.client.GetProjectProcessesDirect(ctx, d.rt.ProjectID)
	if err != nil {
		return reviewVersion{}, fmt.Errorf("read stage builds: %w", err)
	}
	names := ops.NewVersionNames(d.client, d.rt.ProjectID, svc, processes)
	for i := range versions {
		listed, _ := names.Listed(versions[i].ID)
		versions[i].Name = listed.Name
	}
	active := ""
	if svc.ActiveAppVersion != nil {
		active = svc.ActiveAppVersion.ID
	}
	found := reviewVersionOf(head, serviceID, active, versions, processes)
	if found.seen != seenAbsent {
		return found, nil
	}
	var unnamed error
	for i := range versions {
		version, err := names.Of(ctx, versions[i].ID)
		versions[i].Name, unnamed = version.Name, cmp.Or(unnamed, err)
	}
	if found = reviewVersionOf(head, serviceID, active, versions, processes); found.seen == seenAbsent && unnamed != nil {
		return reviewVersion{}, fmt.Errorf("name the stage's versions: %w", unnamed)
	}
	return found, nil
}

// reviewReadySource changes only the build's setup, leaving its source tree
// intact: its readiness, which it records for the preview's probe, and the
// change's wiring.
type reviewReadySource struct {
	source  ops.DeploySource
	binding previewBinding
	path    *string
	tree    *string
	check   *ops.ReviewReadiness
	// serves is the HTTP port the prepared setup serves on, 0 for none
	// (ops.ReviewStage.HTTPPort).
	serves *int
	// wire is the change's wiring of a value of the setup.
	wire func(string) string
	// shared are the project's variables the change moves, for its build.
	shared func(context.Context) (map[string]string, error)
}

// readiness is the HTTP check the candidate's setup deploys with. A source the
// run already opened is not opened again.
func (s reviewReadySource) readiness(ctx context.Context, repository, commit string) (ops.ReviewReadiness, bool) {
	if *s.tree == "" {
		opened, err := s.Open(ctx, repository, commit)
		if err != nil {
			return ops.ReviewReadiness{}, false
		}
		_ = opened.Archive.Close()
	}
	return *s.check, s.check.Path != "" && s.check.Port > 0
}

// servesHTTP: the opened candidate's own prepared setup serves HTTP
// (ops.ReviewStage), so it is probed and given its subdomain; a candidate
// that serves none is judged by its running service alone.
func (s reviewReadySource) servesHTTP() bool { return *s.serves > 0 }

type reviewSetupError struct{ err error }

func (e *reviewSetupError) Error() string { return e.err.Error() }
func (e *reviewSetupError) Unwrap() error { return e.err }

func (s reviewReadySource) Open(ctx context.Context, repository, commit string) (ops.CommitSource, error) {
	opened, err := s.source.Open(ctx, repository, commit)
	if err != nil {
		var missing *ops.MissingDeployConfigError
		if errors.As(err, &missing) {
			return ops.CommitSource{}, &reviewSetupError{err: err}
		}
		return ops.CommitSource{}, fmt.Errorf("open stage source: %w", err)
	}
	setup := s.binding.part.Setup
	stage, err := s.binding.own(opened.ZeropsYaml).reviewStage(opened.ZeropsYaml, opened.DevServersJSON)
	if err != nil {
		_ = opened.Archive.Close()
		return ops.CommitSource{}, &reviewSetupError{err: fmt.Errorf("prepare stage readiness: %w", err)}
	}
	yaml := stage.Yaml
	*s.path, *s.tree, *s.check, *s.serves = stage.Path, opened.Tree, ops.ReviewReadinessOf(yaml, setup), stage.HTTPPort
	if s.wire != nil {
		var shared map[string]string
		if s.shared != nil {
			if shared, err = s.shared(ctx); err != nil {
				_ = opened.Archive.Close()
				return ops.CommitSource{}, fmt.Errorf("read the project's variables: %w", err)
			}
		}
		yaml, err = ops.WirePreviewSetup(yaml, setup, shared, s.wire)
		if err != nil {
			_ = opened.Archive.Close()
			return ops.CommitSource{}, &reviewSetupError{err: fmt.Errorf("wire the preview: %w", err)}
		}
	}
	opened.CommittedYaml, opened.ZeropsYaml = opened.ZeropsYaml, yaml
	return opened, nil
}

// reviewStage prepares b's setup of the zerops.yaml body as its Preview deploys
// it, b read from that body (own). The part serves HTTP when its setup declares
// an HTTP port, or declaration, the .zcp/dev-servers.json, has a server of its
// pool that listens; a dynamic part that serves HTTP without a port is refused.
func (b previewBinding) reviewStage(body, declaration string) (ops.ReviewStage, error) {
	setup, listener, listens := b.part.Setup, devsup.Server{}, false
	if !b.http && b.dynamic && b.pool != "" {
		listener, listens = reviewDeclaredListener(declaration, b.pool)
	}
	port, _ := ops.PreferredHTTPPort(b.stage.Ports)
	stage, err := ops.ReviewStageSetup(body, setup, port.Port, b.http || listens, b.dynamic)
	var missingPort *ops.ReviewStagePortError
	if listens && errors.As(err, &missingPort) {
		return stage, fmt.Errorf("part %s's dev server %s listens on %d; setup %s declares no HTTP port in run.ports: add the port and a real start, or for a worker take the port off the dev server",
			setup, listener.Name, listener.Port, setup)
	}
	return stage, err //nolint:wrapcheck // each caller names what it prepared the setup for
}

// reviewDeclaredListener is the candidate declaration's proof that this
// pooled part serves HTTP. Entries naming another pool or no pool say nothing
// about this part; an entry without a port is a worker, and zcp's own static
// server stays declared after a change turns the static site into a worker.
func reviewDeclaredListener(body, pool string) (devsup.Server, bool) {
	declaration, err := devsup.ParseDeclaration([]byte(body))
	if err != nil {
		return devsup.Server{}, false
	}
	for _, server := range declaration.Servers {
		if server.Service == pool && server.Port > 0 && !ops.IsStaticPreviewServer(server) {
			return server, true
		}
	}
	return devsup.Server{}, false
}
