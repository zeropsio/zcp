package platform

import (
	"encoding/json"
	"fmt"
)

// VersionStatus is an app version's status as Zerops lists it: one of the
// words of its app-version status list, or unknown carrying the word it got.
// ReadVersionStatus is its one decoder. Whether a version runs, failed, was
// cancelled or is still under way is asked of it here, so no two readers can
// answer apart; a comparison against a word outside the list does not compile.
type VersionStatus struct {
	word VersionWord
	got  string
}

// VersionWord is one word of the Zerops app-version status list (zerops-go
// enum.AppVersionStatusEnum); VersionWordUnknown is any other.
type VersionWord uint8

// The app-version status list, in the order Zerops publishes it.
const (
	VersionWordUnknown VersionWord = iota
	AppVersionStatusUploading
	BuildStatusWaitingToDeploy
	BuildStatusDeploying
	BuildStatusDeployFailed
	// AppVersionStatusActive is the status of the running app version.
	AppVersionStatusActive
	// BuildStatusBackup is a version that ran until a newer one took over: the
	// only one ops.ReactivateAppVersion puts up again (docs/spec-workflows.md
	// §12.6 GF-8).
	BuildStatusBackup
	BuildStatusBuilding
	BuildStatusWaitingToBuild
	BuildStatusBuildFailed
	BuildStatusPreparingRuntime
	BuildStatusPreparingRuntimeFail
	// BuildStatusValidationFailed is a build Zerops refused for its
	// configuration, before it ran.
	BuildStatusValidationFailed
	AppVersionStatusCanceled
)

// versionWords is each word's spelling, indexed by VersionWord.
var versionWords = [...]string{
	VersionWordUnknown:              "",
	AppVersionStatusUploading:       "UPLOADING",
	BuildStatusWaitingToDeploy:      "WAITING_TO_DEPLOY",
	BuildStatusDeploying:            "DEPLOYING",
	BuildStatusDeployFailed:         "DEPLOY_FAILED",
	AppVersionStatusActive:          "ACTIVE",
	BuildStatusBackup:               "BACKUP",
	BuildStatusBuilding:             "BUILDING",
	BuildStatusWaitingToBuild:       "WAITING_TO_BUILD",
	BuildStatusBuildFailed:          "BUILD_FAILED",
	BuildStatusPreparingRuntime:     "PREPARING_RUNTIME",
	BuildStatusPreparingRuntimeFail: "PREPARING_RUNTIME_FAILED",
	BuildStatusValidationFailed:     "BUILD_VALIDATION_FAILED",
	AppVersionStatusCanceled:        "CANCELED",
}

// VersionPhase is the phase of a deploy a version failed in.
type VersionPhase string

// The phases a version can fail in, in the order it passes them.
const (
	VersionPhaseBuild   VersionPhase = "build"
	VersionPhasePrepare VersionPhase = "prepare"
	VersionPhaseInit    VersionPhase = "init"
)

// ReadVersionStatus decodes an app version's status word: the list's word, or
// unknown carrying got. Zerops spells a cancelled version CANCELLED and a
// cancelled process CANCELED; zcp says CANCELED for both.
func ReadVersionStatus(got string) VersionStatus {
	if got == statusCancelled {
		got = versionWords[AppVersionStatusCanceled]
	}
	for w := VersionWord(1); int(w) < len(versionWords); w++ {
		if versionWords[w] == got {
			return VersionStatus{word: w, got: got}
		}
	}
	return VersionStatus{word: VersionWordUnknown, got: got}
}

// Status is the word as a version's status.
func (w VersionWord) Status() VersionStatus { return VersionStatus{word: w, got: w.String()} }

// Is reports whether the status is one of words.
func (s VersionStatus) Is(words ...VersionWord) bool {
	for _, w := range words {
		if w != VersionWordUnknown && s.word == w {
			return true
		}
	}
	return false
}

// Runs reports the version its service runs.
func (s VersionStatus) Runs() bool { return s.word == AppVersionStatusActive }

// FailedPhase is the phase the version failed in, "" when it did not fail. A
// configuration Zerops refused fails in the build phase: nothing ran.
func (s VersionStatus) FailedPhase() VersionPhase {
	switch s.word { //nolint:exhaustive // every other word is no failure
	case BuildStatusBuildFailed, BuildStatusValidationFailed:
		return VersionPhaseBuild
	case BuildStatusPreparingRuntimeFail:
		return VersionPhasePrepare
	case BuildStatusDeployFailed:
		return VersionPhaseInit
	}
	return ""
}

// Failed reports a version that failed in one of its phases. A cancelled one
// did not fail.
func (s VersionStatus) Failed() bool { return s.FailedPhase() != "" }

// Cancelled reports a version whose build was cancelled.
func (s VersionStatus) Cancelled() bool { return s.word == AppVersionStatusCanceled }

// InProgress reports a version still on its way: uploading, waiting, building
// or deploying. A word outside the list is not known to be, so a caller that
// waits asks Ended instead.
func (s VersionStatus) InProgress() bool {
	return s.Is(AppVersionStatusUploading, BuildStatusWaitingToBuild, BuildStatusBuilding,
		BuildStatusPreparingRuntime, BuildStatusWaitingToDeploy, BuildStatusDeploying)
}

// Ended reports a deploy that is over: its version runs, failed or was
// cancelled. A word outside the list has not ended, so a wait goes on to its
// bound; neither has BACKUP, which says a newer version runs.
func (s VersionStatus) Ended() bool { return s.Runs() || s.Failed() || s.Cancelled() }

// PipelineFailed reports a version whose pipeline failed or was cancelled. Zerops
// can mark the pipeline as failed before the status says so.
func (e *AppVersionEvent) PipelineFailed() bool {
	return e.Build != nil && e.Build.PipelineFailed != nil || e.Status.Failed() || e.Status.Cancelled()
}

// FailedPhase is the phase in which the version's pipeline failed, "" when none
// did or it was cancelled. A status behind its pipeline still names the phase
// that ran.
func (e *AppVersionEvent) FailedPhase() VersionPhase {
	if phase := e.Status.FailedPhase(); phase != "" || !e.PipelineFailed() || e.Status.Cancelled() {
		return phase
	}
	switch {
	case e.Status.Is(BuildStatusDeploying):
		return VersionPhaseInit
	case e.Status.Is(BuildStatusPreparingRuntime):
		return VersionPhasePrepare
	default:
		return VersionPhaseBuild
	}
}

// FailedBeforeBuild reports a version that failed with no build container, as a
// Git import does if its zerops.yaml is not YAML.
func (e *AppVersionEvent) FailedBeforeBuild() bool {
	return e.Status.Is(BuildStatusValidationFailed) ||
		e.Status.Is(BuildStatusBuildFailed) && e.Build != nil && e.Build.PipelineFailed != nil && e.Build.PipelineStart == nil
}

// Known reports whether the status is a word of the list.
func (s VersionStatus) Known() bool { return s.word != VersionWordUnknown }

// String is the word Zerops sent, known or not, as zcp spells it.
func (s VersionStatus) String() string { return s.got }

// MarshalJSON writes the word as String gives it.
func (s VersionStatus) MarshalJSON() ([]byte, error) {
	out, err := json.Marshal(s.got)
	if err != nil {
		return nil, fmt.Errorf("app version status: %w", err)
	}
	return out, nil
}

// UnmarshalJSON decodes a word through ReadVersionStatus.
func (s *VersionStatus) UnmarshalJSON(data []byte) error {
	var got string
	if err := json.Unmarshal(data, &got); err != nil {
		return fmt.Errorf("app version status: %w", err)
	}
	*s = ReadVersionStatus(got)
	return nil
}

// String is the word's spelling; "" for VersionWordUnknown.
func (w VersionWord) String() string {
	if int(w) < len(versionWords) {
		return versionWords[w]
	}
	return ""
}
