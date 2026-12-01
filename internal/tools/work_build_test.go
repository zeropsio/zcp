package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/zeropsio/zcp/internal/hq"
	"github.com/zeropsio/zcp/internal/hq/hqtest"
	"github.com/zeropsio/zcp/internal/ops"
	"github.com/zeropsio/zcp/internal/platform"
	"github.com/zeropsio/zcp/internal/topology"
	"github.com/zeropsio/zcp/internal/workflow"
)

// witness: internal/ops/parts_signal.go | return !covered[part] }) → return covered[part] })
// witness: internal/ops/parts_signal.go | -- zerops.yaml) → -- zerops.yaml .zcp/dev-servers.json)
// witness: internal/ops/parts_signal.go | base, fetchRef, separator = *lastPassedHead, *lastPassedHead, ".." → base, fetchRef, separator = main, baseBranch, "..."
// witness: internal/tools/work_build.go | return part.Part == stage.Hostname && part.Setup == stage.SetupName → return part.Part == stage.Hostname
func TestWorkBuildTrigger_HCWorkTrigger_PicksFirstRequiredBuild(t *testing.T) {
	t.Parallel()
	multiPart := ops.PartsSignal{YAMLParts: []string{"api", "web"}}
	for _, tt := range []struct {
		name   string
		facts  workBuildFacts
		parts  ops.PartsSignal
		stages []topology.StageRef
		want   hq.PreviewBuildTrigger
	}{
		{name: "first version", facts: workBuildFacts{firstVersion: true}, want: "first_version"},
		{name: "setup files", facts: workBuildFacts{setupFiles: true}, want: "setup_files"},
		{name: "stage set changed", facts: workBuildFacts{stageSetChanged: true}, want: "parts_changed"},
		{name: "part has no stage", parts: ops.PartsSignal{YAMLParts: []string{"api"}}, want: "pair_missing"},
		{name: "ordinary diff", parts: multiPart, stages: []topology.StageRef{{Hostname: "apistage", SetupName: "api"}, {Hostname: "webstage", SetupName: "web"}}},
		{name: "a second stage of a covered part", parts: multiPart, stages: []topology.StageRef{{Hostname: "apistage", SetupName: "api"}, {Hostname: "apistage2", SetupName: "api"}}, want: "pair_missing"},
		{name: "first version before other triggers", facts: workBuildFacts{firstVersion: true, setupFiles: true, stageSetChanged: true, pairMissing: true}, want: "first_version"},
		{name: "setup files before changed parts", facts: workBuildFacts{setupFiles: true, stageSetChanged: true, pairMissing: true}, want: "setup_files"},
		{name: "changed parts before missing stage", facts: workBuildFacts{stageSetChanged: true, pairMissing: true}, want: "parts_changed"},
		{name: "setup repository", facts: workBuildFacts{repo: "group", firstVersion: true, setupFiles: true, stageSetChanged: true, pairMissing: true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			facts := tt.facts
			facts.pairMissing = facts.pairMissing || tt.parts.HasPartWithoutStage(tt.stages)
			if got := workBuildTrigger(facts); got != tt.want {
				t.Errorf("trigger = %q, want %q", got, tt.want)
			}
		})
	}
	const passedHead = "cccccccccccccccccccccccccccccccccccccccc"
	passed := &hq.LastPassedBuild{Head: passedHead, Main: "dddddddddddddddddddddddddddddddddddddddd",
		Parts: []hq.PreviewBuildPart{{PreviewStage: hq.PreviewStage{Part: "apistage", Setup: "api"}}}}
	for _, tc := range []struct {
		name                             string
		lastPassed                       *hq.LastPassedBuild
		changedFromMain, changedFromPass bool
		want                             hq.PreviewBuildTrigger
	}{
		{
			name: "setup changed since the pass", lastPassed: passed,
			changedFromPass: true, want: hq.PreviewTriggerSetupFiles,
		},
		{
			name: "already built setup differs from main", lastPassed: passed,
			changedFromMain: true,
		},
		{
			name: "setup differs from main before any pass", changedFromMain: true, want: hq.PreviewTriggerSetupFiles,
		},
		{
			name: "stage now uses another setup", lastPassed: &hq.LastPassedBuild{Head: passedHead,
				Parts: []hq.PreviewBuildPart{{PreviewStage: hq.PreviewStage{Part: "apistage", Setup: "old-api"}}}},
			want: hq.PreviewTriggerPartsChanged,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			hqc, err := hq.Open(nil, hq.Identity{Origin: "https://hq.example", ProjectID: "project", OrgID: "org", Key: "test"})
			if err != nil {
				t.Fatal(err)
			}
			main, head, firstVersion := hqtest.PreviewMain, hqtest.PreviewHead, false
			ssh := &leaseStubSSH{fn: func(command string) ([]byte, error) {
				var changed bool
				switch {
				case strings.Contains(command, main+"..."+head):
					changed = tc.changedFromMain
				case strings.Contains(command, passedHead+".."+head):
					changed = tc.changedFromPass
				default:
					return nil, errors.New("unexpected setup diff base")
				}
				if changed {
					return []byte("changed\nzerops: [{setup: api}]"), nil
				}
				return []byte("unchanged\nzerops: [{setup: api}]"), nil
			}}
			workcopy := descriptionCopy{name: "apidev", root: "/var/www", head: head}
			target := changeTarget{AppID: "app", Repo: "code"}
			repo := &hq.MateRepo{FirstVersion: &firstVersion, MainHead: &main}
			change := &hq.MateChange{LastPassed: tc.lastPassed}
			metas := []*workflow.ServiceMeta{{HQ: &workflow.HQRepoRef{AppID: "app", Repo: "code"},
				Stages: []topology.StageRef{{Hostname: "apistage", SetupName: "api"}}}}
			got, err := readWorkBuildTrigger(t.Context(), ssh, hqc, workcopy, target, repo, change, metas)
			if err != nil || got != tc.want {
				t.Fatalf("trigger = %q, err = %v, want %q", got, err, tc.want)
			}
		})
	}
	t.Run("dev-server declaration alone", func(t *testing.T) {
		t.Parallel()
		ssh := &leaseStubSSH{fn: func(command string) ([]byte, error) {
			standing := "unchanged"
			if strings.Contains(command, ".zcp/dev-servers.json") {
				standing = "changed"
			}
			return []byte(standing + "\nzerops:\n  - setup: dev\n"), nil
		}}
		_, setupChanged, err := ops.ReadDraftParts(t.Context(), ssh, "appdev", "/var/www", hqtest.PreviewHead, hqtest.PreviewMain, "https://hq.example/git/app/code", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if setupChanged {
			t.Error("a dev-server declaration-only diff counted as a stage setup change")
		}
	})
}

// witness: internal/tools/work_build.go | if trigger := workBuildTrigger(facts); trigger != "" { → if trigger := workBuildTrigger(facts); facts.setupFiles && trigger != "" {
func TestWorkBuildTrigger_HCFirstHistory_UsesTheFirstVersionVerdictBeforeGit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		firstVersion bool
		want         hq.PreviewBuildTrigger
		wantErr      bool
	}{
		{name: "first history", firstVersion: true, want: hq.PreviewTriggerFirstVersion},
		{name: "later history with unreadable diff", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			hqc, err := hq.Open(nil, hq.Identity{Origin: "https://hq.example", ProjectID: "project", OrgID: "org", Key: "test"})
			if err != nil {
				t.Fatal(err)
			}
			ssh := &leaseStubSSH{fn: func(string) ([]byte, error) { return nil, errors.New("no merge base") }}
			main := hqtest.PreviewMain
			repo := &hq.MateRepo{FirstVersion: &tc.firstVersion, MainHead: &main}
			workcopy := descriptionCopy{name: "appdev", root: "/var/www", head: hqtest.PreviewHead}
			target := changeTarget{AppID: "app", Repo: "code"}
			got, err := readWorkBuildTrigger(t.Context(), ssh, hqc, workcopy, target, repo, nil, nil)
			if got != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("trigger = %q, err = %v, want %q, error %t", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

// witness: internal/tools/work_build.go | build.Head == head && build.Main == main → build.Head == head && build.Main != ""
func TestDescribeAdmits_HCWorkAdmit_RequiresAPassForHeadAndMain(t *testing.T) {
	t.Parallel()
	const head, main = "draft-head", "current-main"
	for _, tt := range []struct {
		name    string
		trigger hq.PreviewBuildTrigger
		build   *hq.PreviewBuild
		want    hq.PreviewBuildTrigger
	}{
		{"ordinary draft", "", nil, ""},
		{"requested build", "asked", nil, ""},
		{"no work build", "first_version", nil, "first_version"},
		{"passed", "setup_files", &hq.PreviewBuild{Origin: "work", State: "passed", Head: head, Main: main}, ""},
		{"other head", "setup_files", &hq.PreviewBuild{Origin: "work", State: "passed", Head: "earlier-head", Main: main}, "setup_files"},
		{"older main", "parts_changed", &hq.PreviewBuild{Origin: "work", State: "passed", Head: head, Main: "earlier-main"}, "parts_changed"},
		{"accept passed", "first_version", &hq.PreviewBuild{Origin: "accept", State: "passed", Head: head, Main: main}, "first_version"},
		{"queued", "first_version", &hq.PreviewBuild{Origin: "work", State: "queued", Head: head}, "first_version"},
		{"failed", "pair_missing", &hq.PreviewBuild{Origin: "work", State: "failed", Head: head, Main: main}, "pair_missing"},
		{"stopped", "setup_files", &hq.PreviewBuild{Origin: "work", State: "stopped", Head: head, Main: main}, "setup_files"},
		{"void", "setup_files", &hq.PreviewBuild{Origin: "work", State: "void", Head: head, Main: main}, "setup_files"},
		{"unavailable", "setup_files", &hq.PreviewBuild{Origin: "work", State: "unavailable", Head: head, Main: main}, "setup_files"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := describeAdmits(tt.trigger, tt.build, head, main); got != tt.want {
				t.Errorf("refusal = %q, want %q", got, tt.want)
			}
		})
	}
}

// witness: internal/hq/self.go | json:"parts" → json:"-"
func TestWorkBuildState_HCWorkState_KeepsHQsVerdictAndWorkBuild(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("testdata/mate-last-passed-build.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, firstVersion string
		want               bool
	}{
		{"first", "true", true},
		{"merged", "false", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			const head, main = hqtest.PreviewHead, hqtest.PreviewMain
			path := filepath.Join(t.TempDir(), "state.json")
			body := `{"link":"linked","mate":{"rev":1,"projectId":"project","chief":null,"appId":"app",` +
				`"repos":[{"name":"code","mainHead":"` + main + `","firstVersion":` + tt.firstVersion + `}],` +
				`"previewBuilds":[],"changes":[{"repo":"code","number":7,"state":"open","head":"` + head + `","acceptedHead":null,` +
				`"previewBuild":{"id":"build-1","repo":"code","number":7,"head":"` + head + `","main":"` + main + `",` +
				`"origin":"work","trigger":"first_version","state":"passed",` +
				`"parts":[{"part":"apistage","setup":"api","stage":"apistage","outcome":"ok"}]},` +
				`"lastPassed":` + string(fixture.Value) + `}]}}`
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			doc, err := hq.NewFileMateStateSource(path, "project").Read()
			if err != nil {
				t.Fatal(err)
			}
			state, err := doc.Heard()
			if err != nil {
				t.Fatal(err)
			}
			if len(state.Repos) != 1 || len(state.Changes) != 1 {
				t.Fatalf("decoded %d repositories and %d changes, want one of each", len(state.Repos), len(state.Changes))
			}
			if first := state.Repos[0].FirstVersion; first == nil || *first != tt.want {
				t.Errorf("firstVersion = %v, want %t", first, tt.want)
			}
			build := state.Changes[0].PreviewBuild
			if build == nil || build.ID != "build-1" || build.Trigger != "first_version" ||
				describeAdmits("first_version", build, head, main) != "" || len(build.Parts) != 1 || build.Parts[0].Outcome != "ok" {
				t.Errorf("terminal work build = %+v", build)
			}
			change := &state.Changes[0]
			last := change.LastPassed
			if last == nil || last.BuildID != "earlier-build" || last.Head != "cccccccccccccccccccccccccccccccccccccccc" || last.Main != main {
				t.Fatalf("last passed build = %+v", last)
			}
			wantParts := []hq.PreviewBuildPart{
				{PreviewStage: hq.PreviewStage{Part: "workerstage", Setup: "worker", Stage: "workerstage"}, Outcome: "ok", AppVersionID: "worker-version"},
				{PreviewStage: hq.PreviewStage{Part: "apistage", Setup: "api", Stage: "apistage"}, Outcome: "ok", AppVersionID: "api-version"},
			}
			if !reflect.DeepEqual(last.Parts, wantParts) {
				t.Fatalf("last passed parts = %+v, want %+v", last.Parts, wantParts)
			}
			last.Parts[0].Stage = "worker.preview.example.test"
			api := topology.StageRef{Hostname: "apistage", SetupName: "api"}
			worker := topology.StageRef{Hostname: "workerstage", SetupName: "worker"}
			for _, tc := range []struct {
				name    string
				pass    *hq.LastPassedBuild
				stages  []topology.StageRef
				changed bool
			}{
				{"reordered with a public address", last, []topology.StageRef{api, worker}, false},
				{"removed a stage", last, []topology.StageRef{api}, true},
				{"replaced a stage", last, []topology.StageRef{api, {Hostname: "otherstage"}}, true},
				{"no last pass", nil, []topology.StageRef{api}, false},
			} {
				if got := workStageSetChanged(tc.pass, tc.stages); got != tc.changed {
					t.Errorf("%s: stage set changed = %t, want %t", tc.name, got, tc.changed)
				}
			}
		})
	}
}

type workBuildCase struct {
	name, repo, head, build, setupDiff string
	configs, lastPassed                string
	first, asked, dirty, stage         bool
	askStatus, takeStatus              int
	askBody, takeBody                  string
	hqDown, retry                      bool
	trigger, refusal, message          string
	outcome                            hq.PreviewBuildState
}

// witness: internal/tools/hq_change.go | if workcopy.dirty { → if workcopy.dirty && input.Asked {
func TestBuildChange_HCWorkBuild_TakesTheAskedBuildOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []workBuildCase{
		{name: "first version with a failed stage", first: true, stage: true, trigger: "first_version", outcome: "failed"},
		{name: "setup diff", setupDiff: "changed", trigger: "setup_files", outcome: "passed"},
		{name: "stage removed since last pass", lastPassed: `{"buildId":"past-build","head":"` + hqtest.PreviewMain + `","main":"` + hqtest.PreviewMain + `","parts":[{"part":"apistage","setup":"api","stage":"apistage","outcome":"ok"}]}`, trigger: "parts_changed", outcome: "passed"},
		{name: "missing stage half", configs: "zerops: [{setup: api}]", trigger: "pair_missing", outcome: "passed"},
		{name: "ordinary draft", message: "does not require a Preview build"},
		{name: "person asked", first: true, asked: true, trigger: "asked", outcome: "passed"},
		{name: "unsaved work", first: true, dirty: true, message: "unsaved work"},
		{name: "setup repository", repo: "group", asked: true, message: "setup repository"},
		{name: "current pass", first: true, build: hqtest.WorkBuildPassed, outcome: "passed"},
		{name: "HQ rejects invalid ask", first: true, trigger: "first_version", askStatus: 400, askBody: hqtest.WorkBuildInvalid, refusal: "invalid"},
		{name: "HQ has no draft", first: true, trigger: "first_version", askStatus: 404, askBody: hqtest.WorkBuildNoChange, refusal: "change_not_found"},
		{name: "HQ has a newer head", first: true, trigger: "first_version", askStatus: 409, askBody: hqtest.WorkBuildRevisionMoved, refusal: "revision_moved"},
		{name: "HQ already has a build", first: true, trigger: "first_version", askStatus: 409, askBody: hqtest.WorkBuildOpen, refusal: "build_open"},
		{name: "HQ closed the draft", first: true, trigger: "first_version", askStatus: 409, askBody: hqtest.WorkBuildChangeNotOpen, refusal: "change_not_open"},
		{name: "HQ refuses setup", first: true, trigger: "first_version", askStatus: 409, askBody: hqtest.WorkBuildRecipeChange, refusal: "recipe_change"},
		{name: "HQ removed the Mate", first: true, trigger: "first_version", askStatus: 409, askBody: hqtest.WorkBuildMateGone, refusal: "mate_gone"},
		{name: "HQ unanswered", first: true, trigger: "first_version", hqDown: true, message: "HQ did not answer"},
		{name: "HQ requests same ask again", first: true, trigger: "first_version", retry: true, outcome: "passed"},
		{name: "HQ ended the take before it began", first: true, trigger: "first_version", takeStatus: 409, takeBody: hqtest.PreviewEnded, refusal: "build_ended"},
		{name: "HQ already took the build", first: true, trigger: "first_version", takeStatus: 409, takeBody: hqtest.PreviewAlreadyTaken, refusal: "build_taken"},
		{name: "HQ main moved before take", first: true, trigger: "first_version", takeStatus: 409, takeBody: hqtest.PreviewMainMoved, refusal: "main_moved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) { tc.run(t) })
		})
	}
}

// witness: internal/tools/hq_change.go | if !published { → if head == nil {
func TestBuildChange_HCWorkPublish_PublishesTheCheckoutBeforeQueue(t *testing.T) {
	t.Parallel()
	const newHead = "cccccccccccccccccccccccccccccccccccccccc"
	for _, tc := range []struct {
		name       string
		startHead  string
		number     int
		pushStatus int
		pushMoves  bool
		wantState  hq.PreviewBuildState
	}{
		{"local commit", hqtest.PreviewHead, 7, 0, true, hq.PreviewBuildPassed},
		{"link still shows the old head", newHead, 7, 0, false, hq.PreviewBuildPassed},
		{"HQ has a stop for the published head", newHead, 7, 0, false, hq.PreviewBuildStopped},
		{"push reply lost after publication", hqtest.PreviewHead, 7, 1, true, hq.PreviewBuildPassed},
		{"HQ refused the push", hqtest.PreviewHead, 7, 1, false, ""},
		{"the selected draft closed", hqtest.PreviewHead, 0, 0, true, ""},
		{"another draft opened on that branch", hqtest.PreviewHead, 8, 0, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			scenario := workBuildCase{head: newHead, first: true, trigger: "first_version"}
			d := previewTestDeps(t)
			scenario.prepare(t, &d)
			remoteHead := tc.startHead
			if remoteHead != newHead {
				d.ssh = workBuildPublishSSH{d.ssh.(*leaseStubSSH), func(host, command string) int {
					if host != "apidev" || !strings.Contains(command, "https://hq.example/git/org/app/code.git") ||
						!strings.Contains(command, newHead+":refs/heads/feature") || strings.Contains(command, "--force") {
						t.Errorf("the push must publish only the captured commit to its draft branch in HQ")
					}
					if tc.pushMoves {
						remoteHead = newHead
					}
					return tc.pushStatus
				}}
			}
			hqFake := &workBuildHQFake{t: t, scenario: scenario}
			d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
				switch req.Method + " " + req.URL.Path {
				case "GET /api/mate/changes":
					query := req.URL.Query()
					if query.Get("repo") != "code" || query.Get("branch") != "feature" {
						t.Errorf("looked up the wrong draft: %v", query)
					}
					if tc.number == 0 {
						return previewTestAnswer(`{"change":null}`), nil
					}
					build := ""
					if tc.wantState == hq.PreviewBuildStopped {
						build = `,"previewBuild":` + strings.NewReplacer(hqtest.PreviewHead, newHead, `"state":"passed"`, `"state":"stopped"`).Replace(hqtest.WorkBuildPassed)
					}
					return previewTestAnswer(fmt.Sprintf(`{"change":{"appId":"app","repo":"code","branch":"feature","number":%d,"head":%q,"state":"open"%s}}`, tc.number, remoteHead, build)), nil
				case "POST /api/mate/changes/code/7/preview-build":
					if tc.number != 7 || remoteHead != newHead {
						t.Errorf("HQ was asked to build %s while draft #%d holds %s", newHead, tc.number, remoteHead)
						return previewTestRefusal(http.StatusConflict, hqtest.WorkBuildRevisionMoved), nil
					}
				}
				return hqFake.Do(req)
			})
			got, err := buildChange(t.Context(), d, WorkflowInput{Action: "build", Service: "apidev", Branch: "feature"})
			if tc.wantState == "" {
				if err == nil || remoteHead != tc.startHead || got.BuildID != "" {
					t.Errorf("unpublished draft returned %+v, %v with remote head %s", got, err, remoteHead)
				}
				return
			}
			if err != nil || got.Head != newHead || got.State != tc.wantState || remoteHead != newHead {
				t.Errorf("build = %+v, %v with remote head %s, want %s at %s", got, err, remoteHead, tc.wantState, newHead)
			}
		})
	}
}

type workBuildPublishSSH struct {
	*leaseStubSSH
	push func(host, command string) int
}

func (s workBuildPublishSSH) ExecSSHStdio(_ context.Context, host, command string, _ io.Reader, _, _ io.Writer) (int, error) {
	return s.push(host, command), nil
}

// witness: internal/tools/hq_change.go | !input.Asked && workBuildStopped(build, workcopy.head) → workBuildStopped(build, workcopy.head)
func TestBuildChange_HCWorkStop_RebuildNeedsARequestOrANewHead(t *testing.T) {
	t.Parallel()
	stopped := strings.Replace(hqtest.WorkBuildPassed, `"state":"passed"`, `"state":"stopped"`, 1)
	for _, tc := range []workBuildCase{
		{name: "another automated call", first: true, build: stopped, outcome: "stopped"},
		{name: "person asks again", first: true, build: stopped, asked: true, trigger: "asked", outcome: "passed"},
		{name: "new Draft head", first: true, build: strings.Replace(stopped, hqtest.PreviewHead, hqtest.PreviewMain, 1), trigger: "first_version", outcome: "passed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) { tc.run(t) })
		})
	}
}

// witness: internal/tools/hq_change.go | build.ID != work.build.ID || build.Origin != hq.PreviewBuildWork || build.Head != work.build.Head { → build.Origin != hq.PreviewBuildWork || build.Head != work.build.Head {
func TestBuildChange_HCWorkEnded_ReturnsOnlyTheEndedBuildsResult(t *testing.T) {
	t.Parallel()
	stopped := strings.Replace(hqtest.WorkBuildPassed, `"state":"passed"`, `"state":"stopped"`, 1)
	for _, tc := range []struct {
		name, build string
		want        hq.PreviewBuildState
	}{
		{name: "Stop on this build", build: strings.Replace(stopped, "earlier-build", "build-1", 1), want: hq.PreviewBuildStopped},
		{name: "different terminal result", build: strings.Replace(hqtest.WorkBuildPassed, "earlier-build", "build-1", 1), want: hq.PreviewBuildPassed},
		{name: "result is for another build", build: stopped},
		{name: "result has not arrived"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				scenario := workBuildCase{first: true, trigger: "first_version", stage: true}
				d := previewTestDeps(t)
				scenario.prepare(t, &d)
				hqFake := &workBuildHQFake{t: t, scenario: scenario}
				d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/api/mate/preview-builds/build-1/progress" {
						writeWorkBuildState(t, &d, "", true, tc.build, "")
						return previewTestRefusal(http.StatusConflict, hqtest.PreviewEnded), nil
					}
					return hqFake.Do(req)
				})
				got, err := buildChange(t.Context(), d, WorkflowInput{Action: "build", Service: "apidev", Branch: "feature"})
				if tc.want != "" {
					if err != nil || got.State != tc.want || got.BuildID != "build-1" {
						t.Fatalf("build = %+v, %v, want build-1 %s", got, err, tc.want)
					}
					return
				}
				var refused *hq.RefusedError
				if got.State != "" || !errors.As(err, &refused) || refused.Reason != "build_ended" {
					t.Errorf("build = %+v, %v, want unknown terminal outcome", got, err)
				}
			})
		})
	}
}

func (tc workBuildCase) run(t *testing.T) {
	t.Helper()
	d := previewTestDeps(t)
	tc.prepare(t, &d)
	fake := &workBuildHQFake{t: t, scenario: tc}
	d.httpClient = fake
	input := WorkflowInput{Action: "build", Service: "apidev", Branch: "feature", Asked: tc.asked}
	engine := workflow.NewMateEngine(d.stateDir, workflow.EnvContainer, nil)
	result, structured, err := handleWorkflowAction(t.Context(), "project", engine, d.client, d.httpClient, nil, nil, input, d.stateDir, "", nil, d.ssh, d.rt, "", nil, nil)
	if err != nil || structured != nil || result == nil {
		t.Fatalf("build result = %+v, %v, %v", result, structured, err)
	}
	fake.checkResult(result)
}

func (tc workBuildCase) prepare(t *testing.T, d *devGitDeps) {
	t.Helper()
	meta := writeWorkBuildState(t, d, tc.repo, tc.first, tc.build, tc.lastPassed)
	d.ssh = &leaseStubSSH{fn: tc.checkout}
	if tc.stage {
		meta.Stages = []topology.StageRef{{Hostname: "apistage", SetupName: "api"}}
		if err := workflow.WriteServiceMeta(d.stateDir, meta); err != nil {
			t.Fatal(err)
		}
		name := previewCandidateName(hq.PreviewBuildWork, "build-1", hqtest.PreviewMain, hqtest.PreviewHead)
		d.client.(*platform.Mock).WithProjectProcesses([]platform.Process{reviewTestProcess(ops.AppVersionName(name), platform.ProcessStatusFailed)}).
			WithServiceAppVersions("stage", []platform.AppVersionEvent{{ID: "version", Status: platform.BuildStatusBuildFailed}})
	}
}

func (tc workBuildCase) checkout(command string) ([]byte, error) {
	head := cmp.Or(tc.head, hqtest.PreviewHead)
	switch {
	case strings.Contains(command, "checkout-head:"):
		status := "clean"
		if tc.dirty {
			status = "dirty"
		}
		return []byte("checkout-head:" + head + "\ncheckout-branch:feature\ncheckout-" + status), nil
	case strings.Contains(command, "-- zerops.yaml"):
		return []byte(cmp.Or(tc.setupDiff, "unchanged") + "\n" + tc.configs), nil
	default:
		return nil, fmt.Errorf("unexpected checkout command %s", command)
	}
}

type workBuildHQFake struct {
	t            *testing.T
	scenario     workBuildCase
	ask          hq.WorkBuildRequest
	queued, took bool
	finished     hq.PreviewBuildFinish
	progress     int
}

func (f *workBuildHQFake) Do(req *http.Request) (*http.Response, error) {
	if f.scenario.trigger == "" {
		f.t.Errorf("local answer sent %s %s to HQ", req.Method, req.URL.Path)
		return nil, errors.New("unexpected call to HQ")
	}
	switch req.Method + " " + req.URL.Path {
	case "GET /api/mate/recipe/mate":
		return previewTestAnswer(hqtest.PreviewTierAbsent), nil
	case "POST /api/mate/changes/code/7/preview-build":
		return f.requestBuild(req)
	case "POST /api/mate/preview-builds/build-1/take":
		return f.takeBuild(req)
	case "POST /api/mate/preview-builds/build-1/progress":
		next, reply := previewAnswerProgress(f.t, req, "build-1")
		if !f.took || !f.scenario.stage || next.TakeID != "take-1" || next.Sequence <= f.progress {
			f.t.Errorf("progress = %+v", next)
		}
		f.progress = next.Sequence
		return reply, nil
	case "POST /api/mate/preview-builds/build-1/finish":
		if f.progress == 0 || f.finished.Outcome != "" {
			f.t.Error("Finish must settle the taken parts once")
		}
		if err := json.NewDecoder(req.Body).Decode(&f.finished); err != nil {
			return nil, fmt.Errorf("decode Finish: %w", err)
		}
		return previewTestAnswer(hqtest.PreviewFailed), nil
	default:
		f.t.Errorf("unexpected HQ request %s %s", req.Method, req.URL.Path)
		return nil, errors.New("unexpected HQ request")
	}
}

func (f *workBuildHQFake) requestBuild(req *http.Request) (*http.Response, error) {
	var next hq.WorkBuildRequest
	if err := json.NewDecoder(req.Body).Decode(&next); err != nil {
		return nil, fmt.Errorf("decode T17: %w", err)
	}
	tc := f.scenario
	if next.Head != cmp.Or(tc.head, hqtest.PreviewHead) || next.Trigger != hq.PreviewBuildTrigger(tc.trigger) || next.RequestID == "" {
		f.t.Errorf("T17 = %+v, want pushed head and %q", next, tc.trigger)
	}
	if first := f.ask.RequestID == ""; !first && (!tc.retry || f.queued || next != f.ask) {
		f.t.Errorf("T17 repeated with %+v after %+v", next, f.ask)
	} else if first && tc.retry {
		f.ask = next
		return previewTestRefusal(http.StatusServiceUnavailable, hqtest.PreviewHQBusy), nil
	}
	f.ask = next
	if tc.hqDown {
		return nil, errors.New("HQ did not answer")
	}
	if tc.askStatus != 0 {
		return previewTestRefusal(tc.askStatus, tc.askBody), nil
	}
	f.queued = true
	answer := previewTestAnswer(hqtest.WorkBuildQueued)
	answer.StatusCode = http.StatusCreated
	return answer, nil
}

func (f *workBuildHQFake) takeBuild(req *http.Request) (*http.Response, error) {
	if !f.queued || f.took {
		f.t.Error("Take must follow the ask and use the build ID once")
	}
	f.took = true
	var take hq.PreviewBuildTake
	if err := json.NewDecoder(req.Body).Decode(&take); err != nil {
		return nil, fmt.Errorf("decode Take: %w", err)
	}
	tc := f.scenario
	if take.Head != cmp.Or(tc.head, hqtest.PreviewHead) || take.Main != hqtest.PreviewMain || take.Stages == nil || (len(take.Stages) == 1) != tc.stage {
		f.t.Errorf("Take = %+v", take)
	}
	if tc.takeStatus != 0 {
		return previewTestRefusal(tc.takeStatus, tc.takeBody), nil
	}
	if tc.stage {
		return previewTestAnswer(hqtest.PreviewTaken), nil
	}
	return previewTestAnswer(hqtest.WorkBuildTakenEmpty), nil
}

func (f *workBuildHQFake) checkResult(result *mcp.CallToolResult) {
	f.t.Helper()
	tc := f.scenario
	body := result.Content[0].(*mcp.TextContent).Text
	if (f.ask.RequestID != "") != (tc.trigger != "") || f.took != (tc.trigger != "" && tc.askStatus == 0 && !tc.hqDown) {
		f.t.Errorf("asked %t, took %t, result %s", f.ask.RequestID != "", f.took, body)
	}
	if tc.outcome == "" {
		var wire ErrorWire
		if err := json.Unmarshal([]byte(body), &wire); err != nil || !result.IsError || wire.APICode != tc.refusal || !strings.Contains(wire.Error, tc.message) {
			f.t.Fatalf("refusal = %s, want %q %q", body, tc.refusal, tc.message)
		}
		return
	}
	var answer workBuildResult
	if err := json.Unmarshal([]byte(body), &answer); err != nil || result.IsError || answer.State != tc.outcome ||
		answer.Head != hqtest.PreviewHead || answer.Main != hqtest.PreviewMain || answer.Parts == nil {
		f.t.Fatalf("build result = %s, want %q", body, tc.outcome)
	}
	switch {
	case tc.stage:
		if answer.BuildID != "build-1" || f.finished.TakeID != "take-1" || f.finished.Outcome != tc.outcome ||
			len(answer.Parts) != 1 || answer.Parts[0].Part != "apistage" || answer.Parts[0].Outcome != "failed" || !reflect.DeepEqual(answer.Parts, f.finished.Parts) {
			f.t.Errorf("tool returned %s after Finish %+v", body, f.finished)
		}
	case tc.build != "" && tc.trigger == "":
		if answer.BuildID != "earlier-build" || len(answer.Parts) != 1 || answer.Parts[0].Outcome != "ok" {
			f.t.Errorf("current pass = %s", body)
		}
	default:
		if answer.BuildID != "build-1" || len(answer.Parts) != 0 {
			f.t.Errorf("empty stage pass = %s", body)
		}
	}
}

type describeWorkBuildCase struct {
	name, repo, build, setupDiff, refusal string
	first                                 bool
}

// witness: internal/tools/work_build.go | refusal := describeAdmits(trigger, build, workcopy.head, *repo.MainHead); refusal != "" → refusal := describeAdmits(trigger, build, workcopy.head, *repo.MainHead); refusal != "" && build != nil
func TestDescribeChange_HCWorkDescribe_RequiresPassBeforeWriting(t *testing.T) {
	t.Parallel()
	for _, tc := range []describeWorkBuildCase{
		{name: "first version without a pass", first: true, refusal: "first_version"},
		{name: "setup edit without a pass", setupDiff: "changed", refusal: "setup_files"},
		{name: "pass on an older main", first: true, build: strings.Replace(hqtest.WorkBuildPassed, hqtest.PreviewMain, hqtest.PreviewHead, 1), refusal: "first_version"},
		{name: "pass on an older head", first: true, build: strings.Replace(hqtest.WorkBuildPassed, hqtest.PreviewHead, hqtest.PreviewMain, 1), refusal: "first_version"},
		{name: "current pass", first: true, build: hqtest.WorkBuildPassed},
		{name: "ordinary draft"},
		{name: "requested build failed", build: strings.NewReplacer(`"trigger":"first_version"`, `"trigger":"asked"`, `"state":"passed"`, `"state":"failed"`).Replace(hqtest.WorkBuildPassed)},
		{name: "setup repository", repo: "group", first: true, setupDiff: "changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.run(t)
		})
	}
}

// witness: internal/tools/workflow.go | input.Action != actionDescribeChange → input.Action != changeVerbDescribe
// witness: internal/tools/hq_change_description.go | input.ExpectedHead != "" && workcopy.head != input.ExpectedHead → false
func TestDescribeChange_HCRepairHead_DescribesOnlyTheRequestedPushedRepair(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, action, expected, code string
	}{
		{name: "pushed repair", expected: hqtest.PreviewHead},
		{name: "moved", expected: hqtest.PreviewMain, code: platform.ErrPrerequisiteMissing},
		{name: "short", expected: hqtest.PreviewHead[:7], code: platform.ErrInvalidParameter},
		{name: "another action", action: "list", expected: hqtest.PreviewHead, code: platform.ErrInvalidParameter},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			meta := writeWorkBuildState(t, &d, "code", false, "", "")
			checkout := workBuildCase{}
			branch := "feature"
			d.ssh = &leaseStubSSH{fn: func(command string) ([]byte, error) {
				out, err := checkout.checkout(command)
				return []byte(strings.Replace(string(out), "checkout-branch:feature", "checkout-branch:"+branch, 1)), err
			}}
			const description = "Resolves the main merge conflicts and preserves the item count."
			var edit hq.ChangeEdit
			ready := strings.TrimSuffix(hqtest.ChangeEditReady, "}") +
				`,"acceptedVersion":{"number":1,"head":"` + hqtest.PreviewMain + `"}}`
			d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
				if tt.code != "" {
					t.Errorf("refused repair sent %s to HQ", req.Method)
					return nil, errors.New("unexpected call to HQ")
				}
				switch req.Method + " " + req.URL.Path {
				case "PATCH /api/mate/changes/code/7":
					if err := json.NewDecoder(req.Body).Decode(&edit); err != nil {
						return nil, fmt.Errorf("decode repair description: %w", err)
					}
					// The dev service can switch to other work once HQ has saved the words.
					branch = "next-work"
					answer := previewTestAnswer(ready)
					answer.Header = http.Header{"Mate-State-Rev": {"2"}}
					return answer, nil
				case "GET /api/mate/changes":
					return previewTestAnswer(`{"change":` + ready + `}`), nil
				default:
					return nil, fmt.Errorf("unexpected %s %s", req.Method, req.URL.Path)
				}
			})
			srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.1"}, nil)
			engine := workflow.NewEngine(d.stateDir, workflow.EnvContainer, nil)
			RegisterWorkflow(srv, d.client, d.httpClient, d.rt.ProjectID, nil, engine, nil, d.stateDir, "zcp", nil, d.ssh, d.rt, "")
			action := cmp.Or(tt.action, "describe-change")
			result := callTool(t, srv, "zerops_workflow", map[string]any{
				"action": action, "service": "apidev", "branch": "feature", "description": description, "expectedHead": tt.expected,
			})
			body := getTextContent(t, result)
			if tt.code != "" {
				var wire ErrorWire
				if err := json.Unmarshal([]byte(body), &wire); err != nil || !result.IsError || wire.Code != tt.code {
					t.Errorf("refusal = %s, want %s", body, tt.code)
				}
				if _, kept, err := workflow.ReadHQChange(d.stateDir, "app", meta.HQ.Repo, 7); err != nil || kept {
					t.Errorf("kept a refused description: %t, %v", kept, err)
				}
				t.Logf("%s with %q returned %s", action, tt.expected, wire.Code)
				return
			}
			var answer changeDescriptionResult
			if err := json.Unmarshal([]byte(body), &answer); err != nil || result.IsError || !answer.Described ||
				answer.PullRequest != 7 || edit.ExpectedHead != hqtest.PreviewHead || edit.Body == nil || *edit.Body != description || edit.Title != nil {
				t.Fatalf("describe = %s, edit = %+v, want Draft #7 described for the pushed repair", body, edit)
			}
			t.Logf("%s described Draft #%d for %s with standing %v", action, answer.PullRequest, edit.ExpectedHead, answer.Labels)
		})
	}
}

// witness: internal/tools/work_build.go | return false, draftPreviewUnavailable(stateErr) → return false, draftPreviewUnavailable(nil)
func TestDescribeChange_HCWorkRead_PreservesStateReadFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, document, diagnostic string
	}{
		{"unreadable state", `{"link":"linked","mate":{`, "unexpected end of JSON input"},
		{"state not heard", `{"link":"not-linked","mate":null}`, hq.ErrMateStateUnheard.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := previewTestDeps(t)
			meta := writeWorkBuildState(t, &d, "code", true, "", "")
			if err := os.WriteFile(d.rt.HQ.StatePath, []byte(tc.document), 0o600); err != nil {
				t.Fatal(err)
			}
			draft := workflow.HQChange{AppID: meta.HQ.AppID, Repo: meta.HQ.Repo, Number: 7, Branch: "feature", Source: workflow.HQChangeFromOpen}
			if err := workflow.RecordHQChange(d.stateDir, draft); err != nil {
				t.Fatal(err)
			}
			httpClient := checkLogDoer(func(req *http.Request) (*http.Response, error) {
				t.Errorf("refused describe sent %s to HQ", req.Method)
				return nil, errors.New("unexpected call to HQ")
			})
			checkout := workBuildCase{}
			deps := ops.LeaseDeps{SSH: &leaseStubSSH{fn: checkout.checkout}, StateDir: d.stateDir}
			input := WorkflowInput{Action: "describe-change", Service: "apidev", Branch: draft.Branch, Description: "Displays the count of open items."}
			result, structured, err := handleDescribeChange(t.Context(), httpClient, deps, d.rt, input)
			if err != nil || structured != nil || result == nil || !result.IsError {
				t.Fatalf("describe result = %+v, %v, %v", result, structured, err)
			}
			var wire ErrorWire
			body := result.Content[0].(*mcp.TextContent).Text
			if err := json.Unmarshal([]byte(body), &wire); err != nil {
				t.Fatalf("decode refusal %q: %v", body, err)
			}
			if wire.Code != platform.ErrPrerequisiteMissing || !strings.Contains(wire.Diagnostic, tc.diagnostic) {
				t.Errorf("refusal = %s, want %s with diagnostic containing %q", body, platform.ErrPrerequisiteMissing, tc.diagnostic)
			}
			if kept, found, err := workflow.ReadHQChange(d.stateDir, draft.AppID, draft.Repo, draft.Number); err != nil || !found || kept.Description != nil {
				t.Errorf("draft after refused describe = %+v, found %t, error %v", kept, found, err)
			}
		})
	}
}

func (tc describeWorkBuildCase) run(t *testing.T) {
	t.Helper()
	d := previewTestDeps(t)
	meta := writeWorkBuildState(t, &d, tc.repo, tc.first, tc.build, "")
	checkout := workBuildCase{setupDiff: tc.setupDiff}
	edit := hq.ChangeEdit{}
	d.ssh = &leaseStubSSH{fn: func(command string) ([]byte, error) {
		if edit.Body != nil {
			return nil, errors.New("checkout disconnected after the write")
		}
		return checkout.checkout(command)
	}}
	const text = "Displays the count of open items."
	d.httpClient = checkLogDoer(func(req *http.Request) (*http.Response, error) {
		if tc.refusal != "" {
			t.Errorf("refused describe sent %s to HQ", req.Method)
			return nil, errors.New("unexpected call to HQ")
		}
		switch req.Method + " " + req.URL.Path {
		case "PATCH /api/mate/changes/" + meta.HQ.Repo + "/7":
			if err := json.NewDecoder(req.Body).Decode(&edit); err != nil {
				return nil, fmt.Errorf("decode describe: %w", err)
			}
			answer := previewTestAnswer(hqtest.ChangeEditReady)
			answer.Header = http.Header{"Mate-State-Rev": {"2"}}
			return answer, nil
		case "GET /api/mate/changes":
			if edit.Body == nil || req.URL.Query().Get("repo") != meta.HQ.Repo || req.URL.Query().Get("branch") != "feature" {
				t.Errorf("handover read without the prior edit: %s", req.URL)
			}
			return previewTestAnswer(`{"change":` + hqtest.ChangeEditReady + `}`), nil
		default:
			t.Errorf("unexpected describe request %s %s", req.Method, req.URL.Path)
			return nil, errors.New("unexpected call to HQ")
		}
	})
	input := WorkflowInput{Action: "describe-change", Service: "apidev", Branch: "feature", Description: text}
	deps := ops.LeaseDeps{SSH: d.ssh, StateDir: d.stateDir}
	result, structured, err := handleDescribeChange(t.Context(), d.httpClient, deps, d.rt, input)
	if err != nil || structured != nil || result == nil {
		t.Fatalf("describe result = %+v, %v, %v", result, structured, err)
	}
	body := result.Content[0].(*mcp.TextContent).Text
	if tc.refusal != "" {
		var wire ErrorWire
		if err := json.Unmarshal([]byte(body), &wire); err != nil || !result.IsError ||
			!strings.Contains(wire.Error, "a Preview build is required: "+tc.refusal) || !strings.Contains(wire.Suggestion, `zerops_workflow action="build"`) {
			t.Errorf("refusal = %s, want %s with the build action", body, tc.refusal)
		}
		if _, kept, err := workflow.ReadHQChange(d.stateDir, "app", meta.HQ.Repo, 7); err != nil || kept {
			t.Errorf("refused words were kept: %t, %v", kept, err)
		}
		return
	}
	var answer changeDescriptionResult
	if err := json.Unmarshal([]byte(body), &answer); err != nil || result.IsError || !answer.Described || answer.PullRequest != 7 ||
		edit.Body == nil || *edit.Body != text || edit.ExpectedHead != hqtest.PreviewHead || edit.Title != nil {
		t.Errorf("describe = %s, edit = %+v", body, edit)
	}
}

func writeWorkBuildState(t *testing.T, d *devGitDeps, repo string, first bool, build, lastPassed string) *workflow.ServiceMeta {
	t.Helper()
	repo = cmp.Or(repo, "code")
	d.rt.MateEnabled = true
	d.rt.HQ.StatePath = filepath.Join(d.stateDir, "mate-state.json")
	body := hqtest.WorkBuildState(repo, first, cmp.Or(build, "null"), cmp.Or(lastPassed, "null"))
	if err := os.WriteFile(d.rt.HQ.StatePath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	meta := &workflow.ServiceMeta{Hostname: "apidev", PrimarySetupName: "dev", HQ: &workflow.HQRepoRef{AppID: "app", Repo: repo}}
	if err := workflow.WriteServiceMeta(d.stateDir, meta); err != nil {
		t.Fatal(err)
	}
	return meta
}
