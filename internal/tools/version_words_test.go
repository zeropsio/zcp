package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/runtime"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// versionWordAnswers is what every reader of this package answers to each word
// an app version's status can be: Zerops' thirteen, and one it may add later.
// Every other fact a reader takes is the same for all words, so a difference
// between two answers is the word's alone.
var versionWordAnswers = []struct {
	reader string
	answer func(t *testing.T, word platform.VersionStatus) string
}{
	{"deploy that followed its build", func(t *testing.T, word platform.VersionStatus) string {
		t.Helper()
		var said string
		synctest.Test(t, func(t *testing.T) {
			result := &ops.DeployResult{Status: "BUILD_TRIGGERED", TargetService: versionWordService.Name, TargetServiceID: versionWordService.ID}
			KeptCallDeps{Client: versionWordClient(word, time.Now()), LogFetcher: versionWordLogs(time.Now()), ProjectID: "proj-1"}.followDeploy(t.Context(), result, "", nil)
			class := ""
			if c := result.FailureClassification; c != nil {
				class = string(c.Category)
			}
			said = fmt.Sprintf("status %s, build %s, phase %q, class %q, timed out %t, build log %q, runtime log %q, next: %s", result.Status, result.BuildStatus,
				result.FailedPhase, class, result.TimedOut, strings.Join(result.BuildLogs, " "), strings.Join(result.RuntimeLogs, " "), result.NextActions)
		})
		return said
	}},
	{"attempt a deploy records", func(_ *testing.T, word platform.VersionStatus) string {
		return string(failedPhaseClass(ops.FailedPhase(&platform.AppVersionEvent{Status: word})))
	}},
	{"git push that followed its integration build", func(t *testing.T, word platform.VersionStatus) string {
		t.Helper()
		var said string
		stateDir := t.TempDir()
		synctest.Test(t, func(t *testing.T) {
			result := &ops.GitPushResult{Status: "PUSHED"}
			d := KeptCallDeps{Client: versionWordClient(word, time.Now()), LogFetcher: versionWordLogs(time.Now()), ProjectID: "proj-1", StateDir: stateDir}
			steps := &gitPushSteps{Result: result, Input: DeploySSHInput{TargetService: "appdev"}, PushedAt: time.Now()}
			watchIntegrationBuildOn(t.Context(), d, steps, false, nil, nil, &workflow.ServiceMeta{}, versionWordService.Name, "run record-deploy.", result)
			class := ""
			if c := result.FailureClassification; c != nil {
				class = string(c.Category)
			}
			said = fmt.Sprintf("status %s, build %s, class %q, build log %q, next: %s", result.Status, result.BuildStatus, class, strings.Join(result.BuildLogs, " "), result.NextActions)
		})
		return said
	}},
	{"record-deploy", func(t *testing.T, word platform.VersionStatus) string {
		t.Helper()
		_, refused := recordDeployBuildStatusGate(context.Background(), versionWordClient(word, versionWordCreated), "proj-1", versionWordService.Name, time.Time{})
		if refused == nil {
			return "recorded"
		}
		var answer struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal([]byte(resultText(t, refused)), &answer); err != nil {
			t.Fatal(err)
		}
		return "refused: " + answer.Error
	}},
	{"version a change's preview sees", func(t *testing.T, word platform.VersionStatus) string {
		t.Helper()
		versions, err := versionWordClient(word, versionWordCreated).ListServiceAppVersions(context.Background(), versionWordService.ID)
		if err != nil {
			t.Fatal(err)
		}
		versions[0].Name = ops.AppVersionName("abc")
		seen := map[previewSeen]string{seenAbsent: "absent", seenInactive: "inactive", seenLive: "live", seenActive: "active", seenFailed: "failed"}
		active := reviewVersionOf("abc", versionWordService.ID, "v-1", versions, nil)
		other := reviewVersionOf("abc", versionWordService.ID, "v-0", versions, nil)
		return fmt.Sprintf("%s, named active by its service %s", seen[other.seen], seen[active.seen])
	}},
	{"phase and reason of a failed preview", func(_ *testing.T, word platform.VersionStatus) string {
		client := versionWordClient(word, versionWordCreated)
		started := versionWordCreated.Format(time.RFC3339)
		r := &previewRun{d: devGitDeps{client: client, logFetcher: versionWordLogs(versionWordCreated), rt: runtime.Info{ProjectID: "proj-1"}}, report: &previewReport{}}
		part := &previewPart{svc: &versionWordService, found: reviewVersion{build: &platform.BuildInfo{PipelineStart: &started}}}
		part.result = &hq.PreviewBuildPart{AppVersionID: "v-1"}
		return reviewFailurePhase(word) + ": " + r.failureReason(context.Background(), part, word)
	}},
	{"preview deploying while its process runs", func(t *testing.T, word platform.VersionStatus) string {
		t.Helper()
		noted := false
		client := platform.NewMock().WithProcess(&platform.Process{ID: "p-1", Status: platform.ProcessStatusRunning, AppVersion: &platform.ProcessAppVersion{ID: "v-1", Status: word}})
		if _, err := (&previewProcess{ProcessGetter: client, deploy: func() { noted = true }}).GetProcess(context.Background(), "p-1"); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(noted)
	}},
	{"main's preview shown as failed", func(t *testing.T, word platform.VersionStatus) string {
		t.Helper()
		read := mateRunsRead{metas: []*workflow.ServiceMeta{{
			Hostname: "appdev", Mode: topology.PlanModeStandard, HQ: &workflow.HQRepoRef{Repo: "app"},
			Stages: []topology.StageRef{{Hostname: versionWordService.Name, SetupName: "prod"}},
		}}}
		mateRuns{client: versionWordClient(word, versionWordCreated), projectID: "proj-1"}.readZerops(context.Background(), &read)
		if read.err != nil {
			t.Fatal(read.err)
		}
		return fmt.Sprint(read.failed[versionWordService.ID])
	}},
	{"log a stand-up shows for a failed version", func(_ *testing.T, word platform.VersionStatus) string {
		started := versionWordCreated.Format(time.RFC3339)
		d := standupDeps{batch: batchDeployer{client: versionWordClient(word, versionWordCreated), projectID: "proj-1", logFetcher: versionWordLogs(versionWordCreated)}}
		return strings.Join(d.failedVersionLogs(context.Background(), &versionWordService, &platform.AppVersionEvent{ID: "v-1", Status: word, Build: &platform.BuildInfo{PipelineStart: &started}}), " ")
	}},
}

var (
	versionWordService = platform.ServiceStack{ID: "svc-1", Name: "appstage", Status: platform.ReadServiceStatus("ACTIVE")}
	versionWordCreated = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
)

// versionWordClient holds one service whose only version, built from created
// on, has word as its status. Zerops pushes nothing.
func versionWordClient(word platform.VersionStatus, created time.Time) *platform.Mock {
	at := created.Format(time.RFC3339)
	return platform.NewMock().
		WithServices([]platform.ServiceStack{versionWordService}).
		WithServiceAppVersions(versionWordService.ID, []platform.AppVersionEvent{{
			ID: "v-1", ServiceStackID: versionWordService.ID, Source: "CLI", Sequence: 1, Status: word,
			Created: at, Build: &platform.BuildInfo{PipelineStart: &at},
		}}).
		WithLogAccess(&platform.LogAccess{URL: "https://logs.example"}).
		WithPushes(make(chan struct{}))
}

// versionWordLogs says one line in the version's build and one in its container.
func versionWordLogs(at time.Time) platform.LogFetcher {
	stamp := at.Add(time.Second).Format(time.RFC3339)
	return standupLogSource{
		"":                    platform.NewMockLogFetcher().WithEntries([]platform.LogEntry{{ID: "1", Facility: "local0", Severity: "Error", Timestamp: stamp, Tag: "zbuilder@v-1", Message: "error: the build's"}}),
		versionWordService.ID: platform.NewMockLogFetcher().WithEntries([]platform.LogEntry{{ID: "2", Facility: "local0", Severity: "Error", Timestamp: stamp, Message: "error: the container's"}}),
	}
}

// witness: internal/tools/review_build_run.go | if !status.Is(platform.BuildStatusDeployFailed) { → if status.Is(platform.BuildStatusDeployFailed) {
func TestVersionWords_VWTools_EveryReaderAnswersEachWordAsStored(t *testing.T) {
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
