package tools

import (
	"context"
	"fmt"
	"slices"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/ops/git"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

type workBuildFacts struct {
	repo            string
	firstVersion    bool
	setupFiles      bool
	stageSetChanged bool
	pairMissing     bool
}

func workBuildTrigger(facts workBuildFacts) hq.PreviewBuildTrigger {
	switch {
	case !hasPreviewBuilds(facts.repo):
		return ""
	case facts.firstVersion:
		return hq.PreviewTriggerFirstVersion
	case facts.setupFiles:
		return hq.PreviewTriggerSetupFiles
	case facts.stageSetChanged:
		return hq.PreviewTriggerPartsChanged
	case facts.pairMissing:
		return hq.PreviewTriggerPairMissing
	default:
		return ""
	}
}

// describeAdmits returns the trigger that still requires a Preview build.
func describeAdmits(trigger hq.PreviewBuildTrigger, build *hq.PreviewBuild, head, main string) hq.PreviewBuildTrigger {
	if trigger == "" || trigger == hq.PreviewTriggerAsked {
		return ""
	}
	if workBuildPassed(build, head, main) {
		return ""
	}
	return trigger
}

func workBuildPassed(build *hq.PreviewBuild, head, main string) bool {
	return build != nil && build.Origin == hq.PreviewBuildWork && build.State == hq.PreviewBuildPassed &&
		head != "" && main != "" && build.Head == head && build.Main == main
}

func workBuildState(target changeTarget, number int, state *hq.MateState) (*hq.MateRepo, *hq.MateChange, error) {
	if state != nil && state.AppID != nil && *state.AppID == target.AppID {
		repo := previewRepo(state, target.Repo)
		if repo != nil && repo.FirstVersion != nil && repo.MainHead != nil && topology.IsCommitID(*repo.MainHead) {
			for i := range state.Changes {
				change := &state.Changes[i]
				if change.Repo == target.Repo && change.Number == number && hq.ChangeIsOpen(change.State) {
					return repo, change, nil
				}
			}
			// open-change can name the new change before the link carries it.
			return repo, nil, nil
		}
	}
	return nil, nil, draftPreviewUnavailable(nil)
}

func draftPreviewUnavailable(cause error) *platform.PlatformError {
	failure := platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		"Your Mate couldn't check this draft's Preview. Ask it to check its connection and try again.",
		"Check the link to HQ and the repository's Preview state before trying again.")
	if cause != nil {
		failure.Cause = cause
		failure.Diagnostic = cause.Error()
	}
	return failure
}

// readWorkBuildDraft confirms the selected draft through HQ when the link
// still shows another head.
func readWorkBuildDraft(ctx context.Context, hqc hq.Client, target changeTarget, number int) (*hq.Change, error) {
	current, err := hqc.OpenChangeOnBranch(ctx, target.Repo, target.Branch)
	if err != nil {
		return nil, fmt.Errorf("read the open draft in HQ: %w", err)
	}
	if current == nil || current.AppID != target.AppID || current.Number != number {
		return nil, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			"The selected draft is no longer open on this branch.", "Choose an open draft to build.")
	}
	return current, nil
}

// publishWorkBuildHead uses the Git push's publication receipt. The link's
// next state frame can arrive independently of that receipt.
func publishWorkBuildHead(ctx context.Context, d devGitDeps, hqc hq.Client, target changeTarget, number int, workcopy descriptionCopy) error {
	repoURL, err := hqc.RepoURL(target.AppID, target.Repo)
	if err != nil {
		return fmt.Errorf("name the draft's repository in HQ: %w", err)
	}
	relayed, err := hqRelayed(d.ssh, d.httpClient, d.rt)
	if err != nil {
		return fmt.Errorf("relay Git to HQ: %w", err)
	}
	if err := ops.PushHQDraftHead(ctx, relayed, workcopy.name, workcopy.root, repoURL, workcopy.branch, workcopy.head); err != nil {
		// Another push of this commit can win, or HQ's reply can be lost.
		latest, readErr := readWorkBuildDraft(ctx, hqc, target, number)
		if readErr == nil && latest.Head != nil && *latest.Head == workcopy.head {
			return nil
		}
		return causedError(err, platform.ErrPrerequisiteMissing, withSSHStderr("Could not publish the draft's commit to HQ", err),
			"Resolve the Git error on the draft's branch.")
	}
	return nil
}

// draftGit is the executor of a draft checkout's git reads: a relayed session
// (hqRelayed), whose git HQ answers with the Mate's project key, so the read
// can fetch a missing base from HQ, or plain ssh when no relay is available.
func draftGit(ssh ops.SSHDeployer, httpClient ops.HTTPDoer, rt runtime.Info) git.SSHExecutor {
	if relayed, err := hqRelayed(ssh, httpClient, rt); err == nil {
		return relayed
	}
	return ssh
}

func readWorkBuildTrigger(ctx context.Context, readGit git.SSHExecutor, hqc hq.Client, workcopy descriptionCopy, target changeTarget, repo *hq.MateRepo, change *hq.MateChange, metas []*workflow.ServiceMeta) (hq.PreviewBuildTrigger, error) {
	facts := workBuildFacts{repo: target.Repo, firstVersion: *repo.FirstVersion}
	if trigger := workBuildTrigger(facts); trigger != "" {
		return trigger, nil
	}
	var devSetups []string
	for _, meta := range metas {
		if reviewPairOutside(meta, target.AppID, target.Repo) {
			continue
		}
		if meta.PrimarySetupName == "" {
			devSetups = append(devSetups, "dev", meta.Hostname)
		} else {
			devSetups = append(devSetups, meta.PrimarySetupName)
		}
	}
	if len(devSetups) == 0 {
		devSetups = []string{"dev"}
	}
	repoURL, err := hqc.RepoURL(target.AppID, target.Repo)
	if err != nil {
		return "", fmt.Errorf("name the repository in HQ: %w", err)
	}
	var lastPassed *hq.LastPassedBuild
	var lastPassedHead *string
	if change != nil && change.LastPassed != nil {
		lastPassed = change.LastPassed
		lastPassedHead = &lastPassed.Head
	}
	parts, setupFiles, err := ops.ReadDraftParts(ctx, readGit, workcopy.name, workcopy.root, workcopy.head, *repo.MainHead, repoURL, lastPassedHead, devSetups)
	if err != nil {
		return "", platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			withSSHStderr("The draft's setup diff could not be read", err),
			fmt.Sprintf("Fetch the repository's history (zcp git %s fetch origin) and try again.", workcopy.name))
	}
	facts.setupFiles = setupFiles
	if setupFiles {
		return workBuildTrigger(facts), nil
	}
	stages := reviewStages(metas, target.AppID, target.Repo)
	// An unrecorded setup can cover a part and can match the last pass. Use
	// the Mate tier to resolve it as Accept does.
	if (lastPassed != nil || parts.HasPartWithoutStage(stages)) &&
		slices.ContainsFunc(stages, func(stage topology.StageRef) bool { return stage.SetupName == "" }) {
		tier, err := readStageTier(ctx, hqc, target.AppID, metas)
		if err != nil {
			return "", err
		}
		if err := reviewStageSetups(stages, tier, target.Repo); err != nil {
			return "", fmt.Errorf("read the draft's stage setups: %w", err)
		}
	}
	facts.stageSetChanged = workStageSetChanged(lastPassed, stages)
	facts.pairMissing = parts.HasPartWithoutStage(stages)
	return workBuildTrigger(facts), nil
}

func workStageSetChanged(lastPassed *hq.LastPassedBuild, stages []topology.StageRef) bool {
	if lastPassed == nil {
		return false
	}
	parts := lastPassed.Parts
	return len(parts) != len(stages) || slices.ContainsFunc(stages, func(stage topology.StageRef) bool {
		return !slices.ContainsFunc(parts, func(part hq.PreviewBuildPart) bool {
			return part.Part == stage.Hostname && part.Setup == stage.SetupName
		})
	})
}

func requirePreviewBuildForDescribe(ctx context.Context, readGit git.SSHExecutor, hqc hq.Client, stateDir string, workcopy descriptionCopy, target changeTarget, number int, state *hq.MateState, stateErr error) (bool, error) {
	if !hasPreviewBuilds(target.Repo) {
		return false, nil
	}
	if stateErr != nil {
		return false, draftPreviewUnavailable(stateErr)
	}
	repo, change, err := workBuildState(target, number, state)
	if err != nil {
		return false, fmt.Errorf("read the draft's Preview build facts: %w", err)
	}
	metas, err := workflow.ListServiceMetas(stateDir)
	if err != nil {
		return false, fmt.Errorf("read the stage records: %w", err)
	}
	trigger, err := readWorkBuildTrigger(ctx, readGit, hqc, workcopy, target, repo, change, metas)
	if err != nil {
		return false, fmt.Errorf("check whether the draft needs a Preview build: %w", err)
	}
	var build *hq.PreviewBuild
	if change != nil {
		build = change.PreviewBuild
	}
	if refusal := describeAdmits(trigger, build, workcopy.head, *repo.MainHead); refusal != "" {
		return false, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			"a Preview build is required: "+string(refusal),
			fmt.Sprintf("Run zerops_workflow action=%q service=%q branch=%q, then describe the draft after the build passes.", changeVerbBuild, workcopy.name, workcopy.branch))
	}
	if !workBuildPassed(build, workcopy.head, *repo.MainHead) {
		return false, nil
	}
	status, err := mate.ReadStatus(mate.StatusFilePath())
	return err == nil && previewRunsWorkBuild(target.Repo, build, status.Preview), nil
}

func previewRunsWorkBuild(repo string, build *hq.PreviewBuild, preview *[]mate.PreviewStage) bool {
	if build == nil || preview == nil || len(build.Parts) == 0 {
		return false
	}
	for _, part := range build.Parts {
		i := slices.IndexFunc(*preview, func(current mate.PreviewStage) bool {
			return current.Repo == repo && current.Part == part.Part
		})
		if i < 0 || (*preview)[i].AppVersionID == nil || *(*preview)[i].AppVersionID != part.AppVersionID || part.AppVersionID == "" {
			return false
		}
	}
	return true
}
