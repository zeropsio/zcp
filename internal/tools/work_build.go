package tools

import (
	"context"
	"fmt"
	"slices"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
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
	return nil, nil, platform.NewPlatformError(platform.ErrPrerequisiteMissing,
		"The Mate's state has no Preview build facts for this repository.",
		"Wait for the Mate's link to HQ to provide the repository state, then try again.")
}

func readWorkBuildTrigger(ctx context.Context, ssh ops.SSHDeployer, workcopy descriptionCopy, target changeTarget, repo *hq.MateRepo, change *hq.MateChange, metas []*workflow.ServiceMeta) (hq.PreviewBuildTrigger, error) {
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
	parts, setupFiles, err := ops.ReadDraftParts(ctx, ssh, workcopy.name, workcopy.root, workcopy.head, *repo.MainHead, devSetups)
	if err != nil {
		return "", platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			fmt.Sprintf("The draft's setup diff could not be read: %v", err),
			fmt.Sprintf("Fetch the repository's main (zcp git %s fetch origin) and try again.", workcopy.name))
	}
	stages := reviewStages(metas, target.AppID, target.Repo)
	return workBuildTrigger(workBuildFacts{
		repo: target.Repo, firstVersion: *repo.FirstVersion, setupFiles: setupFiles,
		stageSetChanged: workStageSetChanged(change, stages), pairMissing: parts.HasPartWithoutStage(stages),
	}), nil
}

func workStageSetChanged(change *hq.MateChange, stages []topology.StageRef) bool {
	if change == nil || change.LastPassed == nil {
		return false
	}
	parts := change.LastPassed.Parts
	return len(parts) != len(stages) || slices.ContainsFunc(stages, func(stage topology.StageRef) bool {
		return !slices.ContainsFunc(parts, func(part hq.PreviewBuildPart) bool {
			return part.Part == stage.Hostname
		})
	})
}

func requirePreviewBuildForDescribe(ctx context.Context, ssh ops.SSHDeployer, stateDir string, workcopy descriptionCopy, target changeTarget, number int, state *hq.MateState) error {
	if !hasPreviewBuilds(target.Repo) {
		return nil
	}
	repo, change, err := workBuildState(target, number, state)
	if err != nil {
		return fmt.Errorf("read the draft's Preview build facts: %w", err)
	}
	metas, err := workflow.ListServiceMetas(stateDir)
	if err != nil {
		return fmt.Errorf("read the stage records: %w", err)
	}
	trigger, err := readWorkBuildTrigger(ctx, ssh, workcopy, target, repo, change, metas)
	if err != nil {
		return fmt.Errorf("check whether the draft needs a Preview build: %w", err)
	}
	var build *hq.PreviewBuild
	if change != nil {
		build = change.PreviewBuild
	}
	if refusal := describeAdmits(trigger, build, workcopy.head, *repo.MainHead); refusal != "" {
		return platform.NewPlatformError(platform.ErrPrerequisiteMissing,
			"a Preview build is required: "+string(refusal),
			fmt.Sprintf("Run zerops_workflow action=%q service=%q branch=%q, then describe the draft after the build passes.", changeVerbBuild, workcopy.name, workcopy.branch))
	}
	return nil
}
