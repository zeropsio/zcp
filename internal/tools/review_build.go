package tools

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

type previewAction uint8

const (
	previewIgnore previewAction = iota
	previewTake
	previewResume
)

const (
	reviewUnavailable       = "unavailable"
	reviewOutcomeFailed     = "failed"
	previewOK               = "ok"
	previewNotRun           = "not_run"
	reviewPhaseBuild        = "build"
	reviewPhaseDeploy       = "deploy"
	previewPhaseHealth      = "health"
	previewStarted          = "started"
	previewPassed           = "passed"
	previewWaitUnavailable  = "unavailable"
	previewBuildEndedReason = "build_ended"
)

// HQ owns the offline wait of a queued build. A building entry resumes
// the recorded take. A build covers one or more repositories, each with its
// queued head; one naming the setup repository is no Preview build.
func previewAdmission(build hq.PreviewBuild) previewAction {
	if build.ID == "" || len(build.Repos) == 0 || slices.ContainsFunc(build.Repos, func(r hq.BuildRepo) bool {
		return r.Repo == "" || r.Head == "" || !hasPreviewBuilds(r.Repo)
	}) || !slices.Contains([]hq.PreviewBuildOrigin{hq.PreviewBuildAccept, hq.PreviewBuildRebuild, hq.PreviewBuildDescribe}, build.Origin) {
		return previewIgnore
	}
	switch build.State {
	case hq.PreviewBuildQueued:
		return previewTake
	case hq.PreviewBuildBuilding:
		if build.TakeID != "" && !slices.ContainsFunc(build.Repos, func(r hq.BuildRepo) bool { return r.Main == "" }) {
			return previewResume
		}
	case hq.PreviewBuildPassed, hq.PreviewBuildFailed, hq.PreviewBuildStopped, hq.PreviewBuildUnavailable, hq.PreviewBuildVoid:
		return previewIgnore
	}
	return previewIgnore
}

func hasPreviewBuilds(repo string) bool { return repo != hq.RecipeRepo }

type previewObservation struct {
	step        hq.PreviewBuildStep
	unavailable bool // Zerops or a part's service did not answer
	tries       int
	now         time.Time
}

// previewNextReport is the report state machine. A report replaces the visible
// steps, so a part can complete its current phase or start its next one. Older
// observations and duplicates cannot change what was already acknowledged.
// What does not answer has three retry times.
func previewNextReport(last hq.PreviewBuildProgress, observed previewObservation) (*hq.PreviewBuildProgress, hq.PreviewBuildState) {
	next := last
	next.Sequence++
	if observed.unavailable {
		delay := reviewRetryDelay(observed.tries)
		if delay == 0 {
			return nil, hq.PreviewBuildUnavailable
		}
		next.Wait = previewWaitUnavailable
		next.RetryAt = observed.now.Add(delay).UTC().Format(time.RFC3339Nano)
		return &next, hq.PreviewBuildBuilding
	}

	step := observed.step
	if step.Phase == hq.PreviewPhaseCheck {
		return previewNextCheck(last, next, step), hq.PreviewBuildBuilding
	}
	if step.Part == "" || previewPhaseOrder(step.Phase) == 0 {
		return nil, hq.PreviewBuildBuilding
	}
	var previous hq.PreviewBuildStep
	index := previewLastStep(last.Steps, step.Part)
	if index >= 0 {
		previous = last.Steps[index]
	}
	if step.State == previewStarted {
		if index >= 0 && (previous.State != previewPassed || previewPhaseOrder(step.Phase) != previewPhaseOrder(previous.Phase)+1) {
			return nil, hq.PreviewBuildBuilding
		}
		next.Steps = append(slices.Clone(last.Steps), step)
	} else {
		if previous.Phase != step.Phase || previous.State != previewStarted || (step.State != previewPassed && step.State != reviewOutcomeFailed) {
			return nil, hq.PreviewBuildBuilding
		}
		next.Steps = slices.Clone(last.Steps)
		next.Steps[index] = step
	}
	next.Wait, next.RetryAt = "", ""
	return &next, hq.PreviewBuildBuilding
}

// previewNextCheck is next with a declared check's step: one starts once,
// after its part's last phase passed, and ends passed or failed once.
func previewNextCheck(last hq.PreviewBuildProgress, next hq.PreviewBuildProgress, step hq.PreviewBuildStep) *hq.PreviewBuildProgress {
	if step.Part == "" || step.Name == "" {
		return nil
	}
	index := slices.IndexFunc(last.Steps, func(s hq.PreviewBuildStep) bool {
		return s.Part == step.Part && s.Phase == hq.PreviewPhaseCheck && s.Name == step.Name
	})
	if step.State == previewStarted {
		if index >= 0 {
			return nil
		}
		next.Steps = append(slices.Clone(last.Steps), step)
	} else {
		if index < 0 || last.Steps[index].State != previewStarted || (step.State != previewPassed && step.State != reviewOutcomeFailed) {
			return nil
		}
		next.Steps = slices.Clone(last.Steps)
		next.Steps[index] = step
	}
	next.Wait, next.RetryAt = "", ""
	return &next
}

// previewLastStep is the index of part's last build, deploy or health step;
// a declared check's step is no phase of the part's own.
func previewLastStep(steps []hq.PreviewBuildStep, part string) int {
	for i := len(steps) - 1; i >= 0; i-- {
		if steps[i].Part == part && steps[i].Phase != hq.PreviewPhaseCheck {
			return i
		}
	}
	return -1
}

func previewPhaseOrder(phase string) int {
	switch phase {
	case reviewPhaseBuild:
		return 1
	case reviewPhaseDeploy:
		return 2
	case previewPhaseHealth:
		return 3
	default:
		return 0
	}
}

func previewOutcome(parts []hq.PreviewBuildPart) hq.PreviewBuildState {
	outcome := hq.PreviewBuildPassed
	for _, part := range parts {
		switch part.Outcome {
		case reviewOutcomeFailed:
			return hq.PreviewBuildFailed
		case previewOK:
		default:
			outcome = hq.PreviewBuildUnavailable
		}
	}
	return outcome
}

func reviewPairOutside(meta *workflow.ServiceMeta, app, repo string) bool {
	return meta == nil || meta.HQ == nil || meta.HQ.AppID != app || meta.HQ.Repo != repo
}

// reviewStages reads the same per-pair setup records the stand-up writes.
func reviewStages(metas []*workflow.ServiceMeta, app, repo string) []topology.StageRef {
	var stages []topology.StageRef
	seen := make(map[string]bool)
	for _, meta := range metas {
		if reviewPairOutside(meta, app, repo) {
			continue
		}
		for _, stage := range meta.Stages {
			if stage.Hostname == "" || seen[stage.Hostname] {
				continue
			}
			stages = append(stages, stage)
			seen[stage.Hostname] = true
		}
	}
	return stages
}

// reviewPoolForStage reads the pool half of stage's pair. A classic pair has
// no pool and a stage outside this repository has no answer.
func reviewPoolForStage(metas []*workflow.ServiceMeta, app, repo, stage string) string {
	for _, meta := range metas {
		if reviewPairOutside(meta, app, repo) || !meta.DevIsPool() {
			continue
		}
		if slices.ContainsFunc(meta.Stages, func(candidate topology.StageRef) bool { return candidate.Hostname == stage }) {
			return meta.Hostname
		}
	}
	return ""
}

// reviewStageSetups fills an as-yet-unrecorded setup from the same tier rows
// the stand-up uses. A missing row is not a hostname-shaped guess.
func reviewStageSetups(stages []topology.StageRef, tier workflow.MateTier, repo string) error {
	for i := range stages {
		if stages[i].SetupName != "" {
			continue
		}
		for _, pair := range tier.Pairs {
			if pair.RepoName != repo {
				continue
			}
			for _, stage := range pair.Stages {
				if stage.Hostname == stages[i].Hostname {
					stages[i].SetupName = stage.Setup
				}
			}
		}
		if stages[i].SetupName == "" {
			return fmt.Errorf("setup for stage %s is not wired", stages[i].Hostname)
		}
	}
	return nil
}

// previewPartState is where one part of a taken build is. Its rows are
// docs/spec-mate.md §2.8a.6.
type previewPartState uint8

const (
	partUnread previewPartState = iota
	partToCreate
	partToSubmit
	partSubmitted // the service has this run's candidate, or may get it
	partBuilding
	partProbing
	partPassed
	partFailed
)

// previewSeen is one observation of a part.
type previewSeen uint8

const (
	seenNothing  previewSeen = iota // Zerops or the part's service did not answer
	seenMissing                     // the change has no service of the part
	seenAbsent                      // the service has no candidate of this build
	seenInactive                    // its candidate neither serves nor builds
	seenLive                        // its candidate's build is live
	seenActive
	seenFailed
	importAsked   // the import was answered, or asked and its answer lost
	importRefused // no hostname is free, or Zerops refused the import
	importUnasked
	submitAccepted
	submitLost    // asked, and the answer is lost
	submitRefused // the source cannot be built
	submitUnasked
	seenStuck // a process of the part was still running past its bound
	probeHealthy
	probeUnhealthy
	probeUnverified
)

// nextPart is the only decision on a part's state. Unread and submitted wait
// for another pass; every other state leads on in the same pass.
func nextPart(state previewPartState, seen previewSeen) previewPartState {
	reading := state == partUnread || state == partSubmitted || state == partBuilding
	switch {
	case state == partFailed:
		return partFailed
	case state == partPassed:
		return partPassed
	case state == partUnread && seen == seenMissing:
		return partToCreate
	case state == partToCreate && seen == importRefused:
		return partFailed
	case state == partToCreate:
		return partUnread
	case reading && seen == seenActive:
		return partProbing
	case reading && seen == seenFailed, (reading || state == partToSubmit) && seen == seenStuck:
		return partFailed
	case reading && seen == seenLive && state != partBuilding:
		return partBuilding
	case state == partUnread && seen == seenAbsent:
		return partToSubmit
	case state == partToSubmit && seen == submitAccepted:
		return partBuilding
	case state == partToSubmit && seen == submitRefused:
		return partFailed
	case state == partUnread, state == partToSubmit && seen != submitLost:
		return partUnread
	case state == partProbing && seen == probeHealthy:
		return partPassed
	case state == partProbing && seen == probeUnhealthy:
		return partFailed
	default:
		return partSubmitted
	}
}

type reviewVersion struct {
	seen                previewSeen
	id, process, status string
	build               *platform.BuildInfo
}

// reviewVersionOf projects the named, direct stage versions and their builds.
// An active version is not settled while another one's process is live.
func reviewVersionOf(head, service, active string, versions []platform.AppVersionEvent, processes []platform.Process) reviewVersion {
	name := ops.AppVersionName(head)
	observed := reviewVersion{seen: seenAbsent}
	for _, p := range processes {
		if p.ActionName != "stack.build" || p.AppVersion == nil || p.AppVersion.ID == "" || p.AppVersion.Name != name || !reviewTouches(p, service) {
			continue
		}
		if ops.IsProcessLive(p.Status) && p.ID != "" {
			return reviewVersion{seen: seenLive, id: p.AppVersion.ID, process: p.ID}
		}
		observed = reviewVersion{seen: seenInactive, id: p.AppVersion.ID}
	}
	for _, v := range versions {
		if v.ID == active && v.Name == name {
			seen := seenActive
			if slices.ContainsFunc(processes, func(p platform.Process) bool {
				return ops.IsStageVersionProcess(p, service) && (p.AppVersion == nil || p.AppVersion.ID != v.ID)
			}) {
				seen = seenInactive
			}
			return reviewVersion{seen: seen, id: v.ID, status: v.Status}
		}
	}
	for _, v := range versions {
		// An upload no build was asked for is no candidate; the submit removes it.
		if v.Name != name || v.Status == platform.AppVersionStatusUploading {
			continue
		}
		failed := reviewFailedStatus(v.Status)
		for _, p := range processes {
			if p.AppVersion != nil && p.AppVersion.ID == v.ID && ops.ProcessOutcomeOf(p.Status) == ops.ProcessFailed && reviewTouches(p, service) {
				failed = true
			}
		}
		if failed {
			return reviewVersion{seen: seenFailed, id: v.ID, status: v.Status, build: v.Build}
		}
		return reviewVersion{seen: seenInactive, id: v.ID, status: v.Status}
	}
	return observed
}

func reviewTouches(p platform.Process, service string) bool {
	for _, ref := range p.ServiceStacks {
		if ref.ID == service {
			return true
		}
	}
	return false
}

func reviewFailedStatus(status string) bool {
	return status == platform.BuildStatusBuildFailed || status == platform.BuildStatusDeployFailed || status == platform.BuildStatusPreparingRuntimeFail || status == "BUILD_VALIDATION_FAILED"
}

func reviewFailurePhase(status string) string {
	if status == platform.BuildStatusDeployFailed || status == platform.BuildStatusPreparingRuntimeFail {
		return reviewPhaseDeploy
	}
	return reviewPhaseBuild
}

func previewReason(reason string) string {
	return limitPreviewReason(strings.Join(strings.Fields(reason), " "))
}

var (
	reasonURL      = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://\S*[@?]\S*`)
	reasonQuery    = regexp.MustCompile(`(/[^\s?]*)\?\S+`)
	reasonKeyValue = regexp.MustCompile(`(?i)([\w-]*(?:password|passwd|secret|token|api[_-]?key|access[_-]?key|authorization)["']?\s*[=:]\s*["']?)(?:(?:bearer|basic)\s+)?[^\s"',;}]{4,}`)
	reasonBearer   = regexp.MustCompile(`(?i)\b(bearer\s+)\S{8,}`)
)

const reasonRedaction = "[redacted]"

// maskReviewLogCredentials removes recognizable credential shapes.
func maskReviewLogCredentials(line string) string {
	line = reasonURL.ReplaceAllString(line, reasonRedaction)
	line = reasonQuery.ReplaceAllString(line, "$1")
	line = reasonKeyValue.ReplaceAllString(line, "${1}"+reasonRedaction)
	return reasonBearer.ReplaceAllString(line, "${1}"+reasonRedaction)
}

func limitPreviewReason(reason string) string {
	runes := []rune(reason)
	if len(runes) > 300 {
		runes = runes[:300]
	}
	return string(runes)
}

// reviewRetryDelay bounds the retries of one thing that does not answer.
func reviewRetryDelay(tries int) time.Duration {
	switch tries {
	case 0:
		return time.Minute
	case 1:
		return 5 * time.Minute
	case 2:
		return 15 * time.Minute
	default:
		return 0
	}
}
