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
	previewStageWait        = "stage"
	previewStageLocked      = "stage_lock"
	previewStageUnavailable = "stage_unavailable"
	previewBuildEndedReason = "build_ended"
)

// HQ owns the offline wait of a queued build. A building entry resumes
// the recorded take.
func previewAdmission(link string, build hq.PreviewBuild) previewAction {
	if link != hq.MateLinkLinked || build.ID == "" || build.Repo == "" || build.Head == "" || !hasPreviewBuilds(build.Repo) ||
		(build.Origin != hq.PreviewBuildAccept && build.Origin != hq.PreviewBuildRebuild) {
		return previewIgnore
	}
	switch build.State {
	case hq.PreviewBuildQueued:
		return previewTake
	case hq.PreviewBuildBuilding:
		if build.TakeID != "" && build.Main != "" {
			return previewResume
		}
	case hq.PreviewBuildPassed, hq.PreviewBuildFailed, hq.PreviewBuildStopped, hq.PreviewBuildUnavailable, hq.PreviewBuildVoid:
		return previewIgnore
	}
	return previewIgnore
}

func hasPreviewBuilds(repo string) bool { return repo != hq.RecipeRepo }

type previewObservation struct {
	step       hq.PreviewBuildStep
	waitReason string
	holder     string
	held       bool // the run holds its stages: the wait is over
	tries      int
	now        time.Time
}

// previewNextReport is the report state machine. A report replaces the visible
// steps, so a part can complete its current phase or start its next one. Older
// observations and duplicates cannot change what was already acknowledged.
// A stage that does not answer has three retry times, and a held one none.
func previewNextReport(last hq.PreviewBuildProgress, observed previewObservation) (*hq.PreviewBuildProgress, hq.PreviewBuildState) {
	next := last
	next.Sequence++
	next.Holder = ""
	if observed.waitReason == previewStageLocked {
		// It ends with the stage's holder, at no time the run knows.
		next.Wait, next.Reason, next.RetryAt = previewStageWait, previewStageLocked, ""
		next.Holder = observed.holder
		return &next, hq.PreviewBuildBuilding
	}
	if observed.waitReason != "" {
		delay := reviewRetryDelay(observed.tries)
		if delay == 0 {
			return nil, hq.PreviewBuildUnavailable
		}
		next.Wait, next.Reason = previewStageWait, observed.waitReason
		next.RetryAt = observed.now.Add(delay).UTC().Format(time.RFC3339Nano)
		return &next, hq.PreviewBuildBuilding
	}

	if observed.held {
		if last.Wait == "" {
			return nil, hq.PreviewBuildBuilding
		}
		next.Wait, next.Reason, next.RetryAt = "", "", ""
		return &next, hq.PreviewBuildBuilding
	}

	step := observed.step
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
	next.Wait, next.Reason, next.RetryAt = "", "", ""
	return &next, hq.PreviewBuildBuilding
}

func previewLastStep(steps []hq.PreviewBuildStep, part string) int {
	for i := len(steps) - 1; i >= 0; i-- {
		if steps[i].Part == part {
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
	partToSubmit
	partSubmitted // the stage has this run's candidate, or may get it
	partBuilding
	partProbing
	partPassed
	partFailed
)

// previewSeen is one observation of a part.
type previewSeen uint8

const (
	seenNothing  previewSeen = iota // the stage did not answer
	seenAbsent                      // the stage has no candidate of this build
	seenInactive                    // its candidate neither serves nor builds
	seenLive                        // its candidate's build is live
	seenActive
	seenFailed
	seenGivenUp // the run gave the stages up and holds them again
	submitAccepted
	submitLost    // asked, and the answer is lost
	submitRefused // the source cannot be built
	submitUnasked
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
	case seen == seenGivenUp && (state == partUnread || state == partToSubmit):
		return partUnread
	case seen == seenGivenUp:
		return partSubmitted
	case state == partPassed:
		return partPassed
	case reading && seen == seenActive:
		return partProbing
	case reading && seen == seenFailed:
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

// previewSource is whether the stages of a build are built or already run its
// source. Only an Accept can find them running it.
type previewSource uint8

const (
	sourceBuilt previewSource = iota
	sourceUnread
	sourceRuns // every stage runs a work build's candidate of it: nothing is submitted
)

// previewSourceOf decides it once, from one read of every stage. A stage that
// could not be read is no proof of either.
func previewSourceOf(source previewSource, reads []previewStageRead) previewSource {
	if source != sourceUnread {
		return source
	}
	source = sourceRuns
	for _, read := range reads {
		switch {
		case read.svc == nil:
			source = sourceUnread
		case read.found.built == "":
			return sourceBuilt
		}
	}
	return source
}

type reviewVersion struct {
	seen                previewSeen
	id, process, status string
	build               *platform.BuildInfo
	// built is the active version's ID when a work build's candidate of the
	// same source is active and this build has no candidate on the stage.
	built string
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
			if p.AppVersion != nil && p.AppVersion.ID == v.ID && p.Status == platform.ProcessStatusFailed && reviewTouches(p, service) {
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

// previewBuiltVersion is the stage's active version if it is a work build's
// candidate of the source and nothing is changing the version the stage runs.
func previewBuiltVersion(workSource, service, active string, versions []platform.AppVersionEvent, processes []platform.Process) string {
	if workSource == "" || slices.ContainsFunc(processes, func(p platform.Process) bool { return ops.IsStageVersionProcess(p, service) }) {
		return ""
	}
	for _, v := range versions {
		if active == v.ID && strings.HasPrefix(v.Name, ops.AppVersionName(workSource)) {
			return v.ID
		}
	}
	return ""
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
