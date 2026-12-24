package platform

import (
	"encoding/json"
	"testing"

	"github.com/zeropsio/zerops-go/types/enum"
)

// zeropsVersionWords is the Zerops app-version status list as its client
// publishes it, each word as zcp spells it and with the one answer it gives.
var zeropsVersionWords = []struct {
	sdk    enum.AppVersionStatusEnum
	word   VersionWord
	says   string
	answer versionAnswer
}{
	{enum.AppVersionStatusEnumUploading, AppVersionStatusUploading, "UPLOADING", versionAnswer{inProgress: true}},
	{enum.AppVersionStatusEnumWaitingToBuild, BuildStatusWaitingToBuild, "WAITING_TO_BUILD", versionAnswer{inProgress: true}},
	{enum.AppVersionStatusEnumBuilding, BuildStatusBuilding, "BUILDING", versionAnswer{inProgress: true}},
	{enum.AppVersionStatusEnumPreparingRuntime, BuildStatusPreparingRuntime, "PREPARING_RUNTIME", versionAnswer{inProgress: true}},
	{enum.AppVersionStatusEnumWaitingToDeploy, BuildStatusWaitingToDeploy, "WAITING_TO_DEPLOY", versionAnswer{inProgress: true}},
	{enum.AppVersionStatusEnumDeploying, BuildStatusDeploying, "DEPLOYING", versionAnswer{inProgress: true}},
	{enum.AppVersionStatusEnumActive, AppVersionStatusActive, "ACTIVE", versionAnswer{runs: true, ended: true}},
	{enum.AppVersionStatusEnumBackup, BuildStatusBackup, "BACKUP", versionAnswer{}},
	{enum.AppVersionStatusEnumBuildValidationFailed, BuildStatusValidationFailed, "BUILD_VALIDATION_FAILED", versionAnswer{failed: VersionPhaseBuild, ended: true}},
	{enum.AppVersionStatusEnumBuildFailed, BuildStatusBuildFailed, "BUILD_FAILED", versionAnswer{failed: VersionPhaseBuild, ended: true}},
	{enum.AppVersionStatusEnumPreparingRuntimeFailed, BuildStatusPreparingRuntimeFail, "PREPARING_RUNTIME_FAILED", versionAnswer{failed: VersionPhasePrepare, ended: true}},
	{enum.AppVersionStatusEnumDeployFailed, BuildStatusDeployFailed, "DEPLOY_FAILED", versionAnswer{failed: VersionPhaseInit, ended: true}},
	{enum.AppVersionStatusEnumCancelled, AppVersionStatusCanceled, "CANCELED", versionAnswer{cancelled: true, ended: true}},
}

type versionAnswer struct {
	runs       bool
	failed     VersionPhase
	cancelled  bool
	inProgress bool
	ended      bool
}

func answerOf(s VersionStatus) versionAnswer {
	return versionAnswer{runs: s.Runs(), failed: s.FailedPhase(), cancelled: s.Cancelled(), inProgress: s.InProgress(), ended: s.Ended()}
}

// witness: internal/platform/version_status.go | "BUILD_VALIDATION_FAILED", → "VALIDATION_FAILED",
func TestReadVersionStatus_VSWords_EveryZeropsWordAndNoOther(t *testing.T) {
	t.Parallel()
	if len(zeropsVersionWords) != len(versionWords)-1 {
		t.Errorf("zcp knows %d words, Zerops' list has %d", len(versionWords)-1, len(zeropsVersionWords))
	}
	for _, tc := range zeropsVersionWords {
		got := ReadVersionStatus(tc.sdk.String())
		if !got.Known() || !got.Is(tc.word) || got.String() != tc.says || got != tc.word.Status() {
			t.Errorf("%s reads as %q (known %t), want %s", tc.sdk, got, got.Known(), tc.says)
		}
		for _, other := range zeropsVersionWords {
			if other.word != tc.word && got.Is(other.word) {
				t.Errorf("%s matches %s", tc.says, other.says)
			}
		}
	}
	unknown := ReadVersionStatus("SOME_NEW_WORD")
	if unknown.Known() || unknown.String() != "SOME_NEW_WORD" || unknown.Is(VersionWordUnknown) {
		t.Errorf("SOME_NEW_WORD reads as %q (known %t), want unknown carrying it and matching no word", unknown, unknown.Known())
	}
}

// witness: internal/platform/version_status.go | case BuildStatusBuildFailed, BuildStatusValidationFailed: → case BuildStatusBuildFailed:
func TestVersionStatus_VSAnswers_EachWordGivesOneAnswer(t *testing.T) {
	t.Parallel()
	for _, tc := range zeropsVersionWords {
		status := tc.word.Status()
		if got := answerOf(status); got != tc.answer {
			t.Errorf("%s answers %+v, want %+v", tc.says, got, tc.answer)
		}
		if status.Failed() != (tc.answer.failed != "") {
			t.Errorf("%s: failed %t, its phase %q", tc.says, status.Failed(), tc.answer.failed)
		}
	}
}

// witness: internal/platform/version_status.go | return s.Runs() || s.Failed() || s.Cancelled() } → return !s.InProgress() }
func TestVersionStatus_VSUnknown_AWordOutsideTheListHasNotEnded(t *testing.T) {
	t.Parallel()
	for _, word := range []string{"SOME_NEW_WORD", ""} {
		if got := answerOf(ReadVersionStatus(word)); got != (versionAnswer{}) {
			t.Errorf("%q answers %+v, want no answer", word, got)
		}
	}
}

// witness: internal/platform/version_status.go | *s = ReadVersionStatus(got) → *s = VersionStatus{got: got}
func TestVersionStatusJSON_VSWire_TheWordRoundTrips(t *testing.T) {
	t.Parallel()
	for _, word := range []string{"BUILD_FAILED", "CANCELED", "SOME_NEW_WORD", ""} {
		in := AppVersionEvent{ID: "v-1", Status: ReadVersionStatus(word)}
		raw, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		var wire struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(raw, &wire); err != nil || wire.Status != word {
			t.Errorf("%q crosses JSON as %q (%v)", word, wire.Status, err)
		}
		var back AppVersionEvent
		if err := json.Unmarshal(raw, &back); err != nil || back.Status != in.Status {
			t.Errorf("%q reads back as %q (%v)", word, back.Status, err)
		}
	}
}
