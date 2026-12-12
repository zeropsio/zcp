package tools

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// previewCheckID stands for a build ID in the hand-over check's candidate
// names: a check is no HQ build, and an Accept of the same head on the same
// main adopts the candidate it verified (docs/spec-mate.md §2.8a.6,
// Hand-over check).
const previewCheckID = "hand-over check"

// previewCheckWithin bounds a hand-over check: a preview's import, build,
// deploy and probe. The hold outlives it a little, so a check that dies
// leaves nothing held.
const (
	previewCheckWithin = 40 * time.Minute
	previewCheckHold   = 45 * time.Minute
)

// stageCheck is what the hand-over check of one Draft revision found:
// the parts it built (none for a revision that defines its stages as main
// does) and, when the revision may not be reported ready, why.
type stageCheck struct {
	built   []string
	refusal *platform.PlatformError
	// failed is each failed part's reason.
	failed map[string]string
	// handedOff: the build was handed to the check's owner (status.handOff).
	handedOff bool
}

// handOverCheck runs checkDraftStages where it applies: in a Mate's
// container with a platform client; elsewhere there are no previews.
func handOverCheck(ctx context.Context, httpClient ops.HTTPDoer, deps ops.LeaseDeps, rt runtime.Info, hqc hq.Client, app, repo string, number int, head string, status *checkStatus) stageCheck {
	if !rt.MateEnabled || !rt.InContainer || deps.Client == nil {
		return stageCheck{}
	}
	d := devGitDeps{client: deps.Client, logFetcher: platform.NewLogFetcher(), httpClient: httpClient, rt: rt, stateDir: deps.StateDir}
	return checkDraftStages(ctx, d, hqc, app, repo, number, head, status)
}

// checkDraftStages is the hand-over check: before a Draft revision is
// reported ready, each part of repo whose stage definition the revision
// changes (ops.StageDefinitionChanged, its head merged onto main against
// main) is built into the change's own preview by the Preview build's own
// run, as Accept builds it, and must pass; a revision that changes no
// part's stage definition builds nothing. The run reports to nobody: HQ
// learns only the description that follows a pass; status, the checks
// section, shows it running and how it ended.
func checkDraftStages(ctx context.Context, d devGitDeps, hqc hq.Client, app, repo string, number int, head string, status *checkStatus) stageCheck {
	if !hasPreviewBuilds(repo) {
		return stageCheck{}
	}
	read := hqc.ReadMate(hq.MatePartRepos, hq.MatePartPreviewBuilds)
	unverified := func(why string) stageCheck {
		return stageCheck{refusal: platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("Draft #%d was not reported ready: zcp could not check whether it changes how a stage builds (%s).", number, why),
			"Describe the change again in a moment.")}
	}
	if read.Cause != nil {
		return unverified("HQ did not answer the Mate's state")
	}
	builds, err := read.PreviewBuilds()
	if err != nil {
		return unverified("HQ did not answer the Preview builds")
	}
	for _, build := range builds {
		if build.Number == number && (build.State == hq.PreviewBuildQueued || build.State == hq.PreviewBuildBuilding) {
			return stageCheck{refusal: platform.NewPlatformError(platform.ErrPrerequisiteMissing,
				fmt.Sprintf("Draft #%d was not reported ready: a Preview build of it is running, and its previews are that build's.", number),
				"Describe the change again once that build ended.")}
		}
	}
	main := previewMain(read, repo)
	if main == "" {
		return unverified("the main of " + repo + " is unknown")
	}
	metas, err := workflow.ListServiceMetas(d.stateDir)
	if err != nil {
		return unverified("the stage records could not be read")
	}
	var tier *workflow.MateTier
	parts, err := previewRepoParts(ctx, hqc, app, repo, metas, hq.PreviewPart{Repo: repo, Role: topology.PreviewChanged}, &tier)
	if err != nil {
		return unverified(err.Error())
	}
	mainDef, headDef, err := ops.ReadStageDefinitions(ctx, d.httpClient, hqIdentity(d.rt), app+"/"+repo, main, head)
	if err != nil {
		return unverified("the change's zerops.yaml could not be read from HQ: " + err.Error())
	}
	changed := parts[:0]
	for _, part := range parts {
		if ops.StageDefinitionChanged(mainDef, headDef, part.Setup, reviewPoolForStage(metas, app, repo, part.Part)) {
			changed = append(changed, part)
		}
	}
	if len(changed) == 0 {
		return stageCheck{}
	}
	bindings, err := previewBindings(ctx, d, changed, metas, app, map[string]string{repo: main}, read)
	if err != nil {
		return unverified(err.Error())
	}
	if status.handsOff() {
		if err := status.handOff(); err != nil {
			return unverified("its check could not be started: " + err.Error())
		}
		return stageCheck{handedOff: true}
	}
	release, err := ops.HoldPreview(d.stateDir, number, time.Now().Add(previewCheckHold))
	if err != nil {
		return unverified("its previews could not be held")
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, previewCheckWithin)
	defer cancel()
	repos := []hq.BuildRepo{{Repo: repo, Head: head, Main: main}}
	work := &previewWork{app: app, build: hq.PreviewBuild{ID: previewCheckID, Number: number, Repos: repos}, read: func() hq.MateRead { return read },
		waits: handOverWaits()}
	report := previewReport{buildID: previewCheckID, waits: &work.waits, handover: true, watch: status.steps}
	run := previewRunOf(ctx, d, work, repos, &report)
	run.handover = true
	result := hq.PreviewBuildFinish{Repos: previewFinishRepos(work.build), Parts: make([]hq.PreviewBuildPart, len(bindings))}
	check := stageCheck{failed: map[string]string{}}
	for i, binding := range bindings {
		result.Parts[i] = hq.PreviewBuildPart{PreviewPart: binding.part, Outcome: previewNotRun}
		check.built = append(check.built, binding.part.Part)
	}
	status.begin(check.built)
	if err := run.run(ctx, bindings, &result); err != nil {
		check.refusal = unverified(err.Error()).refusal
		return check
	}
	for _, part := range result.Parts {
		if part.Outcome == reviewOutcomeFailed {
			check.failed[part.Part] = part.Reason
		}
	}
	check.refusal = stageCheckRefusal(number, result, run.evidence)
	return check
}

// handOverWaits give a hand-over check the Preview build's retry clock: a
// preview it just imported that Zerops does not show yet is read again after
// the build's waits (one, five, fifteen minutes), not answered as unavailable
// on the first pass. Its owner outlives the describe call, so it can wait.
func handOverWaits() previewWaits {
	var waits previewWaits
	waits.retryAt = sleepUntil
	return waits
}

// sleepUntil returns at at, or with the stop of ctx.
func sleepUntil(ctx context.Context, at time.Time) error {
	timer := time.NewTimer(time.Until(at))
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wait to read the previews again: %w", ctx.Err())
	}
}

// words tell the agent which stages a passing check built; none for a
// revision that changes no stage's definition.
func (c stageCheck) words() string {
	if len(c.built) == 0 {
		return ""
	}
	return fmt.Sprintf("This revision changes how %s builds, so zcp built it from this head as its Preview build will and it passed its readiness and HTTP check. ", strings.Join(c.built, ", "))
}

// stageCheckRefusal is the hand-over check's answer for one run's result:
// none on a pass; on a failure each failed part's phase and reason, the
// words its Preview build would show, and the evidence the run kept of it
// (its log's last lines); else why it could not be verified.
func stageCheckRefusal(number int, result hq.PreviewBuildFinish, evidence map[string]string) *platform.PlatformError {
	switch result.Outcome {
	case hq.PreviewBuildPassed:
		return nil
	case hq.PreviewBuildQueued, hq.PreviewBuildBuilding, hq.PreviewBuildStopped, hq.PreviewBuildUnavailable, hq.PreviewBuildVoid:
		return stageCheckUnfinished(number, result)
	case hq.PreviewBuildFailed:
		var failed, shown []string
		for _, part := range result.Parts {
			if part.Outcome == reviewOutcomeFailed {
				failed = append(failed, fmt.Sprintf("%s failed in %s: %s", part.Part, part.Phase, part.Reason))
				if seen := evidence[part.Part]; seen != "" {
					shown = append(shown, fmt.Sprintf("%s (%s): %s", part.Part, part.Phase, seen))
				}
			}
		}
		message := fmt.Sprintf("Draft #%d changes how its stage builds, so zcp built it as its Preview build will, and it failed: %s. Nothing was written to HQ: the Draft is not ready.",
			number, strings.Join(failed, "; "))
		if len(shown) > 0 {
			message += "\n\n" + strings.Join(shown, "\n\n")
		}
		return platform.NewPlatformError(platform.ErrDeployFailed, message,
			"Fix what the reason names (the stage's setup in zerops.yaml, its build, start or port), verify it on the dev server, then commit, push and describe the change again.")
	}
	return stageCheckUnfinished(number, result)
}

// stageCheckUnfinished is why a check that neither passed nor failed could
// not verify the revision: its first unavailable part's reason, else the
// run's.
func stageCheckStopped(number int) *platform.PlatformError {
	return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		fmt.Sprintf("Draft #%d was not reported ready: its check stopped before it ended (zcp was stopped, or the check ran past %s).", number, stageCheckBound),
		"Describe the change again to check it anew.")
}

func stageCheckUnfinished(number int, result hq.PreviewBuildFinish) *platform.PlatformError {
	why := result.Reason
	for _, part := range result.Parts {
		if part.Outcome == reviewUnavailable && part.Reason != "" {
			why = part.Part + ": " + part.Reason
			break
		}
	}
	return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		fmt.Sprintf("Draft #%d changes how its stage builds, and zcp could not finish building and verifying it (%s). Nothing was written to HQ: the Draft is not ready.", number, why),
		"Describe the change again in a moment.")
}
