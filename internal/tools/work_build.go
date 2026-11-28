package tools

import "github.com/zeropsio/zcp/internal/hq"

type workBuildFacts struct {
	setupRepository                bool
	firstVersion                   bool
	setupFiles                     bool
	bootstrappedOrImportedSinceCut bool
	stageSetChanged                bool
	pairMissing                    bool
}

func workBuildTrigger(facts workBuildFacts) hq.PreviewBuildTrigger {
	switch {
	case facts.setupRepository:
		return ""
	case facts.firstVersion:
		return hq.PreviewTriggerFirstVersion
	case facts.setupFiles:
		return hq.PreviewTriggerSetupFiles
	case facts.bootstrappedOrImportedSinceCut || facts.stageSetChanged:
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
	if build != nil && build.Origin == hq.PreviewBuildWork && build.State == hq.PreviewBuildPassed &&
		head != "" && main != "" && build.Head == head && build.Main == main {
		return ""
	}
	return trigger
}
