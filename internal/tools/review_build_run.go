package tools

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/zeropsio/zcp/internal/devsup"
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
	// resumed is a take an earlier run may have reported.
	resumed bool
}

var errPreviewProgressReceipt = errors.New("progress receipt does not match the Preview build")

func (p *previewReport) send(ctx context.Context, report hq.PreviewBuildProgress) error {
	sequence, err := p.writeProgress(ctx, report)
	if err != nil {
		return fmt.Errorf("write Preview progress: %w", err)
	}
	// Only a run's first report can be behind what HQ recorded of the take. At
	// a resumed take an equal receipt is the earlier run's report.
	if p.last.Sequence == 0 && (sequence > report.Sequence || p.resumed && sequence == report.Sequence) {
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
	next, _ := previewNextReport(p.last, previewObservation{waitReason: previewStageUnavailable, tries: p.waits.stage, now: time.Now()})
	if next == nil {
		return false, nil
	}
	p.waits.stage++
	if err := p.send(ctx, *next); err != nil {
		return false, fmt.Errorf("report the stage wait: %w", err)
	}
	at, err := time.Parse(time.RFC3339Nano, next.RetryAt)
	if err != nil {
		return false, fmt.Errorf("read the stage retry time: %w", err)
	}
	if err := p.waits.until(ctx, at); err != nil {
		return false, fmt.Errorf("wait for the stage retry time: %w", err)
	}
	return true, nil
}

func executePreviewBuild(ctx context.Context, d devGitDeps, hqc hq.Client, work *previewWork, bindings []previewBinding) error {
	if _, err := runPreviewBuild(ctx, d, hqc, work, bindings); err != nil {
		return fmt.Errorf("execute Preview build: %w", err)
	}
	return nil
}

// finishUnreadPreviewBuild ends a taken build whose stages could not be read.
func finishUnreadPreviewBuild(ctx context.Context, hqc hq.Client, work *previewWork) error {
	build := work.build
	result := hq.PreviewBuildFinish{TakeID: build.TakeID, Head: build.Head, Outcome: hq.PreviewBuildUnavailable,
		Reason: "the stage inventory could not be read", Parts: make([]hq.PreviewBuildPart, len(build.Parts))}
	for i, part := range build.Parts {
		result.Parts[i] = hq.PreviewBuildPart{PreviewStage: part.PreviewStage, Outcome: previewNotRun}
	}
	report := previewReport{hq: hqc, buildID: build.ID, waits: &work.waits, log: work.log}
	if _, err := report.complete(ctx, result, nil); err != nil {
		return fmt.Errorf("finish Preview build: %w", err)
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
		// Progress replaces the whole step list, including the steps already on the card.
		last: hq.PreviewBuildProgress{TakeID: result.TakeID, Steps: append([]hq.PreviewBuildStep{}, build.Steps...)}}
	if report.resumed {
		report.last.Wait, report.last.Reason, report.last.RetryAt = build.Wait, build.Reason, build.RetryAt
	}
	source := ops.NewHQPreviewDeploySource(d.httpClient, hqIdentity(d.rt), main, build.Head)
	run := previewRunOf(d, work, main, source, &report)
	return run.build(ctx, bindings, result)
}

// build runs a taken build to its finish. It publishes what the stages run
// last, so the build's reports and its stage locks end without it.
func (r *previewStageRun) build(ctx context.Context, bindings []previewBinding, result hq.PreviewBuildFinish) (hq.PreviewBuildFinish, error) {
	r.inFlight = r.report.inFlight(bindings)
	publish := func() {
		publishMatePreview(ctx, r.d.client, r.d.rt.ProjectID, r.d.stateDir, r.d.rt, r.inFlight...)
	}
	defer publish()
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
	release, err := previewTryLockStages(ctx, r.d, r.work.place, bindings)
	if errors.Is(err, errPreviewStagesHeld) && r.report.waits.retryAt != nil {
		reportedHolder := r.work.holdingBuild()
		reportWait := func(holder string) error {
			next, _ := previewNextReport(r.report.last, previewObservation{waitReason: previewStageLocked, holder: holder})
			return r.report.send(ctx, *next)
		}
		if waitErr := reportWait(reportedHolder); waitErr != nil {
			return false, fmt.Errorf("report the wait for a Preview stage: %w", waitErr)
		}
		r.work.joinLine(stages) // A wait for HQ gives the turn up.
		for {
			waitCtx, cancel := context.WithCancel(ctx)
			var holderReportErr error
			rejoin := false
			release, err = previewLockStages(waitCtx, r.d, r.work.place, bindings, nil, func(holder string) {
				if holder == reportedHolder || holderReportErr != nil {
					return
				}
				holderReportErr = reportWait(holder)
				if holderReportErr == nil {
					reportedHolder = holder
					rejoin = r.work.place == nil
				}
				if holderReportErr != nil || rejoin {
					cancel()
				}
			})
			cancel()
			if holderReportErr != nil {
				return false, fmt.Errorf("report the Preview stage holder: %w", holderReportErr)
			}
			if rejoin && ctx.Err() == nil {
				r.work.joinLine(stages)
				continue
			}
			break
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return false, fmt.Errorf("lock the Preview stages: %w", ctx.Err())
		}
		return false, fmt.Errorf("%w: %w", errPreviewStagesLocked, err)
	}
	r.release = release
	r.work.heldStages()
	// The report of it can wait for HQ and give the stages up again.
	if next, _ := previewNextReport(r.report.last, previewObservation{held: true}); next != nil {
		if err := r.report.send(ctx, *next); err != nil {
			return false, fmt.Errorf("report the Preview stages held: %w", err)
		}
	}
	return true, nil
}

// giveUp frees the run's stages and its turn in their line.
func (r *previewStageRun) giveUp() {
	if r.stopFollowing != nil {
		r.stopFollowing()
	}
	if r.release != nil {
		r.release()
		r.release = nil
	}
	r.work.leaveLine()
}

func (r *previewStageRun) run(ctx context.Context, bindings []previewBinding, result *hq.PreviewBuildFinish) error {
	parts := make([]previewPart, len(bindings))
	for i := range parts {
		parts[i] = previewPart{binding: bindings[i], result: &result.Parts[i]}
	}
	for {
		taken, lockErr := r.hold(ctx, bindings)
		if lockErr != nil && !errors.Is(lockErr, errPreviewStagesLocked) {
			return lockErr
		}
		if taken {
			// Another build can have run on stages this one gave up.
			for i := range parts {
				parts[i].giveUp()
			}
		}
		if lockErr == nil && r.release == nil {
			continue
		}
		if lockErr == nil && result.Snapshot == nil {
			snapshot, err := readPreviewSnapshot(ctx, r.d)
			if err == nil {
				result.Snapshot = snapshot
			}
		}
		if lockErr == nil && result.Snapshot != nil {
			if err := r.pass(ctx, parts); err != nil {
				return err
			}
			result.Outcome = previewOutcome(result.Parts)
			if result.Outcome == hq.PreviewBuildFailed {
				break
			}
			if r.release == nil {
				continue // HQ did not answer for a while; the stages are read again.
			}
			if result.Outcome == hq.PreviewBuildPassed {
				result.BuiltTree = r.tree
				if result.BuiltTree != "" {
					break
				}
				result.Outcome = hq.PreviewBuildUnavailable
				result.Reason = "the built tree could not be read"
				break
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

// pass reads the whole stage set and submits its ready parts before following
// the candidate processes.
func (r *previewStageRun) pass(ctx context.Context, parts []previewPart) error {
	reads := make([]previewStageRead, len(parts))
	stuck := false
	for i := range parts {
		if !parts[i].settled() {
			reads[i] = r.read(ctx, parts[i].binding)
			stuck = stuck || reads[i].stuck(parts[i].state)
		}
	}
	r.source = previewSourceOf(r.source, reads)
	type observation struct {
		part *previewPart
		seen previewSeen
	}
	var observed []observation
	for i := range parts {
		part := &parts[i]
		if r.release == nil {
			return nil
		}
		if part.settled() {
			continue
		}
		seen := r.observe(part, reads[i], stuck)
		if nextPart(part.state, seen) != partToSubmit {
			observed = append(observed, observation{part: part, seen: seen})
			continue
		}
		if err := r.advance(ctx, part, seen); err != nil {
			return fmt.Errorf("run Preview part %s: %w", part.result.Part, err)
		}
	}
	for _, read := range observed {
		if r.release == nil {
			return nil
		}
		if err := r.advance(ctx, read.part, read.seen); err != nil {
			return fmt.Errorf("run Preview part %s: %w", read.part.result.Part, err)
		}
	}
	return r.follow(ctx, parts)
}

type previewProcessReceipt struct {
	part      *previewPart
	deploying bool
	status    string
	err       error
}

// Each waiter reads its own process. The run alone uses the receipts to update
// parts and report progress to HQ.
func (r *previewStageRun) follow(ctx context.Context, parts []previewPart) error {
	if r.release == nil {
		return nil
	}
	wait, cancel := context.WithCancel(ctx)
	r.stopFollowing = cancel
	var waiters sync.WaitGroup
	defer func() {
		cancel()
		waiters.Wait()
		r.stopFollowing = nil
	}()
	// Each waiter can send one deploy receipt and one terminal receipt.
	receipts := make(chan previewProcessReceipt, 2*len(parts))
	pending := 0
	for i := range parts {
		part := &parts[i]
		if part.state != partBuilding {
			continue
		}
		id := part.read.found.process
		pending++
		waiters.Go(func() {
			status, err := waitPreviewProcess(wait, r.d.client, id, func() {
				receipts <- previewProcessReceipt{part: part, deploying: true}
			})
			receipts <- previewProcessReceipt{part: part, status: status, err: err}
		})
	}
	for pending > 0 && r.release != nil {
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
			observed := r.readBuiltCandidate(ctx, part, receipt.status, receipt.err)
			if err := r.advance(ctx, part, observed); err != nil {
				return fmt.Errorf("run Preview part %s: %w", part.result.Part, err)
			}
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
	release                     func()             // nil while the run holds no stage
	stopFollowing               context.CancelFunc // cancels the waits for this held pass
	deploy                      ops.DeploySource
	repository, candidate, tree string
	workSource                  string // set for an Accept: the work candidates of its source
	source                      previewSource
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
	run := previewStageRun{d: d, work: work, deploy: source, repository: work.app + "/" + build.Repo, report: report,
		candidate: previewCandidateName(build.Origin, build.ID, main, build.Head)}
	if build.Origin == hq.PreviewBuildAccept {
		run.workSource, run.source = previewWorkSource(main, build.Head), previewRecordedSource(report.last.Steps)
	}
	return run
}

// previewRecordedSource is what an Accept's recorded steps say of its source. A
// take that only checks its stages never goes on to build them.
func previewRecordedSource(steps []hq.PreviewBuildStep) previewSource {
	switch {
	case len(steps) == 0:
		return sourceUnread
	case slices.ContainsFunc(steps, func(s hq.PreviewBuildStep) bool { return s.Phase != previewPhaseHealth }):
		return sourceBuilt
	default:
		return sourceRuns
	}
}

// previewStageRead is one read of a stage and its candidate. A stage that did
// not answer has no service.
type previewStageRead struct {
	svc   *platform.ServiceStack
	found reviewVersion
}

// stuck is a candidate that neither serves nor builds, and a submitted one the
// read does not show: the stage may run another build's version.
func (s previewStageRead) stuck(state previewPartState) bool {
	return s.found.seen == seenInactive || state == partSubmitted && (s.svc == nil || s.found.seen == seenAbsent)
}

func (r *previewStageRun) read(ctx context.Context, binding previewBinding) previewStageRead {
	svc, found, err := reviewReadStageVersion(ctx, r.d, binding.id, r.candidate, r.workSource)
	if err != nil {
		return previewStageRead{}
	}
	return previewStageRead{svc: svc, found: found}
}

// previewPart is one part of a run: its state, its last read and its result.
type previewPart struct {
	binding previewBinding
	state   previewPartState
	read    previewStageRead
	source  reviewReadySource
	reason  string // why the part waits or failed
	result  *hq.PreviewBuildPart
}

func (p *previewPart) settled() bool { return p.state == partPassed || p.state == partFailed }

func (p *previewPart) giveUp() {
	p.state = nextPart(p.state, seenGivenUp)
	if p.result.Outcome == previewOK {
		p.result.Outcome = previewNotRun
	}
}

// wait is an observation that leaves the part to another pass, and why.
func (p *previewPart) wait(seen previewSeen, reason string) previewSeen {
	p.reason = reason
	return seen
}

// observe is what a read shows of the part. While a candidate is stuck on one
// stage, nothing is submitted to another.
func (r *previewStageRun) observe(part *previewPart, read previewStageRead, stuck bool) previewSeen {
	if read.svc == nil {
		return part.wait(seenNothing, "could not read the stage's candidate")
	}
	found := read.found
	if found.seen == seenAbsent && r.source == sourceRuns {
		// Nothing is submitted for a stage that stopped running the source.
		found.seen, found.id = seenActive, found.built
		if found.built == "" {
			found.seen = seenInactive
		}
	}
	part.read = previewStageRead{svc: read.svc, found: found}
	port, hasPort := ops.PreferredHTTPPort(read.svc.Ports)
	if part.binding.public && !part.binding.dynamic && !hasPort {
		return part.wait(seenNothing, "the stage has no HTTP port")
	}
	part.source = reviewReadySource{source: r.deploy, setup: part.binding.stage.Setup, pool: part.binding.pool,
		dynamic: part.binding.dynamic, public: part.binding.public, port: port.Port,
		path: new(string), tree: new(string), check: &ops.ReviewReadiness{}}
	part.result.AppVersionID, part.result.Probe = found.id, nil
	switch {
	case found.seen == seenInactive:
		return part.wait(seenInactive, "the named candidate is neither serving nor building")
	case found.seen == seenActive, found.seen == seenFailed:
		r.buildEnded(part.result.Part)
	case found.seen == seenAbsent && part.state == partSubmitted:
		return part.wait(seenAbsent, "the submitted candidate has not answered")
	case found.seen == seenAbsent && r.source == sourceUnread:
		return part.wait(seenNothing, "another stage could not be read")
	case found.seen == seenAbsent && stuck:
		return part.wait(seenNothing, "another stage does not show its candidate of this build")
	}
	return found.seen
}

// advance applies observations and leaves building parts for follow.
func (r *previewStageRun) advance(ctx context.Context, part *previewPart, seen previewSeen) error {
	for {
		part.state = nextPart(part.state, seen)
		var err error
		switch part.state {
		case partUnread, partSubmitted:
			part.result.Outcome, part.result.Phase, part.result.Reason = reviewUnavailable, "", part.reason
			return nil
		case partToSubmit:
			seen, err = r.submit(ctx, part)
		case partBuilding:
			r.buildStarted(part.result.Part)
			return r.report.step(ctx, part.result.Part, reviewPhaseBuild, previewStarted)
		case partProbing:
			seen, err = r.check(ctx, part)
		case partPassed:
			part.result.Outcome, part.result.Phase, part.result.Reason = previewOK, "", ""
			return r.report.step(ctx, part.result.Part, previewPhaseHealth, previewPassed)
		case partFailed:
			return r.fail(ctx, part, seen)
		}
		if err != nil {
			return err
		}
	}
}

// submit starts the part's build. The report before it can have given the
// stages up.
func (r *previewStageRun) submit(ctx context.Context, part *previewPart) (previewSeen, error) {
	if err := r.report.step(ctx, part.result.Part, reviewPhaseBuild, previewStarted); err != nil {
		return seenNothing, fmt.Errorf("report build start: %w", err)
	}
	if r.release == nil {
		return submitUnasked, nil
	}
	res, err := ops.CommitDeploy(ctx, r.d.client, part.source, ops.CommitDeployRequest{
		ServiceID: part.binding.id, Hostname: part.result.Part, Setup: part.result.Setup, Repository: r.repository, Commit: r.candidate,
	})
	asked := res.BuildRequested || res.ProcessID != ""
	if asked {
		r.buildStarted(part.result.Part)
	}
	if err == nil {
		part.result.AppVersionID = res.AppVersionID
		part.read.found = reviewVersion{seen: seenLive, id: res.AppVersionID, process: res.ProcessID}
		return submitAccepted, nil
	}
	var conflict *ops.MergeConflictError
	if errors.As(err, &conflict) {
		return part.wait(submitRefused, previewReason(conflict.Error())), nil
	}
	var setupErr *reviewSetupError
	if errors.As(err, &setupErr) {
		return part.wait(submitRefused, previewReason(setupErr.Error())), nil
	}
	if reason := r.fetchFailure(ctx, part.result.Part, err); reason != "" {
		if platform.ClassOf(err) == platform.ClassRefused {
			return part.wait(submitRefused, reason), nil
		}
		return part.wait(submitUnasked, reason), nil
	}
	if asked {
		return part.wait(submitLost, "could not submit the Preview candidate"), nil
	}
	return part.wait(submitUnasked, "could not submit the Preview candidate"), nil
}

// readBuiltCandidate reads the stage after a terminal process receipt.
func (r *previewStageRun) readBuiltCandidate(ctx context.Context, part *previewPart, status string, waitErr error) previewSeen {
	if waitErr != nil {
		return part.wait(seenNothing, "the candidate process did not answer")
	}
	r.buildEnded(part.result.Part)
	read := r.read(ctx, part.binding)
	if read.svc == nil {
		return part.wait(seenNothing, "could not read the deployed candidate")
	}
	part.read = read
	switch {
	case read.found.seen == seenFailed || status == platform.ProcessStatusFailed || status == platform.ProcessStatusCanceled:
		return seenFailed
	case read.found.seen == seenActive:
		return seenActive
	default:
		return part.wait(seenInactive, "the built candidate is not active")
	}
}

// check probes the active candidate. The reports before it can have given the
// stages up.
func (r *previewStageRun) check(ctx context.Context, part *previewPart) (previewSeen, error) {
	name := part.result.Part
	if r.report.phase(name) == reviewPhaseBuild {
		if err := r.advanceDeploy(ctx, part); err != nil {
			return seenNothing, fmt.Errorf("report the observed deploy: %w", err)
		}
	}
	part.result.AppVersionID = part.read.found.id
	if err := r.report.step(ctx, name, reviewPhaseDeploy, previewPassed); err != nil {
		return seenNothing, fmt.Errorf("report deploy completion: %w", err)
	}
	if err := r.report.step(ctx, name, previewPhaseHealth, previewStarted); err != nil {
		return seenNothing, fmt.Errorf("report health check start: %w", err)
	}
	if r.release == nil {
		return probeUnverified, nil
	}
	outcome, reason := r.probe(ctx, part.binding, part.result, part.read.svc, part.source)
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
func (r *previewStageRun) advanceDeploy(ctx context.Context, part *previewPart) error {
	if err := r.report.step(ctx, part.result.Part, reviewPhaseBuild, previewPassed); err != nil {
		return fmt.Errorf("report build completion: %w", err)
	}
	return r.report.step(ctx, part.result.Part, reviewPhaseDeploy, previewStarted)
}

// fail settles a part by the observation that failed it.
func (r *previewStageRun) fail(ctx context.Context, part *previewPart, seen previewSeen) error {
	name, phase := part.result.Part, reviewPhaseBuild
	if seen == probeUnhealthy {
		phase = previewPhaseHealth
	}
	if seen == seenFailed {
		status, reported := part.read.found.status, r.report.phase(name)
		phase = reviewFailurePhase(status)
		if previewPhaseOrder(reported) > previewPhaseOrder(phase) {
			phase = reported
		}
		if phase == reviewPhaseDeploy && reported == reviewPhaseBuild {
			if err := r.advanceDeploy(ctx, part); err != nil {
				return fmt.Errorf("report deploy start for the failed candidate: %w", err)
			}
		}
		if err := r.report.step(ctx, name, phase, previewStarted); err != nil {
			return fmt.Errorf("report %s start for the failed candidate: %w", phase, err)
		}
		part.reason = r.failureReason(ctx, part, status)
	}
	part.result.Outcome, part.result.Phase, part.result.Reason = reviewOutcomeFailed, phase, part.reason
	return r.report.step(ctx, name, phase, reviewOutcomeFailed)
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
func (r *previewStageRun) failureReason(ctx context.Context, part *previewPart, status string) string {
	binding, versionID := part.binding, part.result.AppVersionID
	var line string
	if status != platform.BuildStatusDeployFailed {
		lines, err := ops.FetchVersionBuildLogs(ctx, r.d.client, r.d.logFetcher, r.d.rt.ProjectID, binding.stage.Part, versionID, 200)
		if err == nil {
			line = reviewFailureLine(lines)
		}
	} else {
		created := containerCreationAnchor(&platform.AppVersionEvent{Build: part.read.found.build})
		lines, err := ops.FetchVersionRuntimeLogs(ctx, r.d.client, r.d.logFetcher, r.d.rt.ProjectID, binding.id, created)
		if err == nil {
			line, _ = reviewLogLines(lines)
		}
	}
	if line != "" {
		redacted := ops.RedactEnvLogLine(ctx, r.d.client, r.d.rt.ProjectID, part.read.svc, line, reasonRedaction, maskReviewLogCredentials)
		if redacted != "" {
			return previewReason(redacted)
		}
	} else if status == platform.BuildStatusDeployFailed {
		if check, ok := part.source.readiness(ctx, r.repository, r.candidate); ok {
			line := fmt.Sprintf("the readiness check GET %s on port %d did not pass", check.Path, check.Port)
			return previewReason(maskReviewLogCredentials(line))
		}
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
				if platform.ClassOf(err) == platform.ClassRefused {
					return reviewOutcomeFailed, reason
				}
				return reviewUnavailable, reason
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
	deploy func()
}

func (p *previewProcess) GetProcess(ctx context.Context, id string) (*platform.Process, error) {
	process, err := p.ProcessGetter.GetProcess(ctx, id)
	if p.deploy != nil && err == nil && process != nil && process.AppVersion != nil {
		switch process.AppVersion.Status {
		case platform.BuildStatusDeploying, platform.BuildStatusDeployFailed, platform.BuildStatusPreparingRuntimeFail:
			p.deploy()
			p.deploy = nil
		}
	}
	return process, err
}

func waitPreviewProcess(ctx context.Context, client ops.ProcessGetter, id string, deploy func()) (string, error) {
	if id == "" {
		return "", fmt.Errorf("the candidate has no process id")
	}
	wait, cancel := context.WithTimeout(ctx, standupBuildWait)
	defer cancel()
	getter := &previewProcess{ProcessGetter: client, deploy: deploy}
	for {
		result, err := ops.WaitProcesses(wait, getter, []string{id}, nil)
		if err != nil {
			return "", fmt.Errorf("wait for candidate: %w", err)
		}
		if wait.Err() != nil {
			return "", fmt.Errorf("wait for candidate: %w", wait.Err())
		}
		if !result.TimedOut {
			if len(result.Processes) == 0 {
				return "", fmt.Errorf("the candidate process was not returned")
			}
			return result.Processes[0].Status, nil
		}
	}
}

func reviewReadStageVersion(ctx context.Context, d devGitDeps, serviceID, head, workSource string) (*platform.ServiceStack, reviewVersion, error) {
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
	found := reviewVersionOf(head, serviceID, active, versions, processes)
	if found.seen != seenAbsent {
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
		found = reviewVersionOf(head, serviceID, active, versions, processes)
		if found.seen != seenAbsent {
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
	source  ops.DeploySource
	setup   string
	pool    string
	dynamic bool
	public  bool
	port    int
	path    *string
	tree    *string
	check   *ops.ReviewReadiness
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
	listener, listens := devsup.Server{}, false
	if !s.public && s.dynamic && s.pool != "" {
		listener, listens = reviewDeclaredListener(opened.DevServersJSON, s.pool)
	}
	yaml, path, err := ops.ReviewStageSetup(opened.ZeropsYaml, s.setup, s.port, s.public || listens, s.dynamic)
	if err != nil {
		_ = opened.Archive.Close()
		var missingPort *ops.ReviewStagePortError
		if listens && errors.As(err, &missingPort) {
			err = fmt.Errorf("part %s's dev server %s listens on %d; setup %s declares no HTTP port in run.ports: add the port and a real start",
				s.setup, listener.Name, listener.Port, s.setup)
		}
		return ops.CommitSource{}, &reviewSetupError{err: fmt.Errorf("prepare stage readiness: %w", err)}
	}
	*s.path, *s.tree, *s.check = path, opened.Tree, ops.ReviewReadinessOf(yaml, s.setup)
	opened.ZeropsYaml = yaml
	return opened, nil
}

// reviewDeclaredListener is the candidate declaration's proof that this
// pooled part serves HTTP. Entries naming another pool or no pool say nothing
// about this part; an entry without a port is a worker.
func reviewDeclaredListener(body, pool string) (devsup.Server, bool) {
	declaration, err := devsup.ParseDeclaration([]byte(body))
	if err != nil {
		return devsup.Server{}, false
	}
	for _, server := range declaration.Servers {
		if server.Service == pool && server.Port > 0 {
			return server, true
		}
	}
	return devsup.Server{}, false
}
