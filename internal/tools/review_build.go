package tools

import (
	"cmp"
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
// the recorded take. Only Accept and Rebuild build a change's previews; a
// build of any other origin is never taken. A build covers one or more
// repositories, each with its queued head; one naming the recipe repository
// alone is no Preview build, while the recipe repository beside a code
// repository is a Draft's new parts' tier entries, which build no part
// (docs/spec-mate.md §2.8b B-10).
func previewAdmission(build hq.PreviewBuild) previewAction {
	if build.ID == "" || len(build.Repos) == 0 || slices.ContainsFunc(build.Repos, func(r hq.BuildRepo) bool {
		return r.Repo == "" || r.Head == ""
	}) || !slices.ContainsFunc(build.Repos, func(r hq.BuildRepo) bool { return hasPreviewBuilds(r.Repo) }) || build.Origin != hq.PreviewBuildAccept && build.Origin != hq.PreviewBuildRebuild {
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
// What does not answer is tried again at reviewRetryDelay's times.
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
	if step.Part == "" || previewPhaseOrder(step.Phase) == 0 {
		return nil, hq.PreviewBuildBuilding
	}
	var previous hq.PreviewBuildStep
	index := previewLastStep(last.Steps, step.Part)
	if index >= 0 {
		previous = last.Steps[index]
	}
	if last.Wait != "" && index >= 0 && step == previous && step.State == previewStarted {
		next.Wait, next.RetryAt = "", ""
		return &next, hq.PreviewBuildBuilding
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

// previewLastStep is the index of part's last build, deploy or health step.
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

// poolSetupOf is the setup the pool named pool deploys with: its record's
// primary setup, else the pool's own name, as the seed names it; "" for no
// record.
func poolSetupOf(metas []*workflow.ServiceMeta, pool string) string {
	for _, meta := range metas {
		if pool == "" || meta.Hostname != pool {
			continue
		}
		return cmp.Or(meta.PrimarySetupName, meta.Hostname)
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
	partUnavailable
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
	seenUnbuilt   // Zerops itself failed its candidate's build
	importAsked   // the import was answered, or asked and its answer lost
	importRefused // no hostname is free, or Zerops refused the import
	importUnasked
	submitAccepted
	submitLost    // asked, and the answer is lost
	submitRefused // the source cannot be built
	submitUnasked
	namingRefused
	seenUploading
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
	case state == partUnavailable || seen == namingRefused:
		return partUnavailable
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
	case (state == partUnread || state == partSubmitted) && (seen == seenAbsent || seen == seenUploading), state == partUnread && seen == seenUnbuilt:
		return partToSubmit
	case reading && seen == seenUnbuilt:
		return partUnread
	case state == partToSubmit && seen == seenActive:
		return partProbing
	case state == partToSubmit && seen == seenFailed:
		return partFailed
	case state == partToSubmit && (seen == submitAccepted || seen == seenLive):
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
	seen        previewSeen
	id, process string
	status      platform.VersionStatus
	build       *platform.BuildInfo
	// created is when Zerops created a version read from the service's
	// versions, "" for one read from a process alone.
	created string
	// outrun is whether a newer version zcp deployed for another commit runs in its place.
	outrun bool
	// unready is the time the version's readiness check had and did not pass in
	// (ops.Unready), 0 for any other.
	unready time.Duration
	// zeropsFailed is how many of its builds Zerops itself failed.
	zeropsFailed int
}

// reviewVersionOf projects the named, direct stage versions and their builds.
// An active version is not settled while another one's process is live.
func reviewVersionOf(head, service, active string, versions []platform.AppVersionEvent, processes []platform.Process) reviewVersion {
	name := ops.AppVersionName(head)
	outruns := func(sequence int) bool {
		return slices.ContainsFunc(versions, func(runs platform.AppVersionEvent) bool {
			return runs.ID == active && runs.Sequence > sequence && topology.AppVersionCommit(runs.Name) != ""
		})
	}
	observed := reviewVersion{seen: seenAbsent}
	for _, p := range processes {
		if p.ActionName != "stack.build" || p.AppVersion == nil || p.AppVersion.ID == "" || p.AppVersion.Name != name || !reviewTouches(p, service) {
			continue
		}
		if ops.IsProcessLive(p.Status) && p.ID != "" {
			return reviewVersion{seen: seenLive, id: p.AppVersion.ID, process: p.ID}
		}
		// Zerops keeps a service's last versions, so one it lists no more is older than what runs.
		observed = reviewVersion{seen: seenInactive, id: p.AppVersion.ID, outrun: outruns(0)}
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
		if v.Name != name || v.Status.Is(platform.AppVersionStatusUploading) {
			continue
		}
		failed := v.Status.Failed() || v.Status.Cancelled()
		for _, p := range processes {
			if p.AppVersion != nil && p.AppVersion.ID == v.ID && ops.ProcessOutcomeOf(p.Status) == ops.ProcessFailed && reviewTouches(p, service) {
				failed = true
			}
		}
		if id := ops.ZeropsFailedVersion(processes, v.ID); id != "" && !v.Status.Cancelled() {
			tries := 0
			for _, p := range processes {
				if p.AppVersion != nil && p.AppVersion.Name == name && reviewTouches(p, service) && ops.ZeropsFailed(p) {
					tries++
				}
			}
			return reviewVersion{seen: seenUnbuilt, id: v.ID, process: id, status: v.Status, created: v.Created, zeropsFailed: tries}
		}
		if failed {
			end := reviewVersion{seen: seenFailed, id: v.ID, status: v.Status, build: v.Build, created: v.Created, outrun: outruns(v.Sequence)}
			if p := ops.UnreadyVersion(processes, v.ID); p != nil {
				end.unready = ops.Unready(*p)
			}
			return end
		}
		return reviewVersion{seen: seenInactive, id: v.ID, status: v.Status, created: v.Created, outrun: outruns(v.Sequence)}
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

func reviewFailurePhase(status platform.VersionStatus) string {
	if phase := status.FailedPhase(); phase == platform.VersionPhasePrepare || phase == platform.VersionPhaseInit {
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

// hqRetryDelay is the wait before HQ is asked again where only its answer ends the asking.
func hqRetryDelay(tries int) time.Duration {
	return cmp.Or(reviewRetryDelay(tries), time.Minute)
}

// reviewRetryDelay bounds the retries of one thing that does not answer: a
// service we do not own is retried after 10 s, 20 s and 40 s, then every minute for five minutes,
// so its answer waits a minute at most for the next try. Nothing tells the
// Mate that it answers again.
func reviewRetryDelay(tries int) time.Duration {
	switch {
	case tries < 3:
		return 10 * time.Second << tries
	case tries < 8:
		return time.Minute
	default:
		return 0
	}
}
