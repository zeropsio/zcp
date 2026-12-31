package mate

import "github.com/zeropsio/zcp/internal/hq"

// Stage is where a container stands on its way to being a Mate
// (docs/spec-mate.md §2.1a). It is derived at each read from what its writers
// record and is never stored.
type Stage string

const (
	// StagePlain is a container that is no Mate: ZCP_MATE_ENABLED is off.
	StagePlain Stage = "plain"
	// StageInstalling is a Mate whose server has not accepted commands in
	// this start yet: the start job installs and launches it.
	StageInstalling Stage = "installing"
	// StageUnclaimed is an installed Mate waiting for its owner: no key.
	StageUnclaimed Stage = "unclaimed"
	// StageLinking is a Mate with a key whose link HQ has not opened.
	StageLinking Stage = "linking"
	// StageRefused is a Mate whose key HQ refused.
	StageRefused Stage = "refused"
	// StageMate is a Mate HQ linked.
	StageMate Stage = "mate"
)

// The link's standing as the state file names it (docs/mate-contract.md):
// the values StageOf reads.
const (
	linkLinked       = "linked"
	reasonStopped    = "stopped"
	reasonNoKey      = "no_key"
	reasonKeyRefused = "key_refused"
	reasonNoProject  = "key_without_project"
)

// StageOf is the one derivation of the stage: flag is ZCP_MATE_ENABLED, up
// whether the server accepted commands in this start (its boot file), link
// and reason the link's standing its state file names (docs/mate-contract.md).
func StageOf(flag, up bool, link, reason string) Stage {
	switch {
	case !flag:
		return StagePlain
	case !up || reason == reasonStopped:
		return StageInstalling
	case link == linkLinked:
		return StageMate
	case reason == reasonNoKey:
		return StageUnclaimed
	case reason == reasonKeyRefused || reason == reasonNoProject:
		return StageRefused
	default:
		return StageLinking
	}
}

// ReadStage reads the stage's inputs from their writers' files for a
// container whose ZCP_MATE_ENABLED reads flag, and answers the stage with
// the link's reason.
func ReadStage(flag bool) (stage Stage, reason string) {
	if !flag {
		return StagePlain, ""
	}
	boot, ok := readBootFile()
	link, reason := hq.ReadMateLink(hq.MateStatePath())
	return StageOf(flag, ok && boot.ReadyAt != "", link, reason), reason
}
