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
	tries      int
	now        time.Time
}

// previewNextReport is the report state machine. A report replaces the visible
// steps, so a part can complete its current phase or start its next one. Older
// observations and duplicates cannot change what was already acknowledged.
// A stage that does not answer has three retry times, and a held one no last.
func previewNextReport(last hq.PreviewBuildProgress, observed previewObservation) (*hq.PreviewBuildProgress, hq.PreviewBuildState) {
	next := last
	next.Sequence++
	if observed.waitReason != "" {
		tries := observed.tries
		if observed.waitReason == previewStageLocked {
			tries = min(tries, 2) // It ends with the stage's holder.
		}
		delay := reviewRetryDelay(tries)
		if delay == 0 {
			return nil, hq.PreviewBuildUnavailable
		}
		next.Wait, next.Reason = previewStageWait, observed.waitReason
		next.RetryAt = observed.now.Add(delay).UTC().Format(time.RFC3339Nano)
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

type reviewVersionAction uint8

const (
	reviewBuild reviewVersionAction = iota
	reviewJoin
	reviewProbe
	reviewFailed
	reviewUnknown
)

type reviewVersion struct {
	action              reviewVersionAction
	id, process, status string
	// built is the active version's ID when a work build's candidate of the
	// same source is active and this build has no candidate on the stage.
	built string
}

// reviewVersionOf projects the named, direct stage versions and their builds.
func reviewVersionOf(head, service, active string, resumed bool, versions []platform.AppVersionEvent, processes []platform.Process) reviewVersion {
	name := ops.AppVersionName(head)
	observed := reviewVersion{action: reviewBuild}
	for _, p := range processes {
		if p.ActionName != "stack.build" || p.AppVersion == nil || p.AppVersion.ID == "" || p.AppVersion.Name != name || !reviewTouches(p, service) {
			continue
		}
		if ops.IsProcessLive(p.Status) && p.ID != "" {
			return reviewVersion{action: reviewJoin, id: p.AppVersion.ID, process: p.ID}
		}
		if resumed {
			observed = reviewVersion{action: reviewUnknown, id: p.AppVersion.ID}
		}
	}
	for _, v := range versions {
		if v.ID == active && v.Name == name {
			return reviewVersion{action: reviewProbe, id: v.ID, status: v.Status}
		}
	}
	for _, v := range versions {
		// On restart a named upload could have been handed to the build already.
		if v.Name != name || v.Status == platform.AppVersionStatusUploading && !resumed {
			continue
		}
		failed := reviewFailedStatus(v.Status)
		for _, p := range processes {
			if p.AppVersion != nil && p.AppVersion.ID == v.ID && p.Status == platform.ProcessStatusFailed && reviewTouches(p, service) {
				failed = true
			}
		}
		if failed {
			return reviewVersion{action: reviewFailed, id: v.ID, status: v.Status}
		}
		return reviewVersion{action: reviewUnknown, id: v.ID, status: v.Status}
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

// reviewLogReason is a log line as a reason. An application writes its log, so
// the line's credentials, its URLs with user info and its queries are left out.
func reviewLogReason(line string) string {
	line = reasonURL.ReplaceAllString(line, reasonRedaction)
	line = reasonQuery.ReplaceAllString(line, "$1")
	line = reasonKeyValue.ReplaceAllString(line, "${1}"+reasonRedaction)
	line = reasonBearer.ReplaceAllString(line, "${1}"+reasonRedaction)
	return previewReason(line)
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
