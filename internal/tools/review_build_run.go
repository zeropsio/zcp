package tools

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
)

type previewReport struct {
	hq      hq.Client
	buildID string
	waits   *previewWaits
	log     func(string)
	last    hq.PreviewBuildProgress
	resumed bool
}

var errPreviewProgressReceipt = errors.New("progress receipt does not match the Preview build")

func (p *previewReport) send(ctx context.Context, report hq.PreviewBuildProgress) error {
	sequence, err := p.writeProgress(ctx, report)
	if err != nil {
		return fmt.Errorf("write Preview progress: %w", err)
	}
	// Only the first report of an inherited take can be behind HQ.
	if p.resumed && p.last.Sequence == 0 && sequence > report.Sequence {
		report.Sequence = sequence + 1
		sequence, err = p.writeProgress(ctx, report)
		if err != nil {
			return fmt.Errorf("write Preview progress: %w", err)
		}
	}
	if sequence != report.Sequence {
		return fmt.Errorf("write Preview progress: %w", errPreviewProgressReceipt)
	}
	p.last = report
	return nil
}

func (p *previewReport) writeProgress(ctx context.Context, report hq.PreviewBuildProgress) (int, error) {
	var sequence int
	if err := previewWrite(ctx, p.waits, func() error {
		answer, err := p.hq.ReportPreviewBuild(ctx, p.buildID, report)
		if err != nil {
			return fmt.Errorf("report progress: %w", err)
		}
		if answer.BuildID != p.buildID || answer.State != hq.PreviewBuildBuilding {
			return errPreviewProgressReceipt
		}
		sequence = answer.Sequence
		return nil
	}); err != nil {
		return 0, fmt.Errorf("receive Preview progress: %w", err)
	}
	return sequence, nil
}

func (p *previewReport) step(ctx context.Context, part, phase, state string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("advance Preview step: %w", err)
	}
	next, _ := previewNextReport(p.last, previewObservation{step: hq.PreviewBuildStep{Part: part, Phase: phase, State: state}})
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

// inFlight is the parts whose recorded steps leave a stage build unended.
func (p *previewReport) inFlight(bindings []previewBinding) []string {
	var parts []string
	for _, binding := range bindings {
		index := previewLastStep(p.last.Steps, binding.stage.Part)
		if index < 0 {
			continue
		}
		step := p.last.Steps[index]
		ended := step.State == reviewOutcomeFailed || step.Phase == previewPhaseHealth ||
			step.Phase == reviewPhaseDeploy && step.State == previewPassed
		if !ended {
			parts = append(parts, binding.stage.Part)
		}
	}
	return parts
}

// stageWait reports a stage that does not answer and waits its try out, or
// answers false when the run has no retry clock or its tries are spent.
func (p *previewReport) stageWait(ctx context.Context) (bool, error) {
	if p.waits.retryAt == nil {
		return false, nil
	}
	tries := p.waits.stage
	p.waits.stage++
	at, again, err := p.announceWait(ctx, previewStageUnavailable, tries)
	if err != nil || !again {
		return false, err
	}
	if err := p.waits.until(ctx, at); err != nil {
		return false, fmt.Errorf("wait for the stage retry time: %w", err)
	}
	return true, nil
}

// announceWait reports a stage wait and the time it ends, or answers false
// when its tries are spent.
func (p *previewReport) announceWait(ctx context.Context, reason string, tries int) (time.Time, bool, error) {
	next, _ := previewNextReport(p.last, previewObservation{waitReason: reason, tries: tries, now: time.Now()})
	if next == nil {
		return time.Time{}, false, nil
	}
	if err := p.send(ctx, *next); err != nil {
		return time.Time{}, false, fmt.Errorf("report the stage wait: %w", err)
	}
	at, err := time.Parse(time.RFC3339Nano, next.RetryAt)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("read the stage retry time: %w", err)
	}
	return at, true, nil
}

func executePreviewBuild(ctx context.Context, d devGitDeps, hqc hq.Client, work *previewWork, bindings []previewBinding) error {
	if _, err := runPreviewBuild(ctx, d, hqc, work, bindings); err != nil {
		return fmt.Errorf("execute Preview build: %w", err)
	}
	return nil
}

func runPreviewBuild(ctx context.Context, d devGitDeps, hqc hq.Client, work *previewWork, bindings []previewBinding) (hq.PreviewBuildFinish, error) {
	build := work.build
	result := hq.PreviewBuildFinish{Head: build.Head, Parts: make([]hq.PreviewBuildPart, len(bindings))}
	stages := make([]hq.PreviewStage, len(bindings))
	for i, binding := range bindings {
		stages[i] = binding.stage
		result.Parts[i] = hq.PreviewBuildPart{PreviewStage: binding.stage, Outcome: previewNotRun}
	}
	take, main, err := admitPreviewBuild(ctx, d, hqc, work, stages)
	if err != nil {
		return hq.PreviewBuildFinish{}, fmt.Errorf("admit Preview build: %w", err)
	}
	if take.State != hq.PreviewBuildBuilding {
		result.Outcome = take.State
		return result, nil
	}
	result.TakeID = take.TakeID

	report := previewReport{hq: hqc, buildID: work.build.ID, waits: &work.waits, log: work.log, resumed: build.State == hq.PreviewBuildBuilding,
		last: hq.PreviewBuildProgress{TakeID: result.TakeID, Steps: []hq.PreviewBuildStep{}}}
	if report.resumed {
		// Progress replaces the whole step list, including the steps already on the card.
		report.last.Steps = append(report.last.Steps, build.Steps...)
	}
	source := ops.NewHQPreviewDeploySource(d.httpClient, hqIdentity(d.rt), main, build.Head)
	run := previewRunOf(d, work, main, source, &report)
	return run.build(ctx, bindings, result)
}

// build runs a taken build to its finish. It publishes what the stages run
// last, so the build's reports and its stage locks end without it.
func (r *previewStageRun) build(ctx context.Context, bindings []previewBinding, result hq.PreviewBuildFinish) (hq.PreviewBuildFinish, error) {
	r.inFlight = r.report.inFlight(bindings)
	defer func() {
		publishMatePreview(ctx, r.d.client, r.d.rt.ProjectID, r.d.stateDir, r.d.rt, r.inFlight...)
	}()
	r.report.waits.giveUp = r.giveUp
	defer r.giveUp()
	runErr := r.run(ctx, bindings, &result)
	return r.report.complete(ctx, result, runErr)
}

func admitPreviewBuild(ctx context.Context, d devGitDeps, hqc hq.Client, work *previewWork, stages []hq.PreviewStage) (hq.PreviewBuildReceipt, string, error) {
	build := work.build
	if build.State == hq.PreviewBuildBuilding {
		return hq.PreviewBuildReceipt{State: build.State, TakeID: build.TakeID}, build.Main, nil
	}
	take := hq.PreviewBuildTake{Head: build.Head, Stages: stages}
	if len(stages) == 0 {
		snapshot, err := readPreviewSnapshot(ctx, d)
		if err != nil {
			return hq.PreviewBuildReceipt{}, "", fmt.Errorf("read the empty Preview snapshot: %w", err)
		}
		take.Snapshot = snapshot
	}
	if build.Origin == hq.PreviewBuildWork {
		answer, err := hqc.RequestWorkBuild(ctx, build.Repo, build.Number, hq.WorkBuildRequest{
			RequestID: uuid.NewString(), Head: build.Head, Trigger: build.Trigger,
		})
		if err != nil {
			return hq.PreviewBuildReceipt{}, "", fmt.Errorf("ask HQ for a Preview build: %w", err)
		}
		if answer.BuildID == "" || answer.State != hq.PreviewBuildQueued {
			return hq.PreviewBuildReceipt{}, "", errors.New("HQ did not return a queued work build")
		}
		work.build.ID = answer.BuildID
	}
	answer, err := previewTakeReceipt(ctx, hqc, work, &take)
	if err != nil {
		return hq.PreviewBuildReceipt{}, "", fmt.Errorf("receive the Preview take: %w", err)
	}
	return answer, take.Main, nil
}

var errPreviewStagesLocked = errors.New("could not lock the Preview stages")

// hold takes the run's stages and answers whether it did not hold them before.
// Stages another writer holds are waited for until it lets go: such a wait
// spends no try. Only a run with no retry clock does not wait.
func (r *previewStageRun) hold(ctx context.Context, bindings []previewBinding) (bool, error) {
	if r.release != nil {
		return false, nil
	}
	stages := make([]hq.PreviewStage, len(bindings))
	for i, binding := range bindings {
		stages[i] = binding.stage
	}
	r.work.joinLine(stages)
	defer r.work.leaveLine()
	release, err := previewTryLockStages(ctx, r.d, r.work.place, bindings)
	for told := 0; errors.Is(err, errPreviewStagesHeld) && r.report.waits.retryAt != nil; told++ {
		at, _, waitErr := r.report.announceWait(ctx, previewStageLocked, told)
		if waitErr != nil {
			return false, fmt.Errorf("wait for a Preview stage lock: %w", waitErr)
		}
		r.work.joinLine(stages) // A wait for HQ gives the turn up.
		release, err = previewLockStagesUntil(ctx, r.d, r.work, bindings, at)
	}
	if err != nil {
		if ctx.Err() != nil {
			return false, fmt.Errorf("lock the Preview stages: %w", ctx.Err())
		}
		return false, fmt.Errorf("%w: %w", errPreviewStagesLocked, err)
	}
	r.release = release
	return true, nil
}

// giveUp frees the run's stages and its turn in their line.
func (r *previewStageRun) giveUp() {
	if r.release != nil {
		r.release()
		r.release = nil
	}
	r.work.leaveLine()
}

// previewLockStagesUntil bounds the lock's own wait by the observer's clock.
func previewLockStagesUntil(ctx context.Context, d devGitDeps, work *previewWork, bindings []previewBinding, at time.Time) (func(), error) {
	wait, cancel := context.WithCancel(ctx)
	defer cancel()
	clock := make(chan struct{})
	go func() {
		defer close(clock)
		defer cancel()
		_ = work.waits.retryAt(wait, at)
	}()
	release, err := previewLockStages(wait, d, work.place, bindings, nil)
	if err != nil && wait.Err() != nil {
		err = errPreviewStagesHeld
	}
	// The clock is put down before the build's next wait sets it.
	cancel()
	<-clock
	return release, err
}

func (r *previewStageRun) run(ctx context.Context, bindings []previewBinding, result *hq.PreviewBuildFinish) error {
	submitted := make([]bool, len(bindings))
	decided := r.workSource == "" || previewBuildBegun(r.report.last.Steps)
	for {
		taken, lockErr := r.hold(ctx, bindings)
		if lockErr != nil && !errors.Is(lockErr, errPreviewStagesLocked) {
			return lockErr
		}
		if taken {
			// Another build can have run on stages this one gave up.
			for i := range result.Parts {
				if result.Parts[i].Outcome == previewOK {
					result.Parts[i].Outcome = previewNotRun
				}
			}
		}
		if lockErr == nil && result.Snapshot == nil {
			snapshot, err := readPreviewSnapshot(ctx, r.d)
			if err == nil {
				result.Snapshot = snapshot
			}
		}
		if lockErr == nil && result.Snapshot != nil {
			var reads []previewStageRead
			if !decided {
				reads, decided = r.decide(ctx, bindings, result.Parts)
			}
			for i, binding := range bindings {
				part := &result.Parts[i]
				if r.release == nil || !decided || part.Outcome == previewOK || part.Outcome == reviewOutcomeFailed {
					continue
				}
				var err error
				if reads != nil {
					err = r.advance(ctx, binding, reads[i], part, &submitted[i])
				} else {
					err = r.part(ctx, binding, part, &submitted[i])
				}
				if err != nil {
					return fmt.Errorf("run Preview part %s: %w", binding.stage.Part, err)
				}
			}
			result.Outcome = previewOutcome(result.Parts)
			if result.Outcome == hq.PreviewBuildPassed {
				result.BuiltTree = r.tree
				if result.BuiltTree != "" {
					break
				}
				result.Outcome = hq.PreviewBuildUnavailable
				result.Reason = "the built tree could not be read"
				break
			}
			if result.Outcome == hq.PreviewBuildFailed {
				break
			}
			if r.release == nil {
				continue // HQ did not answer for a while; the stages are read again.
			}
		}
		retry, err := r.report.stageWait(ctx)
		if err != nil {
			return fmt.Errorf("wait for a Preview stage: %w", err)
		}
		if !retry {
			result.Outcome = hq.PreviewBuildUnavailable
			switch {
			case lockErr != nil:
				result.Reason = errPreviewStagesLocked.Error()
			case result.Snapshot == nil:
				result.Reason = "the Preview environment snapshot could not be read"
			default:
				result.Reason = "a Preview stage did not answer"
			}
			break
		}
	}
	return nil
}

func (p *previewReport) complete(ctx context.Context, result hq.PreviewBuildFinish, runErr error) (hq.PreviewBuildFinish, error) {
	if runErr != nil {
		return p.finishReportingFailure(ctx, result, "could not report Preview progress to HQ", runErr)
	}
	if err := p.finish(ctx, result); err != nil {
		return p.finishReportingFailure(ctx, result, "could not finish the Preview build at HQ", err)
	}
	return result, nil
}

func (p *previewReport) finishReportingFailure(ctx context.Context, result hq.PreviewBuildFinish, reason string, cause error) (hq.PreviewBuildFinish, error) {
	reportErr := fmt.Errorf("%s: %w", reason, cause)
	if ctx.Err() != nil || previewFinishBlocked(cause) {
		return hq.PreviewBuildFinish{}, reportErr
	}
	if errors.Is(cause, errPreviewRetriesSpent) {
		if result.Outcome == hq.PreviewBuildUnavailable {
			return hq.PreviewBuildFinish{}, reportErr
		}
		result.Outcome = hq.PreviewBuildUnavailable
	} else {
		// The report may have been rejected for its evidence. Settle with
		// the taken stage identities and the outcomes already observed.
		result.Outcome = hq.PreviewBuildFailed
		result.Snapshot = nil
		result.Parts = slices.Clone(result.Parts)
		for i := range result.Parts {
			part := &result.Parts[i]
			if part.Outcome == previewNotRun && part.AppVersionID != "" {
				part.Outcome = reviewUnavailable
			}
			part.Reason, part.Probe = "", nil
		}
	}
	if p.log != nil {
		p.log(fmt.Sprintf("Preview build %s: %v", p.buildID, reportErr))
	}
	result.Reason, result.BuiltTree = reason, ""
	if err := p.finish(ctx, result); err != nil {
		return hq.PreviewBuildFinish{}, fmt.Errorf("report the Preview failure: %w (earlier reporting error: %w)", err, reportErr)
	}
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

func (p *previewReport) finish(ctx context.Context, result hq.PreviewBuildFinish) error {
	return previewWrite(ctx, p.waits, func() error {
		answer, err := p.hq.FinishPreviewBuild(ctx, p.buildID, result)
		if err != nil {
			return fmt.Errorf("finish Preview build: %w", err)
		}
		if answer.BuildID != p.buildID || answer.State != result.Outcome {
			return errors.New("finish receipt does not match the Preview build")
		}
		return nil
	})
}

type previewStageRun struct {
	d                           devGitDeps
	work                        *previewWork
	release                     func() // nil while the run holds no stage
	source                      ops.DeploySource
	repository, candidate, tree string
	workSource                  string // set for an Accept: the work candidates of its source
	reuse                       bool   // the stages run one of these and are only checked
	report                      *previewReport
	// inFlight names the parts whose stage build was not seen to end: it can
	// still change what the stage runs.
	inFlight []string
}

func (r *previewStageRun) buildStarted(part string) {
	if !slices.Contains(r.inFlight, part) {
		r.inFlight = append(r.inFlight, part)
	}
}

func (r *previewStageRun) buildEnded(part string) {
	r.inFlight = slices.DeleteFunc(r.inFlight, func(p string) bool { return p == part })
}

// previewRunOf names the candidate of a taken build. Only an Accept may find
// its source already running.
func previewRunOf(d devGitDeps, work *previewWork, main string, source ops.DeploySource, report *previewReport) previewStageRun {
	build := work.build
	run := previewStageRun{d: d, work: work, source: source, repository: work.app + "/" + build.Repo, report: report,
		candidate: previewCandidateName(build.Origin, build.ID, main, build.Head)}
	if build.Origin == hq.PreviewBuildAccept {
		run.workSource = previewWorkSource(main, build.Head)
	}
	return run
}

// previewBuildBegun reports a take whose recorded steps already build its
// stages. It goes on building them.
func previewBuildBegun(steps []hq.PreviewBuildStep) bool {
	return slices.ContainsFunc(steps, func(s hq.PreviewBuildStep) bool { return s.Phase != previewPhaseHealth })
}

// previewStageRead is one read of a stage and its candidate.
type previewStageRead struct {
	svc   *platform.ServiceStack
	found reviewVersion
}

// read reads the part's stage. A stage that does not answer is unavailable.
func (r *previewStageRun) read(ctx context.Context, binding previewBinding, part *hq.PreviewBuildPart) (previewStageRead, bool) {
	svc, found, err := reviewReadStageVersion(ctx, r.d, binding.id, r.candidate, r.workSource, r.report.resumed)
	if err != nil {
		part.Outcome, part.Phase, part.Reason = reviewUnavailable, "", "could not read the stage's candidate"
		return previewStageRead{}, false
	}
	return previewStageRead{svc: svc, found: found}, true
}

// decide reads every stage of an Accept before its first step: either all of
// them run the source and are only checked, or all of them are built. A stage
// that could not be read is no proof of either and leaves it undecided.
func (r *previewStageRun) decide(ctx context.Context, bindings []previewBinding, parts []hq.PreviewBuildPart) ([]previewStageRead, bool) {
	reads := make([]previewStageRead, len(bindings))
	running, unread := true, false
	for i, binding := range bindings {
		read, ok := r.read(ctx, binding, &parts[i])
		if !ok {
			unread = true
			continue
		}
		reads[i] = read
		running = running && read.found.built != ""
	}
	if !running {
		return nil, true
	}
	r.reuse = !unread
	return reads, r.reuse
}

func (r *previewStageRun) part(ctx context.Context, binding previewBinding, part *hq.PreviewBuildPart, submitted *bool) error {
	read, ok := r.read(ctx, binding, part)
	if !ok {
		return nil
	}
	return r.advance(ctx, binding, read, part, submitted)
}

func (r *previewStageRun) advance(ctx context.Context, binding previewBinding, read previewStageRead, part *hq.PreviewBuildPart, submitted *bool) error {
	svc, found := read.svc, read.found
	if r.reuse {
		// Nothing is submitted for a stage that stopped running the source.
		found = reviewVersion{action: reviewProbe, id: found.built}
		if found.id == "" {
			found.action = reviewUnknown
		}
	}
	step := func(phase, state string) error { return r.report.step(ctx, part.Part, phase, state) }
	unavailable := func(reason string) error {
		part.Outcome, part.Phase, part.Reason = reviewUnavailable, "", reason
		return nil
	}
	fail := func(phase, reason string) error {
		part.Outcome, part.Phase, part.Reason = reviewOutcomeFailed, phase, reason
		return step(phase, reviewOutcomeFailed)
	}
	advanceDeploy := func() error {
		if err := step(reviewPhaseBuild, previewPassed); err != nil {
			return fmt.Errorf("report build completion: %w", err)
		}
		return step(reviewPhaseDeploy, previewStarted)
	}
	path, tree, check := "", "", ops.ReviewReadiness{}
	port, hasPort := ops.PreferredHTTPPort(svc.Ports)
	source := reviewReadySource{source: r.source, setup: binding.stage.Setup, port: port.Port, public: binding.public, path: &path, tree: &tree, check: &check}
	failVersion := func(status string) error {
		phase, reported := reviewFailurePhase(status), r.report.phase(part.Part)
		if previewPhaseOrder(reported) > previewPhaseOrder(phase) {
			phase = reported
		}
		if phase == reviewPhaseDeploy && reported == reviewPhaseBuild {
			if err := advanceDeploy(); err != nil {
				return fmt.Errorf("report deploy start for the failed candidate: %w", err)
			}
		}
		if err := step(phase, previewStarted); err != nil {
			return fmt.Errorf("report %s start for the failed candidate: %w", phase, err)
		}
		return fail(phase, r.failureReason(ctx, binding, part.AppVersionID, status, source))
	}
	if binding.public && !hasPort {
		return unavailable("the stage has no HTTP port")
	}
	part.AppVersionID, part.Probe = found.id, nil
	if found.action == reviewProbe || found.action == reviewFailed {
		r.buildEnded(part.Part)
	}
	switch found.action {
	case reviewUnknown:
		return unavailable("the named candidate is neither serving nor building")
	case reviewFailed:
		return failVersion(found.status)
	case reviewBuild:
		if *submitted {
			return unavailable("the submitted candidate has not answered")
		}
		if err := step(reviewPhaseBuild, previewStarted); err != nil {
			return fmt.Errorf("report build start: %w", err)
		}
		if r.release == nil {
			return nil
		}
		res, err := ops.CommitDeploy(ctx, r.d.client, source, ops.CommitDeployRequest{
			ServiceID: binding.id, Hostname: part.Part, Setup: part.Setup, Repository: r.repository, Commit: r.candidate,
		})
		requested := res.BuildRequested || res.ProcessID != ""
		*submitted = requested
		if requested {
			r.buildStarted(part.Part)
		}
		if err != nil {
			var conflict *ops.MergeConflictError
			if errors.As(err, &conflict) {
				return fail(reviewPhaseBuild, previewReason(conflict.Error()))
			}
			var setupErr *reviewSetupError
			if errors.As(err, &setupErr) {
				return fail(reviewPhaseBuild, "the stage setup is missing or invalid")
			}
			if reason := r.fetchFailure(ctx, part.Part, err); reason != "" {
				return fail(reviewPhaseBuild, reason)
			}
			return unavailable("could not submit the Preview candidate")
		}
		part.AppVersionID = res.AppVersionID
		found = reviewVersion{action: reviewJoin, id: res.AppVersionID, process: res.ProcessID}
	case reviewJoin, reviewProbe:
		// The platform already has the candidate.
	}

	if found.action == reviewJoin {
		*submitted = true
		r.buildStarted(part.Part)
		if err := step(reviewPhaseBuild, previewStarted); err != nil {
			return fmt.Errorf("report the running build: %w", err)
		}
		status, reportErr, err := waitPreviewProcess(ctx, r.d.client, found.process, advanceDeploy)
		if reportErr != nil {
			return fmt.Errorf("report candidate deploy: %w", reportErr)
		}
		if err != nil {
			return unavailable("the candidate process did not answer")
		}
		r.buildEnded(part.Part)
		svc, found, err = reviewReadStageVersion(ctx, r.d, binding.id, r.candidate, r.workSource, r.report.resumed)
		if err != nil {
			return unavailable("could not read the deployed candidate")
		}
		if found.action == reviewFailed || status == platform.ProcessStatusFailed || status == platform.ProcessStatusCanceled {
			return failVersion(found.status)
		}
		if found.action != reviewProbe {
			return unavailable("the built candidate is not active")
		}
	}
	if r.report.phase(part.Part) == reviewPhaseBuild {
		if err := advanceDeploy(); err != nil {
			return fmt.Errorf("report the observed deploy: %w", err)
		}
	}
	part.AppVersionID = found.id
	*submitted = true
	if err := step(reviewPhaseDeploy, previewPassed); err != nil {
		return fmt.Errorf("report deploy completion: %w", err)
	}
	if err := step(previewPhaseHealth, previewStarted); err != nil {
		return fmt.Errorf("report health check start: %w", err)
	}

	if r.release == nil {
		return nil
	}
	outcome, reason := r.probe(ctx, binding, part, svc, source)
	switch outcome {
	case previewOK:
		part.Outcome, part.Phase, part.Reason = previewOK, "", ""
		return step(previewPhaseHealth, previewPassed)
	case reviewOutcomeFailed:
		return fail(previewPhaseHealth, previewReason(reason))
	default:
		return unavailable(reason)
	}
}

func (r *previewStageRun) fetchFailure(ctx context.Context, part string, err error) string {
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
func (r *previewStageRun) failureReason(ctx context.Context, binding previewBinding, versionID, status string, source reviewReadySource) string {
	if status != platform.BuildStatusDeployFailed {
		lines, err := ops.FetchVersionBuildLogs(ctx, r.d.client, r.d.logFetcher, r.d.rt.ProjectID, binding.stage.Part, versionID, 200)
		if err == nil {
			if line := reviewFailureLine(lines); line != "" {
				return reviewLogReason(line)
			}
		}
		return previewReason(status)
	}
	build, err := ops.VersionBuild(ctx, r.d.client, r.d.rt.ProjectID, versionID)
	if err == nil {
		created := containerCreationAnchor(&platform.AppVersionEvent{Build: build})
		lines, err := ops.FetchVersionRuntimeLogs(ctx, r.d.client, r.d.logFetcher, r.d.rt.ProjectID, binding.id, created)
		if err == nil {
			if line, _ := reviewLogLines(lines); line != "" {
				return reviewLogReason(line)
			}
		}
	}
	if check, ok := source.readiness(ctx, r.repository, r.candidate); ok {
		return reviewLogReason(fmt.Sprintf("the readiness check GET %s on port %d did not pass", check.Path, check.Port))
	}
	return previewReason(status)
}

// A build's failure can go unmarked: a line of its commands then stands for it.
func reviewFailureLine(entries []string) string {
	diagnostic, last := reviewLogLines(entries)
	if diagnostic != "" {
		return diagnostic
	}
	return last
}

// Build and runtime output is unstructured: the last recognizable diagnostic,
// and the last line that is not the builder's own progress. The builder's
// generic final wrapper is that line only when nothing else is.
func reviewLogLines(entries []string) (diagnostic, last string) {
	lines := strings.Split(strings.Join(entries, "\n"), "\n")
	fallback, wrapper := "", ""
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if lower == "[build error] running build commands failed" {
			wrapper = line
			continue
		}
		if strings.HasPrefix(lower, "npm notice") || strings.HasPrefix(lower, "at ") || reviewProgressLine(line) {
			continue
		}
		if fallback == "" {
			fallback = line
		}
		if ops.IsErrorLogLine(line) {
			return line, ""
		}
		for _, marker := range []string{"not found", "undefined", "permission denied", "out of memory", "oom alert", "oom-kill", "killed"} {
			if strings.Contains(lower, marker) {
				return line, ""
			}
		}
	}
	if fallback != "" {
		return "", fallback
	}
	return "", wrapper
}

// reviewProgressLine names the builder's own frames, separators, command
// headings and success marks.
func reviewProgressLine(line string) bool {
	return slices.ContainsFunc([]string{"✅", "━━", "┏", "┃", "┗", "▒"}, func(mark string) bool {
		return strings.HasPrefix(line, mark)
	})
}

func (r *previewStageRun) probe(ctx context.Context, binding previewBinding, part *hq.PreviewBuildPart, svc *platform.ServiceStack, source reviewReadySource) (string, string) {
	if !svc.IsLive() {
		return reviewOutcomeFailed, "the stage service is not running"
	}
	listener := slices.ContainsFunc(svc.Ports, ops.IsHTTPPort)
	access := &ops.DeployResult{}
	observed := ensurePublicAccess(ctx, r.d.client, r.d.httpClient, r.d.rt.ProjectID, r.d.stateDir, part.Part, access, listener)
	if access.PublicAccess == nil {
		return reviewUnavailable, "could not read the stage's public access"
	}
	publicURL := observed.Address()
	intent := topology.PublicAccessIntent(access.PublicAccess.Intent)
	public := observed.Observed.Subdomain == topology.SubdomainOn || len(observed.Domains) > 0 ||
		intent == topology.PublicAccessSubdomain || (intent == topology.PublicAccessAuto && listener)
	if public && publicURL == "" {
		return reviewUnavailable, "the stage's public access has no reachable address yet"
	}
	if *source.tree == "" && (r.tree == "" || public) {
		opened, err := source.Open(ctx, r.repository, r.candidate)
		if err != nil {
			if reason := r.fetchFailure(ctx, part.Part, err); reason != "" {
				return reviewOutcomeFailed, reason
			}
			return reviewUnavailable, "could not read the candidate's stage setup"
		}
		_ = opened.Archive.Close()
	}
	if r.tree == "" {
		r.tree = *source.tree
	}
	probe := ops.ProbeStage(ctx, r.d.client, r.d.httpClient, binding.id, part.AppVersionID, publicURL, *source.path, public)
	if !probe.At.IsZero() {
		if address, err := url.Parse(probe.URL); err == nil {
			address.User, address.RawQuery, address.Fragment = nil, "", ""
			part.Probe = &hq.PreviewBuildProbe{URL: address.String(), At: probe.At.UTC().Format(time.RFC3339)}
			if probe.Status != 0 {
				part.Probe.Status = &probe.Status
			}
		}
	}
	switch probe.Outcome {
	case previewOK:
		return previewOK, ""
	case reviewOutcomeFailed:
		reason := "the public health probe failed"
		if probe.Status != 0 {
			reason = fmt.Sprintf("the public health probe returned HTTP %d", probe.Status)
		}
		return reviewOutcomeFailed, reason
	default:
		return reviewUnavailable, "the named candidate could not be verified by its health probe"
	}
}

// Use the existing process wait's observation of deploy so it is visible even
// while the platform's build-and-deploy is still in flight.
type previewProcess struct {
	ops.ProcessGetter
	deploy    func() error
	reportErr error
}

func (p *previewProcess) GetProcess(ctx context.Context, id string) (*platform.Process, error) {
	process, err := p.ProcessGetter.GetProcess(ctx, id)
	if err == nil && process != nil && process.AppVersion != nil {
		switch process.AppVersion.Status {
		case platform.BuildStatusDeploying, platform.BuildStatusDeployFailed, platform.BuildStatusPreparingRuntimeFail:
			p.reportErr = p.deploy()
			if p.reportErr != nil {
				return nil, p.reportErr
			}
		}
	}
	return process, err
}

func waitPreviewProcess(ctx context.Context, client ops.ProcessGetter, id string, deploy func() error) (string, error, error) {
	if id == "" {
		return "", nil, fmt.Errorf("the candidate has no process id")
	}
	wait, cancel := context.WithTimeout(ctx, standupBuildWait)
	defer cancel()
	getter := &previewProcess{ProcessGetter: client, deploy: deploy}
	for {
		result, err := ops.WaitProcesses(wait, getter, []string{id}, nil)
		if getter.reportErr != nil {
			return "", getter.reportErr, nil
		}
		if err != nil {
			return "", nil, fmt.Errorf("wait for candidate: %w", err)
		}
		if wait.Err() != nil {
			return "", nil, fmt.Errorf("wait for candidate: %w", wait.Err())
		}
		if !result.TimedOut {
			if len(result.Processes) == 0 {
				return "", nil, fmt.Errorf("the candidate process was not returned")
			}
			return result.Processes[0].Status, nil, nil
		}
	}
}

func reviewReadStageVersion(ctx context.Context, d devGitDeps, serviceID, head, workSource string, resumed bool) (*platform.ServiceStack, reviewVersion, error) {
	svc, err := d.client.GetService(ctx, serviceID)
	if err != nil {
		return nil, reviewVersion{}, fmt.Errorf("read stage: %w", err)
	}
	if svc == nil {
		return nil, reviewVersion{}, fmt.Errorf("stage not returned")
	}
	versions, err := d.client.ListServiceAppVersions(ctx, serviceID)
	if err != nil {
		return nil, reviewVersion{}, fmt.Errorf("read stage versions: %w", err)
	}
	processes, err := d.client.GetProjectProcessesDirect(ctx, d.rt.ProjectID)
	if err != nil {
		return nil, reviewVersion{}, fmt.Errorf("read stage builds: %w", err)
	}
	names := make(map[string]string, len(versions))
	for _, process := range processes {
		if process.AppVersion != nil && process.AppVersion.Name != "" && reviewTouches(process, serviceID) {
			names[process.AppVersion.ID] = process.AppVersion.Name
		}
	}
	missing := false
	for i := range versions {
		name, ok := names[versions[i].ID]
		if !ok {
			missing = true
		}
		versions[i].Name = name
	}
	active := ""
	if svc.ActiveAppVersion != nil {
		active = svc.ActiveAppVersion.ID
	}
	found := reviewVersionOf(head, serviceID, active, resumed, versions, processes)
	if found.action != reviewBuild {
		return svc, found, nil
	}
	if missing {
		indexed, err := d.client.ListServiceAppVersionNames(ctx, d.rt.ProjectID, serviceID)
		if err != nil {
			return nil, reviewVersion{}, fmt.Errorf("read stage version names: %w", err)
		}
		for id, name := range indexed {
			if _, known := names[id]; !known {
				names[id] = name
			}
		}
		for i := range versions {
			versions[i].Name = names[versions[i].ID]
		}
		found = reviewVersionOf(head, serviceID, active, resumed, versions, processes)
		if found.action != reviewBuild {
			return svc, found, nil
		}
		for i := range versions {
			if _, ok := names[versions[i].ID]; !ok {
				return nil, reviewVersion{}, fmt.Errorf("stage version %s is not yet in the name search", versions[i].ID)
			}
		}
	}
	found.built = previewBuiltVersion(workSource, serviceID, active, versions, processes)
	return svc, found, nil
}

// reviewReadySource changes only the build's setup, leaving its source tree
// intact, and records the health path that setup gives the stage's probe.
type reviewReadySource struct {
	source ops.DeploySource
	setup  string
	port   int
	public bool
	path   *string
	tree   *string
	check  *ops.ReviewReadiness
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
	yaml, path, err := ops.ReviewStageSetup(opened.ZeropsYaml, s.setup, s.port, s.public)
	if err != nil {
		_ = opened.Archive.Close()
		return ops.CommitSource{}, &reviewSetupError{err: fmt.Errorf("prepare stage readiness: %w", err)}
	}
	*s.path, *s.tree, *s.check = path, opened.Tree, ops.ReviewReadinessOf(yaml, s.setup)
	opened.ZeropsYaml = yaml
	return opened, nil
}
