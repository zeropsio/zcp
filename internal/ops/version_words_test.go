package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/zeropsio/zcp/internal/mate"
	"github.com/zeropsio/zcp/internal/platform"
)

// versionWordAnswers is what every reader of this package answers to each word
// an app version's status can be: Zerops' thirteen, and one it may add later.
// Every other fact a reader takes is the same for all words, so a difference
// between two answers is the word's alone.
var versionWordAnswers = []struct {
	reader string
	answer func(t *testing.T, word platform.VersionStatus) string
}{
	{"build failed", func(_ *testing.T, word platform.VersionStatus) string {
		return fmt.Sprint(BuildFailed(&platform.AppVersionEvent{Status: word}))
	}},
	{"build wait ends", func(_ *testing.T, word platform.VersionStatus) string {
		return fmt.Sprint(isBuildTerminal(&platform.AppVersionEvent{Status: word}))
	}},
	{"build in progress", func(_ *testing.T, word platform.VersionStatus) string {
		return fmt.Sprint(word.InProgress())
	}},
	{"failed phase", func(_ *testing.T, word platform.VersionStatus) string {
		return string(word.FailedPhase())
	}},
	{"build past its upload", func(_ *testing.T, word platform.VersionStatus) string {
		return fmt.Sprint(buildAppeared(&platform.AppVersionEvent{Status: word}))
	}},
	{"version a deploy named, read later", func(_ *testing.T, word platform.VersionStatus) string {
		return namedBuild([]platform.AppVersionEvent{{ID: "v-1", Status: word}}, "v-1").Status.String()
	}},
	{"running build shown as", func(_ *testing.T, word platform.VersionStatus) string {
		op := liveOpFromProcess(platform.Process{
			ID: "p-1", ActionName: actionStackBuild, Status: platform.ProcessStatusRunning,
			AppVersion: &platform.ProcessAppVersion{ID: "v-1", Status: word},
		})
		return op.Action + " " + op.Status
	}},
	{"build can be cancelled", func(_ *testing.T, word platform.VersionStatus) string {
		return fmt.Sprint(isBuildPhaseCancelable(word))
	}},
	{"events hint", func(t *testing.T, word platform.VersionStatus) string {
		t.Helper()
		event := versionWordEvents(t, word).Events[0]
		hint, _, _ := strings.Cut(event.Hint, ":")
		return hint
	}},
	{"events failure class", func(t *testing.T, word platform.VersionStatus) string {
		t.Helper()
		return versionWordEvents(t, word).Events[0].FailureClass
	}},
	{"events offers it as a version to go back to", func(t *testing.T, word platform.VersionStatus) string {
		t.Helper()
		candidate := versionWordEvents(t, word).AppVersions[0]
		return fmt.Sprintf("active %t, backup %t", candidate.Active, candidate.Backup)
	}},
	{"put this version up", func(_ *testing.T, word platform.VersionStatus) string {
		client := versionWordClient(word)
		_, err := ReactivateAppVersion(context.Background(), client, versionWordService, "v-1")
		return startedOr(err)
	}},
	{"put the newest version up again", func(_ *testing.T, word platform.VersionStatus) string {
		client := versionWordClient(word).WithAppVersionZeropsYaml("v-1", "zerops:\n  - setup: prod\n")
		_, err := RedeployLastAppVersion(context.Background(), client, "proj-1", versionWordService.Name, "prod")
		return startedOr(err)
	}},
	{"a service that never ran", func(t *testing.T, word platform.VersionStatus) string {
		t.Helper()
		state, err := ComputeRecoveryState(context.Background(), versionWordClient(word), nil, "proj-1", versionWordService.Name, platform.ReadServiceStatus("READY_TO_DEPLOY"))
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%s, built %t", state.Shape, state.ArtifactBuilt)
	}},
	{"last failed deploy", func(t *testing.T, word platform.VersionStatus) string {
		t.Helper()
		failed, err := LatestFailedAppVersionContext(context.Background(), versionWordClient(word), nil, "proj-1", versionWordService.Name)
		if err != nil {
			t.Fatal(err)
		}
		if failed == nil {
			return ""
		}
		return string(failed.FailureClass)
	}},
	{"build log with no line", func(t *testing.T, word platform.VersionStatus) string {
		t.Helper()
		log, err := fetchServiceBuildLog(context.Background(), versionWordClient(word), platform.NewMockLogFetcher(), "proj-1", &versionWordService, "", 10, "")
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("running %t, %s", log.Build.Running, log.EmptyReason)
	}},
	{"setup row of a stage", func(_ *testing.T, word platform.VersionStatus) string {
		return rowAnswer(StandupRowOf(StandupRowInput{Hostname: "appstage", Kind: mate.RowStage, AppVersionID: "v-1", AppVersionStatus: word}))
	}},
	{"setup row of a pool", func(_ *testing.T, word platform.VersionStatus) string {
		return rowAnswer(StandupRowOf(StandupRowInput{Hostname: "app", Kind: mate.RowPool, AppVersionID: "v-1", AppVersionStatus: word, BearerResolves: true}))
	}},
	{"setup row of a stage Zerops stopped answering for", func(_ *testing.T, word platform.VersionStatus) string {
		return rowAnswer(StandupRowOf(StandupRowInput{
			Hostname: "appstage", Kind: mate.RowStage, AppVersionID: "v-1", AppVersionStatus: word,
			Class: platform.ClassUnreachable, Cause: "Zerops did not answer.",
		}))
	}},
	{"setup row of a failed stage beside a pool with this version", func(_ *testing.T, word platform.VersionStatus) string {
		rows := StandupRowsOf([]StandupRowInput{
			{Hostname: "app", Kind: mate.RowPool, AppVersionID: "v-2", AppVersionStatus: word, BearerResolves: true},
			{Hostname: "appstage", Kind: mate.RowStage, Pool: "app", AppVersionID: "v-1", AppVersionStatus: platform.BuildStatusBuildFailed.Status()},
		})
		return rows[1].Next
	}},
}

var versionWordService = platform.ServiceStack{ID: "svc-1", Name: "appstage", Status: platform.ReadServiceStatus("ACTIVE")}

// versionWordClient holds one service whose only version has word as its status.
func versionWordClient(word platform.VersionStatus) *platform.Mock {
	return platform.NewMock().
		WithServices([]platform.ServiceStack{versionWordService}).
		WithServiceAppVersions(versionWordService.ID, []platform.AppVersionEvent{{
			ID: "v-1", ServiceStackID: versionWordService.ID, Source: "CLI", Sequence: 1, Status: word,
			Created: "2026-01-01T00:00:00Z", Build: &platform.BuildInfo{},
		}}).
		WithLogAccess(&platform.LogAccess{}).
		WithRedeployAppVersionProcess(&platform.Process{ID: "p-1", ActionName: "stack.deploy", Status: platform.ProcessStatusPending})
}

func versionWordEvents(t *testing.T, word platform.VersionStatus) *EventsResult {
	t.Helper()
	events, err := Events(context.Background(), versionWordClient(word), platform.NewMockLogFetcher(), "proj-1", versionWordService.Name, 10)
	if err != nil {
		t.Fatal(err)
	}
	return events
}

func startedOr(err error) string {
	if err != nil {
		return "refused: " + err.Error()
	}
	return "started"
}

func rowAnswer(row mate.StandupRow) string {
	return strings.TrimRight(strings.Join([]string{string(row.State), row.Cause, row.Next}, " | "), " |")
}

// witness: internal/ops/standup_verdict.go | case version.Is(platform.BuildStatusBuildFailed): → case version.Is(platform.BuildStatusDeployFailed):
func TestVersionWords_VWOps_EveryReaderAnswersEachWordAsStored(t *testing.T) {
	t.Parallel()
	const file = "testdata/version_words.json"
	words := []string{
		"UPLOADING", "WAITING_TO_BUILD", "BUILDING", "PREPARING_RUNTIME", "WAITING_TO_DEPLOY", "DEPLOYING", "ACTIVE", "BACKUP",
		"BUILD_VALIDATION_FAILED", "BUILD_FAILED", "PREPARING_RUNTIME_FAILED", "DEPLOY_FAILED", "CANCELED", "SOME_NEW_WORD",
	}
	got := map[string]map[string]string{}
	for _, reader := range versionWordAnswers {
		got[reader.reader] = map[string]string{}
		for _, word := range words {
			got[reader.reader][word] = reader.answer(t, platform.ReadVersionStatus(word))
		}
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var stored map[string]map[string]string
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	for reader, answers := range got {
		for word, answer := range answers {
			if was, ok := stored[reader][word]; !ok || was != answer {
				t.Errorf("%s, %s: %q, stored %q", reader, word, answer, was)
			}
		}
	}
	if len(stored) != len(got) {
		t.Errorf("%s holds %d readers, the table %d", file, len(stored), len(got))
	}
	if t.Failed() {
		now, err := json.MarshalIndent(got, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s as the readers answer now:\n%s", file, now)
	}
}
