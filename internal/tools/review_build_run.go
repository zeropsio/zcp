package tools

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
)

type previewReport struct {
	hq          hq.Client
	buildID     string
	changed     <-chan struct{}
	last        hq.PreviewBuildProgress
	observeOnly bool
}

func (p *previewReport) send(ctx context.Context, report hq.PreviewBuildProgress) error {
	if p.observeOnly {
		return nil
	}
	if err := previewWrite(ctx, p.changed, func() error {
		answer, err := p.hq.ReportPreviewBuild(ctx, p.buildID, report)
		if err != nil {
			return fmt.Errorf("report progress: %w", err)
		}
		if answer.BuildID != p.buildID || answer.State != hq.PreviewBuildBuilding || answer.Sequence != report.Sequence {
			return &hq.RefusedError{Code: "conflict", Reason: "progress receipt does not match"}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("write Preview progress: %w", err)
	}
	p.last = report
	return nil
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

func (p *previewReport) wait(ctx context.Context, work previewWork, reason string, tries int) (bool, error) {
	next, _ := previewNextReport(p.last, previewObservation{waitReason: reason, tries: tries, now: time.Now()})
	if next == nil {
		return false, nil
	}
	if err := p.send(ctx, *next); err != nil {
		return false, fmt.Errorf("report the stage wait: %w", err)
	}
	at, err := time.Parse(time.RFC3339Nano, next.RetryAt)
	if err != nil {
		return false, fmt.Errorf("read the stage retry time: %w", err)
	}
	return true, work.retryAt(ctx, at)
}

func executePreviewBuild(ctx context.Context, d devGitDeps, hqc hq.Client, work previewWork, bindings []previewBinding) error {
	build := work.build
	result := hq.PreviewBuildFinish{Head: build.Head, Parts: make([]hq.PreviewBuildPart, len(bindings))}
	stages := make([]hq.PreviewStage, len(bindings))
	for i, binding := range bindings {
		stages[i] = binding.stage
		result.Parts[i] = hq.PreviewBuildPart{PreviewStage: binding.stage, Outcome: previewNotRun}
	}
	observeOnly := build.State == hq.PreviewBuildBuilding
	if observeOnly {
		result.TakeID = build.TakeID
	} else {
		take := hq.PreviewBuildTake{Head: build.Head, Main: work.main, Stages: stages}
		if len(stages) == 0 {
			var err error
			take.Snapshot, err = readPreviewSnapshot(ctx, d)
			if err != nil {
				return fmt.Errorf("read the empty Preview snapshot: %w", err)
			}
		}
		doc, err := work.read()
		if err != nil || doc.Link != hq.MateLinkLinked || doc.Mate == nil {
			return fmt.Errorf("the Preview queue is unavailable before Take")
		}
		current := previewBuildOn(doc.Mate, build.ID)
		if current == nil || current.Head != build.Head || previewAdmission(doc.Link, *current) != previewTake {
			return nil
		}
		take.Main = previewMain(doc.Mate, build.Repo)
		if take.Main == "" {
			return fmt.Errorf("the repository main is unavailable before Take")
		}
		work.main = take.Main
		answer, err := previewTakeReceipt(ctx, hqc, build, take, work.read, work.changed)
		if err != nil {
			return fmt.Errorf("admit Preview build: %w", err)
		}
		if answer.State == hq.PreviewBuildPassed {
			return nil
		}
		result.TakeID = answer.TakeID
	}

	report := previewReport{hq: hqc, buildID: build.ID, changed: work.changed, observeOnly: observeOnly,
		last: hq.PreviewBuildProgress{TakeID: result.TakeID, Steps: []hq.PreviewBuildStep{}}}
	tries := 0
	wait := func(reason string) (bool, error) {
		retry, err := report.wait(ctx, work, reason, tries)
		tries++
		return retry, err
	}
	var release func()
	for {
		unlock, err := previewLockStages(ctx, d, bindings)
		if err == nil {
			release = unlock
			break
		}
		retry, err := wait(previewStageLocked)
		if err != nil {
			return fmt.Errorf("wait for a Preview stage lock: %w", err)
		}
		if !retry {
			result.Outcome, result.Reason = hq.PreviewBuildUnavailable, "could not lock the Preview stages"
			return finishPreviewBuild(ctx, hqc, work, result)
		}
	}
	defer release()

	source := ops.NewHQPreviewDeploySource(d.httpClient, hqIdentity(d.rt), work.main, build.Head)
	name := previewCandidateName(build.ID, work.main, build.Head)
	run := previewStageRun{d: d, source: source, repository: work.app + "/" + build.Repo, candidate: name, report: &report}
	submitted := make([]bool, len(bindings))
	for {
		if result.Snapshot == nil {
			snapshot, err := readPreviewSnapshot(ctx, d)
			if err == nil {
				result.Snapshot = snapshot
			}
		}
		if result.Snapshot != nil {
			for i, binding := range bindings {
				part := &result.Parts[i]
				if part.Outcome == previewOK || part.Outcome == reviewOutcomeFailed {
					continue
				}
				if err := run.part(ctx, binding, part, &submitted[i]); err != nil {
					return fmt.Errorf("run Preview part %s: %w", binding.stage.Part, err)
				}
			}
			result.Outcome = previewOutcome(result.Parts)
			if result.Outcome == hq.PreviewBuildPassed {
				result.BuiltTree = run.tree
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
		}
		retry, err := wait(previewStageUnavailable)
		if err != nil {
			return fmt.Errorf("wait for a Preview stage: %w", err)
		}
		if !retry {
			result.Outcome = hq.PreviewBuildUnavailable
			if result.Snapshot == nil {
				result.Reason = "the Preview environment snapshot could not be read"
			} else {
				result.Reason = "a Preview stage did not answer"
			}
			break
		}
	}
	return finishPreviewBuild(ctx, hqc, work, result)
}

func finishPreviewBuild(ctx context.Context, hqc hq.Client, work previewWork, result hq.PreviewBuildFinish) error {
	return previewWrite(ctx, work.changed, func() error {
		answer, err := hqc.FinishPreviewBuild(ctx, work.build.ID, result)
		if err != nil {
			return fmt.Errorf("finish Preview build: %w", err)
		}
		if answer.BuildID != work.build.ID || answer.State != result.Outcome {
			return &hq.RefusedError{Code: "conflict", Reason: "finish receipt does not match"}
		}
		return nil
	})
}

type previewStageRun struct {
	d                           devGitDeps
	source                      ops.DeploySource
	repository, candidate, tree string
	report                      *previewReport
}

func (r *previewStageRun) part(ctx context.Context, binding previewBinding, part *hq.PreviewBuildPart, submitted *bool) error {
	step := func(phase, state string) error { return r.report.step(ctx, part.Part, phase, state) }
	unavailable := func(reason string) error {
		part.Outcome, part.Phase, part.Reason = reviewUnavailable, "", reason
		return nil
	}
	fail := func(phase, reason string) error {
		part.Outcome, part.Phase, part.Reason = reviewOutcomeFailed, phase, previewReason(reason)
		return step(phase, reviewOutcomeFailed)
	}
	advanceDeploy := func() error {
		if err := step(reviewPhaseBuild, previewPassed); err != nil {
			return fmt.Errorf("report build completion: %w", err)
		}
		return step(reviewPhaseDeploy, previewStarted)
	}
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
		return fail(phase, "the platform reported a "+phase+" failure")
	}
	svc, found, err := reviewReadStageVersion(ctx, r.d, binding.id, r.candidate)
	if err != nil {
		return unavailable("could not read the stage's candidate")
	}
	path, tree := "", ""
	port, hasPort := ops.PreferredHTTPPort(svc.Ports)
	if binding.public && !hasPort {
		return unavailable("the stage has no HTTP port")
	}
	source := reviewReadySource{source: r.source, setup: binding.stage.Setup, port: port.Port, public: binding.public, path: &path, tree: &tree}
	part.AppVersionID, part.Probe = found.id, nil
	switch found.action {
	case reviewUnknown:
		return unavailable("the named candidate is neither serving nor building")
	case reviewFailed:
		return failVersion(found.status)
	case reviewBuild:
		if r.report.observeOnly || *submitted {
			return unavailable("the submitted candidate has not answered")
		}
		if err := step(reviewPhaseBuild, previewStarted); err != nil {
			return fmt.Errorf("report build start: %w", err)
		}
		res, err := ops.CommitDeploy(ctx, r.d.client, source, ops.CommitDeployRequest{
			ServiceID: binding.id, Hostname: part.Part, Setup: part.Setup, Repository: r.repository, Commit: r.candidate,
		})
		*submitted = res.BuildRequested || res.ProcessID != ""
		if err != nil {
			var conflict *ops.MergeConflictError
			if errors.As(err, &conflict) {
				return fail(reviewPhaseBuild, conflict.Error())
			}
			var setupErr *reviewSetupError
			if errors.As(err, &setupErr) {
				return fail(reviewPhaseBuild, "the stage setup is missing or invalid")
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
		svc, found, err = reviewReadStageVersion(ctx, r.d, binding.id, r.candidate)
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

	outcome, reason := r.probe(ctx, binding, part, svc, source)
	switch outcome {
	case previewOK:
		part.Outcome, part.Phase, part.Reason = previewOK, "", ""
		return step(previewPhaseHealth, previewPassed)
	case reviewOutcomeFailed:
		return fail(previewPhaseHealth, reason)
	default:
		return unavailable(reason)
	}
}

func (r *previewStageRun) probe(ctx context.Context, binding previewBinding, part *hq.PreviewBuildPart, svc *platform.ServiceStack, source reviewReadySource) (string, string) {
	if !svc.IsLive() {
		return reviewOutcomeFailed, "the stage service is not running"
	}
	if *source.tree == "" && (r.tree == "" || binding.public) {
		opened, err := source.Open(ctx, r.repository, r.candidate)
		if err != nil {
			return reviewUnavailable, "could not read the candidate's stage setup"
		}
		_ = opened.Archive.Close()
	}
	if r.tree == "" {
		r.tree = *source.tree
	}
	probe := ops.ProbeStage(ctx, r.d.client, r.d.httpClient, binding.id, part.AppVersionID, binding.publicURL, *source.path, binding.public)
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

func reviewReadStageVersion(ctx context.Context, d devGitDeps, serviceID, head string) (*platform.ServiceStack, reviewVersion, error) {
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
	if found.action != reviewBuild || !missing {
		return svc, found, nil
	}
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
	if found.action != reviewBuild {
		return svc, found, nil
	}
	for i := range versions {
		if _, ok := names[versions[i].ID]; !ok {
			return nil, reviewVersion{}, fmt.Errorf("stage version %s is not yet in the name search", versions[i].ID)
		}
	}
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
	*s.path, *s.tree = path, opened.Tree
	opened.ZeropsYaml = yaml
	return opened, nil
}
